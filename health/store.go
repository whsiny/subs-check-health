package health

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	// Pure-Go SQLite driver. The project builds its release binaries with
	// CGO_ENABLED=0 (see the Makefile), so a cgo driver is not an option.
	_ "modernc.org/sqlite"

	proxies "github.com/beck-8/subs-check/proxy"
)

const (
	// DBFileName is the database file created inside the private cache dir.
	DBFileName = "health.db"
	// schemaVersion must be bumped whenever dbMigrations gains an entry.
	schemaVersion = 2
)

// dbMigrations holds one step per version bump: dbMigrations[i] upgrades the
// schema from version i to version i+1.
var dbMigrations = []func(*sql.Tx) error{
	migrateToV1,
	migrateToV2,
}

// migrateToV1 creates the initial schema.
//
// Tables and their mapping onto the plan's §5 table list:
//
//	node_pool      -> node pool with the original node config and protection
//	health_samples -> raw probe samples (the algorithm's dedup input)
//	health_hours   -> per-hour aggregates (Median/P90/Spike), the 7-day history
//	health_stats   -> latest scoring result per node
//	node_blacklist -> 7-day cooldown rows for deleted nodes
//
// health_hours is where the plan's "小时分组/每小时 Median、P90、Spike 统计"
// lives: like Bettbox, old samples are folded into hourly aggregates so scoring
// stays O(hours) per node instead of rescanning a week of raw rows.
func migrateToV1(tx *sql.Tx) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS node_pool (
			fingerprint      TEXT PRIMARY KEY,
			config_json      TEXT NOT NULL,
			name             TEXT NOT NULL,
			protocol         TEXT NOT NULL,
			server           TEXT NOT NULL,
			port             TEXT NOT NULL,
			first_seen_at    INTEGER NOT NULL,
			last_seen_at     INTEGER NOT NULL,
			protection_until INTEGER NOT NULL,
			pending_delete   INTEGER NOT NULL DEFAULT 0,
			pending_reason   TEXT NOT NULL DEFAULT '',
			pending_since    INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_node_pool_pending ON node_pool(pending_delete)`,
		`CREATE INDEX IF NOT EXISTS idx_node_pool_protection ON node_pool(protection_until)`,
		`CREATE TABLE IF NOT EXISTS health_samples (
			fingerprint TEXT NOT NULL REFERENCES node_pool(fingerprint) ON DELETE CASCADE,
			sec         INTEGER NOT NULL,
			delay_ms    INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_health_samples_node ON health_samples(fingerprint, sec)`,
		`CREATE INDEX IF NOT EXISTS idx_health_samples_sec ON health_samples(sec)`,
		`CREATE TABLE IF NOT EXISTS health_hours (
			fingerprint TEXT NOT NULL REFERENCES node_pool(fingerprint) ON DELETE CASCADE,
			hour        INTEGER NOT NULL,
			total       INTEGER NOT NULL,
			ok          INTEGER NOT NULL,
			spikes      INTEGER NOT NULL,
			median_ms   INTEGER NOT NULL,
			p90_ms      INTEGER NOT NULL,
			PRIMARY KEY (fingerprint, hour)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_health_hours_hour ON health_hours(hour)`,
		`CREATE TABLE IF NOT EXISTS health_stats (
			fingerprint   TEXT PRIMARY KEY REFERENCES node_pool(fingerprint) ON DELETE CASCADE,
			computed_at   INTEGER NOT NULL,
			samples       INTEGER NOT NULL,
			tests         INTEGER NOT NULL,
			availability  REAL NOT NULL,
			median_ms     INTEGER NOT NULL,
			swing_ms      INTEGER NOT NULL,
			spike_rate    REAL NOT NULL,
			score         INTEGER NOT NULL,
			cost          REAL,
			filter_pass   INTEGER NOT NULL DEFAULT 0,
			marked_delete INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS node_blacklist (
			fingerprint   TEXT PRIMARY KEY,
			deleted_at    INTEGER NOT NULL,
			cooling_until INTEGER NOT NULL,
			reason        TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_blacklist_cooling ON node_blacklist(cooling_until)`,
	}
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("执行建表语句失败: %w", err)
		}
	}
	return nil
}

// migrateToV2 adds Bettbox 1.20.6's first-delay series and hourly min/max
// columns. Existing rows remain unified samples; the first-delay tables are
// created separately so the existing health_hours primary key stays valid.
func migrateToV2(tx *sql.Tx) error {
	statements := []string{
		`ALTER TABLE health_samples ADD COLUMN first_delay INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE health_hours ADD COLUMN min_ms INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE health_hours ADD COLUMN max_ms INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE health_stats ADD COLUMN first_ms INTEGER NOT NULL DEFAULT 0`,
		`CREATE TABLE IF NOT EXISTS health_first_samples (
			fingerprint TEXT NOT NULL REFERENCES node_pool(fingerprint) ON DELETE CASCADE,
			sec         INTEGER NOT NULL,
			delay_ms    INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_health_first_samples_node ON health_first_samples(fingerprint, sec)`,
		`CREATE INDEX IF NOT EXISTS idx_health_first_samples_sec ON health_first_samples(sec)`,
		`CREATE TABLE IF NOT EXISTS health_first_hours (
			fingerprint TEXT NOT NULL REFERENCES node_pool(fingerprint) ON DELETE CASCADE,
			hour        INTEGER NOT NULL,
			total       INTEGER NOT NULL,
			ok          INTEGER NOT NULL,
			spikes      INTEGER NOT NULL,
			median_ms   INTEGER NOT NULL,
			p90_ms      INTEGER NOT NULL,
			min_ms      INTEGER NOT NULL DEFAULT 0,
			max_ms      INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (fingerprint, hour)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_health_first_hours_hour ON health_first_hours(hour)`,
	}
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("执行 1.20.6 健康度迁移失败: %w", err)
		}
	}

	// Backfill min/max for hours that still have raw samples. Older hours
	// without raw data keep 0/0 until new samples rebuild them.
	rows, err := tx.Query(`SELECT fingerprint, sec, delay_ms FROM health_samples WHERE first_delay = 0 AND delay_ms > 0`)
	if err != nil {
		return fmt.Errorf("读取迁移样本失败: %w", err)
	}
	type minMax struct {
		min, max int
		hour     int64
	}
	bounds := make(map[[2]interface{}]minMax)
	for rows.Next() {
		var fingerprint string
		var sec int64
		var delay int
		if err := rows.Scan(&fingerprint, &sec, &delay); err != nil {
			rows.Close()
			return fmt.Errorf("解析迁移样本失败: %w", err)
		}
		key := [2]interface{}{fingerprint, hourOf(sec)}
		current, ok := bounds[key]
		if !ok {
			bounds[key] = minMax{min: delay, max: delay, hour: hourOf(sec)}
		} else {
			if delay < current.min {
				current.min = delay
			}
			if delay > current.max {
				current.max = delay
			}
			bounds[key] = current
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("遍历迁移样本失败: %w", err)
	}
	for key, bound := range bounds {
		fingerprint := key[0].(string)
		if _, err := tx.Exec(
			`UPDATE health_hours SET min_ms = ?, max_ms = ? WHERE fingerprint = ? AND hour = ?`,
			bound.min, bound.max, fingerprint, bound.hour,
		); err != nil {
			return fmt.Errorf("回填小时延迟范围失败: %w", err)
		}
	}
	return nil
}

// Store owns the health SQLite database.
//
// Writes are serialised through mu and the pool is capped at a single
// connection: SQLite allows one writer at a time, and keeping the whole
// connection pool at one connection turns contention into an in-process wait
// instead of a "database is locked" error. Reads happen on the same connection,
// which WAL makes cheap.
type Store struct {
	db   *sql.DB
	mu   sync.Mutex
	path string
	// Runtime policy values. Defaults mirror the original fixed constants and
	// can be overridden by the health config after OpenStore.
	protectionSeconds int64
	cooldownSeconds   int64
	historyRetention  int64
	rawRetention      int64
	// states caches each node's running de-duplication state so the common path
	// needs no query. Entries are populated lazily and pruned with the pool.
	states map[sampleClass]nodeSampleState
}

// OpenStore opens (creating if needed) the health database in dir, which should
// be the private cache directory so the file inherits 0700/0600 permissions.
func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("创建健康度数据目录失败: %w", err)
	}
	path := filepath.Join(dir, DBFileName)

	dsn := "file:" + filepath.ToSlash(path) +
		"?_pragma=busy_timeout(5000)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(NORMAL)" +
		"&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开健康度数据库失败: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetConnMaxLifetime(0)

	store := &Store{
		db:                db,
		path:              path,
		protectionSeconds: int64(ProtectionDuration.Seconds()),
		cooldownSeconds:   BlacklistCooldown,
		historyRetention:  retention,
		rawRetention:      RawSampleRetention,
		states:            make(map[sampleClass]nodeSampleState),
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("连接健康度数据库失败: %w", err)
	}
	if err := store.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	if err := store.ensureFingerprintScheme(); err != nil {
		db.Close()
		return nil, err
	}
	store.restrictPermissions()
	return store, nil
}

// SetPolicy overrides the runtime lifetime/retention values from config. Zero
// or negative values keep the existing default.
func (s *Store) SetPolicy(protection, cooldown, history, raw time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if protection > 0 {
		s.protectionSeconds = int64(protection.Seconds())
	}
	if cooldown > 0 {
		s.cooldownSeconds = int64(cooldown.Seconds())
	}
	if history > 0 {
		s.historyRetention = int64(history.Seconds())
	}
	if raw > 0 {
		s.rawRetention = int64(raw.Seconds())
	}
}

// Path returns the database file path.
func (s *Store) Path() string { return s.path }

// Close releases the database handle.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// restrictPermissions keeps the database (and its WAL sidecars) readable only by
// the running user, as required for files that hold node credentials.
func (s *Store) restrictPermissions() {
	for _, name := range []string{s.path, s.path + "-wal", s.path + "-shm"} {
		if _, err := os.Stat(name); err != nil {
			continue
		}
		if err := os.Chmod(name, 0o600); err != nil {
			slog.Debug("设置健康度数据库权限失败", "file", filepath.Base(name), "err", err)
		}
	}
}

// migrate applies every pending schema migration, recording the resulting
// version in schema_meta so a restart can resume from the right place.
func (s *Store) migrate() error {
	const createMeta = `CREATE TABLE IF NOT EXISTS schema_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)`
	if _, err := s.db.Exec(createMeta); err != nil {
		return fmt.Errorf("创建 schema_meta 失败: %w", err)
	}

	version := 0
	var raw string
	err := s.db.QueryRow(`SELECT value FROM schema_meta WHERE key = 'version'`).Scan(&raw)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		version = 0
	case err != nil:
		return fmt.Errorf("读取数据库版本失败: %w", err)
	default:
		parsed, convErr := strconv.Atoi(raw)
		if convErr != nil {
			return fmt.Errorf("数据库版本号非法 %q: %w", raw, convErr)
		}
		version = parsed
	}

	if version > schemaVersion {
		return fmt.Errorf("健康度数据库版本 %d 高于当前程序支持的 %d，请升级程序", version, schemaVersion)
	}
	if version == schemaVersion {
		return nil
	}

	for i := version; i < schemaVersion; i++ {
		tx, err := s.db.Begin()
		if err != nil {
			return fmt.Errorf("开始迁移事务失败: %w", err)
		}
		if err := dbMigrations[i](tx); err != nil {
			tx.Rollback()
			return fmt.Errorf("迁移到版本 %d 失败: %w", i+1, err)
		}
		if _, err := tx.Exec(
			`INSERT INTO schema_meta(key, value) VALUES('version', ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			strconv.Itoa(i+1),
		); err != nil {
			tx.Rollback()
			return fmt.Errorf("写入数据库版本失败: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("提交迁移事务失败: %w", err)
		}
		slog.Info("健康度数据库已迁移", "from", i, "to", i+1)
	}
	return nil
}

// now is overridable in tests.
var now = func() int64 { return time.Now().Unix() }

// fingerprintSchemeKey records which fingerprint definition produced the rows in
// node_pool.
const fingerprintSchemeKey = "fingerprint_scheme"

// ensureFingerprintScheme rebuilds the pool when the fingerprint definition has
// changed.
//
// A stored fingerprint is only meaningful for the field set that produced it, so
// keeping rows written under an older definition would silently mismatch every
// node (they would all look "new" anyway, each carrying a stale protection
// window). Clearing the pool is the honest option, and it is recorded so the
// rebuild happens exactly once per definition change.
func (s *Store) ensureFingerprintScheme() error {
	current := strconv.Itoa(proxies.FingerprintVersion)

	var stored string
	err := s.db.QueryRow(`SELECT value FROM schema_meta WHERE key = ?`, fingerprintSchemeKey).Scan(&stored)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return s.writeFingerprintScheme(current, false)
	case err != nil:
		return fmt.Errorf("读取指纹定义版本失败: %w", err)
	}
	if stored == current {
		return nil
	}
	slog.Warn("节点指纹定义已变更，重建健康度节点池",
		"from", stored, "to", current,
		"说明", "旧指纹对应的节点池、样本、统计与冷却记录已清空")
	return s.writeFingerprintScheme(current, true)
}

func (s *Store) writeFingerprintScheme(value string, clear bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("开始指纹定义迁移事务失败: %w", err)
	}
	defer tx.Rollback()

	if clear {
		// Children first is not required (the foreign keys cascade), but being
		// explicit keeps the intent readable.
		for _, statement := range []string{
			`DELETE FROM health_samples`,
			`DELETE FROM health_hours`,
			`DELETE FROM health_first_samples`,
			`DELETE FROM health_first_hours`,
			`DELETE FROM health_stats`,
			`DELETE FROM node_pool`,
			`DELETE FROM node_blacklist`,
		} {
			if _, err := tx.Exec(statement); err != nil {
				return fmt.Errorf("清空健康度数据失败: %w", err)
			}
		}
	}
	if _, err := tx.Exec(
		`INSERT INTO schema_meta(key, value) VALUES(?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		fingerprintSchemeKey, value,
	); err != nil {
		return fmt.Errorf("写入指纹定义版本失败: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交指纹定义迁移失败: %w", err)
	}
	if clear {
		s.states = make(map[sampleClass]nodeSampleState)
	}
	return nil
}
