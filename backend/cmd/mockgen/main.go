// Command mockgen sends realistic telemetry from a simulated online shop to a
// logwren server, with an incident every few minutes.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"logwren/internal/auth"
	"logwren/internal/config"
)

const (
	batchItems = 2000
	retryDelay = time.Second
)

func main() {
	target := flag.String("target", "http://localhost:8080", "base URL of the logwren server")
	rps := flag.Float64("rps", 10, "average customer requests per second (each produces about 12 logs and spans)")
	backfill := flag.Duration("backfill", time.Hour, "history to create first if the server has no data, 0 for none")
	every := flag.Duration("incident-every", 10*time.Minute, "time between the starts of incidents, 0 for none")
	duration := flag.Duration("incident-duration", 90*time.Second, "how long each incident lasts")
	seed := flag.Uint64("seed", 0, "random seed, 0 for a random one")
	flag.Parse()

	if *rps <= 0 || *backfill < 0 || *every < 0 || *duration < 0 || (*every > 0 && *duration >= *every) {
		fmt.Fprintln(os.Stderr, "mockgen: -rps must be positive, durations must not be negative, and incidents must be shorter than the time between them")
		os.Exit(2)
	}
	if *seed == 0 {
		*seed = rand.Uint64()
	}

	cfg, err := config.FromEnv()
	if err != nil {
		slog.Error("invalid settings", "error", err)
		os.Exit(2)
	}
	creds, err := auth.Load(cfg.DataDir, cfg.Credentials)
	if err != nil {
		slog.Error("no credentials: start the server first, and use its data directory or its password and ingest key", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	now := time.Now()
	sim := &simulator{
		rng:      rand.New(rand.NewPCG(*seed, 0)),
		rps:      *rps,
		schedule: schedule{origin: now, every: *every, duration: *duration},
	}
	c := &client{creds: creds, base: strings.TrimRight(*target, "/"), http: &http.Client{Timeout: 30 * time.Second}}
	slog.Info("mockgen starting", "target", c.base, "rps", *rps, "seed", *seed)

	if err := run(ctx, sim, c, now, *backfill); err != nil && ctx.Err() == nil {
		slog.Error("mockgen stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, sim *simulator, c *client, now time.Time, backfill time.Duration) error {
	empty, err := c.serverIsEmpty(ctx)
	if err != nil {
		return err
	}
	if empty && backfill > 0 {
		if err := sendHistory(ctx, sim, c, now, backfill); err != nil {
			return err
		}
	}

	slog.Info("sending live traffic")
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	var active *incident
	for {
		select {
		case <-ctx.Done():
			return nil
		case t := <-ticker.C:
			if inc, _ := sim.schedule.at(t); inc != active {
				if inc != nil {
					slog.Info("incident started", "incident", inc.name)
				} else {
					slog.Info("incident resolved", "incident", active.name)
				}
				active = inc
			}
			if err := c.send(ctx, sim.step(t)); err != nil {
				return err
			}
		}
	}
}

func sendHistory(ctx context.Context, sim *simulator, c *client, now time.Time, length time.Duration) error {
	slog.Info("server is empty, creating history", "length", length.String())
	var buf telemetry
	for t := now.Add(-length); t.Before(now); t = t.Add(tick) {
		next := sim.step(t)
		buf.logs = append(buf.logs, next.logs...)
		buf.spans = append(buf.spans, next.spans...)
		if len(buf.logs)+len(buf.spans) >= batchItems {
			if err := c.send(ctx, buf); err != nil {
				return err
			}
			buf = telemetry{}
		}
	}
	return c.send(ctx, buf)
}

type client struct {
	base  string
	creds auth.Credentials
	http  *http.Client
}

func (c *client) serverIsEmpty(ctx context.Context) (bool, error) {
	body, err := c.do(ctx, http.MethodGet, "/v1/stats", nil)
	if err != nil {
		return false, err
	}
	var stats struct {
		LogRows  int64 `json:"log_rows"`
		SpanRows int64 `json:"span_rows"`
	}
	if err := json.Unmarshal(body, &stats); err != nil {
		return false, fmt.Errorf("decode stats: %w", err)
	}
	return stats.LogRows+stats.SpanRows == 0, nil
}

func (c *client) send(ctx context.Context, t telemetry) error {
	return errors.Join(c.post(ctx, "/v1/logs", t.logs), c.post(ctx, "/v1/traces", t.spans))
}

func (c *client) post(ctx context.Context, path string, items []item) error {
	for len(items) > 0 {
		n := min(len(items), batchItems)
		body, err := json.Marshal(items[:n])
		if err != nil {
			return fmt.Errorf("encode items: %w", err)
		}
		if _, err := c.do(ctx, http.MethodPost, path, body); err != nil {
			return err
		}
		items = items[n:]
	}
	return nil
}

// do sends a request, and repeats it until it succeeds if the server is
// unreachable or overloaded. Other failures are bugs and are returned.
func (c *client) do(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	for {
		res, status, err := c.try(ctx, method, path, body)
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case err == nil && status < 300:
			return res, nil
		case err == nil && status != http.StatusTooManyRequests && status < 500:
			return nil, fmt.Errorf("%s %s: status %d: %s", method, path, status, res)
		}
		slog.Warn("server not ready, retrying", "path", path, "status", status, "error", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(retryDelay):
		}
	}
}

func (c *client) try(ctx context.Context, method, path string, body []byte) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	secret := c.creds.Password
	if method == http.MethodPost {
		secret = c.creds.IngestKey
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	res, err := c.http.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()
	out, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return out, res.StatusCode, err
}
