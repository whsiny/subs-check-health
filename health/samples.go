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

// sampleClass separates unified samples from Bettbox 1.20.6's non-unified
// first-connection samples. Each class has its own de-duplication state.
type sampleClass struct {
	fingerprint string
	firstDelay  bool
}

// nodeSampleState is the running de-duplication state of one sample class.
type nodeSampleState struct {
	// lastSec is the timestamp of the most recently accepted sample.
	lastSec int64
	// tests is the retained test count used to pick the de-duplication window.
	tests int
}

func rawSampleTable(firstDelay bool) string {
	if firstDelay {
		return "health_first_samples"
	}
	return "health_samples"
}

func hourBucketTable(firstDelay bool) string {
	if firstDelay {
		return "health_first_hours"
	}
	return "health_hours"
}

// loadNodeState returns the class's de-duplication state, reading it from the
// database on first use after startup.
func (s *Store) loadNodeState(class sampleClass, at int64) (nodeSampleState, error) {
	if state, ok := s.states[class]; ok {
		return state, nil
	}
	state, err := s.queryNodeState(class, at)
	if err != nil {
		return nodeSampleState{}, err
	}
	s.states[class] = state
	return state, nil
}

// queryNodeState rebuilds the de-duplication state from the database.
//
// The test count comes from the hourly table alone: every accepted sample is
// folded into its hour immediately, so summing the retained hours counts each
// test exactly once. Adding the raw tail on top would double count.
func (s *Store) queryNodeState(class sampleClass, at int64) (nodeSampleState, error) {
	var tests int
	err := s.db.QueryRow(
		fmt.Sprintf(`SELECT COALESCE(SUM(total), 0) FROM %s WHERE fingerprint = ? AND hour >= ?`, hourBucketTable(class.firstDelay)),
		class.fingerprint, hourOf(at-s.historyRetention),
	).Scan(&tests)
	if err != nil {
		return nodeSampleState{}, fmt.Errorf("统计历史样本数失败: %w", err)
	}

	var lastSec sql.NullInt64
	err = s.db.QueryRow(
		fmt.Sprintf(`SELECT MAX(sec) FROM %s WHERE fingerprint = ? AND sec > ?`, rawSampleTable(class.firstDelay)),
		class.fingerprint, at-s.rawRetention,
	).Scan(&lastSec)
	if err != nil {
		return nodeSampleState{}, fmt.Errorf("读取最近样本时间失败: %w", err)
	}
	return nodeSampleState{lastSec: lastSec.Int64, tests: tests}, nil
}

// AppendSamples stores accepted samples and refreshes the hourly aggregate of
// every hour they belong to, inside one transaction.
//
// Unified and first-delay samples are grouped separately, with independent
// de-duplication states, mirroring Bettbox 1.20.6.
func (s *Store) AppendSamples(samples []PendingSample, at int64) error {
	if len(samples) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	grouped := make(map[sampleClass][]Sample)
	order := make([]sampleClass, 0, len(samples))
	for _, sample := range samples {
		class := sampleClass{fingerprint: sample.Fingerprint, firstDelay: sample.FirstDelay}
		if _, seen := grouped[class]; !seen {
			order = append(order, class)
		}
		grouped[class] = append(grouped[class], Sample{
			Sec:   sample.Sec,
			Delay: sample.Delay,
		})
	}

	// Resolve the de-duplication state before opening the transaction: the pool is
	// capped at one connection, so a query issued while the write transaction is
	// open would wait for that same connection forever.
	states := make(map[sampleClass]nodeSampleState, len(order))
	for _, class := range order {
		state, err := s.loadNodeState(class, at)
		if err != nil {
			return err
		}
		states[class] = state
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("开始样本写入事务失败: %w", err)
	}
	defer tx.Rollback()

	insertUnified, err := tx.Prepare(`INSERT INTO health_samples(fingerprint, sec, delay_ms) VALUES (?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("准备样本写入语句失败: %w", err)
	}
	defer insertUnified.Close()
	insertFirst, err := tx.Prepare(`INSERT INTO health_first_samples(fingerprint, sec, delay_ms) VALUES (?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("准备首次延迟样本写入语句失败: %w", err)
	}
	defer insertFirst.Close()

	touched := make(map[sampleClass]map[int64]struct{})
	updated := make(map[sampleClass]nodeSampleState, len(order))

	for _, class := range order {
		state := states[class]
		accepted, tests, lastSec := DedupSamples(state.tests, state.lastSec, grouped[class])
		for _, sample := range accepted {
			statement := insertUnified
			if class.firstDelay {
				statement = insertFirst
			}
			if _, err := statement.Exec(class.fingerprint, sample.Sec, sample.Delay); err != nil {
				return fmt.Errorf("写入样本失败: %w", err)
			}
			hour := hourOf(sample.Sec)
			if touched[class] == nil {
				touched[class] = make(map[int64]struct{})
			}
			touched[class][hour] = struct{}{}
		}
		updated[class] = nodeSampleState{lastSec: lastSec, tests: tests}
	}

	for class, hours := range touched {
		for hour := range hours {
			if err := refreshHour(tx, class, hour); err != nil {
				return err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交样本写入事务失败: %w", err)
	}
	// Only publish the new state once the rows are durable.
	for class, state := range updated {
		s.states[class] = state
	}
	return nil
}

// refreshHour recomputes one (node, class, hour) aggregate from the raw samples
// of that hour, so the hourly table always equals summarizeHour over raw rows.
func refreshHour(tx *sql.Tx, class sampleClass, hour int64) error {
	start := hourStart(hour)
	rows, err := tx.Query(
		fmt.Sprintf(`SELECT sec, delay_ms FROM %s
		 WHERE fingerprint = ? AND sec >= ? AND sec < ? ORDER BY sec`, rawSampleTable(class.firstDelay)),
		class.fingerprint, start, start+hourSpan,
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

	table := hourBucketTable(class.firstDelay)
	if len(samples) == 0 {
		if _, err := tx.Exec(fmt.Sprintf(`DELETE FROM %s WHERE fingerprint = ? AND hour = ?`, table), class.fingerprint, hour); err != nil {
			return fmt.Errorf("清理空小时聚合失败: %w", err)
		}
		return nil
	}

	bucket := summarizeHour(hour, samples)
	_, err = tx.Exec(
		fmt.Sprintf(`INSERT INTO %s(fingerprint, hour, total, ok, spikes, median_ms, p90_ms, min_ms, max_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(fingerprint, hour) DO UPDATE SET
			total = excluded.total,
			ok = excluded.ok,
			spikes = excluded.spikes,
			median_ms = excluded.median_ms,
			p90_ms = excluded.p90_ms,
			min_ms = excluded.min_ms,
			max_ms = excluded.max_ms`, table),
		class.fingerprint, bucket.Hour, bucket.Total, bucket.OK, bucket.Spikes, bucket.Median, bucket.P90, bucket.Min, bucket.Max,
	)
	if err != nil {
		return fmt.Errorf("写入小时聚合失败: %w", err)
	}
	return nil
}

func (s *Store) loadAllBuckets(table string, at int64) (map[string][]HourBucket, error) {
	rows, err := s.db.Query(
		fmt.Sprintf(`SELECT fingerprint, hour, total, ok, spikes, median_ms, p90_ms, min_ms, max_ms FROM %s
		 WHERE hour >= ? ORDER BY fingerprint, hour`, table),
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
		if err := rows.Scan(&fingerprint, &bucket.Hour, &bucket.Total, &bucket.OK, &bucket.Spikes, &bucket.Median, &bucket.P90, &bucket.Min, &bucket.Max); err != nil {
			return nil, fmt.Errorf("解析全量小时聚合失败: %w", err)
		}
		result[fingerprint] = append(result[fingerprint], bucket)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历全量小时聚合失败: %w", err)
	}
	return result, nil
}

// LoadAllBuckets returns the retained unified hourly aggregates of every node.
func (s *Store) LoadAllBuckets(at int64) (map[string][]HourBucket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadAllBuckets("health_hours", at)
}

// LoadAllFirstBuckets returns the retained non-unified first-connection
// aggregates of every node.
func (s *Store) LoadAllFirstBuckets(at int64) (map[string][]HourBucket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadAllBuckets("health_first_hours", at)
}

// LoadRawSamples returns the retained unified raw samples of one node.
func (s *Store) LoadRawSamples(fingerprint string, at int64) ([]Sample, error) {
	return s.loadRawSamples("health_samples", fingerprint, at)
}

// LoadFirstRawSamples returns the retained first-connection raw samples.
func (s *Store) LoadFirstRawSamples(fingerprint string, at int64) ([]Sample, error) {
	return s.loadRawSamples("health_first_samples", fingerprint, at)
}

func (s *Store) loadRawSamples(table, fingerprint string, at int64) ([]Sample, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.db.Query(
		fmt.Sprintf(`SELECT sec, delay_ms FROM %s WHERE fingerprint = ? AND sec > ? ORDER BY sec`, table),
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
// forgets cached de-duplication states of nodes that no longer exist.
func (s *Store) Prune(at int64) (samples, hours int64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, table := range []string{"health_samples", "health_first_samples"} {
		result, err := s.db.Exec(fmt.Sprintf(`DELETE FROM %s WHERE sec <= ?`, table), at-s.rawRetention)
		if err != nil {
			return 0, 0, fmt.Errorf("清理过期样本失败: %w", err)
		}
		n, _ := result.RowsAffected()
		samples += n
	}
	for _, table := range []string{"health_hours", "health_first_hours"} {
		result, err := s.db.Exec(fmt.Sprintf(`DELETE FROM %s WHERE hour < ?`, table), hourOf(at-s.historyRetention))
		if err != nil {
			return samples, 0, fmt.Errorf("清理过期小时聚合失败: %w", err)
		}
		n, _ := result.RowsAffected()
		hours += n
	}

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
	for class := range s.states {
		if _, ok := alive[class.fingerprint]; !ok {
			delete(s.states, class)
		}
	}
	slog.Debug("健康度数据清理完成", "samples", samples, "hours", hours)
	return samples, hours, nil
}
