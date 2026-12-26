package health

import (
	"cmp"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/beck-8/subs-check/config"
	"github.com/beck-8/subs-check/utils"
)

// ListFileName is the per-node health list written into the output directory on
// every scoring pass. Its exposure level matches all.yaml (plain file on the
// HTTP file service), so it carries no secrets: node names, host:port and
// scores only — never passwords, UUIDs or the original config.
const ListFileName = "health-nodes.txt"

// NodeView is a read-only per-node health snapshot for the list file and the
// /api/health/nodes endpoint.
type NodeView struct {
	Name         string  `json:"name"`
	Protocol     string  `json:"protocol"`
	Server       string  `json:"server"`
	Port         string  `json:"port"`
	Score        int     `json:"score"`        // -1 = 7 天内有效样本不足 3 次
	MedianMs     int     `json:"median_ms"`    // 0 = 没有成功样本
	MinMs        int     `json:"min_ms"`       // 0 = 没有成功样本
	MaxMs        int     `json:"max_ms"`       // 0 = 没有成功样本
	Availability float64 `json:"availability"` // 0-1
	Tests        int     `json:"tests"`        // 7 天窗口内的探测次数
	Cost         float64 `json:"cost"`         // Bettbox Cost；-1 = 无有效评分/无成功样本
	Protected    bool    `json:"protected"`    // 仍处于 3 天保护期
	Decision     string  `json:"decision"`     // keep | excluded | delete
}

// decisionToken maps a Decision to its stable token.
func decisionToken(d Decision) string {
	switch d {
	case DecisionKeep:
		return "keep"
	case DecisionDelete:
		return "delete"
	default:
		return "excluded"
	}
}

// Status renders the human-facing state of a node.
func (v NodeView) Status() string {
	if v.Decision == "delete" {
		// A row already queued for removal reads as pending_delete even while it
		// still sits inside its protection window.
		return "pending_delete"
	}
	if v.Protected {
		return "protected"
	}
	switch v.Decision {
	case "keep":
		return "pass"
	case "delete":
		return "pending_delete"
	default:
		return "excluded"
	}
}

// statusText is the Chinese legend used in the list file.
var statusText = map[string]string{
	"protected":      "保护期内",
	"pass":           "通过筛选",
	"excluded":       "未通过筛选",
	"pending_delete": "待删除",
}

// cleanName collapses whitespace and caps the length, so a subscription remark
// cannot break the fixed-width table in the list file.
func cleanName(name string, limit int) string {
	collapsed := strings.Join(strings.Fields(name), " ")
	runes := []rune(collapsed)
	if len(runes) <= limit {
		return collapsed
	}
	return string(runes[:limit]) + "…"
}

// joinHostPort renders the endpoint text. Bare IPv6 literals get brackets.
func joinHostPort(v NodeView) string {
	if strings.Contains(v.Server, ":") && !strings.HasPrefix(v.Server, "[") {
		return "[" + v.Server + "]:" + v.Port
	}
	return v.Server + ":" + v.Port
}

// sortViews orders by Cost ascending, then Median ascending, Score descending,
// Name ascending and address ascending. Nodes without a valid Cost (-1) sink to
// the end; the remaining keys make the order deterministic.
func sortViews(views []NodeView) {
	slices.SortStableFunc(views, func(a, b NodeView) int {
		aValid, bValid := validCost(a.Cost), validCost(b.Cost)
		if aValid != bValid {
			if aValid {
				return -1
			}
			return 1
		}
		var costCmp int
		if aValid {
			costCmp = cmp.Compare(a.Cost, b.Cost)
		}
		return cmp.Or(
			costCmp,
			cmp.Compare(a.MedianMs, b.MedianMs),
			cmp.Compare(b.Score, a.Score),
			strings.Compare(a.Name, b.Name),
			strings.Compare(joinHostPort(a), joinHostPort(b)),
		)
	})
}

// validCost reports whether a Cost can take part in the ranking. The view layer
// uses -1 for "no valid Cost"; NaN and +Inf are rejected here as well so a
// directly constructed NodeView cannot poison the order.
func validCost(cost float64) bool {
	return cost >= 0 && !math.IsInf(cost, 1)
}

// ViewSummary aggregates the node views for logs and the API.
type ViewSummary struct {
	Total         int `json:"total"`
	Protected     int `json:"protected"`
	Pass          int `json:"pass"`
	Excluded      int `json:"excluded"`
	PendingDelete int `json:"pending_delete"`
	NoScore       int `json:"no_score"` // Score == -1
	B90           int `json:"s90"`
	B80           int `json:"s80"`
	B70           int `json:"s70"`
	B60           int `json:"s60"`
	B40           int `json:"s40"`
	Below         int `json:"below"`
}

// summarizeViews buckets valid scores and counts the lifecycle states.
func summarizeViews(views []NodeView) ViewSummary {
	var s ViewSummary
	s.Total = len(views)
	for _, v := range views {
		if v.Protected {
			s.Protected++
		}
		switch v.Decision {
		case "keep":
			s.Pass++
		case "delete":
			s.PendingDelete++
		default:
			s.Excluded++
		}
		switch {
		case v.Score < 0:
			s.NoScore++
		case v.Score >= 90:
			s.B90++
		case v.Score >= 80:
			s.B80++
		case v.Score >= 70:
			s.B70++
		case v.Score >= 60:
			s.B60++
		case v.Score >= 40:
			s.B40++
		default:
			s.Below++
		}
	}
	return s
}

// formatListCost renders a Cost value with at most one decimal, dropping a
// trailing ".0" so integer costs read like the documented examples.
func formatListCost(cost float64) string {
	text := strconv.FormatFloat(cost, 'f', 1, 64)
	return strings.TrimSuffix(text, ".0")
}

// renderHealthList produces the whole health-nodes.txt content.
func renderHealthList(views []NodeView, health config.Health, at int64) []byte {
	s := summarizeViews(views)
	var b strings.Builder

	fmt.Fprintf(&b, "# subs-check 健康度评分列表（每轮采样与每次正式检测后自动覆盖生成）\n")
	fmt.Fprintf(&b, "# 生成时间: %s (unix=%d)\n", time.Unix(at, 0).Format("2006-01-02 15:04:05"), at)
	fmt.Fprintf(&b, "# 阈值: filter_mode=%s min_score=%d max_latency=%dms max_cost=%d min_tests=%d\n",
		health.FilterMode, health.MinScore, health.MaxLatency, health.MaxCost, health.MinTests)
	fmt.Fprintf(&b, "# 节点: 总数=%d 保护期内=%d 通过=%d 排除=%d 待删除=%d 无有效评分=%d\n",
		s.Total, s.Protected, s.Pass, s.Excluded, s.PendingDelete, s.NoScore)
	fmt.Fprintf(&b, "# 状态: protected=3天保护期内(不参与正式检测,不删除) pass=通过筛选 excluded=未通过而排除 pending_delete=已标记待删除\n")
	fmt.Fprintf(&b, "# 排序: Cost 升序（无效 Cost 置后）；Median 升序；Score 降序；Name 升序；节点地址升序\n")
	fmt.Fprintf(&b, "# 格式: 节点名称 [Cost:...] [Score:...] [Median:...] [Tests:...] [Avail:...] [Status:...] [Protocol:...] [Server:...]\n")
	fmt.Fprintf(&b, "# Score=n/a 表示 7 天内有效样本不足 3 次（只排除不删除）\n")
	fmt.Fprintf(&b, "# Cost: Bettbox Cost=(Median+100)/(Score/100)^2；n/a 表示没有有效评分或没有成功样本\n")

	for _, v := range views {
		score := strconv.Itoa(v.Score)
		if v.Score < 0 {
			score = "n/a"
		}
		cost := "n/a"
		if v.Cost >= 0 {
			cost = formatListCost(v.Cost)
		}
		name := cleanName(v.Name, 64)
		if name == "" {
			name = "(未命名)"
		}
		fmt.Fprintf(&b, "%s [Cost:%s] [Score:%s] [Median:%dms] [Tests:%d] [Avail:%.1f%%] [Status:%s] [Protocol:%s] [Server:%s]\n",
			name, cost, score, v.MedianMs, v.Tests, v.Availability*100,
			viewStatusText(v), v.Protocol, joinHostPort(v))
	}
	return []byte(b.String())
}

// viewStatusText maps the status token to its Chinese legend (falls back to the
// token itself so the file never shows an unknown blank).
func viewStatusText(v NodeView) string {
	if text, ok := statusText[v.Status()]; ok {
		return text
	}
	return v.Status()
}

// defaultListPath mirrors save/method/local.go: the configured output dir, or
// <executable dir>/output. save cannot be imported from here (import cycle).
func defaultListPath() string {
	dir := config.GlobalConfig.OutputDir
	if dir == "" {
		dir = filepath.Join(utils.GetExecutablePath(), "output")
	}
	return filepath.Join(dir, ListFileName)
}

// writeListFile stores the list. Direct os.WriteFile with 0644 matches the
// project's other output files and keeps them readable on the host bind mount.
func writeListFile(path string, views []NodeView, health config.Health, at int64) error {
	if path == "" || len(views) == 0 {
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, renderHealthList(views, health, at), 0o644); err != nil {
		return err
	}
	return nil
}

type thresholdsJSON struct {
	FilterMode string `json:"filter_mode"`
	MinScore   int    `json:"min_score"`
	MaxLatency int    `json:"max_latency"`
	MaxCost    int    `json:"max_cost"`
	MinTests   int    `json:"min_tests"`
}

// NodesResponse is the payload of GET /api/health/nodes.
type NodesResponse struct {
	Enabled     bool           `json:"enabled"`
	UpdatedAt   int64          `json:"updated_at"`
	UpdatedText string         `json:"updated_at_text"`
	Thresholds  thresholdsJSON `json:"thresholds"`
	Summary     ViewSummary    `json:"summary"`
	Nodes       []NodeView     `json:"nodes"`
}

// allViews builds a sorted per-node snapshot from the database. It reads every
// pool row, including the ones already flagged pending_delete, so the list can
// show what is queued for removal. Stats are recomputed from the stored hourly
// buckets, exactly like scoring does.
func (m *Manager) allViews(at int64) ([]NodeView, error) {
	entries, err := m.store.LoadPoolAll()
	if err != nil {
		return nil, err
	}
	buckets, err := m.store.LoadAllBuckets(at)
	if err != nil {
		return nil, err
	}
	firstBuckets, err := m.store.LoadAllFirstBuckets(at)
	if err != nil {
		return nil, err
	}

	views := make([]NodeView, 0, len(entries))
	for _, entry := range entries {
		unifiedBuckets := buckets[entry.Node.Fingerprint]
		stats := ComputeStatsWithFirst(unifiedBuckets, firstBuckets[entry.Node.Fingerprint])
		cost := Cost(stats)
		if math.IsInf(cost, 1) || math.IsNaN(cost) {
			cost = -1
		}
		protected := entry.Node.Protected(at)
		decision := Evaluate(stats, protected, m.health)
		token := decisionToken(decision)
		if entry.Node.PendingDelete {
			// The row is already queued for removal; report that fact rather than
			// re-deriving "excluded" from the protection window.
			token = decisionToken(DecisionDelete)
		}
		minMs, maxMs := 0, 0
		for _, bucket := range unifiedBuckets {
			if bucket.OK == 0 || bucket.Min <= 0 {
				continue
			}
			if minMs == 0 || bucket.Min < minMs {
				minMs = bucket.Min
			}
			if bucket.Max > maxMs {
				maxMs = bucket.Max
			}
		}
		views = append(views, NodeView{
			Name:         entry.Node.Name,
			Protocol:     entry.Node.Protocol,
			Server:       entry.Node.Server,
			Port:         entry.Node.Port,
			Score:        stats.Score,
			MedianMs:     stats.Median,
			MinMs:        minMs,
			MaxMs:        maxMs,
			Availability: stats.Availability,
			Tests:        stats.Tests,
			Cost:         cost,
			Protected:    protected,
			Decision:     token,
		})
	}
	sortViews(views)
	return views, nil
}

// refreshHealthViews regenerates the list file. It is called once per scoring
// pass (sampling round and formal check), so the file on disk is always from the
// latest pass. Routine health information is read from the Web UI, the API and
// this file rather than logged.
func (m *Manager) refreshHealthViews(at int64) {
	views, err := m.allViews(at)
	if err != nil {
		slog.Error("健康度视图生成失败", "err", err)
		return
	}
	if err := writeListFile(defaultListPath(), views, m.health, at); err != nil {
		slog.Error("健康度列表写入失败", "err", err)
	}
}

// costBandSummary counts the four Cost bands plus invalid values.
type costBandSummary struct {
	LE300    int `json:"le300"`
	B301_500 int `json:"b301_500"`
	B501_799 int `json:"b501_799"`
	GE800    int `json:"ge800"`
	Invalid  int `json:"invalid"`
}

// summarizeCostBands assigns every valid Cost to exactly one band:
// ≤300, 301-500, 501-799 (values below 800), ≥800.
func summarizeCostBands(views []NodeView) costBandSummary {
	var s costBandSummary
	for _, v := range views {
		switch {
		case !validCost(v.Cost):
			s.Invalid++
		case v.Cost <= 300:
			s.LE300++
		case v.Cost <= 500:
			s.B301_500++
		case v.Cost < 800:
			s.B501_799++
		default:
			s.GE800++
		}
	}
	return s
}

// String renders the Cost distribution; the invalid count is omitted when zero.
func (s costBandSummary) String() string {
	text := fmt.Sprintf("Cost[≤300:%d 301-500:%d 501-799:%d ≥800:%d",
		s.LE300, s.B301_500, s.B501_799, s.GE800)
	if s.Invalid > 0 {
		text += fmt.Sprintf(" 无效:%d", s.Invalid)
	}
	return text + "]"
}

// NodesResponse builds the payload of GET /api/health/nodes.
func (m *Manager) NodesResponse() (NodesResponse, error) {
	at := now()
	views, err := m.allViews(at)
	if err != nil {
		return NodesResponse{}, err
	}
	return NodesResponse{
		Enabled:     true,
		UpdatedAt:   at,
		UpdatedText: time.Unix(at, 0).Format("2006-01-02 15:04:05"),
		Thresholds: thresholdsJSON{
			FilterMode: m.health.FilterMode,
			MinScore:   m.health.MinScore,
			MaxLatency: m.health.MaxLatency,
			MaxCost:    m.health.MaxCost,
			MinTests:   m.health.MinTests,
		},
		Summary: summarizeViews(views),
		Nodes:   views,
	}, nil
}
