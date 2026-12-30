package actions

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
	"github.com/Jkaotlic/wg-monitor/internal/agent/dnsref"
	"github.com/Jkaotlic/wg-monitor/internal/agent/hrdns"
	"github.com/Jkaotlic/wg-monitor/internal/agent/keenetic"
)

const (
	defaultHRDNSBaseDir    = "/opt/etc/HydraRoute/dns"
	defaultHRDNSInitScript = "/opt/etc/init.d/S09hrdns"
	minHRDNSInstallFreeKB  = 4096
	hrdnsInitGuardBegin    = "# wg-monitor: hrdns-tuning-guard-begin"
	hrdnsInitGuardEnd      = "# wg-monitor: hrdns-tuning-guard-end"
)

var (
	fircEtalonDoHServers = []string{
		"https://1.1.1.1/dns-query",
		"https://dns.google/dns-query",
	}
	bridge0IPRe = regexp.MustCompile(`(?m)^\s*ip address (\d{1,3}(?:\.\d{1,3}){3})\s+\d{1,3}(?:\.\d{1,3}){3}`)
)

// DNSEngineSetupRequest controls enabling/repairing DNS on either HydraRoute
// DNS (`hrdns`), AWGM Route (`fircd`), or safe fallback (`auto_safe`).
// Empty Engine selects "auto".
type DNSEngineSetupRequest struct {
	Engine string `json:"engine,omitempty"` // "" | "auto" | "auto_safe" | "hrdns" | "firc"
	DryRun bool   `json:"dry_run,omitempty"`
}

// DNSEngineSetupOpts wires router dependencies for DNSEngineSetupJSON.
type DNSEngineSetupOpts struct {
	Exec             ExecFunc
	AwgClient        *awgmgr.Client
	Probe            DNSLineProbe
	Postcheck        func(context.Context, string) error
	Now              func() time.Time
	KeepHosts        []string
	SnapshotDir      string
	HRDNSBaseDir     string
	HRDNSInitScript  string
	HRDNSBinaryPaths []string
	HRDNSRunning     func() bool
	StartupWait      time.Duration
}

type dnsEngineSetupResult struct {
	Engine           string   `json:"engine"`
	DryRun           bool     `json:"dry_run,omitempty"`
	Mode             string   `json:"mode,omitempty"`
	HadOverride      bool     `json:"had_override,omitempty"`
	InstalledHRDNS   bool     `json:"installed_hrdns,omitempty"`
	FircStarted      bool     `json:"firc_started,omitempty"`
	GroupsChecked    int      `json:"groups_checked,omitempty"`
	GroupsUpdated    int      `json:"groups_updated,omitempty"`
	SystemDNSStatus  string   `json:"system_dns_status,omitempty"`
	SystemDNSOutput  string   `json:"system_dns_output,omitempty"`
	Changes          []string `json:"changes,omitempty"`
	RolledBack       bool     `json:"rolled_back,omitempty"`
	Warnings         []string `json:"warnings,omitempty"`
}

func (o DNSEngineSetupOpts) baseDir() string {
	if strings.TrimSpace(o.HRDNSBaseDir) != "" {
		return o.HRDNSBaseDir
	}
	return defaultHRDNSBaseDir
}

func (o DNSEngineSetupOpts) initScript() string {
	if strings.TrimSpace(o.HRDNSInitScript) != "" {
		return o.HRDNSInitScript
	}
	return defaultHRDNSInitScript
}

func (o DNSEngineSetupOpts) binaryPaths() []string {
	if len(o.HRDNSBinaryPaths) > 0 {
		return o.HRDNSBinaryPaths
	}
	return []string{"/opt/sbin/hrdns", "/opt/bin/hrdns"}
}

func (o DNSEngineSetupOpts) isHRDNSInstalled() bool {
	for _, p := range o.binaryPaths() {
		if fileRegularOrExec(p) {
			return true
		}
	}
	return false
}

func (o DNSEngineSetupOpts) startupWait() time.Duration {
	if o.StartupWait > 0 {
		return o.StartupWait
	}
	return 500 * time.Millisecond
}

func waitOrDone(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (o DNSEngineSetupOpts) isHRDNSRunning() bool {
	if o.HRDNSRunning != nil {
		return o.HRDNSRunning()
	}
	return hrdns.NewDefault().Status().Running
}

func fileRegularOrExec(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func marshalDNSSetup(res dnsEngineSetupResult) string {
	b, err := json.Marshal(res)
	if err != nil {
		return fmt.Sprintf(`{"engine":%q,"warnings":["marshal failed"]}`, res.Engine)
	}
	return string(b)
}

// DNSEngineSetupJSON enables or repairs DNS within the router's routing engine
// (`hrdns` for HydraRoute Neo, or 2-layer `fircd` + Keenetic `dns-proxy` for
// AWGM Route). Enabling `hrdns` verifies resolution via Postcheck and rolls
// back cleanly on failure.
func DNSEngineSetupJSON(ctx context.Context, req DNSEngineSetupRequest, opts DNSEngineSetupOpts) (string, string) {
	if opts.Exec == nil {
		return "err", "dns_engine_setup: exec not configured"
	}
	engine := strings.ToLower(strings.TrimSpace(req.Engine))
	if engine == "" {
		engine = "auto"
	}
	if engine != "auto" && engine != "auto_safe" && engine != "hrdns" && engine != "firc" {
		return "err", fmt.Sprintf("dns_engine_setup: unsupported engine %q (want auto, auto_safe, hrdns, or firc)", engine)
	}

	var fircStatus *awgmgr.AWGMRouteStatus
	if opts.AwgClient != nil {
		if ar, err := opts.AwgClient.AWGMRouteStatus(ctx); err == nil {
			fircStatus = ar
		}
	}

	if engine == "auto" || engine == "auto_safe" {
		if fircStatus != nil && fircStatus.IsInstalled() {
			engine = "firc"
		} else if opts.hrNeoDetected(ctx) {
			engine = "hrdns"
		} else if engine == "auto_safe" {
			return setupKeeneticFallbackDNS(ctx, req, opts)
		} else {
			return "err", "dns_engine_setup: на роутере не найдены ни AWGM Route (fircd), ни HydraRoute Neo — используйте обычный dns_reset"
		}
	}

	if engine == "firc" {
		return setupFircDNS(ctx, req, opts, fircStatus)
	}
	return setupHRDNSEngine(ctx, req, opts, fircStatus)
}

func setupKeeneticFallbackDNS(ctx context.Context, req DNSEngineSetupRequest, opts DNSEngineSetupOpts) (string, string) {
	res := dnsEngineSetupResult{
		Engine: "keenetic",
		DryRun: req.DryRun,
		Mode:   "fallback_keenetic",
	}
	sysStatus, sysOut, _ := DNSResetProbed(ctx, opts.Exec, DNSResetOpts{
		DryRun:      req.DryRun,
		Probe:       opts.Probe,
		Postcheck:   opts.Postcheck,
		Now:         opts.Now,
		KeepHosts:   opts.KeepHosts,
		SnapshotDir: opts.SnapshotDir,
	})
	res.SystemDNSStatus = sysStatus
	res.SystemDNSOutput = sysOut
	if sysStatus == "err" {
		return "err", marshalDNSSetup(res)
	}
	res.Changes = append(res.Changes, "reset_system_dns_proxy")
	return "ok", marshalDNSSetup(res)
}

func (o DNSEngineSetupOpts) hrNeoDetected(ctx context.Context) bool {
	if o.AwgClient != nil {
		if hs, err := o.AwgClient.HydraRouteStatus(ctx); err == nil && hs.Installed {
			return true
		}
	}
	if o.isHRDNSInstalled() {
		return true
	}
	if fileRegularOrExec(filepath.Join(o.baseDir(), "hrdns.conf")) {
		return true
	}
	if fileRegularOrExec("/opt/etc/init.d/S99hrneo") {
		return true
	}
	return false
}

func setupHRDNSEngine(ctx context.Context, req DNSEngineSetupRequest, opts DNSEngineSetupOpts, fircStatus *awgmgr.AWGMRouteStatus) (string, string) {
	if fircStatus != nil && fircStatus.IsActive() {
		return "err", "dns_engine_setup: активен AWGM Route (fircd) — включение hrdns конфликтует с FIRC_DNSOR"
	}

	rcBytes, err := opts.Exec(ctx, "ndmc", "-c", "show running-config")
	if err != nil {
		return "err", fmt.Sprintf("dns_engine_setup: не удалось прочитать running-config: %v", err)
	}
	rc := string(rcBytes)
	hadOverride := keenetic.HasOpkgDNSOverride(rc)
	lanIP := detectBridge0LANIP(rc)

	res := dnsEngineSetupResult{
		Engine:      "hrdns",
		DryRun:      req.DryRun,
		HadOverride: hadOverride,
	}

	installed := opts.isHRDNSInstalled()
	if !installed {
		if req.DryRun {
			res.Changes = append(res.Changes, "install_hrdns")
		} else {
			if freeKB, ok := readOptFreeKB(ctx, opts.Exec); ok && freeKB < minHRDNSInstallFreeKB {
				return "err", fmt.Sprintf("dns_engine_setup: недостаточно места на /opt (%d КБ, нужно >= %d КБ)", freeKB, minHRDNSInstallFreeKB)
			}
			if out, err := opts.Exec(ctx, "opkg", "update"); err != nil {
				return "err", fmt.Sprintf("dns_engine_setup: opkg update failed: %v (%s)", err, snippetText(out))
			}
			if out, err := opts.Exec(ctx, "opkg", "install", "hrdns"); err != nil {
				return "err", fmt.Sprintf("dns_engine_setup: opkg install hrdns failed: %v (%s)", err, snippetText(out))
			}
			res.InstalledHRDNS = true
			res.Changes = append(res.Changes, "install_hrdns")
		}
	}

	baseDir := opts.baseDir()
	confPath := filepath.Join(baseDir, "hrdns.conf")
	dnsJSONPath := filepath.Join(baseDir, "dns.json")
	initPath := opts.initScript()

	confBytes, confErr := os.ReadFile(confPath)
	confExisted := confErr == nil
	var nextConf string
	var nextDNSJSON []byte
	dnsJSONExisted := false
	dnsJSONChanged := false
	var nextInit string
	initExisted := false
	initChanged := false

	if confExisted {
		res.Mode = "repair"
		var confChanges []string
		nextConf, confChanges = repairHRDNSConf(string(confBytes))
		res.Changes = append(res.Changes, confChanges...)

		if rawJSON, jerr := os.ReadFile(dnsJSONPath); jerr == nil {
			dnsJSONExisted = true
			if patched, jChanges, ok := repairHRDNSJSON(rawJSON); ok && len(jChanges) > 0 {
				nextDNSJSON = patched
				dnsJSONChanged = true
				res.Changes = append(res.Changes, jChanges...)
			}
		}
	} else {
		res.Mode = "fresh_enable"
		if opts.AwgClient == nil {
			return "err", "dns_engine_setup: awg-manager client required to generate fresh hrdns.conf"
		}
		ifaces, ndmsNames, ierr := activeHydraRouteVPNIfaces(ctx, opts.AwgClient)
		if ierr != nil {
			return "err", fmt.Sprintf("dns_engine_setup: %v", ierr)
		}
		if len(ifaces) == 0 {
			return "err", "dns_engine_setup: нет активных VPN-интерфейсов для генерации hrdns.conf"
		}
		nextConf = buildFreshHRDNSConf(lanIP, ifaces)
		nextDNSJSON = buildFreshHRDNSJSON(ndmsNames)
		dnsJSONChanged = true
		res.Changes = append(res.Changes, "generate_hrdns_conf", "generate_dns_json")
	}

	if rawInit, ierr := os.ReadFile(initPath); ierr == nil {
		initExisted = true
		patched, strippedSOA, changed := ensureHRDNSInitGuard(string(rawInit), confPath)
		if changed {
			nextInit = patched
			initChanged = true
			if strippedSOA {
				res.Changes = append(res.Changes, "strip_force_qtype_soa_init")
			}
			res.Changes = append(res.Changes, "ensure_hrdns_init_guard")
		}
	} else if !fileRegularOrExec(initPath) {
		nextInit = buildFreshHRDNSInit(confPath)
		initChanged = true
		res.Changes = append(res.Changes, "generate_hrdns_init")
	}

	if !hadOverride {
		res.Changes = append(res.Changes, "enable_opkg_dns_override")
	}

	if req.DryRun {
		return "ok", marshalDNSSetup(res)
	}

	// Backup existing files before mutating so rollback restores exact state.
	var confBackup, dnsJSONBackup, initBackup []byte
	if confExisted {
		confBackup = confBytes
		if err := writeFileAtomic(confPath+".bak-wgm", confBackup, 0o600); err != nil {
			return "err", fmt.Sprintf("dns_engine_setup: backup %s failed: %v", confPath, err)
		}
	}
	if dnsJSONExisted && dnsJSONChanged {
		var rerr error
		dnsJSONBackup, rerr = os.ReadFile(dnsJSONPath)
		if rerr != nil {
			return "err", fmt.Sprintf("dns_engine_setup: read %s for backup failed: %v", dnsJSONPath, rerr)
		}
		if err := writeFileAtomic(dnsJSONPath+".bak-wgm", dnsJSONBackup, 0o600); err != nil {
			return "err", fmt.Sprintf("dns_engine_setup: backup %s failed: %v", dnsJSONPath, err)
		}
	}
	if initExisted && initChanged {
		var rerr error
		initBackup, rerr = os.ReadFile(initPath)
		if rerr != nil {
			return "err", fmt.Sprintf("dns_engine_setup: read %s for backup failed: %v", initPath, rerr)
		}
		if err := writeFileAtomic(initPath+".bak-wgm", initBackup, 0o700); err != nil {
			return "err", fmt.Sprintf("dns_engine_setup: backup %s failed: %v", initPath, err)
		}
	}

	rollback := func(reason string) (string, string) {
		if _, err := opts.Exec(ctx, initPath, "stop"); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("rollback stop hrdns: %v", err))
		}
		if confExisted {
			if err := writeFileAtomic(confPath, confBackup, 0o644); err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("rollback restore %s: %v", confPath, err))
			}
		} else if err := os.Remove(confPath); err != nil && !os.IsNotExist(err) {
			res.Warnings = append(res.Warnings, fmt.Sprintf("rollback remove %s: %v", confPath, err))
		}
		if dnsJSONChanged {
			if dnsJSONExisted {
				if err := writeFileAtomic(dnsJSONPath, dnsJSONBackup, 0o644); err != nil {
					res.Warnings = append(res.Warnings, fmt.Sprintf("rollback restore %s: %v", dnsJSONPath, err))
				}
			} else if err := os.Remove(dnsJSONPath); err != nil && !os.IsNotExist(err) {
				res.Warnings = append(res.Warnings, fmt.Sprintf("rollback remove %s: %v", dnsJSONPath, err))
			}
		}
		if initChanged {
			if initExisted {
				if err := writeFileAtomic(initPath, initBackup, 0o755); err != nil {
					res.Warnings = append(res.Warnings, fmt.Sprintf("rollback restore %s: %v", initPath, err))
				}
			} else if err := os.Remove(initPath); err != nil && !os.IsNotExist(err) {
				res.Warnings = append(res.Warnings, fmt.Sprintf("rollback remove %s: %v", initPath, err))
			}
		}
		if !hadOverride {
			if _, err := opts.Exec(ctx, "ndmc", "-c", "no opkg dns-override"); err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("rollback no opkg dns-override: %v", err))
			}
		}
		res.RolledBack = true
		res.Warnings = append(res.Warnings, "rolled back: "+reason)
		return "err", marshalDNSSetup(res)
	}

	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return "err", fmt.Sprintf("dns_engine_setup: mkdir %s: %v", baseDir, err)
	}
	if !confExisted || nextConf != string(confBytes) {
		if err := writeFileAtomic(confPath, []byte(nextConf), 0o644); err != nil {
			return "err", fmt.Sprintf("dns_engine_setup: write %s: %v", confPath, err)
		}
	}
	if dnsJSONChanged {
		if err := writeFileAtomic(dnsJSONPath, nextDNSJSON, 0o644); err != nil {
			return rollback(fmt.Sprintf("write %s: %v", dnsJSONPath, err))
		}
	}
	if initChanged {
		if err := os.MkdirAll(filepath.Dir(initPath), 0o755); err != nil {
			return rollback(fmt.Sprintf("mkdir %s: %v", filepath.Dir(initPath), err))
		}
		if err := writeFileAtomic(initPath, []byte(nextInit), 0o755); err != nil {
			return rollback(fmt.Sprintf("write %s: %v", initPath, err))
		}
	}

	if !hadOverride {
		if out, err := opts.Exec(ctx, "ndmc", "-c", "opkg dns-override"); err != nil {
			return rollback(fmt.Sprintf("opkg dns-override failed: %v (%s)", err, snippetText(out)))
		}
	}

	if _, err := opts.Exec(ctx, initPath, "restart"); err != nil {
		if out2, err2 := opts.Exec(ctx, initPath, "start"); err2 != nil {
			return rollback(fmt.Sprintf("start hrdns failed: %v (%s)", err2, snippetText(out2)))
		}
	}

	running := false
	for attempt := 0; attempt < 3; attempt++ {
		if opts.isHRDNSRunning() {
			running = true
			break
		}
		if attempt < 2 && !waitOrDone(ctx, opts.startupWait()) {
			break
		}
	}
	if !running {
		return rollback("hrdns process is not running after restart")
	}
	if opts.Postcheck != nil {
		for _, host := range []string{"ya.ru", "google.com"} {
			var perr error
			for attempt := 0; attempt < 3; attempt++ {
				perr = opts.Postcheck(ctx, host)
				if perr == nil {
					break
				}
				if attempt < 2 && !waitOrDone(ctx, opts.startupWait()) {
					break
				}
			}
			if perr != nil {
				return rollback(fmt.Sprintf("postcheck %s failed: %v", host, perr))
			}
		}
	}

	if !hadOverride {
		if out, err := opts.Exec(ctx, "ndmc", "-c", "system configuration save"); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("system configuration save: %v (%s)", err, snippetText(out)))
		}
	}
	return "ok", marshalDNSSetup(res)
}

func setupFircDNS(ctx context.Context, req DNSEngineSetupRequest, opts DNSEngineSetupOpts, fircStatus *awgmgr.AWGMRouteStatus) (string, string) {
	if opts.AwgClient == nil {
		return "err", "dns_engine_setup: awg-manager client required for firc"
	}
	if fircStatus == nil || !fircStatus.IsInstalled() {
		return "err", "dns_engine_setup: AWGM Route (fircd) не установлен на роутере"
	}

	rcBytes, err := opts.Exec(ctx, "ndmc", "-c", "show running-config")
	if err != nil {
		return "err", fmt.Sprintf("dns_engine_setup: не удалось прочитать running-config: %v", err)
	}
	if keenetic.HasOpkgDNSOverride(string(rcBytes)) {
		return "err", "dns_engine_setup: включён opkg dns-override — конфликт с AWGM Route (fircd)"
	}

	res := dnsEngineSetupResult{
		Engine: "firc",
		DryRun: req.DryRun,
		Mode:   "repair",
	}

	if !fircStatus.IsActive() {
		res.Changes = append(res.Changes, "start_firc")
		if !req.DryRun {
			if err := opts.AwgClient.FircControl(ctx, "start"); err != nil {
				return "err", fmt.Sprintf("dns_engine_setup: firc/control start failed: %v", err)
			}
			res.FircStarted = true
		}
	}

	groups, gerr := opts.AwgClient.FircGroupsRaw(ctx)
	if gerr != nil {
		res.Warnings = append(res.Warnings, "read firc groups: "+gerr.Error())
	} else if len(groups) > 0 {
		updatedCount := 0
		for _, g := range groups {
			res.GroupsChecked++
			if !fircGroupNeedsVPNDoH(g) {
				continue
			}
			if ensureFircGroupDoHServers(g) {
				updatedCount++
			}
		}
		res.GroupsUpdated = updatedCount
		if updatedCount > 0 {
			res.Changes = append(res.Changes, fmt.Sprintf("update_firc_groups:%d", updatedCount))
			if !req.DryRun {
				if err := opts.AwgClient.FircUpdateGroupsRaw(ctx, groups); err != nil {
					res.Warnings = append(res.Warnings, "update firc groups: "+err.Error())
				}
			}
		}
	}

	sysStatus, sysOut, _ := DNSResetProbed(ctx, opts.Exec, DNSResetOpts{
		DryRun:        req.DryRun,
		AllowWithFirc: true,
		Probe:         opts.Probe,
		Postcheck:     opts.Postcheck,
		Now:           opts.Now,
		KeepHosts:     opts.KeepHosts,
		SnapshotDir:   opts.SnapshotDir,
		FircActive:    func(context.Context) bool { return true },
	})
	res.SystemDNSStatus = sysStatus
	res.SystemDNSOutput = sysOut
	if sysStatus == "err" {
		return "err", marshalDNSSetup(res)
	}
	res.Changes = append(res.Changes, "reset_system_dns_proxy")
	return "ok", marshalDNSSetup(res)
}

func fircGroupNeedsVPNDoH(g map[string]any) bool {
	if en, ok := g["enable"].(bool); ok && !en {
		return false
	}
	name := strings.ToLower(fmt.Sprint(g["name"]))
	if strings.Contains(name, "direct") || strings.Contains(name, "россия") || name == "ru" ||
		strings.HasPrefix(name, "ru ") || strings.HasPrefix(name, "ru-") || strings.HasPrefix(name, "ru_") {
		return false
	}
	ifaces := fircRawInterfaces(g["interface"])
	if len(ifaces) == 0 {
		return false
	}
	for _, ifc := range ifaces {
		low := strings.ToLower(strings.TrimSpace(ifc))
		if low == "" || low == "dns" || low == "direct" || strings.HasPrefix(low, "eth") || strings.Contains(low, "wan") || strings.Contains(low, "isp") {
			return false
		}
	}
	return true
}

func fircRawInterfaces(raw any) []string {
	switch v := raw.(type) {
	case string:
		var out []string
		for _, p := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		return out
	case []any:
		var out []string
		for _, item := range v {
			if s, ok := item.(string); ok {
				if s = strings.TrimSpace(s); s != "" {
					out = append(out, s)
				}
			}
		}
		return out
	}
	return nil
}

func ensureFircGroupDoHServers(g map[string]any) bool {
	resolveMap, _ := g["resolve"].(map[string]any)
	if resolveMap == nil {
		resolveMap = map[string]any{}
		g["resolve"] = resolveMap
	}
	rawSrv := resolveMap["server"]
	var servers []string
	wasString := false
	switch v := rawSrv.(type) {
	case string:
		wasString = true
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				servers = append(servers, p)
			}
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				if s = strings.TrimSpace(s); s != "" {
					servers = append(servers, s)
				}
			}
		}
	}
	needsFix := len(servers) == 0
	for _, s := range servers {
		low := strings.ToLower(s)
		if strings.Contains(low, "yandex") || strings.Contains(low, "77.88.8.") || strings.Contains(low, "adguard") || strings.Contains(low, "94.140.14.") || strings.Contains(low, "94.140.15.") {
			needsFix = true
			break
		}
	}
	if !needsFix {
		return false
	}
	if wasString {
		resolveMap["server"] = strings.Join(fircEtalonDoHServers, ", ")
	} else {
		resolveMap["server"] = append([]string(nil), fircEtalonDoHServers...)
	}
	return true
}

func repairHRDNSConf(raw string) (string, []string) {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var changes []string
	seen := map[string]bool{}

	// First pass: check if removing AdGuard lines would leave at least one upstream.
	totalServers, adguardServers := 0, 0
	for _, line := range lines {
		t := strings.TrimSpace(line)
		low := strings.ToLower(t)
		if isHRDNSUpstreamLine(low) && !strings.Contains(low, "-bootstrap-dns") {
			totalServers++
			if isAdGuardUpstreamLine(low) {
				adguardServers++
			}
		}
	}
	dropAdGuard := adguardServers > 0 && totalServers-adguardServers > 0

	var out []string
	addedYandexBootstrap := false
	removedForceSOA := false
	removedLowTTLMax := false
	replacedBootstrap := false
	removedAdGuard := false

	for _, line := range lines {
		t := strings.TrimSpace(line)
		low := strings.ToLower(t)
		fields := strings.Fields(low)
		if len(fields) == 0 {
			out = append(out, line)
			continue
		}
		if fields[0] == "force-qtype-soa" && len(fields) >= 2 && fields[1] == "65" {
			removedForceSOA = true
			continue
		}
		if fields[0] == "rr-ttl-max" && len(fields) >= 2 {
			if v, err := strconv.Atoi(fields[1]); err == nil && v > 0 && v <= 60 {
				removedLowTTLMax = true
				continue
			}
		}
		if fields[0] == "server" && strings.Contains(low, "-bootstrap-dns") && isForeignPlainBootstrap(low) {
			replacedBootstrap = true
			if !addedYandexBootstrap {
				out = append(out, "server 77.88.8.8:53 -bootstrap-dns")
				out = append(out, "server 77.88.8.1:53 -bootstrap-dns")
				addedYandexBootstrap = true
			}
			continue
		}
		if dropAdGuard && isHRDNSUpstreamLine(low) && !strings.Contains(low, "-bootstrap-dns") && isAdGuardUpstreamLine(low) {
			removedAdGuard = true
			continue
		}
		seen[low] = true
		out = append(out, line)
	}

	if replacedBootstrap {
		changes = append(changes, "replace_foreign_bootstrap")
	}
	if removedForceSOA {
		changes = append(changes, "remove_force_qtype_soa_65")
	}
	if removedLowTTLMax {
		changes = append(changes, "remove_rr_ttl_max_low")
	}
	if removedAdGuard {
		changes = append(changes, "remove_adguard_upstream")
	}

	for _, want := range []string{"serve-expired yes", "prefetch-domain yes", "rr-ttl-min 60", "force-AAAA-SOA yes"} {
		if !seen[strings.ToLower(want)] {
			out = append(out, want)
			changes = append(changes, "add_"+strings.ReplaceAll(strings.ToLower(want), " ", "_"))
		}
	}

	return strings.Join(out, "\n"), changes
}

func isHRDNSUpstreamLine(low string) bool {
	return strings.HasPrefix(low, "server ") ||
		strings.HasPrefix(low, "server-tcp ") ||
		strings.HasPrefix(low, "server-tls ") ||
		strings.HasPrefix(low, "server-https ") ||
		strings.HasPrefix(low, "server-quic ")
}

func isAdGuardUpstreamLine(low string) bool {
	return strings.Contains(low, "adguard") || strings.Contains(low, "94.140.14.") || strings.Contains(low, "94.140.15.")
}

func isForeignPlainBootstrap(low string) bool {
	for _, tok := range strings.Fields(low) {
		if strings.HasPrefix(tok, "-") || tok == "server" {
			continue
		}
		prov := dnsref.IdentifyProvider(tok, "", tok)
		if prov != "" && prov != "yandex" && prov != "custom" {
			return true
		}
	}
	return false
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func hrdnsTuningGuardBlock(confPath string) string {
	return strings.Join([]string{
		hrdnsInitGuardBegin,
		"HRDNS_CONF=" + shellSingleQuote(confPath),
		"ensure_hrdns_tuning() {",
		`  [ -f "$HRDNS_CONF" ] || return 0`,
		`  sed -i -e "s/^serve-expired no$/serve-expired yes/" -e "s/^rr-ttl-min 0$/rr-ttl-min 60/" -e "/^rr-ttl-max 60$/d" -e "/^force-qtype-SOA 65$/d" "$HRDNS_CONF"`,
		`  [ -s "$HRDNS_CONF" ] && [ -n "$(tail -c 1 "$HRDNS_CONF" 2>/dev/null)" ] && echo >> "$HRDNS_CONF"`,
		`  grep -q "^serve-expired yes$" "$HRDNS_CONF" || echo "serve-expired yes" >> "$HRDNS_CONF"`,
		`  grep -q "^prefetch-domain yes$" "$HRDNS_CONF" || echo "prefetch-domain yes" >> "$HRDNS_CONF"`,
		`  grep -q "^rr-ttl-min 60$" "$HRDNS_CONF" || echo "rr-ttl-min 60" >> "$HRDNS_CONF"`,
		`  grep -q "^force-AAAA-SOA yes$" "$HRDNS_CONF" || echo "force-AAAA-SOA yes" >> "$HRDNS_CONF"`,
		"}",
		`case "$1" in`,
		`  start|restart|reconfigure) ensure_hrdns_tuning ;;`,
		"esac",
		hrdnsInitGuardEnd,
	}, "\n")
}

func ensureHRDNSInitGuard(raw, confPath string) (next string, strippedLegacyForceSOA bool, changed bool) {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(norm, "\n")

	// Strip an existing managed guard block only when both begin and end markers
	// are present in order, so a truncated marker never drops user script lines.
	beginIdx, endIdx := -1, -1
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if beginIdx < 0 && t == hrdnsInitGuardBegin {
			beginIdx = i
		} else if beginIdx >= 0 && t == hrdnsInitGuardEnd {
			endIdx = i
			break
		}
	}
	var withoutManaged []string
	if beginIdx >= 0 && endIdx > beginIdx {
		withoutManaged = append(withoutManaged, lines[:beginIdx]...)
		withoutManaged = append(withoutManaged, lines[endIdx+1:]...)
	} else {
		withoutManaged = lines
	}

	// Remove legacy lines that add force-qtype-SOA, while preserving sed deletions.
	var cleaned []string
	hasManualHook := false
	for _, line := range withoutManaged {
		t := strings.TrimSpace(line)
		low := strings.ToLower(t)
		if strings.HasPrefix(t, "ensure_hrdns_tuning()") || strings.HasPrefix(t, "ensure_hrdns_tuning ()") {
			hasManualHook = true
		}
		if strings.Contains(low, "force-qtype-soa") && !isForceQtypeSOADeleteLine(low) {
			strippedLegacyForceSOA = true
			continue
		}
		cleaned = append(cleaned, line)
	}

	if hasManualHook {
		next = strings.Join(cleaned, "\n")
		return next, strippedLegacyForceSOA, next != norm
	}

	blockLines := strings.Split(hrdnsTuningGuardBlock(confPath), "\n")
	rcIdx := -1
	for i, line := range cleaned {
		if strings.Contains(line, "/opt/etc/init.d/rc.func") {
			rcIdx = i
			break
		}
	}

	var out []string
	if rcIdx >= 0 {
		prefix := cleaned[:rcIdx]
		for len(prefix) > 0 && strings.TrimSpace(prefix[len(prefix)-1]) == "" {
			prefix = prefix[:len(prefix)-1]
		}
		suffix := cleaned[rcIdx:]
		out = append(out, prefix...)
		if len(out) > 0 {
			out = append(out, "")
		}
		out = append(out, blockLines...)
		out = append(out, "")
		out = append(out, suffix...)
	} else {
		trimmed := strings.TrimRight(strings.Join(cleaned, "\n"), "\n")
		if trimmed != "" {
			out = append(out, strings.Split(trimmed, "\n")...)
			out = append(out, "")
		}
		out = append(out, blockLines...)
		out = append(out, "")
	}

	next = strings.Join(out, "\n")
	return next, strippedLegacyForceSOA, next != norm
}

func isForceQtypeSOADeleteLine(low string) bool {
	return strings.Contains(low, "sed -i") && strings.Contains(low, "/^force-qtype-soa 65$/d")
}

func repairHRDNSJSON(raw []byte) ([]byte, []string, bool) {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, nil, false
	}
	var changes []string
	if v, ok := obj["cacheTtl"].(float64); ok && v > 0 && v <= 60 {
		obj["cacheTtl"] = nil
		changes = append(changes, "json_cache_ttl_null")
	}
	if bs, ok := obj["bootstrap"].([]any); ok {
		foreign := false
		for _, item := range bs {
			s, _ := item.(string)
			if isForeignPlainBootstrap(strings.ToLower(s)) {
				foreign = true
				break
			}
		}
		if foreign {
			obj["bootstrap"] = []string{"77.88.8.8", "77.88.8.1"}
			changes = append(changes, "json_bootstrap_yandex")
		}
	}
	if len(changes) == 0 {
		return nil, nil, false
	}
	out, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return nil, nil, false
	}
	return append(out, '\n'), changes, true
}

func detectBridge0LANIP(rc string) string {
	inBridge0 := false
	for _, line := range strings.Split(strings.ReplaceAll(rc, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "interface ") {
			inBridge0 = strings.EqualFold(t, "interface Bridge0")
			continue
		}
		if inBridge0 && strings.HasPrefix(t, "ip address ") {
			if m := bridge0IPRe.FindStringSubmatch(line); len(m) == 2 {
				return m[1]
			}
		}
	}
	return "192.168.31.1"
}

func activeHydraRouteVPNIfaces(ctx context.Context, c *awgmgr.Client) (kernelIfaces, ndmsNames []string, err error) {
	all, err := c.TunnelsAll(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("read tunnels: %w", err)
	}
	byNDMS := map[string]awgmgr.Tunnel{}
	var running []awgmgr.Tunnel
	for _, t := range all.Tunnels {
		if n := strings.ToLower(strings.TrimSpace(t.NDMSName)); n != "" {
			byNDMS[n] = t
		}
		if tunnelLooksStarted(t) && strings.TrimSpace(t.InterfaceName) != "" {
			running = append(running, t)
		}
	}
	seen := map[string]bool{}
	add := func(t awgmgr.Tunnel) {
		ifc := strings.TrimSpace(t.InterfaceName)
		if ifc == "" || seen[strings.ToLower(ifc)] {
			return
		}
		seen[strings.ToLower(ifc)] = true
		kernelIfaces = append(kernelIfaces, ifc)
		if ndms := strings.TrimSpace(t.NDMSName); ndms != "" {
			ndmsNames = append(ndmsNames, ndms)
		} else {
			ndmsNames = append(ndmsNames, ifc)
		}
	}
	if policies, perr := c.AccessPolicies(ctx); perr == nil {
		if p, ok := findAccessPolicy(policies, defaultHydraRoutePolicyName); ok {
			for _, link := range p.Interfaces {
				if t, ok := byNDMS[strings.ToLower(strings.TrimSpace(link.Name))]; ok && tunnelLooksStarted(t) {
					add(t)
				}
			}
		}
	}
	if len(kernelIfaces) == 0 {
		for _, t := range running {
			add(t)
		}
	}
	return kernelIfaces, ndmsNames, nil
}

func buildFreshHRDNSInit(confPath string) string {
	return fmt.Sprintf(`#!/bin/sh

ENABLED=yes
PROCS=hrdns
ARGS="-c %s -p /var/run/hrdns.pid -R"
PREARGS=""
DESC=$PROCS
PATH=/opt/sbin:/opt/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

%s

. /opt/etc/init.d/rc.func
`, confPath, hrdnsTuningGuardBlock(confPath))
}

func buildFreshHRDNSConf(lanIP string, vpnIfaces []string) string {
	var b strings.Builder
	b.WriteString("bind [::]:53\n")
	b.WriteString("bind-tcp [::]:53\n")
	if fileRegularOrExec("/opt/etc/ssl/certs/ca-certificates.crt") {
		b.WriteString("ca-file /opt/etc/ssl/certs/ca-certificates.crt\n")
	}
	b.WriteString("log-level warn\n")
	b.WriteString("log-file /tmp/hrdns.log\n")
	b.WriteString("log-size 128K\n")
	b.WriteString("log-num 1\n")
	b.WriteString("speed-check-mode none\n")
	b.WriteString("dualstack-ip-selection no\n")
	b.WriteString("serve-expired yes\n")
	b.WriteString("prefetch-domain yes\n")
	b.WriteString("force-AAAA-SOA yes\n")
	b.WriteString("cache-persist no\n")
	b.WriteString("rr-ttl-min 60\n")
	b.WriteString("cache-size 4096\n")
	b.WriteString("edns-client-subnet-strip yes\n")
	fmt.Fprintf(&b, "address /my.keenetic.net/%s\n", lanIP)
	if fileRegularOrExec("/opt/etc/init.d/S99hrweb") {
		b.WriteString("hosts-socket /var/run/hrweb-hosts.sock\n")
	}
	b.WriteString("server 77.88.8.8:53 -bootstrap-dns\n")
	b.WriteString("server 77.88.8.1:53 -bootstrap-dns\n")
	b.WriteString("server-https https://77.88.8.8:443/dns-query -host-name common.dot.dns.yandex.net -http-host common.dot.dns.yandex.net\n")
	b.WriteString("server-https https://77.88.8.1:443/dns-query -host-name common.dot.dns.yandex.net -http-host common.dot.dns.yandex.net\n")
	b.WriteString("hrneo-socket /var/run/hrneo.sock\n")
	for _, ifc := range vpnIfaces {
		fmt.Fprintf(&b, "server-https https://1.1.1.1:443/dns-query -host-name one.one.one.one -http-host one.one.one.one -group r1 -exclude-default-group -interface %s\n", ifc)
		fmt.Fprintf(&b, "server-https https://1.0.0.1:443/dns-query -host-name one.one.one.one -http-host one.one.one.one -group r1 -exclude-default-group -interface %s\n", ifc)
		fmt.Fprintf(&b, "server-https https://8.8.8.8:443/dns-query -host-name dns.google -http-host dns.google -group r1 -exclude-default-group -interface %s\n", ifc)
		fmt.Fprintf(&b, "server-https https://8.8.4.4:443/dns-query -host-name dns.google -http-host dns.google -group r1 -exclude-default-group -interface %s\n", ifc)
	}
	b.WriteString("hrneo-target HydraRoute r1\n")
	return b.String()
}

func buildFreshHRDNSJSON(ndmsIfaces []string) []byte {
	var links []map[string]string
	for _, ifc := range ndmsIfaces {
		links = append(links, map[string]string{"server": "4", "type": "doh", "iface": ifc})
		links = append(links, map[string]string{"server": "7", "type": "doh", "iface": ifc})
	}
	obj := map[string]any{
		"cacheTtl":  nil,
		"bootstrap": []string{"77.88.8.8", "77.88.8.1"},
		"ecs":       false,
		"main": map[string]any{
			"links": []map[string]string{{"server": "10", "type": "doh"}},
		},
		"rules": map[string]any{
			"HydraRoute": map[string]any{
				"enabled": true,
				"set":     map[string]any{"links": links},
			},
		},
	}
	b, _ := json.MarshalIndent(obj, "", "  ")
	return append(b, '\n')
}

func readOptFreeKB(ctx context.Context, exec ExecFunc) (int64, bool) {
	out, err := exec(ctx, "df", "-k", "/opt")
	if err != nil {
		return 0, false
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 2 {
		return 0, false
	}
	fields := strings.Fields(lines[len(lines)-1])
	if len(fields) < 4 {
		return 0, false
	}
	kb, err := strconv.ParseInt(fields[3], 10, 64)
	if err != nil {
		return 0, false
	}
	return kb, true
}

func snippetText(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		return s[:200] + "..."
	}
	return s
}
