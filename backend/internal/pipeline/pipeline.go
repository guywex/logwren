// Package pipeline sits between the HTTP handlers and the database. It applies
// DEBUG sampling, buffers events in bounded memory and writes them in batches.
package pipeline

import (
	"context"
	"errors"
	"hash/fnv"
	"log/slog"
	"math"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"logwren/internal/event"
	"logwren/internal/store"
)

const (
	maxChunkEvents = 20_000
	maxQueueBytes  = 64 << 20
	wakeEvents     = 10_000 // flush early once this many events are waiting
	maxUsageKeys   = 10_000 // counted separately between two flushes
	eventOverhead  = 256    // approximate Go struct and slice overhead per event

	// Queries share the database's memory limit, so an expensive one can make
	// writes fail while it runs. The retries last about 25 seconds, longer than
	// store.QueryTimeout, so that this delays events but does not lose them.
	maxAttempts     = 8
	firstRetryDelay = 200 * time.Millisecond

	retentionInterval = 10 * time.Minute
	shutdownTimeout   = 10 * time.Second
)

// ErrQueueFull means the database cannot keep up. Clients should retry later.
var ErrQueueFull = errors.New("ingest queue is full")

// Storage is the part of store.Store that the pipeline needs.
type Storage interface {
	Write(context.Context, []event.Event) error
	AddUsage(context.Context, map[store.UsageKey]store.Usage) error
	ApplyRetention(context.Context, time.Time) error
}

type Options struct {
	FlushInterval   time.Duration
	DebugSampleRate float64
	// MaxChunkBytes bounds one database transaction.
	MaxChunkBytes int64
}

// Counters are totals since the process started. Every event that is not
// stored is counted in exactly one of the last three.
type Counters struct {
	Received          int64 `json:"received"`
	Stored            int64 `json:"stored"`
	SampledOut        int64 `json:"sampled_out"`
	DroppedStorageCap int64 `json:"dropped_storage_cap"`
	DroppedWriteError int64 `json:"dropped_write_error"`
}

type Pipeline struct {
	storage Storage
	opts    Options
	wake    chan struct{}

	mu          sync.Mutex
	pending     []event.Event
	usage       map[store.UsageKey]store.Usage
	queuedBytes int64 // pending plus the batch being written

	received, stored, sampledOut, droppedCap, droppedErr atomic.Int64
}

func New(storage Storage, opts Options) *Pipeline {
	return &Pipeline{
		storage: storage,
		opts:    opts,
		wake:    make(chan struct{}, 1),
		usage:   map[store.UsageKey]store.Usage{},
	}
}

func (p *Pipeline) Counters() Counters {
	return Counters{
		Received:          p.received.Load(),
		Stored:            p.stored.Load(),
		SampledOut:        p.sampledOut.Load(),
		DroppedStorageCap: p.droppedCap.Load(),
		DroppedWriteError: p.droppedErr.Load(),
	}
}

// Submit queues normalized events and returns how many were sampled out. It
// takes all of them or, with ErrQueueFull, none, so a client can safely retry.
//
// Queued events are in memory until the next flush. A crash can lose up to one
// flush interval of data; a normal shutdown loses none.
func (p *Pipeline) Submit(events []event.Event) (sampledOut int, err error) {
	keep := make([]event.Event, 0, len(events))
	usage := make(map[store.UsageKey]store.Usage)
	var keptBytes int64
	for i := range events {
		e := &events[i]
		key := store.UsageKey{
			Day:     e.Timestamp.UTC().Truncate(24 * time.Hour),
			Signal:  e.Signal,
			Service: e.Service,
			Level:   e.Level,
		}
		u := usage[key]
		u.ReceivedEvents++
		u.ReceivedBytes += e.Size()
		if p.keep(e) {
			keep = append(keep, *e)
			keptBytes += queueCost(e)
		} else {
			u.SampledOutEvents++
			sampledOut++
		}
		usage[key] = u
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	// An empty queue takes any request, so that a large one cannot be refused
	// forever.
	if p.queuedBytes > 0 && p.queuedBytes+keptBytes > maxQueueBytes {
		return 0, ErrQueueFull
	}
	p.pending = append(p.pending, keep...)
	p.queuedBytes += keptBytes
	mergeUsage(p.usage, usage)
	p.received.Add(int64(len(events)))
	p.sampledOut.Add(int64(sampledOut))
	if len(p.pending) >= wakeEvents {
		select {
		case p.wake <- struct{}{}:
		default:
		}
	}
	return sampledOut, nil
}

func queueCost(e *event.Event) int64 { return e.Size() + eventOverhead }

// keep decides whether an event is stored. Only DEBUG logs are ever sampled.
// The decision depends on the trace ID, so a trace keeps all of its DEBUG logs
// or none of them, across every service.
func (p *Pipeline) keep(e *event.Event) bool {
	if e.Signal != event.Logs || e.Level != event.LevelDebug || p.opts.DebugSampleRate >= 1 {
		return true
	}
	if e.TraceID == "" {
		return rand.Float64() < p.opts.DebugSampleRate
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(e.TraceID)) // never fails
	return float64(mix(h.Sum64()))/math.MaxUint64 < p.opts.DebugSampleRate
}

// mix is the SplitMix64 finalizer. FNV alone leaves the high bits of similar
// short IDs correlated, which would skew the sample rate.
func mix(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	return x ^ x>>31
}

// Run writes queued events until ctx is cancelled, then flushes what is left.
// It returns an error only if the database became unusable.
func (p *Pipeline) Run(ctx context.Context) error {
	flush := time.NewTicker(p.opts.FlushInterval)
	defer flush.Stop()
	retention := time.NewTicker(retentionInterval)
	defer retention.Stop()

	// Work that has started is allowed to finish during shutdown.
	work := context.WithoutCancel(ctx)

	if err := p.applyRetention(work); err != nil {
		return err
	}
	for {
		var err error
		select {
		case <-ctx.Done():
			final, cancel := context.WithTimeout(work, shutdownTimeout)
			defer cancel()
			return p.flush(final)
		case <-retention.C:
			err = p.applyRetention(work)
		case <-flush.C:
			err = p.flush(work)
		case <-p.wake:
			err = p.flush(work)
		}
		if err != nil {
			return err
		}
	}
}

func (p *Pipeline) applyRetention(ctx context.Context) error {
	err := p.storage.ApplyRetention(ctx, time.Now())
	if store.IsFatal(err) {
		return err
	}
	if err != nil {
		slog.Error("apply retention, will try again", "error", err)
	}
	return nil
}

// flush writes everything that is queued. The returned error is always fatal;
// other failures are logged and counted.
func (p *Pipeline) flush(ctx context.Context) error {
	p.mu.Lock()
	events, usage := p.pending, p.usage
	p.pending, p.usage = nil, map[store.UsageKey]store.Usage{}
	p.mu.Unlock()

	for len(events) > 0 {
		var chunk []event.Event
		chunk, events = p.nextChunk(events)

		err := retry(ctx, func() error { return p.storage.Write(ctx, chunk) })
		n := int64(len(chunk))
		switch {
		case err == nil:
			p.stored.Add(n)
		case errors.Is(err, store.ErrStorageFull):
			p.droppedCap.Add(n)
			slog.Warn("events dropped to stay under the storage cap", "events", n)
		default:
			p.droppedErr.Add(n)
			slog.Error("events dropped after failed writes", "events", n, "error", err)
			if store.IsFatal(err) {
				return err
			}
		}
		p.release(chunk)
	}

	if err := retry(ctx, func() error { return p.storage.AddUsage(ctx, usage) }); err != nil {
		if store.IsFatal(err) {
			return err
		}
		slog.Error("record usage, will try again", "error", err)
		p.mu.Lock()
		mergeUsage(p.usage, usage)
		p.mu.Unlock()
	}
	return nil
}

// nextChunk splits off the events for one transaction, always at least one.
func (p *Pipeline) nextChunk(events []event.Event) (chunk, rest []event.Event) {
	size := events[0].Size()
	n := 1
	for n < len(events) && n < maxChunkEvents {
		size += events[n].Size()
		if size > p.opts.MaxChunkBytes {
			break
		}
		n++
	}
	return events[:n], events[n:]
}

func (p *Pipeline) release(events []event.Event) {
	var size int64
	for i := range events {
		size += queueCost(&events[i])
	}
	p.mu.Lock()
	p.queuedBytes -= size
	p.mu.Unlock()
}

// retry repeats fn with exponential backoff, unless repeating cannot help.
// While it waits the queue fills up and clients are told to slow down.
func retry(ctx context.Context, fn func() error) error {
	delay := firstRetryDelay
	for attempt := 1; ; attempt++ {
		err := fn()
		if err == nil || attempt == maxAttempts || errors.Is(err, store.ErrStorageFull) || store.IsFatal(err) {
			return err
		}
		slog.Warn("database write failed, retrying", "attempt", attempt, "error", err)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(delay):
		}
		delay *= 2
	}
}

func mergeUsage(dst, src map[store.UsageKey]store.Usage) {
	for k, u := range src {
		if _, ok := dst[k]; !ok && len(dst) >= maxUsageKeys {
			k.Service = store.OtherServices
		}
		t := dst[k]
		t.ReceivedEvents += u.ReceivedEvents
		t.ReceivedBytes += u.ReceivedBytes
		t.SampledOutEvents += u.SampledOutEvents
		dst[k] = t
	}
}
