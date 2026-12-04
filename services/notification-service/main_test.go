package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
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

func TestSendOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   int
		err  error
		code int
	}{
		{"record send", 7, nil, http.StatusCreated},
		{"already sent", 0, nil, http.StatusNoContent},
		{"database failure", 0, errors.New("database unavailable"), http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := mockDatabase(t)
			mock.ExpectQuery("SELECT subject, body FROM notification_templates").WithArgs("order_shipped").
				WillReturnRows(sqlmock.NewRows([]string{"subject", "body"}).AddRow("Order shipped", "Track your order"))
			insert := mock.ExpectQuery("INSERT INTO notifications").WithArgs("customer@example.test", "email",
				"order_shipped", "Order shipped", "Track your order", []byte(`{"tracking_number":"TRACK-42"}`),
				"sent", sqlmock.AnyArg(), "42:order_shipped")
			if tc.err != nil {
				insert.WillReturnError(tc.err)
			} else {
				results := sqlmock.NewRows([]string{"id"})
				if tc.id != 0 {
					results.AddRow(tc.id)
				}
				insert.WillReturnRows(results)
			}
			req := httptest.NewRequest(http.MethodPost, "/internal/send-once", strings.NewReader(
				`{"order_id":42,"recipient":"customer@example.test","template":"order_shipped","data":{"tracking_number":"TRACK-42"}}`))
			resp := httptest.NewRecorder()
			handleSend(resp, req)
			if resp.Code != tc.code {
				t.Fatalf("status = %d, want %d: %s", resp.Code, tc.code, resp.Body)
			}
			if tc.code == http.StatusCreated {
				var body struct {
					ID                         int
					Recipient, Channel, Status string
				}
				if err := json.NewDecoder(resp.Body).Decode(&body); err != nil ||
					body.ID != tc.id || body.Recipient != "customer@example.test" || body.Channel != "email" || body.Status != "sent" {
					t.Fatalf("notification = %+v, decode error = %v", body, err)
				}
			}
		})
	}
}

func TestSendRequiresRecipientAndTemplate(t *testing.T) {
	mockDatabase(t)
	for _, body := range []string{`{"recipient":"customer@example.test"}`, `{"template":"order_shipped"}`} {
		resp := httptest.NewRecorder()
		handleSend(resp, httptest.NewRequest(http.MethodPost, "/send", strings.NewReader(body)))
		if resp.Code != http.StatusBadRequest {
			t.Errorf("request %s: status = %d, want 400: %s", body, resp.Code, resp.Body)
		}
	}
}
