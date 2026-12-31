package pipeline

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"logwren/internal/event"
	"logwren/internal/store"
)

// fakeStorage fails the first writes with the errors in fail.
type fakeStorage struct {
	mu     sync.Mutex
	fail   []error
	calls  int
	events []event.Event
	chunks []int
	usage  map[store.UsageKey]store.Usage
}

func (f *fakeStorage) Write(_ context.Context, events []event.Event) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if len(f.fail) > 0 {
		err := f.fail[0]
		f.fail = f.fail[1:]
		return err
	}
	f.events = append(f.events, events...)
	f.chunks = append(f.chunks, len(events))
	return nil
}

func (f *fakeStorage) AddUsage(_ context.Context, usage map[store.UsageKey]store.Usage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.usage == nil {
		f.usage = map[store.UsageKey]store.Usage{}
	}
	mergeUsage(f.usage, usage)
	return nil
}

func (f *fakeStorage) ApplyRetention(context.Context, time.Time) error { return nil }

func newTest(f *fakeStorage, rate float64) *Pipeline {
	return New(f, Options{FlushInterval: time.Second, DebugSampleRate: rate, MaxChunkBytes: 1 << 20})
}

func logs(n int, level, message string) []event.Event {
	out := make([]event.Event, n)
	for i := range out {
		out[i] = event.Event{Signal: event.Logs, Timestamp: time.Now(), Service: "api", Level: level, Message: message}
	}
	return out
}

func mustSubmit(t *testing.T, p *Pipeline, events []event.Event) int {
	t.Helper()
	n, err := p.Submit(events)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestOnlyDebugLogsAreSampled(t *testing.T) {
	f := &fakeStorage{}
	p := newTest(f, 0)
	span := logs(1, "DEBUG", "x")
	span[0].Signal = event.Traces
	for _, events := range [][]event.Event{logs(5, "INFO", "x"), logs(5, "WARN", "x"), logs(5, "ERROR", "x"), span} {
		if n := mustSubmit(t, p, events); n != 0 {
			t.Errorf("%d %s %s events were sampled out", n, events[0].Level, events[0].Signal)
		}
	}
	if n := mustSubmit(t, p, logs(5, "DEBUG", "x")); n != 5 {
		t.Errorf("%d of 5 DEBUG logs were sampled out, want all", n)
	}
}

func TestSamplingKeepsWholeTraces(t *testing.T) {
	const traces, perTrace, rate = 20_000, 3, 0.1
	for name, format := range map[string]string{"hex": "%032x", "short": "trace-%d"} {
		t.Run(name, func(t *testing.T) {
			p := newTest(&fakeStorage{}, rate)
			kept := 0
			for i := range traces {
				events := logs(perTrace, "DEBUG", "x")
				for j := range events {
					events[j].TraceID = fmt.Sprintf(format, i)
					events[j].Service = fmt.Sprintf("service-%d", j)
				}
				switch mustSubmit(t, p, events) {
				case 0:
					kept++
				case perTrace:
				default:
					t.Fatalf("trace %d was split", i)
				}
			}
			if got := float64(kept) / traces; got < rate-0.01 || got > rate+0.01 {
				t.Errorf("kept %.3f of traces, want about %.1f", got, rate)
			}
		})
	}
}

func TestUsageCountsSampledEvents(t *testing.T) {
	f := &fakeStorage{}
	p := newTest(f, 0)
	events := logs(4, "DEBUG", "x")
	mustSubmit(t, p, events)
	if err := p.flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	key := store.UsageKey{Day: time.Now().UTC().Truncate(24 * time.Hour), Signal: event.Logs, Service: "api", Level: "DEBUG"}
	want := store.Usage{ReceivedEvents: 4, ReceivedBytes: 4 * events[0].Size(), SampledOutEvents: 4}
	if f.usage[key] != want {
		t.Errorf("usage = %+v, want %+v", f.usage, want)
	}
	if len(f.events) != 0 {
		t.Error("sampled events were stored")
	}
}

func TestFullQueueRefusesWithoutSideEffects(t *testing.T) {
	f := &fakeStorage{}
	p := newTest(f, 1)
	big := logs(1, "INFO", string(make([]byte, maxQueueBytes*2/3)))
	mustSubmit(t, p, big)
	if _, err := p.Submit(big); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("err = %v, want ErrQueueFull", err)
	}
	if c := p.Counters(); c.Received != 1 {
		t.Errorf("the refused event was counted: %+v", c)
	}
	if err := p.flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	mustSubmit(t, p, big) // there is room again
}

func TestWritesAreSplitIntoChunks(t *testing.T) {
	f := &fakeStorage{}
	p := newTest(f, 1)
	p.opts.MaxChunkBytes = 1000
	mustSubmit(t, p, logs(1, "INFO", string(make([]byte, 5000)))) // larger than a chunk
	mustSubmit(t, p, logs(10, "INFO", string(make([]byte, 300))))
	if err := p.flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(f.events) != 11 || f.chunks[0] != 1 || len(f.chunks) < 4 {
		t.Errorf("%d events in chunks %v", len(f.events), f.chunks)
	}
	if p.queuedBytes != 0 {
		t.Errorf("%d bytes are still accounted for", p.queuedBytes)
	}
}

func TestWriteFailures(t *testing.T) {
	boom := errors.New("boom")
	tests := map[string]struct {
		fail      []error
		wantCalls int
		want      Counters
	}{
		"recovers":     {[]error{boom, boom}, 3, Counters{Received: 1, Stored: 1}},
		"gives up":     {slices.Repeat([]error{boom}, maxAttempts), maxAttempts, Counters{Received: 1, DroppedWriteError: 1}},
		"storage full": {[]error{store.ErrStorageFull}, 1, Counters{Received: 1, DroppedStorageCap: 1}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &fakeStorage{fail: tt.fail}
				p := newTest(f, 1)
				mustSubmit(t, p, logs(1, "INFO", "x"))
				if err := p.flush(t.Context()); err != nil {
					t.Fatal(err)
				}
				if f.calls != tt.wantCalls || p.Counters() != tt.want {
					t.Errorf("%d calls, counters %+v, want %d and %+v", f.calls, p.Counters(), tt.wantCalls, tt.want)
				}
			})
		})
	}
}

func TestShutdownFlushesTheQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeStorage{}
		p := newTest(f, 1)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() { done <- p.Run(ctx) }()

		mustSubmit(t, p, logs(3, "INFO", "x"))
		time.Sleep(1500 * time.Millisecond) // one tick
		if p.Counters().Stored != 3 {
			t.Errorf("stored %d after a tick, want 3", p.Counters().Stored)
		}
		mustSubmit(t, p, logs(2, "INFO", "x"))
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if p.Counters().Stored != 5 {
			t.Errorf("stored %d after shutdown, want 5", p.Counters().Stored)
		}
	})
}

func TestSamplingWithoutTraceID(t *testing.T) {
	const n, rate = 100_000, 0.1
	p := newTest(&fakeStorage{}, rate)
	kept := n - mustSubmit(t, p, logs(n, "DEBUG", "x"))
	if got := float64(kept) / n; got < rate-0.01 || got > rate+0.01 {
		t.Errorf("kept %.4f, want about %.1f", got, rate)
	}
}
