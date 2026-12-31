// Package assistant answers questions about the stored telemetry. A language
// model writes SQL, sees the results, and explains what it found.
package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"logwren/internal/store"
)

const (
	maxQueries     = 8
	maxRows        = 50
	maxResultBytes = 24_000
	timeout        = 4 * time.Minute

	// maxTurns leaves room to answer after the last allowed query.
	maxTurns = maxQueries + 3
)

var (
	// ErrInconclusive means that the model kept asking for data.
	ErrInconclusive = errors.New("the model ran out of steps before it reached an answer, try a narrower question")
	// ErrUnfounded means that the answer cannot come from the data. Small models
	// sometimes invent one, with numbers that look real.
	ErrUnfounded = errors.New("the model answered without any data from a query, so its answer was discarded, try again or use a more capable model")
	ErrTimeout   = fmt.Errorf("the investigation took longer than %v, try a narrower question", timeout)
)

// Database is what the assistant can see, implemented by *store.Store.
type Database interface {
	Services(ctx context.Context) ([]string, error)
	QueryUntrusted(ctx context.Context, query string, maxRows int) (store.Table, error)
}

// Tool is a function that the model may call.
type Tool struct {
	Name, Description string
	Schema            map[string]any
	Run               func(ctx context.Context, input json.RawMessage) (string, error)
}

// Provider is a language model API.
type Provider interface {
	// Investigate lets the model call tool until it has an answer, and returns
	// that answer.
	Investigate(ctx context.Context, instructions, prompt string, tool Tool) (string, error)
	Name() string
	Model() string
}

// Query is one step of an investigation. Result and Error are empty while it
// runs.
type Query struct {
	ID        int          `json:"id"`
	Purpose   string       `json:"purpose"`
	SQL       string       `json:"sql"`
	Done      bool         `json:"done"`
	ElapsedMS int64        `json:"elapsed_ms"`
	Error     string       `json:"error,omitempty"`
	Result    *store.Table `json:"result,omitempty"`
}

// Answer is the result of an investigation.
type Answer struct {
	Text string
	// Unsupported are details in Text that no query returned. The model
	// calculated them, or made them up.
	Unsupported []string
}

type Assistant struct {
	db              Database
	provider        Provider
	debugSampleRate float64
	now             func() time.Time
}

func New(db Database, provider Provider, debugSampleRate float64) *Assistant {
	return &Assistant{db: db, provider: provider, debugSampleRate: debugSampleRate, now: time.Now}
}

func (a *Assistant) Provider() Provider { return a.provider }

// Ask answers a question. It calls progress when a query starts and again when
// it ends, never concurrently.
func (a *Assistant) Ask(ctx context.Context, question string, progress func(Query)) (Answer, error) {
	limited, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	services, err := a.db.Services(limited)
	if err != nil {
		return Answer{}, err
	}
	prompt, err := a.prompt(question, services)
	if err != nil {
		return Answer{}, err
	}
	inv := &investigation{db: a.db, progress: progress}
	text, err := a.provider.Investigate(limited, instructions, prompt, Tool{
		Name:        "run_sql",
		Description: "Run one read-only DuckDB SELECT against the telemetry database and return the rows as JSON.",
		Schema:      querySchema,
		Run:         inv.runSQL,
	})
	switch {
	case err != nil && limited.Err() != nil && ctx.Err() == nil:
		return Answer{}, ErrTimeout
	case err != nil:
		return Answer{}, err
	case strings.TrimSpace(text) == "":
		return Answer{}, errors.New("the model returned an empty answer")
	case inv.succeeded == 0:
		return Answer{}, ErrUnfounded
	}
	return Answer{
		Text: strings.TrimSpace(text),
		// The prompt has the question, the time and the names of the services.
		Unsupported: unsupported(text, prompt+inv.results.String(), inv.queries.String()),
	}, nil
}

var querySchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"purpose": map[string]any{
			"type":        "string",
			"description": "What this query finds out, in at most ten words. Shown to the user.",
		},
		"sql": map[string]any{
			"type":        "string",
			"description": "A single DuckDB SELECT statement.",
		},
	},
	"required":             []string{"purpose", "sql"},
	"additionalProperties": false,
}

type investigation struct {
	db       Database
	progress func(Query)

	// mu makes parallel tool calls take turns: they would compete for the same
	// database memory anyway.
	mu               sync.Mutex
	count, succeeded int
	queries, results strings.Builder
}

func (inv *investigation) runSQL(ctx context.Context, input json.RawMessage) (string, error) {
	var in struct {
		Purpose string `json:"purpose"`
		SQL     string `json:"sql"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return "", fmt.Errorf("invalid input: %w", err)
	}
	if strings.TrimSpace(in.SQL) == "" {
		return "", errors.New("sql is empty")
	}

	inv.mu.Lock()
	defer inv.mu.Unlock()
	if inv.count == maxQueries {
		return "", errors.New("the query limit is reached, answer now with what you know and say what is uncertain")
	}
	inv.count++
	inv.queries.WriteString("\n" + in.SQL)
	q := Query{ID: inv.count, Purpose: in.Purpose, SQL: in.SQL}
	inv.progress(q)

	start := time.Now()
	table, err := inv.db.QueryUntrusted(ctx, in.SQL, maxRows)
	q.Done = true
	q.ElapsedMS = time.Since(start).Milliseconds()
	if err != nil {
		q.Error = err.Error()
		inv.progress(q)
		return "", err
	}
	text, err := fit(&table)
	if err != nil {
		return "", err
	}
	// The user sees exactly the rows that the model sees.
	q.Result = &table
	inv.succeeded++
	inv.results.WriteString("\n" + text)
	inv.progress(q)
	return text, nil
}

// fit removes rows from the end of t until its JSON is small enough to send.
func fit(t *store.Table) (string, error) {
	for {
		out, err := json.Marshal(t)
		if err != nil {
			return "", err
		}
		if len(out) <= maxResultBytes {
			return string(out), nil
		}
		if len(t.Rows) == 0 {
			return "", errors.New("the result has too many columns")
		}
		t.Rows = t.Rows[:len(t.Rows)/2]
		t.Truncated = true
	}
}
