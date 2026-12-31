package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"logwren/internal/event"
)

const (
	// QueryTimeout is the longest any query may run.
	QueryTimeout = 15 * time.Second
	maxReaders   = 4

	maxListedServices = 1000
	maxLogsBytes      = 16 << 20 // in one result of Logs
)

// ErrQueryTimeout means that a query took longer than QueryTimeout.
var ErrQueryTimeout = errors.New("the query took too long, try a shorter time range")

// read runs one query and calls scan for each row.
func (s *Store) read(ctx context.Context, query string, args []any, scan func(*sql.Rows) error) error {
	return s.withReader(ctx, func(ctx context.Context) error {
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		return each(rows, scan)
	})
}

// withReader runs fn when a reader slot is free, and cancels it after
// QueryTimeout.
func (s *Store) withReader(ctx context.Context, fn func(context.Context) error) error {
	limited, cancel := context.WithTimeout(ctx, QueryTimeout)
	defer cancel()
	select {
	case s.readers <- struct{}{}:
		defer func() { <-s.readers }()
	case <-limited.Done():
		return timeoutError(ctx, limited.Err())
	}
	return timeoutError(ctx, fn(limited))
}

// timeoutError replaces err with ErrQueryTimeout if our own limit caused it,
// rather than the caller giving up.
func timeoutError(caller context.Context, err error) error {
	if errors.Is(err, context.DeadlineExceeded) && caller.Err() == nil {
		return ErrQueryTimeout
	}
	return err
}

func each(rows *sql.Rows, scan func(*sql.Rows) error) error {
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Health summarizes the requests handled in a time bucket, by a service, or
// overall. P95MS is nil if there were none.
type Health struct {
	Requests int64    `json:"requests"`
	Errors   int64    `json:"errors"`
	P95MS    *float64 `json:"p95_ms"`
}

type Bucket struct {
	Start time.Time `json:"start"`
	Health
}

type ServiceHealth struct {
	Service string `json:"service_name"`
	Health
}

type Overview struct {
	From        time.Time       `json:"from"`
	To          time.Time       `json:"to"`
	StepSeconds int64           `json:"step_seconds"`
	Total       Health          `json:"total"`
	Buckets     []Bucket        `json:"buckets"`
	Services    []ServiceHealth `json:"services"`
}

// Overview reports request volume, errors and latency for the range that ends
// at to. A request is a SERVER span. An empty service means all of them.
func (s *Store) Overview(ctx context.Context, to time.Time, length time.Duration, service string) (Overview, error) {
	step := bucketSize(length)
	to = to.UTC()
	from := to.Add(-length).Truncate(step)
	out := Overview{From: from, To: to, StepSeconds: int64(step.Seconds()), Services: []ServiceHealth{}}

	// Include empty buckets, so that a gap in traffic looks like one.
	for t := from; !t.After(to); t = t.Add(step) {
		out.Buckets = append(out.Buckets, Bucket{Start: t})
	}

	// One scan for all three groupings, so that the numbers always agree.
	err := s.read(ctx, `
		SELECT bucket, service_name, count(*), count(*) FILTER (WHERE is_error),
		       round(quantile_cont(duration_ms, 0.95), 1)::DOUBLE
		FROM (
			SELECT time_bucket(to_seconds(?::DOUBLE), timestamp) AS bucket, service_name, is_error, duration_ms
			FROM spans
			WHERE timestamp >= ?::TIMESTAMP AND timestamp <= ?::TIMESTAMP
			  AND kind = 'SERVER' AND (? = '' OR service_name = ?)
		)
		GROUP BY GROUPING SETS ((bucket), (service_name), ())
		ORDER BY count(*) DESC, service_name`,
		[]any{step.Seconds(), from, to, service, service},
		func(rows *sql.Rows) error {
			var bucket *time.Time
			var name *string
			var h Health
			if err := rows.Scan(&bucket, &name, &h.Requests, &h.Errors, &h.P95MS); err != nil {
				return err
			}
			switch {
			case bucket != nil:
				if i := int(bucket.Sub(from) / step); i >= 0 && i < len(out.Buckets) {
					out.Buckets[i].Health = h
				}
			case name != nil:
				if len(out.Services) < maxListedServices { // the busiest come first
					out.Services = append(out.Services, ServiceHealth{*name, h})
				}
			default:
				out.Total = h
			}
			return nil
		})
	if err != nil {
		return out, fmt.Errorf("query overview: %w", err)
	}
	return out, nil
}

// bucketSize picks a round step that splits length into about 30 to 75 parts.
func bucketSize(length time.Duration) time.Duration {
	for _, step := range []time.Duration{
		15 * time.Second, time.Minute, 5 * time.Minute, 30 * time.Minute, 3 * time.Hour, 12 * time.Hour,
	} {
		if length <= 75*step {
			return step
		}
	}
	return 24 * time.Hour
}

type LogFilter struct {
	From, To time.Time
	Service  string // exact, empty for all
	Level    string // exact, empty for all
	TraceID  string // exact, empty for all
	Search   string // case-insensitive text in the message or the metadata
	Limit    int
}

type LogRow struct {
	Timestamp  time.Time       `json:"timestamp"`
	Service    string          `json:"service_name"`
	Level      string          `json:"level"`
	Message    string          `json:"message"`
	TraceID    *string         `json:"trace_id"`
	SpanID     *string         `json:"span_id"`
	DurationMS *float64        `json:"duration_ms"`
	Metadata   json.RawMessage `json:"metadata"`
}

// Logs returns matching logs, newest first, and whether there are more. It can
// return fewer than f.Limit if they are very large.
func (s *Store) Logs(ctx context.Context, f LogFilter) ([]LogRow, bool, error) {
	where := []string{"timestamp >= ?::TIMESTAMP", "timestamp <= ?::TIMESTAMP"}
	args := []any{f.From.UTC(), f.To.UTC()}
	add := func(cond string, values ...any) {
		where = append(where, cond)
		args = append(args, values...)
	}
	if f.Service != "" {
		add("service_name = ?", f.Service)
	}
	if f.Level != "" {
		add("level = ?", f.Level)
	}
	if f.TraceID != "" {
		add("trace_id = ?", strings.ToLower(f.TraceID))
	}
	if f.Search != "" {
		// contains, unlike LIKE, has no wildcards to escape.
		add("(contains(lower(message), lower(?)) OR contains(lower(metadata::VARCHAR), lower(?)))", f.Search, f.Search)
	}

	// Sorting whole rows would need memory for all of their text, so find out
	// which rows to return first. Their positions also keep the order stable
	// when several logs share a timestamp.
	positions := map[int][]string{}
	var newest, oldest time.Time
	found := 0
	args = append(args, f.Limit+1)
	err := s.read(ctx, `
		SELECT timestamp, segment, row_id FROM log_rows
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY timestamp DESC, segment DESC, row_id DESC
		LIMIT ?`, args, func(rows *sql.Rows) error {
		var segment int
		var row int64
		if err := rows.Scan(&oldest, &segment, &row); err != nil {
			return err
		}
		if found++; found == 1 {
			newest = oldest
		}
		positions[segment] = append(positions[segment], strconv.FormatInt(row, 10))
		return nil
	})
	if err != nil {
		return nil, false, fmt.Errorf("find logs: %w", err)
	}
	out := make([]LogRow, 0, min(found, f.Limit))
	if found == 0 {
		return out, false, nil
	}

	var selected []string
	for segment, rows := range positions {
		selected = append(selected, fmt.Sprintf("(segment = %d AND row_id IN (%s))", segment, strings.Join(rows, ",")))
	}
	size, more := 0, false
	err = s.read(ctx, `
		SELECT timestamp, service_name, level, message, trace_id, span_id, duration_ms, metadata::VARCHAR
		FROM log_rows
		WHERE timestamp >= ?::TIMESTAMP AND timestamp <= ?::TIMESTAMP AND (`+strings.Join(selected, " OR ")+`)
		ORDER BY timestamp DESC, segment DESC, row_id DESC`,
		[]any{oldest, newest}, func(rows *sql.Rows) error {
			var r LogRow
			var metadata *string
			if err := rows.Scan(&r.Timestamp, &r.Service, &r.Level, &r.Message, &r.TraceID, &r.SpanID,
				&r.DurationMS, &metadata); err != nil {
				return err
			}
			if metadata != nil {
				r.Metadata = json.RawMessage(*metadata)
			}
			size += len(r.Message) + len(r.Metadata)
			if more = more || len(out) == f.Limit || (len(out) > 0 && size > maxLogsBytes); !more {
				out = append(out, r)
			}
			return nil
		})
	if err != nil {
		return nil, false, fmt.Errorf("read logs: %w", err)
	}
	return out, more, nil
}

// Services returns the names of all services seen within the retention period.
func (s *Store) Services(ctx context.Context) ([]string, error) {
	out := []string{}
	err := s.read(ctx, "SELECT DISTINCT service_name FROM usage_daily WHERE day >= ?::DATE ORDER BY service_name LIMIT ?",
		[]any{time.Now().UTC().Add(-s.opts.Retention), maxListedServices}, func(rows *sql.Rows) error {
			var name string
			err := rows.Scan(&name)
			out = append(out, name)
			return err
		})
	if err != nil {
		return nil, fmt.Errorf("list services: %w", err)
	}
	return out, nil
}

// Volume is an amount of received telemetry.
type Volume struct {
	LogEvents, LogBytes, SpanEvents float64
}

// Received returns the volume on record and the first day that it covers, or the
// zero time if there is none.
func (s *Store) Received(ctx context.Context) (total Volume, since time.Time, err error) {
	err = s.read(ctx, "SELECT signal, sum(received_events)::DOUBLE, sum(received_bytes)::DOUBLE, min(day) FROM usage_daily GROUP BY signal",
		nil, func(rows *sql.Rows) error {
			var signal string
			var events, bytes float64
			var first time.Time
			if err := rows.Scan(&signal, &events, &bytes, &first); err != nil {
				return err
			}
			if signal == string(event.Traces) {
				total.SpanEvents = events
			} else {
				total.LogEvents, total.LogBytes = events, bytes
			}
			if since.IsZero() || first.Before(since) {
				since = first
			}
			return nil
		})
	if err != nil {
		return Volume{}, time.Time{}, fmt.Errorf("query usage: %w", err)
	}
	return total, since, nil
}

// HourlyEvents estimates how many events arrive per hour, from what was stored
// in the last hour. Stored DEBUG logs are scaled up by the sample rate; if it
// is zero there are none, and the estimate is too low.
func (s *Store) HourlyEvents(ctx context.Context, now time.Time, debugSampleRate float64) (logs, spans float64, err error) {
	now = now.UTC()
	from := now.Add(-time.Hour)
	var first *time.Time
	debugWeight := 0.0
	if debugSampleRate > 0 {
		debugWeight = 1 / debugSampleRate
	}
	err = s.read(ctx, `
		SELECT coalesce(sum(logs), 0)::DOUBLE, coalesce(sum(spans), 0)::DOUBLE, min(first) FROM (
			SELECT sum(CASE WHEN level = 'DEBUG' THEN ?::DOUBLE ELSE 1 END) AS logs, 0 AS spans, min(timestamp) AS first
			FROM logs WHERE timestamp >= ?::TIMESTAMP AND timestamp <= ?::TIMESTAMP
			UNION ALL
			SELECT 0, count(*), min(timestamp)
			FROM spans WHERE timestamp >= ?::TIMESTAMP AND timestamp <= ?::TIMESTAMP)`,
		[]any{debugWeight, from, now, from, now},
		func(rows *sql.Rows) error { return rows.Scan(&logs, &spans, &first) })
	if err != nil {
		return 0, 0, fmt.Errorf("query event rate: %w", err)
	}
	if first == nil {
		return 0, 0, nil
	}
	// A server that started ten minutes ago has only ten minutes to go by.
	scale := float64(time.Hour) / float64(max(now.Sub(*first), time.Minute))
	return logs * scale, spans * scale, nil
}

// Stats describes the stored data.
type Stats struct {
	Storage  StorageUsage `json:"storage"`
	LogRows  int64        `json:"log_rows"`
	SpanRows int64        `json:"span_rows"`
}

func (s *Store) Stats(ctx context.Context) (Stats, error) {
	storage, err := s.StorageUsage()
	if err != nil {
		return Stats{}, err
	}
	out := Stats{Storage: storage}
	err = s.read(ctx, "SELECT (SELECT count(*) FROM logs), (SELECT count(*) FROM spans)", nil,
		func(rows *sql.Rows) error { return rows.Scan(&out.LogRows, &out.SpanRows) })
	if err != nil {
		return out, fmt.Errorf("count rows: %w", err)
	}
	return out, nil
}
