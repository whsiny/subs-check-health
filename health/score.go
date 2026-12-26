package health

import (
	"cmp"
	"math"
	"slices"
	"sort"
)

// This file is a faithful port of the delay-scoring algorithm in
// Bettbox 1.20.6 (core/delay_store.go):
//
//	https://github.com/appshubcc/Bettbox
//
// Bettbox is distributed under the GNU General Public License v3.0, the same
// licence as subs-check, so the port is licence-compatible. See
// THIRD_PARTY_NOTICES.md at the repository root for the full attribution.
//
// Every constant, clamp and formula below is copied deliberately. History
// retention is configurable through history_days; the scoring/ranking
// parameters remain compile-time constants.
//
// The only structural difference is the storage layer. Bettbox keeps a packed
// run of "hourly buckets" plus a tail of not-yet-summarised "raw" samples in
// bbolt; subs-check keeps the de-duplicated raw samples in SQLite for 7 days and
// derives the hourly buckets on demand. Because Bettbox's compaction only folds
// hours older than clusterHoldLimit into buckets, summarising all retained
// samples by hour yields the same bucket list that Bettbox hands to its scoring
// function. See score_test.go for the differential test that checks this
// equivalence against the original code path.
//
// Bettbox carries a per-sample "unified" flag so UnifiedDelay samples are scored
// separately. Our sampler now runs with unified-delay enabled (to match Bettbox's
// default), so the flag is always true and has been dropped; that is the only
// representational change.

// Fixed algorithm parameters, ported verbatim from Bettbox's delay_store.go.
const (
	// hourSpan is delayHourSpan: the summarisation bucket is one hour wide.
	hourSpan = 60 * 60
	// epoch is delayEpoch (2025-01-01T00:00:00Z): hour numbers count from here.
	epoch = 1735689600
	// retention is delayRetention: samples older than 7 days are dropped.
	retention = 7 * 24 * hourSpan
	// halfLife is delayHalfLife: the time-decay half life used when weighting
	// hourly buckets.
	halfLife = 12 * hourSpan

	// dedupWindow is delayDedupWindow: once a node has minScoreTests tests, a
	// repeat within 60s is discarded.
	dedupWindow = 60
	// quickWindow is delayQuickWindow: while a node has fewer tests the window
	// is tighter (5s) so a first score is reached quickly.
	quickWindow = 5

	// clusterGap / outageMinNodes / clusterHoldLimit implement Bettbox's
	// outage-cluster protection (delayClusterGap, delayOutageMinNodes,
	// delayClusterHoldLimit).
	clusterGap       = 10
	outageMinNodes   = 5
	clusterHoldLimit = 120

	// minScoreTests mirrors delayMinScoreTests: below this many tests a node has
	// no score at all (Score -1).
	minScoreTests = 3
	// shrinkTests / shrinkPrior mirror delayShrinkTests / delayShrinkPrior.
	// They produce the "(Tests + 3)" denominator and the "180" numerator of the
	// Score formula in the plan.
	shrinkTests = 3
	shrinkPrior = 60

	// spikeRatio / spikeMargin mirror delaySpikeRatio / delaySpikeMargin.
	spikeRatio  = 2
	spikeMargin = 100
	// swingFloor mirrors delaySwingFloor.
	swingFloor = 150
	// spikeScale mirrors delaySpikeScale.
	spikeScale = 0.2
	// rankOffset mirrors delayRankOffset.
	rankOffset = 100
	// penaltyWeight mirrors delayPenaltyWeight.
	penaltyWeight = 0.2
	// availabilityPower mirrors delayAvailabilityPower.
	availabilityPower = 2
	// idleAgeRatio mirrors delayIdleAgeRatio: idle hours count as 10% of an
	// active hour when computing the age of a bucket.
	idleAgeRatio = 0.1
	// confidentTests mirrors delayConfidentTests: below this many successful
	// tests, the swing/spike penalty is scaled down by alive/confidentTests.
	confidentTests = 20
	// firstAllowance and firstRatio mirror delayFirstAllowance/delayFirstRatio.
	// The first-connection latency tolerance is (First - allowance) / ratio.
	firstAllowance = 100
	firstRatio     = 3

	// Clamps copied from Bettbox's packed bucket encoding (newDelayBucket).
	// They are part of the observed algorithm because scoring reads values back
	// through that encoding.
	maxBucketHour = 1<<19 - 1
	maxBucketTest = 0x3f
	maxBucketMs   = 0x1fff
)

// Sample is one raw health probe result for a node.
//
// Delay is the mihomo URLTest delay in milliseconds. A failed probe is stored
// as delay 0; it still counts as a test, but not as a successful one. The
// distinction between "tested and failed" (0) and "never tested" (no sample) is
// what keeps Availability meaningful.
type Sample struct {
	// Sec is the Unix timestamp at which the probe finished.
	Sec int64
	// Delay is the measured delay in ms, 0 when the probe failed.
	Delay int
}

// HourBucket is one summarised hour of a single node's samples. It mirrors
// Bettbox's delayBucket.
type HourBucket struct {
	// Hour is the hour index since epoch.
	Hour int64
	// Total is the number of probes in the hour (including failures).
	Total int
	// OK is the number of probes that returned a delay.
	OK int
	// Spikes is the number of successful probes above the spike limit.
	Spikes int
	// Median and P90 summarise the successful probes of the hour.
	Median int
	P90    int
	// Min and Max are the smallest/largest successful probe delays in the hour.
	Min int
	Max int
}

// Stats is the health summary of one node. It mirrors Bettbox's delayStats.
//
// Score == -1 means "not enough usable tests to judge" and must never be read as
// 0: the two drive different lifecycle decisions.
type Stats struct {
	Samples      int     `json:"samples"`
	Tests        int     `json:"tests"`
	Availability float64 `json:"availability"`
	Median       int     `json:"median"`
	Swing        int     `json:"swing"`
	SpikeRate    float64 `json:"spike_rate"`
	Score        int     `json:"score"`
	// First is the median of the non-unified first-connection samples, used by
	// the 1.20.6 Cost/ranking tolerance.
	First int `json:"-"`
}

// Valid reports whether the stats carry a usable score.
func (s Stats) Valid() bool { return s.Score >= 0 }

// hourOf mirrors Bettbox's delayHourOf.
func hourOf(sec int64) int64 {
	if sec < epoch {
		return -1
	}
	return (sec - epoch) / hourSpan
}

// hourStart mirrors Bettbox's delayHourStart.
func hourStart(hour int64) int64 { return epoch + hour*hourSpan }

// topCount mirrors Bettbox's delayTopCount: how many samples of a bucket count
// as belonging to the top decile.
func topCount(ok int) int { return ok - (9*ok+9)/10 + 1 }

// spikeLimit mirrors Bettbox's delaySpikeLimit.
func spikeLimit(median int) int { return max(median*spikeRatio, median+spikeMargin) }

func clampInt(value, low, high int) int {
	return min(max(value, low), high)
}

func clampInt64(value, low, high int64) int64 {
	return min(max(value, low), high)
}

// summarizeHour mirrors Bettbox's summarizeDelayHour, including the clamps
// applied by newDelayBucket.
func summarizeHour(hour int64, samples []Sample) HourBucket {
	delays := make([]int, 0, len(samples))
	for _, sample := range samples {
		if sample.Delay > 0 {
			delays = append(delays, sample.Delay)
		}
	}
	median, p90, spikes := 0, 0, 0
	minDelay, maxDelay := 0, 0
	if n := len(delays); n > 0 {
		slices.Sort(delays)
		// Bettbox takes the lower median of the ascending run.
		median = delays[(n-1)/2]
		p90 = delays[n-topCount(n)]
		minDelay = delays[0]
		maxDelay = delays[n-1]
	}
	if len(delays) >= minScoreTests {
		limit := spikeLimit(median)
		for _, delay := range delays {
			if delay > limit {
				spikes++
			}
		}
	}
	total := clampInt(len(samples), 0, maxBucketTest)
	ok := clampInt(len(delays), 0, total)
	return HourBucket{
		Hour:   clampInt64(hour, 0, maxBucketHour),
		Total:  total,
		OK:     ok,
		Spikes: clampInt(spikes, 0, ok),
		Median: clampInt(median, 0, maxBucketMs),
		P90:    clampInt(p90, 0, maxBucketMs),
		Min:    clampInt(minDelay, 0, maxBucketMs),
		Max:    clampInt(maxDelay, 0, maxBucketMs),
	}
}

// summarizeSamples mirrors Bettbox's summarizeDelayRaws: group by hour,
// preserving first-seen hour order (the caller sorts afterwards).
func summarizeSamples(samples []Sample) []HourBucket {
	groups := make(map[int64][]Sample)
	order := make([]int64, 0, len(samples))
	for _, sample := range samples {
		hour := hourOf(sample.Sec)
		if _, ok := groups[hour]; !ok {
			order = append(order, hour)
		}
		groups[hour] = append(groups[hour], sample)
	}
	buckets := make([]HourBucket, 0, len(order))
	for _, hour := range order {
		buckets = append(buckets, summarizeHour(hour, groups[hour]))
	}
	return buckets
}

// sortBuckets mirrors Bettbox's sortDelayBuckets (the unified tie-break is gone
// because the flag is always true).
func sortBuckets(buckets []HourBucket) {
	slices.SortStableFunc(buckets, func(a, b HourBucket) int {
		return cmp.Compare(a.Hour, b.Hour)
	})
}

// DedupSamples applies Bettbox's appendDelayRaws window logic to one batch.
//
// tests is the node's running number of retained tests and lastSec the timestamp
// of its most recently accepted sample (0 when it has none); both are returned
// updated. Only those two values are needed because Bettbox compares a candidate
// against the most recent accepted sample only: its backward scan breaks on the
// first entry of the same class, and UnifiedDelay is fixed on, so there is a
// single class.
//
// The caller must pass samples in non-decreasing time order, as Bettbox's
// recordDelaySample does (it stamps the time under a global lock).
func DedupSamples(tests int, lastSec int64, incoming []Sample) (accepted []Sample, newTests int, newLastSec int64) {
	accepted = make([]Sample, 0, len(incoming))
	for _, sample := range incoming {
		window := int64(dedupWindow)
		if tests < minScoreTests {
			window = quickWindow
		}
		if lastSec != 0 && sample.Sec-lastSec < window {
			continue
		}
		accepted = append(accepted, sample)
		tests++
		lastSec = sample.Sec
	}
	return accepted, tests, lastSec
}

// appendSamples is the slice-based form of DedupSamples, kept for the
// differential test against Bettbox's appendDelayRaws.
//
// existing must be ordered by Sec and contain every previously accepted sample
// within the retention window; incoming is the new batch in arrival order.
func appendSamples(existing, incoming []Sample, now int64) []Sample {
	expire := now - retention
	tests := 0
	for _, sample := range existing {
		if sample.Sec > expire {
			tests++
		}
	}
	lastSec := int64(0)
	if n := len(existing); n > 0 {
		lastSec = existing[n-1].Sec
	}
	accepted, _, _ := DedupSamples(tests, lastSec, incoming)
	return append(existing, accepted...)
}

// BucketsFromSamples turns a node's retained, already de-duplicated samples into
// the hourly bucket list that ComputeStats scores. Samples at or before the
// retention cut-off are ignored, mirroring Bettbox's expiry filter.
func BucketsFromSamples(samples []Sample, now int64) []HourBucket {
	expire := now - retention
	retained := make([]Sample, 0, len(samples))
	for _, sample := range samples {
		if sample.Sec > expire {
			retained = append(retained, sample)
		}
	}
	buckets := summarizeSamples(retained)
	sortBuckets(buckets)
	return buckets
}

// ComputeNodeStats is the entry point used by the rest of the module: it derives
// the final Stats of a node from its stored samples.
func ComputeNodeStats(samples []Sample, now int64) Stats {
	return ComputeStats(BucketsFromSamples(samples, now))
}

type weightedSample struct {
	delay  int
	weight float64
}

// weightedQuantile mirrors Bettbox's weightedQuantile. sorted must be ascending
// by delay and total the sum of all weights.
func weightedQuantile(sorted []weightedSample, total, q float64) int {
	acc := 0.0
	for _, item := range sorted {
		acc += item.weight
		if acc >= total*q {
			return item.delay
		}
	}
	return sorted[len(sorted)-1].delay
}

func clampUnit(value float64) float64 { return math.Max(0, math.Min(1, value)) }

// ComputeStats mirrors Bettbox 1.20.6's computeDelayStats.
//
// The weight of a bucket is based on the number of active hourly buckets
// between it and the newest bucket; idle hours contribute only 10% of an
// active hour. The swing/spike penalty is also scaled down while the node has
// fewer than confidentTests successful samples.
func ComputeStats(buckets []HourBucket) Stats {
	stats := Stats{Swing: -1, SpikeRate: -1, Score: -1}
	if len(buckets) == 0 {
		return stats
	}
	weights := make([]float64, len(buckets))
	newest := buckets[len(buckets)-1].Hour
	active := 0
	for i := len(buckets) - 1; i >= 0; i-- {
		hour := buckets[i].Hour
		if i < len(buckets)-1 && hour != buckets[i+1].Hour {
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
		stats.Tests += bucket.Total
		alive += bucket.OK
		okWeight += w * float64(bucket.OK)
		totalWeight += w * float64(bucket.Total)
		if ok := bucket.OK; ok > 0 {
			top := topCount(ok)
			points = append(points,
				weightedSample{delay: bucket.Median, weight: w * float64(ok-top)},
				weightedSample{delay: bucket.P90, weight: w * float64(top)},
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
		stats.Median = weightedQuantile(points, pointWeight, 0.5)
	}
	if stats.Tests < minScoreTests {
		return stats
	}
	if len(points) == 0 {
		stats.Score = shrinkScore(0, stats.Tests)
		return stats
	}
	stats.Swing = weightedQuantile(points, pointWeight, 0.9) - stats.Median
	limit := spikeLimit(stats.Median)
	var spikeWeight, aliveWeight float64
	for i, bucket := range buckets {
		ok := bucket.OK
		spikes := 0
		switch {
		case bucket.Median > limit:
			spikes = ok
		case ok >= minScoreTests:
			spikes = bucket.Spikes
		case bucket.P90 > limit:
			spikes = 1
		}
		spikeWeight += weights[i] * float64(spikes)
		aliveWeight += weights[i] * float64(ok)
	}
	stats.SpikeRate = spikeWeight / aliveWeight
	median := float64(stats.Median)
	penalty := (clampUnit(float64(stats.Swing)/math.Max(median, swingFloor)) +
		clampUnit(stats.SpikeRate/spikeScale)) * math.Min(1, float64(alive)/confidentTests)
	stats.Score = shrinkScore(
		100*math.Pow(stats.Availability, availabilityPower)*(1-penaltyWeight*penalty),
		stats.Tests,
	)
	return stats
}

// ComputeStatsWithFirst mirrors Bettbox 1.20.6's seriesDelayStats: scoring uses
// the unified series, while the non-unified first-connection series only feeds
// the First tolerance used by Cost/ranking.
func ComputeStatsWithFirst(buckets, first []HourBucket) Stats {
	stats := ComputeStats(buckets)
	if firstStats := ComputeStats(first); firstStats.Tests >= minScoreTests {
		stats.First = firstStats.Median
	}
	return stats
}

// shrinkScore mirrors Bettbox's shrinkDelayScore: a small test count is pulled
// towards shrinkPrior so a couple of lucky probes cannot look perfect.
func shrinkScore(score float64, tests int) int {
	return int(math.Round((score*float64(tests) + shrinkPrior*shrinkTests) / float64(tests+shrinkTests)))
}

// Cost mirrors Bettbox's delayRankCost. It is +Inf when the node has no usable
// score or no successful sample, so such nodes never win a cost ordering and
// must be handled by the Median==0 / Score==0 lifecycle rules instead.
func Cost(stats Stats) float64 {
	if stats.Score <= 0 || stats.Median <= 0 {
		return math.Inf(1)
	}
	score := float64(stats.Score) / 100
	latency := max(float64(stats.Median), float64(stats.First-firstAllowance)/firstRatio)
	return (latency + rankOffset) / (score * score)
}

// PendingSample is a queued probe result together with the node that produced
// it, which the outage-cluster protection needs.
type PendingSample struct {
	// Fingerprint identifies the node (Bettbox used the proxy name; the
	// fingerprint is the equivalent identity here and cannot be renamed).
	Fingerprint string
	// Sec is the probe completion time, non-decreasing across the queue.
	Sec int64
	// Delay is the measured delay in ms, 0 when the probe failed.
	Delay int
	// FirstDelay marks a non-unified first-connection sample (Bettbox 1.20.6).
	FirstDelay bool
}

// FilterOutages drops outage clusters from a time-ordered batch, mirroring
// Bettbox's filterDelayOutages. A cluster is a run of samples whose adjacent
// timestamps differ by at most clusterGap seconds; the cluster is discarded when
// it holds at least outageMinNodes samples, all of them failures, spanning at
// least outageMinNodes distinct nodes. This is what stops a local network outage
// from being recorded as "all these nodes are dead".
func FilterOutages(samples []PendingSample) []PendingSample {
	result := make([]PendingSample, 0, len(samples))
	start := 0
	for i := 1; i <= len(samples); i++ {
		if i < len(samples) && samples[i].Sec-samples[i-1].Sec <= clusterGap {
			continue
		}
		cluster := samples[start:i]
		start = i
		if !isOutage(cluster) {
			result = append(result, cluster...)
		}
	}
	return result
}

// isOutage mirrors Bettbox's isDelayOutage.
func isOutage(cluster []PendingSample) bool {
	if len(cluster) < outageMinNodes {
		return false
	}
	nodes := make(map[string]struct{}, len(cluster))
	for _, sample := range cluster {
		if sample.Delay != 0 {
			return false
		}
		nodes[sample.Fingerprint] = struct{}{}
	}
	return len(nodes) >= outageMinNodes
}

// AlgorithmParameter is one fixed algorithm parameter, exposed read-only so the
// Web UI and the tests can report exactly what is in force.
type AlgorithmParameter struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// FixedParameters lists the algorithm parameters the plan froze. They are not
// configurable anywhere.
func FixedParameters() []AlgorithmParameter {
	return []AlgorithmParameter{
		{"历史数据保留", "默认7天（history_days 可配置）"},
		{"时间半衰期", "12小时"},
		{"去重窗口", "60秒"},
		{"快速去重窗口", "5秒"},
		{"快速去重使用门槛", "3次"},
		{"SpikeRatio", "2"},
		{"SpikeMargin", "100ms"},
		{"SwingFloor", "150ms"},
		{"SpikeScale", "0.2"},
		{"RankOffset", "100ms"},
		{"首次延迟容差", "100ms"},
		{"首次延迟容差比例", "3"},
		{"空闲时段权重", "0.1"},
		{"置信度测试数", "20"},
		{"PenaltyWeight", "0.2"},
		{"AvailabilityPower", "2"},
		{"异常聚集时间窗口", "10秒"},
		{"异常聚集最少样本数", "5"},
		{"异常聚集最少不同节点数", "5"},
		{"重载后失败样本保护", "15秒"},
		{"样本写入延迟", "15秒"},
		{"异常聚集等待上限", "120秒"},
		{"待写入队列上限", "4096"},
	}
}
