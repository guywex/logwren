// Package event defines the normalized record that every ingestion format is
// converted into, and the validation rules that protect the database.
package event

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
)

// Signal is the kind of telemetry an event carries. It selects the table the
// event is stored in.
type Signal string

const (
	Logs   Signal = "logs"
	Traces Signal = "traces"
)

// Levels are collapsed to four so that "show me errors" is always the single
// predicate level = 'ERROR', for people and for generated SQL alike.
const (
	LevelDebug = "DEBUG"
	LevelInfo  = "INFO"
	LevelWarn  = "WARN"
	LevelError = "ERROR"
)

// Span kinds, using OpenTelemetry names.
const (
	KindServer   = "SERVER"
	KindClient   = "CLIENT"
	KindInternal = "INTERNAL"
	KindProducer = "PRODUCER"
	KindConsumer = "CONSUMER"
)

// MaxClockSkew is how far in the future a timestamp may be. Retention evicts
// the oldest data first, so a record dated in the year 3000 would never leave.
const MaxClockSkew = 10 * time.Minute

// Limits for one event. DuckDB works on 2048 rows at a time in each thread, so
// long texts need a lot of memory. Longer ones are cut: the start of a stack
// trace is worth more than an error.
const (
	maxMessage  = 16 << 10
	maxMetadata = 16 << 10
	maxIDLength = 256 // also for names
	// A longer duration is a mistake, and would ruin every chart it is in.
	maxDurationMS = 365 * 24 * 3600 * 1000
)

// Event is one log record or one span. For spans, Message is the operation name
// and Timestamp is the start time.
type Event struct {
	Signal       Signal
	Timestamp    time.Time
	Service      string
	Level        string
	Message      string
	TraceID      string
	SpanID       string
	ParentSpanID string
	Kind         string // spans only
	DurationMS   *float64
	// Metadata is a JSON object produced by CanonicalMetadata, or nil.
	Metadata json.RawMessage
}

// Size is the content size of the event in bytes. It excludes JSON punctuation
// and field names, so cost estimates based on it are conservative.
func (e *Event) Size() int64 {
	const fixedFields = 16 // timestamp and duration
	return int64(fixedFields + len(e.Service) + len(e.Level) + len(e.Message) +
		len(e.TraceID) + len(e.SpanID) + len(e.ParentSpanID) + len(e.Kind) + len(e.Metadata))
}

var errLongID = fmt.Errorf("service_name and IDs can have up to %d bytes", maxIDLength)

// Normalize cleans the event in place and reports why it cannot be stored, if
// it cannot. Events older than maxAge are refused because retention would
// delete them immediately.
func (e *Event) Normalize(now time.Time, maxAge time.Duration) error {
	// Check this first: all records of an OTLP resource share one name, so
	// cleaning a long one for each of them takes gigabytes.
	if max(len(e.Service), len(e.TraceID), len(e.SpanID), len(e.ParentSpanID)) > maxIDLength {
		return errLongID
	}
	e.Service = cleanID(e.Service)
	e.TraceID = strings.ToLower(cleanID(e.TraceID))
	e.SpanID = strings.ToLower(cleanID(e.SpanID))
	e.ParentSpanID = strings.ToLower(cleanID(e.ParentSpanID))
	e.Message = strings.ToValidUTF8(cut(e.Message, maxMessage), "\uFFFD")
	e.Level = NormalizeLevel(e.Level)

	switch {
	case e.Service == "":
		return errors.New("service_name is required")
	case strings.TrimSpace(e.Message) == "":
		return errors.New("message is required")
	case max(len(e.Service), len(e.TraceID), len(e.SpanID), len(e.ParentSpanID)) > maxIDLength:
		return errLongID
	case e.DurationMS != nil && !(*e.DurationMS >= 0 && *e.DurationMS <= maxDurationMS): // also refuses NaN
		return errors.New("duration_ms must be from 0 to one year")
	}

	if e.Timestamp.IsZero() {
		e.Timestamp = now
	}
	e.Timestamp = e.Timestamp.UTC()
	if e.Timestamp.After(now.Add(MaxClockSkew)) {
		return fmt.Errorf("timestamp is more than %s in the future", MaxClockSkew)
	}
	if e.Timestamp.Before(now.Add(-maxAge)) {
		return fmt.Errorf("timestamp is older than the %s retention period", maxAge)
	}

	var err error
	if e.Metadata, err = FitMetadata(e.Metadata); err != nil {
		return err
	}

	if e.Signal == Traces {
		if e.TraceID == "" {
			return errors.New("trace_id is required for spans")
		}
		if e.DurationMS == nil {
			return errors.New("duration_ms is required for spans")
		}
		kind, err := normalizeKind(e.Kind)
		if err != nil {
			return err
		}
		e.Kind = kind
	}
	return nil
}

// cut shortens a text to about limit bytes and says so in the text.
func cut(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	// This can split a character, but everything is made valid UTF-8 later.
	return fmt.Sprintf("%s… [cut, %d bytes in total]", strings.ToValidUTF8(s[:limit], ""), len(s))
}

// FitMetadata cuts long texts in metadata that is too large, or drops all of it
// if that is not enough. The metadata must come from EncodeMetadata.
func FitMetadata(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) <= maxMetadata {
		return raw, nil
	}
	for _, limit := range []int{maxMetadata / 2, maxMetadata / 8, maxMetadata / 64} {
		// Start over each time, so that the texts state their original size.
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var obj map[string]any
		if err := dec.Decode(&obj); err != nil {
			return nil, fmt.Errorf("metadata is not valid JSON: %w", err)
		}
		cutTexts(obj, limit)
		out, err := EncodeMetadata(obj)
		if err != nil {
			return nil, err
		}
		if len(out) <= maxMetadata {
			return out, nil
		}
	}
	return EncodeMetadata(map[string]any{
		"dropped": fmt.Sprintf("metadata of %d bytes, the limit is %d", len(raw), maxMetadata),
	})
}

// cutTexts shortens the texts in v, which it changes and returns.
func cutTexts(v any, limit int) any {
	switch v := v.(type) {
	case string:
		return cut(v, limit)
	case map[string]any:
		for key, item := range v {
			v[key] = cutTexts(item, limit)
		}
	case []any:
		for i, item := range v {
			v[i] = cutTexts(item, limit)
		}
	}
	return v
}

// cleanID also replaces characters that are invisible or change the direction of
// the text, because they make different names look the same.
func cleanID(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Cc, unicode.Cf) {
			return unicode.ReplacementChar
		}
		return r // Map replaces invalid UTF-8 as well
	}, s))
}

// NormalizeLevel maps the names used by common logging libraries to the four
// stored levels. Unrecognized names become INFO: a log tool should not lose a
// line because its level is unusual.
func NormalizeLevel(level string) string {
	switch strings.ToUpper(strings.TrimSpace(level)) {
	case "TRACE", "DEBUG", "VERBOSE", "FINE", "FINER", "FINEST":
		return LevelDebug
	case "WARN", "WARNING":
		return LevelWarn
	case "ERROR", "ERR", "SEVERE", "CRITICAL", "CRIT", "FATAL", "PANIC", "ALERT", "EMERG", "EMERGENCY":
		return LevelError
	default:
		return LevelInfo
	}
}

func normalizeKind(kind string) (string, error) {
	switch k := strings.ToUpper(strings.TrimSpace(kind)); k {
	case "":
		// A minimal payload (service, message, duration) describes a handled
		// request, so it should count towards request volume.
		return KindServer, nil
	case KindServer, KindClient, KindInternal, KindProducer, KindConsumer:
		return k, nil
	default:
		return "", fmt.Errorf("unknown span kind %.50q", kind)
	}
}

// CanonicalMetadata decodes and re-encodes a JSON object.
//
// The round trip matters. Go accepts input that DuckDB's JSON functions refuse
// (a lone surrogate such as "\ud800"), and a single such row makes every query
// that reads metadata fail for the whole table.
func CanonicalMetadata(raw []byte) (json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	if raw[0] != '{' {
		return nil, errors.New("metadata must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // keep 64-bit IDs exact
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, fmt.Errorf("metadata is not valid JSON: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("metadata has trailing data")
	}
	return EncodeMetadata(obj)
}

// EncodeMetadata encodes obj, returning nil for an empty object.
func EncodeMetadata(obj map[string]any) (json.RawMessage, error) {
	if len(obj) == 0 {
		return nil, nil
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("encode metadata: %w", err)
	}
	return out, nil
}
