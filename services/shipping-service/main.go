package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"math/rand"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	_ "github.com/lib/pq"
)

var db *sql.DB
var (
	sqsClient *sqs.Client
	queueURL  string
)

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

	db.SetMaxOpenConns(15)
	db.SetMaxIdleConns(3)
	db.SetConnMaxLifetime(5 * time.Minute)
	waitForDB()
	migrate()

	queueURL = os.Getenv("SQS_QUEUE_URL")
	if queueURL != "" {
		cfg, err := config.LoadDefaultConfig(context.Background())
		if err != nil {
			log.Fatalf("Load SQS configuration: %v", err)
		}
		if cfg.Region == "" {
			log.Fatal("AWS_REGION is required when SQS_QUEUE_URL is set")
		}
		sqsClient = sqs.NewFromConfig(cfg)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/livez", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/healthz", handleHealth)
	mux.HandleFunc("/shipments", handleShipments)
	mux.HandleFunc("/internal/shipments-once", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		createShipment(w, r)
	})
	mux.HandleFunc("/shipments/", handleShipment)
	mux.HandleFunc("/track/", handleTrack)
	mux.HandleFunc("GET /internal/orders/{id}/shipment", handleOrderShipment)
	mux.HandleFunc("/webhook", handleCarrierWebhook)

	port := getEnv("PORT", "8085")
	server := &http.Server{
		Addr:         ":" + port,
		Handler:      mux,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	go func() {
		log.Printf("Shipping service listening on :%s", port)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	<-sigChan

	log.Println("Shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("graceful shutdown error: %v", err)
	}
}

func migrate() {
	migrations := []string{
		`CREATE TABLE IF NOT EXISTS shipments (
			id SERIAL PRIMARY KEY,
			order_id INTEGER NOT NULL,
			carrier VARCHAR(50) NOT NULL,
			tracking_number VARCHAR(100) UNIQUE,
			status VARCHAR(30) NOT NULL DEFAULT 'label_created',
			recipient_name VARCHAR(255),
			address_line1 TEXT,
			address_line2 TEXT,
			city VARCHAR(100),
			postcode VARCHAR(20),
			country VARCHAR(2) DEFAULT 'GB',
			weight_kg DECIMAL(8,2),
			estimated_delivery DATE,
			shipped_at TIMESTAMP,
			delivered_at TIMESTAMP,
			created_at TIMESTAMP DEFAULT NOW(),
			updated_at TIMESTAMP DEFAULT NOW()
		)`,
		`ALTER TABLE shipments ADD COLUMN IF NOT EXISTS workflow_order_id INTEGER`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_shipments_workflow_order ON shipments(workflow_order_id)`,
		`CREATE INDEX IF NOT EXISTS idx_shipments_order ON shipments(order_id)`,
		`CREATE INDEX IF NOT EXISTS idx_shipments_tracking ON shipments(tracking_number)`,
		`CREATE TABLE IF NOT EXISTS tracking_events (
			id SERIAL PRIMARY KEY,
			shipment_id INTEGER NOT NULL REFERENCES shipments(id),
			status VARCHAR(30) NOT NULL,
			location VARCHAR(255),
			description TEXT,
			occurred_at TIMESTAMP NOT NULL,
			created_at TIMESTAMP DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_tracking_shipment ON tracking_events(shipment_id)`,
	}
	for _, m := range migrations {
		if _, err := db.Exec(m); err != nil {
			log.Fatalf("Migration failed: %v", err)
		}
	}
	log.Println("Shipping service migrations complete")
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	status := "ok"
	if err := db.Ping(); err != nil {
		status = "unhealthy"
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": status, "service": "shipping-service"})
}

func handleShipments(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		rows, err := db.Query(
			`SELECT id, order_id, carrier, tracking_number, status, recipient_name,
			        city, country, estimated_delivery, created_at
			 FROM shipments ORDER BY created_at DESC LIMIT 100`,
		)
		if err != nil {
			httpError(w, "query failed", http.StatusInternalServerError)
			return
		}
		defer func() { _ = rows.Close() }()

		type ShipmentSummary struct {
			ID                int    `json:"id"`
			OrderID           int    `json:"order_id"`
			Carrier           string `json:"carrier"`
			TrackingNumber    string `json:"tracking_number"`
			Status            string `json:"status"`
			RecipientName     string `json:"recipient_name"`
			City              string `json:"city"`
			Country           string `json:"country"`
			EstimatedDelivery string `json:"estimated_delivery,omitempty"`
			CreatedAt         string `json:"created_at"`
		}

		shipments := []ShipmentSummary{}
		for rows.Next() {
			var s ShipmentSummary
			var estDel, tracking sql.NullString
			if err := rows.Scan(&s.ID, &s.OrderID, &s.Carrier, &tracking, &s.Status, &s.RecipientName,
				&s.City, &s.Country, &estDel, &s.CreatedAt); err != nil {
				httpError(w, "query failed", http.StatusInternalServerError)
				return
			}
			if tracking.Valid {
				s.TrackingNumber = tracking.String
			}
			if estDel.Valid {
				s.EstimatedDelivery = estDel.String
			}
			shipments = append(shipments, s)
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(shipments)

	case http.MethodPost:
		createShipment(w, r)

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func createShipment(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OrderID       int     `json:"order_id"`
		Carrier       string  `json:"carrier"`
		RecipientName string  `json:"recipient_name"`
		AddressLine1  string  `json:"address_line1"`
		AddressLine2  string  `json:"address_line2"`
		City          string  `json:"city"`
		Postcode      string  `json:"postcode"`
		Country       string  `json:"country"`
		WeightKg      float64 `json:"weight_kg"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, "invalid request body", http.StatusBadRequest)
		return
	}

	if req.OrderID == 0 || req.RecipientName == "" {
		httpError(w, "order_id and recipient_name required", http.StatusBadRequest)
		return
	}

	carrier := req.Carrier
	if carrier == "" {
		carrier = "royal_mail"
	}
	country := req.Country
	if country == "" {
		country = "GB"
	}

	trackingNumber := generateTrackingNumber(carrier)
	estimatedDelivery := time.Now().AddDate(0, 0, 3+rand.Intn(5))

	var workflowOrderID *int
	if r.URL.Path == "/internal/shipments-once" {
		workflowOrderID = &req.OrderID
	}
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		httpError(w, "shipment transaction failed", http.StatusInternalServerError)
		return
	}
	defer func() { _ = tx.Rollback() }()

	var shipmentID int
	err = tx.QueryRow(
		`INSERT INTO shipments (order_id, carrier, tracking_number, recipient_name,
		 address_line1, address_line2, city, postcode, country, weight_kg, estimated_delivery, workflow_order_id)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		 ON CONFLICT (workflow_order_id) DO NOTHING RETURNING id`,
		req.OrderID, carrier, trackingNumber, req.RecipientName,
		req.AddressLine1, req.AddressLine2, req.City, req.Postcode, country,
		req.WeightKg, estimatedDelivery, workflowOrderID,
	).Scan(&shipmentID)
	if err == sql.ErrNoRows && workflowOrderID != nil {
		err = tx.QueryRow(
			"SELECT id, tracking_number, carrier, estimated_delivery FROM shipments WHERE workflow_order_id = $1",
			req.OrderID,
		).Scan(&shipmentID, &trackingNumber, &carrier, &estimatedDelivery)
		if err == nil {
			writeShipmentResult(w, http.StatusOK, shipmentID, trackingNumber, carrier, estimatedDelivery)
			return
		}
	}
	if err != nil {
		httpError(w, "failed to create shipment", http.StatusInternalServerError)
		return
	}

	if _, err := tx.Exec(
		`INSERT INTO tracking_events (shipment_id, status, location, description, occurred_at)
		 VALUES ($1, 'label_created', $2, 'Shipping label created', NOW())`,
		shipmentID, req.City,
	); err != nil {
		httpError(w, "failed to record tracking event", http.StatusInternalServerError)
		return
	}
	if err := tx.Commit(); err != nil {
		httpError(w, "failed to commit shipment", http.StatusInternalServerError)
		return
	}

	// The shipment is committed. publishEvent logs a failed publication, and the
	// creation response still identifies the stored shipment.
	_ = publishEvent(r.Context(), "shipment.created", map[string]interface{}{
		"shipment_id":     shipmentID,
		"order_id":        req.OrderID,
		"tracking_number": trackingNumber,
		"carrier":         carrier,
	})

	writeShipmentResult(w, http.StatusCreated, shipmentID, trackingNumber, carrier, estimatedDelivery)
}

func writeShipmentResult(w http.ResponseWriter, code, shipmentID int, trackingNumber, carrier string, estimatedDelivery time.Time) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"shipment_id":        shipmentID,
		"tracking_number":    trackingNumber,
		"carrier":            carrier,
		"estimated_delivery": estimatedDelivery.Format("2006-01-02"),
	})
}

func handleShipment(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/shipments/")
	if id == "" {
		httpError(w, "shipment id required", http.StatusBadRequest)
		return
	}

	var s struct {
		ID                int     `json:"id"`
		OrderID           int     `json:"order_id"`
		Carrier           string  `json:"carrier"`
		TrackingNumber    string  `json:"tracking_number"`
		Status            string  `json:"status"`
		RecipientName     string  `json:"recipient_name"`
		City              string  `json:"city"`
		Country           string  `json:"country"`
		WeightKg          float64 `json:"weight_kg"`
		EstimatedDelivery string  `json:"estimated_delivery"`
		CreatedAt         string  `json:"created_at"`
	}

	err := db.QueryRow(
		`SELECT id, order_id, carrier, tracking_number, status, recipient_name,
		        city, country, weight_kg, estimated_delivery, created_at
		 FROM shipments WHERE id = $1`,
		id,
	).Scan(&s.ID, &s.OrderID, &s.Carrier, &s.TrackingNumber, &s.Status,
		&s.RecipientName, &s.City, &s.Country, &s.WeightKg, &s.EstimatedDelivery, &s.CreatedAt)

	if err != nil {
		httpError(w, "shipment not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s)
}

func handleTrack(w http.ResponseWriter, r *http.Request) {
	tracking := strings.TrimPrefix(r.URL.Path, "/track/")
	if tracking == "" {
		httpError(w, "tracking number required", http.StatusBadRequest)
		return
	}

	var shipmentID int
	var status string
	err := db.QueryRow(
		"SELECT id, status FROM shipments WHERE tracking_number = $1",
		tracking,
	).Scan(&shipmentID, &status)
	if err != nil {
		httpError(w, "tracking number not found", http.StatusNotFound)
		return
	}

	rows, err := db.Query(
		`SELECT status, location, description, occurred_at FROM tracking_events
		 WHERE shipment_id = $1 ORDER BY occurred_at DESC`,
		shipmentID,
	)
	if err != nil {
		httpError(w, "query failed", http.StatusInternalServerError)
		return
	}
	defer func() { _ = rows.Close() }()

	type Event struct {
		Status      string `json:"status"`
		Location    string `json:"location"`
		Description string `json:"description"`
		OccurredAt  string `json:"occurred_at"`
	}

	events := []Event{}
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.Status, &e.Location, &e.Description, &e.OccurredAt); err != nil {
			httpError(w, "query failed", http.StatusInternalServerError)
			return
		}
		events = append(events, e)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"tracking_number": tracking,
		"current_status":  status,
		"events":          events,
	})
}

func handleOrderShipment(w http.ResponseWriter, r *http.Request) {
	orderID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || orderID <= 0 {
		httpError(w, "invalid order ID", http.StatusBadRequest)
		return
	}
	var trackingNumber string
	err = db.QueryRowContext(r.Context(),
		`SELECT COALESCE(tracking_number, '') FROM shipments WHERE order_id = $1
		 ORDER BY (workflow_order_id IS NOT NULL) DESC, id DESC LIMIT 1`, orderID,
	).Scan(&trackingNumber)
	if err == sql.ErrNoRows {
		httpError(w, "shipment not found", http.StatusNotFound)
		return
	}
	if err != nil {
		httpError(w, "shipment lookup failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"tracking_number": trackingNumber})
}

func handleCarrierWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		TrackingNumber string `json:"tracking_number"`
		Status         string `json:"status"`
		Location       string `json:"location"`
		Description    string `json:"description"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, "invalid request body", http.StatusBadRequest)
		return
	}

	if req.TrackingNumber == "" || req.Status == "" {
		httpError(w, "tracking_number and status required", http.StatusBadRequest)
		return
	}
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		httpError(w, "shipment transaction failed", http.StatusInternalServerError)
		return
	}
	defer func() { _ = tx.Rollback() }()

	var shipmentID, orderID int
	var currentStatus string
	err = tx.QueryRowContext(r.Context(),
		"SELECT id, order_id, status FROM shipments WHERE tracking_number = $1 FOR UPDATE",
		req.TrackingNumber,
	).Scan(&shipmentID, &orderID, &currentStatus)
	if err == sql.ErrNoRows {
		httpError(w, "tracking number not found", http.StatusNotFound)
		return
	}
	if err != nil {
		httpError(w, "shipment lookup failed", http.StatusInternalServerError)
		return
	}

	if currentStatus != "delivered" && currentStatus != req.Status {
		_, err = tx.ExecContext(r.Context(), `
			UPDATE shipments SET status = $1::varchar, updated_at = NOW(),
			  shipped_at = CASE WHEN $1 IN ('shipped', 'in_transit', 'delivered')
			    THEN COALESCE(shipped_at, NOW()) ELSE shipped_at END,
			  delivered_at = CASE WHEN $1 = 'delivered' THEN NOW() ELSE delivered_at END
			WHERE id = $2`, req.Status, shipmentID)
		if err != nil {
			httpError(w, "failed to update shipment", http.StatusInternalServerError)
			return
		}
	}
	if currentStatus != "delivered" {
		_, err = tx.ExecContext(r.Context(),
			`INSERT INTO tracking_events (shipment_id, status, location, description, occurred_at)
			 SELECT $1::integer, $2::varchar, $3::varchar, $4::text, NOW()
			 WHERE NOT EXISTS (
			   SELECT 1 FROM (
			     SELECT status, location, description FROM tracking_events
			     WHERE shipment_id = $1 ORDER BY id DESC LIMIT 1
			   ) AS previous
			   WHERE previous.status = $2 AND previous.location IS NOT DISTINCT FROM $3
			     AND previous.description IS NOT DISTINCT FROM $4
			 )`,
			shipmentID, req.Status, req.Location, req.Description,
		)
		if err != nil {
			httpError(w, "failed to record tracking event", http.StatusInternalServerError)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		httpError(w, "failed to commit tracking update", http.StatusInternalServerError)
		return
	}

	// Republish on webhook retries, even if the status was already stored.
	eventStatus := req.Status
	if currentStatus == "delivered" {
		eventStatus = "delivered"
	}
	if err := publishEvent(r.Context(), "shipment."+eventStatus, map[string]interface{}{
		"shipment_id":     shipmentID,
		"order_id":        orderID,
		"tracking_number": req.TrackingNumber,
		"status":          eventStatus,
		"location":        req.Location,
	}); err != nil {
		httpError(w, "failed to publish carrier update", http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "accepted"})
}

func generateTrackingNumber(carrier string) string {
	prefix := "RM"
	switch carrier {
	case "dpd":
		prefix = "DPD"
	case "hermes":
		prefix = "EVR"
	case "ups":
		prefix = "1Z"
	}
	return fmt.Sprintf("%s%d%d", prefix, time.Now().UnixNano(), rand.Intn(100000))
}

func publishEvent(ctx context.Context, eventType string, payload map[string]interface{}) error {
	if sqsClient == nil {
		log.Printf("SQS publishing disabled: event=%s order_id=%v",
			eventType, payload["order_id"])
		return nil
	}

	event := map[string]interface{}{
		"type":      eventType,
		"payload":   payload,
		"timestamp": time.Now().UTC().Format(time.RFC3339),
	}

	body, err := json.Marshal(event)
	if err != nil {
		log.Printf("Encode SQS event %s for order %v: %v",
			eventType, payload["order_id"], err)
		return err
	}

	sendCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	result, err := sqsClient.SendMessage(sendCtx, &sqs.SendMessageInput{
		QueueUrl:    aws.String(queueURL),
		MessageBody: aws.String(string(body)),
	})
	if err != nil {
		log.Printf("Send SQS event %s for order %v: %v",
			eventType, payload["order_id"], err)
		return err
	}

	log.Printf("Published SQS event: type=%s order_id=%v message_id=%s",
		eventType, payload["order_id"], aws.ToString(result.MessageId))
	return nil
}

func httpError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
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
