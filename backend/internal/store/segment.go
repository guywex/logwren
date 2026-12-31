package store

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Raw data lives in a sequence of small DuckDB files. New rows go to the last
// one, the active segment, and space is freed by deleting the first one.
//
// Deleting rows from a single file cannot enforce a strict cap: DuckDB seldom
// shrinks a file, compaction briefly needs room for a second copy of the data,
// and nothing is reclaimed while a query is reading. Deleting a file has none
// of those problems, and a query that is reading it still finishes.

//go:embed segment.sql
var segmentSQL string

const (
	// segmentsPerCap sets the segment size to a fraction of the storage cap.
	// It is also the share of history lost by one eviction.
	segmentsPerCap = 16
	// segmentsPerRetention sets the longest time a segment stays active, and so
	// how far past the retention period a row can survive.
	segmentsPerRetention = 8

	// blockSize is the smallest that DuckDB supports. With small row groups, its
	// default of 256 KB would waste most of the space.
	blockSize = 16 << 10

	// reattachInterval and reattachTimeout are how often and how long to try to
	// open a segment again that broke.
	reattachInterval = 5 * time.Second
	reattachTimeout  = 10 * time.Minute

	segmentExt = ".duckdb"
	damagedExt = ".damaged" // added to segments that cannot be opened
)

// ErrStorageFull means a write cannot fit under the storage cap at all.
var ErrStorageFull = errors.New("storage cap reached")

// StorageUsage describes the disk space in use.
type StorageUsage struct {
	DiskBytes int64 `json:"disk_bytes"`
	MaxBytes  int64 `json:"max_bytes"`
	Segments  int64 `json:"segments"`
	// EvictedBytes were deleted to stay under MaxBytes since the server started.
	EvictedBytes int64 `json:"evicted_bytes"`
}

type segment struct {
	id      int
	created time.Time
}

// detachedSegment broke and is not open again yet.
type detachedSegment struct {
	segment
	broke, tried time.Time
}

// catalog is the name under which the segment is attached.
func (g segment) catalog() string { return fmt.Sprintf("seg_%08d", g.id) }

func (s *Store) segmentDir() string { return filepath.Join(s.opts.Dir, "segments") }

func (s *Store) segmentPath(g segment) string {
	return filepath.Join(s.segmentDir(), fmt.Sprintf("%08d%s", g.id, segmentExt))
}

func (s *Store) active() segment { return s.segments[len(s.segments)-1] }

// openSegments attaches the existing segments, or creates the first one.
func (s *Store) openSegments(ctx context.Context) error {
	entries, err := os.ReadDir(s.segmentDir()) // sorted, so oldest first
	if err != nil {
		return fmt.Errorf("list segments: %w", err)
	}
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), segmentExt)
		if !ok {
			continue // a write-ahead log, or damaged
		}
		var g segment
		if _, err := fmt.Sscanf(name, "%d", &g.id); err != nil || s.segmentPath(g) != filepath.Join(s.segmentDir(), entry.Name()) {
			return fmt.Errorf("unexpected file %s in %s", entry.Name(), s.segmentDir())
		}
		if err := s.attach(ctx, g); err != nil {
			return err
		}
		err := s.db.QueryRowContext(ctx, "SELECT created_at FROM "+g.catalog()+".segment_info").Scan(&g.created)
		if err != nil {
			return fmt.Errorf("read segment %s: %w", s.segmentPath(g), err)
		}
		s.segments = append(s.segments, g)
	}
	if len(s.segments) == 0 {
		return s.addSegment(ctx, 1)
	}
	return s.updateViews(ctx)
}

// rowGroupSize is how many rows DuckDB keeps together. A checkpoint loads that
// many into memory, so DuckDB's default of 122,880 is too much for long texts.
// This allows a quarter of the memory for rows of the largest size.
func (s *Store) rowGroupSize() int {
	const step = 2048 // DuckDB accepts multiples of this
	const maxRowKB = 32
	return step * min(max(1, s.opts.MemoryLimitMB<<10/4/maxRowKB/step), 60)
}

func (s *Store) attach(ctx context.Context, g segment) error {
	_, err := s.db.ExecContext(ctx, fmt.Sprintf("ATTACH %s AS %s (ROW_GROUP_SIZE %d)", quote(s.segmentPath(g)), g.catalog(), s.rowGroupSize()))
	if err != nil {
		return fmt.Errorf("attach segment %s: %w", s.segmentPath(g), err)
	}
	return nil
}

// addSegment creates a segment and makes it the active one.
//
// The file is built under a temporary name, so that a crash cannot leave a
// segment without its tables.
func (s *Store) addSegment(ctx context.Context, id int) error {
	g := segment{id: id, created: time.Now().UTC()}
	final := s.segmentPath(g)
	building := final + ".new"
	if err := removeDatabase(building); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, fmt.Sprintf("ATTACH %s AS building (ROW_GROUP_SIZE %d, BLOCK_SIZE %d)", quote(building), s.rowGroupSize(), blockSize)); err != nil {
		return fmt.Errorf("create segment: %w", err)
	}
	_, err := s.db.ExecContext(ctx, fmt.Sprintf(segmentSQL, "building"), g.created)
	if _, derr := s.db.ExecContext(ctx, "DETACH building"); derr != nil { // checkpoints
		err = errors.Join(err, derr)
	}
	if err != nil {
		return fmt.Errorf("create segment tables: %w", err)
	}
	if err := os.Rename(building, final); err != nil {
		return fmt.Errorf("create segment: %w", err)
	}
	if err := s.attach(ctx, g); err != nil {
		return err
	}
	s.segments = append(s.segments, g)
	if err := s.updateViews(ctx); err != nil {
		// Undo, so that a retry starts over instead of writing rows that no
		// query can see.
		s.segments = s.segments[:len(s.segments)-1]
		_, derr := s.db.ExecContext(ctx, "DETACH "+g.catalog())
		return errors.Join(err, derr)
	}
	return nil
}

// rotateIfNeeded starts a new segment when the active one is large or old.
func (s *Store) rotateIfNeeded(ctx context.Context) error {
	g := s.active()
	size, err := databaseSize(s.segmentPath(g))
	if err != nil {
		return err
	}
	if size < s.opts.MaxBytes/segmentsPerCap && time.Since(g.created) < s.opts.Retention/segmentsPerRetention {
		return nil
	}
	// Move the write-ahead log into the file now, as nothing will do so later.
	if _, err := s.db.ExecContext(ctx, "CHECKPOINT "+g.catalog()); err != nil {
		return fmt.Errorf("checkpoint segment: %w", err)
	}
	return s.addSegment(ctx, g.id+1)
}

// isDetached reports whether err means that DuckDB stopped using a segment. It
// does that if a checkpoint fails, for example for lack of memory. There is no
// error type for it.
func isDetached(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "has been invalidated") || isDurable(err))
}

// isDurable reports whether err came after a transaction was safely stored. It
// does not have to be a transaction of the caller: it can be one that created a
// segment, for example.
func isDurable(err error) bool {
	return err != nil && strings.Contains(err.Error(), "COMMIT succeeded and is durable")
}

// replaceActive starts a new segment after the active one broke because of
// cause, and tries to open the old one again for reading. Without this,
// everything would fail until a restart, or even after it.
func (s *Store) replaceActive(ctx context.Context, cause error) error {
	broken := s.active()
	slog.Error("a segment failed, continuing with a new one", "segment", broken.id, "error", cause)
	s.segments = slices.Clone(s.segments[:len(s.segments)-1])
	if err := s.addSegment(ctx, broken.id+1); err != nil {
		return errors.Join(errUnrepaired, err)
	}
	if _, err := s.db.ExecContext(ctx, "DETACH "+broken.catalog()); err != nil {
		return errors.Join(errUnrepaired, err)
	}
	s.detached = append(s.detached, &detachedSegment{segment: broken, broke: time.Now()})
	return s.reattach(ctx)
}

// reattach opens segments again that broke. While a query still reads from one,
// or if memory is short, that fails for a while. DuckDB has no reliable way to
// tell this from damage, so a segment is only given up after some time.
func (s *Store) reattach(ctx context.Context) error {
	for _, d := range slices.Clone(s.detached) {
		if time.Since(d.tried) < reattachInterval {
			continue
		}
		err := s.reattachOne(ctx, d.segment)
		if err == nil {
			slog.Info("a failed segment is open again", "segment", d.id)
		} else if ctx.Err() != nil || time.Since(d.broke) < reattachTimeout {
			slog.Warn("a failed segment cannot be opened again yet, its data is missing from queries", "segment", d.id, "error", err)
			d.tried = time.Now()
			continue
		} else {
			// Keep the files, but out of the way: the server could not start with them.
			slog.Error("a failed segment cannot be opened again, its data is missing from queries", "segment", d.id, "error", err)
			path := s.segmentPath(d.segment)
			err := errors.Join(ignoreMissing(os.Rename(path+".wal", path+".wal"+damagedExt)), os.Rename(path, path+damagedExt))
			if err != nil {
				return errors.Join(errUnrepaired, err)
			}
		}
		s.detached = slices.DeleteFunc(s.detached, func(other *detachedSegment) bool { return other == d })
	}
	return nil
}

func (s *Store) reattachOne(ctx context.Context, g segment) error {
	if err := s.attach(ctx, g); err != nil {
		return err
	}
	before := s.segments
	s.segments = append(slices.Clone(before), g)
	slices.SortFunc(s.segments, func(a, b segment) int { return a.id - b.id })
	err := s.updateViews(ctx)
	if err == nil {
		return nil
	}
	s.segments = before // the views did not change
	if _, derr := s.db.ExecContext(context.WithoutCancel(ctx), "DETACH "+g.catalog()); derr != nil {
		return errors.Join(err, derr)
	}
	return err
}

// removeDamaged deletes what reattach could not open and was last changed before
// the given time. It reports whether there was anything.
func (s *Store) removeDamaged(before time.Time) (removed bool, err error) {
	paths, err := filepath.Glob(filepath.Join(s.segmentDir(), "*"+damagedExt))
	for _, path := range paths {
		info, serr := os.Stat(path)
		if serr == nil && !info.ModTime().Before(before) {
			continue
		}
		removed = true
		err = errors.Join(err, serr, os.Remove(path))
	}
	return removed, err
}

// dropOldest deletes the oldest segment and returns how much space that freed.
func (s *Store) dropOldest(ctx context.Context) (int64, error) {
	g := s.segments[0]
	size, err := databaseSize(s.segmentPath(g))
	if err != nil {
		return 0, err
	}
	// Take it out of the views first, so that no new query can refer to it.
	s.segments = s.segments[1:]
	if err := s.updateViews(ctx); err != nil {
		s.segments = append([]segment{g}, s.segments...)
		return 0, err
	}
	if _, err := s.db.ExecContext(ctx, "DETACH "+g.catalog()); err != nil {
		return 0, fmt.Errorf("detach segment: %w", err)
	}
	return size, removeDatabase(s.segmentPath(g))
}

func (s *Store) updateViews(ctx context.Context) error {
	var sql strings.Builder
	sql.WriteString("BEGIN;")
	for _, view := range []struct{ name, columns, table string }{
		{"logs", "*", "logs"},
		{"spans", "*", "spans"},
		// For Logs, which looks up rows by their position.
		{"log_rows", "*, %d AS segment, rowid AS row_id", "logs"},
	} {
		fmt.Fprintf(&sql, "CREATE OR REPLACE VIEW %s AS ", view.name)
		for i, g := range s.segments {
			if i > 0 {
				// By name, so that later versions can add columns without
				// rewriting old segments.
				sql.WriteString(" UNION ALL BY NAME ")
			}
			columns := strings.ReplaceAll(view.columns, "%d", strconv.Itoa(g.id))
			fmt.Fprintf(&sql, "SELECT %s FROM %s.%s", columns, g.catalog(), view.table)
		}
		sql.WriteString(";")
	}
	sql.WriteString("COMMIT;")

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("get connection: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, sql.String()); err != nil {
		_ = rollback(ctx, conn)
		return fmt.Errorf("update views: %w", err)
	}
	s.segmentCount.Store(int64(len(s.segments)))
	return nil
}

// makeRoom deletes old segments until a write of size bytes fits under the cap.
func (s *Store) makeRoom(ctx context.Context, size int64) error {
	// The write can take its own size in the write-ahead log, and the same
	// again in the file while it is being checkpointed.
	need := 2 * size
	for {
		used, err := s.diskBytes()
		if err != nil {
			return err
		}
		if used+need <= s.opts.MaxBytes-s.opts.MaxBytes/segmentsPerCap/2 {
			return nil
		}
		if removed, err := s.removeDamaged(time.Now().Add(time.Hour)); err != nil {
			return fmt.Errorf("delete damaged segments: %w", err)
		} else if removed {
			continue
		}
		if len(s.segments) == 1 {
			if len(s.detached) == 0 {
				return ErrStorageFull
			}
			if err := removeDatabase(s.segmentPath(s.detached[0].segment)); err != nil {
				return err
			}
			s.detached = s.detached[1:]
			continue
		}
		freed, err := s.dropOldest(ctx)
		if err != nil {
			return err
		}
		s.evictedBytes.Add(freed)
		slog.Info("storage guardrail deleted the oldest data", "freed_mb", freed>>20,
			"used_mb", used>>20, "cap_mb", s.opts.MaxBytes>>20)
	}
}

// ApplyRetention deletes segments that only hold data older than the retention
// period.
func (s *Store) ApplyRetention(ctx context.Context, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.reattach(ctx); err != nil {
		return err
	}
	// Rotating here lets data expire even if nothing new arrives.
	if err := s.rotateIfNeeded(ctx); isDetached(err) {
		if err := s.replaceActive(ctx, err); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	cutoff := now.Add(-s.opts.Retention).UTC()
	for len(s.segments) > 1 {
		var newest *time.Time
		err := s.db.QueryRowContext(ctx, fmt.Sprintf(`
			SELECT max(t) FROM (
				SELECT max(timestamp) AS t FROM %[1]s.logs
				UNION ALL
				SELECT max(timestamp) FROM %[1]s.spans)`, s.segments[0].catalog())).Scan(&newest)
		if err != nil {
			return fmt.Errorf("read segment age: %w", err)
		}
		if newest != nil && !newest.Before(cutoff) {
			break
		}
		if _, err := s.dropOldest(ctx); err != nil {
			return err
		}
	}

	if _, err := s.removeDamaged(cutoff); err != nil {
		return fmt.Errorf("delete damaged segments: %w", err)
	}

	_, err := s.db.ExecContext(ctx, "DELETE FROM usage_daily WHERE day < ?::DATE", now.Add(-usageRetention).UTC())
	if err != nil {
		return fmt.Errorf("delete old usage: %w", err)
	}
	return nil
}

func (s *Store) StorageUsage() (StorageUsage, error) {
	used, err := s.diskBytes()
	return StorageUsage{
		DiskBytes:    used,
		MaxBytes:     s.opts.MaxBytes,
		Segments:     s.segmentCount.Load(),
		EvictedBytes: s.evictedBytes.Load(),
	}, err
}

// diskBytes is the size of all files in the data directory.
func (s *Store) diskBytes() (int64, error) {
	var total int64
	err := filepath.WalkDir(s.opts.Dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return ignoreMissing(err)
		}
		info, err := d.Info()
		if err != nil {
			return ignoreMissing(err)
		}
		total += info.Size()
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("measure data directory: %w", err)
	}
	return total, nil
}

// databaseSize is the size of a database file and its write-ahead log.
func databaseSize(path string) (int64, error) {
	var total int64
	for _, p := range []string{path, path + ".wal"} {
		info, err := os.Stat(p)
		if ignoreMissing(err) != nil {
			return 0, fmt.Errorf("measure segment: %w", err)
		}
		if err == nil {
			total += info.Size()
		}
	}
	return total, nil
}

func removeDatabase(path string) error {
	// The log first: on its own, it would be replayed into a new file.
	for _, p := range []string{path + ".wal", path} {
		if err := ignoreMissing(os.Remove(p)); err != nil {
			return fmt.Errorf("delete segment: %w", err)
		}
	}
	return nil
}

// ignoreMissing tolerates files that disappear, as they do in a checkpoint.
func ignoreMissing(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// quote returns s as a SQL string literal.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
