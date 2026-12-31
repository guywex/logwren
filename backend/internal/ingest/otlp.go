package ingest

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"

	"logwren/internal/event"
)

const (
	serviceNameKey = "service.name"
	unknownService = "unknown_service" // the default in the OTel specification
)

func decodeOTLP(signal event.Signal, contentType string, body []byte) (batch, error) {
	b := batch{otlp: true}
	var err error
	if signal == event.Traces {
		req := ptraceotlp.NewExportRequest()
		if err = unmarshalOTLP(req, contentType, body); err == nil {
			if req.Traces().SpanCount() > maxEvents {
				return batch{}, tooMany()
			}
			b.addSpans(req.Traces())
		}
	} else {
		req := plogotlp.NewExportRequest()
		if err = unmarshalOTLP(req, contentType, body); err == nil {
			if req.Logs().LogRecordCount() > maxEvents {
				return batch{}, tooMany()
			}
			b.addLogs(req.Logs())
		}
	}
	if err != nil {
		return batch{}, badRequest("invalid OTLP %s request: %v", signal, err)
	}
	if b.metadataBytes > maxMetadataBytes {
		return batch{}, &httpError{http.StatusRequestEntityTooLarge,
			fmt.Sprintf("the attributes of all events exceed %d MB, send smaller batches", maxMetadataBytes>>20)}
	}
	return b, nil
}

func unmarshalOTLP(req interface {
	UnmarshalJSON([]byte) error
	UnmarshalProto([]byte) error
}, contentType string, body []byte) error {
	if contentType == typeProtobuf {
		return req.UnmarshalProto(body)
	}
	return req.UnmarshalJSON(body)
}

func (b *batch) add(e event.Event, resource json.RawMessage, attrs pcommon.Map) {
	if b.metadataBytes > maxMetadataBytes {
		return // decodeOTLP will refuse the request
	}
	index := len(b.events) + len(b.rejected)
	metadata, err := otlpMetadata(resource, attrs)
	if err != nil {
		b.rejected = append(b.rejected, rejection{index, err.Error()})
		return
	}
	b.metadataBytes += len(metadata)
	e.Metadata = metadata
	b.events = append(b.events, e)
	b.indexes = append(b.indexes, index)
}

func (b *batch) addLogs(logs plog.Logs) {
	for _, rl := range logs.ResourceLogs().All() {
		resource := rl.Resource().Attributes()
		encoded, service := encodeResource(resource), serviceName(resource)
		for _, sl := range rl.ScopeLogs().All() {
			for _, r := range sl.LogRecords().All() {
				ts := r.Timestamp()
				if ts == 0 {
					ts = r.ObservedTimestamp()
				}
				b.add(event.Event{
					Signal:    event.Logs,
					Timestamp: otlpTime(ts),
					Service:   service,
					Level:     otlpLevel(r),
					Message:   r.Body().AsString(),
					TraceID:   r.TraceID().String(),
					SpanID:    r.SpanID().String(),
				}, encoded, r.Attributes())
			}
		}
	}
}

func (b *batch) addSpans(traces ptrace.Traces) {
	for _, rs := range traces.ResourceSpans().All() {
		resource := rs.Resource().Attributes()
		encoded, service := encodeResource(resource), serviceName(resource)
		for _, ss := range rs.ScopeSpans().All() {
			for _, s := range ss.Spans().All() {
				var duration float64
				// Clock adjustments can make a span end before it starts.
				if s.EndTimestamp() > s.StartTimestamp() {
					duration = float64(s.EndTimestamp()-s.StartTimestamp()) / float64(time.Millisecond)
				}
				level := event.LevelInfo
				if s.Status().Code() == ptrace.StatusCodeError {
					level = event.LevelError
				}
				b.add(event.Event{
					Signal:       event.Traces,
					Timestamp:    otlpTime(s.StartTimestamp()),
					Service:      service,
					Level:        level,
					Message:      s.Name(),
					TraceID:      s.TraceID().String(),
					SpanID:       s.SpanID().String(),
					ParentSpanID: s.ParentSpanID().String(),
					Kind:         otlpKind(s.Kind()),
					DurationMS:   &duration,
				}, encoded, s.Attributes())
			}
		}
	}
}

func otlpTime(ts pcommon.Timestamp) time.Time {
	if ts == 0 {
		return time.Time{}
	}
	return ts.AsTime()
}

func serviceName(resource pcommon.Map) string {
	if v, ok := resource.Get(serviceNameKey); ok && v.AsString() != "" {
		return v.AsString()
	}
	return unknownService
}

func otlpLevel(r plog.LogRecord) string {
	switch n := r.SeverityNumber(); {
	case n >= plog.SeverityNumberError:
		return event.LevelError
	case n >= plog.SeverityNumberWarn:
		return event.LevelWarn
	case n >= plog.SeverityNumberInfo:
		return event.LevelInfo
	case n >= plog.SeverityNumberTrace:
		return event.LevelDebug
	default:
		return r.SeverityText()
	}
}

func otlpKind(k ptrace.SpanKind) string {
	switch k {
	case ptrace.SpanKindServer:
		return event.KindServer
	case ptrace.SpanKindClient:
		return event.KindClient
	case ptrace.SpanKindProducer:
		return event.KindProducer
	case ptrace.SpanKindConsumer:
		return event.KindConsumer
	default:
		return event.KindInternal
	}
}

// encodeResource returns the attributes of a resource as JSON, or nil if there
// are none.
func encodeResource(resource pcommon.Map) json.RawMessage {
	raw := resource.AsRaw()
	delete(raw, serviceNameKey) // already a column
	encoded, err := event.EncodeMetadata(raw)
	if err == nil {
		encoded, err = event.FitMetadata(encoded)
	}
	if err != nil { // a number that JSON does not have, such as NaN
		encoded, _ = json.Marshal(map[string]string{"error": err.Error()})
	}
	return encoded
}

// otlpMetadata puts record attributes at the top level and resource attributes
// under "resource", so that the two cannot overwrite each other. A record
// attribute with that name is renamed.
func otlpMetadata(resource json.RawMessage, attrs pcommon.Map) ([]byte, error) {
	out := attrs.AsRaw()
	if own, ok := out["resource"]; ok {
		out["record.resource"] = own
		delete(out, "resource")
	}
	if resource != nil {
		out["resource"] = resource
	}
	return event.EncodeMetadata(out)
}

// writeOTLP sends the response the OTLP specification asks for: status 200,
// with a partial_success if some records were refused.
func writeOTLP(w http.ResponseWriter, signal event.Signal, contentType string, rejected []rejection) {
	var msg string
	if len(rejected) > 0 {
		msg = fmt.Sprintf("record %d: %s", rejected[0].Index, rejected[0].Error)
	}
	var res interface {
		MarshalJSON() ([]byte, error)
		MarshalProto() ([]byte, error)
	}
	if signal == event.Traces {
		r := ptraceotlp.NewExportResponse()
		r.PartialSuccess().SetRejectedSpans(int64(len(rejected)))
		r.PartialSuccess().SetErrorMessage(msg)
		res = r
	} else {
		r := plogotlp.NewExportResponse()
		r.PartialSuccess().SetRejectedLogRecords(int64(len(rejected)))
		r.PartialSuccess().SetErrorMessage(msg)
		res = r
	}

	marshal := res.MarshalJSON
	if contentType == typeProtobuf {
		marshal = res.MarshalProto
	}
	body, err := marshal()
	if err != nil {
		writeFailure(w, fmt.Errorf("encode OTLP response: %w", err))
		return
	}
	w.Header().Set("Content-Type", contentType)
	if _, err := w.Write(body); err != nil {
		slog.Debug("write response", "error", err) // the client went away
	}
}
