package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

type fulfillment struct {
	client   *http.Client
	services map[string]string
}

type order struct {
	ID         int             `json:"id"`
	CustomerID string          `json:"customer_id"`
	Status     string          `json:"status"`
	Items      json.RawMessage `json:"items"`
	Total      float64         `json:"total"`
	Currency   string          `json:"currency"`
}

func handleEvent(ctx context.Context, client *http.Client, services map[string]string, event Event) error {
	var payload struct {
		OrderID        int    `json:"order_id"`
		NewStatus      string `json:"new_status"`
		TrackingNumber string `json:"tracking_number"`
	}
	body, err := json.Marshal(event.Payload)
	if err != nil {
		return fmt.Errorf("encode event payload: %w", err)
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("invalid event payload: %w", err)
	}
	if payload.OrderID <= 0 {
		return fmt.Errorf("event %q requires a positive order_id", event.Type)
	}

	f := fulfillment{client: client, services: services}
	switch event.Type {
	case "payment.refunded":
		// These report writes already completed by the respective services.
		return nil
	case "order.created", "order.status_changed", "payment.completed", "payment.failed",
		"shipment.created", "shipment.in_transit", "shipment.shipped", "shipment.delivered":
	default:
		// Shipping publishes all carrier status changes; other statuses are tracking only.
		if strings.HasPrefix(event.Type, "shipment.") {
			return nil
		}
		return fmt.Errorf("unknown event type %q", event.Type)
	}

	var o order
	if _, err := f.call(ctx, "order", http.MethodGet, fmt.Sprintf("/%d", payload.OrderID), nil, &o); err != nil {
		return err
	}
	if o.Status == "cancelled" {
		return f.releaseAndRefund(ctx, &o)
	}

	switch event.Type {
	case "order.created":
		return f.fulfill(ctx, &o)
	case "payment.completed":
		if o.Status == "pending" {
			if err := f.reserve(ctx, &o); err != nil || o.Status == "cancelled" {
				return err
			}
		}
		return f.confirmAndShip(ctx, &o)
	case "shipment.created":
		if o.Status == "confirmed" {
			return f.advance(ctx, &o, "processing")
		}
	case "payment.failed":
		if o.Status == "pending" {
			return f.cancelFailedPayment(ctx, &o)
		}
	case "order.status_changed":
		// Existing orders can still be advanced manually from the dashboard.
		if o.Status != payload.NewStatus {
			return nil
		}
		switch o.Status {
		case "confirmed", "processing":
			return f.confirmAndShip(ctx, &o)
		case "shipped", "delivered":
			return f.recordDelivery(ctx, &o, o.Status, "")
		}
	case "shipment.in_transit", "shipment.shipped":
		return f.recordDelivery(ctx, &o, "shipped", payload.TrackingNumber)
	case "shipment.delivered":
		return f.recordDelivery(ctx, &o, "delivered", payload.TrackingNumber)
	}
	return nil
}

func (f fulfillment) fulfill(ctx context.Context, o *order) error {
	if o.Status != "pending" {
		return f.confirmAndShip(ctx, o)
	}
	if err := f.reserve(ctx, o); err != nil || o.Status == "cancelled" {
		return err
	}
	if o.Total <= 0 {
		return f.cancelFailedPayment(ctx, o)
	}
	var charge struct {
		Status string `json:"status"`
	}
	_, err := f.call(ctx, "payment", http.MethodPost, "/internal/charge-once", map[string]any{
		"order_id": o.ID, "customer_id": o.CustomerID,
		"amount": o.Total, "currency": o.Currency, "method": "card",
	}, &charge)
	if charge.Status == "failed" {
		return f.cancelFailedPayment(ctx, o)
	}
	if err != nil {
		return err
	}
	if charge.Status != "completed" {
		return fmt.Errorf("unexpected charge status %q for order %d", charge.Status, o.ID)
	}
	return f.confirmAndShip(ctx, o)
}

func (f fulfillment) reserve(ctx context.Context, o *order) error {
	code, err := f.call(ctx, "inventory", http.MethodPost, "/reserve-once", map[string]any{
		"order_id": o.ID,
		"items":    o.Items,
	}, nil)
	if code == http.StatusConflict || code == http.StatusNotFound || code == http.StatusBadRequest {
		if err := f.advance(ctx, o, "cancelled"); err != nil {
			return err
		}
		return f.releaseAndRefund(ctx, o)
	}
	return err
}

func (f fulfillment) confirmAndShip(ctx context.Context, o *order) error {
	if o.Status == "shipped" || o.Status == "delivered" {
		return nil
	}
	code, err := f.call(ctx, "inventory", http.MethodPost, "/internal/commit-reservation", map[string]int{"order_id": o.ID}, nil)
	if code == http.StatusConflict {
		if err := f.advance(ctx, o, "cancelled"); err != nil {
			return err
		}
		return f.releaseAndRefund(ctx, o)
	}
	if err != nil {
		return err
	}
	if o.Status == "pending" {
		if err := f.advance(ctx, o, "confirmed"); err != nil {
			return err
		}
	}
	if err := f.notify(ctx, o, "order_confirmed", ""); err != nil {
		return err
	}
	// The demo order model has a customer identifier but no shipping address.
	_, err = f.call(ctx, "shipping", http.MethodPost, "/internal/shipments-once", map[string]any{
		"order_id": o.ID, "recipient_name": o.CustomerID,
	}, nil)
	if err != nil {
		return err
	}
	if o.Status == "confirmed" {
		return f.advance(ctx, o, "processing")
	}
	return nil
}

func (f fulfillment) recordDelivery(ctx context.Context, o *order, target, tracking string) error {
	if o.Status != "processing" && o.Status != "shipped" && o.Status != "delivered" {
		// A carrier event can arrive while the payment handler is still advancing the order.
		return fmt.Errorf("order %d cannot apply shipment status while %s", o.ID, o.Status)
	}
	if o.Status == "processing" {
		if err := f.advance(ctx, o, "shipped"); err != nil {
			return err
		}
	}
	// A notification generated from the status-change event can race the carrier
	// event. Read the shipment to populate tracking when the status event omitted it.
	if tracking == "" {
		var shipment struct {
			TrackingNumber string `json:"tracking_number"`
		}
		if _, err := f.call(ctx, "shipping", http.MethodGet, fmt.Sprintf("/internal/orders/%d/shipment", o.ID), nil, &shipment); err != nil {
			return err
		}
		tracking = shipment.TrackingNumber
	}
	if err := f.notify(ctx, o, "order_shipped", tracking); err != nil {
		return err
	}
	if target == "delivered" || o.Status == "delivered" {
		if o.Status == "shipped" {
			if err := f.advance(ctx, o, "delivered"); err != nil {
				return err
			}
		}
		return f.notify(ctx, o, "order_delivered", tracking)
	}
	return nil
}

func (f fulfillment) cancelFailedPayment(ctx context.Context, o *order) error {
	if err := f.notify(ctx, o, "payment_failed", ""); err != nil {
		return err
	}
	if err := f.advance(ctx, o, "cancelled"); err != nil {
		return err
	}
	return f.releaseAndRefund(ctx, o)
}

func (f fulfillment) releaseAndRefund(ctx context.Context, o *order) error {
	if _, err := f.call(ctx, "inventory", http.MethodPost, "/internal/cancel-reservation", map[string]int{"order_id": o.ID}, nil); err != nil {
		return err
	}
	_, err := f.call(ctx, "payment", http.MethodPost, "/internal/refund-order-once", map[string]any{
		"order_id": o.ID, "reason": "order cancelled",
	}, nil)
	return err
}

func (f fulfillment) advance(ctx context.Context, o *order, status string) error {
	if o.Status == status {
		return nil
	}
	_, err := f.call(ctx, "order", http.MethodPut, "/status", map[string]any{
		"order_id": o.ID, "old_status": o.Status, "new_status": status,
	}, nil)
	if err == nil {
		o.Status = status
	}
	return err
}

func (f fulfillment) notify(ctx context.Context, o *order, template, tracking string) error {
	_, err := f.call(ctx, "notification", http.MethodPost, "/internal/send-once", map[string]any{
		"order_id": o.ID, "recipient": o.CustomerID, "template": template,
		"data": map[string]any{
			"OrderID": o.ID, "CustomerName": o.CustomerID, "Currency": o.Currency,
			"Total": o.Total, "TrackingNumber": tracking,
		},
	}, nil)
	return err
}

func (f fulfillment) call(ctx context.Context, service, method, path string, input, output any) (int, error) {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return 0, fmt.Errorf("encode %s %s request: %w", service, path, err)
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(f.services[service], "/")+path, body)
	if err != nil {
		return 0, fmt.Errorf("create %s %s request: %w", service, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("call %s %s: %w", service, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if output != nil && (resp.StatusCode < 300 || resp.StatusCode == http.StatusPaymentRequired) {
		if err := json.NewDecoder(resp.Body).Decode(output); err != nil {
			return resp.StatusCode, fmt.Errorf("decode %s %s response: %w", service, path, err)
		}
	} else {
		_, _ = io.Copy(io.Discard, resp.Body)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("%s %s returned HTTP %d", service, path, resp.StatusCode)
	}
	return resp.StatusCode, nil
}
