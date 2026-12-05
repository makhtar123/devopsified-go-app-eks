package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
)

// Event represents a message from SQS
type Event struct {
	Type      string                 `json:"type"`
	Payload   map[string]interface{} `json:"payload"`
	Timestamp string                 `json:"timestamp"`
}

func main() {
	sqsQueue := os.Getenv("SQS_QUEUE_URL")
	if sqsQueue == "" {
		log.Fatal("SQS_QUEUE_URL is required")
	}

	// Internal service URLs for event-driven calls
	services := map[string]string{
		"inventory":    getEnv("INVENTORY_SERVICE_URL", "http://inventory-service:8082"),
		"payment":      getEnv("PAYMENT_SERVICE_URL", "http://payment-service:8083"),
		"notification": getEnv("NOTIFICATION_SERVICE_URL", "http://notification-service:8084"),
		"shipping":     getEnv("SHIPPING_SERVICE_URL", "http://shipping-service:8085"),
		"order":        getEnv("ORDER_SERVICE_URL", "http://order-service:8081"),
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		log.Fatalf("Load SQS configuration: %v", err)
	}
	if cfg.Region == "" {
		log.Fatal("AWS_REGION is required when SQS_QUEUE_URL is set")
	}
	queue := sqs.NewFromConfig(cfg)

	// Health check endpoint
	go func() {
		mux := http.NewServeMux()
		mux.HandleFunc("/livez", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "service": "worker"})
		})
		port := getEnv("HEALTH_PORT", "8090")
		log.Printf("Worker health check on :%s", port)
		if err := http.ListenAndServe(":"+port, mux); err != nil {
			log.Printf("Worker health server: %v", err)
		}
	}()

	log.Println("Worker started, polling SQS for events...")
	pollAndProcess(ctx, queue, sqsQueue, services)
}

func pollAndProcess(ctx context.Context, queue *sqs.Client, queueURL string, services map[string]string) {
	client := &http.Client{Timeout: 10 * time.Second}

	for ctx.Err() == nil {
		pollCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		result, err := queue.ReceiveMessage(pollCtx, &sqs.ReceiveMessageInput{
			QueueUrl:            aws.String(queueURL),
			WaitTimeSeconds:     20,
			MaxNumberOfMessages: 1,
			VisibilityTimeout:   90,
		})
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			log.Printf("Receive SQS message: %v", err)
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
			}
			continue
		}

		for _, msg := range result.Messages {
			id := aws.ToString(msg.MessageId)
			var event Event
			if err := json.Unmarshal([]byte(aws.ToString(msg.Body)), &event); err != nil {
				log.Printf("Decode SQS message %s: %v", id, err)
				continue
			}

			processCtx, cancel := context.WithTimeout(ctx, 75*time.Second)
			err := handleEvent(processCtx, client, services, event)
			cancel()
			if err != nil {
				log.Printf("Handle SQS message %s (%s): %v", id, event.Type, err)
				continue
			}

			deleteCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_, err = queue.DeleteMessage(deleteCtx, &sqs.DeleteMessageInput{
				QueueUrl:      aws.String(queueURL),
				ReceiptHandle: msg.ReceiptHandle,
			})
			cancel()
			if err != nil {
				log.Printf("Delete SQS message %s: %v", id, err)
				continue
			}
			log.Printf("Processed SQS message %s (%s), order_id=%v", id, event.Type, event.Payload["order_id"])
		}
	}
	log.Println("Worker stopped")
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
