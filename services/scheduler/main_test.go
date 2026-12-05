package main

import (
	"bytes"
	"context"
	"errors"
	"log"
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

func TestScheduledJobRunsImmediatelyAndStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	result := make(chan int, 1)
	const interval = time.Hour
	go func() {
		runs := 0
		runEvery(ctx, interval, "test job", func() {
			runs++
			cancel()
		})
		result <- runs
	}()
	select {
	case runs := <-result:
		if runs != 1 {
			t.Fatalf("job ran %d times, want one immediate call", runs)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler did not exit after context cancellation")
	}
}

func TestDetectAbandonedOrdersCancelsSelectedOrders(t *testing.T) {
	mock := mockDatabase(t)
	mock.ExpectQuery("SELECT id, customer_id FROM orders WHERE status = 'pending' AND created_at <").
		WithArgs(sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"id", "customer_id"}).
			AddRow(42, "first@example.test").AddRow(51, "second@example.test")).RowsWillBeClosed()
	for _, id := range []int{42, 51} {
		mock.ExpectExec("UPDATE orders SET status = 'cancelled'").WithArgs(id).
			WillReturnResult(sqlmock.NewResult(0, 1))
	}
	detectAbandonedOrders()
}

func TestDetectAbandonedOrdersReportsLookupFailure(t *testing.T) {
	mock := mockDatabase(t)
	mock.ExpectQuery("SELECT id, customer_id FROM orders").WillReturnError(errors.New("database unavailable"))
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(old) })

	detectAbandonedOrders()
	if !strings.Contains(logs.String(), "database unavailable") || strings.Contains(logs.String(), "Cancelled") {
		t.Fatalf("expected a lookup failure without cancellations, got %q", logs.String())
	}
}

func TestDetectAbandonedOrdersReportsUpdateFailure(t *testing.T) {
	mock := mockDatabase(t)
	mock.ExpectQuery("SELECT id, customer_id FROM orders").
		WillReturnRows(sqlmock.NewRows([]string{"id", "customer_id"}).AddRow(42, "first@example.test"))
	mock.ExpectExec("UPDATE orders SET status = 'cancelled'").WithArgs(42).
		WillReturnError(errors.New("database unavailable"))

	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(old) })

	detectAbandonedOrders()
	if !strings.Contains(logs.String(), "Cancel abandoned order #42: database unavailable") ||
		strings.Contains(logs.String(), "Cancelled") {
		t.Fatalf("expected an update failure without a successful cancellation, got %q", logs.String())
	}
}
