package actions

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/Jkaotlic/wg-monitor/internal/agent/dnswatchcfg"
)

// Agent-side config editing. Lets the operator change a SAFE whitelist of
// config.yaml settings on the router and restart the agent to apply them —
// without SSH. backend.url / backend.token are deliberately NOT here: re-pointing
// the backend is fleet-takeover blast radius and stays on the wizard/CLI path
// (update_backend_url). See feedback_dashboard_security_boundary.

// agentConfigField maps a flat command arg to a config.yaml section/key. Only
// keys listed here can be changed via update_agent_config.
type agentConfigField struct {
	Arg     string
	Section string
	Key     string
	Kind    string // "int" | "bool" | "string"
}

var agentConfigWhitelist = []agentConfigField{
	{"interval_sec", "agent", "interval_sec", "int"},
	{"wake_hooks_off", "agent", "wake_hooks_off", "bool"},
	{"awgm_base_url", "awg_manager", "base_url", "string"},
	{"awgm_login", "awg_manager", "login", "string"},
	{"external_reach_enabled", "external_reach", "enabled", "bool"},
	{"external_reach_fail_threshold", "external_reach", "fail_threshold", "int"},
	{"allow_router_reboot", "maintenance", "allow_router_reboot", "bool"},
	{"allow_firmware_install", "maintenance", "allow_firmware_install", "bool"},
	// DNS-сторож (спека dns-watchdog, «Решения 11.09.2026»): удалённо правятся
	// только эти четыре скаляра; пороги, интервал и список кандидатов -- в файле.
	{"dns_watchdog_enabled", "dns_watchdog", "enabled", "bool"},
	{"dns_watchdog_endpoint", "dns_watchdog", "endpoint", "string"},
	{"dns_watchdog_canary_domain", "dns_watchdog", "canary_domain", "string"},
	{"dns_watchdog_bootstrap_ip", "dns_watchdog", "bootstrap_ip", "string"},
}

// dnsWatchdogMaskedPath replaces the endpoint path in every view: the path is
// the secret that opens the operator's own resolver.
const dnsWatchdogMaskedPath = "/***"

// agentConfigFile is the minimal subset of config.yaml we read back. yaml.v3
// silently ignores the keys we don't list, so this parses any real config.
type agentConfigFile struct {
	Agent struct {
		IntervalSec  int  `yaml:"interval_sec"`
		WakeHooksOff bool `yaml:"wake_hooks_off"`
	} `yaml:"agent"`
	AwgManager struct {
		BaseURL  string `yaml:"base_url"`
		URLAlias string `yaml:"url"`
		Login    string `yaml:"login"`
	} `yaml:"awg_manager"`
	ExternalReach struct {
		Enabled       bool `yaml:"enabled"`
		FailThreshold int  `yaml:"fail_threshold"`
	} `yaml:"external_reach"`
	Maintenance struct {
		AllowRouterReboot    bool `yaml:"allow_router_reboot"`
		AllowFirmwareInstall bool `yaml:"allow_firmware_install"`
	} `yaml:"maintenance"`
	DNSWatchdog struct {
		Enabled      bool   `yaml:"enabled"`
		Endpoint     string `yaml:"endpoint"`
		CanaryDomain string `yaml:"canary_domain"`
		BootstrapIP  string `yaml:"bootstrap_ip"`
	} `yaml:"dns_watchdog"`
}

// AgentConfigView is the JSON the agent returns for agent_config_get. ConfigKind
// is a discriminator so the dashboard can recognise and prefill from it.
type AgentConfigView struct {
	ConfigKind                 string `json:"config_kind"`
	IntervalSec                int    `json:"interval_sec"`
	WakeHooksOff               bool   `json:"wake_hooks_off"`
	AWGMBaseURL                string `json:"awgm_base_url"`
	AWGMLogin                  string `json:"awgm_login"`
	ExternalReachEnabled       bool   `json:"external_reach_enabled"`
	ExternalReachFailThreshold int    `json:"external_reach_fail_threshold"`
	AllowRouterReboot          bool   `json:"allow_router_reboot"`
	AllowFirmwareInstall       bool   `json:"allow_firmware_install"`
	DNSWatchdogEnabled         bool   `json:"dns_watchdog_enabled"`
	DNSWatchdogEndpoint        string `json:"dns_watchdog_endpoint"` // masked: https://<host>/***
	DNSWatchdogCanaryDomain    string `json:"dns_watchdog_canary_domain"`
	DNSWatchdogBootstrapIP     string `json:"dns_watchdog_bootstrap_ip"`
	ConfigPath                 string `json:"config_path"`
}

// GetAgentConfig returns the safe config subset as JSON for the dashboard to
// prefill its editor.
func GetAgentConfig(configPath string) (string, error) {
	if configPath == "" {
		return "", fmt.Errorf("agent_config_get: config path not set on runner")
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return "", fmt.Errorf("agent_config_get: read config: %w", err)
	}
	var f agentConfigFile
	if err := yaml.Unmarshal(raw, &f); err != nil {
		return "", fmt.Errorf("agent_config_get: parse config: %w", err)
	}
	baseURL := f.AwgManager.BaseURL
	if baseURL == "" {
		baseURL = f.AwgManager.URLAlias
	}
	view := AgentConfigView{
		ConfigKind:                 "agent",
		IntervalSec:                f.Agent.IntervalSec,
		WakeHooksOff:               f.Agent.WakeHooksOff,
		AWGMBaseURL:                baseURL,
		AWGMLogin:                  f.AwgManager.Login,
		ExternalReachEnabled:       f.ExternalReach.Enabled,
		ExternalReachFailThreshold: f.ExternalReach.FailThreshold,
		AllowRouterReboot:          f.Maintenance.AllowRouterReboot,
		AllowFirmwareInstall:       f.Maintenance.AllowFirmwareInstall,
		DNSWatchdogEnabled:         f.DNSWatchdog.Enabled,
		DNSWatchdogEndpoint:        maskDNSWatchdogEndpoint(f.DNSWatchdog.Endpoint),
		DNSWatchdogCanaryDomain:    f.DNSWatchdog.CanaryDomain,
		DNSWatchdogBootstrapIP:     f.DNSWatchdog.BootstrapIP,
		ConfigPath:                 configPath,
	}
	b, err := json.Marshal(view)
	if err != nil {
		return "", fmt.Errorf("agent_config_get: encode: %w", err)
	}
	return string(b), nil
}

type agentConfigChange struct {
	section, key, value, tag string
}

// UpdateAgentConfig applies the whitelisted changes present in args to
// config.yaml (preserving comments and untouched keys via the yaml.Node API),
// then schedules an agent restart so the new values take effect. Only keys the
// operator actually set are touched — a partial patch, never a full rewrite.
func UpdateAgentConfig(_ context.Context, args map[string]any, configPath, watchdogStatePath string) (string, error) {
	if configPath == "" {
		return "", fmt.Errorf("update_agent_config: config path not set on runner")
	}
	changes, err := normalizeAgentConfigChanges(args)
	if err != nil {
		return "", err
	}
	if len(changes) == 0 {
		return "", fmt.Errorf("update_agent_config: no recognized settings to change")
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return "", fmt.Errorf("update_agent_config: read config: %w", err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return "", fmt.Errorf("update_agent_config: parse config: %w", err)
	}
	var before agentConfigFile
	_ = yaml.Unmarshal(raw, &before) // doc already parsed: the same bytes
	for _, ch := range changes {
		if ch.section == "awg_manager" && ch.key == "base_url" {
			if err := awgmBaseURLChangeAllowed(awgmCurrentBaseURL(before), ch.value); err != nil {
				return "", err
			}
		}
	}
	applied := make([]string, 0, len(changes))
	for _, ch := range changes {
		if err := setConfigValue(&doc, ch.section, ch.key, ch.value, ch.tag); err != nil {
			return "", fmt.Errorf("update_agent_config: %w", err)
		}
		shown := ch.value
		if ch.section == "dns_watchdog" && ch.key == "endpoint" {
			// The command result lands on the dashboard: the path is the secret.
			shown = maskDNSWatchdogEndpoint(shown)
		}
		applied = append(applied, ch.section+"."+ch.key+"="+shown)
	}
	out, err := yaml.Marshal(&doc)
	if err != nil {
		return "", fmt.Errorf("update_agent_config: marshal config: %w", err)
	}
	// Re-parse the result so we never write a config the agent can't load.
	var check agentConfigFile
	if err := yaml.Unmarshal(out, &check); err != nil {
		return "", fmt.Errorf("update_agent_config: result would not parse: %w", err)
	}
	// An enabled watchdog without a usable endpoint would not run: the agent's
	// LoadConfig switches such a block off and only logs its ConfigError, so a
	// restart into it would quietly leave the watchdog disabled. Refuse it
	// here, where the command result reaches the dashboard.
	if check.DNSWatchdog.Enabled && dnswatchcfg.ValidateEndpoint(strings.TrimSpace(check.DNSWatchdog.Endpoint)) != nil {
		return "", fmt.Errorf("update_agent_config: dns_watchdog_enabled needs dns_watchdog_endpoint (https://…) set first")
	}
	if err := refuseStrandingWatchdog(before, check, watchdogStatePath); err != nil {
		return "", err
	}
	tmp := configPath + ".tmp"
	if err := os.WriteFile(tmp, out, 0600); err != nil {
		return "", fmt.Errorf("update_agent_config: write temp: %w", err)
	}
	if err := os.Rename(tmp, configPath); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("update_agent_config: rename: %w", err)
	}
	// Гонка «проверка записи -> перезапуск через 2 с»: пока файл писался, сторож
	// мог уйти на запасные, а перезапуск в выключенный или перенесённый блок
	// оставил бы роутер там до перезагрузки. Запись читается заново; если
	// теперь она держит роутер -- прежний файл возвращается и перезапуска нет.
	if watchdogEditNeedsHold(before, check) {
		afterWatchdogConfigWritten()
		if err := refuseStrandingWatchdog(before, check, watchdogStatePath); err != nil {
			// Откат не удался -- в конфиге остаётся новая запись, и об этом
			// должен знать журнал (только причина, содержимое файла не пишем).
			if werr := os.WriteFile(tmp, raw, 0600); werr != nil {
				slog.Warn("update_agent_config: откат конфига не записан", "err", werr)
			} else if rerr := os.Rename(tmp, configPath); rerr != nil {
				_ = os.Remove(tmp)
				slog.Warn("update_agent_config: откат конфига не переименован", "err", rerr)
			}
			return "", err
		}
	}
	scheduleURLUpdateRestart()
	return "config updated (" + strings.Join(applied, ", ") + "); restarting agent", nil
}

// awgmCurrentBaseURL -- адрес awg-manager, которым агент пользуется сейчас:
// та же цепочка, что AwgManagerConfig.URL (base_url, затем url, затем
// адрес по умолчанию).
func awgmCurrentBaseURL(f agentConfigFile) string {
	if s := strings.TrimSpace(f.AwgManager.BaseURL); s != "" {
		return s
	}
	if s := strings.TrimSpace(f.AwgManager.URLAlias); s != "" {
		return s
	}
	return "http://127.0.0.1:2222"
}

// awgmBaseURLChangeAllowed -- AGENT-06. На awgm_base_url агент шлёт логин и
// пароль awg-manager. Команда приходит с бэкенда, и смена адреса на чужой
// хост увела бы пароль наружу. Удалённо разрешено: пусто (адрес по
// умолчанию), тот же хост (порт, схема и путь -- можно), loopback и частные
// сети (RFC1918, ULA) -- панель живёт на самом роутере или в его LAN.
// Любой другой адрес меняется только руками в config.yaml на роутере.
func awgmBaseURLChangeAllowed(current, next string) error {
	next = strings.TrimSpace(next)
	if next == "" {
		return nil
	}
	nu, err := url.Parse(next)
	if err != nil || nu.Hostname() == "" {
		return fmt.Errorf("update_agent_config: awgm_base_url must be an absolute http(s) URL")
	}
	host := strings.ToLower(nu.Hostname())
	if host == "localhost" {
		return nil
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if ip.IsLoopback() || ip.IsPrivate() {
			return nil
		}
	}
	if cu, err := url.Parse(strings.TrimSpace(current)); err == nil && cu.Hostname() != "" &&
		strings.EqualFold(cu.Hostname(), host) {
		return nil
	}
	return fmt.Errorf("update_agent_config: awgm_base_url may only move to the same host, loopback or a private network — the awg-manager password is sent there; change it in config.yaml on the router")
}

// watchdogEditNeedsHold: правка выключает работавший сторож или переносит его
// на другой endpoint -- ровно те правки, которым нужна чистая запись.
func watchdogEditNeedsHold(before, after agentConfigFile) bool {
	wasOn := before.DNSWatchdog.Enabled &&
		dnswatchcfg.ValidateEndpoint(strings.TrimSpace(before.DNSWatchdog.Endpoint)) == nil &&
		dnswatchcfg.ValidateBootstrapIP(before.DNSWatchdog.BootstrapIP) == nil &&
		dnswatchcfg.ValidateCanary(before.DNSWatchdog.CanaryDomain) == nil
	turnsOff := wasOn && !after.DNSWatchdog.Enabled
	moves := wasOn && after.DNSWatchdog.Enabled &&
		strings.TrimSpace(before.DNSWatchdog.Endpoint) != strings.TrimSpace(after.DNSWatchdog.Endpoint)
	return turnsOff || moves
}

// afterWatchdogConfigWritten -- шов для теста: сторож работает, пока правка
// ложится на диск, и может уйти на запасные между проверкой записи и записью.
var afterWatchdogConfigWritten = func() {}

// refuseStrandingWatchdog: the watchdog's switches live only in the router's
// running config. Switched off while it holds the router — on the fallback
// resolvers, mid-switch or with its lines unsettled — it would leave the router
// there until a reboot; a new endpoint would make its own line unrecognisable.
// The agent does not undo DNS itself (the own resolver may be the dead one):
// it refuses, and says when it can be done.
func refuseStrandingWatchdog(before, after agentConfigFile, statePath string) error {
	// A file that says enabled: true does not mean the watchdog runs: LoadConfig
	// (dnsWatchdogConfigProblem) switches an unusable block off on load and only
	// logs it. "Was on" has to mirror exactly what LoadConfig checks, or a
	// config LoadConfig would already refuse locks every edit here forever.
	if !watchdogEditNeedsHold(before, after) {
		return nil
	}
	hold, err := dnswatchcfg.Hold(statePath)
	if err != nil {
		return fmt.Errorf("update_agent_config: не удалось прочитать состояние сторожа DNS, поэтому выключать его или менять сервер небезопасно: %v", err)
	}
	if hold == "" {
		return nil
	}
	return fmt.Errorf("update_agent_config: сторож DNS сейчас держит роутер на запасных DNS-серверах или не закончил уборку после них. Выключить его или сменить сервер можно, когда он вернётся на свой сервер, или после перезагрузки роутера")
}

func normalizeAgentConfigChanges(args map[string]any) ([]agentConfigChange, error) {
	out := make([]agentConfigChange, 0, len(agentConfigWhitelist))
	for _, f := range agentConfigWhitelist {
		v, ok := args[f.Arg]
		if !ok {
			continue
		}
		switch f.Kind {
		case "int":
			n, err := agentConfigInt(v)
			if err != nil {
				return nil, fmt.Errorf("update_agent_config: %s: %v", f.Arg, err)
			}
			if err := validateAgentConfigInt(f.Arg, n); err != nil {
				return nil, err
			}
			out = append(out, agentConfigChange{f.Section, f.Key, strconv.Itoa(n), "!!int"})
		case "bool":
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("update_agent_config: %s must be true or false", f.Arg)
			}
			out = append(out, agentConfigChange{f.Section, f.Key, strconv.FormatBool(b), "!!bool"})
		case "string":
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("update_agent_config: %s must be a string", f.Arg)
			}
			s = strings.TrimSpace(s)
			if err := validateAgentConfigString(f.Arg, s); err != nil {
				return nil, err
			}
			out = append(out, agentConfigChange{f.Section, f.Key, s, "!!str"})
		}
	}
	return out, nil
}

func agentConfigInt(v any) (int, error) {
	switch n := v.(type) {
	case int:
		return n, nil
	case int64:
		return int(n), nil
	case float64:
		return int(n), nil
	case json.Number:
		i, err := n.Int64()
		return int(i), err
	case string:
		return strconv.Atoi(strings.TrimSpace(n))
	default:
		return 0, fmt.Errorf("must be an integer")
	}
}

func validateAgentConfigInt(arg string, n int) error {
	switch arg {
	case "interval_sec":
		if n < 10 || n > 86400 {
			return fmt.Errorf("update_agent_config: interval_sec must be 10..86400 seconds")
		}
	case "external_reach_fail_threshold":
		if n < 1 || n > 20 {
			return fmt.Errorf("update_agent_config: external_reach_fail_threshold must be 1..20")
		}
	}
	return nil
}

func validateAgentConfigString(arg, s string) error {
	switch arg {
	case "awgm_base_url":
		if s == "" {
			return nil
		}
		u, err := url.Parse(s)
		if err != nil || !u.IsAbs() || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("update_agent_config: awgm_base_url must be an absolute http(s) URL")
		}
		if u.User != nil {
			return fmt.Errorf("update_agent_config: awgm_base_url must not carry credentials")
		}
	case "awgm_login":
		if len(s) > 64 {
			return fmt.Errorf("update_agent_config: awgm_login too long (max 64)")
		}
	case "dns_watchdog_endpoint":
		if err := dnswatchcfg.ValidateEndpoint(s); err != nil {
			return fmt.Errorf("update_agent_config: dns_watchdog_endpoint %v", err)
		}
	case "dns_watchdog_canary_domain":
		// Empty = the agent's default canary (example.com).
		if err := dnswatchcfg.ValidateCanary(s); err != nil {
			return fmt.Errorf("update_agent_config: dns_watchdog_canary_domain %v", err)
		}
	case "dns_watchdog_bootstrap_ip":
		// Empty = ask 77.88.8.8 for the endpoint host's address.
		if err := dnswatchcfg.ValidateBootstrapIP(s); err != nil {
			return fmt.Errorf("update_agent_config: dns_watchdog_bootstrap_ip %v", err)
		}
	}
	return nil
}

// maskDNSWatchdogEndpoint keeps only scheme and host: "https://<host>/***".
// Userinfo, path and query never leave the router through a view.
func maskDNSWatchdogEndpoint(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "***"
	}
	scheme := u.Scheme
	if scheme == "" {
		scheme = "https"
	}
	return scheme + "://" + u.Host + dnsWatchdogMaskedPath
}

// setConfigValue sets section.key = value (with the given yaml tag) in a parsed
// document, creating the section or key if absent. Comments and other keys are
// preserved because we mutate the node tree in place.
func setConfigValue(doc *yaml.Node, section, key, value, tag string) error {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return fmt.Errorf("config is empty")
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return fmt.Errorf("config top level is not a mapping")
	}
	secNode := mappingValue(root, section)
	if secNode == nil {
		secNode = &yaml.Node{Kind: yaml.MappingNode}
		root.Content = append(root.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: section},
			secNode)
	}
	if secNode.Kind != yaml.MappingNode {
		return fmt.Errorf("config section %q is not a mapping", section)
	}
	if valNode := mappingValue(secNode, key); valNode != nil {
		valNode.Kind = yaml.ScalarNode
		valNode.Tag = tag
		valNode.Value = value
		valNode.Style = 0
		valNode.Content = nil
		return nil
	}
	secNode.Content = append(secNode.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value})
	return nil
}

func mappingValue(mapping *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}
