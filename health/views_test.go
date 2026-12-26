package health

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/beck-8/subs-check/config"
)

func testViews() []NodeView {
	views := []NodeView{
		{Name: "good-node", Protocol: "vmess", Server: "a.example.com", Port: "443",
			Cost: 320, Score: 90, MedianMs: 100, Availability: 1, Tests: 5, Decision: "keep"},
		{Name: "low-node", Protocol: "ss", Server: "b.example.com", Port: "8443",
			Cost: 450, Score: 40, MedianMs: 200, Availability: 0.5, Tests: 5, Decision: "delete"},
		{Name: "no-score", Protocol: "trojan", Server: "c.example.com", Port: "443",
			Cost: -1, Score: -1, MedianMs: 0, Availability: 0, Tests: 1, Protected: true, Decision: "excluded"},
	}
	sortViews(views)
	return views
}

// TestSortViewsOrdersByCostThenMedianScoreNameAndAddress pins the list ordering:
// Cost ascending, then Median ascending, Score descending, Name ascending and
// address ascending; nodes without a valid Cost sink to the end.
func TestSortViewsOrdersByCostThenMedianScoreNameAndAddress(t *testing.T) {
	views := []NodeView{
		{Name: "no-cost", Cost: -1, MedianMs: 1, Score: 100, Server: "n", Port: "1"},
		{Name: "cost-450", Cost: 450, MedianMs: 50, Score: 100, Server: "d", Port: "1"},
		{Name: "cost-320-slow", Cost: 320, MedianMs: 200, Score: 95, Server: "c", Port: "1"},
		{Name: "same", Cost: 320, MedianMs: 100, Score: 90, Server: "z", Port: "1"},
		{Name: "same", Cost: 320, MedianMs: 100, Score: 90, Server: "a", Port: "1"},
		{Name: "cost-320-score-80", Cost: 320, MedianMs: 100, Score: 80, Server: "b", Port: "1"},
		{Name: "cost-301", Cost: 301, MedianMs: 500, Score: 10, Server: "a", Port: "1"},
	}
	sortViews(views)

	want := []string{
		"cost-301|a",
		"same|a",
		"same|z",
		"cost-320-score-80|b",
		"cost-320-slow|c",
		"cost-450|d",
		"no-cost|n",
	}
	got := identitiesOf(views)
	for i, identity := range want {
		if got[i] != identity {
			t.Fatalf("position %d = %q, want %q (order: %v)", i, got[i], identity, got)
		}
	}
}

func identitiesOf(views []NodeView) []string {
	identities := make([]string, 0, len(views))
	for _, v := range views {
		identities = append(identities, fmt.Sprintf("%s|%s", v.Name, v.Server))
	}
	return identities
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

	if ListFileName != "health-nodes.txt" {
		t.Fatalf("ListFileName = %q, want health-nodes.txt", ListFileName)
	}
	text := string(renderHealthList(views, healthCfg, 1_800_000_000))
	for _, want := range []string{
		"健康度评分列表", "filter_mode=both min_score=60 max_latency=300ms",
		"good-node", "low-node", "no-score", "n/a",
		"保护期内", "待删除", "通过筛选",
		"good-node [Cost:320] [Score:90] [Median:100ms] [Tests:5] [Avail:100.0%] [Status:通过筛选] [Protocol:vmess] [Server:a.example.com:443]",
		"no-score [Cost:n/a] [Score:n/a]",
		"Cost 升序",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("list missing %q\n%s", want, text)
		}
	}
	if strings.Index(text, "good-node ") > strings.Index(text, "low-node ") ||
		strings.Index(text, "low-node ") > strings.Index(text, "no-score ") {
		t.Fatalf("rows not ordered by Cost ascending with invalid last:\n%s", text)
	}
	// The view deliberately carries no credential fields; only the untrusted node
	// name could contain the word, and that is the subscription's own text.
	if strings.Contains(text, "uuid=") {
		t.Fatalf("list leaked a credential field:\n%s", text)
	}
}

// TestSummarizeCostBands pins the four Cost bands and the optional invalid count.
func TestSummarizeCostBands(t *testing.T) {
	views := []NodeView{
		{Cost: 0}, {Cost: 300}, // ≤300
		{Cost: 300.1}, {Cost: 500}, // 301-500
		{Cost: 500.1}, {Cost: 799.9}, // 501-799
		{Cost: 800}, // ≥800
		{Cost: -1},
	}
	bands := summarizeCostBands(views)
	if bands.LE300 != 2 || bands.B301_500 != 2 || bands.B501_799 != 2 ||
		bands.GE800 != 1 || bands.Invalid != 1 {
		t.Fatalf("cost bands = %+v", bands)
	}
	if got := bands.String(); got != "Cost[≤300:2 301-500:2 501-799:2 ≥800:1 无效:1]" {
		t.Fatalf("cost band text = %q", got)
	}
	withoutInvalid := summarizeCostBands([]NodeView{{Cost: 320}})
	if got := withoutInvalid.String(); got != "Cost[≤300:0 301-500:1 501-799:0 ≥800:0]" {
		t.Fatalf("invalid count must be hidden when zero, got %q", got)
	}
}

// TestOverviewResponseShowsServerWithoutPort checks the health page payload:
// the server is shown for identification, while port remains hidden.
func TestOverviewResponseShowsServerWithoutPort(t *testing.T) {
	store := newTestStore(t)
	base := alignedBase()
	(&testClock{at: base}).install(t)
	node := testNode("overview-node", "secret.example.com", 443)
	if _, _, _, err := store.Discover([]map[string]any{node}, base); err != nil {
		t.Fatalf("Discover: %v", err)
	}
	fingerprint := mustFingerprint(t, node)
	if err := store.AppendSamples([]PendingSample{
		{Fingerprint: fingerprint, Sec: base, Delay: 80},
		{Fingerprint: fingerprint, Sec: base + 10, Delay: 120},
		{Fingerprint: fingerprint, Sec: base + 20, Delay: 100},
	}, base+20); err != nil {
		t.Fatalf("AppendSamples: %v", err)
	}
	manager := &Manager{
		store:  store,
		queue:  NewQueue(store),
		health: config.Health{Enabled: true, FilterMode: config.HealthFilterBoth, MinScore: 60, MaxLatency: 300},
	}
	resp, err := manager.OverviewResponse()
	if err != nil {
		t.Fatalf("OverviewResponse: %v", err)
	}
	if !resp.Enabled || len(resp.Nodes) != 1 || resp.Nodes[0].Name != "overview-node" {
		t.Fatalf("unexpected overview payload: %+v", resp)
	}
	if resp.Pool.Nodes != 1 || resp.Pool.NewNodes != 1 {
		t.Fatalf("pool summary = %+v, want 1 node and 1 new node", resp.Pool)
	}
	if resp.Nodes[0].Server != "secret.example.com" {
		t.Fatalf("server = %q, want secret.example.com", resp.Nodes[0].Server)
	}
	if resp.Nodes[0].MinMs != 80 || resp.Nodes[0].MaxMs != 120 {
		t.Fatalf("delay range = %d..%d, want 80..120", resp.Nodes[0].MinMs, resp.Nodes[0].MaxMs)
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal overview: %v", err)
	}
	if !strings.Contains(string(raw), `"server":"secret.example.com"`) || strings.Contains(string(raw), `"port"`) {
		t.Fatalf("overview server/port fields are wrong: %s", raw)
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
