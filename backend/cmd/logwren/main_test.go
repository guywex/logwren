package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"logwren/internal/auth"
	"logwren/internal/config"
	"logwren/internal/pipeline"
	"logwren/internal/store"
)

// Every route must be protected, apart from the few that are public on purpose.
func TestAccess(t *testing.T) {
	db, err := store.Open(t.Context(), store.Options{Dir: t.TempDir(), MaxBytes: 1 << 30, Retention: time.Hour, MemoryLimitMB: 256})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	creds := auth.Credentials{Password: "the-password", IngestKey: "the-ingest-key"}
	guard, err := auth.New(creds, t.TempDir(), fromProxy(config.Config{}))
	if err != nil {
		t.Fatal(err)
	}
	h := routes(config.Config{Retention: time.Hour}, guard, db, pipeline.New(db, pipeline.Options{MaxChunkBytes: 1 << 20}))

	const event = `{"service_name":"a","message":"m","trace_id":"t","duration_ms":1}`
	for _, tc := range []struct {
		request             string
		anyone, user, agent int // status without, with the password, with the ingest key
	}{
		{"GET /healthz", 200, 200, 200},
		{"GET /v1/session", 200, 200, 200},
		{"GET /v1/stats", 401, 200, 403},
		{"GET /v1/services", 401, 200, 403},
		{"GET /v1/overview", 401, 200, 403},
		{"GET /v1/savings", 401, 200, 403},
		{"GET /v1/logs", 401, 200, 403},
		{"GET /v1/assistant", 401, 200, 403},
		{"POST /v1/ask", 401, 400, 403},
		{"POST /v1/logs", 401, 401, 202},
		{"POST /v1/traces", 401, 401, 202},
		{"GET /v1/nothing", 401, 404, 403},
		{"GET /v1//logs", 307, 307, 307},
		{"DELETE /v1/logs", 401, 405, 403},
		{"POST /v1/metrics", 401, 401, 501},
		{"POST /", 405, 405, 405},
		{"GET /credentials.json", 404, 404, 404},
	} {
		for token, want := range map[string]int{"": tc.anyone, creds.Password: tc.user, creds.IngestKey: tc.agent} {
			method, path, _ := strings.Cut(tc.request, " ")
			var body io.Reader
			if method == http.MethodPost {
				body = strings.NewReader(event)
			}
			r := httptest.NewRequest(method, path, body)
			r.Header.Set("Content-Type", "application/json")
			if token != "" {
				r.Header.Set("Authorization", "Bearer "+token)
			}
			// Each from its own address, because wrong passwords are limited.
			r.RemoteAddr = "[2001:db8:" + strings.Repeat("1", len(tc.request)%4+1) + ":" + string(rune('a'+len(token)%6)) + "::1]:1"
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Errorf("%s: no security headers", tc.request)
			}
			if rec.Code != want {
				t.Errorf("%s with token %q: status %d, want %d: %s", tc.request, token, rec.Code, want, rec.Body)
			}
		}
	}

	// Another website uses the browser of someone who is logged in.
	r := httptest.NewRequest(http.MethodPost, "/v1/logs", strings.NewReader(event))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+creds.IngestKey)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden {
		t.Errorf("cross-site request: status %d", rec.Code)
	}
}

// Someone without a password must not occupy connections for long.
func TestSlowBody(t *testing.T) {
	guard, err := auth.New(auth.Credentials{Password: "the-password", IngestKey: "the-ingest-key"}, t.TempDir(), fromProxy(config.Config{}))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	guard.Register(mux)
	mux.Handle("POST /v1/logs", guard.RequireIngestKey(http.NotFoundHandler()))
	server := httptest.NewServer(limitBodyTime(mux))
	t.Cleanup(server.Close) // after the parallel subtests
	for _, path := range []string{"/v1/login", "/v1/logs"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			conn, err := net.Dial("tcp", server.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(3 * bodyTimeout))
			_, err = io.WriteString(conn, "POST "+path+" HTTP/1.1\r\nHost: a\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadAll(conn); err != nil {
				t.Errorf("the connection stays open: %v", err)
			}
		})
	}
}

func TestAvailableMemory(t *testing.T) {
	const info = "MemTotal:        4096000 kB\nMemFree:          100 kB\n"
	for _, tc := range []struct {
		limit, info string
		want        int
	}{
		{"2147483648\n", info, 2048},
		{"max\n", info, 4000},
		{"8589934592\n", info, 4000},
		{"", "", 0},
	} {
		if got := availableMB(tc.limit, tc.info); got != tc.want {
			t.Errorf("availableMB(%q, %q) = %d, want %d", tc.limit, tc.info, got, tc.want)
		}
	}
}

func TestFromProxy(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	if fromProxy(config.Config{})(r) || fromProxy(config.Config{ProxyAddr: ":8081"})(r) || !fromProxy(config.Config{TrustProxy: true})(r) {
		t.Error("wrong without a local address")
	}
	for port, want := range map[int]bool{8080: false, 8081: true} {
		addr := &net.TCPAddr{IP: net.IPv4(172, 18, 0, 2), Port: port}
		r := r.WithContext(context.WithValue(t.Context(), http.LocalAddrContextKey, net.Addr(addr)))
		if got := fromProxy(config.Config{Addr: ":8080", ProxyAddr: ":8081"})(r); got != want {
			t.Errorf("port %d: %v", port, got)
		}
	}
}
