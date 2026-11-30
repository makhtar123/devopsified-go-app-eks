package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

type requestStep struct {
	method string
	target string
	status int
	body   string
	check  map[string]string
}

type scriptedTransport struct {
	t     *testing.T
	steps []requestStep
}

func (s *scriptedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	s.t.Helper()
	if len(s.steps) == 0 {
		s.t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
	}
	step := s.steps[0]
	s.steps = s.steps[1:]
	if req.Method != step.method || req.URL.Host+req.URL.Path != step.target {
		s.t.Fatalf("got %s %s, want %s %s", req.Method, req.URL, step.method, step.target)
	}
	if len(step.check) > 0 {
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			s.t.Fatal(err)
		}
		for key, value := range step.check {
			if body[key] != value {
				s.t.Fatalf("%s request %s = %v, want %q", step.target, key, body[key], value)
			}
		}
	}
	return &http.Response{StatusCode: step.status, Body: io.NopCloser(strings.NewReader(step.body))}, nil
}

func runWorkflow(t *testing.T, wantError bool, eventType string, extra map[string]any, steps ...requestStep) {
	t.Helper()
	transport := &scriptedTransport{t: t, steps: steps}
	services := map[string]string{
		"order": "http://order", "inventory": "http://inventory", "payment": "http://payment",
		"shipping": "http://shipping", "notification": "http://notification",
	}
	payload := map[string]any{"order_id": 42}
	for key, value := range extra {
		payload[key] = value
	}
	err := handleEvent(context.Background(), &http.Client{Transport: transport}, services, Event{
		Type: eventType, Payload: payload,
	})
	if (err != nil) != wantError {
		t.Fatalf("handleEvent returned %v, want error = %v", err, wantError)
	}
	if len(transport.steps) != 0 {
		t.Fatalf("expected more requests: %+v", transport.steps)
	}
}

func loadOrder(status string) requestStep {
	return requestStep{"GET", "order/42", 200,
		`{"id":42,"status":"` + status + `","customer_id":"customer@example.test","items":[{"product_id":"sku-001","quantity":2}],"total":19.98,"currency":"USD"}`, nil}
}

func changeStatus(from, to string) requestStep {
	return requestStep{"PUT", "order/status", 200, "", map[string]string{"old_status": from, "new_status": to}}
}

func notifyTemplate(template string, code int) requestStep {
	return requestStep{"POST", "notification/internal/send-once", code, "", map[string]string{"template": template}}
}

func TestOrderCreatedResumesAfterShipmentFailure(t *testing.T) {
	runWorkflow(t, true, "order.created", nil,
		loadOrder("pending"),
		requestStep{"POST", "inventory/reserve-once", 201, "", nil},
		requestStep{"POST", "payment/internal/charge-once", 201, `{"status":"completed"}`, nil},
		requestStep{"POST", "inventory/internal/commit-reservation", 200, "", nil},
		changeStatus("pending", "confirmed"),
		notifyTemplate("order_confirmed", 201),
		requestStep{"POST", "shipping/internal/shipments-once", 503, "", nil},
	)

	runWorkflow(t, false, "order.created", nil,
		loadOrder("confirmed"),
		requestStep{"POST", "inventory/internal/commit-reservation", 200, "", nil},
		notifyTemplate("order_confirmed", 204),
		requestStep{"POST", "shipping/internal/shipments-once", 201, "", nil},
		changeStatus("confirmed", "processing"),
	)
}

func TestDeclinedPaymentCancelsAndReleasesInventory(t *testing.T) {
	runWorkflow(t, false, "order.created", nil,
		loadOrder("pending"),
		requestStep{"POST", "inventory/reserve-once", 201, "", nil},
		requestStep{"POST", "payment/internal/charge-once", 402, `{"status":"failed"}`, nil},
		notifyTemplate("payment_failed", 201),
		changeStatus("pending", "cancelled"),
		requestStep{"POST", "inventory/internal/cancel-reservation", 200, "", nil},
		requestStep{"POST", "payment/internal/refund-order-once", 204, "", nil},
	)
}

func TestDeliveryBeforeInTransitAndRepeatedDelivery(t *testing.T) {
	payload := map[string]any{"tracking_number": "RM42"}
	runWorkflow(t, false, "shipment.delivered", payload,
		loadOrder("processing"),
		changeStatus("processing", "shipped"),
		notifyTemplate("order_shipped", 201),
		changeStatus("shipped", "delivered"),
		notifyTemplate("order_delivered", 201),
	)
	runWorkflow(t, false, "shipment.delivered", payload,
		loadOrder("delivered"),
		notifyTemplate("order_shipped", 204),
		notifyTemplate("order_delivered", 204),
	)
}

func TestOutOfStockCancelsBeforeCharging(t *testing.T) {
	runWorkflow(t, false, "order.created", nil,
		loadOrder("pending"),
		requestStep{"POST", "inventory/reserve-once", 409, "", nil},
		changeStatus("pending", "cancelled"),
		requestStep{"POST", "inventory/internal/cancel-reservation", 200, "", nil},
		requestStep{"POST", "payment/internal/refund-order-once", 204, "", nil},
	)
}
