package backend

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/selfhostedamnezia"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Listen        string `yaml:"listen"`
	LogLevel      string `yaml:"log_level"`
	PublicBaseURL string `yaml:"public_base_url"`
	// PublicIP pins the backend's fleet-facing public IPv4 for the provisioning
	// download's curl --resolve, so a router with broken DNS can still fetch the
	// agent binary during repair (see docs/.../dns-independent-repair-download).
	// Static, not auto-resolved: the backend may run behind split-horizon DNS
	// (e.g. rpie4 inside the operator tunnel resolves its own host to a private
	// address), so it cannot look up its own fleet-facing IP. Empty → no
	// --resolve (unchanged behaviour).
	PublicIP string `yaml:"public_ip"`
	// TrustForwardedFor -- читать ли X-Forwarded-For за частным прокси при
	// выборе ключа лимита входов. Не задан или true -- читать (как раньше);
	// false -- ключ всегда RemoteAddr (FRESH-05).
	TrustForwardedFor *bool                    `yaml:"trust_forwarded_for"`
	DBPath            string                   `yaml:"db_path"`
	Telegram          TelegramConfig           `yaml:"telegram"`
	Wizard            WizardConfig             `yaml:"wizard"`
	Dashboard         DashboardConfig          `yaml:"dashboard"`
	Heartbeat         HeartbeatConfig          `yaml:"heartbeat"`
	State             StateConfig              `yaml:"state"`
	Upstream          UpstreamConfig           `yaml:"upstream"`
	Retention         RetentionConfig          `yaml:"retention"`
	RateLimit         RateLimitConfig          `yaml:"rate_limit"`
	Amnezia           AmneziaConfig            `yaml:"amnezia_premium"`
	SelfHostedAmnezia selfhostedamnezia.Config `yaml:"amnezia_selfhosted"`
	HideMy            HideMyConfig             `yaml:"hidemyname"`
	Digest            DigestConfig             `yaml:"digest"`
	Revive            ReviveConfig             `yaml:"revive"`
	Alerts            AlertsConfig             `yaml:"alerts"`
	Notify            NotifyConfig             `yaml:"notify"`

	// storeDefaulted -- какие пути хранилищ выведены из db_path, а не заданы.
	storeDefaulted storeDefaulted
}

// DigestConfig controls the daily "dead-man" digest (🟢 monitor alive, N/M
// online). Opt-in: disabled by default. Its absence is the signal — if the
// backend dies, the digest stops arriving. Pair with an external probe
// (docs/external-uptime-probe.md) for a hard guarantee outside the failure
// domain; this is the soft, zero-extra-infra complement.

// AlertsConfig -- включение отдельных тревог.
type AlertsConfig struct {
	BypassLeak BypassLeakAlertConfig `yaml:"bypass_leak"`
}

// BypassLeakAlertConfig -- тревога «трафик мимо VPN-туннеля» (v0.56, спека A).
// Выключена по умолчанию: вердикт пишется строкой bypass_leak в events, но
// автомат тревог её не ведёт и экраны не показывают, пока неделя наблюдения
// не покажет, сколько тревог было бы.
type BypassLeakAlertConfig struct {
	Enabled bool `yaml:"enabled"`
}

// NotifyConfig -- уведомления, которые не тревоги.
type NotifyConfig struct {
	Maintenance MaintenanceNotifyConfig `yaml:"maintenance"`
}

// MaintenanceNotifyConfig -- мягкое напоминание «есть что обновить или
// перезагрузить» (v0.57, спека C). Включено по умолчанию: указатель, чтобы
// отличить «не задано» от явного false.
type MaintenanceNotifyConfig struct {
	Enabled *bool `yaml:"enabled"`
}

// IsEnabled -- включено ли напоминание; не задано -- включено.
func (c MaintenanceNotifyConfig) IsEnabled() bool { return c.Enabled == nil || *c.Enabled }

// ReviveConfig -- оживление агента на выключенном роутере.
//
// KeyFile -- файл с 32 байтами ключа в base64 (secrets/revive.key на Pi).
// Намеренно отдельный файл, а не поле в базе: утёкшая база без этого файла
// не расшифровывает пароли. В ночной архив ключ НЕ кладётся (includeReviveKey
// в cmd/backend/backup_archive.go): зашифрованные им хранилища в архиве есть,
// а ключа нет -- после восстановления на новую машину прежний revive.key
// нужно вернуть отдельно, иначе сохранённые пароли и ключи кабинетов не
// прочитать. Файла нет или длина не та --
// бэкенд стартует, а функция выключена (LoadConfig ключ не читает, это
// делает main через revive.LoadKey).
type ReviveConfig struct {
	KeyFile string `yaml:"key_file"`
}

type DigestConfig struct {
	Enabled         bool `yaml:"enabled"`
	HourMSK         int  `yaml:"hour_msk"`          // 0-23, MSK hour to post; default 9
	OnlineWindowSec int  `yaml:"online_window_sec"` // router counts as online if its last report is fresher; default 600
}

// AmneziaConfig -- хранилище ключей Amnezia Premium. В кабинет бот не ходит
// (решение оператора 16.10); старый ключ base_url в config.yaml читается и
// игнорируется.
// SecretsPath lives outside state.db; when unset it defaults to the directory
// of db_path (see ApplyStoreDefaults) and rides in the encrypted full backup.
type AmneziaConfig struct {
	SecretsPath string `yaml:"secrets_path"`
}

// HideMyConfig wires the optional HideMy.name access-code helper.
// SecretsPath lives outside state.db; when unset it defaults to the directory
// of db_path (see ApplyStoreDefaults) and rides in the encrypted full backup.
type HideMyConfig struct {
	BaseURL     string `yaml:"base_url"`
	SecretsPath string `yaml:"secrets_path"`
}

// RateLimitConfig governs per-userID throttling on /v1/report (API-06).
// Zero values disable rate limiting altogether (default in tests; production
// LoadConfig fills sane defaults).
type RateLimitConfig struct {
	ReportPerSec float64 `yaml:"report_per_sec"`
	ReportBurst  int     `yaml:"report_burst"`
}

// UpstreamConfig points the upstream version cache at the right GitHub repos.
// Both repo fields are optional — empty strings mean "skip that source"
// (the panel and smart-reply just won't surface that comparison).
// CacheTTL defaults to 12h.
type UpstreamConfig struct {
	AwgmgrRepo string        `yaml:"awgmgr_repo"`
	HrneoRepo  string        `yaml:"hrneo_repo"`
	CacheTTL   time.Duration `yaml:"cache_ttl"`
}

// RetentionConfig governs periodic DB maintenance: pruning old events,
// VACUUM to reclaim space, and WAL checkpointing. Each field 0 disables
// that operation independently — useful for tests or short-lived
// deployments.
//
// Defaults applied in LoadConfig:
//
//	EventsDays: 30
//	VacuumInterval: 168h (weekly)
//	WALCheckpointEvery: 1h
type RetentionConfig struct {
	EventsDays         int           `yaml:"events_days"`
	VacuumInterval     time.Duration `yaml:"vacuum_interval"`
	WALCheckpointEvery time.Duration `yaml:"wal_checkpoint_every"`
}

type TelegramConfig struct {
	BotTokenFile string `yaml:"bot_token_file"`
	BotToken     string `yaml:"-"`
	// ChatID и ExtraChatIDs -- наследство группы с темами (цикл 5 её убрал).
	// Не обязательны и ни на что не влияют, кроме двух вещей: на старте бот
	// стирает в группе меню команд, а дашборд показывает их в сводке.
	ChatID       int64   `yaml:"chat_id"`
	ExtraChatIDs []int64 `yaml:"extra_chat_ids"`
	AdminUserID  int64   `yaml:"admin_user_id"`
}

// WizardConfig wires the optional /v1/wizard/* endpoints. When TokenFile
// is empty OR points to a missing/empty file, the endpoints are NOT
// registered (fail-closed). To enable: put a 64-hex token (any opaque
// secret really) into the file, mode 0600 root:wgmonitor.
type WizardConfig struct {
	TokenFile         string `yaml:"token_file"`
	BackendUpdateFile string `yaml:"backend_update_file"`
	// Token is loaded from TokenFile at config-load time. Empty → feature off.
	Token string `yaml:"-"`
}

// DashboardConfig wires the optional VPS-side admin dashboard.
// When Enabled is false, dashboard routes are not registered. When Enabled
// is true, TokenFile must exist and contain a non-empty token.
type DashboardConfig struct {
	Enabled   bool   `yaml:"enabled"`
	TokenFile string `yaml:"token_file"`
	Token     string `yaml:"-"`
}

type HeartbeatConfig struct {
	StaleAfterSec       int   `yaml:"stale_after_sec"`        // legacy, applied to static if mobile_sec absent
	StaleAfterStaticSec int   `yaml:"stale_after_static_sec"` // override for static (home/office) routers
	StaleAfterMobileSec int   `yaml:"stale_after_mobile_sec"` // legacy: applied only if mobile_lifecycle=false
	ResumeGraceSec      int   `yaml:"resume_grace_sec"`       // suppress OFFLINE this long after Report.Resumed=true
	ScanIntervalSec     int   `yaml:"scan_interval_sec"`
	MobileLifecycle     *bool `yaml:"mobile_lifecycle"`       // NEW: default true. Wake-card on Resumed=true + one-shot sleep-info instead of HARD-OFFLINE.
	MobileSleepAfterSec int   `yaml:"mobile_sleep_after_sec"` // default 1800. After this many seconds of mobile silence, send one sleep info-card.
}

type StateConfig struct {
	FailThreshold          int `yaml:"fail_threshold"`
	RecoveryThreshold      int `yaml:"recovery_threshold"`
	MobileFailThreshold    int `yaml:"mobile_fail_threshold"`
	NoisyFailThreshold     int `yaml:"noisy_fail_threshold"`
	NoisyRecoveryThreshold int `yaml:"noisy_recovery_threshold"`
	RealertEverySec        int `yaml:"realert_every_sec"`
	MobileRealertEverySec  int `yaml:"mobile_realert_every_sec"`
	RealertTickSec         int `yaml:"realert_tick_sec"`
	// MuteCutoffHour — 0-23, MSK hour before which HARD alerts are muted.
	// Pointer type so omitted YAML (nil) applies the default (9) while an
	// explicit `0` (literal midnight) is honoured instead of being mistaken
	// for "not configured".
	MuteCutoffHour *int `yaml:"mute_cutoff_hour"`
}

func LoadConfig(path string) (*Config, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var cfg Config
	if err := yaml.Unmarshal(body, &cfg); err != nil {
		return nil, fmt.Errorf("yaml unmarshal: %w", err)
	}
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:8080"
	}
	if cfg.LogLevel == "" {
		cfg.LogLevel = "info"
	}
	cfg.PublicBaseURL = strings.TrimRight(strings.TrimSpace(cfg.PublicBaseURL), "/")
	cfg.PublicIP = strings.TrimSpace(cfg.PublicIP)
	if cfg.PublicIP != "" {
		if ip := net.ParseIP(cfg.PublicIP); ip == nil || ip.To4() == nil {
			return nil, fmt.Errorf("public_ip must be a valid IPv4 address, got %q", cfg.PublicIP)
		}
	}
	if cfg.DBPath == "" {
		return nil, fmt.Errorf("db_path is required")
	}
	if cfg.Telegram.BotTokenFile == "" {
		return nil, fmt.Errorf("telegram.bot_token_file is required")
	}
	tokBytes, err := os.ReadFile(cfg.Telegram.BotTokenFile)
	if err != nil {
		return nil, fmt.Errorf("read bot_token_file: %w", err)
	}
	cfg.Telegram.BotToken = strings.TrimSpace(string(tokBytes))
	if cfg.Telegram.BotToken == "" {
		return nil, fmt.Errorf("bot_token_file is empty")
	}
	if cfg.Telegram.AdminUserID == 0 {
		return nil, fmt.Errorf("telegram.admin_user_id is required")
	}
	// Wizard token is optional — empty file/path means the /v1/wizard/* feature
	// is disabled. Missing file is NOT an error (the wizard pre-rc1 didn't write
	// one; backend upgrades without immediate wizard upgrade should still boot).
	if cfg.Wizard.TokenFile != "" {
		if b, err := os.ReadFile(cfg.Wizard.TokenFile); err == nil {
			cfg.Wizard.Token = strings.TrimSpace(string(b))
		}
	}
	if cfg.Dashboard.Enabled {
		if strings.TrimSpace(cfg.Dashboard.TokenFile) == "" {
			return nil, fmt.Errorf("dashboard.token_file is required when dashboard.enabled=true")
		}
		b, err := os.ReadFile(cfg.Dashboard.TokenFile)
		if err != nil {
			return nil, fmt.Errorf("read dashboard.token_file: %w", err)
		}
		cfg.Dashboard.Token = strings.TrimSpace(string(b))
		if cfg.Dashboard.Token == "" {
			return nil, fmt.Errorf("dashboard.token_file is empty")
		}
	}
	if cfg.Heartbeat.StaleAfterSec == 0 {
		cfg.Heartbeat.StaleAfterSec = 300
	}
	if cfg.Heartbeat.StaleAfterStaticSec == 0 {
		cfg.Heartbeat.StaleAfterStaticSec = cfg.Heartbeat.StaleAfterSec
	}
	if cfg.Heartbeat.StaleAfterMobileSec == 0 {
		cfg.Heartbeat.StaleAfterMobileSec = 60 * 60
	}
	if cfg.Heartbeat.ResumeGraceSec == 0 {
		cfg.Heartbeat.ResumeGraceSec = 90
	}
	if cfg.Heartbeat.ScanIntervalSec == 0 {
		cfg.Heartbeat.ScanIntervalSec = 30
	}
	if cfg.Heartbeat.MobileLifecycle == nil {
		t := true
		cfg.Heartbeat.MobileLifecycle = &t
	}
	if cfg.Heartbeat.MobileSleepAfterSec == 0 {
		cfg.Heartbeat.MobileSleepAfterSec = 1800
	}
	if cfg.Heartbeat.MobileLifecycle != nil && *cfg.Heartbeat.MobileLifecycle && cfg.Heartbeat.MobileSleepAfterSec < 1800 {
		cfg.Heartbeat.MobileSleepAfterSec = 1800
	}
	if cfg.State.FailThreshold == 0 {
		cfg.State.FailThreshold = 3
	}
	if cfg.State.RecoveryThreshold == 0 {
		cfg.State.RecoveryThreshold = 2
	}
	if cfg.State.MobileFailThreshold == 0 {
		cfg.State.MobileFailThreshold = 6
	}
	if cfg.State.NoisyFailThreshold == 0 {
		cfg.State.NoisyFailThreshold = 6
	}
	if cfg.State.NoisyRecoveryThreshold == 0 {
		cfg.State.NoisyRecoveryThreshold = 3
	}
	if cfg.State.RealertEverySec == 0 {
		cfg.State.RealertEverySec = 6 * 3600
	}
	if cfg.State.MobileRealertEverySec == 0 {
		cfg.State.MobileRealertEverySec = 6 * 3600
	}
	if cfg.State.RealertTickSec == 0 {
		cfg.State.RealertTickSec = 300
	}
	if cfg.State.MuteCutoffHour == nil {
		v := 9
		cfg.State.MuteCutoffHour = &v
	}
	// Rate-limit defaults: 0.2 r/s × burst 5 = "1 every 5s sustained, burst
	// of 5". Reporter interval is 60s so legitimate traffic uses ~1/60 r/s
	// per agent — room for transient force_recheck/hook spikes without limiting.
	if cfg.RateLimit.ReportPerSec == 0 {
		cfg.RateLimit.ReportPerSec = 0.2
	}
	if cfg.RateLimit.ReportBurst == 0 {
		cfg.RateLimit.ReportBurst = 5
	}
	if cfg.Upstream.CacheTTL == 0 {
		cfg.Upstream.CacheTTL = 12 * time.Hour
	}
	if cfg.Retention.EventsDays == 0 {
		cfg.Retention.EventsDays = 30
	}
	if cfg.Retention.VacuumInterval == 0 {
		cfg.Retention.VacuumInterval = 168 * time.Hour
	}
	if cfg.Retention.WALCheckpointEvery == 0 {
		cfg.Retention.WALCheckpointEvery = 1 * time.Hour
	}
	if cfg.HideMy.BaseURL == "" {
		cfg.HideMy.BaseURL = "https://hide-my-name.cloud"
	}
	// JSON-хранилища без явного пути -- рядом с базой, на том же томе.
	ApplyStoreDefaults(&cfg)
	return &cfg, nil
}

// ReadBackendListen reads only the listen address from config YAML without
// opening container-only secret or token files referenced elsewhere.
func ReadBackendListen(path string) (string, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	var partial struct {
		Listen string `yaml:"listen"`
	}
	if err := yaml.Unmarshal(body, &partial); err != nil {
		return "", fmt.Errorf("yaml unmarshal: %w", err)
	}
	if partial.Listen == "" {
		return "127.0.0.1:8080", nil
	}
	return partial.Listen, nil
}

// LoadPublicBaseURL reads only public_base_url from config YAML without opening
// container-only secret or token files referenced elsewhere in backend.yaml.
func LoadPublicBaseURL(path string) (string, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	var partial struct {
		PublicBaseURL string `yaml:"public_base_url"`
	}
	if err := yaml.Unmarshal(body, &partial); err != nil {
		return "", fmt.Errorf("yaml unmarshal: %w", err)
	}
	return strings.TrimRight(strings.TrimSpace(partial.PublicBaseURL), "/"), nil
}

// DefaultReleaseCacheDir -- кэш бинарей выпуска рядом с базой (SEC-01).
func DefaultReleaseCacheDir(cfg *Config) string {
	if cfg == nil || strings.TrimSpace(cfg.DBPath) == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(cfg.DBPath), "release-cache")
}

func DefaultBackendUpdatePath(cfg *Config) string {
	if cfg == nil {
		return ""
	}
	if strings.TrimSpace(cfg.Wizard.BackendUpdateFile) != "" {
		return strings.TrimSpace(cfg.Wizard.BackendUpdateFile)
	}
	if strings.TrimSpace(cfg.DBPath) == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(cfg.DBPath), "backend-update.json")
}
