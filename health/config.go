package health

import (
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/beck-8/subs-check/config"
)

// ProtectionDuration is the default 3-day grace window a node gets after it
// first enters the pool. Config can override the default through protection_days.
const ProtectionDuration = 3 * 24 * time.Hour

// Normalize validates the health section after every config load, including hot
// reloads, and repairs values that would otherwise make filtering unpredictable.
//
// It follows the project's existing habit for bad settings (see the cron
// expression handling in app.setTimer): warn and fall back to a safe value
// instead of refusing to start.
func Normalize(health *config.Health) {
	if health == nil {
		return
	}
	switch health.FilterMode {
	case config.HealthFilterScore, config.HealthFilterLatency, config.HealthFilterBoth, config.HealthFilterCost:
	case "":
		health.FilterMode = config.HealthFilterBoth
	default:
		slog.Warn("health.filter_mode 取值非法，已回退为 both", "value", health.FilterMode)
		health.FilterMode = config.HealthFilterBoth
	}

	if health.MinScore < 0 || health.MinScore > 100 {
		slog.Warn("health.min_score 超出 0-100，已截断", "value", health.MinScore)
		health.MinScore = min(max(health.MinScore, 0), 100)
	}
	if health.MaxLatency <= 0 {
		fallback := config.HealthDefaults().MaxLatency
		slog.Warn("health.max_latency 非正数，已回退为默认值", "value", health.MaxLatency, "fallback", fallback)
		health.MaxLatency = fallback
	}
	if health.MaxCost < 0 {
		slog.Warn("health.max_cost 为负数，已按 0(不限制) 处理", "value", health.MaxCost)
		health.MaxCost = 0
	}
	if health.MinTests < 0 {
		slog.Warn("health.min_tests 为负数，已按 0(不限制) 处理", "value", health.MinTests)
		health.MinTests = 0
	}

	defaults := config.HealthDefaults()
	if health.SampleIntervalMinutes <= 0 {
		health.SampleIntervalMinutes = defaults.SampleIntervalMinutes
	}
	if health.RoundBudgetSeconds <= 0 {
		health.RoundBudgetSeconds = defaults.RoundBudgetSeconds
	}
	if health.SampleConcurrency <= 0 {
		health.SampleConcurrency = defaults.SampleConcurrency
	}
	if health.ProbeTimeoutMs <= 0 {
		health.ProbeTimeoutMs = defaults.ProbeTimeoutMs
	}
	if health.TestURL == "" {
		health.TestURL = defaults.TestURL
	}
	if health.ProtectionDays <= 0 {
		health.ProtectionDays = defaults.ProtectionDays
	}
	if health.CooldownDays <= 0 {
		health.CooldownDays = defaults.CooldownDays
	}
	if health.HistoryDays <= 0 {
		health.HistoryDays = defaults.HistoryDays
	}
	if health.RawRetentionHours <= 0 {
		health.RawRetentionHours = defaults.RawRetentionHours
	}
}

// Passes reports whether a node's stats satisfy the configured filter.
//
// The rule table in the plan is applied literally:
//
//	score   -> Score >= min_score
//	latency -> Median <= max_latency
//	both    -> both of the above
//	cost    -> Cost < max_cost (0 = no upper bound; Cost must be finite)
//
// Deliberate additions:
//   - a node with Score -1 (fewer than three tests) never passes, because -1 is
//     "no opinion yet" rather than a low score. It is not silently promoted by
//     clamping it to 0;
//   - latency and both additionally require Median > 0, otherwise a node that has
//     never succeeded (Median 0) would trivially satisfy "<= max_latency".
//   - MinTests > 0 gates every mode: a node with fewer tests is not ready to be
//     judged (mirrors the reference filter's min_tests gate).
func Passes(stats Stats, health config.Health) bool {
	if health.MinTests > 0 && stats.Tests < health.MinTests {
		return false
	}
	switch health.FilterMode {
	case config.HealthFilterScore:
		return stats.Score >= health.MinScore
	case config.HealthFilterLatency:
		return stats.Median > 0 && stats.Median <= health.MaxLatency
	case config.HealthFilterBoth:
		return stats.Score >= health.MinScore && stats.Median > 0 && stats.Median <= health.MaxLatency
	case config.HealthFilterCost:
		cost := Cost(stats)
		if math.IsInf(cost, 1) || math.IsNaN(cost) {
			return false
		}
		if health.MaxCost <= 0 {
			return true
		}
		return cost < float64(health.MaxCost)
	default:
		// Unreachable after Normalize; treat unknown modes as the strictest one.
		return stats.Score >= health.MinScore && stats.Median > 0 && stats.Median <= health.MaxLatency
	}
}

// Decision is the lifecycle verdict for one scored node.
type Decision int

const (
	// DecisionKeep: the node is healthy enough to enter the formal check.
	DecisionKeep Decision = iota
	// DecisionExcluded: the node stays in the pool but is kept out of this
	// round's formal check. It is not deleted and can recover.
	DecisionExcluded
	// DecisionDelete: the node is marked pending_delete and is physically
	// removed once the formal check has finished.
	DecisionDelete
)

// Evaluate applies the protection window and the deletion rules to one node.
//
// Order of the rules matters:
//  1. a node still inside its 3-day protection window is never deleted, and is
//     kept out of the formal check (plan §7.1);
//  2. past protection, an invalid score (Score -1, fewer than three tests) is
//     never deleted: plan §10.4 and §13.12 are explicit that "no valid score"
//     must not be treated as Score 0. The node stays in the pool, keeps being
//     sampled, and is reported as a sampling anomaly. This also keeps a broken
//     sampler from emptying the pool;
//  3. the unconditional deletion rules: Median 0 (no successful sample) or a
//     valid score of exactly 0 (plan §11.1/§11.2);
//  4. past protection, a node with a valid score that does not satisfy the
//     configured filter is deleted as well (user decision on 2026-12-17). This
//     covers the "below min_score" and "above max_latency" cases the plan left to
//     the filter alone; it does not apply inside the protection window.
func Evaluate(stats Stats, protected bool, health config.Health) Decision {
	if protected {
		return DecisionExcluded
	}
	if stats.Score < 0 {
		return DecisionExcluded
	}
	if health.MinTests > 0 && stats.Tests < health.MinTests {
		// 测试次数还没到门槛，属于"证据不足"，排除但不删除。
		return DecisionExcluded
	}
	if stats.Median <= 0 || stats.Score == 0 {
		return DecisionDelete
	}
	if Passes(stats, health) {
		return DecisionKeep
	}
	return DecisionDelete
}

// Reason describes why a node was marked for deletion, for logs and the pool.
// It is only consulted for DecisionDelete, so an invalid score has no reason:
// such a node is not deleted.
func Reason(stats Stats, health config.Health) string {
	// An invalid score is never a deletion cause, so it has no reason.
	if stats.Score < 0 {
		return ""
	}
	switch {
	case stats.Median <= 0:
		return "Median=0(无成功样本)"
	case stats.Score == 0:
		return "Score=0"
	case health.MinTests > 0 && stats.Tests < health.MinTests:
		return fmt.Sprintf("Tests=%d<min_tests=%d", stats.Tests, health.MinTests)
	case !Passes(stats, health):
		return belowThresholdReason(stats, health)
	default:
		return ""
	}
}

// belowThresholdReason names the filter clause that failed, honouring the mode so
// a score-only filter never reports a latency problem it does not evaluate.
func belowThresholdReason(stats Stats, health config.Health) string {
	if health.FilterMode == config.HealthFilterCost {
		cost := Cost(stats)
		if math.IsInf(cost, 1) || math.IsNaN(cost) {
			return "Cost=inf(无有效评分或中位延迟)"
		}
		if health.MaxCost > 0 && cost >= float64(health.MaxCost) {
			return fmt.Sprintf("Cost=%.1f>=max_cost=%d", cost, health.MaxCost)
		}
		return "不满足健康度筛选条件"
	}
	checksScore := health.FilterMode == config.HealthFilterScore || health.FilterMode == config.HealthFilterBoth
	checksLatency := health.FilterMode == config.HealthFilterLatency || health.FilterMode == config.HealthFilterBoth

	scoreTooLow := checksScore && stats.Score < health.MinScore
	latencyTooHigh := checksLatency && stats.Median > health.MaxLatency

	switch {
	case scoreTooLow && latencyTooHigh:
		return fmt.Sprintf("Score=%d<min_score=%d 且 Median=%dms>max_latency=%dms",
			stats.Score, health.MinScore, stats.Median, health.MaxLatency)
	case scoreTooLow:
		return fmt.Sprintf("Score=%d<min_score=%d", stats.Score, health.MinScore)
	case latencyTooHigh:
		return fmt.Sprintf("Median=%dms>max_latency=%dms", stats.Median, health.MaxLatency)
	default:
		return "不满足健康度筛选条件"
	}
}
