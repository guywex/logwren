package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"logwren/internal/event"
)

func write(t *testing.T, s *Store, events ...event.Event) {
	t.Helper()
	if err := s.Write(t.Context(), events); err != nil {
		t.Fatal(err)
	}
}

func TestOverview(t *testing.T) {
	s := openTest(t, 1<<30)
	now := time.Date(2026, 5, 1, 12, 0, 30, 0, time.UTC)

	empty, err := s.Overview(t.Context(), now, 15*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	if empty.Total != (Health{}) || len(empty.Buckets) != 61 || len(empty.Services) != 0 {
		t.Errorf("empty database: total %+v, %d buckets, services %+v", empty.Total, len(empty.Buckets), empty.Services)
	}

	client := spanEvent(now, 9999, event.LevelError)
	client.Kind = event.KindClient
	web := spanEvent(now.Add(-time.Minute), 30, event.LevelInfo)
	web.Service = "web"
	write(t, s,
		spanEvent(now, 10, event.LevelInfo), spanEvent(now, 10, event.LevelInfo), spanEvent(now, 10, event.LevelInfo),
		spanEvent(now, 10, event.LevelError), web,
		client, // not a request
		spanEvent(now.Add(-time.Hour), 5000, event.LevelError), // too old
		logEvent(now, ""),
	)
	got, err := s.Overview(t.Context(), now, 15*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Total.Requests != 5 || got.Total.Errors != 1 || *got.Total.P95MS != 26 {
		t.Errorf("total = %+v, p95 %v", got.Total, *got.Total.P95MS)
	}
	if len(got.Services) != 2 || got.Services[0].Service != "api" || got.Services[0].Requests != 4 || got.Services[1].Service != "web" {
		t.Errorf("services = %+v", got.Services)
	}
	var sum int64
	for i, b := range got.Buckets {
		sum += b.Requests
		if want := got.From.Add(time.Duration(i) * 15 * time.Second); !b.Start.Equal(want) {
			t.Fatalf("bucket %d starts at %v, want %v", i, b.Start, want)
		}
	}
	if last := got.Buckets[len(got.Buckets)-1]; sum != 5 || last.Requests != 4 || last.Errors != 1 {
		t.Errorf("buckets hold %d requests, the last one %+v", sum, last)
	}

	one, err := s.Overview(t.Context(), now, 15*time.Minute, "web")
	if err != nil {
		t.Fatal(err)
	}
	if one.Total.Requests != 1 || len(one.Services) != 1 {
		t.Errorf("filtered by service: %+v, %+v", one.Total, one.Services)
	}
}

func TestBucketCount(t *testing.T) {
	for _, length := range []time.Duration{15 * time.Minute, time.Hour, 6 * time.Hour, 24 * time.Hour, 7 * 24 * time.Hour, 30 * 24 * time.Hour} {
		if n := length / bucketSize(length); n < 24 || n > 75 {
			t.Errorf("%v is split into %d buckets", length, n)
		}
	}
}

func TestLogs(t *testing.T) {
	s := openTest(t, 1<<30)
	now := time.Now().UTC().Truncate(time.Microsecond)
	oom := event.Event{Signal: event.Logs, Timestamp: now.Add(-time.Second), Service: "orders", Level: event.LevelError,
		Message: "Out of memory at 100%", TraceID: "abc", Metadata: []byte(`{"pod":"orders-7F"}`)}
	write(t, s, logEvent(now.Add(-2*time.Second), ""), oom, logEvent(now, `{"a":1}`))
	// Rows in different segments still come back in order.
	if err := s.addSegment(t.Context(), s.active().id+1); err != nil {
		t.Fatal(err)
	}
	write(t, s, logEvent(now.Add(-3*time.Second), ""))

	for name, tc := range map[string]struct {
		filter LogFilter
		want   int
		more   bool
	}{
		"all":             {LogFilter{Limit: 10}, 4, false},
		"exact limit":     {LogFilter{Limit: 4}, 4, false},
		"limited":         {LogFilter{Limit: 3}, 3, true},
		"service":         {LogFilter{Limit: 10, Service: "orders"}, 1, false},
		"level":           {LogFilter{Limit: 10, Level: "ERROR"}, 1, false},
		"trace":           {LogFilter{Limit: 10, TraceID: "ABC"}, 1, false},
		"message":         {LogFilter{Limit: 10, Search: "out OF memory"}, 1, false},
		"metadata":        {LogFilter{Limit: 10, Search: "ORDERS-7f"}, 1, false},
		"no wildcards":    {LogFilter{Limit: 10, Search: "%"}, 1, false},
		"quote":           {LogFilter{Limit: 10, Search: "' OR 1=1 --"}, 0, false},
		"combined":        {LogFilter{Limit: 10, Service: "orders", Level: "INFO"}, 0, false},
		"before any data": {LogFilter{Limit: 10, To: now.Add(-time.Minute)}, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			tc.filter.From = now.Add(-time.Hour)
			if tc.filter.To.IsZero() {
				tc.filter.To = now
			}
			rows, more, err := s.Logs(t.Context(), tc.filter)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != tc.want || more != tc.more {
				t.Errorf("%d rows, more = %v, want %d, %v", len(rows), more, tc.want, tc.more)
			}
			for i := 1; i < len(rows); i++ {
				if rows[i].Timestamp.After(rows[i-1].Timestamp) {
					t.Error("not sorted by newest first")
				}
			}
		})
	}

	rows, _, err := s.Logs(t.Context(), LogFilter{From: now.Add(-time.Hour), To: now, TraceID: "abc", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if r := rows[0]; !r.Timestamp.Equal(oom.Timestamp) || string(r.Metadata) != `{"pod":"orders-7F"}` || r.SpanID != nil || r.DurationMS != nil {
		t.Errorf("row = %+v", r)
	}
}

func TestUsageQueries(t *testing.T) {
	s := openTest(t, 1<<30)
	if v, since, err := s.Received(t.Context()); err != nil || v != (Volume{}) || !since.IsZero() {
		t.Errorf("empty: %+v, %v, %v", v, since, err)
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	old := today.Add(-72 * time.Hour)
	err := s.AddUsage(t.Context(), map[UsageKey]Usage{
		{Day: today, Signal: event.Logs, Service: "b", Level: "INFO"}:   {ReceivedEvents: 10, ReceivedBytes: 1000},
		{Day: old, Signal: event.Logs, Service: "gone", Level: "INFO"}:  {ReceivedEvents: 5, ReceivedBytes: 500},
		{Day: today, Signal: event.Traces, Service: "a", Level: "INFO"}: {ReceivedEvents: 7, ReceivedBytes: 900},
	})
	if err != nil {
		t.Fatal(err)
	}
	v, since, err := s.Received(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if v != (Volume{LogEvents: 15, LogBytes: 1500, SpanEvents: 7}) || !since.Equal(old) {
		t.Errorf("received %+v since %v", v, since)
	}
	names, err := s.Services(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(names, ",") != "a,b" {
		t.Errorf("services = %v, want a and b only", names)
	}
}

func TestHourlyEvents(t *testing.T) {
	s := openTest(t, 1<<30)
	now := time.Now().UTC()
	if logs, spans, err := s.HourlyEvents(t.Context(), now, 0.1); logs != 0 || spans != 0 || err != nil {
		t.Errorf("empty: %v, %v, %v", logs, spans, err)
	}
	debug := logEvent(now.Add(-30*time.Minute), "")
	debug.Level = event.LevelDebug
	write(t, s, debug, logEvent(now.Add(-time.Minute), ""), spanEvent(now.Add(-time.Minute), 1, "INFO"),
		logEvent(now.Add(-2*time.Hour), ""))
	// Half an hour of data: ten sampled DEBUG logs and one INFO log.
	logs, spans, err := s.HourlyEvents(t.Context(), now, 0.1)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(logs-22) > 0.01 || math.Abs(spans-2) > 0.01 {
		t.Errorf("logs = %v, spans = %v, want 22 and 2", logs, spans)
	}
}

func TestQueryUntrusted(t *testing.T) {
	s := openTest(t, 1<<30)
	now := time.Now().UTC()
	write(t, s, logEvent(now, `{"k":"`+strings.Repeat("é", 600)+`"}`), logEvent(now, ""), logEvent(now, ""))

	for _, query := range []string{
		"SELECT message FROM logs ORDER BY timestamp",
		"SELECT message FROM logs;",
		"-- why\nSELECT message FROM logs -- all",
		"WITH l AS (SELECT * FROM logs) SELECT message FROM l",
	} {
		got, err := s.QueryUntrusted(t.Context(), query, 2)
		if err != nil {
			t.Errorf("%s: %v", query, err)
			continue
		}
		if len(got.Columns) != 1 || got.Columns[0] != "message" || len(got.Rows) != 2 || !got.Truncated || *got.Rows[0][0] != "hello" {
			t.Errorf("%s: %+v", query, got)
		}
	}

	mixed, err := s.QueryUntrusted(t.Context(),
		"SELECT count(*) AS n, NULL AS nothing, max(timestamp) AS t, any_value(metadata->>'k') AS long, quantile_disc(1, [0.1, 0.9]) AS nested FROM logs", 5)
	if err != nil {
		t.Fatal(err)
	}
	row := mixed.Rows[0]
	if *row[0] != "3" || row[1] != nil || !strings.HasPrefix(*row[2], now.Format(time.DateOnly)) || *row[4] != "[1, 1]" {
		t.Errorf("row = %q %v %q %q", *row[0], row[1], *row[2], *row[4])
	}
	if n := len([]rune(*row[3])); n != maxCellRunes+1 {
		t.Errorf("long cell has %d characters", n)
	}
	if mixed.Truncated {
		t.Error("a single row is reported as truncated")
	}
}

// What a model can be expected to write must work.
func TestUsefulQueriesAreAllowed(t *testing.T) {
	s := openTest(t, 1<<30)
	now := time.Now().UTC()
	write(t, s, logEvent(now, `{"http.status_code":504,"resource":{"service.version":"1.2"}}`), spanEvent(now, 12, "ERROR"))
	for _, query := range []string{
		`SELECT service_name, count(*) AS n, count(*) FILTER (WHERE is_error) AS errors,
			round(100.0 * count(*) FILTER (WHERE is_error) / count(*), 2) AS pct, quantile_cont(duration_ms, [0.5, 0.95]) AS p
			FROM spans WHERE timestamp > now()::TIMESTAMP - INTERVAL 15 MINUTE AND kind = 'SERVER'
			GROUP BY ALL HAVING count(*) > 0 ORDER BY errors DESC NULLS LAST LIMIT 20`,
		`SELECT time_bucket(INTERVAL '1 minute', timestamp) AS t, sum(CASE WHEN level = 'ERROR' THEN 1 ELSE 0 END) FROM logs GROUP BY t ORDER BY t`,
		`SELECT date_trunc('minute', timestamp) AS t, strftime(max(timestamp), '%H:%M') FROM logs GROUP BY 1`,
		`SELECT left(message, 80) AS m, count(*), min(timestamp), max(timestamp), any_value(trace_id) FROM logs
			WHERE level IN ('ERROR', 'WARN', 'INFO') AND message ILIKE '%hel%' AND message NOT LIKE 'x%' GROUP BY m`,
		`SELECT (metadata->>'http.status_code')::INT, metadata->'resource'->>'service.version', json_extract_string(metadata, '$.resource') FROM logs`,
		`SELECT regexp_extract(message, '([a-z]+)', 1), split_part(message, ' ', 1), message ~ 'h.*', coalesce(trace_id, 'none') FROM logs`,
		`SELECT s.name, l.message FROM spans s LEFT JOIN logs l USING (trace_id) WHERE s.timestamp BETWEEN TIMESTAMP '2020-01-01' AND now()::TIMESTAMP`,
		`SELECT *, lag(n) OVER (PARTITION BY service_name ORDER BY t) AS before, row_number() OVER () FROM
			(SELECT service_name, date_trunc('hour', timestamp) t, count(*) n FROM logs GROUP BY ALL)`,
		`SELECT service_name AS s FROM logs UNION ALL SELECT max(name) FROM spans ORDER BY s`,
		`WITH errors AS (SELECT service_name, count(*) AS errors FROM logs WHERE level = 'ERROR' GROUP BY 1),
			total AS (SELECT service_name, count(*) AS n FROM logs GROUP BY 1)
			SELECT t.service_name, errors, errors / n AS share FROM total t LEFT JOIN errors e ON e.service_name = t.service_name ORDER BY errors DESC`,
		`SELECT "count_star()" FROM (SELECT count(*) FROM logs)`,
		`SELECT * REPLACE (left(message, 100) AS message) FROM (SELECT * EXCLUDE (metadata) FROM logs) WHERE message <> '' ORDER BY ALL`,
		`SELECT service_name, (SELECT max(duration_ms) FROM spans s WHERE s.trace_id = l.trace_id) AS slowest FROM logs l`,
		`SELECT l.trace_id FROM logs AS l WHERE l.trace_id IN (SELECT trace_id FROM spans WHERE is_error)`,
		`SELECT service_name::TEXT, count(*)::INT8, len(message), ucase(level), dayname(timestamp), ifnull(trace_id, '-'), if(level = 'ERROR', 1, 0), mod(5, 2) FROM logs GROUP BY ALL`,
		`SELECT level, count(*) FROM logs GROUP BY ROLLUP (level) HAVING count(*) > 0`,
		`SELECT x, y FROM (VALUES (1, 'a'), (2, 'b')) v(x, y) JOIN (SELECT 1 AS one) ON x = one`,
		`SUMMARIZE logs`,
		`SELECT level, strftime(timestamp, '%H:%M') FROM logs TABLESAMPLE 50%`,
		`WITH errors AS (SELECT service_name, count(*) AS errors FROM logs GROUP BY 1) SELECT service_name, errors FROM errors ORDER BY errors DESC`,
		`SELECT coalesce(a.level, b.level) FROM logs a FULL JOIN logs b ON a.trace_id = b.span_id`,
		`SELECT DISTINCT ON (service_name) service_name, extract(epoch FROM timestamp), date_diff('second', timestamp, now()::TIMESTAMP) FROM logs`,
		`SELECT * EXCLUDE (metadata) FROM logs WHERE trace_id IS NULL AND EXISTS (SELECT 1 FROM spans WHERE is_error)`,
		`SELECT sum(received_events) FROM usage_daily WHERE day >= current_date - 7`,
		`SELECT count(DISTINCT trace_id), arg_max(message, timestamp), median(duration_ms), TRY_CAST('1' AS DOUBLE) FROM logs`,
		`DESCRIBE logs`,
	} {
		if _, err := s.QueryUntrusted(t.Context(), query, 50); err != nil {
			t.Errorf("%s: %v", query, err)
		}
	}
}

func TestQueryUntrustedRefusesEverythingElse(t *testing.T) {
	s := openTest(t, 1<<30)
	write(t, s, logEvent(time.Now(), ""))
	if err := s.AddUsage(t.Context(), map[UsageKey]Usage{
		{Day: time.Now().UTC().Truncate(24 * time.Hour), Signal: event.Logs, Service: "a", Level: "INFO"}: {ReceivedEvents: 1},
	}); err != nil {
		t.Fatal(err)
	}
	seg := s.active().catalog()
	if err := os.WriteFile(filepath.Join(s.opts.Dir, "credentials.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, query := range []string{
		"",
		"DELETE FROM usage_daily",
		"DELETE FROM " + seg + ".logs",
		"SELECT 1; DELETE FROM usage_daily",
		"COMMIT; DELETE FROM usage_daily; SELECT 1",
		"SELECT 1') ; COMMIT; DELETE FROM usage_daily; SELECT * FROM query('SELECT 1",
		"WITH x AS (DELETE FROM usage_daily RETURNING *) SELECT * FROM x",
		"DROP VIEW logs",
		"CREATE TABLE x (a INT)",
		"DETACH " + seg,
		"ATTACH ':memory:' AS x",
		"SET memory_limit = '10GB'",
		"PRAGMA disable_checkpoint_on_shutdown",
		"CALL force_checkpoint()",
		"INSTALL httpfs",
		"COPY logs TO '" + s.segmentDir() + "/x.csv'",
		"SELECT * FROM read_text('/etc/passwd')",
		"SELECT * FROM read_text('" + s.opts.Dir + "/credentials.json')",
		"SELECT * FROM read_text('" + s.segmentDir() + "/../credentials.json')",
		"SELECT * FROM 'https://example.com/x.csv'",
		"SELECT * FROM glob('/etc/*')",
		"SELECT getenv('ANTHROPIC_API_KEY')",
		// These would crash the server or use all of its memory.
		"SELECT json_transform(repeat('[', 300000), repeat('[', 30000))",
		"SELECT length(repeat('a', 1000000000))",
		"SELECT main.repeat('a', 9)",
		"SELECT 'a'.repeat(9)",
		"SELECT x FROM (SELECT Repeat('a', 9) AS x) WHERE x IN (SELECT 'a')",
		"SELECT count(*) FILTER (WHERE repeat('a', 9) = 'a') FROM logs",
		"SELECT count(*) OVER (ORDER BY repeat('a', 9)) FROM logs",
		"SELECT message FROM logs ORDER BY repeat(message, 9)",
		"SELECT message FROM logs QUALIFY repeat(message, 9) = 'a'",
		"SELECT message FROM logs LIMIT length(repeat('a', 9))",
		"WITH x AS (SELECT repeat('a', 9)) SELECT * FROM x",
		"SELECT lpad('a', 9), rpad('a', 9), printf('%9d', 1)",
		"SELECT message || message FROM logs",
		"SELECT [message, message] FROM logs",
		"SELECT [x || x FOR x IN ['a']]",
		"SELECT [lower(x) FOR x IN ['a']]",
		"SELECT '[[1]]'::INTEGER[][]",
		"SELECT metadata->>'$..*' FROM logs",
		"SELECT metadata->'$[*]' FROM logs",
		"SELECT metadata->message FROM logs",
		"SELECT strftime(timestamp, message) FROM logs",
		"SELECT * FROM range(10)",
		"WITH RECURSIVE x AS (SELECT 1 AS n UNION ALL SELECT n + 1 FROM x) SELECT max(n) FROM x",
		"PIVOT logs ON level USING list(message)",
		"SELECT string_agg(message, '') FROM logs",
		"SELECT max(message, 900000) FROM logs",
		"SELECT json_extract(message, lower('$..*')) FROM logs",
		"SELECT regexp_extract(message, '(.*)', ['a']) FROM logs",
		"SELECT regexp_matches(message, message) FROM logs",
		"SELECT strftime(timestamp, '" + strings.Repeat("%c", 100) + "') FROM logs",
		"SELECT COLUMNS(*)::VARCHAR FROM logs",
		"SELECT count(*) FROM logs GROUP BY CUBE (timestamp, service_name, level, message, trace_id, span_id)",
		"SELECT quantile_disc(message, [" + strings.Repeat("0.5,", 9) + "0.5]) FROM logs",
		"SELECT #1, message COLLATE nocase, $1 FROM logs",
		"SELECT strftime('2026-01-01', message) FROM logs",
		"SELECT strftime(message, '2026-01-01') FROM logs",
		"SELECT * FROM logs AT (VERSION => length(repeat('a', 9)))",
		"SELECT * FROM (SELECT 1 AS x) TABLESAMPLE (repeat('a', 9))",
		"WITH RECURSIVE x(a, b) USING KEY (a) AS (SELECT 1, 2 UNION SELECT a, b FROM x) SELECT * FROM x",
		// Things that grow with each step.
		"SELECT 1 AS c0" + doubling(40, ", c%[1]d + c%[1]d AS c%[2]d"),
		"SELECT * FROM (SELECT 1 AS c0" + doubling(40, ", (SELECT c%[1]d + c%[1]d) AS c%[2]d") + ")",
		"WITH a0 AS (SELECT 1 AS x)" + doubling(20, ", a%[2]d AS (SELECT * FROM a%[1]d x, a%[1]d y)") + " SELECT * FROM a20 LIMIT 1",
		"SELECT * FROM (SELECT *, * FROM (SELECT *, * FROM (SELECT *, * FROM (SELECT *, * FROM logs))))",
		"SELECT max(length(left(message, -1)))" + strings.Repeat(", max(length(left(message, -1)))", 20) + " FROM logs",
		"SELECT left(message, -1) AS a, a, a, a, a, a, a, a, a, a FROM logs",
		"WITH m AS (SELECT lower(message) AS x, upper(message) AS y FROM logs) SELECT 1 FROM m a, m b, m c, m d, m e",
		"SELECT count(*) FROM logs" + strings.Repeat(", logs", 40),
		// Whole rows.
		"SELECT t::VARCHAR FROM (SELECT 1 AS x) t",
		"SELECT logs FROM logs",
		"SELECT main.logs FROM logs",
		"SELECT \"LOGS\"::VARCHAR FROM logs",
		"SELECT 1 AS t, t::VARCHAR FROM logs t",
		"SELECT unnamed_subquery::VARCHAR FROM (SELECT 1 AS x)",
		"SELECT valueslist FROM (VALUES (1))",
		"SELECT x FROM logs t, (SELECT t::VARCHAR AS x)",
		"SELECT (SELECT t::VARCHAR FROM (SELECT 1 AS x) t) FROM (SELECT 2 AS t) o",
		"SELECT (SELECT t::VARCHAR) FROM (SELECT 2 AS x) t",
		"SELECT t::VARCHAR FROM (SELECT * EXCLUDE (t) FROM (SELECT 1 AS t, 2 AS x)) t",
		"SELECT t::VARCHAR FROM (SELECT 1 AS a UNION ALL SELECT 1 AS t) t",
		"SELECT t::VARCHAR FROM (SELECT a.* FROM (SELECT 1 AS x) a, (SELECT 1 AS t) b) t",
		"SELECT t::VARCHAR FROM (SELECT * FROM (SELECT 1 AS x) a SEMI JOIN (SELECT 1 AS t) b ON true) t",
		"SELECT level::VARCHAR FROM (SELECT 1 AS x) level ANTI JOIN logs ON true",
		"SELECT key::VARCHAR FROM (SUMMARIZE logs) key",
		"SELECT 1 AS t FROM logs t ORDER BY t::VARCHAR",
		"SELECT level FROM logs ORDER BY COLUMNS(* REPLACE (repeat(message, 9) AS message))",
		"SELECT upper(a), lower(a), upper(a), lower(a), upper(a) FROM (SELECT level AS a FROM logs UNION ALL SELECT lower(message) FROM logs)",
		"SELECT \"\u212a\"::VARCHAR FROM (SELECT 1 AS k) \"\u212a\"", // the Kelvin sign, a K for Go but not for DuckDB
		// Tables that are not ours.
		"SELECT * FROM '" + s.segmentDir() + "/x.csv'",
		"SELECT * FROM " + seg + ".main.logs",
		"SELECT * FROM log_rows",
		"SELECT * FROM pg_catalog.pg_settings",
		"SELECT * FROM pg_settings",
		"SELECT * FROM sqlite_master",
		"SELECT * FROM duckdb_logs",
		"SELECT * FROM pragma_database_list",
		"SHOW memory_limit",
		"SHOW TABLES",
		"SELECT '" + strings.Repeat("a", maxQueryBytes) + "'",
		"SELECT " + strings.Repeat("(", 4000) + "1" + strings.Repeat(")", 4000),
		"SELECT \x00",
		"SELECT '\xff'",
	} {
		if got, err := s.QueryUntrusted(t.Context(), query, 5); err == nil {
			t.Errorf("%q was allowed: %+v", query, got)
		}
	}
	if n := count(t, s, "SELECT (SELECT count(*) FROM usage_daily) + (SELECT count(*) FROM logs)"); n != 2 {
		t.Errorf("%d rows are left, want 2", n)
	}
	// The connection must be usable for writes again.
	write(t, s, logEvent(time.Now(), ""))
}

func doubling(steps int, format string) string {
	var out strings.Builder
	for i := range steps {
		fmt.Fprintf(&out, format, i, i+1)
	}
	return out.String()
}

func TestQueryLimits(t *testing.T) {
	s := openTest(t, 1<<30)
	const endless = `WITH d(n) AS (VALUES (0), (1), (2), (3), (4), (5), (6), (7), (8), (9)),
		e AS (SELECT a.n + b.n * c.n + d.n AS n FROM d a, d b, d c, d d)
		SELECT max(a.n * b.n + c.n) FROM e a, e b, e c`

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := s.QueryUntrusted(ctx, endless, 1)
	if err == nil || errors.Is(err, ErrQueryTimeout) || time.Since(start) > 5*time.Second {
		t.Errorf("canceled by the caller: %v after %v", err, time.Since(start))
	}

	// Our own limit has a clear message.
	expired, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	if err := timeoutError(t.Context(), expired.Err()); !errors.Is(err, ErrQueryTimeout) {
		t.Errorf("own limit: %v", err)
	}

	// Waiting for a free reader is bounded too.
	for range maxReaders {
		s.readers <- struct{}{}
	}
	ctx, cancel = context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := s.Services(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("no free reader: %v", err)
	}
	for range maxReaders {
		<-s.readers
	}
	if _, err := s.Services(t.Context()); err != nil {
		t.Errorf("after the limit: %v", err)
	}
}
