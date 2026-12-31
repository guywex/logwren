// Package ingest implements the HTTP ingestion endpoints. Both accept a simple
// flat JSON format and OpenTelemetry's OTLP/HTTP (JSON or protobuf).
package ingest

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/semaphore"

	"logwren/internal/event"
	"logwren/internal/pipeline"
)

const (
	// maxBodyBytes applies before and after decompression.
	maxBodyBytes = 10 << 20
	maxEvents    = 50_000 // in one request
	// maxMetadataBytes limits the metadata of all events in one request. In
	// OTLP, the attributes of a resource are sent once but stored in each event.
	maxMetadataBytes = 32 << 20

	// Together with the limits above, these bound the memory that all requests
	// need: for what is being received, and for decoding, which takes more.
	maxReceivingBytes = 128 << 20
	maxDecoding       = 2
	maxDecodingValues = maxValues

	readTimeout = 30 * time.Second // for a large body on a slow connection

	// maxReportedErrors limits the error list in a response.
	maxReportedErrors = 10

	typeJSON     = "application/json"
	typeProtobuf = "application/x-protobuf"
)

// Submitter queues events for storage. *pipeline.Pipeline implements it.
type Submitter interface {
	Submit([]event.Event) (sampledOut int, err error)
}

type Handler struct {
	sink   Submitter
	maxAge time.Duration
	now    func() time.Time

	receiving *semaphore.Weighted
	decoding  *semaphore.Weighted
	values    *semaphore.Weighted
}

// NewHandler returns a handler that refuses events older than maxAge.
func NewHandler(sink Submitter, maxAge time.Duration) *Handler {
	return &Handler{
		sink: sink, maxAge: maxAge, now: time.Now,
		receiving: semaphore.NewWeighted(maxReceivingBytes),
		decoding:  semaphore.NewWeighted(maxDecoding),
		values:    semaphore.NewWeighted(maxDecodingValues),
	}
}

// Register adds the ingestion routes to mux.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/logs", h.serve(event.Logs))
	mux.HandleFunc("POST /v1/traces", h.serve(event.Traces))
}

type rejection struct {
	Index int    `json:"index"`
	Error string `json:"error"`
}

type response struct {
	Accepted   int         `json:"accepted"`
	SampledOut int         `json:"sampled_out"`
	Rejected   int         `json:"rejected"`
	Errors     []rejection `json:"errors,omitempty"`
}

// batch is a decoded request body.
type batch struct {
	events []event.Event
	// indexes holds the position of each event in the request.
	indexes  []int
	rejected []rejection
	otlp     bool
	// metadataBytes is the size of the metadata of all events.
	metadataBytes int
}

// errBusy means that other requests need all the memory set aside for them.
var errBusy = errors.New("too many requests at once")

// httpError is an error with the status code to send for it.
type httpError struct {
	status int
	msg    string
}

func (e *httpError) Error() string { return e.msg }

func badRequest(format string, args ...any) error {
	return &httpError{http.StatusBadRequest, fmt.Sprintf(format, args...)}
}

func (h *Handler) serve(signal event.Signal) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		// Insisting on these types also stops web pages from posting here
		// through a visitor's browser: they are not allowed without CORS.
		if err != nil || (contentType != typeJSON && contentType != typeProtobuf) {
			writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be "+typeJSON+" or "+typeProtobuf)
			return
		}
		// Only clients with the key get this much time.
		if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(readTimeout)); err != nil {
			slog.Debug("set read deadline", "error", err)
		}
		size := int64(maxBodyBytes)
		if r.ContentLength >= 0 {
			size = min(size, r.ContentLength)
		}
		if !h.receiving.TryAcquire(size) {
			writeFailure(w, errBusy)
			return
		}
		defer h.receiving.Release(size)
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
		if err != nil {
			writeFailure(w, bodyError(err))
			return
		}

		if err := h.decoding.Acquire(r.Context(), 1); err != nil {
			return // the client went away
		}
		defer h.decoding.Release(1)
		body, err = decompress(r.Header.Get("Content-Encoding"), body)
		if err != nil {
			writeFailure(w, err)
			return
		}
		values, err := checkShape(contentType, body)
		if err != nil {
			writeFailure(w, err)
			return
		}
		if err := h.values.Acquire(r.Context(), int64(values)); err != nil {
			return
		}
		defer h.values.Release(int64(values))
		b, err := decode(signal, contentType, body)
		if err != nil {
			writeFailure(w, err)
			return
		}

		valid := h.normalize(&b)
		sampledOut, err := h.sink.Submit(valid)
		if err != nil {
			writeFailure(w, err)
			return
		}
		if b.otlp {
			writeOTLP(w, signal, contentType, b.rejected)
			return
		}

		res := response{
			Accepted:   len(valid) - sampledOut,
			SampledOut: sampledOut,
			Rejected:   len(b.rejected),
			Errors:     b.rejected[:min(len(b.rejected), maxReportedErrors)],
		}
		status := http.StatusAccepted
		if len(valid) == 0 && len(b.rejected) > 0 {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, res)
	}
}

// normalize returns the storable events and adds the others to b.rejected.
func (h *Handler) normalize(b *batch) []event.Event {
	now := h.now()
	valid := b.events[:0]
	for i := range b.events {
		if err := b.events[i].Normalize(now, h.maxAge); err != nil {
			b.rejected = append(b.rejected, rejection{b.indexes[i], err.Error()})
			continue
		}
		valid = append(valid, b.events[i])
	}
	slices.SortFunc(b.rejected, func(x, y rejection) int { return x.Index - y.Index })
	return valid
}

func decompress(encoding string, body []byte) ([]byte, error) {
	switch encoding = strings.ToLower(encoding); encoding {
	case "", "identity":
		return body, nil
	case "gzip":
	default:
		return nil, &httpError{http.StatusUnsupportedMediaType, fmt.Sprintf("unsupported Content-Encoding %q", encoding)}
	}
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, bodyError(err)
	}
	// Limit the decompressed size too: a small gzip body can expand 1000x.
	body, err = io.ReadAll(io.LimitReader(zr, maxBodyBytes+1))
	if err != nil {
		return nil, bodyError(err)
	}
	if len(body) > maxBodyBytes {
		return nil, tooLarge()
	}
	return body, nil
}

func bodyError(err error) error {
	var limit *http.MaxBytesError
	if errors.As(err, &limit) {
		return tooLarge()
	}
	return badRequest("read body: %v", err)
}

func tooMany() error {
	return &httpError{http.StatusRequestEntityTooLarge, fmt.Sprintf("body has more than %d events, send smaller batches", maxEvents)}
}

func tooLarge() error {
	return &httpError{http.StatusRequestEntityTooLarge, fmt.Sprintf("body exceeds %d MB, send smaller batches", maxBodyBytes>>20)}
}

func writeFailure(w http.ResponseWriter, err error) {
	var he *httpError
	switch {
	case errors.As(err, &he):
		writeError(w, he.status, he.msg)
	case errors.Is(err, pipeline.ErrQueueFull), errors.Is(err, errBusy):
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, err.Error())
	default:
		slog.Error("ingest request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", typeJSON)
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Debug("write response", "error", err) // the client went away
	}
}
