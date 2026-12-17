package health

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/beck-8/subs-check/config"
	"github.com/beck-8/subs-check/utils"
)

// TestDisabledModuleIsInert covers plan §12: with health.enabled false there is no
// manager, no database file, and the formal-check gate is an identity function, so
// the pipeline sees exactly what de-duplication produced.
func TestDisabledModuleIsInert(t *testing.T) {
	dir := t.TempDir()
	utils.SetCacheDir(filepath.Join(dir, "config.yaml"))
	SetCurrent(nil)

	manager, err := Open(config.Health{Enabled: false})
	if err != nil {
		t.Fatalf("Open(disabled) returned an error: %v", err)
	}
	if manager != nil {
		t.Fatal("Open(disabled) must return a nil manager")
	}
	if _, err := os.Stat(filepath.Join(utils.CacheDir(), DBFileName)); !os.IsNotExist(err) {
		t.Fatalf("the disabled module must not create a database (stat err = %v)", err)
	}

	in := []map[string]any{
		{"name": "weak", "type": "ss", "server": "weak.example.com", "port": 443},
		{"name": "strong", "type": "ss", "server": "strong.example.com", "port": 443},
	}
	out := FilterForFormalCheck(in)
	if len(out) != len(in) {
		t.Fatalf("the disabled gate changed the node count: %d -> %d", len(in), len(out))
	}
	for i := range in {
		if out[i]["name"] != in[i]["name"] {
			t.Fatalf("the disabled gate reordered or replaced nodes: %v", out)
		}
	}
}

// TestDisabledFilterForFormalCheckReturnsInputSlice checks the gate hands back the
// very same slice, not a copy, so the default path allocates nothing new.
func TestDisabledFilterForFormalCheckReturnsInputSlice(t *testing.T) {
	SetCurrent(nil)
	in := []map[string]any{{"name": "a"}}
	out := FilterForFormalCheck(in)
	if len(out) != 1 {
		t.Fatalf("unexpected output length %d", len(out))
	}
	out[0]["mutated"] = true
	if in[0]["mutated"] != true {
		t.Fatal("the disabled gate must return the same slice it was given")
	}
}

// TestEnabledModuleCreatesDatabaseAndCloses checks the enabled path opens the
// database inside the private cache dir and releases it again.
func TestEnabledModuleCreatesDatabaseAndCloses(t *testing.T) {
	dir := t.TempDir()
	utils.SetCacheDir(filepath.Join(dir, "config.yaml"))
	SetCurrent(nil)

	manager, err := Open(config.Health{Enabled: true, FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 300})
	if err != nil {
		t.Fatalf("Open(enabled): %v", err)
	}
	if manager == nil {
		t.Fatal("Open(enabled) must return a manager")
	}
	defer func() {
		manager.Close()
		SetCurrent(nil)
	}()

	if _, err := os.Stat(filepath.Join(utils.CacheDir(), DBFileName)); err != nil {
		t.Fatalf("the enabled module must create its database: %v", err)
	}

	status := manager.Status()
	if !status.Enabled {
		t.Fatal("Status must report the module as enabled")
	}
	if status.FilterMode != config.HealthFilterBoth || status.MinScore != 60 || status.MaxLatency != 300 {
		t.Fatalf("Status reported the wrong configuration: %+v", status)
	}
}
