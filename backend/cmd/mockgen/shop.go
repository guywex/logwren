package main

import (
	"fmt"
	"math"
	"math/rand/v2"
	"time"
)

// item is one element of logwren's flat JSON format.
type item struct {
	Timestamp    time.Time      `json:"timestamp"`
	ServiceName  string         `json:"service_name"`
	Level        string         `json:"level"`
	Message      string         `json:"message"`
	TraceID      string         `json:"trace_id,omitempty"`
	SpanID       string         `json:"span_id,omitempty"`
	ParentSpanID string         `json:"parent_span_id,omitempty"`
	Kind         string         `json:"kind,omitempty"`
	DurationMS   *float64       `json:"duration_ms,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
}

// telemetry is what the simulated shop emitted during some period.
type telemetry struct {
	logs, spans []item
}

// operation is a unit of work in a service, and the calls it makes in order.
type operation struct {
	service string
	name    string
	client  bool    // a call to a database or third party, seen from the caller
	query   string  // the SQL statement, for database calls
	ms      float64 // typical time excluding calls
	calls   []operation
}

const (
	stripeCall  = "POST api.stripe.com/v1/charges"
	ordersQuery = "INSERT INTO orders (user_id, total) VALUES ($1, $2) RETURNING id"
)

var (
	verifyToken = operation{service: "auth-service", name: "POST /internal/verify", ms: 6}
	stock       = operation{service: "inventory-service", name: "GET /internal/stock", ms: 8, calls: []operation{
		{service: "inventory-service", name: "SELECT stock", client: true, query: "SELECT sku, qty FROM stock WHERE sku = ANY($1)", ms: 5},
	}}

	// routes are the requests customers make. Repeating one raises its share.
	browse = operation{service: "api-gateway", name: "GET /products", ms: 4, calls: []operation{stock}}
	viewed = operation{service: "api-gateway", name: "GET /orders/{id}", ms: 4, calls: []operation{
		verifyToken,
		{service: "orders-service", name: "GET /internal/orders", ms: 7, calls: []operation{
			{service: "orders-service", name: "SELECT orders", client: true, query: "SELECT * FROM orders WHERE id = $1", ms: 9},
		}},
	}}
	checkout = operation{service: "api-gateway", name: "POST /checkout", ms: 6, calls: []operation{
		verifyToken, stock,
		{service: "orders-service", name: "POST /internal/orders", ms: 12, calls: []operation{
			{service: "orders-service", name: "INSERT orders", client: true, query: ordersQuery, ms: 14},
			{service: "payments-service", name: "POST /internal/charge", ms: 9, calls: []operation{
				{service: "payments-service", name: stripeCall, client: true, ms: 120},
			}},
		}},
	}}
	routes = []operation{browse, browse, browse, browse, browse, viewed, viewed, viewed, checkout, checkout}
)

// failure is an error on its way up the call chain.
type failure struct {
	errType string
	message string
	status  int
}

// incident is a fault in one service. It breaks some matching operations and
// slows down the rest.
type incident struct {
	name     string
	affects  func(*operation) bool
	failRate float64
	failure  failure
	failMS   float64 // time a failing operation takes
	slowdown float64 // for operations that still succeed

	onset   item // logged once, when the incident begins
	symptom item // logged every few seconds while it lasts
}

var incidents = []incident{
	{
		name: "orders database timeouts",
		affects: func(o *operation) bool {
			return o.service == "orders-service" && o.query != ""
		},
		failRate: 0.6,
		failure:  failure{"DatabaseTimeout", "pq: canceling statement due to statement timeout", 504},
		failMS:   5000,
		slowdown: 12,
		onset: item{ServiceName: "orders-service", Level: "WARN",
			Message:  "long-running migration is holding a lock on table orders",
			Metadata: map[string]any{"db.migration": "add_orders_status_index", "db.lock_mode": "ShareLock"}},
		symptom: item{ServiceName: "orders-service", Level: "WARN",
			Message:  "database connection pool exhausted",
			Metadata: map[string]any{"db.pool.in_use": 50, "db.pool.max": 50, "db.pool.waiting": 137}},
	},
	{
		name:     "payment provider outage",
		affects:  func(o *operation) bool { return o.name == stripeCall },
		failRate: 0.75,
		failure:  failure{"UpstreamUnavailable", "stripe: 503 Service Unavailable", 502},
		failMS:   900,
		slowdown: 6,
		onset: item{ServiceName: "payments-service", Level: "WARN",
			Message:  "circuit breaker half-open for api.stripe.com",
			Metadata: map[string]any{"peer.service": "stripe", "breaker.state": "half-open"}},
		symptom: item{ServiceName: "payments-service", Level: "WARN",
			Message:  "retry budget exhausted for api.stripe.com",
			Metadata: map[string]any{"peer.service": "stripe", "retry.attempts": 3}},
	},
	{
		name:     "bad inventory deployment",
		affects:  func(o *operation) bool { return o.name == stock.name },
		failRate: 0.4,
		failure:  failure{"TypeError", "Cannot read property 'warehouse_id' of null", 500},
		failMS:   3,
		slowdown: 1,
		onset: item{ServiceName: "inventory-service", Level: "INFO",
			Message:  "deployment finished",
			Metadata: map[string]any{"service.version": "2.14.0", "service.previous_version": "2.13.6"}},
		symptom: item{ServiceName: "inventory-service", Level: "WARN",
			Message:  "health check degraded",
			Metadata: map[string]any{"service.version": "2.14.0", "check": "error_rate"}},
	},
}

// schedule decides when incidents happen, relative to a fixed origin. It has
// no state, so it gives the same answers for backfilled and live traffic.
type schedule struct {
	origin   time.Time
	every    time.Duration
	duration time.Duration
}

// incidentLead is how long after the origin the first incident starts.
const incidentLead = 30 * time.Second

// at returns the incident active at t, or nil, and how long it has lasted.
func (s schedule) at(t time.Time) (*incident, time.Duration) {
	if s.every <= 0 {
		return nil, 0
	}
	since := t.Sub(s.origin) - incidentLead
	cycle := int(math.Floor(float64(since) / float64(s.every)))
	elapsed := since - time.Duration(cycle)*s.every
	if elapsed >= s.duration {
		return nil, 0
	}
	n := len(incidents)
	return &incidents[((cycle%n)+n)%n], elapsed
}

// simulator generates the shop's telemetry.
type simulator struct {
	rng      *rand.Rand
	rps      float64
	schedule schedule
}

const (
	tick            = time.Second
	symptomEvery    = 5 * time.Second
	backgroundError = 0.003
	slowMS          = 1000
)

// step returns what the shop emitted in the tick that ends at end.
func (s *simulator) step(end time.Time) telemetry {
	var out telemetry
	inc, elapsed := s.schedule.at(end)
	if inc != nil {
		if elapsed < tick {
			out.logs = append(out.logs, at(inc.onset, end))
		}
		if elapsed%symptomEvery < tick {
			out.logs = append(out.logs, at(inc.symptom, end))
		}
	}

	// Traffic swings by 40% over twenty minutes, so charts have a shape.
	wave := 1 + 0.4*math.Sin(2*math.Pi*float64(end.Unix()%1200)/1200)
	for range s.poisson(s.rps * wave) {
		s.request(end, inc, &out)
	}
	return out
}

func at(i item, t time.Time) item {
	i.Timestamp = t
	return i
}

// request simulates one customer request that finishes within the last tick.
func (s *simulator) request(end time.Time, inc *incident, out *telemetry) {
	r := request{sim: s, incident: inc, out: out,
		traceID: fmt.Sprintf("%016x%016x", s.rng.Uint64(), s.rng.Uint64()),
		userID:  fmt.Sprintf("user_%d", 1000+s.rng.IntN(9000)),
	}
	firstLog, firstSpan := len(out.logs), len(out.spans)
	root := routes[s.rng.IntN(len(routes))]
	total, _ := r.run(&root, "", 0)

	// Times are offsets from zero until the total duration is known.
	start := end.Add(-time.Duration(s.rng.Float64() * float64(tick))).Add(-total)
	for i := firstLog; i < len(out.logs); i++ {
		out.logs[i].Timestamp = start.Add(out.logs[i].Timestamp.Sub(time.Time{}))
	}
	for i := firstSpan; i < len(out.spans); i++ {
		out.spans[i].Timestamp = start.Add(out.spans[i].Timestamp.Sub(time.Time{}))
	}
}

type request struct {
	sim      *simulator
	incident *incident
	out      *telemetry
	traceID  string
	userID   string
}

// run executes o at the given offset from the start of the request, records its
// span and logs, and returns how long it took.
func (r *request) run(o *operation, parent string, start time.Duration) (time.Duration, *failure) {
	rng := r.sim.rng
	spanID := fmt.Sprintf("%016x", rng.Uint64())
	ms := o.ms * math.Exp(rng.NormFloat64()*0.35) // log-normal, like real latency

	var fail *failure
	if r.incident != nil && r.incident.affects(o) {
		if rng.Float64() < r.incident.failRate {
			fail = &r.incident.failure
			ms = r.incident.failMS * (1 + 0.02*rng.Float64())
		} else {
			ms *= r.incident.slowdown
		}
	} else if len(o.calls) == 0 && rng.Float64() < backgroundError {
		fail = &failure{"ConnectionReset", "read tcp: connection reset by peer", 502}
	}
	rootCause := fail != nil

	if !o.client {
		r.log(o, spanID, start, "DEBUG", "request received", nil, map[string]any{"user.id": r.userID})
		r.log(o, spanID, start, "DEBUG", "cache lookup", nil, map[string]any{
			"cache.key": "session:" + r.userID, "cache.hit": rng.Float64() < 0.8})
	}

	elapsed := milliseconds(ms)
	for i := range o.calls {
		if fail != nil {
			break
		}
		var took time.Duration
		took, fail = r.run(&o.calls[i], spanID, start+elapsed)
		elapsed += took
	}

	r.record(o, spanID, parent, start, elapsed, fail, rootCause)
	return elapsed, fail
}

// record emits the span of a finished operation and the log line about it.
func (r *request) record(o *operation, spanID, parent string, start, elapsed time.Duration, fail *failure, rootCause bool) {
	ms := math.Round(float64(elapsed)/float64(time.Microsecond)) / 1000
	meta := map[string]any{}
	kind := "SERVER"
	if o.client {
		kind = "CLIENT"
	}
	if o.query != "" {
		meta["db.system"] = "postgresql"
		meta["db.statement"] = o.query
	} else {
		status := 200
		if fail != nil {
			status = fail.status
		}
		meta["http.route"] = o.name
		meta["http.status_code"] = status
	}
	if fail != nil {
		meta["error.type"] = fail.errType
	}

	level, message := "INFO", o.name+" completed"
	switch {
	case fail != nil && rootCause:
		level, message = "ERROR", fmt.Sprintf("%s failed: %s", o.name, fail.message)
	case fail != nil:
		level, message = "ERROR", fmt.Sprintf("%s failed: upstream error", o.name)
	case ms > slowMS:
		level, message = "WARN", o.name+" is slow"
	case o.client:
		level = "DEBUG"
	}
	r.log(o, spanID, start+elapsed, level, message, &ms, meta)

	spanLevel := "INFO"
	if fail != nil {
		spanLevel = "ERROR"
	}
	r.out.spans = append(r.out.spans, item{
		Timestamp: time.Time{}.Add(start), ServiceName: o.service, Level: spanLevel, Message: o.name,
		TraceID: r.traceID, SpanID: spanID, ParentSpanID: parent, Kind: kind, DurationMS: &ms, Metadata: meta,
	})
}

func (r *request) log(o *operation, spanID string, offset time.Duration, level, msg string, ms *float64, meta map[string]any) {
	r.out.logs = append(r.out.logs, item{
		Timestamp: time.Time{}.Add(offset), ServiceName: o.service, Level: level, Message: msg,
		TraceID: r.traceID, SpanID: spanID, DurationMS: ms, Metadata: meta,
	})
}

func milliseconds(ms float64) time.Duration { return time.Duration(ms * float64(time.Millisecond)) }

// poisson returns a random count with the given mean. Knuth's method needs
// time proportional to the mean, so large means use the normal approximation.
func (s *simulator) poisson(mean float64) int {
	if mean > 50 {
		return max(0, int(math.Round(mean+math.Sqrt(mean)*s.rng.NormFloat64())))
	}
	limit, n := math.Exp(-mean), 0
	for p := s.rng.Float64(); p > limit; p *= s.rng.Float64() {
		n++
	}
	return n
}
