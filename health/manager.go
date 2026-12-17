package health

import (
	"context"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/beck-8/subs-check/config"
	proxies "github.com/beck-8/subs-check/proxy"
	"github.com/beck-8/subs-check/utils"
)

// probeDrainTimeout bounds how long BeginFormalCheck waits for an in-flight
// sampling round to unwind after it has been cancelled. One probe is capped at
// ProbeTimeout, so this is deliberately a little larger.
const probeDrainTimeout = ProbeTimeout + 5*time.Second

// aliveCheck is injected by the check package. It reuses the project's own
// node alive probe (CreateClient + platform.CheckAlive, whose HTTP client
// timeout comes from config.Timeout) to pre-screen newly discovered nodes
// before they are allowed into the pool. When nil (tests, or the check package
// not linked) pre-screening is skipped.
var aliveCheck func(map[string]any) bool

// SetAliveChecker installs the node alive probe used for pool pre-screening.
func SetAliveChecker(fn func(map[string]any) bool) { aliveCheck = fn }

// Manager owns the health module: node pool, sampler, sample queue, scoring and
// the coordination with the formal check.
type Manager struct {
	store   *Store
	queue   *Queue
	sampler *Sampler
	health  config.Health

	mu           sync.Mutex
	formalActive bool
	stopped      bool
	roundCancel  context.CancelFunc
	roundDone    chan struct{}

	lastRound   SampleOutcome
	lastRoundAt int64
	nextRoundAt int64
	rounds      uint64

	// lastSample records when each node was last probed. A round that hits its
	// budget walks the least recently sampled nodes first, so coverage rotates
	// instead of starving the tail of the pool.
	sampleMu   sync.Mutex
	lastSample map[string]int64

	stopCh chan struct{}
	wakeCh chan struct{}
	wg     sync.WaitGroup
}

// current is the manager serving this process, or nil when the module is off.
// check.Check reaches it through FilterForFormalCheck.
var current atomic.Pointer[Manager]

// SetCurrent publishes the running manager (nil disables the gate).
func SetCurrent(manager *Manager) { current.Store(manager) }

// Current returns the running manager, or nil when disabled.
func Current() *Manager { return current.Load() }

// Open creates the health module described by cfg.
//
// It returns (nil, nil) when the module is disabled, which is the default: in
// that configuration no database is opened, no sampling runs and no background
// task exists at all (plan §12).
func Open(cfg config.Health) (*Manager, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	// Normalize is idempotent; calling it again protects callers that construct
	// the config directly instead of going through app.loadConfig.
	Normalize(&cfg)

	store, err := OpenStore(utils.CacheDir())
	if err != nil {
		return nil, err
	}
	manager := &Manager{
		store:      store,
		queue:      NewQueue(store),
		sampler:    NewSampler(),
		health:     cfg,
		lastSample: make(map[string]int64),
		stopCh:     make(chan struct{}),
		wakeCh:     make(chan struct{}, 1),
	}
	slog.Info("健康度模块已启用",
		"filter_mode", cfg.FilterMode,
		"min_score", cfg.MinScore,
		"max_latency", cfg.MaxLatency,
		"max_cost", cfg.MaxCost,
		"min_tests", cfg.MinTests,
		"sample_concurrency", SampleConcurrency,
		"unified_delay", true,
		"db", store.Path(),
	)
	return manager, nil
}

// Start launches the sampling scheduler. The first round runs after one full
// interval: the plan explicitly forbids pulling subscriptions at startup and
// forbids sampling an empty pool, so there is nothing useful to do immediately.
func (m *Manager) Start() {
	m.wg.Add(1)
	go m.loop()
}

func (m *Manager) loop() {
	defer m.wg.Done()

	timer := time.NewTimer(SampleInterval)
	defer timer.Stop()
	m.markNext(SampleInterval)

	for {
		select {
		case <-m.stopCh:
			return
		case <-m.wakeCh:
			// The end of a formal check restarts the 300s countdown.
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(SampleInterval)
			m.markNext(SampleInterval)
		case <-timer.C:
			m.runRound()
			timer.Reset(SampleInterval)
			m.markNext(SampleInterval)
		}
	}
}

// markNext records when the next round is due, for the read-only status view.
func (m *Manager) markNext(after time.Duration) {
	m.mu.Lock()
	m.nextRoundAt = now() + int64(after.Seconds())
	m.mu.Unlock()
}

// runRound performs one sampling round: probe the pool, flush, re-score and
// prune.
func (m *Manager) runRound() {
	m.mu.Lock()
	if m.stopped || m.formalActive {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m.roundCancel = cancel
	m.roundDone = done
	m.mu.Unlock()

	outcome := m.sampleOnce(ctx, done)
	// sampleOnce closes done; clear the in-flight markers so BeginFormalCheck can
	// never wait on a finished round.
	cancel()

	m.mu.Lock()
	m.roundCancel = nil
	m.roundDone = nil
	m.lastRound = outcome
	m.lastRoundAt = now()
	m.rounds++
	m.mu.Unlock()
}

func (m *Manager) sampleOnce(ctx context.Context, done chan struct{}) SampleOutcome {
	defer close(done)

	at := now()
	entries, err := m.store.LoadPool()
	if err != nil {
		slog.Error("读取节点池失败，跳过本轮健康度采样", "err", err)
		return SampleOutcome{}
	}
	if len(entries) == 0 {
		// plan §7.4: an empty pool means nothing to sample, and the module never
		// fetches subscriptions on its own.
		slog.Debug("节点池为空，跳过本轮健康度采样")
		return SampleOutcome{}
	}

	ordered := m.orderByLeastRecentlySampled(entries)
	outcome := m.sampler.Sample(ctx, ordered, m.queue)
	if ctx.Err() != nil {
		slog.Debug("健康度采样被取消，本轮样本已丢弃")
		return outcome
	}
	if outcome.Attempted > 0 {
		m.markSampled(ordered[:outcome.Attempted], at)
	}

	m.queue.Flush(false)
	candidates, counts, scoreErr := m.scoreAll(at)
	if scoreErr != nil {
		slog.Error("健康度评分失败", "err", scoreErr)
	}
	if _, _, err := m.store.Prune(at); err != nil {
		slog.Error("健康度数据清理失败", "err", err)
	}

	m.logPoolSummary(at, outcome, counts, len(candidates), len(ordered))
	m.refreshHealthViews(at)
	return outcome
}

// orderByLeastRecentlySampled puts the nodes probed longest ago first. Nodes that
// were never probed sort first, which also gives freshly discovered nodes
// priority.
func (m *Manager) orderByLeastRecentlySampled(entries []PoolEntry) []PoolEntry {
	snapshot := make(map[string]int64, len(entries))
	m.sampleMu.Lock()
	for _, entry := range entries {
		snapshot[entry.Node.Fingerprint] = m.lastSample[entry.Node.Fingerprint]
	}
	m.sampleMu.Unlock()

	ordered := make([]PoolEntry, len(entries))
	copy(ordered, entries)
	sort.SliceStable(ordered, func(i, j int) bool {
		return snapshot[ordered[i].Node.Fingerprint] < snapshot[ordered[j].Node.Fingerprint]
	})
	return ordered
}

// markSampled records that a prefix of this round's ordering was attempted.
func (m *Manager) markSampled(entries []PoolEntry, at int64) {
	m.sampleMu.Lock()
	defer m.sampleMu.Unlock()
	if m.lastSample == nil {
		m.lastSample = make(map[string]int64, len(entries))
	}
	for _, entry := range entries {
		m.lastSample[entry.Node.Fingerprint] = at
	}
}

// logPoolSummary emits the one-line pool overview that stands in for a dedicated
// UI. It reports counts only: node configurations carry credentials and must
// never reach the log.
func (m *Manager) logPoolSummary(at int64, outcome SampleOutcome, counts DecisionCounts, candidates, pool int) {
	poolCounts, err := m.store.Counts(at)
	if err != nil {
		slog.Debug("读取健康度节点池统计失败", "err", err)
		return
	}
	uncovered := max(pool-outcome.Attempted, 0)
	slog.Info("健康度节点池概况",
		"池内节点", poolCounts.Pool,
		"保护期内", poolCounts.Protected,
		"待删除", poolCounts.PendingDelete,
		"冷却中", poolCounts.Blacklisted,
		"本轮覆盖", outcome.Attempted,
		"本轮未覆盖", uncovered,
		"采样成功", outcome.OK,
		"采样失败", outcome.Failed,
		"配置无效", outcome.Invalid,
		"被取消", outcome.Cancelled,
		"通过筛选", candidates,
		"标记删除", counts.Delete,
	)
}

// BeginFormalCheck pauses sampling for the duration of a formal check.
//
// It cancels the in-flight round, waits for it to unwind, and drains the sample
// queue so no half-written batch survives into the check. Callers must pair it
// with EndFormalCheck on every exit path.
func (m *Manager) BeginFormalCheck() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.formalActive = true
	cancel := m.roundCancel
	done := m.roundDone
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(probeDrainTimeout):
			// Cancellation is cooperative inside URLTest; if a transport ignored
			// it we still must not block the formal check forever.
			slog.Error("健康度采样未能在超时内结束，正式检测继续", "timeout", probeDrainTimeout)
		}
	}
	m.queue.Flush(true)
}

// EndFormalCheck releases the pause, removes the nodes that were marked for
// deletion during the check and restarts the 300s countdown.
func (m *Manager) EndFormalCheck() {
	if m == nil {
		return
	}
	at := now()

	deleted, err := m.store.DeletePending(at)
	if err != nil {
		slog.Error("物理删除待删除节点失败", "err", err)
	} else if deleted > 0 {
		slog.Info("已物理删除健康度判定为不可用的节点", "count", deleted)
	}
	if _, err := m.store.PruneBlacklist(at); err != nil {
		slog.Error("清理冷却记录失败", "err", err)
	}

	m.mu.Lock()
	m.formalActive = false
	m.mu.Unlock()

	// Restart the sampling countdown (plan §9.5).
	select {
	case m.wakeCh <- struct{}{}:
	default:
	}
}

// MarkGrace restarts the failure-protection window. It is called when the
// configuration is reloaded, mirroring Bettbox's markDelayGrace: right after a
// reload the proxies may not be usable yet, and their failures are not evidence.
func (m *Manager) MarkGrace() {
	if m == nil {
		return
	}
	m.queue.MarkGrace()
}

// Close stops the scheduler and releases the database.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	m.stopped = true
	cancel := m.roundCancel
	m.mu.Unlock()

	close(m.stopCh)
	if cancel != nil {
		cancel()
	}
	m.wg.Wait()
	m.queue.Stop()
	if err := m.store.Close(); err != nil {
		slog.Error("关闭健康度数据库失败", "err", err)
	}
}

// prefilterNewNodes runs the project's node alive probe on nodes that are not
// yet in the pool and keeps only those that pass. Existing pool nodes bypass the
// probe (they are only being touched via last_seen). The probe itself is
// injected by the check package and honours config.Timeout through CreateClient.
func (m *Manager) prefilterNewNodes(nodes []map[string]any) []map[string]any {
	if aliveCheck == nil || len(nodes) == 0 {
		return nodes
	}
	known, err := m.store.Fingerprints()
	if err != nil {
		slog.Warn("读取节点池指纹失败，跳过入池预筛", "err", err)
		return nodes
	}

	kept := make([]map[string]any, 0, len(nodes))
	pending := make([]map[string]any, 0)
	for _, node := range nodes {
		fingerprint, ok := proxies.Fingerprint(node)
		if !ok {
			continue
		}
		if _, exists := known[fingerprint]; exists {
			kept = append(kept, node)
			continue
		}
		pending = append(pending, node)
	}
	if len(pending) == 0 {
		return kept
	}

	concurrency := config.GlobalConfig.Concurrent
	if concurrency <= 0 {
		concurrency = 20
	}
	if concurrency > len(pending) {
		concurrency = len(pending)
	}
	results := make([]bool, len(pending))
	var (
		mu  sync.Mutex
		idx int
		wg  sync.WaitGroup
	)
	wg.Add(concurrency)
	for range concurrency {
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				if idx >= len(pending) {
					mu.Unlock()
					return
				}
				i := idx
				idx++
				mu.Unlock()
				results[i] = aliveCheck(pending[i])
			}
		}()
	}
	wg.Wait()

	passed := 0
	for i, node := range pending {
		if results[i] {
			kept = append(kept, node)
			passed++
		}
	}
	slog.Info("入池预筛完成",
		"新节点", len(pending),
		"通过", passed,
		"淘汰", len(pending)-passed,
		"并发", concurrency,
		"timeout_ms", config.GlobalConfig.Timeout,
	)
	return kept
}

// SelectForFormalCheck is the gate the formal pipeline goes through.
//
// It registers this round's discoveries, scores the whole pool, applies the
// protection window and the filter rules, marks the nodes that must be deleted,
// and returns the original configurations of the nodes that may be tested.
//
// On a database error it fails closed: returning the unfiltered list would let
// nodes bypass the protection window, which the plan forbids.
func (m *Manager) SelectForFormalCheck(discovered []map[string]any) []map[string]any {
	if m == nil {
		return discovered
	}
	at := now()

	// 入池预筛：仅对本轮新发现的节点执行原项目的测活（CreateClient +
	// platform.CheckAlive，timeout 取 config.Timeout），通过者才写入节点池。
	discovered = m.prefilterNewNodes(discovered)

	added, known, cooling, err := m.store.Discover(discovered, at)
	if err != nil {
		slog.Error("节点池写入失败，本轮不进入正式检测", "err", err)
		return nil
	}
	slog.Info("节点池更新", "新增", added, "已存在", known, "冷却中", cooling)

	candidates, counts, err := m.scoreAll(at)
	if err != nil {
		slog.Error("健康度评分失败，本轮不进入正式检测", "err", err)
		return nil
	}

	// Subscription parsing applies the node-type gate while reading a
	// subscription; a node that entered the pool under a wider setting would
	// otherwise stay eligible forever and bypass a later narrowing of node-type.
	allowed := config.GlobalConfig.NodeType
	result := make([]map[string]any, 0, len(candidates))
	excludedByType := 0
	for _, entry := range candidates {
		if len(allowed) > 0 && !slices.Contains(allowed, entry.Node.Protocol) {
			excludedByType++
			continue
		}
		result = append(result, entry.Node.Config)
	}
	if excludedByType > 0 {
		slog.Info("健康度候选按 node-type 排除", "count", excludedByType, "node_type", allowed)
	}
	slog.Info("健康度筛选完成",
		"通过筛选", len(result),
		"保护期内", counts.Protected,
		"排除", counts.Excluded,
		"标记删除", counts.Delete,
	)
	m.refreshHealthViews(at)
	return result
}

// DecisionCounts summarises one scoring pass.
type DecisionCounts struct {
	Keep      int
	Excluded  int
	Delete    int
	Protected int
}

// scoreAll recomputes every pooled node, persists the results and applies the
// lifecycle rules.
//
// It returns the nodes allowed into the formal check. Nodes inside their
// protection window and nodes that fail the filter are both returned as
// excluded; nodes hitting a deletion rule are marked pending_delete and are
// removed once the formal check has finished.
func (m *Manager) scoreAll(at int64) ([]PoolEntry, DecisionCounts, error) {
	var counts DecisionCounts
	entries, err := m.store.LoadPool()
	if err != nil {
		return nil, counts, err
	}
	buckets, err := m.store.LoadAllBuckets(at)
	if err != nil {
		return nil, counts, err
	}

	records := make([]StatsRecord, 0, len(entries))
	candidates := make([]PoolEntry, 0, len(entries))
	deletions := make(map[string][]string)

	for _, entry := range entries {
		stats := ComputeStats(buckets[entry.Node.Fingerprint], at)
		protected := entry.Node.Protected(at)
		decision := Evaluate(stats, protected, m.health)

		records = append(records, StatsRecord{
			Fingerprint:  entry.Node.Fingerprint,
			Stats:        stats,
			Cost:         Cost(stats),
			FilterPass:   decision == DecisionKeep,
			MarkedDelete: decision == DecisionDelete,
		})
		if protected {
			counts.Protected++
		}

		switch decision {
		case DecisionKeep:
			counts.Keep++
			entry.HasStats = true
			entry.Stats = stats
			candidates = append(candidates, entry)
		case DecisionDelete:
			counts.Delete++
			reason := Reason(stats, m.health)
			deletions[reason] = append(deletions[reason], entry.Node.Fingerprint)
		default:
			counts.Excluded++
		}
	}

	if err := m.store.SaveStats(records, at); err != nil {
		return nil, counts, err
	}
	for reason, fingerprints := range deletions {
		if err := m.store.MarkPendingDelete(fingerprints, reason, at); err != nil {
			return nil, counts, err
		}
		slog.Warn("健康度标记节点待删除", "count", len(fingerprints), "reason", reason)
	}
	return candidates, counts, nil
}

// RoundStatus is a read-only snapshot of the module for the admin UI.
type RoundStatus struct {
	Enabled       bool   `json:"enabled"`
	FilterMode    string `json:"filter_mode"`
	MinScore      int    `json:"min_score"`
	MaxLatency    int    `json:"max_latency"`
	PoolSize      int    `json:"pool_size"`
	Protected     int    `json:"protected"`
	PendingDelete int    `json:"pending_delete"`
	Blacklisted   int    `json:"blacklisted"`
	FormalActive  bool   `json:"formal_active"`
	Rounds        uint64 `json:"rounds"`
	LastRoundAt   int64  `json:"last_round_at"`
	NextRoundAt   int64  `json:"next_round_at"`
	LastOK        int    `json:"last_ok"`
	LastFailed    int    `json:"last_failed"`
	LastInvalid   int    `json:"last_invalid"`
	LastCancelled int    `json:"last_cancelled"`
}

// Status reports the current state without mutating anything.
func (m *Manager) Status() RoundStatus {
	if m == nil {
		return RoundStatus{}
	}
	status := RoundStatus{
		Enabled:    true,
		FilterMode: m.health.FilterMode,
		MinScore:   m.health.MinScore,
		MaxLatency: m.health.MaxLatency,
	}
	m.mu.Lock()
	status.FormalActive = m.formalActive
	status.Rounds = m.rounds
	status.LastRoundAt = m.lastRoundAt
	status.NextRoundAt = m.nextRoundAt
	status.LastOK = m.lastRound.OK
	status.LastFailed = m.lastRound.Failed
	status.LastInvalid = m.lastRound.Invalid
	status.LastCancelled = m.lastRound.Cancelled
	m.mu.Unlock()

	counts, err := m.store.Counts(now())
	if err != nil {
		slog.Debug("读取健康度统计失败", "err", err)
		return status
	}
	status.PoolSize = counts.Pool
	status.Protected = counts.Protected
	status.PendingDelete = counts.PendingDelete
	status.Blacklisted = counts.Blacklisted
	return status
}

// FilterForFormalCheck applies the health gate to a de-duplicated candidate
// list. It is the single hook the check pipeline needs, and it is a no-op when
// the module is disabled so the default path is unchanged.
func FilterForFormalCheck(proxies []map[string]any) []map[string]any {
	manager := Current()
	if manager == nil {
		return proxies
	}
	return manager.SelectForFormalCheck(proxies)
}
