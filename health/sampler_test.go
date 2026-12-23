package health

import (
	"context"
	"testing"
	"time"

	"github.com/beck-8/subs-check/config"
)

func TestSampleIntervalIsTenMinutes(t *testing.T) {
	if SampleInterval != 10*time.Minute {
		t.Fatalf("SampleInterval = %v, want 10m", SampleInterval)
	}
}

// TestCandidatesRespectNodeType covers a gap that only appears with a populated
// pool: subscription parsing applies the node-type gate while reading a
// subscription, so a node that entered the pool under a wider setting would
// otherwise stay eligible forever and bypass a later narrowing of node-type.
func TestCandidatesRespectNodeType(t *testing.T) {
	store := newTestStore(t)
	base := alignedBase()
	clock := (&testClock{at: base}).install(t)

	ss := testNode("ss-node", "ss.example.com", 443)
	vmess := map[string]any{
		"name":   "vmess-node",
		"type":   "vmess",
		"server": "vmess.example.com",
		"port":   443,
		"uuid":   "11111111-2222-3333-4444-555555555555",
	}
	if _, _, _, err := store.Discover([]map[string]any{ss, vmess}, base); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	at := base + 100
	var batch []PendingSample
	for _, node := range []map[string]any{ss, vmess} {
		fingerprint := mustFingerprint(t, node)
		for i := range 5 {
			batch = append(batch, PendingSample{Fingerprint: fingerprint, Sec: at + int64(i)*100, Delay: 120})
		}
	}
	if err := store.AppendSamples(batch, at+1000); err != nil {
		t.Fatalf("AppendSamples: %v", err)
	}

	past := base + int64(ProtectionDuration.Seconds()) + 10
	clock.at = past

	previous := config.GlobalConfig.NodeType
	t.Cleanup(func() { config.GlobalConfig.NodeType = previous })

	manager := &Manager{
		store:  store,
		queue:  NewQueue(store),
		health: config.Health{Enabled: true, FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 300},
	}

	// Without a node-type restriction both pooled nodes are eligible.
	config.GlobalConfig.NodeType = nil
	if got := manager.SelectForFormalCheck([]map[string]any{ss, vmess}); len(got) != 2 {
		t.Fatalf("expected 2 candidates with no node-type restriction, got %d", len(got))
	}

	// Narrowing node-type must also exclude the already-pooled ss node.
	config.GlobalConfig.NodeType = []string{"vmess"}
	got := manager.SelectForFormalCheck([]map[string]any{ss, vmess})
	if len(got) != 1 {
		t.Fatalf("expected 1 candidate after narrowing node-type, got %d", len(got))
	}
	if got[0]["name"] != "vmess-node" {
		t.Fatalf("wrong candidate survived the node-type gate: %v", got[0]["name"])
	}
}

// TestClassifyAfterRoundDropsPostCancelResults covers the cancellation boundary:
// a probe that finishes after the round was cancelled must not be recorded, so
// nothing produced after the cancel signal can be flushed during a formal check.
func TestClassifyAfterRoundDropsPostCancelResults(t *testing.T) {
	live := context.Background()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	cases := []struct {
		name string
		ctx  context.Context
		in   ProbeResult
		want ProbeKind
	}{
		{"success survives a live round", live, ProbeResult{Kind: ProbeOK, Delay: 120}, ProbeOK},
		{"failure survives a live round", live, ProbeResult{Kind: ProbeFailed}, ProbeFailed},
		{"success after cancel is dropped", cancelled, ProbeResult{Kind: ProbeOK, Delay: 120}, ProbeCancelled},
		{"failure after cancel is dropped", cancelled, ProbeResult{Kind: ProbeFailed}, ProbeCancelled},
		{"invalid config after cancel is dropped", cancelled, ProbeResult{Kind: ProbeInvalidConfig}, ProbeCancelled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyAfterRound(tc.ctx, tc.in); got.Kind != tc.want {
				t.Fatalf("classifyAfterRound = %v, want %v", got.Kind, tc.want)
			}
		})
	}
}

// TestCancelledRoundRecordsNothing checks the whole round end to end: with an
// already-cancelled context nothing is written to the sample store.
func TestCancelledRoundRecordsNothing(t *testing.T) {
	store := newTestStore(t)
	base := alignedBase()
	node := testNode("n", "n.example.com", 443)
	if _, _, _, err := store.Discover([]map[string]any{node}, base); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	fingerprint := mustFingerprint(t, node)

	queue := NewQueue(store)
	entries := []PoolEntry{{Node: Node{Fingerprint: fingerprint, Config: node}}}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	outcome := NewSampler().Sample(ctx, entries, queue)
	if outcome.Sampled() != 0 {
		t.Fatalf("a cancelled round must not report usable samples: %+v", outcome)
	}
	// Drain anything that might have been queued, then confirm nothing landed.
	queue.Flush(true)
	raw, err := store.LoadRawSamples(fingerprint, base)
	if err != nil {
		t.Fatalf("LoadRawSamples: %v", err)
	}
	if len(raw) != 0 {
		t.Fatalf("a cancelled round wrote %d samples", len(raw))
	}
}
