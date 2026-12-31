// Package store owns the embedded DuckDB databases: schema, writes, retention
// and the storage cap.
package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/duckdb/duckdb-go/v2"

	"logwren/internal/event"
)

//go:embed catalog.sql
var catalogSQL string

// usageRetention keeps a year of cost history, and some slack.
const usageRetention = 400 * 24 * time.Hour

// memoryPerThreadMB is what a thread needs for a query over the longest texts.
// DuckDB would start one per CPU, and run out of memory on a large machine.
const memoryPerThreadMB = 128

type Options struct {
	Dir           string
	MaxBytes      int64
	Retention     time.Duration
	MemoryLimitMB int
}

type Store struct {
	db   *sql.DB
	opts Options

	// mu serializes writes and segment changes. Queries do not take it.
	mu       sync.Mutex
	segments []segment // oldest first, never empty once open

	// Read without mu, so that statistics never wait for a write.
	segmentCount, evictedBytes atomic.Int64

	// readers limits how many queries run at once.
	readers chan struct{}
}

// Open opens the database in opts.Dir, creating it if needed.
func Open(ctx context.Context, opts Options) (*Store, error) {
	dir, err := filepath.Abs(opts.Dir)
	if err != nil {
		return nil, fmt.Errorf("resolve data directory: %w", err)
	}
	opts.Dir = dir
	s := &Store{opts: opts, readers: make(chan struct{}, maxReaders)}
	if err := os.MkdirAll(s.segmentDir(), 0o750); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}

	// Write-ahead logs count towards the cap, so they have to stay small
	// relative to a segment.
	walLimit := min(opts.MaxBytes/segmentsPerCap/4, 16<<20)
	threads := min(runtime.NumCPU(), max(1, opts.MemoryLimitMB/memoryPerThreadMB))
	params := url.Values{
		"threads":                      {strconv.Itoa(threads)},
		"memory_limit":                 {strconv.Itoa(opts.MemoryLimitMB) + "MB"},
		"checkpoint_threshold":         {strconv.FormatInt(walLimit>>10, 10) + "KB"},
		"autoinstall_known_extensions": {"false"},
		"autoload_known_extensions":    {"false"},
	}
	path := filepath.Join(opts.Dir, "logwren.duckdb")
	connector, err := duckdb.NewConnector(path+"?"+params.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("open database %s: %w", path, err)
	}
	s.db = sql.OpenDB(connector)
	if err := s.initialize(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("initialize database: %w", err), s.db.Close())
	}
	return s, nil
}

func (s *Store) initialize(ctx context.Context) error {
	for _, stmt := range []string{
		// Compare timestamps in UTC even when the host is in another zone.
		"SET GLOBAL TimeZone = 'UTC'",
		// Never spill to disk: temporary files would escape the storage cap.
		"SET GLOBAL temp_directory = ''",
		// No SQL run after this point, including generated SQL, can reach
		// files other than our own segments or the network, or turn these
		// settings back on.
		"SET GLOBAL allowed_directories = [" + quote(s.segmentDir()+"/") + "]",
		"SET GLOBAL enable_external_access = false",
		"SET GLOBAL lock_configuration = true",
		catalogSQL,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return s.openSegments(ctx)
}

// Close checkpoints and closes the database.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Close()
}

// Ping reports whether the database and all segments can answer queries.
func (s *Store) Ping(ctx context.Context) error {
	var n int
	return s.db.QueryRowContext(ctx, "SELECT count(*) FROM (SELECT 1 FROM log_rows LIMIT 1)").Scan(&n)
}

// errUnrepaired means that a segment broke and could not be replaced.
var errUnrepaired = errors.New("replace the damaged segment")

// IsFatal reports whether err left the database unusable until it is reopened.
func IsFatal(err error) bool {
	var dbErr *duckdb.Error
	return errors.Is(err, errUnrepaired) || errors.As(err, &dbErr) && dbErr.Type == duckdb.ErrorTypeFatal
}

// Write stores events in one transaction, deleting the oldest segments if they
// would not fit under the storage cap otherwise.
func (s *Store) Write(ctx context.Context, events []event.Event) error {
	if len(events) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	err := s.write(ctx, events)
	if !isDetached(err) {
		return err
	}
	if repairErr := s.replaceActive(ctx, err); repairErr != nil {
		return repairErr
	}
	if isCommitted(err) {
		return nil
	}
	return s.write(ctx, events)
}

func (s *Store) write(ctx context.Context, events []event.Event) error {
	var size int64
	for i := range events {
		size += events[i].Size()
	}
	if err := s.rotateIfNeeded(ctx); err != nil {
		return err
	}
	if err := s.makeRoom(ctx, size); err != nil {
		return err
	}
	catalog := s.active().catalog()
	return s.inTx(ctx, func(conn *sql.Conn) error {
		return conn.Raw(func(dc any) error {
			return appendEvents(dc.(driver.Conn), catalog, events)
		})
	})
}

func appendEvents(conn driver.Conn, catalog string, events []event.Event) (err error) {
	logs, err := duckdb.NewAppender(conn, catalog, "main", "logs")
	if err != nil {
		return fmt.Errorf("open logs appender: %w", err)
	}
	defer func() { err = errors.Join(err, logs.Close()) }()
	spans, err := duckdb.NewAppender(conn, catalog, "main", "spans")
	if err != nil {
		return fmt.Errorf("open spans appender: %w", err)
	}
	defer func() { err = errors.Join(err, spans.Close()) }()

	for i := range events {
		e := &events[i]
		if e.Signal == event.Traces {
			err = spans.AppendRow(e.Timestamp, e.Service, e.Message, e.Kind,
				e.Level == event.LevelError, e.TraceID, nullable(e.SpanID),
				nullable(e.ParentSpanID), *e.DurationMS, metadataValue(e))
		} else {
			err = logs.AppendRow(e.Timestamp, e.Service, e.Level, e.Message,
				nullable(e.TraceID), nullable(e.SpanID), durationValue(e), metadataValue(e))
		}
		if err != nil {
			return fmt.Errorf("append %s row: %w", e.Signal, err)
		}
	}
	return nil
}

func nullable(s string) driver.Value {
	if s == "" {
		return nil
	}
	return s
}

func durationValue(e *event.Event) driver.Value {
	if e.DurationMS == nil {
		return nil
	}
	return *e.DurationMS
}

// metadataValue must return a json.RawMessage. The driver marshals whatever it
// is given for a JSON column, so a string would be stored as a quoted JSON
// string and metadata->>'key' would silently return NULL.
func metadataValue(e *event.Event) driver.Value {
	if len(e.Metadata) == 0 {
		return nil
	}
	return e.Metadata
}

// UsageKey identifies one row of usage_daily. Day is midnight UTC.
type UsageKey struct {
	Day     time.Time
	Signal  event.Signal
	Service string
	Level   string
}

type Usage struct {
	ReceivedEvents   int64
	ReceivedBytes    int64
	SampledOutEvents int64
}

// OtherServices counts the usage of all services beyond the limits below. The
// totals outlive the raw data, so names that never repeat, such as random ones,
// would otherwise fill the storage for good.
const (
	OtherServices     = "(other)"
	maxServicesPerDay = 1000
	// usagePerCap limits the totals to about this fraction of the storage cap.
	usagePerCap   = 16
	maxUsageBytes = 512 // for one row, with its index entry
)

// limitServices counts services as OtherServices once there are too many.
func (s *Store) limitServices(ctx context.Context, conn *sql.Conn, usage map[UsageKey]Usage) (map[UsageKey]Usage, error) {
	var total int64
	if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM usage_daily").Scan(&total); err != nil {
		return nil, fmt.Errorf("count usage: %w", err)
	}
	known := map[UsageKey]bool{}
	services := map[time.Time]map[string]bool{}
	for k := range usage {
		if services[k.Day] != nil {
			continue
		}
		names := map[string]bool{}
		services[k.Day] = names
		rows, err := conn.QueryContext(ctx, "SELECT signal, service_name, level FROM usage_daily WHERE day = ?::DATE", k.Day)
		if err != nil {
			return nil, fmt.Errorf("list services: %w", err)
		}
		if err := each(rows, func(rows *sql.Rows) error {
			row := UsageKey{Day: k.Day}
			err := rows.Scan(&row.Signal, &row.Service, &row.Level)
			known[row] = true
			names[row.Service] = true
			return err
		}); err != nil {
			return nil, fmt.Errorf("list services: %w", err)
		}
	}

	maxRows := s.opts.MaxBytes / usagePerCap / maxUsageBytes
	out := make(map[UsageKey]Usage, len(usage))
	for k, u := range usage {
		names := services[k.Day]
		if !known[k] && (total >= maxRows || !names[k.Service] && len(names) >= maxServicesPerDay) {
			k.Service = OtherServices
		}
		if !known[k] {
			known[k] = true
			names[k.Service] = true
			total++
		}
		t := out[k]
		t.ReceivedEvents += u.ReceivedEvents
		t.ReceivedBytes += u.ReceivedBytes
		t.SampledOutEvents += u.SampledOutEvents
		out[k] = t
	}
	return out, nil
}

// AddUsage adds the given amounts to the daily totals.
func (s *Store) AddUsage(ctx context.Context, usage map[UsageKey]Usage) error {
	if len(usage) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.inTx(ctx, func(conn *sql.Conn) error {
		usage, err := s.limitServices(ctx, conn, usage)
		if err != nil {
			return err
		}
		stmt, err := conn.PrepareContext(ctx, `
			INSERT INTO usage_daily VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT DO UPDATE SET
				received_events    = received_events    + excluded.received_events,
				received_bytes     = received_bytes     + excluded.received_bytes,
				sampled_out_events = sampled_out_events + excluded.sampled_out_events`)
		if err != nil {
			return fmt.Errorf("prepare usage upsert: %w", err)
		}
		defer stmt.Close()
		for k, u := range usage {
			if _, err := stmt.ExecContext(ctx, k.Day, string(k.Signal), k.Service, k.Level,
				u.ReceivedEvents, u.ReceivedBytes, u.SampledOutEvents); err != nil {
				return fmt.Errorf("upsert usage: %w", err)
			}
		}
		return nil
	})
}

// inTx runs fn in a transaction on a single connection. database/sql's own Tx
// does not expose the driver connection that the appender needs.
func (s *Store) inTx(ctx context.Context, fn func(*sql.Conn) error) (err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("get connection: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	if err := fn(conn); err != nil {
		// Roll back even if ctx is what failed, or the connection would go
		// back to the pool inside a transaction.
		_, rbErr := conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		return errors.Join(err, rbErr)
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK") // no-op if COMMIT already ended it
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}
