package health

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	proxies "github.com/beck-8/subs-check/proxy"
)

// BlacklistCooldown is the default cooldown for a deleted fingerprint; config
// can override it through cooldown_days.
const BlacklistCooldown = 7 * 24 * 60 * 60

// Node is one row of the node pool.
//
// Config holds the node configuration from the most recent discovery. A fresh
// configuration with the same fingerprint replaces the stored one, while the
// identity, protection window, lifecycle state and health history stay put.
type Node struct {
	Fingerprint     string
	Config          map[string]any
	Name            string
	Protocol        string
	Server          string
	Port            string
	FirstSeenAt     int64
	LastSeenAt      int64
	ProtectionUntil int64
	PendingDelete   bool
	PendingReason   string
	PendingSince    int64
}

// Protected reports whether the node is still inside its 3-day grace window.
func (n Node) Protected(now int64) bool { return now < n.ProtectionUntil }

// PoolEntry couples a pool row with its latest scoring result.
type PoolEntry struct {
	Node     Node
	Stats    Stats
	HasStats bool
}

// Discover registers every node the current subscription returned and reports how
// many were new.
//
// A fingerprint that is already in the pool is the same node: its configuration
// is overwritten by the fresh one, while first_seen_at, the protection window,
// pending-delete state and all health history are preserved. New fingerprints are
// inserted with the protection window starting now.
//
// Fingerprints still inside their deletion cooldown are skipped entirely, so a
// node removed as dead does not reappear on the next subscription refresh.
func (s *Store) Discover(discovered []map[string]any, at int64) (added, known, cooling int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return 0, 0, 0, fmt.Errorf("开始节点池事务失败: %w", err)
	}
	defer tx.Rollback()

	exists, err := tx.Prepare(`SELECT 1 FROM node_pool WHERE fingerprint = ?`)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("准备查询失败: %w", err)
	}
	defer exists.Close()

	blacklisted, err := tx.Prepare(`SELECT 1 FROM node_blacklist WHERE fingerprint = ? AND cooling_until > ?`)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("准备黑名单查询失败: %w", err)
	}
	defer blacklisted.Close()

	insertNode, err := tx.Prepare(`INSERT INTO node_pool
		(fingerprint, config_json, name, protocol, server, port, first_seen_at, last_seen_at, protection_until)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("准备插入语句失败: %w", err)
	}
	defer insertNode.Close()

	updateNode, err := tx.Prepare(`UPDATE node_pool
		SET config_json = ?, name = ?, protocol = ?, server = ?, port = ?, last_seen_at = ?
		WHERE fingerprint = ?`)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("准备覆盖语句失败: %w", err)
	}
	defer updateNode.Close()

	for _, proxy := range discovered {
		fingerprint, ok := proxies.Fingerprint(proxy)
		if !ok {
			continue
		}

		var found int
		switch err := blacklisted.QueryRow(fingerprint, at).Scan(&found); {
		case err == nil:
			cooling++
			continue
		case !errors.Is(err, sql.ErrNoRows):
			return 0, 0, 0, fmt.Errorf("查询黑名单失败: %w", err)
		}

		encoded, err := encodeConfig(proxy)
		if err != nil {
			slog.Warn("序列化节点配置失败，跳过入池", "err", err)
			continue
		}
		protocol, server, port, _, _ := proxies.FingerprintParts(proxy)

		var present int
		switch err := exists.QueryRow(fingerprint).Scan(&present); {
		case err == nil:
			if _, err := updateNode.Exec(
				encoded, nodeName(proxy), protocol, server, port, at, fingerprint,
			); err != nil {
				return 0, 0, 0, fmt.Errorf("覆盖节点配置失败: %w", err)
			}
			known++
			continue
		case !errors.Is(err, sql.ErrNoRows):
			return 0, 0, 0, fmt.Errorf("查询节点池失败: %w", err)
		}

		if _, err := insertNode.Exec(
			fingerprint, encoded, nodeName(proxy), protocol, server, port,
			at, at, at+s.protectionSeconds,
		); err != nil {
			return 0, 0, 0, fmt.Errorf("写入节点池失败: %w", err)
		}
		added++
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, 0, fmt.Errorf("提交节点池事务失败: %w", err)
	}
	return added, known, cooling, nil
}

// nodeName reads the display name, used for logs and the read-only UI.
func nodeName(proxy map[string]any) string {
	if name, ok := proxy["name"].(string); ok {
		return name
	}
	return ""
}

// encodeConfig serialises the original node configuration.
//
// JSON is used because it round-trips exactly into the map[string]any shapes the
// subscription sources produce (yaml.v3 and the v2ray converter both hand mihomo
// plain maps with string keys), so the restored config parses with
// adapter.ParseProxy unchanged. The credentials inside are never logged.
func encodeConfig(proxy map[string]any) (string, error) {
	data, err := json.Marshal(proxy)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func decodeConfig(encoded string) (map[string]any, error) {
	var proxy map[string]any
	if err := json.Unmarshal([]byte(encoded), &proxy); err != nil {
		return nil, err
	}
	return proxy, nil
}

// LoadPool returns every node that is not pending deletion, each with its latest
// stats (if it has any).
func (s *Store) LoadPool() ([]PoolEntry, error) {
	return s.loadPool(false)
}

// LoadPoolAll is LoadPool including rows already marked pending_delete, so the
// read-only list and the API can show which nodes are waiting for removal.
func (s *Store) LoadPoolAll() ([]PoolEntry, error) {
	return s.loadPool(true)
}

func (s *Store) loadPool(includePending bool) ([]PoolEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	query := `
		SELECT p.fingerprint, p.config_json, p.name, p.protocol, p.server, p.port,
		       p.first_seen_at, p.last_seen_at, p.protection_until,
		       p.pending_delete, p.pending_reason, p.pending_since,
		       s.computed_at, s.samples, s.tests, s.availability, s.median_ms,
		       s.swing_ms, s.spike_rate, s.score, s.first_ms, s.cost
		FROM node_pool p
		LEFT JOIN health_stats s ON s.fingerprint = p.fingerprint`
	if !includePending {
		query += ` WHERE p.pending_delete = 0`
	}
	rows, err := s.db.Query(query)
	if err != nil {
		return nil, fmt.Errorf("读取节点池失败: %w", err)
	}
	defer rows.Close()

	var entries []PoolEntry
	for rows.Next() {
		var (
			entry                   PoolEntry
			configJSON              string
			pendingDelete           int
			computedAt              sql.NullInt64
			samples, tests          sql.NullInt64
			availability, spikeRate sql.NullFloat64
			median, swing, score    sql.NullInt64
			first                   sql.NullInt64
			cost                    sql.NullFloat64
		)
		if err := rows.Scan(
			&entry.Node.Fingerprint, &configJSON, &entry.Node.Name, &entry.Node.Protocol,
			&entry.Node.Server, &entry.Node.Port, &entry.Node.FirstSeenAt, &entry.Node.LastSeenAt,
			&entry.Node.ProtectionUntil, &pendingDelete, &entry.Node.PendingReason, &entry.Node.PendingSince,
			&computedAt, &samples, &tests, &availability, &median, &swing, &spikeRate, &score, &first, &cost,
		); err != nil {
			return nil, fmt.Errorf("解析节点池行失败: %w", err)
		}
		entry.Node.PendingDelete = pendingDelete != 0
		if config, err := decodeConfig(configJSON); err == nil {
			entry.Node.Config = config
		} else {
			slog.Warn("节点池配置反序列化失败，已跳过该节点", "fingerprint", entry.Node.Fingerprint, "err", err)
			continue
		}
		if computedAt.Valid {
			entry.HasStats = true
			entry.Stats = Stats{
				Samples:      int(samples.Int64),
				Tests:        int(tests.Int64),
				Availability: availability.Float64,
				Median:       int(median.Int64),
				Swing:        int(swing.Int64),
				SpikeRate:    spikeRate.Float64,
				Score:        int(score.Int64),
				First:        int(first.Int64),
			}
		} else {
			// No stats row yet: -1 keeps "unknown" distinct from "0".
			entry.Stats = Stats{Swing: -1, SpikeRate: -1, Score: -1}
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历节点池失败: %w", err)
	}
	return entries, nil
}

// Fingerprints returns the set of fingerprints currently in the pool (including
// rows pending deletion). It is used to tell newly discovered nodes from known
// ones before pre-screening the new ones.
func (s *Store) Fingerprints() (map[string]struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.db.Query(`SELECT fingerprint FROM node_pool`)
	if err != nil {
		return nil, fmt.Errorf("读取节点指纹失败: %w", err)
	}
	defer rows.Close()

	out := make(map[string]struct{})
	for rows.Next() {
		var fingerprint string
		if err := rows.Scan(&fingerprint); err != nil {
			return nil, fmt.Errorf("解析节点指纹失败: %w", err)
		}
		out[fingerprint] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历节点指纹失败: %w", err)
	}
	return out, nil
}

// MarkPendingDelete flags nodes for removal after the formal check ends.
func (s *Store) MarkPendingDelete(fingerprints []string, reason string, at int64) error {
	if len(fingerprints) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("开始标记事务失败: %w", err)
	}
	defer tx.Rollback()

	statement, err := tx.Prepare(`UPDATE node_pool
		SET pending_delete = 1, pending_reason = ?, pending_since = ?
		WHERE fingerprint = ? AND pending_delete = 0`)
	if err != nil {
		return fmt.Errorf("准备标记语句失败: %w", err)
	}
	defer statement.Close()

	for _, fingerprint := range fingerprints {
		if _, err := statement.Exec(reason, at, fingerprint); err != nil {
			return fmt.Errorf("标记待删除失败: %w", err)
		}
	}
	return tx.Commit()
}

// DeletePending physically removes every pending_delete node and writes its
// cooldown row. Samples, hourly buckets and stats go with it through the
// foreign-key cascade, inside the same transaction (plan §11.3).
func (s *Store) DeletePending(at int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("开始删除事务失败: %w", err)
	}
	defer tx.Rollback()

	rows, err := tx.Query(`SELECT fingerprint, pending_reason FROM node_pool WHERE pending_delete = 1`)
	if err != nil {
		return 0, fmt.Errorf("查询待删除节点失败: %w", err)
	}
	type pending struct{ fingerprint, reason string }
	var targets []pending
	for rows.Next() {
		var item pending
		if err := rows.Scan(&item.fingerprint, &item.reason); err != nil {
			rows.Close()
			return 0, fmt.Errorf("解析待删除节点失败: %w", err)
		}
		targets = append(targets, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("遍历待删除节点失败: %w", err)
	}
	if len(targets) == 0 {
		return 0, nil
	}

	cooldown, err := tx.Prepare(`INSERT INTO node_blacklist(fingerprint, deleted_at, cooling_until, reason)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(fingerprint) DO UPDATE SET
			deleted_at = excluded.deleted_at,
			cooling_until = excluded.cooling_until,
			reason = excluded.reason`)
	if err != nil {
		return 0, fmt.Errorf("准备冷却记录失败: %w", err)
	}
	defer cooldown.Close()

	remove, err := tx.Prepare(`DELETE FROM node_pool WHERE fingerprint = ? AND pending_delete = 1`)
	if err != nil {
		return 0, fmt.Errorf("准备删除语句失败: %w", err)
	}
	defer remove.Close()

	for _, target := range targets {
		if _, err := cooldown.Exec(target.fingerprint, at, at+s.cooldownSeconds, target.reason); err != nil {
			return 0, fmt.Errorf("写入冷却记录失败: %w", err)
		}
		if _, err := remove.Exec(target.fingerprint); err != nil {
			return 0, fmt.Errorf("删除节点失败: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("提交删除事务失败: %w", err)
	}
	return len(targets), nil
}

// PruneBlacklist drops expired cooldown rows.
func (s *Store) PruneBlacklist(at int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	result, err := s.db.Exec(`DELETE FROM node_blacklist WHERE cooling_until <= ?`, at)
	if err != nil {
		return 0, fmt.Errorf("清理冷却记录失败: %w", err)
	}
	removed, _ := result.RowsAffected()
	return removed, nil
}

// PoolCounts is a read-only summary of the pool, used by the status view.
type PoolCounts struct {
	Pool          int
	Protected     int
	PendingDelete int
	Blacklisted   int
}

// Counts summarises the pool at the given time.
func (s *Store) Counts(at int64) (PoolCounts, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var counts PoolCounts
	err := s.db.QueryRow(`
		SELECT
			COALESCE(SUM(CASE WHEN pending_delete = 0 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN pending_delete = 0 AND protection_until > ? THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN pending_delete = 1 THEN 1 ELSE 0 END), 0)
		FROM node_pool`, at).Scan(&counts.Pool, &counts.Protected, &counts.PendingDelete)
	if err != nil {
		return counts, fmt.Errorf("统计节点池失败: %w", err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM node_blacklist WHERE cooling_until > ?`, at).
		Scan(&counts.Blacklisted); err != nil {
		return counts, fmt.Errorf("统计冷却记录失败: %w", err)
	}
	return counts, nil
}

// CountNewNodes counts active nodes first seen within the last 24 hours.
func (s *Store) CountNewNodes(at int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var count int
	err := s.db.QueryRow(`
		SELECT COUNT(*) FROM node_pool
		WHERE pending_delete = 0 AND first_seen_at >= ? AND first_seen_at <= ?`,
		at-int64(24*60*60), at).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("统计新入池节点失败: %w", err)
	}
	return count, nil
}

// ClearHistory removes all accumulated samples, hourly aggregates and latest
// scores, then restarts every pooled node's protection window. Pending-delete
// flags are cleared as well so those nodes are not removed immediately after
// the reset.
func (s *Store) ClearHistory(at int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("开始清空历史事务失败: %w", err)
	}
	defer tx.Rollback()

	for _, statement := range []string{
		`DELETE FROM health_samples`,
		`DELETE FROM health_hours`,
		`DELETE FROM health_first_samples`,
		`DELETE FROM health_first_hours`,
		`DELETE FROM health_stats`,
	} {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("清空健康度历史失败: %w", err)
		}
	}
	if _, err := tx.Exec(`
		UPDATE node_pool
		SET protection_until = ?, pending_delete = 0, pending_reason = '', pending_since = 0`,
		at+s.protectionSeconds); err != nil {
		return fmt.Errorf("重置节点保护期失败: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交清空历史事务失败: %w", err)
	}
	s.states = make(map[sampleClass]nodeSampleState)
	return nil
}
