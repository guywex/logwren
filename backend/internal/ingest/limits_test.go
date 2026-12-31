package ingest

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"logwren/internal/event"
)

type discard struct{ events int }

func (d *discard) Submit(events []event.Event) (int, error) { d.events += len(events); return 0, nil }

// field encodes a protobuf message or string.
func field(num protowire.Number, content ...[]byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, num, protowire.BytesType), bytes.Join(content, nil))
}

func sendRaw(h http.Handler, path, contentType, encoding string, body []byte) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, bytes.NewReader(body))
	r.Header.Set("Content-Type", contentType)
	r.Header.Set("Content-Encoding", encoding)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// Each of these bodies fits in 10 MB, or a few KB compressed, but once took
// gigabytes to decode.
func TestDecodedSizeIsLimited(t *testing.T) {
	const n = maxBodyBytes - 1000
	deep := field(5, bytes.Repeat([]byte{0x0a, 0}, n/2-1000))
	for range 48 {
		deep = field(5, field(1, deep))
	}
	resource := field(1, field(1, field(1, []byte("k")), field(2, field(1, bytes.Repeat([]byte("x"), 200<<10)))))
	for name, tc := range map[string]struct {
		path, contentType string
		body              []byte
	}{
		"flat, empty":           {"/v1/logs", typeJSON, []byte("[" + strings.Repeat("{},", n/3) + "{}]")},
		"flat, not objects":     {"/v1/logs", typeJSON, []byte("[" + strings.Repeat("0,", n/2) + "0]")},
		"flat, deep":            {"/v1/logs", typeJSON, []byte(`{"message":` + strings.Repeat("[", 5000) + strings.Repeat("]", 5000) + "}")},
		"flat, metadata":        {"/v1/logs", typeJSON, []byte(`{"service_name":"a","message":"b","metadata":{"a":[` + strings.Repeat("0,", n/2) + "0]}}")},
		"OTLP JSON, empty":      {"/v1/logs", typeJSON, []byte(`{"resourceLogs":[{"scopeLogs":[{"logRecords":[` + strings.Repeat("{},", n/3) + "{}]}]}]}")},
		"protobuf, empty":       {"/v1/logs", typeProtobuf, field(1, field(2, bytes.Repeat([]byte{0x12, 0}, n/2)))},
		"protobuf, cut off":     {"/v1/logs", typeProtobuf, field(1, field(2, bytes.Repeat([]byte{0x12, 0}, n/2), []byte{0x12}))},
		"protobuf, attributes":  {"/v1/logs", typeProtobuf, field(1, field(2, field(2, bytes.Repeat([]byte{0x32, 0}, n/2))))},
		"protobuf, span events": {"/v1/traces", typeProtobuf, field(1, field(2, field(2, bytes.Repeat([]byte{0x5a, 0}, n/2))))},
		"protobuf, deep":        {"/v1/logs", typeProtobuf, field(1, field(2, field(2, field(5, deep))))},
		"large resource":        {"/v1/logs", typeProtobuf, field(1, resource, field(2, bytes.Repeat([]byte{0x12, 0}, 10_000)))},
	} {
		t.Run(name, func(t *testing.T) {
			var packed bytes.Buffer
			zw := gzip.NewWriter(&packed)
			_, _ = zw.Write(tc.body)
			_ = zw.Close()

			sink := &discard{}
			mux := http.NewServeMux()
			NewHandler(sink, time.Hour).Register(mux)
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			rec := sendRaw(mux, tc.path, tc.contentType, "gzip", packed.Bytes())
			runtime.ReadMemStats(&after)

			if rec.Code != http.StatusRequestEntityTooLarge || sink.events != 0 {
				t.Errorf("status %d, %d events: %.200s", rec.Code, sink.events, rec.Body)
			}
			if used := (after.TotalAlloc - before.TotalAlloc) >> 20; used > 600 {
				t.Errorf("%d KB took %d MB of memory", packed.Len()>>10, used)
			}
		})
	}
}

// The records of a resource share its name, which must not be worked on in full
// for each of them.
func TestLongServiceName(t *testing.T) {
	name := field(1, field(1, field(1, []byte("service.name")), field(2, field(1, bytes.Repeat([]byte("a\xff"), 1<<20)))))
	records := bytes.Repeat(field(2, field(5, field(1, []byte("m")))), maxEvents)
	sink := &discard{}
	mux := http.NewServeMux()
	NewHandler(sink, time.Hour).Register(mux)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	rec := sendRaw(mux, "/v1/logs", typeProtobuf, "", field(1, name, field(2, records)))
	runtime.ReadMemStats(&after)
	if rec.Code != http.StatusOK || sink.events != 0 || !strings.Contains(rec.Body.String(), "up to 256 bytes") {
		t.Errorf("status %d, %d events: %.200s", rec.Code, sink.events, rec.Body)
	}
	if used := (after.TotalAlloc - before.TotalAlloc) >> 20; used > 200 {
		t.Errorf("took %d MB of memory", used)
	}
}

func TestLargeBatchesAreAccepted(t *testing.T) {
	// 10,000 spans with 12 attributes, more than exporters send at once.
	var attrs, spans []byte
	for range 12 {
		attrs = append(attrs, field(9, field(1, []byte("http.request.method")), field(2, field(1, []byte("GET"))))...)
	}
	id := field(1, []byte("0123456789abcdef"))
	for range 10_000 {
		spans = append(spans, field(2, id, field(5, []byte("GET /")), attrs)...)
	}
	sink := &discard{}
	mux := http.NewServeMux()
	NewHandler(sink, time.Hour).Register(mux)
	rec := sendRaw(mux, "/v1/traces", typeProtobuf, "", field(1, field(2, spans)))
	if rec.Code != http.StatusOK || sink.events != 10_000 {
		t.Errorf("status %d, %d events: %.200s", rec.Code, sink.events, rec.Body)
	}
}

func TestBusy(t *testing.T) {
	sink := &discard{}
	h := NewHandler(sink, time.Hour)
	mux := http.NewServeMux()
	h.Register(mux)
	body := []byte(`{"service_name":"a","message":"[{\"b\",{["}`)
	if !h.receiving.TryAcquire(maxReceivingBytes) {
		t.Fatal("not free")
	}
	if rec := sendRaw(mux, "/v1/logs", typeJSON, "", body); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Errorf("status %d", rec.Code)
	}
	h.receiving.Release(maxReceivingBytes)
	if rec := sendRaw(mux, "/v1/logs", typeJSON, "", body); rec.Code != http.StatusAccepted {
		t.Errorf("status %d: %s", rec.Code, rec.Body)
	}
	// Everything must have been released, also by requests that failed.
	sendRaw(mux, "/v1/logs", typeJSON, "", []byte("{"))
	if !h.receiving.TryAcquire(maxReceivingBytes) || !h.decoding.TryAcquire(maxDecoding) || !h.values.TryAcquire(maxDecodingValues) {
		t.Error("a request did not release what it took")
	}
}

func FuzzDecode(f *testing.F) {
	f.Add(true, false, []byte(`[{"service_name":"a","message":"b","metadata":{"x":"\ud800"}}]`))
	f.Add(true, true, []byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[{"name":"a","traceId":"0af7651916cd43dd8448eb211c80319c"}]}]}]}`))
	f.Add(false, false, field(1, field(2, field(2, field(5, field(1, []byte("hi"))), field(6, field(1, []byte("k")))))))
	f.Fuzz(func(t *testing.T, asJSON, traces bool, body []byte) {
		contentType, path := typeProtobuf, "/v1/logs"
		if asJSON {
			contentType = typeJSON
		}
		if traces {
			path = "/v1/traces"
		}
		mux := http.NewServeMux()
		NewHandler(&discard{}, time.Hour).Register(mux)
		if rec := sendRaw(mux, path, contentType, "", body); rec.Code >= 500 {
			t.Errorf("status %d: %s", rec.Code, rec.Body)
		}
	})
}
