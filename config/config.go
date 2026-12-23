package config

import _ "embed"

type Config struct {
	PrintProgress        bool      `yaml:"print-progress"`
	IPv6                 bool      `yaml:"ipv6"`
	Concurrent           int       `yaml:"concurrent"`
	SpeedConcurrent      int       `yaml:"speed-concurrent"`
	MediaConcurrent      int       `yaml:"media-concurrent"`
	ShuffleTestOrder     bool      `yaml:"shuffle-test-order"`
	CheckInterval        int       `yaml:"check-interval"`
	CronExpression       string    `yaml:"cron-expression"`
	AliveTestUrl         string    `yaml:"alive-test-url"`
	SpeedTestUrl         string    `yaml:"speed-test-url"`
	DownloadTimeout      int       `yaml:"download-timeout"`
	DownloadMB           int       `yaml:"download-mb"`
	TotalSpeedLimit      int       `yaml:"total-speed-limit"`
	MinSpeed             int       `yaml:"min-speed"`
	Timeout              int       `yaml:"timeout"`
	MediaCheckTimeout    int       `yaml:"media-check-timeout"`
	FilterRegex          string    `yaml:"filter-regex"`
	SaveMethod           string    `yaml:"save-method"`
	WebDAVURL            string    `yaml:"webdav-url"`
	WebDAVUsername       string    `yaml:"webdav-username"`
	WebDAVPassword       string    `yaml:"webdav-password"`
	GithubToken          string    `yaml:"github-token"`
	GithubGistID         string    `yaml:"github-gist-id"`
	GithubAPIMirror      string    `yaml:"github-api-mirror"`
	WorkerURL            string    `yaml:"worker-url"`
	WorkerToken          string    `yaml:"worker-token"`
	S3Endpoint           string    `yaml:"s3-endpoint"`
	S3AccessID           string    `yaml:"s3-access-id"`
	S3SecretKey          string    `yaml:"s3-secret-key"`
	S3Bucket             string    `yaml:"s3-bucket"`
	S3UseSSL             bool      `yaml:"s3-use-ssl"`
	S3BucketLookup       string    `yaml:"s3-bucket-lookup"`
	SubUrlsReTry         int       `yaml:"sub-urls-retry"`
	SubUrlsRetryInterval int       `yaml:"sub-urls-retry-interval"`
	SubUrlsTimeout       int       `yaml:"sub-urls-timeout"`
	SubUrlsConcurrent    int       `yaml:"sub-urls-concurrent"`
	SubUrlsGetUA         string    `yaml:"sub-urls-get-ua"`
	SubUrlsRemote        []string  `yaml:"sub-urls-remote"`
	SubUrls              []string  `yaml:"sub-urls"`
	SuccessRate          float32   `yaml:"success-rate"`
	MihomoApiUrl         string    `yaml:"mihomo-api-url"`
	MihomoApiSecret      string    `yaml:"mihomo-api-secret"`
	ListenPort           string    `yaml:"listen-port"`
	RenameNode           bool      `yaml:"rename-node"`
	OutputDir            string    `yaml:"output-dir"`
	AppriseApiServer     string    `yaml:"apprise-api-server"`
	RecipientUrl         []string  `yaml:"recipient-url"`
	NotifyTitle          string    `yaml:"notify-title"`
	SubStorePort         string    `yaml:"sub-store-port"`
	SubStorePath         string    `yaml:"sub-store-path"`
	SubStoreSyncCron     string    `yaml:"sub-store-sync-cron"`
	SubStorePushService  string    `yaml:"sub-store-push-service"`
	SubStoreProduceCron  string    `yaml:"sub-store-produce-cron"`
	MihomoOverwriteUrl   string    `yaml:"mihomo-overwrite-url"`
	MediaCheck           bool      `yaml:"media-check"`
	Platforms            []string  `yaml:"platforms"`
	SuccessLimit         int32     `yaml:"success-limit"`
	NodePrefix           string    `yaml:"node-prefix"`
	NodeType             []string  `yaml:"node-type"`
	EnableWebUI          bool      `yaml:"enable-web-ui"`
	APIKey               string    `yaml:"api-key"`
	GithubProxy          string    `yaml:"github-proxy"`
	Proxy                string    `yaml:"proxy"`
	CallbackScript       string    `yaml:"callback-script"`
	Filter               []string  `yaml:"filter"`
	KeepDays             int       `yaml:"keep-days"`
	DNS                  DNSConfig `yaml:"dns"`
	Health               Health    `yaml:"health"`
}

// DNSConfig selects the resolver used by every proxy probe.
// Leaving Enable=false uses mihomo's SystemResolver.
type DNSConfig struct {
	Enable                bool     `yaml:"enable"`
	Nameserver            []string `yaml:"nameserver"`
	ProxyServerNameserver []string `yaml:"proxy-server-nameserver"`
	DefaultNameserver     []string `yaml:"default-nameserver"`
}

// Health controls the optional node-health sampling module.
//
// Only the sampling gate and the filtering rule are user configurable; every
// scoring parameter is fixed in the health package on purpose, so there is no
// way to tune the algorithm from the config file or the Web UI.
type Health struct {
	Enabled    bool   `yaml:"enabled"`
	FilterMode string `yaml:"filter_mode"` // score | latency | both | cost
	MinScore   int    `yaml:"min_score"`
	MaxLatency int    `yaml:"max_latency"` // ms, compared against the weighted median
	// MaxCost is the upper bound used by FilterMode=cost: a node passes when
	// Cost < MaxCost. Zero disables the upper bound (mirrors the reference
	// config's "0 = 不限制").
	MaxCost int `yaml:"max_cost"`
	// MinTests requires at least this many tests before a node may pass the
	// filter. Nodes with fewer tests are excluded (not deleted), because there is
	// not enough evidence yet. Zero disables the gate.
	MinTests int `yaml:"min_tests"`

	// Operational settings. Zero values are filled with the defaults by
	// health.Normalize so existing config files keep working unchanged.
	SampleIntervalMinutes int    `yaml:"sample_interval_minutes"`
	RoundBudgetSeconds    int    `yaml:"round_budget_seconds"`
	SampleConcurrency     int    `yaml:"sample_concurrency"`
	ProbeTimeoutMs        int    `yaml:"probe_timeout_ms"`
	TestURL               string `yaml:"test_url"`
	ProtectionDays        int    `yaml:"protection_days"`
	CooldownDays          int    `yaml:"cooldown_days"`
	HistoryDays           int    `yaml:"history_days"`
	RawRetentionHours     int    `yaml:"raw_retention_hours"`
}

// Filter modes accepted by Health.FilterMode. The zero value means "unset".
const (
	HealthFilterScore   = "score"
	HealthFilterLatency = "latency"
	HealthFilterBoth    = "both"
	HealthFilterCost    = "cost"
)

// HealthDefaults returns the values used when the config file has no health
// section at all (or leaves individual fields empty).
func HealthDefaults() Health {
	return Health{
		Enabled:               false,
		FilterMode:            HealthFilterBoth,
		MinScore:              60,
		MaxLatency:            300,
		MaxCost:               400,
		MinTests:              21,
		SampleIntervalMinutes: 10,
		RoundBudgetSeconds:    240,
		SampleConcurrency:     32,
		ProbeTimeoutMs:        5000,
		TestURL:               "http://www.google.com/blank.html",
		ProtectionDays:        3,
		CooldownDays:          7,
		HistoryDays:           7,
		RawRetentionHours:     24,
	}
}

var GlobalConfig = &Config{
	// 新增配置，给未更改配置文件的用户一个默认值
	IPv6:               true,
	ListenPort:         ":8199",
	NotifyTitle:        "🔔 节点状态更新",
	MihomoOverwriteUrl: "http://127.0.0.1:8199/sub/ACL4SSR_Online_Full.yaml",
	MediaCheckTimeout:  10,
	Platforms:          []string{"openai", "youtube", "netflix", "disney", "gemini", "iprisk"},
	DownloadMB:         20,
	AliveTestUrl:       "http://gstatic.com/generate_204",
	SubUrlsGetUA:       "clash.meta (https://github.com/beck-8/subs-check)",
	SubUrlsReTry:       3,
	SubUrlsConcurrent:  20,
	Health:             HealthDefaults(),
}

//go:embed config.example.yaml
var DefaultConfigTemplate []byte

var GlobalProxies []map[string]any
