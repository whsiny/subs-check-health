package health

import (
	"context"
	"sync"
	"time"

	"github.com/metacubex/mihomo/adapter"
	// init() sets dns.ParseNameServer, which adapter.ParseProxy needs; the check
	// package imports it for the same reason.
	_ "github.com/metacubex/mihomo/config"
)

// Default sampling parameters. Operational values can be overridden through
// config.Health when the manager is opened.
const (
	// SampleInterval is the independent sampling period.
	SampleInterval = 600 * time.Second
	// TestURL is the probe target.
	TestURL = "http://www.google.com/blank.html"
	// ProbeTimeout bounds a single URLTest.
	ProbeTimeout = 5000 * time.Millisecond
	// SampleConcurrency is the fixed worker count.
	//
	// 8 was too conservative for a pool of thousands of nodes: with the 240s
	// round budget it only covered a fraction of the pool per round. 32 keeps
	// each probe cheap while finishing a much larger slice in one round.
	SampleConcurrency = 32
	// RoundBudget bounds how long one sampling round may run.
	//
	// The sampling period is 600s: a round stops here and the pool is walked
	// least-recently-sampled first, so coverage rotates and every node is still
	// visited regularly. The remaining 360s of the interval is slack.
	RoundBudget = 240 * time.Second
)

// ProbeKind classifies the outcome of one probe.
//
// The distinction matters: only ProbeFailed is evidence about the node, and only
// ProbeFailed is recorded as a zero-delay test. A configuration error or a
// cancelled probe must never be counted as a failure, otherwise a pause or a bad
// config would silently destroy a node's availability.
type ProbeKind int

const (
	// ProbeOK means URLTest returned a delay.
	ProbeOK ProbeKind = iota
	// ProbeFailed means the node itself failed (timeout, refusal, reset).
	ProbeFailed
	// ProbeInvalidConfig means mihomo could not build an adapter from the config.
	ProbeInvalidConfig
	// ProbeCancelled means the parent context ended (formal check starting or
	// shutdown); the result carries no information about the node.
	ProbeCancelled
)

// ProbeResult is the outcome of a single probe.
type ProbeResult struct {
	Kind       ProbeKind
	Delay      uint16
	FirstDelay uint16
	HasFirst   bool
	Err        error
}

// Probe runs one mihomo URLTest through the node's original configuration.
//
// adapter.ParseProxy already wraps the outbound adapter in mihomo's *Proxy, so
// the returned value exposes URLTest directly — no extra wrapping is needed.
// URLTest issues an HTTP HEAD request, does not follow redirects, accepts any
// status code (expectedStatus nil) and raises sub-millisecond successes to 1ms.
//
// UnifiedDelay is enabled in NewSampler so the measured value matches Bettbox:
// URLTest performs the request twice and times only the second one, which reuses
// the connection already established by the first. That removes the TCP/TLS/VLESS
// connect cost from the number the scoring algorithm evaluates.
func Probe(ctx context.Context, config map[string]any, url string, timeout time.Duration) ProbeResult {
	proxy, err := adapter.ParseProxy(config)
	if err != nil {
		return ProbeResult{Kind: ProbeInvalidConfig, Err: err}
	}
	defer proxy.Close()

	// A cancelled parent and a per-probe timeout look identical in the error
	// value, so classify on the parent first: it is the difference between
	// "node is down" and "we were told to stop".
	if ctx.Err() != nil {
		return ProbeResult{Kind: ProbeCancelled, Err: ctx.Err()}
	}

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	started := time.Now()
	delay, err := proxy.URLTest(probeCtx, url, nil)
	if err != nil {
		if ctx.Err() != nil {
			return ProbeResult{Kind: ProbeCancelled, Err: err}
		}
		return ProbeResult{Kind: ProbeFailed, Err: err}
	}
	result := ProbeResult{Kind: ProbeOK, Delay: delay}
	// Bettbox 1.20.6 records the first-connection latency as a non-unified
	// sample: elapsed time minus the unified (second request) delay. Only a
	// first request slower than the unified delay is useful as a tolerance input.
	first := time.Since(started).Milliseconds() - int64(delay)
	if adapter.UnifiedDelay.Load() && first > int64(delay) {
		result.FirstDelay = uint16(min(first, int64(0x7fff)))
		result.HasFirst = true
	}
	return result
}

// classifyAfterRound maps a finished probe to the result that may actually be
// recorded, given whether the round is still running.
//
// A probe that finished after the round was cancelled carries no usable
// information. Dropping it here keeps the cancellation boundary crisp: nothing
// produced after the cancel signal can linger in the queue and be flushed while
// a formal check is running.
func classifyAfterRound(ctx context.Context, result ProbeResult) ProbeResult {
	if ctx.Err() != nil {
		return ProbeResult{Kind: ProbeCancelled}
	}
	return result
}

// Sampler probes the whole pool with a fixed worker count.
type Sampler struct {
	URL         string
	Timeout     time.Duration
	Concurrency int
	// Budget caps one round. Zero means no cap.
	Budget time.Duration
}

// NewSampler returns a sampler with the fixed parameters from the plan.
func NewSampler() *Sampler {
	// 对齐 Bettbox 的延迟口径（其面板默认 unified-delay: true）：URLTest 第二次
	// 请求复用第一次已建立的连接，计时起点重置到第二次请求，只统计隧道上的 HTTP
	// 往返。设置进程级开关；正式检测不使用 URLTest，不受影响。
	adapter.UnifiedDelay.Store(true)
	return &Sampler{
		URL:         TestURL,
		Timeout:     ProbeTimeout,
		Concurrency: SampleConcurrency,
		Budget:      RoundBudget,
	}
}

// SampleOutcome counts what a sampling round did.
type SampleOutcome struct {
	OK        int
	Failed    int
	Invalid   int
	Cancelled int
	// Attempted is how many entries the round got through before it ran out of
	// entries or budget. The caller uses it to rotate coverage.
	Attempted int
}

// Sampled reports how many nodes actually produced evidence.
func (o SampleOutcome) Sampled() int { return o.OK + o.Failed }

// Sample probes entries in order and queues the results.
//
// ctx is the external cancellation context: it ends when a formal check starts or
// the process shuts down. A round that runs out of Budget is a normal end, not a
// cancellation, so its collected samples are kept and scored; the distinction
// matters because only an external cancel may discard results.
func (s *Sampler) Sample(ctx context.Context, entries []PoolEntry, queue *Queue) SampleOutcome {
	var outcome SampleOutcome
	if len(entries) == 0 {
		return outcome
	}
	concurrency := s.Concurrency
	if concurrency <= 0 {
		concurrency = SampleConcurrency
	}
	if len(entries) < concurrency {
		concurrency = len(entries)
	}

	// The budget is layered under the external context: it bounds the round
	// without ever making results look externally cancelled.
	budget := ctx
	if s.Budget > 0 {
		var cancel context.CancelFunc
		budget, cancel = context.WithTimeout(ctx, s.Budget)
		defer cancel()
	}

	var (
		mu      sync.Mutex
		index   int
		workers sync.WaitGroup
	)
	workers.Add(concurrency)
	for range concurrency {
		go func() {
			defer workers.Done()
			for {
				mu.Lock()
				if index >= len(entries) || budget.Err() != nil {
					mu.Unlock()
					return
				}
				entry := entries[index]
				index++
				mu.Unlock()

				if ctx.Err() != nil {
					mu.Lock()
					outcome.Cancelled++
					mu.Unlock()
					return
				}

				// A probe cancelled by the budget is discarded inside Probe and
				// classified as cancelled, so our own deadline is never mistaken
				// for a node failure. classifyAfterRound only reacts to ctx.
				result := classifyAfterRound(ctx, Probe(budget, entry.Node.Config, s.URL, s.Timeout))

				mu.Lock()
				switch result.Kind {
				case ProbeOK:
					outcome.OK++
				case ProbeFailed:
					outcome.Failed++
				case ProbeInvalidConfig:
					outcome.Invalid++
				case ProbeCancelled:
					outcome.Cancelled++
				}
				mu.Unlock()

				// Only outcomes that describe the node are recorded.
				switch result.Kind {
				case ProbeOK:
					queue.Enqueue(entry.Node.Fingerprint, int(result.Delay))
					if result.HasFirst {
						queue.EnqueueFirstDelay(entry.Node.Fingerprint, int(result.FirstDelay))
					}
				case ProbeFailed:
					queue.Enqueue(entry.Node.Fingerprint, 0)
				}
			}
		}()
	}
	workers.Wait()

	mu.Lock()
	outcome.Attempted = min(index, len(entries))
	mu.Unlock()
	return outcome
}
