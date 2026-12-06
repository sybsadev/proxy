package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProxyForwardsRequestAndLogsRoute(t *testing.T) {
	// Подменяем транспорт для проверки исходящего запроса без открытия порта.
	originalTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = originalTransport })
	http.DefaultTransport = testRoundTripper(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		if r.Method != http.MethodPost || r.URL.String() != "http://orders.test/orders/42?dry_run=1" {
			t.Errorf("upstream request = %s %s", r.Method, r.URL)
		}
		if r.Header.Get("Content-Type") != "application/json" || string(body) != `{"count":2}` {
			t.Errorf("upstream content type = %q, body = %q", r.Header.Get("Content-Type"), body)
		}
		return &http.Response{
			StatusCode: http.StatusCreated,
			Header:     http.Header{"X-Upstream": {"orders"}},
			Body:       io.NopCloser(strings.NewReader("created")),
		}, nil
	})

	var logs bytes.Buffer
	server := &Server{
		logger: slog.New(slog.NewJSONHandler(&logs, nil)),
		mux:    http.NewServeMux(),
	}
	if err := server.mountProxy("/api/orders", "http://orders.test/orders"); err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodPost, "/api/orders/42?dry_run=1", strings.NewReader(`{"count":2}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.mux.ServeHTTP(response, request)

	if response.Code != http.StatusCreated || response.Header().Get("X-Upstream") != "orders" || response.Body.String() != "created" {
		t.Fatalf("proxy response = %d, headers = %v, body = %q", response.Code, response.Header(), response.Body.String())
	}

	var event struct {
		Route         string
		Method        string
		Path          string
		Body          string
		BodyTruncated bool `json:"body_truncated"`
	}
	if err := json.Unmarshal(logs.Bytes(), &event); err != nil {
		t.Fatal(err)
	}
	if event.Route != "/api/orders" || event.Method != http.MethodPost || event.Path != "/api/orders/42" || event.Body != `{"count":2}` || event.BodyTruncated {
		t.Fatalf("unexpected log event: %+v", event)
	}
}

func TestMountProxyRejectsInvalidAddress(t *testing.T) {
	for _, address := range []string{"", "/orders", "ftp://localhost/orders", "http://localhost:bad/orders"} {
		t.Run(address, func(t *testing.T) {
			server := &Server{mux: http.NewServeMux()}
			if err := server.mountProxy("/api/orders", address); err == nil {
				t.Fatalf("expected an error for %q", address)
			}
		})
	}
}

type testRoundTripper func(*http.Request) (*http.Response, error)

func (f testRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestProxyRequestLimitsLoggedBody(t *testing.T) {
	body := strings.Repeat("x", maxLoggedBodyBytes+17)
	var logs bytes.Buffer
	server := &Server{logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		content, err := io.ReadAll(r.Body)
		if err != nil || string(content) != body {
			t.Fatalf("upstream body length = %d, want %d, error = %v", len(content), len(body), err)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	request := httptest.NewRequest(http.MethodPost, "/api/orders", strings.NewReader(body))
	server.proxyRequest(httptest.NewRecorder(), request, "/api/orders", upstream)

	var event struct {
		Body          string
		BodyTruncated bool `json:"body_truncated"`
	}
	if err := json.Unmarshal(logs.Bytes(), &event); err != nil {
		t.Fatal(err)
	}
	if event.Body != body[:maxLoggedBodyBytes] || !event.BodyTruncated {
		t.Fatalf("logged body has %d bytes, truncated = %v", len(event.Body), event.BodyTruncated)
	}
}
