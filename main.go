package main

import (
	"bytes"
	"context"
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

func inference(upstream *url.URL, upstreamKey string, parallel int) http.Handler {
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
			response.Header.Set("Cache-Control", "no-store")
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
		key, hash, err := token("jet_")
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("API key: %s\nSHA-256: %x\n", key, hash)
		return
	}

	upstream, err := url.Parse(env("UPSTREAM_URL", "http://127.0.0.1:18080"))
	if err != nil || (upstream.Scheme != "http" && upstream.Scheme != "https") ||
		upstream.Hostname() == "" || upstream.User != nil || upstream.RawQuery != "" ||
		(upstream.Path != "" && upstream.Path != "/") || upstream.Fragment != "" {
		log.Fatal("UPSTREAM_URL must be an HTTP(S) origin without a path or credentials")
	}
	db, err := openStore(env("DATABASE_PATH", "/data/service.sqlite"))
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	if err := db.bootstrap(env("ADMIN_USERNAME", "admin"), os.Getenv("ADMIN_PASSWORD_FILE")); err != nil {
		log.Fatal(err)
	}
	if len(os.Args) > 1 {
		if len(os.Args) != 5 || os.Args[1] != "import-key" {
			log.Fatal("usage: gateway import-key USER LABEL SHA256")
		}
		hash, err := hex.DecodeString(os.Args[4])
		if err != nil || len(hash) != sha256.Size {
			log.Fatal("invalid SHA-256 digest")
		}
		err = db.change("operator", "Imported legacy key for "+os.Args[2],
			"INSERT INTO keys(user_id,label,prefix,digest) SELECT id,?,'legacy',? FROM users WHERE name=? AND active=1",
			os.Args[3], hash, os.Args[2])
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println("Legacy key imported")
		return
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
		Handler:           serviceRoutes(db, inference(upstream, upstreamKey, parallel), os.Getenv("PUBLIC_URL")),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       20 * time.Second,
		IdleTimeout:       60 * time.Second,
		WriteTimeout:      11 * time.Minute,
		MaxHeaderBytes:    16 << 10,
	}
	log.Printf("Listening on %s", server.Addr)
	log.Fatal(server.ListenAndServe())
}
