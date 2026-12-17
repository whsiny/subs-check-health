package health

import (
	"testing"

	"github.com/beck-8/subs-check/config"
)

// TestPrefilterNewNodes checks that only newly discovered nodes are alive-probed
// and that only passing ones enter the pool; existing pool rows bypass the probe.
func TestPrefilterNewNodes(t *testing.T) {
	store := newTestStore(t)
	base := alignedBase()
	existing := testNode("existing", "existing.example.com", 443)
	if _, _, _, err := store.Discover([]map[string]any{existing}, base); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	oldChecker := aliveCheck
	t.Cleanup(func() { aliveCheck = oldChecker })
	aliveCheck = func(node map[string]any) bool {
		return node["name"] == "alive"
	}

	previousOutput := config.GlobalConfig.OutputDir
	config.GlobalConfig.OutputDir = t.TempDir()
	t.Cleanup(func() { config.GlobalConfig.OutputDir = previousOutput })

	alive := testNode("alive", "alive.example.com", 443)
	dead := testNode("dead", "dead.example.com", 443)
	manager := &Manager{
		store:  store,
		queue:  NewQueue(store),
		health: config.Health{Enabled: true, FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 300},
	}

	manager.SelectForFormalCheck([]map[string]any{existing, alive, dead})

	counts, err := store.Counts(now())
	if err != nil {
		t.Fatalf("Counts: %v", err)
	}
	if counts.Pool != 2 {
		t.Fatalf("pool size = %d, want 2 (existing + alive only)", counts.Pool)
	}
	entries, err := store.LoadPoolAll()
	if err != nil {
		t.Fatalf("LoadPoolAll: %v", err)
	}
	names := make(map[string]bool, len(entries))
	for _, entry := range entries {
		names[entry.Node.Name] = true
	}
	if !names["existing"] || !names["alive"] {
		t.Fatalf("expected existing+alive in pool, got %v", names)
	}
	if names["dead"] {
		t.Fatal("dead node must not enter the pool")
	}
}
