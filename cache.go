package main

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const cacheEntryLimit = 1 << 20

type cachedReply struct {
	key         [sha256.Size]byte
	contentType string
	body        []byte
	expires     time.Time
}

type responseCache struct {
	mu      sync.Mutex
	items   map[[sha256.Size]byte]*list.Element
	pending map[[sha256.Size]byte]chan struct{}
	lru     list.List
	bytes   int
}

func newCache() *responseCache {
	return &responseCache{
		items:   make(map[[sha256.Size]byte]*list.Element),
		pending: make(map[[sha256.Size]byte]chan struct{}),
	}
}

func (c *responseCache) remove(item *list.Element) {
	value := item.Value.(cachedReply)
	delete(c.items, value.key)
	c.bytes -= len(value.body)
	c.lru.Remove(item)
}

func (c *responseCache) claim(key [sha256.Size]byte) (cachedReply, bool, <-chan struct{}, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if item := c.items[key]; item != nil {
		reply := item.Value.(cachedReply)
		if time.Now().Before(reply.expires) {
			c.lru.MoveToFront(item)
			return reply, true, nil, false
		}
		c.remove(item)
	}
	if signal := c.pending[key]; signal != nil {
		return cachedReply{}, false, signal, false
	}
	if len(c.pending) >= 128 {
		return cachedReply{}, false, nil, false
	}
	c.pending[key] = make(chan struct{})
	return cachedReply{}, false, nil, true
}

func (c *responseCache) finish(key [sha256.Size]byte, reply *cachedReply) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if reply != nil {
		for c.lru.Len() >= 512 || c.bytes+len(reply.body) > 32<<20 {
			c.remove(c.lru.Back())
		}
		c.items[key] = c.lru.PushFront(*reply)
		c.bytes += len(reply.body)
	}
	close(c.pending[key])
	delete(c.pending, key)
}

type observedReply struct {
	http.ResponseWriter
	code    int
	capture bool
	body    []byte
}

func (w *observedReply) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *observedReply) WriteHeader(code int) {
	if w.code != 0 {
		return
	}
	if code >= 200 {
		w.code = code
		contentType, _, _ := mime.ParseMediaType(w.Header().Get("Content-Type"))
		w.capture = w.capture && code == 200 && contentType == "application/json" && w.Header().Get("Content-Encoding") == ""
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *observedReply) Write(data []byte) (int, error) {
	if w.code == 0 {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(data)
	if w.capture {
		if err != nil || n != len(data) || len(w.body)+n > cacheEntryLimit {
			w.capture, w.body = false, nil
		} else {
			w.body = append(w.body, data[:n]...)
		}
	}
	return n, err
}

func (c *responseCache) serve(w *observedReply, r *http.Request, user int64, upstream http.Handler) {
	var body []byte
	ttl := 30 * time.Second
	optIn := r.Method == http.MethodPost && r.Header.Get("X-Cache-Mode") == "allow"
	if optIn {
		var err error
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				apiError(w, http.StatusRequestEntityTooLarge, "Request body exceeds 1 MiB")
			} else {
				apiError(w, http.StatusBadRequest, "Could not read request body")
			}
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var options struct {
			Stream bool `json:"stream"`
		}
		contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		optIn = contentType == "application/json" && json.Unmarshal(body, &options) == nil && !options.Stream
		ttl = 5 * time.Minute
	}

	if !optIn && r.Method != http.MethodGet {
		w.Header().Set("X-Cache", "BYPASS")
		upstream.ServeHTTP(w, r)
		return
	}
	fingerprint := sha256.New()
	for _, part := range []string{strconv.FormatInt(user, 10), r.URL.Path, r.Header.Get("Accept"), r.Header.Get("Content-Type")} {
		io.WriteString(fingerprint, part)
		fingerprint.Write([]byte{0})
	}
	fingerprint.Write(body)
	var key [sha256.Size]byte
	fingerprint.Sum(key[:0])

	for {
		reply, hit, wait, leader := c.claim(key)
		if hit {
			w.Header().Set("X-Cache", "HIT")
			w.Header().Set("Content-Type", reply.contentType)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(reply.body)
			return
		}
		if wait != nil {
			select {
			case <-wait:
				continue
			case <-r.Context().Done():
				return
			}
		}
		if leader {
			var result *cachedReply
			defer func() { c.finish(key, result) }()
			w.capture = true
			w.Header().Set("X-Cache", "MISS")
			upstream.ServeHTTP(w, r)
			if w.capture && json.Valid(w.body) {
				result = &cachedReply{key, w.Header().Get("Content-Type"), w.body, time.Now().Add(ttl)}
			}
			return
		}
		w.Header().Set("X-Cache", "BYPASS")
		upstream.ServeHTTP(w, r)
		return
	}
}

func inferenceAPI(db *store, upstream http.Handler) http.Handler {
	cache := newCache()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "sandbox")
		parts := strings.Fields(r.Header.Get("Authorization"))
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
			rejectAPIKey(w)
			return
		}
		user, err := db.authenticated(r.Context(), "keys", parts[1])
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			apiError(w, http.StatusServiceUnavailable, "Account store unavailable")
			return
		}
		if err != nil {
			rejectAPIKey(w)
			return
		}

		if !((r.URL.Path == "/v1/models" && r.Method == http.MethodGet) ||
			(r.URL.Path == "/v1/chat/completions" && r.Method == http.MethodPost)) {
			apiError(w, http.StatusNotFound, "Endpoint not found")
			return
		}
		allow, err := db.allow(r.Context(), user.ID)
		if err != nil {
			apiError(w, http.StatusServiceUnavailable, "Account store unavailable")
			return
		}
		if !allow {
			w.Header().Set("Retry-After", strconv.Itoa(60-time.Now().Second()))
			apiError(w, http.StatusTooManyRequests, "Account request limit reached")
			return
		}

		observed := &observedReply{ResponseWriter: w}
		defer func() {
			if err := db.usage(user.ID, observed.Header().Get("X-Cache") == "HIT", observed.code == 0 || observed.code >= 400); err != nil {
				log.Printf("record API usage: %v", err)
			}
		}()
		cache.serve(observed, r, user.ID, upstream)
	})
}

func rejectAPIKey(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	apiError(w, http.StatusUnauthorized, "Missing or invalid API key")
}
