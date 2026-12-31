package ingest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"logwren/internal/event"
)

// flatEvent is one item of the simple JSON format. Logs and spans share it; for
// a span, message is the operation name and level ERROR marks a failure.
type flatEvent struct {
	Timestamp    json.RawMessage `json:"timestamp"`
	ServiceName  string          `json:"service_name"`
	Level        string          `json:"level"`
	Message      string          `json:"message"`
	TraceID      string          `json:"trace_id"`
	SpanID       string          `json:"span_id"`
	ParentSpanID string          `json:"parent_span_id"`
	Kind         string          `json:"kind"`
	DurationMS   *float64        `json:"duration_ms"`
	Metadata     json.RawMessage `json:"metadata"`
}

func decode(signal event.Signal, contentType string, body []byte) (batch, error) {
	if contentType == typeProtobuf {
		return decodeOTLP(signal, contentType, body)
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return batch{}, badRequest("empty body")
	}
	if body[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(body, &items); err != nil {
			return batch{}, badRequest("invalid JSON: %v", err)
		}
		if len(items) > maxEvents {
			return batch{}, tooMany()
		}
		return decodeFlat(signal, items), nil
	}

	var probe struct {
		ResourceLogs  json.RawMessage `json:"resourceLogs"`
		ResourceSpans json.RawMessage `json:"resourceSpans"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return batch{}, badRequest("invalid JSON: %v", err)
	}
	if probe.ResourceLogs != nil || probe.ResourceSpans != nil {
		return decodeOTLP(signal, contentType, body)
	}
	return decodeFlat(signal, []json.RawMessage{body}), nil
}

// decodeFlat decodes items one by one so that a bad one does not cost the
// client the rest of its batch.
func decodeFlat(signal event.Signal, items []json.RawMessage) batch {
	b := batch{events: make([]event.Event, 0, len(items)), indexes: make([]int, 0, len(items))}
	for i, item := range items {
		e, err := decodeFlatEvent(signal, item)
		if err != nil {
			b.rejected = append(b.rejected, rejection{i, err.Error()})
			continue
		}
		b.events = append(b.events, e)
		b.indexes = append(b.indexes, i)
	}
	return b
}

func decodeFlatEvent(signal event.Signal, raw json.RawMessage) (event.Event, error) {
	var f flatEvent
	if err := json.Unmarshal(raw, &f); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) && typeErr.Field != "" {
			return event.Event{}, fmt.Errorf("%s must not be a JSON %s", typeErr.Field, typeErr.Value)
		}
		return event.Event{}, errors.New("must be a JSON object")
	}
	ts, err := parseTimestamp(f.Timestamp)
	if err != nil {
		return event.Event{}, err
	}
	metadata, err := event.CanonicalMetadata(f.Metadata)
	if err != nil {
		return event.Event{}, err
	}
	return event.Event{
		Signal:       signal,
		Timestamp:    ts,
		Service:      f.ServiceName,
		Level:        f.Level,
		Message:      f.Message,
		TraceID:      f.TraceID,
		SpanID:       f.SpanID,
		ParentSpanID: f.ParentSpanID,
		Kind:         f.Kind,
		DurationMS:   f.DurationMS,
		Metadata:     metadata,
	}, nil
}

var errTimestamp = errors.New("timestamp must be RFC 3339 or Unix time in s, ms, us or ns")

// parseTimestamp accepts an RFC 3339 string or a Unix time. The unit of a Unix
// time is inferred from its size, which is unambiguous between 1973 and 5138.
// A missing timestamp returns the zero time.
func parseTimestamp(raw json.RawMessage) (time.Time, error) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return time.Time{}, nil
	}
	text := string(raw)
	if raw[0] == '"' {
		if err := json.Unmarshal(raw, &text); err != nil {
			return time.Time{}, errTimestamp
		}
		if t, err := time.Parse(time.RFC3339Nano, text); err == nil {
			return t, nil
		}
		// Fall through: nanoseconds are often sent as a quoted number.
	}

	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		switch {
		case n <= 0:
			return time.Time{}, errTimestamp
		case n < 1e11:
			return time.Unix(n, 0), nil
		case n < 1e14:
			return time.UnixMilli(n), nil
		case n < 1e17:
			return time.UnixMicro(n), nil
		default:
			return time.Unix(0, n), nil
		}
	}
	// Fractional seconds or milliseconds, such as Python's time.time().
	f, err := strconv.ParseFloat(text, 64)
	if err != nil || !(f > 0 && f < 1e14) {
		return time.Time{}, errTimestamp
	}
	if f < 1e11 {
		f *= 1000
	}
	return time.UnixMicro(int64(math.Round(f * 1000))), nil
}
