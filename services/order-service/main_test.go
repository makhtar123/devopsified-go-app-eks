package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
)

func mockDatabase(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	conn, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	old := db
	db = conn
	t.Cleanup(func() {
		db = old
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		_ = conn.Close()
	})
	return mock
}

type sqsHTTPClient func(*http.Request) (*http.Response, error)

func (f sqsHTTPClient) Do(r *http.Request) (*http.Response, error) { return f(r) }

func TestCreateOrderPublishesEvent(t *testing.T) {
	mock := mockDatabase(t)
	const customer = "customer@example.test"
	const items = `[{"product_id":"sku-1","quantity":2,"price":9.5},{"product_id":"sku-2","quantity":1,"price":3}]`
	mock.ExpectQuery("INSERT INTO orders").
		WithArgs(customer, []byte(items), 22.0, "GBP", "").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(42))
	mock.ExpectExec("INSERT INTO order_events").WithArgs(42).
		WillReturnResult(sqlmock.NewResult(0, 1))

	oldClient, oldURL := sqsClient, queueURL
	t.Cleanup(func() { sqsClient, queueURL = oldClient, oldURL })
	queueURL = "https://sqs.test/orders"
	var sent int
	sqsClient = sqs.New(sqs.Options{
		Region: "us-east-2", Credentials: aws.AnonymousCredentials{}, Retryer: aws.NopRetryer{},
		HTTPClient: sqsHTTPClient(func(r *http.Request) (*http.Response, error) {
			defer func() { _ = r.Body.Close() }()
			sent++
			var request struct{ QueueUrl, MessageBody string }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Fatal(err)
			}
			var event struct {
				Type    string
				Payload struct {
					OrderID  int         `json:"order_id"`
					Customer string      `json:"customer_id"`
					Items    []OrderItem `json:"items"`
					Total    float64
					Currency string
				}
			}
			if err := json.Unmarshal([]byte(request.MessageBody), &event); err != nil {
				t.Fatal(err)
			}
			if r.Header.Get("X-Amz-Target") != "AmazonSQS.SendMessage" || request.QueueUrl != queueURL ||
				event.Type != "order.created" || event.Payload.OrderID != 42 || event.Payload.Customer != customer ||
				event.Payload.Total != 22 || event.Payload.Currency != "GBP" || len(event.Payload.Items) != 2 ||
				event.Payload.Items[0].ProductID != "sku-1" || event.Payload.Items[0].Quantity != 2 {
				t.Errorf("unexpected publication: %s %+v", request.QueueUrl, event)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"MessageId":"message-42"}`))}, nil
		}),
	})

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"items":`+items+`}`))
	req.Header.Set("X-User-Email", customer)
	resp := httptest.NewRecorder()
	handleOrders(resp, req)
	var order struct {
		ID     int
		Status string
		Total  float64
	}
	if err := json.NewDecoder(resp.Body).Decode(&order); err != nil || resp.Code != http.StatusCreated ||
		order.ID != 42 || order.Status != "pending" || order.Total != 22 || sent != 1 {
		t.Fatalf("create status = %d, order = %+v, events = %d, decode error = %v", resp.Code, order, sent, err)
	}
}

func TestCreateOrderRejectsInvalidInput(t *testing.T) {
	mockDatabase(t) // Any database call is unexpected for these requests.
	for _, tc := range []struct {
		name, customer, body string
	}{
		{"missing customer", "", `{"items":[{"product_id":"sku-1","quantity":1,"price":9.5}]}`},
		{"empty cart", "customer@example.test", `{"items":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			req.Header.Set("X-User-Email", tc.customer)
			resp := httptest.NewRecorder()
			handleOrders(resp, req)
			if resp.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", resp.Code, resp.Body)
			}
		})
	}
}

func TestCreateOrderInsertFailure(t *testing.T) {
	mock := mockDatabase(t)
	mock.ExpectQuery("INSERT INTO orders").WillReturnError(errors.New("database unavailable"))
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"items":[{"product_id":"sku-1","quantity":1,"price":9.5}]}`))
	req.Header.Set("X-User-Email", "customer@example.test")
	resp := httptest.NewRecorder()
	handleOrders(resp, req)
	if resp.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", resp.Code, resp.Body)
	}
}

func TestOrderStatusTransitionCommits(t *testing.T) {
	mock := mockDatabase(t)
	mock.ExpectQuery("SELECT status FROM orders").WithArgs(42).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("pending"))
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE orders SET status").WithArgs("confirmed", 42, "pending").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO order_events").WithArgs(42, "pending", "confirmed").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	req := httptest.NewRequest(http.MethodPut, "/status", strings.NewReader(
		`{"order_id":42,"old_status":"pending","new_status":"confirmed"}`))
	resp := httptest.NewRecorder()
	handleUpdateStatus(resp, req)
	var body struct {
		OrderID   int    `json:"order_id"`
		OldStatus string `json:"old_status"`
		NewStatus string `json:"new_status"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || resp.Code != http.StatusOK ||
		body.OrderID != 42 || body.OldStatus != "pending" || body.NewStatus != "confirmed" {
		t.Fatalf("status = %d, transition = %+v, decode error = %v", resp.Code, body, err)
	}
}

func TestOrderStatusConflicts(t *testing.T) {
	for _, tc := range []struct {
		name, body, message string
		concurrentWrite     bool
	}{
		{"invalid transition", `{"order_id":42,"new_status":"delivered"}`, "cannot transition", false},
		{"stale status", `{"order_id":42,"old_status":"confirmed","new_status":"processing"}`, "changed concurrently", false},
		{"concurrent write", `{"order_id":42,"old_status":"pending","new_status":"confirmed"}`, "changed concurrently", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := mockDatabase(t)
			mock.ExpectQuery("SELECT status FROM orders").WithArgs(42).
				WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("pending"))
			if tc.concurrentWrite {
				mock.ExpectBegin()
				mock.ExpectExec("UPDATE orders SET status").WithArgs("confirmed", 42, "pending").
					WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectRollback()
			}
			req := httptest.NewRequest(http.MethodPut, "/status", strings.NewReader(tc.body))
			resp := httptest.NewRecorder()
			handleUpdateStatus(resp, req)
			if resp.Code != http.StatusConflict || !strings.Contains(resp.Body.String(), tc.message) {
				t.Fatalf("status = %d, want 409 with %q: %s", resp.Code, tc.message, resp.Body)
			}
		})
	}
}
