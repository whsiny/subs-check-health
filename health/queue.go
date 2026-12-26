package health

import (
	"log/slog"
	"sync"
	"time"
)

// Queue timing constants, ported from Bettbox's delayStore settings.
const (
	// FlushInterval is delayStoreFlushInterval: the periodic write interval.
	FlushInterval = 15 * time.Second
	// HoldBack is delayStoreHoldBack: samples younger than this are not written
	// yet, so a forming outage cluster can still be recognised.
	HoldBack = 15
	// ClusterHoldLimit is delayClusterHoldLimit: the longest a cluster is held
	// back while waiting for its neighbours.
	ClusterHoldLimit = 120
	// FlushLimit is delayStoreFlushLimit: reaching this many queued samples
	// triggers an immediate flush.
	FlushLimit = 512
	// PendingLimit is delayStorePendingLimit: hard cap on the queue.
	PendingLimit = 4096
	// GracePeriod is delayStoreGrace: window after startup or a config reload in
	// which failed probes are ignored, because the proxies may not be ready yet.
	GracePeriod = 15 * time.Second
)

// Queue is the delayed, outage-filtered write path for probe results.
//
// It exists for two reasons:
//
//   - Sample write delay: a result is not stored immediately, so a burst of
//     simultaneous failures can still be recognised as one outage instead of
//     being recorded as "these nodes are all dead".
//   - Post-reload failure protection: for the first GracePeriod after startup or
//     a config reload, failed probes are dropped rather than recorded.
//
// Timestamps are stamped under the queue lock, so the queue is always ordered by
// Sec. FilterOutages relies on that ordering.
type Queue struct {
	store *Store

	mu         sync.Mutex
	pending    []PendingSample
	timer      *time.Timer
	graceUntil int64
	stopped    bool

	// flushMu makes flushes mutually exclusive without holding mu across the
	// database write (same split as Bettbox's delayStore.flushMu).
	flushMu sync.Mutex
}

// NewQueue creates a queue that ignores failed probes for the initial grace
// period.
func NewQueue(store *Store) *Queue {
	return &Queue{
		store:      store,
		graceUntil: now() + int64(GracePeriod.Seconds()),
	}
}

// MarkGrace restarts the failure-protection window, used after a config reload.
func (q *Queue) MarkGrace() {
	q.mu.Lock()
	q.graceUntil = now() + int64(GracePeriod.Seconds())
	q.mu.Unlock()
}

// Enqueue records one probe result. The timestamp is taken here, under the lock,
// so Sec is non-decreasing across the queue exactly as in Bettbox.
func (q *Queue) Enqueue(fingerprint string, delay int) {
	q.enqueue(fingerprint, delay, false)
}

// EnqueueFirstDelay records Bettbox's non-unified first-connection sample.
func (q *Queue) EnqueueFirstDelay(fingerprint string, delay int) {
	q.enqueue(fingerprint, delay, true)
}

func (q *Queue) enqueue(fingerprint string, delay int, firstDelay bool) {
	at := now()

	q.mu.Lock()
	if q.stopped {
		q.mu.Unlock()
		return
	}
	if delay == 0 && at < q.graceUntil {
		// Protection window: a failure right after (re)load is not evidence.
		q.mu.Unlock()
		return
	}
	if len(q.pending) >= PendingLimit {
		q.mu.Unlock()
		slog.Warn("健康度待写入队列已满，丢弃样本", "limit", PendingLimit)
		return
	}
	q.pending = append(q.pending, PendingSample{
		Fingerprint: fingerprint,
		Sec:         at,
		Delay:       delay,
		FirstDelay:  firstDelay,
	})
	count := len(q.pending)
	if q.timer == nil {
		q.timer = time.AfterFunc(FlushInterval, func() { q.Flush(false) })
	}
	q.mu.Unlock()

	if count%FlushLimit == 0 {
		go q.Flush(false)
	}
}

// Flush writes the samples that are old enough to be judged.
//
// With force=false it holds back samples younger than HoldBack seconds, and
// additionally refuses to split a cluster whose adjacent samples are within
// clusterGap seconds while the older side is still inside ClusterHoldLimit.
// force=true drains everything, which is what shutdown and the start of a formal
// check use.
func (q *Queue) Flush(force bool) {
	q.flushMu.Lock()
	defer q.flushMu.Unlock()

	q.mu.Lock()
	if q.timer != nil {
		q.timer.Stop()
		q.timer = nil
	}
	samples := q.pending
	var keep []PendingSample
	if !force {
		at := now()
		cut := at - HoldBack
		split := len(samples)
		for split > 0 && samples[split-1].Sec > cut {
			split--
		}
		hold := at - ClusterHoldLimit
		for split > 0 && split < len(samples) &&
			samples[split].Sec-samples[split-1].Sec <= clusterGap &&
			samples[split-1].Sec > hold {
			split--
		}
		keep = append(keep, samples[split:]...)
		samples = samples[:split]
	}
	q.pending = keep
	if len(keep) > 0 {
		interval := FlushInterval
		if len(samples) == 0 && len(keep) >= FlushLimit {
			interval = HoldBack * time.Second
		}
		q.timer = time.AfterFunc(interval, func() { q.Flush(false) })
	}
	q.mu.Unlock()

	if len(samples) == 0 {
		return
	}
	filtered := FilterOutages(samples)
	if len(filtered) == 0 {
		slog.Debug("健康度样本整组判定为异常聚集，已丢弃", "count", len(samples))
		return
	}
	if dropped := len(samples) - len(filtered); dropped > 0 {
		slog.Debug("健康度样本丢弃异常聚集分组", "dropped", dropped)
	}
	if err := q.store.AppendSamples(filtered, now()); err != nil {
		slog.Error("健康度样本写入失败", "err", err)
	}
}

// Stop drains the queue and refuses further writes.
func (q *Queue) Stop() {
	q.mu.Lock()
	q.stopped = true
	q.mu.Unlock()
	q.Flush(true)
}
