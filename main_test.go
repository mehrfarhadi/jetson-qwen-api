package main

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestGateway(t *testing.T) {
	const clientKey = "test-client-key"
	const upstreamKey = "test-upstream-key"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+upstreamKey ||
			r.Header.Get("Cookie") != "" || r.URL.RawQuery != "" {
			t.Error("unexpected header or query reached upstream")
		}
		switch r.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"qwen"}]}`)
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.Copy(w, r.Body)
		default:
			t.Errorf("unexpected upstream path %s", r.URL.Path)
		}
	}))
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	handler := configuredTestService(t, target, upstreamKey, clientKey)

	cases := []struct {
		name     string
		method   string
		path     string
		key      string
		body     string
		status   int
		response string
	}{
		{"health", "GET", "/healthz", "", "", 204, ""},
		{"missing key", "GET", "/v1/models", "", "", 401, ""},
		{"invalid key", "GET", "/v1/models", "invalid", "", 401, ""},
		{"model list", "GET", "/v1/models?ignored=true", clientKey, "", 200, `"id":"qwen"`},
		{"chat", "POST", "/v1/chat/completions", clientKey, `{"model":"qwen"}`, 200, `"model":"qwen"`},
		{"other endpoint", "POST", "/api/pull", clientKey, "", 404, ""},
		{"oversized prompt", "POST", "/v1/chat/completions", clientKey, strings.Repeat("x", (1<<20)+1), 413, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			if tc.key != "" {
				req.Header.Set("Authorization", "Bearer "+tc.key)
			}
			req.Header.Set("Cookie", "private=value")
			result := httptest.NewRecorder()
			handler.ServeHTTP(result, req)
			if result.Code != tc.status || !strings.Contains(result.Body.String(), tc.response) {
				t.Errorf("received status %d, want %d and %q in response", result.Code, tc.status, tc.response)
			}
		})
	}

	upstream.Close()
	req := httptest.NewRequest("GET", "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+clientKey)
	req.Header.Set("Accept", "application/json")
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, req)
	if result.Code != 502 {
		t.Errorf("unavailable upstream returned %d, want 502", result.Code)
	}
}

func TestStreamingHoldsConcurrencySlot(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	const key = "test-key"
	server := httptest.NewServer(configuredTestService(t, target, "", key))
	defer server.Close()
	client := &http.Client{Timeout: 5 * time.Second}

	req, err := http.NewRequest("POST", server.URL+"/v1/chat/completions", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	stream := bufio.NewReader(response.Body)
	if line, err := stream.ReadString('\n'); line != "data: first\n" || err != nil {
		t.Fatalf("first streaming event: %q, %v", line, err)
	}

	busy := httptest.NewRecorder()
	busyRequest := httptest.NewRequest("GET", "/v1/models", nil)
	busyRequest.Header.Set("Authorization", "Bearer "+key)
	server.Config.Handler.ServeHTTP(busy, busyRequest)
	if busy.Code != 429 {
		t.Errorf("concurrent request returned %d, want 429", busy.Code)
	}

	close(release)
	remaining, err := io.ReadAll(stream)
	if err != nil || !strings.Contains(string(remaining), "data: [DONE]") {
		t.Errorf("final streaming event: %q, %v", remaining, err)
	}
}

func configuredTestService(t *testing.T, target *url.URL, upstreamKey, apiKey string) http.Handler {
	t.Helper()
	db, err := openStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec("INSERT INTO users(id,name,role) VALUES(1,'test','user')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO keys(user_id,label,prefix,digest) VALUES(1,'test','test',?)", digest(apiKey)); err != nil {
		t.Fatal(err)
	}
	return serviceRoutes(db, inference(target, upstreamKey, 1), "")
}
