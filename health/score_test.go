package health

import (
	"math"
	"testing"
)

// TestComputeStatsConcrete reproduces one bucket by hand.
//
// Bucket: three successful 100ms probes in a single hour.
//
//	topCount(3) = 3 - 36/10 + 1 = 1
//	median = 100, p90 = 100, spikes = 0 (limit is max(200, 200))
//	Availability = 1, Median = 100, Swing = 0, SpikeRate = 0, Penalty = 0
//	Score = round((100*3 + 60*3) / 6) = 80
//	Cost  = (100 + 100) / (0.8^2) = 312.5
func TestComputeStatsConcrete(t *testing.T) {
	hour := int64(1000)
	buckets := []HourBucket{{Hour: hour, Total: 3, OK: 3, Spikes: 0, Median: 100, P90: 100}}

	got := ComputeStats(buckets)
	want := Stats{Samples: 1, Tests: 3, Availability: 1, Median: 100, Swing: 0, SpikeRate: 0, Score: 80}
	if got != want {
		t.Fatalf("ComputeStats mismatch\n got %+v\nwant %+v", got, want)
	}
	if cost := Cost(got); math.Abs(cost-312.5) > 1e-9 {
		t.Fatalf("Cost = %v, want 312.5", cost)
	}
}

// TestPenaltyIsNotClampedAsAWhole pins the plan's §10.2 requirement: the swing and
// spike terms are clamped individually and then added, so Penalty reaches 2.
//
// Five 50ms and five 1000ms probes in one hour give
//
//	Median 50, p90 1000, topCount(10) = 2, Swing = 950, SpikeRate = 5/10 = 0.5
//	Penalty = clamp(950/150) + clamp(0.5/0.2) = 1 + 1 = 2
//	Raw     = 100 * 1^2 * (1 - 0.2*2) = 60
//	Score   = round((60*10 + 180) / 13) = 60
//
// The bucket has 20 successful tests, so Bettbox 1.20.6's confidence factor is
// 1 and the two clamped terms still add up to 2, not are clamped as a whole.
func TestPenaltyIsNotClampedAsAWhole(t *testing.T) {
	hour := int64(2000)
	buckets := []HourBucket{{Hour: hour, Total: 20, OK: 20, Spikes: 10, Median: 50, P90: 1000}}

	got := ComputeStats(buckets)
	if got.Swing != 950 {
		t.Fatalf("Swing = %d, want 950", got.Swing)
	}
	if math.Abs(got.SpikeRate-0.5) > 1e-9 {
		t.Fatalf("SpikeRate = %v, want 0.5", got.SpikeRate)
	}
	if got.Score != 60 {
		t.Fatalf("Score = %d, want 60 (75 would mean Penalty was clamped to 1)", got.Score)
	}
}

// TestComputeStatsInsufficientTests checks the "no opinion yet" state: below three
// tests the node has Score -1, which must never be read as 0.
func TestComputeStatsInsufficientTests(t *testing.T) {
	hour := int64(3000)
	buckets := []HourBucket{{Hour: hour, Total: 2, OK: 2, Median: 50, P90: 50}}

	got := ComputeStats(buckets)
	if got.Score != -1 {
		t.Fatalf("Score = %d, want -1", got.Score)
	}
	if got.Valid() {
		t.Fatal("Valid() must be false for Score -1")
	}
	if got.Swing != -1 || got.SpikeRate != -1 {
		t.Fatalf("Swing/SpikeRate must stay -1, got %d/%v", got.Swing, got.SpikeRate)
	}
	if got.Median != 50 {
		t.Fatalf("Median = %d, want 50", got.Median)
	}
}

// TestComputeStatsAllFailures documents that an all-failure node is not Score 0:
// with no successful sample the score is shrinkScore(0, tests), and Median is 0.
// The Median==0 lifecycle rule is what removes this node, not Score==0.
func TestComputeStatsAllFailures(t *testing.T) {
	hour := int64(4000)
	buckets := []HourBucket{{Hour: hour, Total: 10, OK: 0, Median: 0, P90: 0}}

	got := ComputeStats(buckets)
	if got.Median != 0 {
		t.Fatalf("Median = %d, want 0", got.Median)
	}
	if got.Score != 14 {
		t.Fatalf("Score = %d, want 14 = round(180/13)", got.Score)
	}
	if got.Availability != 0 {
		t.Fatalf("Availability = %v, want 0", got.Availability)
	}
}

// TestComputeStatsEmpty checks the completely empty history.
func TestComputeStatsEmpty(t *testing.T) {
	got := ComputeStats(nil)
	want := Stats{Swing: -1, SpikeRate: -1, Score: -1}
	if got != want {
		t.Fatalf("ComputeStats(nil) = %+v, want %+v", got, want)
	}
}

// TestCostGuards checks that a node without a usable score or without a successful
// sample can never win a cost ordering.
func TestCostGuards(t *testing.T) {
	if cost := Cost(Stats{Score: -1, Median: 100}); !math.IsInf(cost, 1) {
		t.Fatalf("Cost for Score -1 = %v, want +Inf", cost)
	}
	if cost := Cost(Stats{Score: 0, Median: 100}); !math.IsInf(cost, 1) {
		t.Fatalf("Cost for Score 0 = %v, want +Inf", cost)
	}
	if cost := Cost(Stats{Score: 80, Median: 0}); !math.IsInf(cost, 1) {
		t.Fatalf("Cost for Median 0 = %v, want +Inf", cost)
	}
	if cost := Cost(Stats{Score: 80, Median: 100, First: 700}); math.Abs(cost-468.75) > 1e-9 {
		t.Fatalf("Cost should use the first-delay tolerance, got %v want 468.75", cost)
	}
}

func TestComputeStatsWithFirst(t *testing.T) {
	hour := int64(7000)
	unified := []HourBucket{{Hour: hour, Total: 3, OK: 3, Median: 100, P90: 100, Min: 100, Max: 100}}
	first := []HourBucket{{Hour: hour, Total: 3, OK: 3, Median: 400, P90: 400, Min: 400, Max: 400}}
	stats := ComputeStatsWithFirst(unified, first)
	if stats.First != 400 {
		t.Fatalf("First = %d, want 400", stats.First)
	}
	if stats.Median != 100 || stats.Score != 80 {
		t.Fatalf("unified stats changed unexpectedly: %+v", stats)
	}
	few := []HourBucket{{Hour: hour, Total: 2, OK: 2, Median: 400, P90: 400}}
	if stats := ComputeStatsWithFirst(unified, few); stats.First != 0 {
		t.Fatalf("First with too few first-delay tests = %d, want 0", stats.First)
	}
}

// TestTimeDecay checks the half-life weighting: an older hour contributes less
// than a fresh one.
//
// The 1.20.6 weight counts active hours and gives idle hours 10% weight, so the
// expected availability of "one fresh success plus one old failure" is
// 1/(1+w) with w computed the same way here.
func TestTimeDecay(t *testing.T) {
	hour := int64(5000)
	oldHour := hour - halfLife/hourSpan

	fresh := ComputeStats([]HourBucket{{Hour: hour, Total: 3, OK: 3, Median: 100, P90: 100}})
	if fresh.Availability != 1 {
		t.Fatalf("a bucket at now should weigh fully, availability = %v", fresh.Availability)
	}

	age := 1 + float64(hour-oldHour-1)*idleAgeRatio
	w := math.Pow(0.5, age*hourSpan/halfLife)
	if w >= 1 {
		t.Fatalf("the old bucket must weigh less than the fresh one, w = %v", w)
	}

	mixed := ComputeStats([]HourBucket{
		{Hour: oldHour, Total: 3, OK: 0, Median: 0, P90: 0},
		{Hour: hour, Total: 3, OK: 3, Median: 100, P90: 100},
	})
	want := 1 / (1 + w)
	if math.Abs(mixed.Availability-want) > 1e-12 {
		t.Fatalf("Availability = %v, want %v (w = %v)", mixed.Availability, want, w)
	}
}

// TestDedupWindows checks the 5s / 60s switch.
func TestDedupWindows(t *testing.T) {
	// Below three tests the quick window applies.
	accepted, tests, last := DedupSamples(0, 0, []Sample{{Sec: 1000, Delay: 50}, {Sec: 1003, Delay: 50}})
	if len(accepted) != 1 || tests != 1 || last != 1000 {
		t.Fatalf("quick window: accepted=%d tests=%d last=%d, want 1/1/1000", len(accepted), tests, last)
	}
	// At exactly the window boundary the sample is kept.
	accepted, tests, _ = DedupSamples(0, 0, []Sample{{Sec: 1000, Delay: 50}, {Sec: 1005, Delay: 50}})
	if len(accepted) != 2 || tests != 2 {
		t.Fatalf("quick window boundary: accepted=%d tests=%d, want 2/2", len(accepted), tests)
	}
	// From three tests on, the wide window applies.
	accepted, _, _ = DedupSamples(3, 1000, []Sample{{Sec: 1030, Delay: 50}})
	if len(accepted) != 0 {
		t.Fatalf("wide window should drop a 30s repeat, accepted=%d", len(accepted))
	}
	accepted, _, _ = DedupSamples(3, 1000, []Sample{{Sec: 1060, Delay: 50}})
	if len(accepted) != 1 {
		t.Fatalf("wide window boundary should keep the sample, accepted=%d", len(accepted))
	}
}

// TestFilterOutages covers the outage-cluster protection.
func TestFilterOutages(t *testing.T) {
	cluster := func(count int, delay int, within int64) []PendingSample {
		samples := make([]PendingSample, 0, count)
		for i := range count {
			samples = append(samples, PendingSample{
				Fingerprint: string(rune('a' + i)),
				Sec:         1000 + int64(i)*within,
				Delay:       delay,
			})
		}
		return samples
	}

	// Five distinct nodes failing together within 10s is one outage: dropped.
	if got := FilterOutages(cluster(5, 0, 2)); len(got) != 0 {
		t.Fatalf("5-node outage should be dropped entirely, got %d samples", len(got))
	}
	// Four nodes is below the threshold: kept.
	if got := FilterOutages(cluster(4, 0, 2)); len(got) != 4 {
		t.Fatalf("4-node cluster should be kept, got %d samples", len(got))
	}
	// Five failed samples from only four distinct nodes is not an outage.
	repeated := []PendingSample{
		{Fingerprint: "a", Sec: 1000, Delay: 0},
		{Fingerprint: "a", Sec: 1001, Delay: 0},
		{Fingerprint: "b", Sec: 1002, Delay: 0},
		{Fingerprint: "c", Sec: 1003, Delay: 0},
		{Fingerprint: "d", Sec: 1004, Delay: 0},
	}
	if got := FilterOutages(repeated); len(got) != 5 {
		t.Fatalf("4 distinct nodes should be kept, got %d samples", len(got))
	}
	// One success in the cluster proves the nodes are reachable: kept.
	mixed := cluster(5, 0, 2)
	mixed[2].Delay = 120
	if got := FilterOutages(mixed); len(got) != 5 {
		t.Fatalf("a cluster containing a success should be kept, got %d samples", len(got))
	}
	// A gap wider than clusterGap splits the batch into separate clusters.
	split := cluster(5, 0, 2)
	split = append(split,
		PendingSample{Fingerprint: "f", Sec: 2000, Delay: 0},
		PendingSample{Fingerprint: "g", Sec: 2001, Delay: 0},
	)
	if got := FilterOutages(split); len(got) != 2 {
		t.Fatalf("only the 2-sample tail cluster should survive, got %d samples", len(got))
	}
}

// TestSummarizeHourMatchesBettboxMedian checks the lower-median and top-decile
// indexing against the reference helpers.
func TestSummarizeHourMatchesBettboxMedian(t *testing.T) {
	hour := int64(6000)
	samples := []Sample{
		{Sec: hourStart(hour), Delay: 100},
		{Sec: hourStart(hour) + 1, Delay: 200},
		{Sec: hourStart(hour) + 2, Delay: 300},
		{Sec: hourStart(hour) + 3, Delay: 0},
	}
	got := summarizeHour(hour, samples)
	raws := []refRaw{
		refNewRaw(hourStart(hour), 100),
		refNewRaw(hourStart(hour)+1, 200),
		refNewRaw(hourStart(hour)+2, 300),
		refNewRaw(hourStart(hour)+3, 0),
	}
	ref := refSummarizeHour(hour, raws)
	if got.Hour != ref.hour || got.Total != ref.total || got.OK != ref.ok ||
		got.Spikes != ref.spikes || got.Median != ref.median || got.P90 != ref.p90 {
		t.Fatalf("summarizeHour mismatch\n got %+v\nref %+v", got, ref)
	}
}

// TestFixedParametersAreFrozen guards the parameter list the plan froze.
func TestFixedParametersAreFrozen(t *testing.T) {
	params := FixedParameters()
	if len(params) != 23 {
		t.Fatalf("expected 23 fixed parameters, got %d", len(params))
	}
	seen := make(map[string]bool, len(params))
	for _, param := range params {
		if param.Name == "" || param.Value == "" {
			t.Fatalf("empty parameter entry: %+v", param)
		}
		if seen[param.Name] {
			t.Fatalf("duplicate parameter %q", param.Name)
		}
		seen[param.Name] = true
	}
}
