package health

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/beck-8/subs-check/config"
)

func testViews() []NodeView {
	views := []NodeView{
		{Name: "good-node", Protocol: "vmess", Server: "a.example.com", Port: "443",
			Score: 90, MedianMs: 100, Availability: 1, Tests: 5, Decision: "keep"},
		{Name: "low-node", Protocol: "ss", Server: "b.example.com", Port: "8443",
			Score: 40, MedianMs: 200, Availability: 0.5, Tests: 5, Decision: "delete"},
		{Name: "no-score", Protocol: "trojan", Server: "c.example.com", Port: "443",
			Score: -1, MedianMs: 0, Availability: 0, Tests: 1, Protected: true, Decision: "excluded"},
	}
	sortViews(views)
	return views
}

// TestSortViewsOrdersByScoreThenMedian pins the list ordering: best score first,
// lower median next, and nodes without a valid score at the end.
func TestSortViewsOrdersByScoreThenMedian(t *testing.T) {
	views := []NodeView{
		{Name: "no-score", Score: -1, MedianMs: 0},
		{Name: "slow-90", Score: 90, MedianMs: 220},
		{Name: "fast-90", Score: 90, MedianMs: 80},
		{Name: "score-80", Score: 80, MedianMs: 50},
	}
	sortViews(views)

	want := []string{"fast-90", "slow-90", "score-80", "no-score"}
	for i, name := range want {
		if views[i].Name != name {
			t.Fatalf("position %d = %q, want %q (order: %v)", i, views[i].Name, name, namesOf(views))
		}
	}
}

func namesOf(views []NodeView) []string {
	names := make([]string, 0, len(views))
	for _, v := range views {
		names = append(names, v.Name)
	}
	return names
}

// TestSummarizeViews checks the histogram and lifecycle counts.
func TestSummarizeViews(t *testing.T) {
	s := summarizeViews(testViews())
	if s.Total != 3 || s.Protected != 1 || s.Pass != 1 || s.Excluded != 1 || s.PendingDelete != 1 {
		t.Fatalf("lifecycle counts = %+v", s)
	}
	if s.NoScore != 1 || s.B90 != 1 || s.B40 != 1 || s.Below != 0 {
		t.Fatalf("score buckets = %+v", s)
	}
}

// TestRenderHealthList covers the list file: header, per-node rows, n/a for an
// invalid score, and the absence of any credential in the output.
func TestRenderHealthList(t *testing.T) {
	views := testViews()
	healthCfg := config.Health{FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 300}

	text := string(renderHealthList(views, healthCfg, 1_800_000_000))
	for _, want := range []string{
		"健康度评分列表", "filter_mode=both min_score=60 max_latency=300ms",
		"good-node", "low-node", "no-score", "n/a",
		"保护期内", "待删除", "通过筛选",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("list missing %q\n%s", want, text)
		}
	}
	// The view deliberately carries no credential fields; only the untrusted node
	// name could contain the word, and that is the subscription's own text.
	if strings.Contains(text, "uuid=") {
		t.Fatalf("list leaked a credential field:\n%s", text)
	}
}

// TestRefreshHealthViewsWritesListFile checks the end-to-end generation: a real
// store, a scored node, and the file landing in the configured output directory.
func TestRefreshHealthViewsWritesListFile(t *testing.T) {
	store := newTestStore(t)
	base := alignedBase()
	node := testNode("list-node", "list.example.com", 443)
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

	previous := config.GlobalConfig.OutputDir
	config.GlobalConfig.OutputDir = t.TempDir()
	t.Cleanup(func() { config.GlobalConfig.OutputDir = previous })

	manager := &Manager{
		store:  store,
		queue:  NewQueue(store),
		health: config.Health{Enabled: true, FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 300},
	}
	past := base + int64(ProtectionDuration.Seconds()) + 10
	manager.refreshHealthViews(past)

	path := filepath.Join(config.GlobalConfig.OutputDir, ListFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("list file not written: %v", err)
	}
	text := string(data)
	if !strings.Contains(text, "list-node") || !strings.Contains(text, "list.example.com:443") {
		t.Fatalf("list file missing the node:\n%s", text)
	}
	if !strings.Contains(text, "通过筛选") && !strings.Contains(text, "未通过筛选") {
		t.Fatalf("list file missing a state label:\n%s", text)
	}
}

// TestNodesResponse checks the API payload shape.
func TestNodesResponse(t *testing.T) {
	store := newTestStore(t)
	base := alignedBase()
	node := testNode("api-node", "api.example.com", 443)
	if _, _, _, err := store.Discover([]map[string]any{node}, base); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	fingerprint := mustFingerprint(t, node)
	if err := store.AppendSamples([]PendingSample{{Fingerprint: fingerprint, Sec: base + 10, Delay: 150}}, base+10); err != nil {
		t.Fatalf("AppendSamples: %v", err)
	}

	manager := &Manager{
		store:  store,
		queue:  NewQueue(store),
		health: config.Health{Enabled: true, FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 300},
	}
	resp, err := manager.NodesResponse()
	if err != nil {
		t.Fatalf("NodesResponse: %v", err)
	}
	if !resp.Enabled || len(resp.Nodes) != 1 || resp.Nodes[0].Name != "api-node" {
		t.Fatalf("unexpected payload: %+v", resp)
	}
	if resp.Nodes[0].Score != -1 || resp.Summary.NoScore != 1 {
		t.Fatalf("expected an invalid score for a single sample, got %+v", resp.Nodes[0])
	}
	if resp.Thresholds.FilterMode != config.HealthFilterBoth || resp.Thresholds.MinScore != 60 {
		t.Fatalf("thresholds not reported: %+v", resp.Thresholds)
	}
	if resp.Nodes[0].Decision != "excluded" {
		t.Fatalf("decision = %q, want excluded (protected or no valid score)", resp.Nodes[0].Decision)
	}
}

// TestAllViewsIncludesPendingDelete checks that the list can show nodes already
// flagged for removal, which LoadPool hides on purpose.
func TestAllViewsIncludesPendingDelete(t *testing.T) {
	store := newTestStore(t)
	base := alignedBase()
	node := testNode("pending-node", "pending.example.com", 443)
	if _, _, _, err := store.Discover([]map[string]any{node}, base); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	fingerprint := mustFingerprint(t, node)
	if err := store.MarkPendingDelete([]string{fingerprint}, "Score=0", base+10); err != nil {
		t.Fatalf("MarkPendingDelete: %v", err)
	}

	manager := &Manager{
		store:  store,
		queue:  NewQueue(store),
		health: config.Health{Enabled: true, FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 300},
	}
	views, err := manager.allViews(base + 10)
	if err != nil {
		t.Fatalf("allViews: %v", err)
	}
	if len(views) != 1 || views[0].Decision != "delete" {
		t.Fatalf("pending_delete row not surfaced: %+v", views)
	}
	if views[0].Status() != "pending_delete" {
		t.Fatalf("status = %q, want pending_delete", views[0].Status())
	}
}
