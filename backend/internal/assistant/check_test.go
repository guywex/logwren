package assistant

import (
	"slices"
	"testing"
)

func TestUnsupported(t *testing.T) {
	const (
		evidence = `{"rows":[["api-gateway","1501"],["orders","0.0423"],["2026-12-31 09:25:00","5012.7"],["8fa1e3fbc7ef6136410d9195a3152616",null]]} 2026-12-31 09:32:25`
		queries  = `SELECT 1 WHERE timestamp > now() - INTERVAL 45 MINUTE AND trace_id = 'aaaaaaaaaaaa1111'`
	)
	for _, tc := range []struct {
		answer string
		want   []string
	}{
		{"1. There were 1501 errors, or 1,501, in api-gateway.", nil},
		{"The rate was 4.2% and p95 was 5.0 s (5013 ms).", nil},
		{"It began at 09:25 on 2026-12-31, in the last 45 minutes.", nil},
		{"See trace 8FA1E3FBC7EF6136410D9195A3152616. Version v2.14.1, http2, 3 services.", nil},
		{"The deadbeefcafe decade", nil}, // a word, not an ID
		{"502 in 78% of 1501 errors, 78% again", []string{"502", "78%"}},
		{"A rate of 5%", []string{"5%"}},
		{"See 7a2c8e1f-9b3d-4c5e-8f0a-1d2e3f4a5b6c", []string{"7a2c8e1f-9b3d-4c5e-8f0a-1d2e3f4a5b6c"}},
		{"See aaaaaaaaaaaa1111", []string{"aaaaaaaaaaaa1111"}}, // only the model's query has it
		{"At 23:45 on 2026-12-30", []string{"2026-12-30", "23:45"}},
		{"98 errors, 3200ms, 1,502", []string{"98", "3200", "1,502"}},
	} {
		if got := unsupported(tc.answer, evidence, queries); !slices.Equal(got, tc.want) {
			t.Errorf("%q: got %q, want %q", tc.answer, got, tc.want)
		}
	}
}
