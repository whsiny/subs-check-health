package health

import (
	"cmp"
	"math"
	"math/rand"
	"slices"
	"sort"
	"testing"
)

// This file holds a deliberately independent transcription of Bettbox
// 1.20.6's delay pipeline, used as the reference for a differential test.
//
// The transcription follows core/delay_store.go step by step — the same
// compaction, the same "buckets plus a raw tail" layout, the same clamps from
// the packed encodings, the same summarizeDelaySeries re-summarisation — instead
// of reusing the production helpers. The production implementation collapses the
// bucket list to "summarise every retained sample by hour", and this test is what
// proves that shortcut is equivalent to what Bettbox actually computes.
//
// Bit packing itself is not reproduced (there is no need to check the encoding),
// but every clamp that the encoding applies is, because scoring reads the clamped
// values back.

type refRaw struct {
	sec   int64
	delay int
}

type refBucket struct {
	hour   int64
	total  int
	ok     int
	spikes int
	median int
	p90    int
}

func refNewRaw(sec int64, delay int) refRaw {
	return refRaw{
		sec:   min(max(sec, 0), math.MaxUint32),
		delay: min(max(delay, 0), 0x7fff),
	}
}

func refNewBucket(hour, total, ok, spikes, median, p90 int) refBucket {
	hour = min(max(hour, 0), 1<<19-1)
	total = min(max(total, 0), 0x3f)
	ok = min(max(ok, 0), total)
	spikes = min(max(spikes, 0), ok)
	median = min(max(median, 0), 0x1fff)
	p90 = min(max(p90, 0), 0x1fff)
	return refBucket{hour: int64(hour), total: total, ok: ok, spikes: spikes, median: median, p90: p90}
}

func (b refBucket) start() int64 { return refHourStart(b.hour) }

func refHourOf(sec int64) int64 {
	if sec < epoch {
		return -1
	}
	return (sec - epoch) / hourSpan
}

func refHourStart(hour int64) int64 { return epoch + hour*hourSpan }

func refTopCount(ok int) int { return ok - (9*ok+9)/10 + 1 }

func refSpikeLimit(median int) int { return max(median*spikeRatio, median+spikeMargin) }

func refSummarizeHour(hour int64, raws []refRaw) refBucket {
	delays := make([]int, 0, len(raws))
	for _, raw := range raws {
		if raw.delay > 0 {
			delays = append(delays, raw.delay)
		}
	}
	median, p90, spikes := 0, 0, 0
	if n := len(delays); n > 0 {
		slices.Sort(delays)
		median = delays[(n-1)/2]
		p90 = delays[n-refTopCount(n)]
	}
	if len(delays) >= minScoreTests {
		limit := refSpikeLimit(median)
		for _, delay := range delays {
			if delay > limit {
				spikes++
			}
		}
	}
	return refNewBucket(int(hour), len(raws), len(delays), spikes, median, p90)
}

func refSummarizeRaws(raws []refRaw) []refBucket {
	groups := make(map[int64][]refRaw)
	var order []int64
	for _, raw := range raws {
		hour := refHourOf(raw.sec)
		if _, ok := groups[hour]; !ok {
			order = append(order, hour)
		}
		groups[hour] = append(groups[hour], raw)
	}
	buckets := make([]refBucket, 0, len(order))
	for _, hour := range order {
		buckets = append(buckets, refSummarizeHour(hour, groups[hour]))
	}
	return buckets
}

func refAppendRaws(buckets []refBucket, raws []refRaw, samples []refRaw, now int64) []refRaw {
	expire := now - retention
	summarized := int64(-1)
	tests := 0
	for _, bucket := range buckets {
		summarized = max(summarized, bucket.hour)
		if bucket.start()+hourSpan > expire {
			tests += bucket.total
		}
	}
	for _, raw := range raws {
		if raw.sec > expire {
			tests++
		}
	}
	for _, sample := range samples {
		raw := refNewRaw(sample.sec, sample.delay)
		if refHourOf(raw.sec) <= summarized {
			continue
		}
		window := int64(dedupWindow)
		if tests < minScoreTests {
			window = quickWindow
		}
		duplicate := false
		for i := len(raws) - 1; i >= 0; i-- {
			duplicate = raw.sec-raws[i].sec < window
			break
		}
		if !duplicate {
			raws = append(raws, raw)
			tests++
		}
	}
	return raws
}

func refSortRaws(raws []refRaw) {
	slices.SortStableFunc(raws, func(a, b refRaw) int { return cmp.Compare(a.sec, b.sec) })
}

func refSortBuckets(buckets []refBucket) {
	slices.SortStableFunc(buckets, func(a, b refBucket) int { return cmp.Compare(a.hour, b.hour) })
}

func refCompact(buckets []refBucket, raws []refRaw, now int64) ([]refBucket, []refRaw) {
	refSortRaws(raws)
	ready := refHourOf(now - clusterHoldLimit)
	split := sort.Search(len(raws), func(i int) bool { return refHourOf(raws[i].sec) >= ready })
	buckets = append(buckets, refSummarizeRaws(raws[:split])...)
	raws = raws[split:]
	refSortBuckets(buckets)
	expire := now - retention
	buckets = slices.DeleteFunc(buckets, func(bucket refBucket) bool { return bucket.start()+hourSpan <= expire })
	raws = slices.DeleteFunc(raws, func(raw refRaw) bool { return raw.sec <= expire })
	return buckets, raws
}

// refSummarizeSeries mirrors summarizeDelaySeries with UnifiedDelay off.
func refSummarizeSeries(buckets []refBucket, raws []refRaw, now int64) []refBucket {
	expire := now - retention
	series := make([]refBucket, 0, len(buckets))
	for _, bucket := range buckets {
		if bucket.start()+hourSpan > expire {
			series = append(series, bucket)
		}
	}
	matched := make([]refRaw, 0, len(raws))
	for _, raw := range raws {
		if raw.sec > expire {
			matched = append(matched, raw)
		}
	}
	refSortRaws(matched)
	series = append(series, refSummarizeRaws(matched)...)
	refSortBuckets(series)
	return series
}

func refWeightedQuantile(sorted []weightedSample, total, q float64) int {
	acc := 0.0
	for _, item := range sorted {
		acc += item.weight
		if acc >= total*q {
			return item.delay
		}
	}
	return sorted[len(sorted)-1].delay
}

func refShrinkScore(score float64, tests int) int {
	return int(math.Round((score*float64(tests) + shrinkPrior*shrinkTests) / float64(tests+shrinkTests)))
}

func refComputeStats(buckets []refBucket) Stats {
	stats := Stats{Swing: -1, SpikeRate: -1, Score: -1}
	if len(buckets) == 0 {
		return stats
	}
	weights := make([]float64, len(buckets))
	newest := buckets[len(buckets)-1].hour
	active := 0
	for i := len(buckets) - 1; i >= 0; i-- {
		hour := buckets[i].hour
		if i < len(buckets)-1 && hour != buckets[i+1].hour {
			active++
		}
		age := float64(active) + float64(newest-hour-int64(active))*idleAgeRatio
		weights[i] = math.Pow(0.5, age*hourSpan/halfLife)
	}
	points := make([]weightedSample, 0, 2*len(buckets))
	var okWeight, totalWeight float64
	alive := 0
	for i, bucket := range buckets {
		w := weights[i]
		stats.Tests += bucket.total
		alive += bucket.ok
		okWeight += w * float64(bucket.ok)
		totalWeight += w * float64(bucket.total)
		if ok := bucket.ok; ok > 0 {
			top := refTopCount(ok)
			points = append(points,
				weightedSample{delay: bucket.median, weight: w * float64(ok-top)},
				weightedSample{delay: bucket.p90, weight: w * float64(top)},
			)
		}
	}
	stats.Samples = len(buckets)
	if totalWeight > 0 {
		stats.Availability = okWeight / totalWeight
	}
	sort.Slice(points, func(i, j int) bool { return points[i].delay < points[j].delay })
	pointWeight := 0.0
	for _, point := range points {
		pointWeight += point.weight
	}
	if len(points) > 0 {
		stats.Median = refWeightedQuantile(points, pointWeight, 0.5)
	}
	if stats.Tests < minScoreTests {
		return stats
	}
	if len(points) == 0 {
		stats.Score = refShrinkScore(0, stats.Tests)
		return stats
	}
	stats.Swing = refWeightedQuantile(points, pointWeight, 0.9) - stats.Median
	limit := refSpikeLimit(stats.Median)
	var spikeWeight, aliveWeight float64
	for i, bucket := range buckets {
		ok := bucket.ok
		spikes := 0
		switch {
		case bucket.median > limit:
			spikes = ok
		case ok >= 3:
			spikes = bucket.spikes
		case bucket.p90 > limit:
			spikes = 1
		}
		spikeWeight += weights[i] * float64(spikes)
		aliveWeight += weights[i] * float64(ok)
	}
	stats.SpikeRate = spikeWeight / aliveWeight
	median := float64(stats.Median)
	penalty := (clampUnit(float64(stats.Swing)/math.Max(median, swingFloor)) +
		clampUnit(stats.SpikeRate/spikeScale)) * math.Min(1, float64(alive)/confidentTests)
	stats.Score = refShrinkScore(100*math.Pow(stats.Availability, availabilityPower)*(1-penaltyWeight*penalty), stats.Tests)
	return stats
}

// TestScoreMatchesBettboxReference feeds the same synthetic probe streams through
// the production scoring path and through the transcribed Bettbox pipeline and
// requires identical results.
func TestScoreMatchesBettboxReference(t *testing.T) {
	const base = int64(epoch) + 40000*hourSpan

	scoredRounds := 0
	for seed := int64(1); seed <= 40; seed++ {
		rng := rand.New(rand.NewSource(seed))

		var (
			refBuckets []refBucket
			refRaws    []refRaw
			accepted   []Sample
			tests      int
			lastSec    int64
			sec        = base
			now        = base
		)

		batches := 1 + rng.Intn(25)
		for range batches {
			n := 1 + rng.Intn(10)
			batch := make([]Sample, 0, n)
			refBatch := make([]refRaw, 0, n)
			for range n {
				sec += int64(rng.Intn(4))
				delay := 0
				if rng.Intn(100) < 65 {
					delay = 20 + rng.Intn(3000)
				}
				batch = append(batch, Sample{Sec: sec, Delay: delay})
				refBatch = append(refBatch, refNewRaw(sec, delay))
			}
			now = sec + int64(rng.Intn(30))

			refRaws = refAppendRaws(refBuckets, refRaws, refBatch, now)
			refBuckets, refRaws = refCompact(refBuckets, refRaws, now)

			var fresh []Sample
			fresh, tests, lastSec = DedupSamples(tests, lastSec, batch)
			accepted = append(accepted, fresh...)
		}

		want := refComputeStats(refSummarizeSeries(refBuckets, refRaws, now))
		got := ComputeStats(BucketsFromSamples(accepted, now))

		if got != want {
			t.Fatalf("seed %d: scoring diverged from Bettbox reference\n got %+v\nwant %+v\naccepted=%d batches=%d now=%d",
				seed, got, want, len(accepted), batches, now)
		}
		if got.Score >= 0 {
			scoredRounds++
		}
	}
	if scoredRounds == 0 {
		t.Fatal("no scenario produced a usable score; the differential test would be vacuous")
	}
	t.Logf("compared %d streams, %d of them produced a usable score", 40, scoredRounds)
}

// TestCompactNeverSplitsAnHour documents why one bucket per hour is enough: a
// sample can only be folded into a bucket once it is older than clusterHoldLimit,
// which is well beyond every de-duplication window, so the raw tail never needs
// to remember a folded sample.
func TestCompactNeverSplitsAnHour(t *testing.T) {
	const base = int64(epoch) + 50000*hourSpan
	raws := []refRaw{
		refNewRaw(base, 100),
		refNewRaw(base+30, 110),
		refNewRaw(base+60, 0),
	}
	// now is chosen so the samples' hour is already folded.
	now := base + clusterHoldLimit + hourSpan
	buckets, remaining := refCompact(nil, slices.Clone(raws), now)
	if len(remaining) != 0 {
		t.Fatalf("expected every raw to be folded, %d remained", len(remaining))
	}
	if len(buckets) != 1 {
		t.Fatalf("expected exactly one bucket, got %d", len(buckets))
	}
	for _, raw := range raws {
		if now-raw.sec <= dedupWindow {
			t.Fatalf("a folded sample was within the de-duplication window: age=%d", now-raw.sec)
		}
	}
}
