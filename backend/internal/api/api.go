// Package api serves the read-only JSON endpoints behind the dashboard.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/sync/semaphore"

	"logwren/internal/assistant"
	"logwren/internal/event"
	"logwren/internal/pipeline"
	"logwren/internal/pricing"
	"logwren/internal/store"
)

const (
	defaultRange    = time.Hour
	defaultLogLimit = 100
	maxLogLimit     = 1000
	maxQuestion     = 2000 // bytes
	askWriteTimeout = 30 * time.Second

	// maxResponses bounds the memory for answers. One can have 1000 long logs.
	maxResponses = 8
	// maxResponseWait and responseTimeout are how long a request waits for its
	// turn, and how long it can take after that.
	maxResponseWait = 10 * time.Second
	responseTimeout = store.QueryTimeout + 15*time.Second
	healthEvery     = time.Second
)

// Options are the parts of the server that the API reports on.
type Options struct {
	Counters        func() pipeline.Counters
	Assistant       *assistant.Assistant // nil if it is not configured
	Retention       time.Duration
	DebugSampleRate float64
}

type API struct {
	db   *store.Store
	opts Options
	now  func() time.Time

	// asking holds a token for the running investigation. One at a time keeps
	// a stuck button from running up a bill.
	asking chan struct{}

	responding *semaphore.Weighted

	health struct {
		sync.Mutex
		checked time.Time
		err     error
	}
}

func New(db *store.Store, opts Options) *API {
	return &API{db: db, opts: opts, now: time.Now, asking: make(chan struct{}, 1), responding: semaphore.NewWeighted(maxResponses)}
}

// Register adds the routes to mux. They return telemetry, so the caller must
// protect them.
func (a *API) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/stats", a.respond(a.stats))
	mux.HandleFunc("GET /v1/services", a.respond(a.services))
	mux.HandleFunc("GET /v1/overview", a.respond(a.overview))
	mux.HandleFunc("GET /v1/savings", a.respond(a.savings))
	mux.HandleFunc("GET /v1/logs", a.respond(a.logs))
	mux.HandleFunc("GET /v1/assistant", a.respond(a.assistantStatus))
	mux.HandleFunc("POST /v1/ask", a.ask)
}

// badRequest is an error that the client caused.
type badRequest struct{ msg string }

func (e badRequest) Error() string { return e.msg }

func (a *API) respond(handle func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		for name := range r.URL.Query() {
			if !utf8.ValidString(r.URL.Query().Get(name)) {
				writeError(w, http.StatusBadRequest, "the parameters must be valid UTF-8")
				return
			}
		}
		if r.ContentLength != 0 { // a client that is busy sending does not read the answer
			writeError(w, http.StatusBadRequest, "a GET request cannot have a body")
			return
		}
		wait, cancel := context.WithTimeout(r.Context(), maxResponseWait)
		defer cancel()
		if err := a.responding.Acquire(wait, 1); err != nil {
			writeError(w, http.StatusServiceUnavailable, "the server is busy, try again later")
			return
		}
		defer a.responding.Release(1)
		if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(responseTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			slog.Error("could not set a time limit", "error", err)
		}
		out, err := handle(r)
		var bad badRequest
		switch {
		case err == nil:
			writeJSON(w, http.StatusOK, out)
		case errors.As(err, &bad):
			writeError(w, http.StatusBadRequest, bad.msg)
		case r.Context().Err() != nil: // nobody is waiting for an answer
		case errors.Is(err, store.ErrQueryTimeout):
			writeError(w, http.StatusServiceUnavailable, store.ErrQueryTimeout.Error())
		default:
			slog.Error("request failed", "path", r.URL.Path, "error", err)
			writeError(w, http.StatusInternalServerError, "internal error, see the server log")
		}
	}
}

// Health tells a supervisor whether the server works. It reveals nothing else.
// Anyone can ask, so all requests share one check.
func (a *API) Health(w http.ResponseWriter, r *http.Request) {
	a.health.Lock()
	if time.Since(a.health.checked) >= healthEvery {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), store.QueryTimeout)
		if a.health.err = a.db.Ping(ctx); a.health.err != nil {
			slog.Error("health check failed", "error", a.health.err)
		}
		cancel()
		a.health.checked = time.Now()
	}
	err := a.health.err
	a.health.Unlock()
	if err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	fmt.Fprintln(w, "ok")
}

func (a *API) stats(r *http.Request) (any, error) {
	stats, err := a.db.Stats(r.Context())
	return struct {
		SinceStart pipeline.Counters `json:"since_start"`
		store.Stats
	}{a.opts.Counters(), stats}, err
}

func (a *API) services(r *http.Request) (any, error) {
	names, err := a.db.Services(r.Context())
	return map[string][]string{"services": names}, err
}

func (a *API) overview(r *http.Request) (any, error) {
	from, to, err := a.timeRange(r)
	if err != nil {
		return nil, err
	}
	return a.db.Overview(r.Context(), to, to.Sub(from), r.URL.Query().Get("service"))
}

type savings struct {
	// Since is the first day on record, or null if nothing was received.
	Since        *string        `json:"since"`
	Total        float64        `json:"total_usd"`
	Items        []pricing.Item `json:"items"`
	Monthly      float64        `json:"monthly_usd"`
	MonthlyItems []pricing.Item `json:"monthly_items"`
	PriceSource  string         `json:"price_source"`
	PricesAsOf   string         `json:"prices_as_of"`
}

func (a *API) savings(r *http.Request) (any, error) {
	received, since, err := a.db.Received(r.Context())
	if err != nil {
		return nil, err
	}
	logs, spans, err := a.db.HourlyEvents(r.Context(), a.now(), a.opts.DebugSampleRate)
	if err != nil {
		return nil, err
	}
	out := savings{PriceSource: pricing.Source, PricesAsOf: pricing.AsOf}
	if !since.IsZero() {
		day := since.Format(time.DateOnly)
		out.Since = &day
	}
	out.Total, out.Items = pricing.Estimate(received.LogEvents, received.LogBytes, received.SpanEvents)

	bytesPerLog := 0.0
	if received.LogEvents > 0 {
		bytesPerLog = received.LogBytes / received.LogEvents
	}
	monthlyLogs := logs * pricing.HoursPerMonth
	out.Monthly, out.MonthlyItems = pricing.Estimate(monthlyLogs, monthlyLogs*bytesPerLog, spans*pricing.HoursPerMonth)
	return out, nil
}

func (a *API) logs(r *http.Request) (any, error) {
	from, to, err := a.timeRange(r)
	if err != nil {
		return nil, err
	}
	limit := defaultLogLimit
	if v := r.URL.Query().Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > maxLogLimit {
			return nil, badRequest{fmt.Sprintf("limit: want an integer from 1 to %d", maxLogLimit)}
		}
	}
	level := strings.ToUpper(r.URL.Query().Get("level"))
	switch level {
	case "", event.LevelDebug, event.LevelInfo, event.LevelWarn, event.LevelError:
	default:
		return nil, badRequest{"level: want DEBUG, INFO, WARN or ERROR"}
	}
	rows, more, err := a.db.Logs(r.Context(), store.LogFilter{
		From:    from,
		To:      to,
		Service: r.URL.Query().Get("service"),
		Level:   level,
		TraceID: r.URL.Query().Get("trace_id"),
		Search:  r.URL.Query().Get("q"),
		Limit:   limit,
	})
	return struct {
		Logs    []store.LogRow `json:"logs"`
		HasMore bool           `json:"has_more"`
	}{rows, more}, err
}

// timeRange reads either from and to, or range, which ends now.
func (a *API) timeRange(r *http.Request) (from, to time.Time, err error) {
	if r.URL.Query().Get("from") != "" || r.URL.Query().Get("to") != "" {
		from, errFrom := time.Parse(time.RFC3339, r.URL.Query().Get("from"))
		to, errTo := time.Parse(time.RFC3339, r.URL.Query().Get("to"))
		if errFrom != nil || errTo != nil {
			return from, to, badRequest{"from and to: want two RFC 3339 times"}
		}
		return a.checkRange(from, to)
	}
	length := defaultRange
	if v := r.URL.Query().Get("range"); v != "" {
		if length, err = time.ParseDuration(v); err != nil {
			return from, to, badRequest{"range: want a duration such as 15m or 24h"}
		}
	}
	to = a.now()
	return a.checkRange(to.Add(-length), to)
}

func (a *API) checkRange(from, to time.Time) (time.Time, time.Time, error) {
	// The extra day allows a range that covers all of the retention period.
	longest := a.opts.Retention + 24*time.Hour
	if length := to.Sub(from); length < time.Second || length > longest {
		return from, to, badRequest{fmt.Sprintf("the time range must be between 1s and %s", longest)}
	}
	return from, to, nil
}

func (a *API) assistantStatus(*http.Request) (any, error) {
	type status struct {
		Enabled  bool   `json:"enabled"`
		Provider string `json:"provider,omitempty"`
		Model    string `json:"model,omitempty"`
	}
	if a.opts.Assistant == nil {
		return status{}, nil
	}
	p := a.opts.Assistant.Provider()
	return status{true, p.Name(), p.Model()}, nil
}

// message is one line of the response of POST /v1/ask. Exactly one field is set.
type message struct {
	Query  *assistant.Query `json:"query,omitempty"`
	Answer string           `json:"answer,omitempty"`
	// Unsupported comes with Answer, see assistant.Answer.
	Unsupported []string `json:"unsupported,omitempty"`
	Error       string   `json:"error,omitempty"`
}

// ask streams the investigation as newline-delimited JSON, because it can take
// minutes. The last line has the answer or an error.
func (a *API) ask(w http.ResponseWriter, r *http.Request) {
	// Web pages of other origins cannot send this type without CORS, so they
	// cannot spend the user's API credit.
	if ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || ct != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	var in struct {
		Question string `json:"question"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*maxQuestion)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "want a JSON object with a question")
		return
	}
	in.Question = strings.TrimSpace(in.Question)
	if in.Question == "" || len(in.Question) > maxQuestion {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("question: want 1 to %d bytes", maxQuestion))
		return
	}
	if a.opts.Assistant == nil {
		writeError(w, http.StatusServiceUnavailable, "the assistant is not configured, set ANTHROPIC_API_KEY or OPENAI_API_KEY")
		return
	}
	select {
	case a.asking <- struct{}{}:
		defer func() { <-a.asking }()
	default:
		writeError(w, http.StatusTooManyRequests, "another question is still being answered")
		return
	}

	// The server's timeouts are meant for short requests. Without a read
	// deadline, the server still notices when the client goes away.
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Time{}); err != nil {
		slog.Error("clear read deadline", "error", err)
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	enc := json.NewEncoder(w)
	send := func(m message) {
		err := errors.Join(rc.SetWriteDeadline(time.Now().Add(askWriteTimeout)), enc.Encode(m), rc.Flush())
		if err != nil {
			slog.Debug("write response", "error", err)
			cancel() // the client went away
		}
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no") // nginx would hold back the progress
	answer, err := a.opts.Assistant.Ask(ctx, in.Question, func(q assistant.Query) { send(message{Query: &q}) })
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("question failed", "error", err)
			send(message{Error: err.Error()})
		}
		return
	}
	send(message{Answer: answer.Text, Unsupported: answer.Unsupported})
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Debug("write response", "error", err) // the client went away
	}
}
