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
	oldDB, oldSQS := db, sqsClient
	db, sqsClient = conn, nil
	t.Cleanup(func() {
		db, sqsClient = oldDB, oldSQS
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		_ = conn.Close()
	})
	return mock
}

func TestChargeOnceReturnsStoredOutcome(t *testing.T) {
	for _, tc := range []struct {
		status string
		code   int
	}{{"completed", http.StatusCreated}, {"failed", http.StatusPaymentRequired}} {
		t.Run(tc.status, func(t *testing.T) {
			mock := mockDatabase(t)
			mock.ExpectBegin()
			// The insert encounters an existing charge. Its stored outcome wins over the simulation.
			mock.ExpectQuery("INSERT INTO payments").
				WithArgs("order_charge_42", 42, "customer@example.test", 99.0, "USD", sqlmock.AnyArg(), "card").
				WillReturnRows(sqlmock.NewRows([]string{"id"}))
			mock.ExpectQuery("SELECT status, amount, currency FROM payments").WithArgs("order_charge_42").
				WillReturnRows(sqlmock.NewRows([]string{"status", "amount", "currency"}).AddRow(tc.status, 19.5, "GBP"))
			mock.ExpectRollback()
			req := httptest.NewRequest(http.MethodPost, "/internal/charge-once", strings.NewReader(
				`{"order_id":42,"customer_id":"customer@example.test","amount":99,"currency":"USD","method":"card"}`))
			resp := httptest.NewRecorder()
			handleCharge(resp, req)
			var body struct {
				PaymentID string `json:"payment_id"`
				OrderID   int    `json:"order_id"`
				Status    string
				Amount    float64
				Currency  string
			}
			err := json.NewDecoder(resp.Body).Decode(&body)
			if err != nil || resp.Code != tc.code || body.PaymentID != "order_charge_42" || body.OrderID != 42 ||
				body.Status != tc.status || body.Amount != 19.5 || body.Currency != "GBP" {
				t.Fatalf("charge status = %d (want %d), body = %+v, decode error = %v", resp.Code, tc.code, body, err)
			}
		})
	}
}

func TestChargeOnceRejectsInvalidInput(t *testing.T) {
	mockDatabase(t)
	for _, body := range []string{
		`{"order_id":42,"customer_id":"customer@example.test","amount":0}`,
		`{"order_id":42,"amount":19.5}`,
	} {
		resp := httptest.NewRecorder()
		handleCharge(resp, httptest.NewRequest(http.MethodPost, "/internal/charge-once", strings.NewReader(body)))
		if resp.Code != http.StatusBadRequest {
			t.Errorf("request %s: status = %d, want 400: %s", body, resp.Code, resp.Body)
		}
	}
}

func TestRefundUpdatesLedgerAndPaymentStatus(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ledgerErr error
		code      int
	}{
		{"success", nil, http.StatusOK},
		{"ledger failure", errors.New("ledger unavailable"), http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := mockDatabase(t)
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT amount, order_id, status, customer_id, currency FROM payments").
				WithArgs("payment-1").
				WillReturnRows(sqlmock.NewRows([]string{"amount", "order_id", "status", "customer_id", "currency"}).
					AddRow(19.5, 42, "completed", "customer@example.test", "GBP"))
			mock.ExpectExec("INSERT INTO payments").WithArgs(sqlmock.AnyArg(), 42, "customer@example.test", 5.0, "GBP", "payment-1").
				WillReturnResult(sqlmock.NewResult(0, 1))
			ledger := mock.ExpectExec("INSERT INTO ledger_entries").
				WithArgs(sqlmock.AnyArg(), 5.0, "GBP", "Refund for payment payment-1: return")
			if tc.ledgerErr != nil {
				ledger.WillReturnError(tc.ledgerErr)
				mock.ExpectRollback()
			} else {
				ledger.WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectExec("UPDATE payments SET status").WithArgs("partially_refunded", "payment-1").
					WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectCommit()
			}
			resp := httptest.NewRecorder()
			handleRefund(resp, httptest.NewRequest(http.MethodPost, "/refund", strings.NewReader(
				`{"payment_id":"payment-1","amount":5,"reason":"return"}`)))
			if resp.Code != tc.code {
				t.Fatalf("status = %d, want %d: %s", resp.Code, tc.code, resp.Body)
			}
			if tc.ledgerErr == nil {
				var body struct {
					RefundID  string `json:"refund_id"`
					PaymentID string `json:"payment_id"`
					Status    string
					Amount    float64
				}
				if err := json.NewDecoder(resp.Body).Decode(&body); err != nil ||
					body.RefundID == "" || body.PaymentID != "payment-1" || body.Status != "completed" || body.Amount != 5 {
					t.Fatalf("refund = %+v, decode error = %v", body, err)
				}
			}
		})
	}
}
