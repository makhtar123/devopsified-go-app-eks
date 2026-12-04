package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"
	"github.com/golang-jwt/jwt/v5"
)

func setUpGateway(t *testing.T) {
	t.Helper()
	oldSecret, oldRoutes, oldRedis := jwtSecret, routes, redisClient
	jwtSecret = []byte("gateway-test-signing-key")
	routes = map[string]string{}
	redisClient = nil
	t.Cleanup(func() {
		jwtSecret, routes, redisClient = oldSecret, oldRoutes, oldRedis
	})
}

func registerCustomer(t *testing.T) string {
	t.Helper()
	resp := httptest.NewRecorder()
	handleRegister(resp, httptest.NewRequest(http.MethodPost, "/auth/register",
		strings.NewReader(`{"email":"customer@example.test","password":"test-password"}`)))
	var body struct{ Token string }
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || resp.Code != http.StatusCreated || body.Token == "" {
		t.Fatalf("registration status = %d, token present = %t, decode error = %v", resp.Code, body.Token != "", err)
	}
	return body.Token
}

func TestGatewayProxiesRegisteredCustomer(t *testing.T) {
	setUpGateway(t)
	token := registerCustomer(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RequestURI() != "/42?detail=true" {
			t.Errorf("upstream request = %s %s", r.Method, r.URL.RequestURI())
		}
		if email, role := r.Header.Get("X-User-Email"), r.Header.Get("X-User-Role"); email != "customer@example.test" || role != "customer" {
			t.Errorf("forwarded identity = %q (%q)", email, role)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer upstream.Close()
	routes["/api/orders"] = upstream.URL
	req := httptest.NewRequest(http.MethodGet, "/api/orders/42?detail=true", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp := httptest.NewRecorder()
	handleProxy(resp, req)
	if resp.Code != http.StatusAccepted {
		t.Fatalf("expected upstream status 202, got %d: %s", resp.Code, resp.Body)
	}
}

func TestGatewayRejectsInvalidCredentials(t *testing.T) {
	setUpGateway(t)
	expired := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "customer@example.test", "exp": time.Unix(1, 0).Unix(),
	})
	expiredToken, err := expired.SignedString(jwtSecret)
	if err != nil {
		t.Fatal(err)
	}
	foreign := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "customer@example.test", "exp": time.Now().Add(time.Hour).Unix(),
	})
	foreignToken, err := foreign.SignedString([]byte("different-test-signing-key"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, bearer string
	}{
		{"missing", ""},
		{"malformed", "Bearer invalid"},
		{"expired", "Bearer " + expiredToken},
		{"wrong signing key", "Bearer " + foreignToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
			req.Header.Set("Authorization", tc.bearer)
			resp := httptest.NewRecorder()
			handleProxy(resp, req)
			if resp.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401: %s", resp.Code, resp.Body)
			}
		})
	}
	resp := httptest.NewRecorder()
	handleRegister(resp, httptest.NewRequest(http.MethodPost, "/auth/register", strings.NewReader(`{"email":"customer@example.test"}`)))
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("registration without password: status = %d, want 400", resp.Code)
	}
}

func TestRegistrationRequiresPassword(t *testing.T) {
	setUpGateway(t)
	resp := httptest.NewRecorder()
	handleRegister(resp, httptest.NewRequest(http.MethodPost, "/auth/register",
		strings.NewReader(`{"email":"customer@example.test"}`)))
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", resp.Code, resp.Body)
	}
}

func TestGatewayReportsUnavailableUpstream(t *testing.T) {
	setUpGateway(t)
	// An in-process proxy returns a dial error instead of depending on a free port.
	oldTransport := http.DefaultTransport
	http.DefaultTransport = errorTransport{}
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	routes["/api/orders"] = "http://orders.test"
	req := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
	req.Header.Set("Authorization", "Bearer "+registerCustomer(t))
	resp := httptest.NewRecorder()
	handleProxy(resp, req)
	if resp.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502: %s", resp.Code, resp.Body)
	}
}

type errorTransport struct{}

func (errorTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("upstream unavailable")
}

func TestGatewayRateLimit(t *testing.T) {
	setUpGateway(t)
	server := miniredis.RunT(t)
	redisClient = redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = redisClient.Close() })
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	routes["/api/orders"] = upstream.URL

	token := registerCustomer(t)
	send := func() int {
		req := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp := httptest.NewRecorder()
		handleProxy(resp, req)
		return resp.Code
	}
	for i := 1; i <= 100; i++ {
		if got := send(); got != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", i, got)
		}
	}
	if got := send(); got != http.StatusTooManyRequests {
		t.Fatalf("request above limit status = %d, want 429", got)
	}
	server.FastForward(time.Minute)
	if got := send(); got != http.StatusOK {
		t.Fatalf("request after reset status = %d, want 200", got)
	}
}
