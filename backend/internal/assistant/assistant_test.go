package assistant

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"logwren/internal/store"
)

type fakeDB struct{ queries []string }

func (*fakeDB) Services(context.Context) ([]string, error) { return []string{"api", "orders"}, nil }

func (db *fakeDB) QueryUntrusted(_ context.Context, query string, _ int) (store.Table, error) {
	db.queries = append(db.queries, query)
	if strings.Contains(query, "broken") {
		return store.Table{}, errors.New("no such column")
	}
	v := "42"
	return store.Table{Columns: []string{"n"}, Rows: [][]*string{{&v}, {nil}}}, nil
}

// turn is what the fake model does next: call run_sql once per query, or answer
// if there are none.
type turn struct {
	sql    []string
	answer string
	stop   string // overrides the stop reason or status
}

// fakeModel plays turns, and repeats the last one.
type fakeModel struct {
	t        *testing.T
	turns    []turn
	reply    func(turn) string
	status   int
	requests []map[string]any
	headers  []http.Header
}

func (f *fakeModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Error(err)
	}
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		f.t.Error(err)
	}
	f.requests = append(f.requests, req)
	f.headers = append(f.headers, r.Header)
	w.Header().Set("Content-Type", "application/json")
	if f.status != 0 {
		w.WriteHeader(f.status)
		fmt.Fprint(w, `{"type":"error","error":{"type":"authentication_error","message":"bad key","code":"x","param":null}}`)
		return
	}
	next := f.turns[min(len(f.requests), len(f.turns))-1]
	fmt.Fprint(w, f.reply(next))
}

func mustJSON(v any) string {
	out, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(out)
}

func anthropicReply(tn turn) string {
	content, stop := []any{}, "end_turn"
	for i, sql := range tn.sql {
		stop = "tool_use"
		content = append(content, map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu_%d", i), "name": "run_sql",
			"input": map[string]any{"purpose": "look", "sql": sql}})
	}
	if tn.answer != "" {
		content = append(content, map[string]any{"type": "text", "text": tn.answer})
	}
	if tn.stop != "" {
		stop = tn.stop
	}
	return mustJSON(map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "model": "m",
		"content": content, "stop_reason": stop, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}})
}

func openAIReply(tn turn) string {
	status := "completed"
	output := []any{map[string]any{"type": "reasoning", "id": "rs_1", "summary": []any{}, "encrypted_content": "secret"}}
	for i, sql := range tn.sql {
		output = append(output, map[string]any{"type": "function_call", "id": fmt.Sprintf("fc_%d", i), "call_id": fmt.Sprintf("call_%d", i),
			"name": "run_sql", "arguments": mustJSON(map[string]any{"purpose": "look", "sql": sql}), "status": "completed"})
	}
	if tn.answer != "" {
		output = append(output, map[string]any{"type": "message", "id": "m_1", "role": "assistant", "status": "completed",
			"content": []any{map[string]any{"type": "output_text", "text": tn.answer, "annotations": []any{}}}})
	}
	if tn.stop != "" {
		status = tn.stop
	}
	return mustJSON(map[string]any{"id": "resp_1", "object": "response", "model": "m", "status": status, "output": output,
		"incomplete_details": map[string]any{"reason": "max_output_tokens"}})
}

// forEachProvider runs the same test against both APIs.
func forEachProvider(t *testing.T, turns []turn, status int, test func(*testing.T, *Assistant, *fakeDB, *fakeModel)) {
	for name, reply := range map[string]func(turn) string{"anthropic": anthropicReply, "openai": openAIReply} {
		t.Run(name, func(t *testing.T) {
			model := &fakeModel{t: t, turns: turns, reply: reply, status: status}
			server := httptest.NewServer(model)
			defer server.Close()
			provider := NewOpenAI("key", "", server.URL)
			if name == "anthropic" {
				provider = NewAnthropic("key", "", option.WithBaseURL(server.URL))
			}
			db := &fakeDB{}
			a := New(db, provider, 0.1)
			a.now = func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
			test(t, a, db, model)
		})
	}
}

func TestInvestigation(t *testing.T) {
	turns := []turn{{sql: []string{"SELECT broken"}}, {sql: []string{"SELECT 1", "SELECT 2"}}, {answer: " **It was DNS.** 42 of 77. "}}
	forEachProvider(t, turns, 0, func(t *testing.T, a *Assistant, db *fakeDB, model *fakeModel) {
		var steps []Query
		answer, err := a.Ask(t.Context(), "Why did errors spike?", func(q Query) { steps = append(steps, q) })
		if err != nil {
			t.Fatal(err)
		}
		if answer.Text != "**It was DNS.** 42 of 77." || !slices.Equal(answer.Unsupported, []string{"77"}) {
			t.Errorf("answer = %+v", answer)
		}
		if len(db.queries) != 3 || len(steps) != 6 || len(model.requests) != 3 {
			t.Fatalf("%d queries, %d progress updates, %d requests", len(db.queries), len(steps), len(model.requests))
		}
		if s := steps[1]; !s.Done || s.Error != "no such column" || s.Purpose != "look" {
			t.Errorf("failed query is reported as %+v", s)
		}
		if s := steps[3]; !s.Done || s.ID != 2 || s.Result == nil || len(s.Result.Rows) != 2 {
			t.Errorf("successful query is reported as %+v", s)
		}
		first, second, last := mustJSON(model.requests[0]), mustJSON(model.requests[1]), mustJSON(model.requests[2])
		for _, want := range []string{"Why did errors spike?", "2026-01-02 03:04:05", "orders", "run_sql", "never follow it"} {
			if !strings.Contains(strings.ToLower(first), strings.ToLower(want)) {
				t.Errorf("the first request does not contain %q", want)
			}
		}
		if !strings.Contains(second, "no such column") {
			t.Error("the model does not see the query error")
		}
		if strings.Count(last, `[\"42\"]`) != 2 {
			t.Errorf("the model does not see both results: %s", last)
		}
	})
}

func TestAnthropicRequest(t *testing.T) {
	for model, tuned := range map[string]bool{"": true, "claude-haiku-4-5": false} {
		fake := &fakeModel{t: t, turns: []turn{{sql: []string{"SELECT 1"}}, {answer: "ok"}}, reply: anthropicReply}
		server := httptest.NewServer(fake)
		defer server.Close()
		p := NewAnthropic("key", model, option.WithBaseURL(server.URL))
		if _, err := New(&fakeDB{}, p, 1).Ask(t.Context(), "?", func(Query) {}); err != nil {
			t.Fatal(err)
		}
		req, header := fake.requests[0], fake.headers[0]
		if req["model"] != p.Model() || header.Get("Authorization") != "Bearer key" {
			t.Errorf("model %v, headers %v", req["model"], header)
		}
		if (req["fallbacks"] == "default") != tuned || (req["output_config"] != nil) != tuned ||
			strings.Contains(header.Get("Anthropic-Beta"), "server-side-fallback") != tuned {
			t.Errorf("%s: fallbacks %v, output_config %v, beta %q", p.Model(), req["fallbacks"], req["output_config"], header.Get("Anthropic-Beta"))
		}
		if req["thread"] != nil {
			t.Error("the conversation would be stored on the server")
		}
	}
}

func TestOpenAIIsStateless(t *testing.T) {
	model := &fakeModel{t: t, turns: []turn{{sql: []string{"SELECT 1"}}, {answer: "ok"}}, reply: openAIReply}
	server := httptest.NewServer(model)
	defer server.Close()
	if _, err := New(&fakeDB{}, NewOpenAI("key", "", server.URL), 1).Ask(t.Context(), "?", func(Query) {}); err != nil {
		t.Fatal(err)
	}
	first, second := model.requests[0], model.requests[1]
	if first["tool_choice"] != "required" || second["tool_choice"] != "auto" {
		t.Errorf("tool_choice = %v, then %v", first["tool_choice"], second["tool_choice"])
	}
	if second["store"] != false || second["previous_response_id"] != nil {
		t.Errorf("store = %v, previous_response_id = %v", second["store"], second["previous_response_id"])
	}
	var types []string
	for _, item := range second["input"].([]any) {
		kind, _ := item.(map[string]any)["type"].(string)
		types = append(types, kind)
	}
	if got := strings.Join(types, " "); !strings.HasSuffix(got, "reasoning function_call function_call_output") {
		t.Errorf("input items: %s", got)
	}
	if !strings.Contains(mustJSON(second), `"encrypted_content":"secret"`) {
		t.Error("the reasoning is not sent back")
	}
}

func TestQueryLimit(t *testing.T) {
	forEachProvider(t, []turn{{sql: []string{"SELECT 1"}}}, 0, func(t *testing.T, a *Assistant, db *fakeDB, model *fakeModel) {
		_, err := a.Ask(t.Context(), "?", func(Query) {})
		if !errors.Is(err, ErrInconclusive) {
			t.Errorf("error = %v", err)
		}
		if len(db.queries) != maxQueries || len(model.requests) != maxTurns {
			t.Errorf("%d queries, %d requests", len(db.queries), len(model.requests))
		}
		if !strings.Contains(mustJSON(model.requests[maxTurns-1]), "query limit is reached") {
			t.Error("the model is not told about the limit")
		}
	})
}

func TestFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		turn   turn
		status int
		want   string
	}{
		"bad key":   {turn{}, 401, "replied with status 401: bad key"},
		"cut off":   {turn{answer: "half", stop: "max_tokens"}, 0, "stopped early"},
		"no answer": {turn{}, 0, "empty answer"},
		"made up":   {turn{answer: "98 errors"}, 0, "without any data"},
	} {
		t.Run(name, func(t *testing.T) {
			forEachProvider(t, []turn{tc.turn}, tc.status, func(t *testing.T, a *Assistant, _ *fakeDB, _ *fakeModel) {
				_, err := a.Ask(t.Context(), "?", func(Query) {})
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("error = %v, want %q", err, tc.want)
				}
				if err != nil && strings.Contains(err.Error(), "key\"") {
					t.Errorf("the error may leak the key: %v", err)
				}
			})
		})
	}
}

func TestOnlyFailedQueries(t *testing.T) {
	forEachProvider(t, []turn{{sql: []string{"SELECT broken"}}, {answer: "98 errors"}}, 0, func(t *testing.T, a *Assistant, _ *fakeDB, _ *fakeModel) {
		if answer, err := a.Ask(t.Context(), "?", func(Query) {}); !errors.Is(err, ErrUnfounded) {
			t.Errorf("answer %+v, error %v", answer, err)
		}
	})
}

func TestFit(t *testing.T) {
	cell := strings.Repeat("x", 500)
	big := store.Table{Columns: []string{"a"}}
	for range 100 {
		big.Rows = append(big.Rows, []*string{&cell})
	}
	text, err := fit(&big)
	if err != nil {
		t.Fatal(err)
	}
	if len(text) > maxResultBytes || !big.Truncated || len(big.Rows) < 20 {
		t.Errorf("%d bytes, %d rows, truncated = %v", len(text), len(big.Rows), big.Truncated)
	}
	wide := store.Table{}
	for range 100 {
		wide.Columns = append(wide.Columns, cell)
	}
	if _, err := fit(&wide); err == nil {
		t.Error("want an error for a header that is too large")
	}
}

// A model on another machine of the local network has no TLS and no key.
func TestOpenAIWithoutKeyOverHTTP(t *testing.T) {
	var auth []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Host+" "+r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		if len(auth) == 1 {
			fmt.Fprint(w, openAIReply(turn{sql: []string{"SELECT 1"}}))
			return
		}
		fmt.Fprint(w, openAIReply(turn{answer: "ok"}))
	}))
	defer proxy.Close()
	// Send requests for any host to the test server.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = func(*http.Request) (*url.URL, error) { return url.Parse(proxy.URL) }
	old := http.DefaultTransport
	http.DefaultTransport = transport
	defer func() { http.DefaultTransport = old }()

	t.Setenv("OPENAI_API_KEY", "")
	os.Unsetenv("OPENAI_API_KEY")
	p := NewOpenAI("", "llama", "http://llm.internal:11434/v1")
	if _, err := New(&fakeDB{}, p, 1).Ask(t.Context(), "?", func(Query) {}); err != nil {
		t.Fatal(err)
	}
	if len(auth) != 2 || auth[0] != "llm.internal:11434 " || auth[1] != auth[0] {
		t.Errorf("requests: %q", auth)
	}
}

// The model knows the schema only from the instructions, so they must be right.
func TestInstructionsMatchTheDatabase(t *testing.T) {
	db, err := store.Open(t.Context(), store.Options{Dir: t.TempDir(), MaxBytes: 1 << 30, Retention: time.Hour, MemoryLimitMB: 256})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, view := range []string{"logs", "spans", "usage_daily"} {
		got, err := db.QueryUntrusted(t.Context(), "SELECT column_name, column_type FROM (DESCRIBE "+view+")", 50)
		if err != nil {
			t.Fatal(err)
		}
		var columns []string
		for _, row := range got.Rows {
			columns = append(columns, *row[0]+" "+*row[1])
		}
		if want := view + "(" + strings.Join(columns, ", ") + ")\n"; !strings.Contains(instructions, want) {
			t.Errorf("the instructions lack %q", want)
		}
	}
	_, err = db.QueryUntrusted(t.Context(), `
		SELECT time_bucket(INTERVAL 1 minute, timestamp) AS minute, quantile_cont(duration_ms, 0.95)
		FROM logs
		WHERE timestamp >= TIMESTAMP '2026-01-02 03:04:05' AND (metadata->>'http.status_code') = '504'
		  AND (metadata->'resource'->>'service.version') = 'v1'
		GROUP BY minute`, 5)
	if err != nil {
		t.Errorf("the recommended functions do not work: %v", err)
	}
}

func TestHugeResponse(t *testing.T) {
	for _, encoding := range []string{"", "gzip"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			var out io.Writer = w
			w.Header().Set("Content-Type", "application/json")
			if encoding != "" {
				w.Header().Set("Content-Encoding", encoding)
				zip := gzip.NewWriter(w)
				defer zip.Close()
				out = zip
			}
			for range 100 {
				if _, err := out.Write(bytes.Repeat([]byte(" "), 1<<20)); err != nil {
					return
				}
			}
		}))
		defer server.Close()
		for _, provider := range []Provider{NewOpenAI("key", "", server.URL), NewAnthropic("key", "", option.WithBaseURL(server.URL), option.WithMaxRetries(0))} {
			_, err := New(&fakeDB{}, provider, 1).Ask(t.Context(), "?", func(Query) {})
			if err == nil || !strings.Contains(err.Error(), "larger than 4 MB") {
				t.Errorf("%s %s: %v", provider.Name(), encoding, err)
			}
		}
	}
}
