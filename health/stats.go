package health

import (
	"fmt"
	"math"
)

// StatsRecord is one node's scoring result as persisted in health_stats.
type StatsRecord struct {
	Fingerprint  string
	Stats        Stats
	Cost         float64
	FilterPass   bool
	MarkedDelete bool
}

// SaveStats persists the latest scoring result of each node in one transaction.
//
// Cost is stored as NULL when it is +Inf (a node with no usable score), because
// an infinite float has no useful representation in the database or in JSON.
func (s *Store) SaveStats(records []StatsRecord, at int64) error {
	if len(records) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("开始统计写入事务失败: %w", err)
	}
	defer tx.Rollback()

	statement, err := tx.Prepare(`INSERT INTO health_stats
		(fingerprint, computed_at, samples, tests, availability, median_ms, swing_ms, spike_rate, score, first_ms, cost, filter_pass, marked_delete)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(fingerprint) DO UPDATE SET
			computed_at = excluded.computed_at,
			samples = excluded.samples,
			tests = excluded.tests,
			availability = excluded.availability,
			median_ms = excluded.median_ms,
			swing_ms = excluded.swing_ms,
			spike_rate = excluded.spike_rate,
			score = excluded.score,
			first_ms = excluded.first_ms,
			cost = excluded.cost,
			filter_pass = excluded.filter_pass,
			marked_delete = excluded.marked_delete`)
	if err != nil {
		return fmt.Errorf("准备统计写入语句失败: %w", err)
	}
	defer statement.Close()

	for _, record := range records {
		var cost any
		if !math.IsInf(record.Cost, 0) && !math.IsNaN(record.Cost) {
			cost = record.Cost
		}
		if _, err := statement.Exec(
			record.Fingerprint, at,
			record.Stats.Samples, record.Stats.Tests, record.Stats.Availability,
			record.Stats.Median, record.Stats.Swing, record.Stats.SpikeRate,
			record.Stats.Score, record.Stats.First, cost,
			boolToInt(record.FilterPass), boolToInt(record.MarkedDelete),
		); err != nil {
			return fmt.Errorf("写入统计失败: %w", err)
		}
	}
	return tx.Commit()
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
