package health

import (
	"fmt"
	"testing"
	"time"

	"github.com/beck-8/subs-check/config"
	proxies "github.com/beck-8/subs-check/proxy"
)

// testClock lets a test pin the package clock (queue timestamps, manager rounds).
type testClock struct{ at int64 }

func (c *testClock) install(t *testing.T) *testClock {
	t.Helper()
	previous := now
	now = func() int64 { return c.at }
	t.Cleanup(func() { now = previous })
	return c
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func testNode(name, server string, port int) map[string]any {
	return map[string]any{
		"name":     name,
		"type":     "ss",
		"server":   server,
		"port":     port,
		"cipher":   "aes-128-gcm",
		"password": "secret",
	}
}

func mustFingerprint(t *testing.T, node map[string]any) string {
	t.Helper()
	fingerprint, ok := proxies.Fingerprint(node)
	if !ok {
		t.Fatalf("node %v has no fingerprint", node)
	}
	return fingerprint
}

// alignedBase returns a realistic timestamp in the middle of an hour, so a short
// burst of samples never straddles two hour buckets.
//
// The hour index must stay well inside Bettbox's 19-bit hour field (hour 524287,
// roughly the year 2084), because both implementations faithfully clamp to it;
// hour 12000 is 2026-05-11T00:00:00Z.
func alignedBase() int64 {
	return int64(epoch) + 12000*int64(hourSpan) + 600
}

func TestDiscoverOverwritesConfigAndPreservesHistory(t *testing.T) {
	store := newTestStore(t)
	base := alignedBase()

	original := testNode("original-name", "a.example.com", 443)
	added, known, cooling, err := store.Discover([]map[string]any{original}, base)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if added != 1 || known != 0 || cooling != 0 {
		t.Fatalf("first Discover = %d/%d/%d, want 1/0/0", added, known, cooling)
	}

	entries, err := store.LoadPool()
	if err != nil {
		t.Fatalf("LoadPool: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("pool size = %d, want 1", len(entries))
	}
	entry := entries[0]
	if entry.Node.FirstSeenAt != base {
		t.Fatalf("first_seen_at = %d, want %d", entry.Node.FirstSeenAt, base)
	}
	if want := base + int64(ProtectionDuration.Seconds()); entry.Node.ProtectionUntil != want {
		t.Fatalf("protection_until = %d, want %d", entry.Node.ProtectionUntil, want)
	}
	if !entry.Node.Protected(base) {
		t.Fatal("a freshly discovered node must be protected")
	}
	if entry.Node.Config["password"] != "secret" {
		t.Fatalf("original config was not stored: %v", entry.Node.Config["password"])
	}

	fingerprint := mustFingerprint(t, original)
	if err := store.AppendSamples([]PendingSample{{Fingerprint: fingerprint, Sec: base, Delay: 120}}, base); err != nil {
		t.Fatalf("AppendSamples: %v", err)
	}

	// The same fingerprint seen again is the same node: the fresh configuration
	// replaces the stored one, while identity, protection and health history stay.
	// Only fields outside the fingerprint may differ here: the credential is part
	// of the identity, so changing it would be a different node.
	renamed := testNode("renamed", "a.example.com", 443)
	renamed["cipher"] = "chacha20-ietf-poly1305"
	added, known, cooling, err = store.Discover([]map[string]any{renamed}, base+120)
	if err != nil {
		t.Fatalf("second Discover: %v", err)
	}
	if added != 0 || known != 1 || cooling != 0 {
		t.Fatalf("second Discover = %d/%d/%d, want 0/1/0", added, known, cooling)
	}

	entries, err = store.LoadPool()
	if err != nil {
		t.Fatalf("LoadPool: %v", err)
	}
	entry = entries[0]
	if entry.Node.LastSeenAt != base+120 {
		t.Fatalf("last_seen_at = %d, want %d", entry.Node.LastSeenAt, base+120)
	}
	if entry.Node.FirstSeenAt != base {
		t.Fatalf("first_seen_at must not move, got %d", entry.Node.FirstSeenAt)
	}
	if entry.Node.Name != "renamed" {
		t.Fatalf("fresh name must overwrite the stored one, name = %q", entry.Node.Name)
	}
	if entry.Node.Config["cipher"] != "chacha20-ietf-poly1305" {
		t.Fatalf("fresh config must overwrite the stored one, cipher = %v", entry.Node.Config["cipher"])
	}
	if entry.Node.Config["password"] != "secret" {
		t.Fatalf("fresh config lost the credential, password = %v", entry.Node.Config["password"])
	}
	if want := base + int64(ProtectionDuration.Seconds()); entry.Node.ProtectionUntil != want {
		t.Fatalf("protection window must not be reset, got %d want %d", entry.Node.ProtectionUntil, want)
	}

	buckets, err := store.LoadAllBuckets(base)
	if err != nil {
		t.Fatalf("LoadAllBuckets: %v", err)
	}
	if len(buckets[fingerprint]) != 1 || buckets[fingerprint][0].Total != 1 {
		t.Fatalf("health history must survive a config overwrite, got %+v", buckets[fingerprint])
	}
}

func TestClearHistoryResetsProtection(t *testing.T) {
	store := newTestStore(t)
	base := alignedBase()
	node := testNode("clear-node", "clear.example.com", 443)
	if _, _, _, err := store.Discover([]map[string]any{node}, base); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	fingerprint := mustFingerprint(t, node)
	if err := store.AppendSamples([]PendingSample{{Fingerprint: fingerprint, Sec: base, Delay: 120}}, base); err != nil {
		t.Fatalf("AppendSamples: %v", err)
	}
	if err := store.MarkPendingDelete([]string{fingerprint}, "test", base+10); err != nil {
		t.Fatalf("MarkPendingDelete: %v", err)
	}

	at := base + 100
	if err := store.ClearHistory(at); err != nil {
		t.Fatalf("ClearHistory: %v", err)
	}
	entries, err := store.LoadPoolAll()
	if err != nil {
		t.Fatalf("LoadPoolAll: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("pool size = %d, want 1", len(entries))
	}
	entry := entries[0]
	if entry.Node.PendingDelete {
		t.Fatal("ClearHistory must clear pending_delete so protected nodes are not removed")
	}
	if want := at + int64(ProtectionDuration.Seconds()); entry.Node.ProtectionUntil != want {
		t.Fatalf("protection_until = %d, want %d", entry.Node.ProtectionUntil, want)
	}
	if samples, err := store.LoadRawSamples(fingerprint, at); err != nil || len(samples) != 0 {
		t.Fatalf("raw samples after clear = %v, %v", samples, err)
	}
	if buckets, err := store.LoadAllBuckets(at); err != nil || len(buckets[fingerprint]) != 0 {
		t.Fatalf("hour buckets after clear = %v, %v", buckets, err)
	}
}

func TestSetPolicyControlsProtection(t *testing.T) {
	store := newTestStore(t)
	base := alignedBase()
	store.SetPolicy(48*time.Hour, 3*24*time.Hour, 2*24*time.Hour, 12*time.Hour)
	node := testNode("policy-node", "policy.example.com", 443)
	if _, _, _, err := store.Discover([]map[string]any{node}, base); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	entries, err := store.LoadPool()
	if err != nil {
		t.Fatalf("LoadPool: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("pool size = %d, want 1", len(entries))
	}
	if want := base + int64(48*time.Hour/time.Second); entries[0].Node.ProtectionUntil != want {
		t.Fatalf("protection_until = %d, want %d", entries[0].Node.ProtectionUntil, want)
	}
}

func TestFirstDelaySamplesUseSeparateSeries(t *testing.T) {
	store := newTestStore(t)
	base := alignedBase()
	node := testNode("first-delay-node", "first-delay.example.com", 443)
	if _, _, _, err := store.Discover([]map[string]any{node}, base); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	fingerprint := mustFingerprint(t, node)
	samples := []PendingSample{
		{Fingerprint: fingerprint, Sec: base, Delay: 100},
		{Fingerprint: fingerprint, Sec: base, Delay: 400, FirstDelay: true},
		{Fingerprint: fingerprint, Sec: base + 10, Delay: 100},
		{Fingerprint: fingerprint, Sec: base + 10, Delay: 400, FirstDelay: true},
		{Fingerprint: fingerprint, Sec: base + 20, Delay: 100},
		{Fingerprint: fingerprint, Sec: base + 20, Delay: 400, FirstDelay: true},
	}
	if err := store.AppendSamples(samples, base+20); err != nil {
		t.Fatalf("AppendSamples: %v", err)
	}
	unified, err := store.LoadAllBuckets(base + 20)
	if err != nil {
		t.Fatalf("LoadAllBuckets: %v", err)
	}
	first, err := store.LoadAllFirstBuckets(base + 20)
	if err != nil {
		t.Fatalf("LoadAllFirstBuckets: %v", err)
	}
	stats := ComputeStatsWithFirst(unified[fingerprint], first[fingerprint])
	if stats.Median != 100 || stats.First != 400 {
		t.Fatalf("series stats = %+v, want Median 100 and First 400", stats)
	}
	rawFirst, err := store.LoadFirstRawSamples(fingerprint, base+20)
	if err != nil || len(rawFirst) != 3 {
		t.Fatalf("first raw samples = %d, %v", len(rawFirst), err)
	}
	if rawUnified, err := store.LoadRawSamples(fingerprint, base+20); err != nil || len(rawUnified) != 3 {
		t.Fatalf("unified raw samples = %d, %v", len(rawUnified), err)
	}
}

func TestAppendSamplesBuildsHoursAndDeduplicates(t *testing.T) {
	store := newTestStore(t)
	base := alignedBase()
	node := testNode("n", "a.example.com", 443)
	if _, _, _, err := store.Discover([]map[string]any{node}, base); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	fingerprint := mustFingerprint(t, node)

	batch := []PendingSample{
		{Fingerprint: fingerprint, Sec: base, Delay: 100},
		{Fingerprint: fingerprint, Sec: base + 10, Delay: 0},
		{Fingerprint: fingerprint, Sec: base + 20, Delay: 200},
	}
	if err := store.AppendSamples(batch, base+20); err != nil {
		t.Fatalf("AppendSamples: %v", err)
	}

	buckets, err := store.LoadAllBuckets(base + 20)
	if err != nil {
		t.Fatalf("LoadAllBuckets: %v", err)
	}
	if len(buckets[fingerprint]) != 1 {
		t.Fatalf("expected exactly one hour bucket, got %d", len(buckets[fingerprint]))
	}
	got := buckets[fingerprint][0]
	want := HourBucket{Hour: hourOf(base), Total: 3, OK: 2, Spikes: 0, Median: 100, P90: 200, Min: 100, Max: 200}
	if got != want {
		t.Fatalf("bucket = %+v, want %+v", got, want)
	}

	// Replaying the same batch must not inflate the history.
	if err := store.AppendSamples(batch, base+20); err != nil {
		t.Fatalf("replay AppendSamples: %v", err)
	}
	buckets, err = store.LoadAllBuckets(base + 20)
	if err != nil {
		t.Fatalf("LoadAllBuckets after replay: %v", err)
	}
	if got := buckets[fingerprint][0]; got.Total != 3 {
		t.Fatalf("replay changed the history: %+v", got)
	}

	raw, err := store.LoadRawSamples(fingerprint, base+20)
	if err != nil {
		t.Fatalf("LoadRawSamples: %v", err)
	}
	if len(raw) != 3 {
		t.Fatalf("raw samples = %d, want 3", len(raw))
	}
}

func TestFormalCheckGateProtectionAndDeletion(t *testing.T) {
	store := newTestStore(t)
	base := alignedBase()
	clock := (&testClock{at: base}).install(t)

	good := testNode("good", "good.example.com", 443)
	bad := testNode("bad", "bad.example.com", 443)
	if _, _, _, err := store.Discover([]map[string]any{good, bad}, base); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	manager := &Manager{
		store:  store,
		queue:  NewQueue(store),
		health: config.Health{Enabled: true, FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 300},
	}

	// While inside the protection window nothing may enter the formal check.
	if got := manager.SelectForFormalCheck([]map[string]any{good, bad}); len(got) != 0 {
		t.Fatalf("protected nodes must not enter the formal check, got %d", len(got))
	}

	goodFP := mustFingerprint(t, good)
	badFP := mustFingerprint(t, bad)
	at := base + 100
	var batch []PendingSample
	for i := range 5 {
		batch = append(batch, PendingSample{Fingerprint: goodFP, Sec: at + int64(i)*100, Delay: 120})
		batch = append(batch, PendingSample{Fingerprint: badFP, Sec: at + int64(i)*100, Delay: 0})
	}
	if err := store.AppendSamples(batch, at+1000); err != nil {
		t.Fatalf("AppendSamples: %v", err)
	}

	// Past the protection window the healthy node passes and the dead one is
	// marked for deletion.
	past := base + int64(ProtectionDuration.Seconds()) + 10
	clock.at = past

	got := manager.SelectForFormalCheck([]map[string]any{good, bad})
	if len(got) != 1 {
		t.Fatalf("expected exactly one candidate, got %d", len(got))
	}
	if got[0]["name"] != "good" {
		t.Fatalf("expected the healthy node, got %v", got[0]["name"])
	}
	// The candidate must be the stored original config, not this round's copy.
	if got[0]["password"] != "secret" {
		t.Fatalf("candidate config was not taken from the pool: %v", got[0]["password"])
	}

	counts, err := store.Counts(past)
	if err != nil {
		t.Fatalf("Counts: %v", err)
	}
	if counts.PendingDelete != 1 || counts.Pool != 1 || counts.Blacklisted != 0 {
		t.Fatalf("counts before finalisation = %+v, want pool 1 / pending 1 / blacklist 0", counts)
	}

	// Deletion is deferred until the formal check has finished.
	manager.EndFormalCheck()

	counts, err = store.Counts(past)
	if err != nil {
		t.Fatalf("Counts after finalisation: %v", err)
	}
	if counts.PendingDelete != 0 || counts.Pool != 1 || counts.Blacklisted != 1 {
		t.Fatalf("counts after finalisation = %+v, want pool 1 / pending 0 / blacklist 1", counts)
	}

	buckets, err := store.LoadAllBuckets(past)
	if err != nil {
		t.Fatalf("LoadAllBuckets: %v", err)
	}
	if len(buckets[badFP]) != 0 {
		t.Fatalf("deleted node kept its hourly aggregates: %+v", buckets[badFP])
	}
	raw, err := store.LoadRawSamples(badFP, past)
	if err != nil {
		t.Fatalf("LoadRawSamples: %v", err)
	}
	if len(raw) != 0 {
		t.Fatalf("deleted node kept %d raw samples", len(raw))
	}

	// The 7-day cooldown blocks the node from being re-added.
	added, known, cooling, err := store.Discover([]map[string]any{bad}, past)
	if err != nil {
		t.Fatalf("Discover during cooldown: %v", err)
	}
	if added != 0 || known != 0 || cooling != 1 {
		t.Fatalf("cooldown Discover = %d/%d/%d, want 0/0/1", added, known, cooling)
	}
}

// TestInvalidScoreIsNotDeleted covers plan §10.4/§13.12: "no valid score" (fewer
// than three tests) must never be treated as Score 0, so such a node is kept out
// of the formal check but stays in the pool with no deletion pending. This is also
// what stops a broken sampler from emptying the pool.
func TestInvalidScoreIsNotDeleted(t *testing.T) {
	store := newTestStore(t)
	base := alignedBase()
	clock := (&testClock{at: base}).install(t)

	node := testNode("thin", "thin.example.com", 443)
	if _, _, _, err := store.Discover([]map[string]any{node}, base); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	fingerprint := mustFingerprint(t, node)

	// A single result is below minScoreTests, so the node has Score -1.
	if err := store.AppendSamples([]PendingSample{{Fingerprint: fingerprint, Sec: base + 5, Delay: 120}}, base+5); err != nil {
		t.Fatalf("AppendSamples: %v", err)
	}

	past := base + int64(ProtectionDuration.Seconds()) + 10
	clock.at = past

	manager := &Manager{
		store:  store,
		queue:  NewQueue(store),
		health: config.Health{Enabled: true, FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 300},
	}
	if got := manager.SelectForFormalCheck([]map[string]any{node}); len(got) != 0 {
		t.Fatalf("a node without a usable score must not pass the filter, got %d", len(got))
	}

	var pending int
	var reason string
	if err := store.db.QueryRow(`SELECT pending_delete, pending_reason FROM node_pool WHERE fingerprint = ?`, fingerprint).
		Scan(&pending, &reason); err != nil {
		t.Fatalf("reading pool row: %v", err)
	}
	if pending != 0 {
		t.Fatalf("an invalid score must not mark the node for deletion (reason %q)", reason)
	}

	// Finalising the formal check must therefore delete nothing.
	manager.EndFormalCheck()
	counts, err := store.Counts(past)
	if err != nil {
		t.Fatalf("Counts: %v", err)
	}
	if counts.Pool != 1 || counts.Blacklisted != 0 {
		t.Fatalf("counts = %+v, want pool 1 / blacklist 0", counts)
	}

	// The empty-hour aggregate is gone (one sample cannot form a usable hour once
	// it expires), but the pool row and its history survive.
	entries, err := store.LoadPool()
	if err != nil {
		t.Fatalf("LoadPool: %v", err)
	}
	if len(entries) != 1 || entries[0].Node.Fingerprint != fingerprint {
		t.Fatalf("the node must stay in the pool: %+v", entries)
	}
}

// TestMedianZeroIsDeleted shows the delete rule that does apply: once a node has a
// valid score but never succeeded, it is marked and then removed.
func TestMedianZeroIsDeleted(t *testing.T) {
	store := newTestStore(t)
	base := alignedBase()
	clock := (&testClock{at: base}).install(t)

	node := testNode("dead", "dead.example.com", 443)
	if _, _, _, err := store.Discover([]map[string]any{node}, base); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	fingerprint := mustFingerprint(t, node)

	at := base + 100
	var batch []PendingSample
	for i := range 5 {
		batch = append(batch, PendingSample{Fingerprint: fingerprint, Sec: at + int64(i)*100, Delay: 0})
	}
	if err := store.AppendSamples(batch, at+1000); err != nil {
		t.Fatalf("AppendSamples: %v", err)
	}

	past := base + int64(ProtectionDuration.Seconds()) + 10
	clock.at = past

	manager := &Manager{
		store:  store,
		queue:  NewQueue(store),
		health: config.Health{Enabled: true, FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 300},
	}
	if got := manager.SelectForFormalCheck([]map[string]any{node}); len(got) != 0 {
		t.Fatalf("a node with Median 0 must not pass the filter, got %d", len(got))
	}

	var pending int
	var reason string
	if err := store.db.QueryRow(`SELECT pending_delete, pending_reason FROM node_pool WHERE fingerprint = ?`, fingerprint).
		Scan(&pending, &reason); err != nil {
		t.Fatalf("reading pending flags: %v", err)
	}
	if pending != 1 {
		t.Fatal("a node with a valid score but Median 0 must be marked for deletion")
	}
	if reason != "Median=0(无成功样本)" {
		t.Fatalf("pending reason = %q", reason)
	}

	manager.EndFormalCheck()
	counts, err := store.Counts(past)
	if err != nil {
		t.Fatalf("Counts: %v", err)
	}
	if counts.Pool != 0 || counts.Blacklisted != 1 {
		t.Fatalf("counts = %+v, want pool 0 / blacklist 1", counts)
	}
}

func TestQueueGraceHoldBackAndOutage(t *testing.T) {
	store := newTestStore(t)
	base := alignedBase()
	clock := (&testClock{at: base}).install(t)

	nodes := make([]map[string]any, 0, 5)
	for i := range 5 {
		nodes = append(nodes, testNode(fmt.Sprintf("n%d", i), fmt.Sprintf("n%d.example.com", i), 443))
	}
	if _, _, _, err := store.Discover(nodes, base); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	fingerprints := make([]string, 0, len(nodes))
	for _, node := range nodes {
		fingerprints = append(fingerprints, mustFingerprint(t, node))
	}

	// A failure inside the grace period is not evidence and must be dropped.
	queue := NewQueue(store)
	queue.Enqueue(fingerprints[0], 0)
	queue.Flush(true)
	if raw, err := store.LoadRawSamples(fingerprints[0], base); err != nil || len(raw) != 0 {
		t.Fatalf("grace period should drop a failure, got %d samples (err %v)", len(raw), err)
	}

	// Five nodes failing together within the cluster gap is one local outage.
	for i, fingerprint := range fingerprints {
		clock.at = base + 100 + int64(i)
		queue.Enqueue(fingerprint, 0)
	}

	// Nothing is written before the hold-back has elapsed.
	clock.at = base + 105
	queue.Flush(false)
	if raw, _ := store.LoadRawSamples(fingerprints[0], base+105); len(raw) != 0 {
		t.Fatalf("samples younger than the hold-back must not be written, got %d", len(raw))
	}

	// Once old enough, the whole cluster is recognised and discarded.
	clock.at = base + 140
	queue.Flush(false)
	for i, fingerprint := range fingerprints {
		raw, err := store.LoadRawSamples(fingerprint, base+140)
		if err != nil {
			t.Fatalf("LoadRawSamples: %v", err)
		}
		if len(raw) != 0 {
			t.Fatalf("node %d of the outage cluster was recorded (%d samples)", i, len(raw))
		}
	}

	// A lone failure is genuine evidence and is recorded.
	clock.at = base + 300
	queue.Enqueue(fingerprints[0], 0)
	clock.at = base + 400
	queue.Flush(false)
	raw, err := store.LoadRawSamples(fingerprints[0], base+400)
	if err != nil {
		t.Fatalf("LoadRawSamples: %v", err)
	}
	if len(raw) != 1 {
		t.Fatalf("a lone failure should be recorded, got %d samples", len(raw))
	}
	if raw[0].Delay != 0 {
		t.Fatalf("recorded delay = %d, want 0", raw[0].Delay)
	}
}

func TestBeginFormalCheckWaitsForInFlightRound(t *testing.T) {
	store := newTestStore(t)
	manager := &Manager{
		store:  store,
		queue:  NewQueue(store),
		health: config.Health{Enabled: true, FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 300},
		stopCh: make(chan struct{}),
		wakeCh: make(chan struct{}, 1),
	}

	cancelled := make(chan struct{})
	done := make(chan struct{})
	manager.mu.Lock()
	manager.roundCancel = func() { close(cancelled) }
	manager.roundDone = done
	manager.mu.Unlock()

	roundFinished := make(chan struct{})
	go func() {
		<-cancelled
		close(done)
		close(roundFinished)
	}()

	manager.BeginFormalCheck()

	select {
	case <-roundFinished:
	default:
		t.Fatal("BeginFormalCheck returned before the in-flight round finished")
	}
	manager.mu.Lock()
	formalActive := manager.formalActive
	manager.mu.Unlock()
	if !formalActive {
		t.Fatal("BeginFormalCheck must mark the module as busy")
	}

	manager.EndFormalCheck()
	manager.mu.Lock()
	formalActive = manager.formalActive
	manager.mu.Unlock()
	if formalActive {
		t.Fatal("EndFormalCheck must release the module")
	}
}

func TestRunRoundIsSuppressedDuringFormalCheck(t *testing.T) {
	store := newTestStore(t)
	manager := &Manager{
		store:   store,
		queue:   NewQueue(store),
		sampler: NewSampler(),
		health:  config.Health{Enabled: true, FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 300},
		stopCh:  make(chan struct{}),
		wakeCh:  make(chan struct{}, 1),
	}

	manager.mu.Lock()
	manager.formalActive = true
	manager.mu.Unlock()

	manager.runRound()
	if manager.rounds != 0 {
		t.Fatalf("a sampling round must not run during a formal check, rounds = %d", manager.rounds)
	}

	// With the pool empty a round completes without sampling anything and without
	// fetching subscriptions.
	manager.mu.Lock()
	manager.formalActive = false
	manager.mu.Unlock()
	manager.runRound()
	if manager.rounds != 1 {
		t.Fatalf("rounds = %d, want 1", manager.rounds)
	}
	if manager.lastRound.Sampled() != 0 {
		t.Fatalf("an empty pool must not produce samples, got %+v", manager.lastRound)
	}
}

// TestFormalCheckCannotPolluteThePool covers plan §6: the candidate configs handed
// to the pipeline are fresh decodes, so save.SaveConfig renaming a node or
// stripping its provenance cannot leak back into the pool.
func TestFormalCheckCannotPolluteThePool(t *testing.T) {
	store := newTestStore(t)
	base := alignedBase()
	clock := (&testClock{at: base}).install(t)

	node := testNode("original", "keep.example.com", 443)
	node["sub_url"] = "https://example.com/sub.txt"
	if _, _, _, err := store.Discover([]map[string]any{node}, base); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	fingerprint := mustFingerprint(t, node)

	at := base + 100
	var batch []PendingSample
	for i := range 5 {
		batch = append(batch, PendingSample{Fingerprint: fingerprint, Sec: at + int64(i)*100, Delay: 120})
	}
	if err := store.AppendSamples(batch, at+1000); err != nil {
		t.Fatalf("AppendSamples: %v", err)
	}

	past := base + int64(ProtectionDuration.Seconds()) + 10
	clock.at = past

	manager := &Manager{
		store:  store,
		queue:  NewQueue(store),
		health: config.Health{Enabled: true, FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 300},
	}
	got := manager.SelectForFormalCheck([]map[string]any{node})
	if len(got) != 1 {
		t.Fatalf("expected one candidate, got %d", len(got))
	}

	// Reproduce what save.SaveConfig does to a result: rename it and drop the
	// subscription provenance.
	got[0]["name"] = "renamed-by-saveconfig"
	got[0]["speed"] = 12345
	delete(got[0], "sub_url")

	entries, err := store.LoadPool()
	if err != nil {
		t.Fatalf("LoadPool: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("pool size = %d, want 1", len(entries))
	}
	stored := entries[0].Node
	if stored.Name != "original" {
		t.Fatalf("pool name was polluted: %q", stored.Name)
	}
	if stored.Config["name"] != "original" {
		t.Fatalf("pool config name was polluted: %v", stored.Config["name"])
	}
	if stored.Config["sub_url"] != "https://example.com/sub.txt" {
		t.Fatalf("pool config lost its provenance: %v", stored.Config["sub_url"])
	}
	if _, exists := stored.Config["speed"]; exists {
		t.Fatal("pool config picked up a runtime field from the pipeline")
	}
}

// TestFingerprintSchemeChangeRebuildsPool checks the mechanism that keeps stored
// fingerprints meaningful: a node_pool row is only valid for the field set that
// produced its key, so a change of definition wipes the pool instead of leaving
// mismatched rows behind.
func TestFingerprintSchemeChangeRebuildsPool(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	base := alignedBase()
	node := testNode("n", "a.example.com", 443)
	if _, _, _, err := store.Discover([]map[string]any{node}, base); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	// Pretend the rows were written under the previous definition.
	if _, err := store.db.Exec(`UPDATE schema_meta SET value = '1' WHERE key = 'fingerprint_scheme'`); err != nil {
		t.Fatalf("rewriting scheme: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()

	counts, err := reopened.Counts(base)
	if err != nil {
		t.Fatalf("Counts: %v", err)
	}
	if counts.Pool != 0 {
		t.Fatalf("pool should be rebuilt after a fingerprint scheme change, still has %d nodes", counts.Pool)
	}

	var scheme string
	if err := reopened.db.QueryRow(`SELECT value FROM schema_meta WHERE key = 'fingerprint_scheme'`).Scan(&scheme); err != nil {
		t.Fatalf("reading scheme: %v", err)
	}
	if scheme != "2" {
		t.Fatalf("fingerprint scheme = %q, want \"2\"", scheme)
	}
}

func TestOpenStoreMigratesAndReopens(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if _, _, _, err := store.Discover([]map[string]any{testNode("n", "a.example.com", 443)}, alignedBase()); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()

	var version string
	if err := reopened.db.QueryRow(`SELECT value FROM schema_meta WHERE key = 'version'`).Scan(&version); err != nil {
		t.Fatalf("reading schema version: %v", err)
	}
	if version != "2" {
		t.Fatalf("schema version = %q, want \"2\"", version)
	}
	entries, err := reopened.LoadPool()
	if err != nil {
		t.Fatalf("LoadPool after reopen: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("pool survived reopen with %d nodes, want 1", len(entries))
	}
}

func TestPruneKeepsRetentionWindow(t *testing.T) {
	store := newTestStore(t)
	base := alignedBase()
	node := testNode("n", "a.example.com", 443)
	if _, _, _, err := store.Discover([]map[string]any{node}, base); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	fingerprint := mustFingerprint(t, node)
	if err := store.AppendSamples([]PendingSample{{Fingerprint: fingerprint, Sec: base, Delay: 100}}, base); err != nil {
		t.Fatalf("AppendSamples: %v", err)
	}

	// Nothing is old enough yet.
	if samples, hours, err := store.Prune(base + 60); err != nil || samples != 0 || hours != 0 {
		t.Fatalf("Prune too early = %d/%d, %v; want 0/0", samples, hours, err)
	}
	// Well past the retention windows both the raw sample and the hour go.
	if samples, hours, err := store.Prune(base + 8*24*60*60); err != nil || samples != 1 || hours != 1 {
		t.Fatalf("Prune = %d/%d, %v; want 1/1", samples, hours, err)
	}
}
