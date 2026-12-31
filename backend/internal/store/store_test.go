package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"logwren/internal/event"
)

func openTest(t *testing.T, maxBytes int64) *Store {
	t.Helper()
	s, err := Open(t.Context(), Options{Dir: t.TempDir(), MaxBytes: maxBytes, Retention: 24 * time.Hour, MemoryLimitMB: 256})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func logEvent(ts time.Time, metadata string) event.Event {
	return event.Event{Signal: event.Logs, Timestamp: ts, Service: "api", Level: event.LevelInfo,
		Message: "hello", Metadata: json.RawMessage(metadata)}
}

func spanEvent(ts time.Time, ms float64, level string) event.Event {
	return event.Event{Signal: event.Traces, Timestamp: ts, Service: "api", Level: level,
		Message: "GET /", TraceID: "t1", Kind: event.KindServer, DurationMS: &ms}
}

func count(t *testing.T, s *Store, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := s.db.QueryRowContext(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func TestWriteKeepsMetadataQueryable(t *testing.T) {
	s := openTest(t, 1<<30)
	e := logEvent(time.Now().UTC(), `{"http.status_code":504,"resource":{"host.name":"web-1"}}`)
	if err := s.Write(t.Context(), []event.Event{e, logEvent(e.Timestamp, "")}); err != nil {
		t.Fatal(err)
	}
	// This fails if the appender stores the object as a quoted JSON string.
	if n := count(t, s, `SELECT count(*) FROM logs WHERE metadata->>'http.status_code' = '504'`); n != 1 {
		t.Errorf("top-level key matched %d rows, want 1", n)
	}
	if n := count(t, s, `SELECT count(*) FROM logs WHERE metadata->'resource'->>'host.name' = 'web-1'`); n != 1 {
		t.Errorf("nested key matched %d rows, want 1", n)
	}
	if n := count(t, s, `SELECT count(*) FROM logs WHERE metadata IS NULL AND trace_id IS NULL AND duration_ms IS NULL`); n != 1 {
		t.Errorf("%d rows have NULL optional columns, want 1", n)
	}
}

func TestTimestampsAreUTC(t *testing.T) {
	s := openTest(t, 1<<30)
	e := logEvent(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), "")
	if err := s.Write(t.Context(), []event.Event{e}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM logs WHERE timestamp = TIMESTAMP '2026-01-02 03:04:05'`); n != 1 {
		t.Error("stored timestamp is not UTC")
	}
	if n := count(t, s, `SELECT count(*) WHERE current_setting('TimeZone') = 'UTC'`); n != 1 {
		t.Error("session time zone is not UTC")
	}
}

func TestFailedWriteStoresNothing(t *testing.T) {
	s := openTest(t, 1<<30)
	bad := logEvent(time.Now(), "")
	bad.Message = "\xff"
	if err := s.Write(t.Context(), []event.Event{logEvent(time.Now(), ""), bad}); err == nil {
		t.Fatal("want an error for invalid UTF-8")
	}
	if err := s.Write(t.Context(), []event.Event{logEvent(time.Now(), "")}); err != nil {
		t.Fatalf("write after a failure: %v", err)
	}
	if n := count(t, s, "SELECT count(*) FROM logs"); n != 1 {
		t.Errorf("got %d rows, want 1", n)
	}
}

func TestSQLIsSandboxed(t *testing.T) {
	s := openTest(t, 1<<30)
	for _, q := range []string{
		"SELECT * FROM read_text('/etc/hostname')",
		"COPY logs TO '/tmp/logwren-escape.csv'",
		"ATTACH '/tmp/logwren-escape.duckdb'",
		"SET GLOBAL enable_external_access = true",
		"SET memory_limit = '100GB'",
		"INSTALL httpfs",
	} {
		if _, err := s.db.ExecContext(t.Context(), q); err == nil {
			t.Errorf("%s succeeded, want an error", q)
		}
	}
}

func TestUsageAccumulatesAndSurvivesReopen(t *testing.T) {
	opts := Options{Dir: t.TempDir(), MaxBytes: 1 << 30, Retention: time.Hour, MemoryLimitMB: 256}
	key := UsageKey{Day: time.Now().UTC().Truncate(24 * time.Hour), Signal: event.Logs, Service: "api", Level: "DEBUG"}
	for range 2 {
		s, err := Open(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.AddUsage(t.Context(), map[UsageKey]Usage{key: {10, 1000, 9}}); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	s, err := Open(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n := count(t, s, `SELECT count(*) FROM usage_daily
		WHERE received_events = 20 AND received_bytes = 2000 AND sampled_out_events = 18`); n != 1 {
		t.Error("usage was not added up")
	}
}

func TestRetentionDropsExpiredSegments(t *testing.T) {
	s := openTest(t, 1<<30) // keeps 24h
	now := time.Now().UTC()
	write := func(ts time.Time) {
		t.Helper()
		if err := s.Write(t.Context(), []event.Event{logEvent(ts, ""), spanEvent(ts, 1, "INFO")}); err != nil {
			t.Fatal(err)
		}
	}
	write(now.Add(-26 * time.Hour))
	write(now.Add(-25 * time.Hour))
	if err := s.addSegment(t.Context(), 2); err != nil {
		t.Fatal(err)
	}
	write(now.Add(-23 * time.Hour))
	if err := s.ApplyRetention(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	for _, view := range []string{"logs", "spans"} {
		if n := count(t, s, "SELECT count(*) FROM "+view); n != 1 {
			t.Errorf("%s has %d rows, want 1", view, n)
		}
	}
	if files, _ := filepath.Glob(filepath.Join(s.segmentDir(), "*")); len(files) == 0 || strings.Contains(files[0], "00000001") {
		t.Errorf("the expired segment is still on disk: %v", files)
	}

	// With no new traffic at all, the last segment has to expire as well.
	s.segments[0].created = now.Add(-time.Hour * 48)
	if err := s.ApplyRetention(t.Context(), now.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, "SELECT count(*) FROM logs"); n != 0 {
		t.Errorf("%d expired rows are left without traffic", n)
	}
}

func TestSegmentsSurviveReopen(t *testing.T) {
	opts := Options{Dir: t.TempDir(), MaxBytes: 1 << 30, Retention: time.Hour, MemoryLimitMB: 256}
	for i := range 3 {
		s, err := Open(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		if n := count(t, s, "SELECT count(*) FROM logs"); n != int64(i) {
			t.Errorf("open %d: %d rows, want %d", i, n, i)
		}
		if err := s.Write(t.Context(), []event.Event{logEvent(time.Now(), "")}); err != nil {
			t.Fatal(err)
		}
		if err := s.addSegment(t.Context(), s.active().id+1); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStats(t *testing.T) {
	s := openTest(t, 1<<30)
	now := time.Now().UTC()
	if err := s.Write(t.Context(), []event.Event{spanEvent(now, 10, "INFO"), spanEvent(now, 10, "INFO"), logEvent(now, "")}); err != nil {
		t.Fatal(err)
	}
	st, err := s.Stats(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if st.SpanRows != 2 || st.LogRows != 1 || st.Storage.MaxBytes != 1<<30 || st.Storage.DiskBytes == 0 {
		t.Errorf("unexpected stats: %+v", st)
	}
}

// TestStorageCapHolds writes twice the cap in incompressible data while
// slow queries run, and measures the real files the whole time.
func TestStorageCapHolds(t *testing.T) { soak(t, 64<<20, 2) }

func soak(t *testing.T, capBytes, times int64) {
	s := openTest(t, capBytes)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var peak int64
	var reads int
	var wg sync.WaitGroup
	wg.Go(func() {
		for ctx.Err() == nil {
			u, err := s.StorageUsage()
			if err != nil {
				t.Error(err)
				return
			}
			peak = max(peak, u.DiskBytes)
			time.Sleep(2 * time.Millisecond)
		}
	})
	wg.Go(func() {
		for ctx.Err() == nil {
			var n int64
			err := s.db.QueryRowContext(ctx,
				`SELECT count(*) FROM logs WHERE metadata->>'v' LIKE '%not there%'`).Scan(&n)
			if err != nil && ctx.Err() == nil {
				t.Errorf("a query failed during eviction: %v", err)
				return
			}
			reads++
		}
	})

	start := time.Now().UTC().Add(-time.Hour)
	var sent int
	for size := int64(0); size < times*capBytes; {
		batch := make([]event.Event, 0, 2000)
		var batchBytes int64
		for len(batch) < cap(batch) && batchBytes < capBytes/64 {
			sent++
			e := logEvent(start.Add(time.Duration(sent)*time.Millisecond), randomObject())
			batch = append(batch, e)
			batchBytes += e.Size()
		}
		size += batchBytes
		if err := s.Write(t.Context(), batch); err != nil {
			t.Fatal(err)
		}
	}
	stop()
	wg.Wait()

	rows := count(t, s, "SELECT count(*) FROM logs")
	t.Logf("sent %d, kept %d, peak %.1f of %d MB, %d concurrent reads", sent, rows, float64(peak)/(1<<20), capBytes>>20, reads)
	if peak > capBytes {
		t.Errorf("data directory reached %d bytes, cap is %d", peak, capBytes)
	}
	// Exactly the newest rows must be left, without gaps.
	first := start.Add(time.Duration(sent-int(rows)+1) * time.Millisecond)
	if n := count(t, s, "SELECT count(*) FROM logs WHERE timestamp >= ?::TIMESTAMP", first); n != rows || rows == 0 {
		t.Errorf("%d of the %d remaining rows are the newest ones", n, rows)
	}
}

func randomObject() string {
	var b strings.Builder
	b.WriteString(`{"v":"`)
	for range 32 {
		fmt.Fprintf(&b, "%016x", rand.Uint64())
	}
	b.WriteString(`"}`)
	return b.String()
}

// Service names that never repeat must not fill the totals, which are kept long
// after the raw data is gone.
func TestTooManyServices(t *testing.T) {
	s := openTest(t, 1<<30)
	day := time.Now().UTC().Truncate(24 * time.Hour)
	for batch := range 3 {
		usage := map[UsageKey]Usage{}
		for i := range 700 {
			usage[UsageKey{day, event.Logs, fmt.Sprintf("s-%d-%d", batch, i), "INFO"}] = Usage{ReceivedEvents: 1}
		}
		if err := s.AddUsage(t.Context(), usage); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, s, "SELECT count(*) FROM usage_daily"); n != maxServicesPerDay+1 {
		t.Errorf("%d rows", n)
	}
	if n := count(t, s, "SELECT sum(received_events)::BIGINT FROM usage_daily"); n != 2100 {
		t.Errorf("%d events counted, want 2100", n)
	}
	if n := count(t, s, "SELECT received_events FROM usage_daily WHERE service_name = '(other)'"); n != 1100 {
		t.Errorf("%d events counted as other, want 1100", n)
	}
}

func TestLargeLogs(t *testing.T) {
	s := openTest(t, 1<<30)
	now := time.Now()
	events := make([]event.Event, 900)
	for i := range events {
		events[i] = logEvent(now, `{"a":"`+strings.Repeat("x", 16000)+`"}`)
		events[i].Message = strings.Repeat("y", 16000)
	}
	write(t, s, events...)
	rows, more, err := s.Logs(t.Context(), LogFilter{From: now.Add(-time.Minute), To: now.Add(time.Minute), Limit: 1000})
	if err != nil || !more || len(rows) < 400 || len(rows) > 600 {
		t.Errorf("%d rows, more = %v, %v", len(rows), more, err)
	}
}

// The longest texts that event.Normalize lets through, many of them, and nearly
// the same, so that they compress well and stay in one segment. A checkpoint
// once ran out of memory here, after which nothing worked any more.
func TestLongTexts(t *testing.T) {
	opts := Options{Dir: t.TempDir(), MaxBytes: 1 << 30, Retention: 24 * time.Hour, MemoryLimitMB: 256}
	s, err := Open(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	const total, batch = 24_000, 500
	text := strings.Repeat("connection reset by peer ", 640)
	for n := range total / batch {
		events := make([]event.Event, batch)
		for i := range events {
			events[i] = logEvent(now.Add(-time.Duration(n)*time.Second), `{"stack":"`+text+`"}`)
			events[i].Message = text
		}
		write(t, s, events...)
	}
	check := func() {
		t.Helper()
		f := LogFilter{From: now.Add(-time.Hour), To: now, Limit: 1000}
		if rows, _, err := s.Logs(t.Context(), f); err != nil || len(rows) < 400 {
			t.Errorf("%d rows, %v", len(rows), err)
		}
		f.Search = "no such text"
		if _, _, err := s.Logs(t.Context(), f); err != nil {
			t.Error(err)
		}
		if n := count(t, s, "SELECT count(*) FROM logs"); n < total {
			t.Errorf("%d logs, want at least %d", n, total)
		}
		if n := s.segmentCount.Load(); n != 1 {
			t.Errorf("%d segments, so this does not test a full one", n)
		}
	}
	check()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	check()
	write(t, s, logEvent(now, ""))
}

// If a segment breaks all the same, the server must go on without a restart,
// and without storing anything twice.
func TestBrokenSegmentIsReplaced(t *testing.T) {
	opts := Options{Dir: t.TempDir(), MaxBytes: 1 << 30, Retention: 24 * time.Hour, MemoryLimitMB: 256}
	s, err := Open(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	now := time.Now()
	text := strings.Repeat("connection reset by peer ", 40_000) // 1 MB, more than Normalize allows
	written := int64(0)
	for s.segmentCount.Load() == 1 {
		if written > 2000 {
			t.Skip("this DuckDB version does not break")
		}
		events := make([]event.Event, 10)
		for i := range events {
			events[i] = logEvent(now, "")
			events[i].Message = text
		}
		write(t, s, events...)
		written += int64(len(events))
	}
	if usage, err := s.StorageUsage(); err != nil || usage.DiskBytes > opts.MaxBytes/segmentsPerCap {
		t.Fatalf("the segment was full, not broken: %+v, %v", usage, err)
	}
	write(t, s, logEvent(now, ""))
	if err := s.Ping(t.Context()); err != nil {
		t.Error(err)
	}
	if n := count(t, s, "SELECT count(*) FROM logs"); n != written+1 {
		t.Errorf("%d logs, want %d", n, written+1)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(t.Context(), opts); err != nil {
		t.Fatal("cannot start again:", err)
	}
	write(t, s, logEvent(now, ""))
}

// A query that still reads from the broken segment keeps DuckDB from opening it
// again. The data must not be given up because of that.
func TestSegmentBreaksDuringQuery(t *testing.T) {
	s := openTest(t, 1<<30)
	write(t, s, logEvent(time.Now(), ""), logEvent(time.Now(), ""))
	conn, err := s.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, query := range []string{"BEGIN", "SELECT * FROM logs"} {
		if _, err := conn.ExecContext(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.replaceActive(t.Context(), errors.New("simulated")); err != nil {
		t.Fatal(err)
	}
	write(t, s, logEvent(time.Now(), ""))
	if len(s.detached) != 1 {
		t.Skip("this DuckDB version can open a segment that is being read")
	}
	if n := count(t, s, "SELECT count(*) FROM logs"); n != 1 {
		t.Errorf("%d logs during the query, want 1", n)
	}
	if _, err := conn.ExecContext(t.Context(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	s.detached[0].tried = time.Time{}
	write(t, s, logEvent(time.Now(), ""))
	if n := count(t, s, "SELECT count(*) FROM logs"); n != 4 || len(s.detached) != 0 {
		t.Errorf("%d logs after the query, want 4 (%d segments are missing)", n, len(s.detached))
	}
	if s.segments[0].id != 1 || s.active().id != 2 {
		t.Errorf("wrong order: %+v", s.segments)
	}
}

func TestDamagedSegment(t *testing.T) {
	s := openTest(t, 1<<30)
	write(t, s, logEvent(time.Now(), ""))
	g := s.active()
	if err := s.addSegment(t.Context(), 2); err != nil {
		t.Fatal(err)
	}
	s.segments = s.segments[1:]
	if err := s.updateViews(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), "DETACH "+g.catalog()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.segmentPath(g), []byte(strings.Repeat("x", 1<<16)), 0o600); err != nil {
		t.Fatal(err)
	}
	d := &detachedSegment{segment: g, broke: time.Now()}
	s.detached = []*detachedSegment{d}
	write(t, s, logEvent(time.Now(), ""))
	if len(s.detached) != 1 {
		t.Error("given up at once")
	}
	d.broke, d.tried = time.Now().Add(-reattachTimeout), time.Time{}
	write(t, s, logEvent(time.Now(), ""))
	damaged := s.segmentPath(g) + damagedExt
	if _, err := os.Stat(damaged); err != nil || len(s.detached) != 0 {
		t.Errorf("not set aside: %v", err)
	}
	if err := s.ApplyRetention(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(damaged); err != nil {
		t.Errorf("deleted too early: %v", err)
	}
	if err := s.ApplyRetention(t.Context(), time.Now().Add(2*s.opts.Retention)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(damaged); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("not deleted after the retention period: %v", err)
	}
}

// A connection must not go back to the pool inside of a transaction.
func TestRollback(t *testing.T) {
	s := openTest(t, 1<<30)
	s.db.SetMaxOpenConns(1)
	conn, err := s.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"BEGIN", "SELECT error('broken')"} {
		_, err = conn.ExecContext(t.Context(), query)
	}
	if err == nil {
		t.Fatal("the transaction did not fail")
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := rollback(canceled, conn); err != nil {
		t.Error(err)
	}
	_ = conn.Close()
	write(t, s, logEvent(time.Now(), ""))

	// Without a transaction, the connection is replaced.
	if conn, err = s.db.Conn(t.Context()); err != nil {
		t.Fatal(err)
	}
	// inTx relies on this text.
	if err := rollback(t.Context(), conn); err == nil || !strings.Contains(err.Error(), "no transaction is active") {
		t.Errorf("without a transaction: %v", err)
	}
	_ = conn.Close()
	write(t, s, logEvent(time.Now(), ""))
}

func TestOldUsageIsMerged(t *testing.T) {
	const maxRows = 128
	s := openTest(t, maxRows*usagePerCap*maxUsageBytes)
	today := time.Now().UTC().Truncate(24 * time.Hour)
	add := func(day time.Time, services int) {
		t.Helper()
		usage := map[UsageKey]Usage{}
		for i := range services {
			usage[UsageKey{Day: day, Signal: event.Logs, Service: fmt.Sprint("service-", i), Level: "INFO"}] = Usage{ReceivedEvents: 1, ReceivedBytes: 10}
		}
		if err := s.AddUsage(t.Context(), usage); err != nil {
			t.Fatal(err)
		}
	}
	for age := 10; age >= 0; age-- {
		add(today.AddDate(0, 0, -age), 30)
	}
	if n := count(t, s, "SELECT count(*) FROM usage_daily"); n > maxRows {
		t.Errorf("%d rows, want at most %d", n, maxRows)
	}
	if n := count(t, s, "SELECT sum(received_events) FROM usage_daily"); n != 11*30 {
		t.Errorf("%d events, want %d", n, 11*30)
	}
	if n := count(t, s, "SELECT count(DISTINCT service_name) FROM usage_daily WHERE day = ?::DATE", today); n != 30 {
		t.Errorf("%d services today, want 30", n)
	}
	if n := count(t, s, "SELECT count(*) FROM usage_daily WHERE day = ?::DATE", today.AddDate(0, 0, -10)); n != 1 {
		t.Errorf("%d rows for the oldest day, want 1", n)
	}
}
