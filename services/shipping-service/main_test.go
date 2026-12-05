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
	oldDB, oldClient, oldURL := db, sqsClient, queueURL
	db, sqsClient = conn, nil
	t.Cleanup(func() {
		db, sqsClient, queueURL = oldDB, oldClient, oldURL
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		_ = conn.Close()
	})
	return mock
}

func TestCreateShipment(t *testing.T) {
	mock := mockDatabase(t)
	mock.ExpectBegin()
	mock.ExpectQuery("INSERT INTO shipments").WithArgs(42, "royal_mail", sqlmock.AnyArg(), "Test Customer",
		"", "", "London", "", "GB", 0.0, sqlmock.AnyArg(), 42).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7))
	mock.ExpectExec("INSERT INTO tracking_events").WithArgs(7, "London").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	req := httptest.NewRequest(http.MethodPost, "/internal/shipments-once", strings.NewReader(
		`{"order_id":42,"recipient_name":"Test Customer","city":"London"}`))
	resp := httptest.NewRecorder()
	// This is the branch invoked by the existing /internal/shipments-once registration.
	createShipment(resp, req)
	var body struct {
		ID                int    `json:"shipment_id"`
		TrackingNumber    string `json:"tracking_number"`
		EstimatedDelivery string `json:"estimated_delivery"`
		Carrier           string
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || resp.Code != http.StatusCreated ||
		body.ID != 7 || !strings.HasPrefix(body.TrackingNumber, "RM") || body.EstimatedDelivery == "" || body.Carrier != "royal_mail" {
		t.Fatalf("status = %d, shipment = %+v, decode error = %v", resp.Code, body, err)
	}
}

type sqsHTTPClient func(*http.Request) (*http.Response, error)

func (f sqsHTTPClient) Do(r *http.Request) (*http.Response, error) { return f(r) }

const deliveryUpdate = `{"tracking_number":"TRACK-42","status":"delivered","location":"London"}`

func TestCarrierWebhookPublishesDelivery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		publish error
		code    int
	}{
		{"accepted", nil, http.StatusOK},
		{"queue unavailable", errors.New("queue unavailable"), http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := mockDatabase(t)
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT id, order_id, status FROM shipments").WithArgs("TRACK-42").
				WillReturnRows(sqlmock.NewRows([]string{"id", "order_id", "status"}).AddRow(7, 42, "shipped"))
			mock.ExpectExec("UPDATE shipments SET status").WithArgs("delivered", 7).
				WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectExec("INSERT INTO tracking_events").WithArgs(7, "delivered", "London", "").
				WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectCommit()
			queueURL = "https://sqs.test/orders"
			var sent int
			sqsClient = sqs.New(sqs.Options{
				Region: "us-east-2", Credentials: aws.AnonymousCredentials{}, Retryer: aws.NopRetryer{},
				HTTPClient: sqsHTTPClient(func(r *http.Request) (*http.Response, error) {
					defer func() { _ = r.Body.Close() }()
					sent++
					if err := mock.ExpectationsWereMet(); err != nil {
						t.Errorf("published before delivery was stored: %v", err)
					}
					var request struct{ QueueUrl, MessageBody string }
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Fatal(err)
					}
					var event struct {
						Type    string
						Payload struct {
							OrderID  int    `json:"order_id"`
							Tracking string `json:"tracking_number"`
							Status   string
						}
					}
					if err := json.Unmarshal([]byte(request.MessageBody), &event); err != nil {
						t.Fatal(err)
					}
					if r.Header.Get("X-Amz-Target") != "AmazonSQS.SendMessage" || request.QueueUrl != queueURL ||
						event.Type != "shipment.delivered" || event.Payload.OrderID != 42 ||
						event.Payload.Status != "delivered" || event.Payload.Tracking != "TRACK-42" {
						t.Errorf("unexpected publication: %s %+v", request.QueueUrl, event)
					}
					if tc.publish != nil {
						return nil, tc.publish
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"MessageId":"delivery-42"}`))}, nil
				}),
			})
			resp := httptest.NewRecorder()
			handleCarrierWebhook(resp, httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(deliveryUpdate)))
			if resp.Code != tc.code || sent != 1 {
				t.Fatalf("status = %d (want %d), events = %d: %s", resp.Code, tc.code, sent, resp.Body)
			}
		})
	}
}

func TestCarrierWebhookRequiresKnownTrackingNumber(t *testing.T) {
	mock := mockDatabase(t)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, order_id, status FROM shipments").WithArgs("TRACK-42").
		WillReturnRows(sqlmock.NewRows([]string{"id", "order_id", "status"}))
	mock.ExpectRollback()
	for _, tc := range []struct {
		body string
		code int
	}{{`{"status":"delivered"}`, http.StatusBadRequest}, {deliveryUpdate, http.StatusNotFound}} {
		resp := httptest.NewRecorder()
		handleCarrierWebhook(resp, httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(tc.body)))
		if resp.Code != tc.code {
			t.Errorf("request %s: status = %d, want %d: %s", tc.body, resp.Code, tc.code, resp.Body)
		}
	}
}
