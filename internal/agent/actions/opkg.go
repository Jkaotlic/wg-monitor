package actions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/keenetic"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// ExecFunc is the contract for invoking external programs from OpkgRunner.
// Returns combined-output bytes plus an error (matching exec.Cmd.CombinedOutput).
// Injectable so tests don't need a real opkg binary.
type ExecFunc func(ctx context.Context, name string, args ...string) ([]byte, error)

// DefaultExec uses os/exec with combined stderr+stdout capture.
func DefaultExec(ctx context.Context, name string, args ...string) ([]byte, error) {
	return keenetic.CommandContext(ctx, name, args...).CombinedOutput()
}

// OpkgRunner enforces a lock-file so two opkg actions don't overlap;
// SmartUpgrade runs the full live update + upgrade pipeline.
type OpkgRunner struct {
	LockPath string
	LockTTL  time.Duration
	Exec     ExecFunc
	Now      func() time.Time
	// ConfigRoot is the absolute directory containing `opkg.conf` and the `opkg/`
	// subdirectory of per-feed `.conf` files. Defaults to "/opt/etc" when
	// empty — tests substitute t.TempDir() to point at a sandbox.
	ConfigRoot string
	// Sleep -- пауза перед проверкой «HydraRoute работает» после перезапуска.
	// nil -- настоящий таймер; тесты подставляют мгновенную.
	Sleep func(ctx context.Context, d time.Duration) error
	// SharedLockDir -- mkdir-замок, который берёт cron-скрипт обновления
	// (opkg_cron.go, LOCK=...). Агент берёт его же на время своих opkg-
	// операций (AGENT-14): два opkg разом ломают базу пакетов. Пусто -- не
	// брать (тесты); сборка агента ставит OpkgCronSharedLockDir.
	SharedLockDir string
	mu            sync.Mutex
	sharedHeld    bool
}

// OpkgCronSharedLockDir -- тот же путь, что LOCK в скрипте opkg_cron.
const OpkgCronSharedLockDir = "/tmp/wg-monitor-opkg-auto-upgrade.lock"

// opkgSharedLockStale -- замок cron старше этого считается брошенным
// (скрипт убит -9 и не успел снять): cron-прогон столько не длится.
const opkgSharedLockStale = 2 * time.Hour

// opkgUpgradeHardCap -- потолок самой установки. Она отвязана от срока
// команды: SIGKILL посреди распаковки ломает пакеты (AGENT-14).
var opkgUpgradeHardCap = 20 * time.Minute

// configRoot returns ConfigRoot or the production default.
func (o *OpkgRunner) configRoot() string {
	if o.ConfigRoot != "" {
		return o.ConfigRoot
	}
	return "/opt/etc"
}

// opkgConfPaths returns the candidate paths that may declare feeds, in
// scan order: the single-file `opkg.conf` first, then any per-feed
// `opkg/*.conf`. Missing files are silently skipped by callers.
func (o *OpkgRunner) opkgConfPaths() []string {
	root := o.configRoot()
	// Glob error is ignored on purpose: the pattern is a compile-time literal,
	// so only ErrBadPattern is possible and the pattern is well-formed.
	matches, _ := filepath.Glob(filepath.Join(root, "opkg", "*.conf"))
	paths := []string{filepath.Join(root, "opkg.conf")}
	return append(paths, matches...)
}

func (o *OpkgRunner) now() time.Time {
	if o.Now == nil {
		return time.Now()
	}
	return o.Now()
}

// SmartUpgrade is the live opkg update + upgrade flow with a /opt
// space safety check. It:
//  1. takes the lock-file (refuses if a fresh one exists),
//  2. runs `opkg update` — tolerates partial feed failure as long as at
//     least one feed downloaded successfully (common when a GitHub Pages
//     feed goes 404; blocking the whole upgrade for one dead feed is
//     worse than surfacing the failure and continuing),
//  3. lists upgradable pkgs and estimates installed-size from `opkg info`,
//  4. checks df -k /opt — refuses if the post-upgrade free space would
//     drop below 10% of the partition (Entware on Keenetic typically has
//     150-250 MB free, so we want a meaningful headroom),
//  5. runs `opkg upgrade` if all checks pass.
//
// Returns wire-protocol status ∈ {"ok","err","locked"}, a multi-line
// human report, and a wire.OpkgUpgradeResult payload (FailedFeeds lists
// any feeds that returned HTTP errors during `opkg update`). Designed to
// be safe-by-default: any size estimation error is treated as "skip the
// package in the estimate", so the headroom check errs on the side of
// *under-estimating* the install need (the caller's 10% margin absorbs
// the slack).
func (o *OpkgRunner) UpgradeSelected(ctx context.Context, packages []string) (string, string, wire.OpkgUpgradeResult) {
	names, ok := wire.OpkgPackageSelection(packages)
	if !ok {
		return "err", "Укажите имена пакетов Entware.", wire.OpkgUpgradeResult{}
	}
	return o.smartUpgrade(ctx, names)
}

func (o *OpkgRunner) SmartUpgrade(ctx context.Context) (string, string, wire.OpkgUpgradeResult) {
	return o.smartUpgrade(ctx, nil)
}

func (o *OpkgRunner) smartUpgrade(ctx context.Context, selection []string) (status, output string, payload wire.OpkgUpgradeResult) {
	if _, _, ok := o.lockHeldFresh(); ok {
		return "locked", opkgLockHeldText, payload
	}
	if err := o.releaseStaleLock(); err != nil {
		return "err", "clear stale lock: " + err.Error(), payload
	}
	if err := o.takeLock(); err != nil {
		if text, busy := opkgLockBusyText(err); busy {
			return "locked", text, payload
		}
		return "err", "acquire lock: " + err.Error(), payload
	}
	defer o.releaseLock()

	updateOut, updateErr := o.Exec(ctx, "opkg", "update")
	upd := parseOpkgUpdate(string(updateOut))
	payload.FailedFeeds = upd.failedFeeds
	if selection != nil && (updateErr != nil || len(upd.failedFeeds) != 0) {
		return "err", "Списки Entware обновились не полностью. Выбранные пакеты не устанавливались.", payload
	}
	if updateErr != nil && upd.feedsUpdated == 0 {
		// Total failure: no feed downloaded successfully — can't proceed.
		return "err", "opkg update failed: " + updateErr.Error() + "\n" + string(updateOut), payload
	}
	// Partial success: at least one feed updated. Continue with the upgrade
	// flow; failed-feeds list is surfaced in the final report and in payload.

	listing, err := o.Exec(ctx, "opkg", "list-upgradable")
	if err != nil {
		return "err", "opkg list-upgradable failed: " + err.Error() + "\n" + string(listing), payload
	}
	pkgs := parseUpgradablePkgs(string(listing))
	listingHasNoise := strings.Contains(string(listing), "ERROR") || strings.Contains(string(listing), "WARNING")
	if selection != nil {
		if listingHasNoise {
			return "err", "Список обновлений Entware не подтверждён. Выбранные пакеты не устанавливались.", payload
		}
		pkgs = slices.DeleteFunc(pkgs, func(name string) bool { return !slices.Contains(selection, name) })
		if len(pkgs) == 0 {
			out := "✅ Для выбранных пакетов обновлений нет."
			payload.Output = out
			return "ok", out, payload
		}
	}
	if len(pkgs) == 0 && !listingHasNoise {
		out := "✅ Все пакеты актуальны — обновлять нечего."
		out = appendFailedFeedsBlock(out, upd.failedFeeds)
		payload.Output = out
		return "ok", out, payload
	}

	freeKB, totalKB, err := o.dfOpt(ctx)
	if err != nil {
		return "err", "df /opt failed: " + err.Error(), payload
	}
	// Space safety check is meaningful only when we have a parsed pkg list.
	// If list-upgradable returned only noise (ERROR/WARNING but `opkg upgrade`
	// may still find work via package feeds), we proceed without a preflight
	// estimate — `opkg upgrade` itself will refuse if a single download would
	// fill /opt mid-flight.
	neededKB := int64(0)
	if len(pkgs) > 0 {
		neededKB = o.estimateInstallSizeKB(ctx, pkgs)
		// ≥ 10% свободного после обновления -- та же формула, что у HrneoUpdate.
		if ok, headroomKB := spaceVerdict(freeKB, totalKB, neededKB); !ok {
			return "err", fmt.Sprintf(
				"❌ Не хватит места на /opt.\n"+
					"Пакетов к обновлению: %d\n"+
					"Оценка установки: %s\n"+
					"Свободно сейчас: %s / всего %s\n"+
					"После upgrade осталось бы: %s (порог headroom %s = 10%%)\n"+
					"Освободи /opt и повтори.",
				len(pkgs), humanKB(neededKB), humanKB(freeKB), humanKB(totalKB),
				humanKB(freeKB-neededKB), humanKB(headroomKB),
			), payload
		}
	}

	// hrweb.conf is NOT an opkg conffile — upgrading hrweb silently resets it.
	hrwebBakNote := ""
	if slices.Contains(pkgs, "hrweb") {
		const hrwebConf = "/opt/etc/HydraRoute/hrweb.conf"
		const hrwebBak = "/opt/etc/HydraRoute/hrweb.conf.wgmon-bak"
		if body, rerr := os.ReadFile(hrwebConf); rerr == nil {
			if werr := writeFileAtomic(hrwebBak, body, 0o600); werr == nil {
				hrwebBakNote = "Копия hrweb.conf сохранена в " + hrwebBak + "."
			}
		}
	}

	// AGENT-14: установка отвязана от срока команды -- SIGKILL посреди
	// распаковки оставляет пакеты сломанными. Свой потолок у неё есть.
	upCtx, cancelUp := context.WithTimeout(context.WithoutCancel(ctx), opkgUpgradeHardCap)
	args := []string{"upgrade"}
	if selection != nil {
		args = append(args, pkgs...)
	}
	upgradeOut, err := o.Exec(upCtx, "opkg", args...)
	cancelUp()
	if err != nil {
		return "err", "opkg upgrade failed: " + err.Error() + "\n" + string(upgradeOut), payload
	}
	// Recover the actual upgraded package names from `opkg upgrade` stdout.
	// list-upgradable can lie (multi-feed conflicts surface as ERROR with
	// no rows), but the upgrade command's "Upgrading <pkg> on root..." lines
	// are authoritative — they print only for packages that actually moved.
	if upgraded := parseUpgradedFromOutput(string(upgradeOut)); len(upgraded) > 0 {
		pkgs = upgraded
	}
	post, _, _ := o.dfOpt(ctx) // post-upgrade free; ignore err — best-effort

	sizeNote := "~" + humanKB(neededKB)
	if neededKB == 0 {
		sizeNote = "размер не определён"
	}
	pkgListStr := strings.Join(pkgs, ", ")
	if pkgListStr == "" {
		pkgListStr = "(не определён)"
	}
	if len(pkgListStr) > 200 {
		pkgListStr = pkgListStr[:200] + "…"
	}
	out := fmt.Sprintf(
		"✅ Обновлено пакетов: %d (%s)\n"+
			"Список: %s\n"+
			"Свободно после: %s / %s\n\n"+
			"%s",
		len(pkgs), sizeNote, pkgListStr,
		humanKB(post), humanKB(totalKB),
		strings.TrimSpace(string(upgradeOut)),
	)
	out = appendFailedFeedsBlock(out, upd.failedFeeds)
	if hrwebBakNote != "" {
		out = hrwebBakNote + "\n" + out
	}
	payload.Output = out
	return "ok", out, payload
}

// appendFailedFeedsBlock appends a "⚠️ Недоступные фиды" section to a
// SmartUpgrade report when at least one feed failed to download during
// `opkg update`. No-op when the list is empty.
func appendFailedFeedsBlock(report string, failed []string) string {
	if len(failed) == 0 {
		return report
	}
	var b strings.Builder
	b.WriteString(report)
	b.WriteString("\n\n⚠️ Недоступные фиды:")
	for _, u := range failed {
		b.WriteString("\n • ")
		b.WriteString(u)
	}
	return b.String()
}

// dfOpt parses busybox `df -k /opt` and returns (free, total) in KB.
// Falls back gracefully on unexpected output formats.
func (o *OpkgRunner) dfOpt(ctx context.Context) (free, total int64, err error) {
	out, err := o.Exec(ctx, "df", "-k", "/opt")
	if err != nil {
		return 0, 0, err
	}
	return parseDfOptOutput(out)
}

func parseDfOptOutput(out []byte) (free, total int64, err error) {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 2 {
		return 0, 0, fmt.Errorf("unexpected df output: %s", string(out))
	}
	// Busybox df: "Filesystem 1024-blocks Used Available Capacity Mounted on"
	fields := strings.Fields(lines[1])
	if len(fields) == 1 && len(lines) >= 3 {
		fields = append(fields, strings.Fields(lines[2])...)
	}
	if len(fields) < 4 {
		return 0, 0, fmt.Errorf("unexpected df fields: %q", lines[1])
	}
	total, err = strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("unexpected df total %q in %q: %w", fields[1], lines[1], err)
	}
	free, err = strconv.ParseInt(fields[3], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("unexpected df available %q in %q: %w", fields[3], lines[1], err)
	}
	return free, total, nil
}

// estimateInstallSizeKB sums the candidate (or single) block's Installed-Size
// plus download Size from `opkg info <pkg>` for every upgradable package.
// Best-effort — any per-pkg failure is silently skipped (the 10% headroom
// margin in SmartUpgrade absorbs underestimates).
func (o *OpkgRunner) estimateInstallSizeKB(ctx context.Context, pkgs []string) int64 {
	var totalKB int64
	for _, p := range pkgs {
		out, err := o.Exec(ctx, "opkg", "info", p)
		if err != nil {
			continue
		}
		totalKB += estimatePkgInfoBytes(string(out)) / 1024
	}
	return totalKB
}

func estimatePkgInfoBytes(info string) int64 {
	var fallbackBytes, candidateBytes int64
	for _, block := range strings.Split(strings.ReplaceAll(info, "\r\n", "\n"), "\n\n") {
		var installedSize, pkgSize int64
		status := ""
		for _, line := range strings.Split(block, "\n") {
			if v, ok := strings.CutPrefix(line, "Installed-Size:"); ok {
				installedSize, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			} else if v, ok := strings.CutPrefix(line, "Size:"); ok {
				pkgSize, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			} else if v, ok := strings.CutPrefix(line, "Status:"); ok {
				status = strings.TrimSpace(v)
			}
		}
		sum := installedSize + pkgSize
		if sum <= 0 {
			continue
		}
		if fallbackBytes == 0 {
			fallbackBytes = sum
		}
		if status == "" || strings.Contains(status, "not-installed") || !strings.HasSuffix(status, " installed") {
			if sum > candidateBytes {
				candidateBytes = sum
			}
		}
	}
	if candidateBytes > 0 {
		return candidateBytes
	}
	return fallbackBytes
}

// parseUpgradablePkgs extracts package names from `opkg list-upgradable`
// output. Strict format: each line must split as "name - vOld - vNew" via
// the literal " - " separator. Anything else (ERROR:/WARNING:/multi-feed
// notices that opkg sometimes prints into the same stream) is dropped.
func parseUpgradablePkgs(listing string) []string {
	var pkgs []string
	for _, line := range strings.Split(strings.TrimSpace(listing), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, " - ", 3)
		if len(parts) != 3 {
			continue
		}
		name := strings.TrimSpace(parts[0])
		// First-token sanity: package names are lowercase + digits/-/_/+/.
		if name == "" || !looksLikePkgName(name) {
			continue
		}
		pkgs = append(pkgs, name)
	}
	return pkgs
}

// parseUpgradedFromOutput extracts package names from `opkg upgrade` stdout
// — used as a source of truth when list-upgradable was noisy. Lines look
// like "Upgrading hrweb on root from 1.24.0-1 to 1.26.0-1..." (one per
// actually-upgraded package).
func parseUpgradedFromOutput(out string) []string {
	var pkgs []string
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "Upgrading ")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		name := fields[0]
		if !seen[name] && looksLikePkgName(name) {
			seen[name] = true
			pkgs = append(pkgs, name)
		}
	}
	return pkgs
}

// looksLikePkgName accepts lowercase letters, digits, and the punctuation
// opkg permits in package names (`-`, `_`, `+`, `.`).
func looksLikePkgName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '-' || r == '_' || r == '+' || r == '.':
		default:
			return false
		}
	}
	return true
}

// opkgUpdateOutcome is the parsed shape of `opkg update` combined output.
type opkgUpdateOutcome struct {
	feedsUpdated int      // count of "Updated list of available packages in ..." lines
	failedFeeds  []string // URLs from "*** Failed to download the package list from <url>" lines
}

// parseOpkgUpdate scans opkg's combined output and tallies feed success/failure.
// `Collected errors:` block is ignored — URLs appear there in a different
// format and would otherwise double-count.
func parseOpkgUpdate(out string) opkgUpdateOutcome {
	var o opkgUpdateOutcome
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "Updated list of available packages in "):
			o.feedsUpdated++
		case strings.HasPrefix(line, "*** Failed to download the package list from "):
			url := strings.TrimPrefix(line, "*** Failed to download the package list from ")
			url = strings.TrimSpace(url)
			if url != "" {
				o.failedFeeds = append(o.failedFeeds, url)
			}
		}
	}
	return o
}

// normalizeFeedURL strips a trailing `/Packages.gz` (once) and any trailing
// `/`, returning the base URL form that appears in opkg config files
// (`src/gz <name> <base-url>`).
func normalizeFeedURL(u string) string {
	u = strings.TrimSuffix(u, "/Packages.gz")
	u = strings.TrimRight(u, "/")
	return u
}

// disableMatchingLine scans `body` line-by-line, commenting out any
// uncommented `src` or `src/gz` line whose URL (third whitespace-separated
// field) equals normalizedURL. Returns the rewritten body and true iff at
// least one line was modified. Already-commented lines (leading `#`) are
// never re-touched.
//
// stamp is the timestamp string baked into the comment prefix; the caller
// owns time-source choice for deterministic tests.
func disableMatchingLine(body []byte, normalizedURL, stamp string) ([]byte, bool) {
	lines := strings.SplitAfter(string(body), "\n")
	hit := false
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 3 {
			continue
		}
		if fields[0] != "src" && fields[0] != "src/gz" {
			continue
		}
		lineURL := strings.TrimRight(fields[2], "/")
		if lineURL != normalizedURL {
			continue
		}
		// Preserve the original line in the suffix so reverting is just
		// `sed -i 's|^# disabled by wg-monitor [^:]*: ||'`.
		lines[i] = "# disabled by wg-monitor " + stamp + ": " + line
		hit = true
	}
	if !hit {
		return body, false
	}
	return []byte(strings.Join(lines, "")), true
}

// DisableFeed comments out the line in opkg config matching the given feed
// URL, writes a timestamped backup of the modified file, then re-runs
// SmartUpgrade so the user sees a single clean report.
//
// Behavior table:
//   - Invalid URL (not http/https): status="err", no FS access.
//   - URL not present in any conf: status="ok", "уже отключён или не найден", no FS writes.
//   - URL matched and commented: status from SmartUpgrade re-run (typically "ok").
//   - Lock held by concurrent op: status="locked".
//
// The opkg lock-file is held during the disable phase, released before the
// SmartUpgrade re-run (which takes its own lock). This means a concurrent
// SmartUpgrade can squeeze in between, which is acceptable: at worst the
// user sees two upgrade reports in quick succession.
func (o *OpkgRunner) DisableFeed(ctx context.Context, rawURL string) (status, output string, payload wire.OpkgUpgradeResult) {
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		return "err", "invalid feed URL: " + rawURL, payload
	}
	url := normalizeFeedURL(rawURL)

	if _, _, ok := o.lockHeldFresh(); ok {
		return "locked", opkgLockHeldText, payload
	}
	if err := o.releaseStaleLock(); err != nil {
		return "err", "clear stale lock: " + err.Error(), payload
	}
	if err := o.takeLock(); err != nil {
		if text, busy := opkgLockBusyText(err); busy {
			return "locked", text, payload
		}
		return "err", "acquire lock: " + err.Error(), payload
	}

	stamp := o.now().UTC().Format(time.RFC3339)
	backupSuffix := o.now().UTC().Format("20060102-150405")

	type feedDisablePlan struct {
		path    string
		oldBody []byte
		newBody []byte
	}
	var plans []feedDisablePlan
	for _, path := range o.opkgConfPaths() {
		body, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			o.releaseLock()
			return "err", fmt.Sprintf("read %s: %v", path, err), payload
		}
		newBody, hit := disableMatchingLine(body, url, stamp)
		if !hit {
			continue
		}
		plans = append(plans, feedDisablePlan{path: path, oldBody: body, newBody: newBody})
	}

	if len(plans) == 0 {
		o.releaseLock()
		return "ok", fmt.Sprintf("🔧 Фид %s уже отключён или не найден в opkg-конфигах.", url), payload
	}

	changedFiles := make([]string, 0, len(plans))
	for _, plan := range plans {
		if err := backupAndWrite(plan.path, plan.oldBody, plan.newBody, backupSuffix); err != nil {
			o.releaseLock()
			return "err", fmt.Sprintf("rewrite %s: %v", plan.path, err), payload
		}
		changedFiles = append(changedFiles, plan.path)
	}
	o.releaseLock()

	prefix := fmt.Sprintf("\U0001F527 \u041e\u0442\u043a\u043b\u044e\u0447\u0451\u043d \u0444\u0438\u0434 %s \u0432 %s (backup suffix: %s)\n\n",
		url, strings.Join(changedFiles, ", "), backupSuffix)
	s, smartOut, p := o.SmartUpgrade(ctx)
	combined := prefix + smartOut
	p.Output = combined
	return s, combined, p
}

// backupAndWrite writes oldBody to <path>.bak.<suffix>, then atomically
// replaces <path> with newBody. Atomicity via tmp-file + Rename ensures no
// half-written config is ever visible to opkg.
func backupAndWrite(path string, oldBody, newBody []byte, suffix string) error {
	bakPath := path + ".bak." + suffix
	if err := os.WriteFile(bakPath, oldBody, 0o644); err != nil {
		return fmt.Errorf("backup: %w", err)
	}
	tmpPath := path + ".tmp." + suffix
	if err := os.WriteFile(tmpPath, newBody, 0o644); err != nil {
		return fmt.Errorf("tmp write: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename: %w", err)
	}
	return nil
}

func humanKB(kb int64) string {
	if kb < 1024 {
		return fmt.Sprintf("%d KB", kb)
	}
	mb := float64(kb) / 1024.0
	return fmt.Sprintf("%.1f MB", mb)
}

func opkgLockFileOwner(path string) (pid int, alive bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "pid="); ok {
			p, err := strconv.Atoi(strings.TrimSpace(rest))
			if err != nil || p <= 0 {
				return 0, false
			}
			return p, processAlive(p)
		}
	}
	return 0, false
}

func (o *OpkgRunner) lockHeldFresh() (path string, age time.Duration, ok bool) {
	st, err := os.Stat(o.LockPath)
	if err != nil {
		return "", 0, false
	}
	age = o.now().Sub(st.ModTime())
	if age < o.LockTTL {
		if pid, alive := opkgLockFileOwner(o.LockPath); pid > 0 && !alive {
			return "", age, false
		}
		return o.LockPath, age, true
	}
	return "", age, false
}

func (o *OpkgRunner) releaseStaleLock() error {
	st, err := os.Stat(o.LockPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	pid, alive := opkgLockFileOwner(o.LockPath)
	deadOwner := pid > 0 && !alive
	if o.now().Sub(st.ModTime()) < o.LockTTL && !deadOwner {
		return nil
	}
	if err := os.Remove(o.LockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// errOpkgCronBusy -- общий замок держит живой владелец (AGENT-14).
var errOpkgCronBusy = errors.New("opkg lock is held by a running owner")

// errOpkgLockUnknownOwner -- замок свежий, но pid в нём нет (старый
// cron-скрипт): жив ли владелец, неизвестно.
var errOpkgLockUnknownOwner = errors.New("opkg lock is held, owner unknown")

// opkgLockHeldText -- свежий замок пакетов держит другая операция агента.
const opkgLockHeldText = "на роутере уже идёт другая операция с пакетами — повторите через пару минут"

// opkgCronBusyText -- владелец замка жив.
const opkgCronBusyText = "на роутере идёт другое обновление пакетов (по расписанию) — повторите через несколько минут"

// opkgLockUnknownOwnerText -- владелец неизвестен; говорим как есть.
const opkgLockUnknownOwnerText = "замок обновления пакетов занят, но чей — неизвестно (старый скрипт по расписанию не пишет свой номер процесса). Он снимется сам через 2 часа или после перезагрузки роутера"

// opkgLockBusyText -- текст для человека, если err -- «замок занят».
func opkgLockBusyText(err error) (string, bool) {
	switch {
	case errors.Is(err, errOpkgCronBusy):
		return opkgCronBusyText, true
	case errors.Is(err, errOpkgLockUnknownOwner):
		return opkgLockUnknownOwnerText, true
	}
	return "", false
}

func (o *OpkgRunner) takeLock() error {
	if err := os.MkdirAll(parentDir(o.LockPath), 0o755); err != nil {
		return err
	}
	if err := o.takeSharedLock(); err != nil {
		return err
	}
	f, err := os.OpenFile(o.LockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		o.releaseSharedLock()
		return err
	}
	_, _ = fmt.Fprintf(f, "pid=%d\n", os.Getpid())
	if cerr := f.Close(); cerr != nil {
		_ = os.Remove(o.LockPath)
		o.releaseSharedLock()
		return cerr
	}
	// Touch mtime to "now" — covers the case where the file existed but was stale.
	now := o.now()
	if err := os.Chtimes(o.LockPath, now, now); err != nil {
		_ = os.Remove(o.LockPath)
		o.releaseSharedLock()
		return err
	}
	return nil
}

func (o *OpkgRunner) releaseLock() {
	if err := os.Remove(o.LockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		// best-effort: nothing meaningful to do; next call will see stale-lock.
	}
	o.releaseSharedLock()
}

// takeSharedLock берёт mkdir-замок cron-скрипта (AGENT-14) и пишет в него
// свой pid. Занят: pid есть и процесс жив -- errOpkgCronBusy; pid есть, а
// процесса нет (kill -9) -- замок снимается и берётся; pid нет (старый
// cron-скрипт) -- брошенным считается только старше opkgSharedLockStale,
// иначе errOpkgLockUnknownOwner.
func (o *OpkgRunner) takeSharedLock() error {
	if o.SharedLockDir == "" {
		return nil
	}
	err := os.Mkdir(o.SharedLockDir, 0o755)
	if errors.Is(err, os.ErrExist) {
		switch MkdirLockState(o.SharedLockDir, o.now(), opkgSharedLockStale) {
		case LockHeld:
			return errOpkgCronBusy
		case LockHeldUnknownOwner:
			return errOpkgLockUnknownOwner
		case LockAbandoned:
			_ = os.RemoveAll(o.SharedLockDir)
		}
		// LockFree: владелец снял замок между mkdir и проверкой -- берём
		err = os.Mkdir(o.SharedLockDir, 0o755)
	}
	if errors.Is(err, os.ErrExist) {
		return errOpkgCronBusy // кто-то успел взять между снятием и взятием
	}
	if err != nil {
		return err
	}
	_ = os.WriteFile(filepath.Join(o.SharedLockDir, "pid"), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o644)
	o.mu.Lock()
	o.sharedHeld = true
	o.mu.Unlock()
	return nil
}

// opkgLockOwner -- pid владельца из замка и жив ли он. pid 0 -- не записан.
func opkgLockOwner(dir string) (pid int, alive bool) {
	b, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		return 0, false
	}
	pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, processAlive(pid)
}

func (o *OpkgRunner) releaseSharedLock() {
	o.mu.Lock()
	held := o.sharedHeld
	o.sharedHeld = false
	o.mu.Unlock()
	if !held {
		return
	}
	_ = os.RemoveAll(o.SharedLockDir)
}

// parentDir returns filepath.Dir without importing path/filepath at the top
// (keep imports tight). For lock paths like "/opt/var/wg-monitor/opkg.lock"
// this yields "/opt/var/wg-monitor".
func parentDir(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' || p[i] == '\\' {
			return p[:i]
		}
	}
	return "."
}
