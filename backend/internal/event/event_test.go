package event

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

var now = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

func ms(v float64) *float64 { return &v }

func TestNormalizeRejects(t *testing.T) {
	log := Event{Signal: Logs, Service: "api", Message: "hi"}
	span := Event{Signal: Traces, Service: "api", Message: "GET /", TraceID: "t", DurationMS: ms(1)}
	tests := map[string]struct {
		base   Event
		change func(*Event)
		want   string
	}{
		"no service":        {log, func(e *Event) { e.Service = "  " }, "service_name"},
		"no message":        {log, func(e *Event) { e.Message = "" }, "message"},
		"negative duration": {log, func(e *Event) { e.DurationMS = ms(-1) }, "duration_ms"},
		"infinite duration": {log, func(e *Event) { e.DurationMS = ms(math.Inf(1)) }, "duration_ms"},
		"absurd duration":   {log, func(e *Event) { e.DurationMS = ms(math.MaxFloat64) }, "one year"},
		"NaN duration":      {log, func(e *Event) { e.DurationMS = ms(math.NaN()) }, "duration_ms"},
		"long service":      {log, func(e *Event) { e.Service = strings.Repeat("x", 257) }, "256 bytes"},
		"longer when clean": {log, func(e *Event) { e.Service = strings.Repeat("\xff", 100) }, "256 bytes"},
		"far future":        {log, func(e *Event) { e.Timestamp = now.Add(time.Hour) }, "future"},
		"expired":           {log, func(e *Event) { e.Timestamp = now.Add(-25 * time.Hour) }, "retention"},
		"span without ID":   {span, func(e *Event) { e.TraceID = "" }, "trace_id"},
		"span without time": {span, func(e *Event) { e.DurationMS = nil }, "duration_ms"},
		"bad kind":          {span, func(e *Event) { e.Kind = "nope" }, "kind"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			e := tt.base
			if err := e.Normalize(now, 24*time.Hour); err != nil {
				t.Fatalf("base event: %v", err)
			}
			e = tt.base
			tt.change(&e)
			if err := e.Normalize(now, 24*time.Hour); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want one about %q", err, tt.want)
			}
		})
	}
}

func TestNormalizeFillsDefaults(t *testing.T) {
	e := Event{Signal: Traces, Service: " api ", Message: "bad \xff", TraceID: "ABC", DurationMS: ms(0)}
	if err := e.Normalize(now, time.Hour); err != nil {
		t.Fatal(err)
	}
	if e.Service != "api" || e.Message != "bad \uFFFD" || e.TraceID != "abc" ||
		e.Kind != KindServer || e.Level != LevelInfo || !e.Timestamp.Equal(now) {
		t.Errorf("got %+v", e)
	}
}

func TestNamesThatLookTheSame(t *testing.T) {
	for _, name := range []string{"check\u200bout", "\u202etuokcehc", "check\x00out", "\u200b", "a\nb"} {
		e := Event{Signal: Logs, Service: name, Message: "m"}
		if err := e.Normalize(now, time.Hour); err != nil || !strings.Contains(e.Service, "\uFFFD") {
			t.Errorf("%q became %q, %v", name, e.Service, err)
		}
	}
	e := Event{Signal: Logs, Service: "购物车 größe-🛒", Message: "m"}
	if err := e.Normalize(now, time.Hour); err != nil || e.Service != "购物车 größe-🛒" {
		t.Errorf("got %q, %v", e.Service, err)
	}
}

func TestNormalizeLevel(t *testing.T) {
	for in, want := range map[string]string{
		"": "INFO", "notice": "INFO", "warning": "WARN", " Error ": "ERROR",
		"fatal": "ERROR", "trace": "DEBUG", "made-up": "INFO",
	} {
		if got := NormalizeLevel(in); got != want {
			t.Errorf("NormalizeLevel(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestCanonicalMetadata(t *testing.T) {
	for in, want := range map[string]string{
		``:                                ``,
		`null`:                            ``,
		`{}`:                              ``,
		`{"id": 9007199254740993}`:        `{"id":9007199254740993}`,
		`{"a":"\ud800"}`:                  `{"a":"` + "\uFFFD" + `"}`, // DuckDB refuses lone surrogates
		` {"b":{"c":[1,null]}, "a":1.50}`: `{"a":1.50,"b":{"c":[1,null]}}`,
	} {
		got, err := CanonicalMetadata([]byte(in))
		if err != nil || string(got) != want {
			t.Errorf("CanonicalMetadata(%s) = %s, %v, want %s", in, got, err, want)
		}
	}
	for _, in := range []string{`[]`, `"x"`, `1`, `{`, `{} {}`} {
		if got, err := CanonicalMetadata([]byte(in)); err == nil {
			t.Errorf("CanonicalMetadata(%s) = %s, want an error", in, got)
		}
	}
}

func TestLongTextsAreCut(t *testing.T) {
	now := time.Now()
	normalize := func(message string, metadata map[string]any) Event {
		t.Helper()
		raw, err := EncodeMetadata(metadata)
		if err != nil {
			t.Fatal(err)
		}
		e := Event{Signal: Logs, Service: "a", Message: message, Metadata: raw}
		if err := e.Normalize(now, time.Hour); err != nil {
			t.Fatal(err)
		}
		if !utf8.ValidString(e.Message) || len(e.Message) > maxMessage+100 || len(e.Metadata) > maxMetadata || !json.Valid(e.Metadata) {
			t.Errorf("message of %d bytes, metadata of %d bytes", len(e.Message), len(e.Metadata))
		}
		return e
	}

	full := strings.Repeat("a", maxMessage)
	if e := normalize(full, map[string]any{"k": "v"}); e.Message != full || string(e.Metadata) != `{"k":"v"}` {
		t.Error("a message of the largest size was changed")
	}
	e := normalize("x"+strings.Repeat("é", maxMessage), map[string]any{
		"stack": strings.Repeat("<", 50_000), "id": json.Number("12345678901234567890"), "list": []any{"b"},
	})
	if !strings.HasSuffix(e.Message, "… [cut, 32769 bytes in total]") {
		t.Errorf("message ends with %q", e.Message[len(e.Message)-60:])
	}
	for _, want := range []string{`"id":12345678901234567890`, `"list":["b"]`, "[cut, 50000 bytes in total]"} {
		if !strings.Contains(string(e.Metadata), want) {
			t.Errorf("metadata lacks %s", want)
		}
	}
	many := map[string]any{}
	for i := range 10_000 {
		many[strconv.Itoa(i)] = i
	}
	if e := normalize("m", many); !strings.Contains(string(e.Metadata), `"dropped"`) {
		t.Errorf("metadata = %.100s", e.Metadata)
	}
}
