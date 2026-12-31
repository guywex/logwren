package main

import (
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
	guard, err := auth.New(creds, t.TempDir(), false)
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
		{"GET /v1/stats", 401, 200, 401},
		{"GET /v1/services", 401, 200, 401},
		{"GET /v1/overview", 401, 200, 401},
		{"GET /v1/savings", 401, 200, 401},
		{"GET /v1/logs", 401, 200, 401},
		{"GET /v1/assistant", 401, 200, 401},
		{"POST /v1/ask", 401, 400, 401},
		{"POST /v1/logs", 401, 401, 202},
		{"POST /v1/traces", 401, 401, 202},
		{"GET /v1/nothing", 401, 404, 401},
		{"GET /v1//logs", 307, 307, 307},
		{"DELETE /v1/logs", 401, 405, 401},
		{"POST /", 405, 405, 405},
		{"GET /credentials.json", 404, 404, 404},
	} {
		for token, want := range map[string]int{"": tc.anyone, creds.Password: tc.user, creds.IngestKey: tc.agent} {
			method, path, _ := strings.Cut(tc.request, " ")
			r := httptest.NewRequest(method, path, strings.NewReader(event))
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
