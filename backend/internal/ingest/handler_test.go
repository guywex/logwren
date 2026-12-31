package ingest

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"

	"logwren/internal/event"
	"logwren/internal/pipeline"
)

var now = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

type fakeSink struct {
	events []event.Event
	err    error
}

func (f *fakeSink) Submit(events []event.Event) (int, error) {
	if f.err != nil {
		return 0, f.err
	}
	f.events = append(f.events, events...)
	return 0, nil
}

func post(sink *fakeSink, path, contentType, encoding string, body []byte) *httptest.ResponseRecorder {
	h := NewHandler(sink, 24*time.Hour)
	h.now = func() time.Time { return now }
	mux := http.NewServeMux()
	h.Register(mux)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestFlatLog(t *testing.T) {
	var sink fakeSink
	rec := post(&sink, "/v1/logs", "application/json; charset=utf-8", "", []byte(`{
		"timestamp": "2026-06-01T13:59:58.123456+02:00", "service_name": "api", "level": "error",
		"message": "boom", "trace_id": "ABC", "duration_ms": 12.5, "metadata": {"user": 7}}`))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	e := sink.events[0]
	if !e.Timestamp.Equal(time.Date(2026, 6, 1, 11, 59, 58, 123456000, time.UTC)) || e.Service != "api" ||
		e.Level != "ERROR" || e.Message != "boom" || e.TraceID != "abc" || *e.DurationMS != 12.5 ||
		string(e.Metadata) != `{"user":7}` || e.Signal != event.Logs {
		t.Errorf("got %+v", e)
	}
}

func TestPartiallyValidBatch(t *testing.T) {
	var sink fakeSink
	rec := post(&sink, "/v1/logs", typeJSON, "", []byte(`[
		{"service_name": "api"},
		{"service_name": "api", "message": "ok"},
		{"service_name": "api", "message": "x", "duration_ms": "5"},
		7]`))
	var res response
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusAccepted || res.Accepted != 1 || res.Rejected != 3 || len(sink.events) != 1 {
		t.Fatalf("status %d, response %+v", rec.Code, res)
	}
	for i, want := range []int{0, 2, 3} {
		if res.Errors[i].Index != want {
			t.Errorf("errors[%d].index = %d, want %d", i, res.Errors[i].Index, want)
		}
	}
}

func TestBadRequests(t *testing.T) {
	big := []byte(`{"service_name":"api","message":"` + strings.Repeat("a", maxBodyBytes) + `"}`)
	tests := map[string]struct {
		contentType, encoding string
		body                  []byte
		want                  int
	}{
		"form content type":   {"text/plain", "", []byte(`{}`), 415},
		"no content type":     {"", "", []byte(`{}`), 415},
		"unknown encoding":    {typeJSON, "br", []byte(`{}`), 415},
		"empty":               {typeJSON, "", nil, 400},
		"truncated":           {typeJSON, "", []byte(`[{`), 400},
		"scalar":              {typeJSON, "", []byte(`5`), 400},
		"nothing valid":       {typeJSON, "", []byte(`[{}]`), 400},
		"not gzip":            {typeJSON, "gzip", []byte(`{}`), 400},
		"too large":           {typeJSON, "", big, 413},
		"too large unzipped":  {typeJSON, "gzip", zip(t, big), 413},
		"malformed protobuf":  {typeProtobuf, "", []byte("\xff\xff"), 400},
		"malformed OTLP JSON": {typeJSON, "", []byte(`{"resourceLogs":[{"scopeLogs":5}]}`), 400},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var sink fakeSink
			rec := post(&sink, "/v1/logs", tt.contentType, tt.encoding, tt.body)
			if rec.Code != tt.want {
				t.Errorf("status %d, want %d: %s", rec.Code, tt.want, rec.Body)
			}
			if len(sink.events) != 0 {
				t.Errorf("%d events were stored", len(sink.events))
			}
		})
	}
}

func TestQueueFullAsksForRetry(t *testing.T) {
	sink := fakeSink{err: pipeline.ErrQueueFull}
	rec := post(&sink, "/v1/logs", typeJSON, "", []byte(`{"service_name":"api","message":"x"}`))
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Errorf("status %d, headers %v", rec.Code, rec.Header())
	}
}

func TestOTLPLogs(t *testing.T) {
	logs := plog.NewLogs()
	rl := logs.ResourceLogs().AppendEmpty()
	rl.Resource().Attributes().PutStr("service.name", "api")
	rl.Resource().Attributes().PutStr("host.name", "web-1")
	records := rl.ScopeLogs().AppendEmpty().LogRecords()
	r := records.AppendEmpty()
	r.SetTimestamp(pcommon.NewTimestampFromTime(now))
	r.SetSeverityNumber(plog.SeverityNumberFatal)
	r.Body().SetStr("boom")
	r.Attributes().PutInt("http.status_code", 500)
	r.SetTraceID([16]byte{1, 2})
	records.AppendEmpty() // has no body, so it must be reported as rejected
	req := plogotlp.NewExportRequestFromLogs(logs)

	checkOTLP(t, "/v1/logs", req, func(t *testing.T, sink *fakeSink, body []byte, contentType string) {
		if len(sink.events) != 1 {
			t.Fatalf("got %d events, want 1", len(sink.events))
		}
		e := sink.events[0]
		if e.Service != "api" || e.Level != "ERROR" || e.Message != "boom" || !e.Timestamp.Equal(now) ||
			e.TraceID != "01020000000000000000000000000000" || e.SpanID != "" ||
			string(e.Metadata) != `{"http.status_code":500,"resource":{"host.name":"web-1"}}` {
			t.Errorf("got %+v, metadata %s", e, e.Metadata)
		}
		res := plogotlp.NewExportResponse()
		unmarshal := res.UnmarshalJSON
		if contentType == typeProtobuf {
			unmarshal = res.UnmarshalProto
		}
		if err := unmarshal(body); err != nil {
			t.Fatalf("response: %v", err)
		}
		if n := res.PartialSuccess().RejectedLogRecords(); n != 1 {
			t.Errorf("%d rejected records, want 1", n)
		}
	})
}

func TestOTLPSpans(t *testing.T) {
	traces := ptrace.NewTraces()
	rs := traces.ResourceSpans().AppendEmpty()
	s := rs.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	s.SetName("GET /")
	s.SetKind(ptrace.SpanKindClient)
	s.SetTraceID([16]byte{1})
	s.SetSpanID([8]byte{2})
	s.SetParentSpanID([8]byte{3})
	s.SetStartTimestamp(pcommon.NewTimestampFromTime(now))
	s.SetEndTimestamp(pcommon.NewTimestampFromTime(now.Add(1500 * time.Microsecond)))
	s.Status().SetCode(ptrace.StatusCodeError)
	req := ptraceotlp.NewExportRequestFromTraces(traces)

	checkOTLP(t, "/v1/traces", req, func(t *testing.T, sink *fakeSink, _ []byte, _ string) {
		if len(sink.events) != 1 {
			t.Fatalf("got %d events, want 1", len(sink.events))
		}
		e := sink.events[0]
		if e.Service != unknownService || e.Level != "ERROR" || e.Message != "GET /" || e.Kind != "CLIENT" ||
			*e.DurationMS != 1.5 || e.SpanID != "0200000000000000" || e.ParentSpanID != "0300000000000000" {
			t.Errorf("got %+v", e)
		}
	})
}

// checkOTLP sends req as JSON and as gzipped protobuf, the two forms that
// OpenTelemetry exporters use.
func checkOTLP(t *testing.T, path string, req interface {
	MarshalJSON() ([]byte, error)
	MarshalProto() ([]byte, error)
}, check func(t *testing.T, sink *fakeSink, body []byte, contentType string)) {
	t.Helper()
	asJSON, err := req.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	asProto, err := req.MarshalProto()
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		contentType, encoding string
		body                  []byte
	}{{typeJSON, "", asJSON}, {typeProtobuf, "gzip", zip(t, asProto)}} {
		t.Run(tt.contentType, func(t *testing.T) {
			var sink fakeSink
			rec := post(&sink, path, tt.contentType, tt.encoding, tt.body)
			if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != tt.contentType {
				t.Fatalf("status %d, headers %v: %s", rec.Code, rec.Header(), rec.Body)
			}
			check(t, &sink, rec.Body.Bytes(), tt.contentType)
		})
	}
}

func TestParseTimestamp(t *testing.T) {
	want := time.Date(2026, 6, 1, 12, 0, 0, 500_000_000, time.UTC)
	for _, in := range []string{
		`"2026-06-01T12:00:00.5Z"`,
		`1780315200.5`,
		`1780315200500`,
		`1780315200500.0`,
		`1780315200500000`,
		`1780315200500000000`,
		`"1780315200500000000"`,
	} {
		if got, err := parseTimestamp(json.RawMessage(in)); err != nil || !got.Equal(want) {
			t.Errorf("parseTimestamp(%s) = %v, %v, want %v", in, got, err, want)
		}
	}
	for _, in := range []string{`"yesterday"`, `""`, `-5`, `0`, `true`, `{}`, `1e300`, `"NaN"`} {
		if got, err := parseTimestamp(json.RawMessage(in)); err == nil {
			t.Errorf("parseTimestamp(%s) = %v, want an error", in, got)
		}
	}
}

func zip(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func BenchmarkDecodeFlat(b *testing.B) {
	items := make([]string, 1000)
	for i := range items {
		items[i] = fmt.Sprintf(`{"timestamp":"2026-06-01T12:00:00Z","service_name":"api","level":"INFO","message":"request %d","metadata":{"user":%d}}`, i, i)
	}
	body := []byte("[" + strings.Join(items, ",") + "]")
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		if _, err := decode(event.Logs, typeJSON, body); err != nil {
			b.Fatal(err)
		}
	}
}
