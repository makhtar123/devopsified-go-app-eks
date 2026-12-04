package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

const reservationRequest = `{"order_id":42,"items":[{"product_id":"sku-1","quantity":2}]}`

func reserve(body string) *httptest.ResponseRecorder {
	resp := httptest.NewRecorder()
	handleReserve(resp, httptest.NewRequest(http.MethodPost, "/reserve-once", strings.NewReader(body)))
	return resp
}

func TestReserveOnceCreatesAndReusesReservation(t *testing.T) {
	mock := mockDatabase(t)
	expiry := time.Date(2040, time.January, 2, 3, 4, 5, 0, time.UTC)
	mock.ExpectBegin()
	mock.ExpectQuery("INSERT INTO order_event_reservations").WithArgs(42, sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"expires_at"}).AddRow(expiry))
	mock.ExpectQuery("SELECT stock, reserved FROM products").WithArgs("sku-1").
		WillReturnRows(sqlmock.NewRows([]string{"stock", "reserved"}).AddRow(5, 1))
	mock.ExpectExec("UPDATE products SET reserved").WithArgs(2, "sku-1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO reservations").WithArgs(42, "sku-1", 2, expiry).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectQuery("INSERT INTO order_event_reservations").WithArgs(42, sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"expires_at"}))
	mock.ExpectQuery("FROM order_event_reservations").WithArgs(42).
		WillReturnRows(sqlmock.NewRows([]string{"expires_at", "usable"}).AddRow(expiry, true))
	mock.ExpectCommit()

	for _, want := range []int{http.StatusCreated, http.StatusOK} {
		resp := reserve(reservationRequest)
		var body struct {
			OrderID   int       `json:"order_id"`
			Status    string    `json:"status"`
			ExpiresAt time.Time `json:"expires_at"`
		}
		err := json.NewDecoder(resp.Body).Decode(&body)
		if err != nil || resp.Code != want || body.OrderID != 42 || body.Status != "reserved" || !body.ExpiresAt.Equal(expiry) {
			t.Fatalf("reservation status = %d (want %d), body = %+v, decode error = %v", resp.Code, want, body, err)
		}
	}
}

func TestReserveOnceInsufficientStockRollsBack(t *testing.T) {
	mock := mockDatabase(t)
	mock.ExpectBegin()
	mock.ExpectQuery("INSERT INTO order_event_reservations").WithArgs(42, sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"expires_at"}).AddRow(time.Time{}))
	mock.ExpectQuery("SELECT stock, reserved FROM products").WithArgs("sku-1").
		WillReturnRows(sqlmock.NewRows([]string{"stock", "reserved"}).AddRow(5, 4))
	mock.ExpectRollback()
	resp := reserve(reservationRequest)
	if resp.Code != http.StatusConflict || !strings.Contains(resp.Body.String(), "insufficient stock") {
		t.Fatalf("status = %d, want 409 for insufficient stock: %s", resp.Code, resp.Body)
	}
}

func TestReserveOnceRequiresPositiveQuantity(t *testing.T) {
	mockDatabase(t)
	resp := reserve(`{"order_id":42,"items":[{"product_id":"sku-1","quantity":0}]}`)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", resp.Code, resp.Body)
	}
}
