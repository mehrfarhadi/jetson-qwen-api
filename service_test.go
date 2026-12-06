package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestManagedService(t *testing.T) {
	path := filepath.Join(t.TempDir(), "service.sqlite")
	db, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	hash, err := passwordHash("admin-password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO users(name,role,password) VALUES('admin','admin',?)", hash); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int64
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/v1/chat/completions" && r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"test"}`)
	})
	server := httptest.NewTLSServer(serviceRoutes(db, upstream, "https://api.example.test"))
	defer server.Close()

	browser := func() *http.Client {
		client := *server.Client()
		client.Jar, _ = cookiejar.New(nil)
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		return &client
	}
	admin, user := browser(), browser()
	form := func(client *http.Client, path string, fields url.Values, want int) string {
		t.Helper()
		response, err := client.PostForm(server.URL+path, fields)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		if response.StatusCode != want {
			t.Fatalf("%s: got %d, want %d", path, response.StatusCode, want)
		}
		return string(body)
	}
	form(admin, "/login", url.Values{"username": {"admin"}, "password": {"admin-password"}}, 303)
	body := form(admin, "/admin", url.Values{"action": {"create"}, "username": {"alice"}, "rpm": {"30"}}, 200)
	find := func(pattern, body string) string {
		t.Helper()
		match := regexp.MustCompile(pattern).FindStringSubmatch(body)
		if len(match) != 2 {
			t.Fatalf("credential pattern %s missing from UI", pattern)
		}
		return match[1]
	}
	invite := find(`/invite\?token=([a-f0-9]{64})`, body)
	form(user, "/invite", url.Values{"token": {invite}, "password": {"alice-password"}}, 303)
	form(user, "/invite", url.Values{"token": {invite}, "password": {"alice-password"}}, 400)
	form(user, "/login", url.Values{"username": {"alice"}, "password": {"alice-password"}}, 303)
	form(user, "/admin", url.Values{"action": {"issue"}, "id": {"2"}, "label": {"forbidden"}}, 403)

	req, err := http.NewRequest("POST", server.URL+"/admin", strings.NewReader("action=disable&id=2"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://foreign.example")
	response, err := admin.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 403 {
		t.Fatalf("cross-origin form status %d", response.StatusCode)
	}

	issue := func(id, label string) string {
		t.Helper()
		html := form(admin, "/admin", url.Values{"action": {"issue"}, "id": {id}, "label": {label}}, 200)
		return find(`<code>(jet_[a-f0-9]{64})</code>`, html)
	}
	aliceKey, otherKey := issue("2", "alice app"), issue("1", "other account")
	api := func(key, path, method, payload, mode, accept string, want int) string {
		t.Helper()
		req, err := http.NewRequest(method, server.URL+path, strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Cache-Mode", mode)
		req.Header.Set("Accept", accept)
		response, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != want {
			t.Fatalf("%s: got %d, want %d", path, response.StatusCode, want)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		return response.Header.Get("X-Cache")
	}
	chat := func(key, mode, payload, accept string) string {
		return api(key, "/v1/chat/completions", "POST", payload, mode, accept, 200)
	}
	const prompt = `{"model":"test","messages":[]}`
	if chat(aliceKey, "allow", prompt, "") != "MISS" || chat(aliceKey, "allow", prompt, "") != "HIT" {
		t.Fatal("identical cacheable responses did not hit cache")
	}
	if chat(otherKey, "allow", prompt, "") != "MISS" {
		t.Fatal("cache crossed accounts")
	}
	if chat(aliceKey, "", prompt, "") != "BYPASS" {
		t.Fatal("ordinary request was cached")
	}
	if chat(aliceKey, "allow", `{"stream":true}`, "text/event-stream") != "BYPASS" {
		t.Fatal("stream was cached")
	}
	if calls.Load() != 4 {
		t.Fatalf("got %d upstream calls, want 4", calls.Load())
	}
	form(admin, "/admin", url.Values{"action": {"revoke"}, "id": {"1"}}, 303)
	api(aliceKey, "/v1/chat/completions", "POST", prompt, "allow", "", 401)
	form(admin, "/admin", url.Values{"action": {"limit"}, "id": {"1"}, "rpm": {"1"}}, 303)
	api(otherKey, "/v1/models", "GET", "", "", "", 429)

	form(admin, "/admin", url.Values{"action": {"disable"}, "id": {"2"}}, 303)
	form(admin, "/admin", url.Values{"action": {"enable"}, "id": {"2"}}, 303)
	response, err = user.Get(server.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 303 || response.Header.Get("Location") != "/login" {
		t.Fatal("a disabled user session became valid on re-enable")
	}

	reopened, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var hits int
	if err := reopened.QueryRow("SELECT hits FROM users WHERE name='alice'").Scan(&hits); err != nil || hits != 1 {
		t.Fatalf("persisted cache hits = %d, error = %v", hits, err)
	}
}

func TestCacheCoalescesConcurrentRequests(t *testing.T) {
	cache := newCache()
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int64
	upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[]}`)
	})
	finished := make(chan string, 2)
	request := func() {
		w := httptest.NewRecorder()
		cache.serve(&observedReply{ResponseWriter: w}, httptest.NewRequest("GET", "/v1/models", nil), 7, upstream)
		finished <- w.Header().Get("X-Cache")
	}
	go request()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("leader did not start")
	}
	go request()
	close(release)
	var missed, hit bool
	for range 2 {
		select {
		case status := <-finished:
			missed = missed || status == "MISS"
			hit = hit || status == "HIT"
		case <-time.After(5 * time.Second):
			t.Fatal("cache request did not finish")
		}
	}
	if !missed || !hit || calls.Load() != 1 {
		t.Fatalf("hit=%t miss=%t calls=%d", hit, missed, calls.Load())
	}
}
