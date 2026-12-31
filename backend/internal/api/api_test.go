package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"logwren/internal/assistant"
	"logwren/internal/event"
	"logwren/internal/pipeline"
	"logwren/internal/store"
)

func newServer(t *testing.T, provider assistant.Provider) (*httptest.Server, *store.Store) {
	t.Helper()
	db, err := store.Open(t.Context(), store.Options{Dir: t.TempDir(), MaxBytes: 1 << 30, Retention: 24 * time.Hour, MemoryLimitMB: 256})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	opts := Options{Counters: func() pipeline.Counters { return pipeline.Counters{} }, Retention: 24 * time.Hour, DebugSampleRate: 1}
	if provider != nil {
		opts.Assistant = assistant.New(db, provider, 1)
	}
	mux := http.NewServeMux()
	New(db, opts).Register(mux)
	server := httptest.NewUnstartedServer(mux)
	// Much shorter than an investigation, as in production.
	server.Config.ReadTimeout = 200 * time.Millisecond
	server.Config.WriteTimeout = 200 * time.Millisecond
	server.Start()
	t.Cleanup(server.Close)
	return server, db
}

func getJSON(t *testing.T, url string, wantStatus int) map[string]any {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatalf("%s: %v", url, err)
	}
	if res.StatusCode != wantStatus {
		t.Errorf("%s: status %d, want %d: %v", url, res.StatusCode, wantStatus, out)
	}
	return out
}

func TestReadEndpoints(t *testing.T) {
	server, db := newServer(t, nil)
	now := time.Now().UTC()
	ms := 12.0
	err := db.Write(t.Context(), []event.Event{
		{Signal: event.Logs, Timestamp: now, Service: "api", Level: "ERROR", Message: "boom & <b>", Metadata: []byte(`{"a":{"b":1}}`)},
		{Signal: event.Logs, Timestamp: now.Add(-2 * time.Hour), Service: "api", Level: "INFO", Message: "old"},
		{Signal: event.Traces, Timestamp: now, Service: "api", Level: "INFO", Message: "GET /", TraceID: "t", Kind: event.KindServer, DurationMS: &ms},
	})
	if err != nil {
		t.Fatal(err)
	}

	logs := getJSON(t, server.URL+"/v1/logs?level=error&q=BOOM", 200)["logs"].([]any)
	if len(logs) != 1 {
		t.Fatalf("logs = %v", logs)
	}
	row := logs[0].(map[string]any)
	if row["message"] != "boom & <b>" || row["metadata"].(map[string]any)["a"].(map[string]any)["b"] != 1.0 || row["trace_id"] != nil {
		t.Errorf("row = %v", row)
	}
	window := "?from=" + now.Add(-3*time.Hour).Format(time.RFC3339) + "&to=" + now.Add(-time.Hour).Format(time.RFC3339)
	if got := getJSON(t, server.URL+"/v1/logs"+window, 200)["logs"].([]any); len(got) != 1 {
		t.Errorf("window has %d logs, want 1", len(got))
	}
	if got := getJSON(t, server.URL+"/v1/overview?range=15m", 200)["total"].(map[string]any); got["requests"] != 1.0 || got["p95_ms"] != 12.0 {
		t.Errorf("total = %v", got)
	}
	if got := getJSON(t, server.URL+"/v1/stats", 200); got["log_rows"] != 2.0 || got["since_start"] == nil || got["storage"] == nil {
		t.Errorf("stats = %v", got)
	}
	if got := getJSON(t, server.URL+"/v1/assistant", 200); got["enabled"] != false {
		t.Errorf("assistant = %v", got)
	}
}

func TestInvalidParameters(t *testing.T) {
	server, _ := newServer(t, nil)
	for _, path := range []string{
		"/v1/logs?limit=0", "/v1/logs?limit=1001", "/v1/logs?limit=x", "/v1/logs?level=fatal",
		"/v1/logs?range=1", "/v1/logs?q=%ff", "/v1/overview?service=a%ffb", "/v1/logs?range=-1h", "/v1/overview?range=0s", "/v1/overview?range=9999h",
		"/v1/overview?from=2026-01-01T00:00:00Z", "/v1/overview?from=2026-01-01T00:00:00Z&to=2025-01-01T00:00:00Z",
	} {
		if msg, _ := getJSON(t, server.URL+path, 400)["error"].(string); msg == "" {
			t.Errorf("%s: no error message", path)
		}
	}
}

func TestSavings(t *testing.T) {
	server, db := newServer(t, nil)
	if got := getJSON(t, server.URL+"/v1/savings", 200); got["since"] != nil || got["total_usd"] != 0.0 || got["monthly_usd"] != 0.0 {
		t.Errorf("empty: %v", got)
	}
	day := time.Now().UTC().Truncate(24 * time.Hour)
	err := db.AddUsage(t.Context(), map[store.UsageKey]store.Usage{
		{Day: day, Signal: event.Logs, Service: "a", Level: "INFO"}:   {ReceivedEvents: 2e6, ReceivedBytes: 1e9},
		{Day: day, Signal: event.Traces, Service: "a", Level: "INFO"}: {ReceivedEvents: 1e6, ReceivedBytes: 5e9},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 1 GB at $0.10, and 2 + 1 million events at $1.27.
	got := getJSON(t, server.URL+"/v1/savings", 200)
	if total := got["total_usd"].(float64); math.Abs(total-3.91) > 1e-9 || got["since"] != day.Format(time.DateOnly) {
		t.Errorf("savings = %v", got)
	}
}

// slowProvider runs one query, then takes longer than the server's timeouts.
type slowProvider struct {
	delay   time.Duration
	stopped chan struct{}
}

func (*slowProvider) Name() string  { return "Fake" }
func (*slowProvider) Model() string { return "fake-1" }

func (p *slowProvider) Investigate(ctx context.Context, _, _ string, tool assistant.Tool) (string, error) {
	out, err := tool.Run(ctx, json.RawMessage(`{"purpose":"count","sql":"SELECT count(*) AS n FROM logs"}`))
	if err != nil {
		return "", err
	}
	select {
	case <-time.After(p.delay):
		return "found " + out, nil
	case <-ctx.Done():
		close(p.stopped)
		return "", ctx.Err()
	}
}

func ask(t *testing.T, ctx context.Context, url, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/ask", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestAskStreams(t *testing.T) {
	server, _ := newServer(t, &slowProvider{delay: 600 * time.Millisecond, stopped: make(chan struct{})})
	res := ask(t, t.Context(), server.URL, `{"question":"how many?"}`)
	defer res.Body.Close()
	var got []message
	for dec := json.NewDecoder(res.Body); dec.More(); {
		var m message
		if err := dec.Decode(&m); err != nil {
			t.Fatal(err)
		}
		if len(got) == 0 {
			// Progress arrives before the answer, and only one question runs at a time.
			busy := ask(t, t.Context(), server.URL, `{"question":"me too"}`)
			busy.Body.Close()
			if busy.StatusCode != http.StatusTooManyRequests {
				t.Errorf("second question: status %d", busy.StatusCode)
			}
		}
		got = append(got, m)
	}
	if len(got) != 3 || got[0].Query == nil || got[0].Query.Done || !got[1].Query.Done || !strings.Contains(got[2].Answer, `"n"`) {
		t.Errorf("messages = %+v", got)
	}
}

func TestAskStopsWhenTheClientLeaves(t *testing.T) {
	provider := &slowProvider{delay: time.Minute, stopped: make(chan struct{})}
	server, _ := newServer(t, provider)
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	res := ask(t, ctx, server.URL, `{"question":"?"}`)
	defer res.Body.Close()
	time.Sleep(300 * time.Millisecond) // past the server's read timeout
	select {
	case <-provider.stopped:
		t.Fatal("stopped although the client is still there")
	default:
	}
	leave()
	select {
	case <-provider.stopped:
	case <-time.After(5 * time.Second):
		t.Error("the investigation goes on, and costs money, after the client left")
	}
}

type failingProvider struct{ slowProvider }

func (*failingProvider) Investigate(context.Context, string, string, assistant.Tool) (string, error) {
	return "", errors.New("Fake replied with status 401: bad key")
}

func TestAskErrors(t *testing.T) {
	off, _ := newServer(t, nil)
	on, _ := newServer(t, &failingProvider{})
	for _, tc := range []struct {
		url, body string
		status    int
		want      string
	}{
		{off.URL, `{"question":"?"}`, 503, "not configured"},
		{on.URL, `{"question":" "}`, 400, "question"},
		{on.URL, `{"question":"` + strings.Repeat("x", maxQuestion+1) + `"}`, 400, "question"},
		{on.URL, `nope`, 400, "JSON"},
		{on.URL, `{"question":"?"}`, 200, "bad key"},
	} {
		res := ask(t, t.Context(), tc.url, tc.body)
		var out struct{ Error string }
		err := json.NewDecoder(res.Body).Decode(&out)
		res.Body.Close()
		if err != nil || res.StatusCode != tc.status || !strings.Contains(out.Error, tc.want) {
			t.Errorf("%.40s: status %d, %q, %v", tc.body, res.StatusCode, out.Error, err)
		}
	}
	res, err := http.Post(on.URL+"/v1/ask", "text/plain", strings.NewReader(`{"question":"?"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain: status %d", res.StatusCode)
	}
}

func TestBusy(t *testing.T) {
	a := New(nil, Options{})
	handler := a.respond(func(*http.Request) (any, error) { return "ok", nil })
	get := func(ctx context.Context, body io.Reader) int {
		w := httptest.NewRecorder()
		handler(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/stats", body))
		return w.Code
	}
	if code := get(t.Context(), strings.NewReader("x")); code != http.StatusBadRequest {
		t.Errorf("with a body: status %d", code)
	}
	if !a.responding.TryAcquire(maxResponses) {
		t.Fatal("a request did not give back its place")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if code := get(ctx, nil); code != http.StatusServiceUnavailable {
		t.Errorf("when busy: status %d", code)
	}
	a.responding.Release(maxResponses)
	if code := get(t.Context(), nil); code != http.StatusOK {
		t.Errorf("afterwards: status %d", code)
	}
}
