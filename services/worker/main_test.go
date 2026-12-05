package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
)

type sqsHTTPClient func(*http.Request) (*http.Response, error)

func (f sqsHTTPClient) Do(r *http.Request) (*http.Response, error) { return f(r) }

func TestPollAndProcessAcknowledgesOnlySuccessfulMessages(t *testing.T) {
	const validEvent = `{"type":"shipment.created","payload":{"order_id":42}}`
	for _, tc := range []struct {
		name, event string
		orderStatus int
		wantCalls   int32
		wantDeleted []string
	}{
		{"handled", validEvent, http.StatusOK, 1, []string{"receipt-42"}},
		{"failed handler", validEvent, http.StatusServiceUnavailable, 1, nil},
		{"malformed message", `{"payload":`, http.StatusOK, 0, nil},
		{"missing order ID", `{"type":"shipment.created","payload":{}}`, http.StatusOK, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var orderCalls atomic.Int32
			orders := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				orderCalls.Add(1)
				if r.Method != http.MethodGet || r.URL.Path != "/42" {
					t.Errorf("order request = %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tc.orderStatus)
				if tc.orderStatus == http.StatusOK {
					_, _ = io.WriteString(w, `{"id":42,"status":"processing"}`)
				}
			}))
			defer orders.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			const queueURL = "https://sqs.test/orders"
			var receives int
			var deleted []string
			queue := sqs.New(sqs.Options{
				Region: "us-east-2", Credentials: aws.AnonymousCredentials{}, Retryer: aws.NopRetryer{},
				HTTPClient: sqsHTTPClient(func(r *http.Request) (*http.Response, error) {
					defer func() { _ = r.Body.Close() }()
					var request struct{ QueueUrl, ReceiptHandle string }
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Fatal(err)
					}
					if request.QueueUrl != queueURL {
						t.Errorf("queue URL = %q, want %q", request.QueueUrl, queueURL)
					}
					body := "{}"
					switch operation := r.Header.Get("X-Amz-Target"); operation {
					case "AmazonSQS.ReceiveMessage":
						receives++
						if receives > 1 {
							// The next poll shuts down the loop once the single fixture has been processed.
							cancel()
							return nil, context.Canceled
						}
						event, err := json.Marshal(tc.event)
						if err != nil {
							t.Fatal(err)
						}
						body = fmt.Sprintf(`{"Messages":[{"Body":%s,"MessageId":"message-42","ReceiptHandle":"receipt-42"}]}`, event)
					case "AmazonSQS.DeleteMessage":
						deleted = append(deleted, request.ReceiptHandle)
					default:
						t.Fatalf("unexpected queue operation %q", operation)
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
				}),
			})
			pollAndProcess(ctx, queue, queueURL, map[string]string{"order": orders.URL})
			if got := orderCalls.Load(); got != tc.wantCalls || !slices.Equal(deleted, tc.wantDeleted) {
				t.Fatalf("order calls = %d (want %d), deleted = %v (want %v)", got, tc.wantCalls, deleted, tc.wantDeleted)
			}
		})
	}
}
