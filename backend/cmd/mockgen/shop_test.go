package main

import (
	"math/rand/v2"
	"testing"
	"time"
)

var origin = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

func newSimulator() *simulator {
	return &simulator{
		rng:      rand.New(rand.NewPCG(1, 2)),
		rps:      20,
		schedule: schedule{origin: origin, every: 10 * time.Minute, duration: 90 * time.Second},
	}
}

func TestSchedule(t *testing.T) {
	s := newSimulator().schedule
	for _, tt := range []struct {
		offset time.Duration
		want   *incident
	}{
		{29 * time.Second, nil},
		{30 * time.Second, &incidents[0]},
		{119 * time.Second, &incidents[0]},
		{120 * time.Second, nil},
		{10*time.Minute + 30*time.Second, &incidents[1]},
		{-9 * time.Minute, &incidents[2]}, // backfill, 30s into the previous cycle
	} {
		if got, _ := s.at(origin.Add(tt.offset)); got != tt.want {
			t.Errorf("at %s: got %v, want %v", tt.offset, got, tt.want)
		}
	}
	if got, _ := (schedule{origin: origin}).at(origin); got != nil {
		t.Error("incidents happen although they are disabled")
	}
}

func TestStepProducesConsistentTraces(t *testing.T) {
	sim := newSimulator()
	for i := range 300 { // includes an incident
		end := origin.Add(time.Duration(i) * time.Second)
		out := sim.step(end)
		spans := map[string]item{}
		for _, s := range out.spans {
			spans[s.SpanID] = s
		}
		for _, s := range out.spans {
			finish := s.Timestamp.Add(milliseconds(*s.DurationMS))
			if finish.After(end.Add(time.Millisecond)) {
				t.Fatalf("%s ends %s after its tick", s.Message, finish.Sub(end))
			}
			if s.ParentSpanID == "" {
				continue
			}
			parent, ok := spans[s.ParentSpanID]
			if !ok || parent.TraceID != s.TraceID {
				t.Fatalf("%s has no parent in its trace", s.Message)
			}
			if s.Timestamp.Before(parent.Timestamp) {
				t.Fatalf("%s starts before its parent", s.Message)
			}
			if s.Level == "ERROR" && parent.Level != "ERROR" {
				t.Fatalf("the failure of %s did not reach its caller", s.Message)
			}
		}
		for _, l := range out.logs {
			if l.Timestamp.After(end.Add(time.Millisecond)) || l.Timestamp.Before(end.Add(-time.Minute)) {
				t.Fatalf("log %q is at %s, tick ends at %s", l.Message, l.Timestamp, end)
			}
		}
	}
}

func TestEveryIncidentRaisesTheErrorRate(t *testing.T) {
	sim := newSimulator()
	errorRate := func(from time.Time) float64 {
		var requests, errors int
		for i := range 60 {
			for _, s := range sim.step(from.Add(time.Duration(i) * time.Second)).spans {
				if s.ParentSpanID == "" {
					requests++
					if s.Level == "ERROR" {
						errors++
					}
				}
			}
		}
		return float64(errors) / float64(requests)
	}
	for i := range incidents {
		cycle := origin.Add(time.Duration(i) * 10 * time.Minute)
		during, after := errorRate(cycle.Add(35*time.Second)), errorRate(cycle.Add(5*time.Minute))
		if during < 0.10 || after > 0.03 {
			t.Errorf("%s: error rate %.3f during, %.3f after", incidents[i].name, during, after)
		}
	}
}
