package health

import (
	"testing"

	"github.com/beck-8/subs-check/config"
)

func withRuntimeDefaults(h config.Health) config.Health {
	d := config.HealthDefaults()
	h.SampleIntervalMinutes = d.SampleIntervalMinutes
	h.RoundBudgetSeconds = d.RoundBudgetSeconds
	h.SampleConcurrency = d.SampleConcurrency
	h.ProbeTimeoutMs = d.ProbeTimeoutMs
	h.TestURL = d.TestURL
	h.ProtectionDays = d.ProtectionDays
	h.CooldownDays = d.CooldownDays
	h.HistoryDays = d.HistoryDays
	h.RawRetentionHours = d.RawRetentionHours
	return h
}

func TestNormalizeRepairsInvalidValues(t *testing.T) {
	cases := []struct {
		name string
		in   config.Health
		want config.Health
	}{
		{
			name: "empty filter mode falls back to both",
			in:   config.Health{FilterMode: "", MinScore: 60, MaxLatency: 300},
			want: withRuntimeDefaults(config.Health{FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 300}),
		},
		{
			name: "unknown filter mode falls back to both",
			in:   config.Health{FilterMode: "everything", MinScore: 60, MaxLatency: 300},
			want: withRuntimeDefaults(config.Health{FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 300}),
		},
		{
			name: "known modes are preserved",
			in:   config.Health{FilterMode: config.HealthFilterScore, MinScore: 10, MaxLatency: 5},
			want: withRuntimeDefaults(config.Health{FilterMode: config.HealthFilterScore, MinScore: 10, MaxLatency: 5}),
		},
		{
			name: "min score is clamped",
			in:   config.Health{FilterMode: config.HealthFilterBoth, MinScore: 250, MaxLatency: 300},
			want: withRuntimeDefaults(config.Health{FilterMode: config.HealthFilterBoth, MinScore: 100, MaxLatency: 300}),
		},
		{
			name: "negative min score is clamped",
			in:   config.Health{FilterMode: config.HealthFilterBoth, MinScore: -5, MaxLatency: 300},
			want: withRuntimeDefaults(config.Health{FilterMode: config.HealthFilterBoth, MinScore: 0, MaxLatency: 300}),
		},
		{
			name: "non-positive latency falls back to the default",
			in:   config.Health{FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 0},
			want: withRuntimeDefaults(config.Health{FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 300}),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.in
			Normalize(&got)
			if got != tc.want {
				t.Fatalf("Normalize = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestNormalizeAcceptsNil(t *testing.T) {
	Normalize(nil) // must not panic
}

func TestNormalizeFillsRuntimeDefaults(t *testing.T) {
	h := config.Health{FilterMode: config.HealthFilterBoth, MaxLatency: 300}
	Normalize(&h)
	d := config.HealthDefaults()
	if h.SampleIntervalMinutes != d.SampleIntervalMinutes ||
		h.RoundBudgetSeconds != d.RoundBudgetSeconds ||
		h.SampleConcurrency != d.SampleConcurrency ||
		h.ProbeTimeoutMs != d.ProbeTimeoutMs ||
		h.TestURL != d.TestURL ||
		h.ProtectionDays != d.ProtectionDays ||
		h.CooldownDays != d.CooldownDays ||
		h.HistoryDays != d.HistoryDays ||
		h.RawRetentionHours != d.RawRetentionHours {
		t.Fatalf("runtime defaults not filled: %+v", h)
	}
}

func TestPassesByMode(t *testing.T) {
	cases := []struct {
		name  string
		mode  string
		stats Stats
		min   int
		max   int
		want  bool
	}{
		{"score passes at the boundary", config.HealthFilterScore, Stats{Score: 60, Median: 500}, 60, 300, true},
		{"score fails below", config.HealthFilterScore, Stats{Score: 59, Median: 100}, 60, 300, false},
		{"score ignores latency", config.HealthFilterScore, Stats{Score: 90, Median: 9999}, 60, 300, true},
		{"latency passes at the boundary", config.HealthFilterLatency, Stats{Score: 10, Median: 300}, 60, 300, true},
		{"latency fails above", config.HealthFilterLatency, Stats{Score: 90, Median: 301}, 60, 300, false},
		{"latency rejects median zero", config.HealthFilterLatency, Stats{Score: 90, Median: 0}, 60, 300, false},
		{"both requires both", config.HealthFilterBoth, Stats{Score: 90, Median: 100}, 60, 300, true},
		{"both fails on score", config.HealthFilterBoth, Stats{Score: 10, Median: 100}, 60, 300, false},
		{"both fails on latency", config.HealthFilterBoth, Stats{Score: 90, Median: 400}, 60, 300, false},
		{"invalid score never passes a score filter", config.HealthFilterBoth, Stats{Score: -1, Median: 100}, 0, 300, false},
		{"invalid score never passes a bare score filter", config.HealthFilterScore, Stats{Score: -1, Median: 100}, 0, 300, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			health := config.Health{FilterMode: tc.mode, MinScore: tc.min, MaxLatency: tc.max}
			if got := Passes(tc.stats, health); got != tc.want {
				t.Fatalf("Passes(%+v, %s) = %v, want %v", tc.stats, tc.mode, got, tc.want)
			}
		})
	}
}

func TestPassesCostMode(t *testing.T) {
	// Cost = (Median + 100) / (Score/100)^2.
	// Stats{80,100} -> (200)/(0.64) = 312.5.
	stats := Stats{Score: 80, Median: 100, Tests: 10}
	cases := []struct {
		name   string
		health config.Health
		stats  Stats
		want   bool
	}{
		{"cost below limit passes", config.Health{FilterMode: config.HealthFilterCost, MaxCost: 400}, stats, true},
		{"cost above limit fails", config.Health{FilterMode: config.HealthFilterCost, MaxCost: 300}, stats, false},
		{"max_cost zero means no upper bound", config.Health{FilterMode: config.HealthFilterCost, MaxCost: 0}, stats, true},
		{"invalid score yields infinite cost", config.Health{FilterMode: config.HealthFilterCost, MaxCost: 400}, Stats{Score: -1, Median: 100, Tests: 10}, false},
		{"min_tests gates cost mode", config.Health{FilterMode: config.HealthFilterCost, MaxCost: 400, MinTests: 21}, Stats{Score: 80, Median: 100, Tests: 10}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Passes(tc.stats, tc.health); got != tc.want {
				t.Fatalf("Passes = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMinTestsInsufficientIsExcludedNotDeleted(t *testing.T) {
	health := config.Health{FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 300, MinTests: 21}
	stats := Stats{Score: 90, Median: 100, Tests: 5}
	if got := Evaluate(stats, false, health); got != DecisionExcluded {
		t.Fatalf("Evaluate = %v, want DecisionExcluded (not enough tests)", got)
	}
	if Passes(stats, health) {
		t.Fatal("Passes must be false below min_tests")
	}
	above := Stats{Score: 90, Median: 100, Tests: 21}
	if got := Evaluate(above, false, health); got != DecisionKeep {
		t.Fatalf("Evaluate above min_tests = %v, want DecisionKeep", got)
	}
}

func TestEvaluateLifecycle(t *testing.T) {
	health := config.Health{FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 300}
	healthy := Stats{Score: 80, Median: 120}

	cases := []struct {
		name      string
		stats     Stats
		protected bool
		want      Decision
	}{
		{"protected node is never deleted", Stats{Score: -1, Median: 0}, true, DecisionExcluded},
		{"protected healthy node is still held back", healthy, true, DecisionExcluded},
		{"healthy node enters the formal check", healthy, false, DecisionKeep},
		{"invalid score is only excluded past protection", Stats{Score: -1, Median: 100}, false, DecisionExcluded},
		{"no samples at all is only excluded", Stats{Score: -1, Median: 0}, false, DecisionExcluded},
		{"median zero is deleted past protection", Stats{Score: 23, Median: 0}, false, DecisionDelete},
		{"score zero is deleted past protection", Stats{Score: 0, Median: 100}, false, DecisionDelete},
		{"low score is deleted past protection", Stats{Score: 40, Median: 100}, false, DecisionDelete},
		{"high latency is deleted past protection", Stats{Score: 90, Median: 900}, false, DecisionDelete},
		{"below threshold but protected is kept", Stats{Score: 40, Median: 900}, true, DecisionExcluded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Evaluate(tc.stats, tc.protected, health); got != tc.want {
				t.Fatalf("Evaluate = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestReasonExplainsDeletions(t *testing.T) {
	health := config.Health{FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 300}
	cases := []struct {
		stats Stats
		want  string
	}{
		{Stats{Score: 23, Median: 0}, "Median=0(无成功样本)"},
		{Stats{Score: 0, Median: 100}, "Score=0"},
		{Stats{Score: 40, Median: 100}, "Score=40<min_score=60"},
		{Stats{Score: 90, Median: 900}, "Median=900ms>max_latency=300ms"},
		{Stats{Score: 40, Median: 900}, "Score=40<min_score=60 且 Median=900ms>max_latency=300ms"},
	}
	for _, tc := range cases {
		got := Reason(tc.stats, health)
		if got != tc.want {
			t.Fatalf("Reason(%+v) = %q, want %q", tc.stats, got, tc.want)
		}
		if got == "" {
			t.Fatal("a deletion reason must never be empty")
		}
	}
	if Reason(Stats{Score: 80, Median: 100}, health) != "" {
		t.Fatal("a healthy node has no deletion reason")
	}
	// An invalid score is not a deletion cause (plan §10.4/§13.12).
	if reason := Reason(Stats{Score: -1, Median: 100}, health); reason != "" {
		t.Fatalf("Score=-1 must not produce a deletion reason, got %q", reason)
	}
	// A score-only filter must not report a latency problem it does not evaluate.
	scoreOnly := config.Health{FilterMode: config.HealthFilterScore, MinScore: 60, MaxLatency: 300}
	if reason := Reason(Stats{Score: 90, Median: 900}, scoreOnly); reason != "" {
		t.Fatalf("a score-only filter must not report a latency reason, got %q", reason)
	}
	// A latency-only filter must not report a score problem it does not evaluate.
	latencyOnly := config.Health{FilterMode: config.HealthFilterLatency, MinScore: 60, MaxLatency: 300}
	if reason := Reason(Stats{Score: 10, Median: 100}, latencyOnly); reason != "" {
		t.Fatalf("a latency-only filter must not report a score reason, got %q", reason)
	}
}
