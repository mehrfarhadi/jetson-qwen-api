package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

func apiError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
		"message": message,
		"type":    "gateway_error",
	}})
}

func loadKeys(path string) (map[[sha256.Size]byte]bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	keys := make(map[[sha256.Size]byte]bool)
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("invalid key entry on line %d", i+1)
		}
		digest, err := hex.DecodeString(fields[1])
		if err != nil || len(digest) != sha256.Size {
			return nil, fmt.Errorf("invalid key digest on line %d", i+1)
		}
		keys[[sha256.Size]byte(digest)] = true
	}
	return keys, nil
}

func gateway(upstream *url.URL, upstreamKey string, keys map[[sha256.Size]byte]bool, parallel int) http.Handler {
	slots := make(chan struct{}, parallel)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	proxy := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(upstream)
			req.Out.Header = make(http.Header)
			for _, name := range []string{"Content-Type", "Accept"} {
				if value := req.In.Header.Get(name); value != "" {
					req.Out.Header.Set(name, value)
				}
			}
			if upstreamKey != "" {
				req.Out.Header.Set("Authorization", "Bearer "+upstreamKey)
			}
		},
		ModifyResponse: func(response *http.Response) error {
			if response.StatusCode >= 300 && response.StatusCode < 400 {
				return errors.New("upstream returned a redirect")
			}
			response.Header.Del("Set-Cookie")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("upstream request failed: %v", err)
			if errors.Is(err, context.DeadlineExceeded) {
				apiError(w, http.StatusGatewayTimeout, "Model request timed out")
				return
			}
			apiError(w, http.StatusBadGateway, "Model server unavailable")
		},
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path == "/healthz" && r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		authorization := strings.Fields(r.Header.Get("Authorization"))
		if len(authorization) != 2 || !strings.EqualFold(authorization[0], "Bearer") ||
			!keys[sha256.Sum256([]byte(authorization[1]))] {
			w.Header().Set("WWW-Authenticate", "Bearer")
			apiError(w, http.StatusUnauthorized, "Missing or invalid API key")
			return
		}

		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			w.Header().Set("Retry-After", "5")
			apiError(w, http.StatusTooManyRequests, "Model is busy")
			return
		}

		switch {
		case r.URL.Path == "/v1/models" && r.Method == http.MethodGet:
			r.Body = nil
			r.ContentLength = 0
		case r.URL.Path == "/v1/chat/completions" && r.Method == http.MethodPost:
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
			if err != nil {
				var tooLarge *http.MaxBytesError
				if errors.As(err, &tooLarge) {
					apiError(w, http.StatusRequestEntityTooLarge, "Request body exceeds 1 MiB")
					return
				}
				apiError(w, http.StatusBadRequest, "Could not read request body")
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
		default:
			apiError(w, http.StatusNotFound, "Endpoint not found")
			return
		}
		r.TransferEncoding = nil
		r.Trailer = nil
		r.URL.RawPath = ""
		r.URL.RawQuery = ""
		r.URL.ForceQuery = false

		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
		defer cancel()
		proxy.ServeHTTP(w, r.WithContext(ctx))
	})
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "generate-key" {
		var random [32]byte
		if _, err := rand.Read(random[:]); err != nil {
			log.Fatal(err)
		}
		key := "jet_" + hex.EncodeToString(random[:])
		fmt.Printf("API key: %s\nSHA-256: %x\n", key, sha256.Sum256([]byte(key)))
		return
	}

	upstream, err := url.Parse(env("UPSTREAM_URL", "http://127.0.0.1:18080"))
	if err != nil || (upstream.Scheme != "http" && upstream.Scheme != "https") ||
		upstream.Hostname() == "" || upstream.User != nil || upstream.RawQuery != "" ||
		(upstream.Path != "" && upstream.Path != "/") || upstream.Fragment != "" {
		log.Fatal("UPSTREAM_URL must be an HTTP(S) origin without a path or credentials")
	}
	keys, err := loadKeys(env("KEY_FILE", "/config/keys.txt"))
	if err != nil {
		log.Fatal(err)
	}

	var upstreamKey string
	if path := os.Getenv("UPSTREAM_KEY_FILE"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			log.Fatal(err)
		}
		upstreamKey = strings.TrimSpace(string(data))
	}

	parallel, err := strconv.Atoi(env("MAX_CONCURRENT", "1"))
	if err != nil || parallel < 1 {
		log.Fatal("MAX_CONCURRENT must be a positive integer")
	}

	server := &http.Server{
		Addr:              env("LISTEN_ADDR", "127.0.0.1:18081"),
		Handler:           gateway(upstream, upstreamKey, keys, parallel),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       20 * time.Second,
		IdleTimeout:       60 * time.Second,
		WriteTimeout:      11 * time.Minute,
		MaxHeaderBytes:    16 << 10,
	}
	log.Printf("Listening on %s with %d API keys", server.Addr, len(keys))
	log.Fatal(server.ListenAndServe())
}
