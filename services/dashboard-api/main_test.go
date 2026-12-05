package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func mockDatabase(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	conn, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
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

func TestDashboardSummary(t *testing.T) {
	mock := mockDatabase(t)
	mock.ExpectQuery("SELECT COUNT").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(8))
	mock.ExpectQuery("SELECT COUNT").WithArgs(sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(3))
	mock.ExpectQuery("FROM orders GROUP BY status").
		WillReturnRows(sqlmock.NewRows([]string{"status", "count"}).AddRow("pending", 3).AddRow("delivered", 5))
	for _, aggregate := range []struct {
		match string
		value float64
		today bool
	}{
		{"method != 'refund'", 200.0, false},
		{"method = 'refund'", 30.0, false},
		{"method != 'refund'", 80.0, true},
		{"method = 'refund'", 10.0, true},
	} {
		query := mock.ExpectQuery(aggregate.match)
		if aggregate.today {
			query.WithArgs(sqlmock.AnyArg())
		} else {
			query.WithoutArgs()
		}
		query.WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(aggregate.value))
	}
	mock.ExpectQuery("FROM products").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(12))
	mock.ExpectQuery("FROM products WHERE").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
	mock.ExpectQuery("FROM shipments WHERE status NOT IN").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(4))

	resp := httptest.NewRecorder()
	handleSummary(resp, httptest.NewRequest(http.MethodGet, "/dashboard/summary", nil))
	var summary struct {
		Orders struct {
			Total, Today int
			ByStatus     map[string]int `json:"by_status"`
		}
		Revenue struct {
			Total, Today float64
			Currency     string
		}
		Inventory struct {
			TotalProducts int `json:"total_products"`
			LowStock      int `json:"low_stock"`
		}
		Shipping struct {
			ActiveShipments int `json:"active_shipments"`
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&summary); err != nil || resp.Code != http.StatusOK {
		t.Fatalf("status = %d, decode error = %v", resp.Code, err)
	}
	if summary.Orders.Total != 8 || summary.Orders.Today != 3 ||
		summary.Orders.ByStatus["pending"] != 3 || summary.Orders.ByStatus["delivered"] != 5 {
		t.Errorf("order aggregation = %+v", summary.Orders)
	}
	if summary.Revenue.Total != 170 || summary.Revenue.Today != 70 || summary.Revenue.Currency != "GBP" {
		t.Errorf("net revenue aggregation = %+v", summary.Revenue)
	}
	if summary.Inventory.TotalProducts != 12 || summary.Inventory.LowStock != 2 || summary.Shipping.ActiveShipments != 4 {
		t.Errorf("inventory = %+v, shipping = %+v", summary.Inventory, summary.Shipping)
	}
}

func TestDashboardSummaryReportsQueryFailure(t *testing.T) {
	mock := mockDatabase(t)
	mock.ExpectQuery("SELECT COUNT").WillReturnError(errors.New("database unavailable"))

	resp := httptest.NewRecorder()
	handleSummary(resp, httptest.NewRequest(http.MethodGet, "/dashboard/summary", nil))
	if resp.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", resp.Code, resp.Body)
	}
}

func TestDashboardHealthReportsDatabaseFailure(t *testing.T) {
	mock := mockDatabase(t)
	mock.ExpectPing().WillReturnError(errors.New("database unavailable"))
	resp := httptest.NewRecorder()
	handleHealth(resp, httptest.NewRequest(http.MethodGet, "/dashboard/healthz", nil))
	var body struct{ Status string }
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil ||
		resp.Code != http.StatusServiceUnavailable || body.Status != "unhealthy" {
		t.Fatalf("status = %d, health = %q, decode error = %v", resp.Code, body.Status, err)
	}
}
