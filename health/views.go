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
const ListFileName = "health-scores.txt"

// NodeView is a read-only per-node health snapshot for the list file and the
// /api/health/nodes endpoint.
type NodeView struct {
	Name         string  `json:"name"`
	Protocol     string  `json:"protocol"`
	Server       string  `json:"server"`
	Port         string  `json:"port"`
	Score        int     `json:"score"`        // -1 = 7 天内有效样本不足 3 次
	MedianMs     int     `json:"median_ms"`    // 0 = 没有成功样本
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

// sortViews orders by Score descending, then Median ascending, then identity, so
// the best nodes head the list. Nodes without a valid score (-1) sink to the end.
func sortViews(views []NodeView) {
	slices.SortStableFunc(views, func(a, b NodeView) int {
		return cmp.Or(
			cmp.Compare(b.Score, a.Score),
			cmp.Compare(a.MedianMs, b.MedianMs),
			strings.Compare(a.Name, b.Name),
			strings.Compare(joinHostPort(a), joinHostPort(b)),
		)
	})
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

// renderHealthList produces the whole health-scores.txt content.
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
	fmt.Fprintf(&b, "# 排序: Score 降序；Score 列为 n/a 表示 7 天内有效样本不足 3 次（只排除不删除）\n")
	fmt.Fprintf(&b, "# Cost: Bettbox Cost=(Median+100)/(Score/100)^2；n/a 表示没有有效评分或没有成功样本\n")
	fmt.Fprintf(&b, "# %5s %8s %9s %6s %7s %-16s %-10s %-48s %s\n",
		"Score", "Cost", "Median", "Tests", "Avail", "Status", "Protocol", "Server:Port", "Name")

	for _, v := range views {
		score := strconv.Itoa(v.Score)
		if v.Score < 0 {
			score = "n/a"
		}
		cost := "n/a"
		if v.Cost >= 0 {
			cost = strconv.FormatFloat(v.Cost, 'f', 1, 64)
		}
		fmt.Fprintf(&b, "  %5s %8s %6dms %6d %6.1f%% %-16s %-10s %-48s %s\n",
			score, cost, v.MedianMs, v.Tests, v.Availability*100,
			viewStatusText(v), v.Protocol, joinHostPort(v), cleanName(v.Name, 64))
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

	views := make([]NodeView, 0, len(entries))
	for _, entry := range entries {
		stats := ComputeStats(buckets[entry.Node.Fingerprint], at)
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
		views = append(views, NodeView{
			Name:         entry.Node.Name,
			Protocol:     entry.Node.Protocol,
			Server:       entry.Node.Server,
			Port:         entry.Node.Port,
			Score:        stats.Score,
			MedianMs:     stats.Median,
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

// refreshHealthViews regenerates the list file and emits the score distribution
// to the log. It is called once per scoring pass (sampling round and formal
// check), so the file on disk is always from the latest pass.
func (m *Manager) refreshHealthViews(at int64) {
	views, err := m.allViews(at)
	if err != nil {
		slog.Error("健康度视图生成失败", "err", err)
		return
	}
	if err := writeListFile(defaultListPath(), views, m.health, at); err != nil {
		slog.Error("健康度列表写入失败", "err", err)
	}
	m.logScoreSummary(views)
}

// logScoreSummary logs a readable one-line distribution of the current pool:
// score bands and cost bands, both with counts. Node-level top/bottom lists were
// removed on request. Node names are never logged here.
func (m *Manager) logScoreSummary(views []NodeView) {
	s := summarizeViews(views)
	slog.Info("健康度评分分布",
		"总数", s.Total,
		"保护期内", s.Protected,
		"通过", s.Pass,
		"排除", s.Excluded,
		"待删除", s.PendingDelete,
		"分数段", scoreBandText(s),
		"成本段", costBandText(views),
	)
}

// scoreBandText renders the score histogram with percentages of the scored nodes.
func scoreBandText(s ViewSummary) string {
	den := s.Total - s.NoScore
	if den < 0 {
		den = 0
	}
	pct := func(n int) string {
		if den == 0 {
			return "0.0%"
		}
		return fmt.Sprintf("%.1f%%", float64(n)*100/float64(den))
	}
	return fmt.Sprintf("≥90=%d(%s) 80-89=%d(%s) 70-79=%d(%s) 60-69=%d(%s) 40-59=%d(%s) <40=%d(%s) 无有效=%d",
		s.B90, pct(s.B90), s.B80, pct(s.B80), s.B70, pct(s.B70),
		s.B60, pct(s.B60), s.B40, pct(s.B40), s.Below, pct(s.Below), s.NoScore)
}

// costBandText renders the Cost distribution in the bands used by the reference
// Bettbox filter (max_cost typically 400).
func costBandText(views []NodeView) string {
	var lt200, c200, c400, ge800, invalid int
	for _, v := range views {
		switch {
		case v.Cost < 0:
			invalid++
		case v.Cost < 200:
			lt200++
		case v.Cost < 400:
			c200++
		case v.Cost < 800:
			c400++
		default:
			ge800++
		}
	}
	return fmt.Sprintf("<200=%d 200-399=%d 400-799=%d ≥800=%d 无效=%d", lt200, c200, c400, ge800, invalid)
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
