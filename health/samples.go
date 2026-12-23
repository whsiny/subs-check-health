package health

import (
	"database/sql"
	"fmt"
	"log/slog"
)

// RawSampleRetention is the default lifetime of individual samples; config can
// override it through raw_retention_hours.
//
// Samples are folded into health_hours the moment they are accepted, so the raw
// rows only exist to (a) keep the de-duplication window exact and (b) leave an
// auditable trail. Keeping a day of them is far more than the largest window the
// algorithm uses (60s for de-duplication, 120s for outage clusters), while the
// hourly aggregates carry the full 7-day history. This mirrors Bettbox, which
// also stores compacted buckets plus a short tail of raw samples.
const RawSampleRetention = 24 * 60 * 60

// nodeSampleState is the running de-duplication state of one node.
type nodeSampleState struct {
	// lastSec is the timestamp of the most recently accepted sample.
	lastSec int64
	// tests is the retained test count used to pick the de-duplication window.
	tests int
}

// loadNodeState returns the node's de-duplication state, reading it from the
// database on first use after startup.
func (s *Store) loadNodeState(fingerprint string, at int64) (nodeSampleState, error) {
	if state, ok := s.states[fingerprint]; ok {
		return state, nil
	}
	state, err := s.queryNodeState(fingerprint, at)
	if err != nil {
		return nodeSampleState{}, err
	}
	s.states[fingerprint] = state
	return state, nil
}

// queryNodeState rebuilds the de-duplication state from the database.
//
// The test count comes from health_hours alone: every accepted sample is folded
// into its hour immediately, so summing the retained hours counts each test
// exactly once. Adding the raw tail on top would double count.
func (s *Store) queryNodeState(fingerprint string, at int64) (nodeSampleState, error) {
	var tests int
	err := s.db.QueryRow(
		`SELECT COALESCE(SUM(total), 0) FROM health_hours WHERE fingerprint = ? AND hour >= ?`,
		fingerprint, hourOf(at-s.historyRetention),
	).Scan(&tests)
	if err != nil {
		return nodeSampleState{}, fmt.Errorf("统计历史样本数失败: %w", err)
	}

	var lastSec sql.NullInt64
	err = s.db.QueryRow(
		`SELECT MAX(sec) FROM health_samples WHERE fingerprint = ? AND sec > ?`,
		fingerprint, at-s.rawRetention,
	).Scan(&lastSec)
	if err != nil {
		return nodeSampleState{}, fmt.Errorf("读取最近样本时间失败: %w", err)
	}
	return nodeSampleState{lastSec: lastSec.Int64, tests: tests}, nil
}

// AppendSamples stores accepted samples and refreshes the hourly aggregate of
// every hour they belong to, inside one transaction.
//
// Samples are grouped per node and de-duplicated with the same window logic the
// algorithm uses, so replaying the same batch cannot inflate a node's history.
func (s *Store) AppendSamples(samples []PendingSample, at int64) error {
	if len(samples) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	grouped := make(map[string][]Sample)
	order := make([]string, 0, len(samples))
	for _, sample := range samples {
		if _, seen := grouped[sample.Fingerprint]; !seen {
			order = append(order, sample.Fingerprint)
		}
		grouped[sample.Fingerprint] = append(grouped[sample.Fingerprint], Sample{
			Sec:   sample.Sec,
			Delay: sample.Delay,
		})
	}

	// Resolve the de-duplication state before opening the transaction: the pool is
	// capped at one connection, so a query issued while the write transaction is
	// open would wait for that same connection forever.
	states := make(map[string]nodeSampleState, len(order))
	for _, fingerprint := range order {
		state, err := s.loadNodeState(fingerprint, at)
		if err != nil {
			return err
		}
		states[fingerprint] = state
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("开始样本写入事务失败: %w", err)
	}
	defer tx.Rollback()

	insert, err := tx.Prepare(`INSERT INTO health_samples(fingerprint, sec, delay_ms) VALUES (?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("准备样本写入语句失败: %w", err)
	}
	defer insert.Close()

	touched := make(map[string]map[int64]struct{})
	updated := make(map[string]nodeSampleState, len(order))

	for _, fingerprint := range order {
		state := states[fingerprint]
		accepted, tests, lastSec := DedupSamples(state.tests, state.lastSec, grouped[fingerprint])
		for _, sample := range accepted {
			if _, err := insert.Exec(fingerprint, sample.Sec, sample.Delay); err != nil {
				return fmt.Errorf("写入样本失败: %w", err)
			}
			hour := hourOf(sample.Sec)
			if touched[fingerprint] == nil {
				touched[fingerprint] = make(map[int64]struct{})
			}
			touched[fingerprint][hour] = struct{}{}
		}
		updated[fingerprint] = nodeSampleState{lastSec: lastSec, tests: tests}
	}

	for fingerprint, hours := range touched {
		for hour := range hours {
			if err := refreshHour(tx, fingerprint, hour); err != nil {
				return err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交样本写入事务失败: %w", err)
	}
	// Only publish the new state once the rows are durable.
	for fingerprint, state := range updated {
		s.states[fingerprint] = state
	}
	return nil
}

// refreshHour recomputes one (node, hour) aggregate from the raw samples of that
// hour, so health_hours always equals summarizeHour over health_samples.
func refreshHour(tx *sql.Tx, fingerprint string, hour int64) error {
	start := hourStart(hour)
	rows, err := tx.Query(
		`SELECT sec, delay_ms FROM health_samples
		 WHERE fingerprint = ? AND sec >= ? AND sec < ? ORDER BY sec`,
		fingerprint, start, start+hourSpan,
	)
	if err != nil {
		return fmt.Errorf("读取小时样本失败: %w", err)
	}
	var samples []Sample
	for rows.Next() {
		var sample Sample
		if err := rows.Scan(&sample.Sec, &sample.Delay); err != nil {
			rows.Close()
			return fmt.Errorf("解析小时样本失败: %w", err)
		}
		samples = append(samples, sample)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("遍历小时样本失败: %w", err)
	}

	if len(samples) == 0 {
		if _, err := tx.Exec(`DELETE FROM health_hours WHERE fingerprint = ? AND hour = ?`, fingerprint, hour); err != nil {
			return fmt.Errorf("清理空小时聚合失败: %w", err)
		}
		return nil
	}

	bucket := summarizeHour(hour, samples)
	_, err = tx.Exec(
		`INSERT INTO health_hours(fingerprint, hour, total, ok, spikes, median_ms, p90_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(fingerprint, hour) DO UPDATE SET
			total = excluded.total,
			ok = excluded.ok,
			spikes = excluded.spikes,
			median_ms = excluded.median_ms,
			p90_ms = excluded.p90_ms`,
		fingerprint, bucket.Hour, bucket.Total, bucket.OK, bucket.Spikes, bucket.Median, bucket.P90,
	)
	if err != nil {
		return fmt.Errorf("写入小时聚合失败: %w", err)
	}
	return nil
}

// LoadAllBuckets returns the retained hourly aggregates of every node, grouped
// by fingerprint, in a single query. Scoring a whole pool therefore costs one
// scan instead of one query per node.
func (s *Store) LoadAllBuckets(at int64) (map[string][]HourBucket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.db.Query(
		`SELECT fingerprint, hour, total, ok, spikes, median_ms, p90_ms FROM health_hours
		 WHERE hour >= ? ORDER BY fingerprint, hour`,
		hourOf(at-s.historyRetention),
	)
	if err != nil {
		return nil, fmt.Errorf("读取全量小时聚合失败: %w", err)
	}
	defer rows.Close()

	result := make(map[string][]HourBucket)
	for rows.Next() {
		var (
			fingerprint string
			bucket      HourBucket
		)
		if err := rows.Scan(&fingerprint, &bucket.Hour, &bucket.Total, &bucket.OK, &bucket.Spikes, &bucket.Median, &bucket.P90); err != nil {
			return nil, fmt.Errorf("解析全量小时聚合失败: %w", err)
		}
		result[fingerprint] = append(result[fingerprint], bucket)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历全量小时聚合失败: %w", err)
	}
	return result, nil
}

// LoadRawSamples returns the retained raw samples of one node, oldest first.
// Used by the tests and by the read-only diagnostics view; scoring works off the
// hourly aggregates.
func (s *Store) LoadRawSamples(fingerprint string, at int64) ([]Sample, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.db.Query(
		`SELECT sec, delay_ms FROM health_samples WHERE fingerprint = ? AND sec > ? ORDER BY sec`,
		fingerprint, at-s.rawRetention,
	)
	if err != nil {
		return nil, fmt.Errorf("读取样本失败: %w", err)
	}
	defer rows.Close()

	var samples []Sample
	for rows.Next() {
		var sample Sample
		if err := rows.Scan(&sample.Sec, &sample.Delay); err != nil {
			return nil, fmt.Errorf("解析样本失败: %w", err)
		}
		samples = append(samples, sample)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历样本失败: %w", err)
	}
	return samples, nil
}

// Prune removes samples and hourly aggregates past their retention window and
// forgets the cached de-duplication state of nodes that no longer exist.
func (s *Store) Prune(at int64) (samples, hours int64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sampleResult, err := s.db.Exec(`DELETE FROM health_samples WHERE sec <= ?`, at-s.rawRetention)
	if err != nil {
		return 0, 0, fmt.Errorf("清理过期样本失败: %w", err)
	}
	samples, _ = sampleResult.RowsAffected()

	hourResult, err := s.db.Exec(`DELETE FROM health_hours WHERE hour < ?`, hourOf(at-s.historyRetention))
	if err != nil {
		return 0, 0, fmt.Errorf("清理过期小时聚合失败: %w", err)
	}
	hours, _ = hourResult.RowsAffected()

	// Drop cache entries for nodes that were deleted from the pool.
	rows, err := s.db.Query(`SELECT fingerprint FROM node_pool`)
	if err != nil {
		return samples, hours, fmt.Errorf("读取节点列表失败: %w", err)
	}
	alive := make(map[string]struct{})
	for rows.Next() {
		var fingerprint string
		if err := rows.Scan(&fingerprint); err != nil {
			rows.Close()
			return samples, hours, fmt.Errorf("解析节点列表失败: %w", err)
		}
		alive[fingerprint] = struct{}{}
	}
	rows.Close()
	for fingerprint := range s.states {
		if _, ok := alive[fingerprint]; !ok {
			delete(s.states, fingerprint)
		}
	}
	slog.Debug("健康度数据清理完成", "samples", samples, "hours", hours)
	return samples, hours, nil
}
