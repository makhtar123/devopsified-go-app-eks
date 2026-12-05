package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/lib/pq"
)

var db *sql.DB

func main() {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		log.Fatal("DATABASE_URL is required")
	}

	var err error
	db, err = sql.Open("postgres", dbURL)
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}
	defer func() { _ = db.Close() }()

	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(5 * time.Minute)
	waitForDB()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Health check
	go func() {
		mux := http.NewServeMux()
		mux.HandleFunc("/livez", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
			status := "ok"
			if err := db.Ping(); err != nil {
				status = "unhealthy"
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"status": status, "service": "scheduler"})
		})
		port := getEnv("HEALTH_PORT", "8091")
		log.Printf("Scheduler health check on :%s", port)
		if err := http.ListenAndServe(":"+port, mux); err != nil {
			log.Printf("Scheduler health server: %v", err)
		}
	}()

	// Graceful shutdown
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigChan
		log.Println("Shutting down scheduler...")
		cancel()
	}()

	log.Println("Scheduler started")

	// Run scheduled jobs
	go runEvery(ctx, 1*time.Minute, "expire_reservations", expireReservations)
	go runEvery(ctx, 5*time.Minute, "abandoned_carts", detectAbandonedOrders)
	go runEvery(ctx, 15*time.Minute, "retry_failed_payments", retryFailedPayments)
	go runEvery(ctx, 1*time.Hour, "daily_digest", generateDigest)
	go runEvery(ctx, 30*time.Minute, "cleanup_old_events", cleanupOldEvents)

	<-ctx.Done()
	log.Println("Scheduler stopped")
}

func runEvery(ctx context.Context, interval time.Duration, name string, fn func()) {
	log.Printf("Scheduled job '%s' every %s", name, interval)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Run immediately on start
	log.Printf("Running job: %s", name)
	fn()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			log.Printf("Running job: %s", name)
			start := time.Now()
			fn()
			log.Printf("Job '%s' completed in %s", name, time.Since(start))
		}
	}
}

// expireReservations releases inventory reservations that have expired
func expireReservations() {
	var count int
	err := db.QueryRow(`
		WITH expired AS (
			UPDATE reservations SET status = 'expired' WHERE status = 'active' AND expires_at < NOW()
			RETURNING product_id, quantity
		), totals AS (
			SELECT product_id, SUM(quantity) AS quantity FROM expired GROUP BY product_id
		), updated AS (
			UPDATE products p SET reserved = p.reserved - totals.quantity, updated_at = NOW()
			FROM totals WHERE p.id = totals.product_id
		) SELECT COUNT(*) FROM expired`).Scan(&count)
	if err != nil {
		log.Printf("expire_reservations error: %v", err)
		return
	}
	if count > 0 {
		log.Printf("Expired %d reservations", count)
	}
}

// detectAbandonedOrders finds orders stuck in pending for too long
func detectAbandonedOrders() {
	cutoff := time.Now().Add(-30 * time.Minute)

	rows, err := db.Query(
		`SELECT id, customer_id FROM orders
		 WHERE status = 'pending' AND created_at < $1`,
		cutoff,
	)
	if err != nil {
		log.Printf("abandoned_carts query error: %v", err)
		return
	}
	defer func() { _ = rows.Close() }()

	count := 0
	for rows.Next() {
		var orderID int
		var customerID string
		if err := rows.Scan(&orderID, &customerID); err != nil {
			log.Printf("Read abandoned order: %v", err)
			continue
		}

		// Cancel the order
		result, err := db.Exec("UPDATE orders SET status = 'cancelled', updated_at = NOW() WHERE id = $1 AND status = 'pending'", orderID)
		if err != nil {
			log.Printf("Cancel abandoned order #%d: %v", orderID, err)
			continue
		}
		updated, err := result.RowsAffected()
		if err != nil {
			log.Printf("Verify cancellation for order #%d: %v", orderID, err)
			continue
		}
		if updated == 0 {
			continue
		}

		// Publish cancellation event (would trigger inventory release via worker)
		log.Printf("Cancelled abandoned order #%d (customer: %s)", orderID, customerID)
		count++
	}
	if err := rows.Err(); err != nil {
		log.Printf("Read abandoned orders: %v", err)
	}

	if count > 0 {
		log.Printf("Cancelled %d abandoned orders", count)
	}
}

// retryFailedPayments attempts to re-process failed payments
func retryFailedPayments() {
	cutoff := time.Now().Add(-1 * time.Hour)

	var count int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM payments
		 WHERE status = 'failed' AND created_at > $1`,
		cutoff,
	).Scan(&count); err != nil {
		log.Printf("Look up payments eligible for retry: %v", err)
		return
	}

	if count > 0 {
		log.Printf("Found %d failed payments eligible for retry", count)
		// In production: re-queue payment attempts via SQS
		// POST to payment-service/charge for each
	}
}

// generateDigest creates summary stats
func generateDigest() {
	var totalOrders, pendingOrders, completedOrders int
	var totalRevenue float64

	today := time.Now().UTC().Truncate(24 * time.Hour)

	if err := db.QueryRow("SELECT COUNT(*) FROM orders WHERE created_at >= $1", today).Scan(&totalOrders); err != nil {
		log.Printf("Count orders for daily digest: %v", err)
		return
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM orders WHERE status = 'pending'").Scan(&pendingOrders); err != nil {
		log.Printf("Count pending orders for daily digest: %v", err)
		return
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM orders WHERE status = 'delivered' AND updated_at >= $1", today).Scan(&completedOrders); err != nil {
		log.Printf("Count delivered orders for daily digest: %v", err)
		return
	}
	if err := db.QueryRow("SELECT COALESCE(SUM(amount), 0) FROM payments WHERE status = 'completed' AND created_at >= $1", today).Scan(&totalRevenue); err != nil {
		log.Printf("Calculate revenue for daily digest: %v", err)
		return
	}

	log.Printf("Daily digest - Orders today: %d, Pending: %d, Completed: %d, Revenue: %.2f",
		totalOrders, pendingOrders, completedOrders, totalRevenue)

	// In production: send digest via notification-service
}

// cleanupOldEvents removes old tracking/audit data
func cleanupOldEvents() {
	cutoff := time.Now().AddDate(0, 0, -90) // 90 days retention

	result, err := db.Exec("DELETE FROM order_events WHERE created_at < $1", cutoff)
	if err != nil {
		log.Printf("cleanup error: %v", err)
		return
	}

	if rows, _ := result.RowsAffected(); rows > 0 {
		log.Printf("Cleaned up %d old order events", rows)
	}
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func waitForDB() {
	for i := 0; i < 120; i++ {
		if err := db.Ping(); err == nil {
			return
		}
		log.Printf("Waiting for database... (%d/120)", i+1)
		time.Sleep(time.Second)
	}
	log.Fatal("Database not ready after 120s")
}
