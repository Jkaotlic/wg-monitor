package actions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

const ndmcComponentsListGolden_NoUpdate = "\x1b[K\n         firmware: \n              version: 5.00.C.11.0-0\n                title: 5.0.11\n\n          sandbox: stable\n\n            local: \n              sandbox: stable\n              version: 5.00.C.11.0-0\n"

const ndmcComponentsListGolden_HasUpdate = "\x1b[K\n         firmware: \n              version: 5.00.C.12.0-0\n                title: 5.0.12\n\n          sandbox: stable\n\n            local: \n              sandbox: stable\n              version: 5.00.C.11.0-0\n"

func TestParseComponentsList_NoUpdate(t *testing.T) {
	fs, err := parseComponentsList(ndmcComponentsListGolden_NoUpdate)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if fs.Current != "5.00.C.11.0-0" {
		t.Errorf("Current=%q, want 5.00.C.11.0-0", fs.Current)
	}
	if fs.Available != "" {
		t.Errorf("Available=%q, expected empty when current==firmware", fs.Available)
	}
	if fs.Channel != "stable" {
		t.Errorf("Channel=%q, want stable", fs.Channel)
	}
}

func TestParseComponentsList_HasUpdate(t *testing.T) {
	fs, err := parseComponentsList(ndmcComponentsListGolden_HasUpdate)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if fs.Current != "5.00.C.11.0-0" {
		t.Errorf("Current=%q, want 5.00.C.11.0-0", fs.Current)
	}
	if fs.Available != "5.00.C.12.0-0" {
		t.Errorf("Available=%q, want 5.00.C.12.0-0", fs.Available)
	}
	if fs.Channel != "stable" {
		t.Errorf("Channel=%q, want stable", fs.Channel)
	}
}

func TestParseComponentsList_CRLF(t *testing.T) {
	// Same content as NoUpdate golden but with CRLF line endings, as produced by
	// some SSH wrappers or Windows test fixtures.
	crlf := strings.ReplaceAll(ndmcComponentsListGolden_NoUpdate, "\n", "\r\n")
	fs, err := parseComponentsList(crlf)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if fs.Current != "5.00.C.11.0-0" {
		t.Errorf("Current=%q, want 5.00.C.11.0-0", fs.Current)
	}
	if fs.Available != "" {
		t.Errorf("Available=%q, expected empty when current==firmware", fs.Available)
	}
	if fs.Channel != "stable" {
		t.Errorf("Channel=%q, want stable", fs.Channel)
	}
}

func TestParseComponentsList_MissingLocal(t *testing.T) {
	in := "         firmware: \n              version: 5.00.C.11.0-0\n          sandbox: stable\n"
	if _, err := parseComponentsList(in); err == nil {
		t.Error("expected error when local block is missing")
	}
}

// TestParseComponentsList_IgnoresComponentBlocks reproduces the testkeen
// 2026-05-09 bug: the real `ndmc components list` output continues for ~2700
// lines AFTER `local:` with one `component:` block per installed package.
// Each component has its own `version:` line, which (before the fix) was
// silently overwriting localVersion. The last component in the list ended up
// determining what the bot rendered as "installed firmware".
func TestParseComponentsList_IgnoresComponentBlocks(t *testing.T) {
	in := "\x1b[K\n" +
		"         firmware: \n" +
		"              version: 5.00.C.11.0-0\n" +
		"                title: 5.0.11\n" +
		"\n" +
		"          sandbox: stable\n" +
		"\n" +
		"            local: \n" +
		"              sandbox: stable\n" +
		"              version: 5.00.C.11.0-0\n" +
		"                title: 5.0.11\n" +
		"\n" +
		"        component: \n" +
		"                 name: acl\n" +
		"              version: 5.00.C.11.0-0\n" +
		"\n" +
		"        component: \n" +
		"                 name: afp\n" +
		"            installed: 3.1.18-1\n" +
		"              version: 3.1.18-1\n" +
		"\n" +
		"        component: \n" +
		"                 name: chilli\n" +
		"              version: 1.6-1\n"
	fs, err := parseComponentsList(in)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if fs.Current != "5.00.C.11.0-0" {
		t.Errorf("Current=%q, want 5.00.C.11.0-0 (component blocks must NOT overwrite local.version)", fs.Current)
	}
	if fs.Available != "" {
		t.Errorf("Available=%q, expected empty (firmware == local)", fs.Available)
	}
	if fs.Channel != "stable" {
		t.Errorf("Channel=%q, want stable", fs.Channel)
	}
}

func TestGetFirmwareStatus_ExecError(t *testing.T) {
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return nil, &execErr{msg: "boom"}
	}
	if _, err := GetFirmwareStatus(context.Background(), exec, nil); err == nil {
		t.Fatal("expected error from exec failure")
	}
}

type execErr struct{ msg string }

func (e *execErr) Error() string { return e.msg }

func TestInstallFirmware_ExecCommand(t *testing.T) {
	noWait(t)
	inner, calls := fakeFirmwareExec(logBefore, logBefore, logBefore, logBefore)
	var commitArgv []string
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if strings.Join(args, " ") == "-c components commit" {
			commitArgv = append([]string{name}, args...)
		}
		return inner(ctx, name, args...)
	}
	if _, err := InstallFirmware(context.Background(), exec, nil); err != nil {
		t.Fatalf("InstallFirmware: %v", err)
	}
	if !slicesEq(commitArgv, []string{"ndmc", "-c", "components commit"}) {
		t.Fatalf("commitArgv=%v", commitArgv)
	}
	commits, firstLog, commitAt := 0, -1, -1
	for i, c := range *calls {
		if c == "-c components commit" {
			commits++
			commitAt = i
		}
		if c == "-c show log 400" && firstLog < 0 {
			firstLog = i
		}
	}
	if commits != 1 || firstLog < 0 || commitAt < firstLog {
		t.Fatalf("calls=%v", *calls)
	}
}

func TestInstallFirmware_ExecError(t *testing.T) {
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return nil, &execErr{msg: "no such command"}
	}
	noWait(t)
	if _, err := InstallFirmware(context.Background(), exec, nil); err == nil {
		t.Error("expected error from exec failure")
	}
}

func slicesEq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// --- tests for VersionAudit ---

type fakeAwgInfo struct {
	sysInfo awgmgr.SystemInfo
	hrStat  *awgmgr.HydraRouteStatus
	sysErr  error
	hrErr   error
}

func (f *fakeAwgInfo) SystemInfo(ctx context.Context) (*awgmgr.SystemInfo, error) {
	if f.sysErr != nil {
		return nil, f.sysErr
	}
	return &f.sysInfo, nil
}
func (f *fakeAwgInfo) HydraRouteStatus(ctx context.Context) (*awgmgr.HydraRouteStatus, error) {
	if f.hrErr != nil {
		return nil, f.hrErr
	}
	return f.hrStat, nil
}

const opkgInfoHrneoGolden = "Package: hrneo\nVersion: 2.4.0-1\nDepends: libc, ipset, iptables\nStatus: install user installed\n"
const procUptimeGolden = "105561.18 193126.14\n"
const procStatHrneoGolden = "20604 (hrneo) S 1 20602 1874 0 -1 4194560 62568 896951 0 0 278 1662 453 365 20 0 1 0 4118135 3846144 725\n"
const procStatAwgmgrGolden = "1895 (awg-manager) S 1 1894 1874 0 -1 4194560 50000 800000 0 0 200 1500 400 300 20 0 1 0 700000 3846144 600\n"

func TestParseHrneoOpkg(t *testing.T) {
	v, err := parseHrneoOpkg(opkgInfoHrneoGolden)
	if err != nil {
		t.Fatal(err)
	}
	if v != "2.4.0" {
		t.Errorf("got %q, want 2.4.0 (suffix -1 must be stripped)", v)
	}
}

func TestParseHrneoOpkg_PrefersInstalledBlock(t *testing.T) {
	multi := "Package: hrneo\nVersion: 3.99.0-1\nStatus: unknown ok not-installed\n\nPackage: hrneo\nVersion: 3.24.2-2\nStatus: install user installed\n"
	v, err := parseHrneoOpkg(multi)
	if err != nil {
		t.Fatal(err)
	}
	if v != "3.24.2" {
		t.Errorf("got %q, want 3.24.2 (installed block, not candidate)", v)
	}
}

func TestParseHrneoOpkg_NoVersion(t *testing.T) {
	if _, err := parseHrneoOpkg("Package: hrneo\nStatus: install user installed\n"); err == nil {
		t.Error("expected error when Version line missing")
	}
}

func TestHumanizeUptime(t *testing.T) {
	cases := map[int64]string{
		0:                 "0с",
		42:                "42с",
		83:                "1м 23с",
		5*60 + 30:         "5м 30с",
		3600 + 30*60:      "1ч 30м",
		25*3600 + 4*3600:  "1д 5ч", // 29 hours = 1d 5h
		3*86400 + 4*3600:  "3д 4ч",
		7*86400 + 12*3600: "7д 12ч",
	}
	for sec, want := range cases {
		if got := humanizeUptime(sec); got != want {
			t.Errorf("humanizeUptime(%d)=%q, want %q", sec, got, want)
		}
	}
}

func TestDaemonUptime_OK(t *testing.T) {
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "pidof" && len(args) == 1 && args[0] == "hrneo":
			return []byte("20604\n"), nil
		case name == "cat" && len(args) == 1 && args[0] == "/proc/20604/stat":
			return []byte(procStatHrneoGolden), nil
		}
		return nil, fmt.Errorf("unexpected exec: %s %v", name, args)
	}
	const sysUp = 105561.18
	got := daemonUptime(context.Background(), exec, sysUp, "hrneo")
	// daemon_uptime = 105561 - (4118135/100) = 105561 - 41181 = 64380 sec ≈ 17h 53m
	// 64380 / 3600 = 17.88 → "17ч 53м"
	if got != "17ч 53м" {
		t.Errorf("got %q, want \"17ч 53м\"", got)
	}
}

func TestDaemonUptime_NotRunning(t *testing.T) {
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return nil, fmt.Errorf("not running")
	}
	if got := daemonUptime(context.Background(), exec, 1000.0, "missing"); got != "" {
		t.Errorf("expected empty when daemon missing, got %q", got)
	}
}

func TestVersionAudit_AllFields(t *testing.T) {
	awg := &fakeAwgInfo{
		sysInfo: awgmgr.SystemInfo{Version: "2.8.2", FirmwareVersion: "5.00.C.11.0-0", ActiveBackend: "native"},
		hrStat:  &awgmgr.HydraRouteStatus{Installed: true, Running: true},
	}
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "ndmc" && len(args) == 2 && args[1] == "components list":
			return []byte(ndmcComponentsListGolden_NoUpdate), nil
		case name == "opkg" && len(args) == 2 && args[0] == "info" && args[1] == "hrneo":
			return []byte(opkgInfoHrneoGolden), nil
		case name == "cat" && len(args) == 1 && args[0] == "/proc/uptime":
			return []byte(procUptimeGolden), nil
		case name == "pidof" && len(args) == 1 && args[0] == "hrneo":
			return []byte("20604\n"), nil
		case name == "pidof" && len(args) == 1 && args[0] == "awg-manager":
			return []byte("1895\n"), nil
		case name == "cat" && len(args) == 1 && args[0] == "/proc/20604/stat":
			return []byte(procStatHrneoGolden), nil
		case name == "cat" && len(args) == 1 && args[0] == "/proc/1895/stat":
			return []byte(procStatAwgmgrGolden), nil
		}
		return nil, fmt.Errorf("unexpected exec: %s %v", name, args)
	}
	got, err := VersionAudit(context.Background(), awg, exec, nil)
	if err != nil {
		t.Fatalf("VersionAudit: %v", err)
	}
	if got.AwgmgrVersion != "2.8.2" {
		t.Errorf("AwgmgrVersion=%q", got.AwgmgrVersion)
	}
	if got.AwgmgrBackend != "native" {
		t.Errorf("AwgmgrBackend=%q, want native", got.AwgmgrBackend)
	}
	if !got.AwgmgrRunning {
		t.Error("AwgmgrRunning should be true after successful SystemInfo")
	}
	if got.HrneoInstalled == nil {
		t.Fatal("HrneoInstalled = nil: опрос удался, ответ обязан быть явным")
	}
	if !*got.HrneoInstalled {
		t.Error("HrneoInstalled should reflect HydraRouteStatus.Installed")
	}
	if !got.HrneoRunning {
		t.Error("HrneoRunning should reflect HydraRouteStatus.Running")
	}
	if got.HrneoVersion != "2.4.0" {
		t.Errorf("HrneoVersion=%q", got.HrneoVersion)
	}
	if got.FirmwareCurrent != "5.00.C.11.0-0" {
		t.Errorf("FirmwareCurrent=%q", got.FirmwareCurrent)
	}
	if got.FirmwareAvail != "" {
		t.Errorf("FirmwareAvail=%q, expected empty (no update in golden)", got.FirmwareAvail)
	}
	if got.HrneoUptime != "17ч 53м" {
		t.Errorf("HrneoUptime=%q", got.HrneoUptime)
	}
	if got.AwgmgrUptime != "1д 3ч" {
		t.Errorf("AwgmgrUptime=%q, want 1д 3ч", got.AwgmgrUptime)
	}
}

// HRStatus не ответил -- это «не знаем», и указатель обязан остаться nil.
//
// Это ИСТОЧНИК инварианта: значение кладёт агент, а бэкенд его только
// переносит. Пока этот путь не проверял ни один тест (поле hrErr в фейке было,
// но его никто не задавал), правка агента могла вернуть прежнюю порчу данных --
// неудачный опрос затирал бы в базе известное «установлен» -- и пройти весь
// набор зелёным.
func TestVersionAudit_HrneoStatusFailed_LeavesInstalledUnknown(t *testing.T) {
	awg := &fakeAwgInfo{
		sysInfo: awgmgr.SystemInfo{Version: "2.8.2", FirmwareVersion: "5.00.C.11.0-0"},
		hrErr:   fmt.Errorf("HRStatus недоступен"),
	}
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "ndmc":
			return []byte(ndmcComponentsListGolden_NoUpdate), nil
		case name == "cat" && args[0] == "/proc/uptime":
			return []byte(procUptimeGolden), nil
		case name == "pidof" && args[0] == "awg-manager":
			return []byte("1895\n"), nil
		case name == "cat" && args[0] == "/proc/1895/stat":
			return []byte(procStatAwgmgrGolden), nil
		}
		return nil, fmt.Errorf("unexpected: %s %v", name, args)
	}
	// Опрос hrneo -- best-effort: его отказ не имеет права уронить весь аудит.
	got, err := VersionAudit(context.Background(), awg, exec, nil)
	if err != nil {
		t.Fatalf("VersionAudit: %v", err)
	}
	if got.HrneoInstalled != nil {
		t.Errorf("HrneoInstalled = %v: несработавший опрос выдан за ответ «не установлен»", *got.HrneoInstalled)
	}
	// А остальное обязано доехать -- иначе тест выродился бы в «аудит ничего
	// не вернул», и nil выше ничего бы не доказывал.
	if got.AwgmgrVersion != "2.8.2" {
		t.Errorf("AwgmgrVersion=%q, хотим 2.8.2", got.AwgmgrVersion)
	}
	if got.HrneoVersion != "" {
		t.Errorf("HrneoVersion=%q: версия без удавшегося опроса -- выдумка", got.HrneoVersion)
	}
}

func TestVersionAudit_HrneoNotInstalled(t *testing.T) {
	awg := &fakeAwgInfo{
		sysInfo: awgmgr.SystemInfo{Version: "2.8.2", FirmwareVersion: "5.00.C.11.0-0"},
		hrStat:  &awgmgr.HydraRouteStatus{Installed: false, Running: false},
	}
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "ndmc":
			return []byte(ndmcComponentsListGolden_NoUpdate), nil
		case name == "cat" && args[0] == "/proc/uptime":
			return []byte(procUptimeGolden), nil
		case name == "pidof" && args[0] == "awg-manager":
			return []byte("1895\n"), nil
		case name == "cat" && args[0] == "/proc/1895/stat":
			return []byte(procStatAwgmgrGolden), nil
		}
		return nil, fmt.Errorf("unexpected: %s %v", name, args)
	}
	got, err := VersionAudit(context.Background(), awg, exec, nil)
	if err != nil {
		t.Fatalf("VersionAudit: %v", err)
	}
	if got.HrneoVersion != "" {
		t.Errorf("expected empty HrneoVersion when !Installed, got %q", got.HrneoVersion)
	}
	// Опрос ответил «не установлен» -- это ОТВЕТ, и он обязан уехать явным
	// false, а не превратиться в «не знаем».
	if got.HrneoInstalled == nil {
		t.Fatal("HrneoInstalled = nil: удавшийся опрос выдан за молчание")
	}
	if *got.HrneoInstalled {
		t.Error("HrneoInstalled should be false when HydraRouteStatus reports not installed")
	}
	if got.HrneoRunning {
		t.Error("HrneoRunning should be false when HydraRouteStatus reports not running")
	}
	if got.HrneoUptime != "" {
		t.Errorf("expected empty HrneoUptime when !Installed, got %q", got.HrneoUptime)
	}
}

func TestVersionAudit_HrneoInstalledButStopped(t *testing.T) {
	awg := &fakeAwgInfo{
		sysInfo: awgmgr.SystemInfo{Version: "2.8.2", FirmwareVersion: "5.00.C.11.0-0"},
		hrStat:  &awgmgr.HydraRouteStatus{Installed: true, Running: false},
	}
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "ndmc":
			return []byte(ndmcComponentsListGolden_NoUpdate), nil
		case name == "opkg" && len(args) == 2 && args[0] == "info" && args[1] == "hrneo":
			return []byte(opkgInfoHrneoGolden), nil
		case name == "cat" && args[0] == "/proc/uptime":
			return []byte(procUptimeGolden), nil
		case name == "pidof" && args[0] == "awg-manager":
			return []byte("1895\n"), nil
		case name == "cat" && args[0] == "/proc/1895/stat":
			return []byte(procStatAwgmgrGolden), nil
		}
		return nil, fmt.Errorf("unexpected: %s %v", name, args)
	}
	got, err := VersionAudit(context.Background(), awg, exec, nil)
	if err != nil {
		t.Fatalf("VersionAudit: %v", err)
	}
	if got.HrneoInstalled == nil || !*got.HrneoInstalled {
		t.Fatal("HrneoInstalled should be true")
	}
	if got.HrneoRunning {
		t.Fatal("HrneoRunning should be false for a stopped daemon")
	}
	if got.HrneoVersion != "2.4.0" {
		t.Fatalf("HrneoVersion=%q, want 2.4.0", got.HrneoVersion)
	}
	if got.HrneoUptime != "" {
		t.Fatalf("stopped hrneo should not have uptime, got %q", got.HrneoUptime)
	}
}

func TestEncodeVersionAudit_RoundTrip(t *testing.T) {
	in := wire.VersionAudit{AwgmgrVersion: "2.8.2", FirmwareCurrent: "5.0.0", HrneoVersion: "2.4.0"}
	s, err := EncodeVersionAudit(in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s, `"awgmgr_version":"2.8.2"`) {
		t.Errorf("encoded missing field: %s", s)
	}
}

func TestVersionAudit_SysInfoError(t *testing.T) {
	awg := &fakeAwgInfo{sysErr: fmt.Errorf("connection refused")}
	// Phase 1 fans out concurrently, so other exec'es may run; just return
	// errors so the best-effort callers ignore them. We only assert on the
	// final error surfacing the SystemInfo failure.
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return nil, fmt.Errorf("ignored")
	}
	_, err := VersionAudit(context.Background(), awg, exec, nil)
	if err == nil {
		t.Fatal("expected non-nil error when SystemInfo fails")
	}
	if !strings.Contains(err.Error(), "SystemInfo") {
		t.Errorf("error should mention SystemInfo, got: %v", err)
	}
}

// Версия модуля ядра приезжает в каждом отчёте (checks/awgmgr_check.go:33-35),
// но в wire.VersionAudit её не было -- сравнить «было/стало» было физически нечем.
func TestVersionAudit_CarriesKernelModuleFields(t *testing.T) {
	awg := &fakeAwgInfo{sysInfo: awgmgr.SystemInfo{
		Version: "2.18.0", ActiveBackend: "kernel", FirmwareVersion: "4.3.7",
		KernelModuleVersion: "1.1.0", KernelModuleModel: "KN-1811", KernelModuleLoaded: true,
	}}
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return nil, fmt.Errorf("ignored: остальные источники здесь не при чём")
	}
	va, err := VersionAudit(context.Background(), awg, exec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if va.KmodVersion != "1.1.0" || va.KmodModel != "KN-1811" {
		t.Errorf("модуль ядра не перенесён: %+v", va)
	}
	if va.KmodLoaded == nil || !*va.KmodLoaded {
		t.Error("kmod_loaded обязан быть указателем со значением true")
	}
}

// Модуль ядра не загружен -- это ответ, и он обязан отличаться от молчания
// агента. Указатель на false, а не nil.
func TestVersionAudit_KernelModuleNotLoadedIsAnswerNotSilence(t *testing.T) {
	awg := &fakeAwgInfo{sysInfo: awgmgr.SystemInfo{
		Version: "2.18.0", KernelModuleVersion: "1.1.0", KernelModuleLoaded: false,
	}}
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return nil, fmt.Errorf("ignored")
	}
	va, err := VersionAudit(context.Background(), awg, exec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if va.KmodLoaded == nil {
		t.Fatal("kmod_loaded = nil: «не загружен» выдан за «агент не сказал»")
	}
	if *va.KmodLoaded {
		t.Error("kmod_loaded = true, хотим false")
	}
}

func TestVersionAudit_CarriesLoadedKernelModuleVersion(t *testing.T) {
	awg := &fakeAwgInfo{sysInfo: awgmgr.SystemInfo{
		Version: "2.19.0+r2", KernelModuleVersion: "3.2.20260930", KernelModuleLoadedVersion: "3.1.20260906", KernelModuleLoaded: true,
	}}
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return nil, fmt.Errorf("ignored")
	}
	va, err := VersionAudit(context.Background(), awg, exec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if va.KmodLoadedVersion != "3.1.20260906" {
		t.Errorf("KmodLoadedVersion = %q", va.KmodLoadedVersion)
	}
}

func TestParseProcStatStarttime(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want int64
		ok   bool
	}{
		{
			name: "simple",
			in:   "1234 (myproc) S 1 1234 1234 0 -1 4194560 0 0 0 0 0 0 0 0 20 0 1 0 555000 1024 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0",
			want: 555000,
			ok:   true,
		},
		{
			name: "name with spaces and parens",
			in:   "999 ((weird) name)) R 1 999 999 0 -1 4194560 0 0 0 0 0 0 0 0 20 0 1 0 12345 1024 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0",
			want: 12345,
			ok:   true,
		},
		{
			name: "no closing paren",
			in:   "1234 myproc S 1 1234",
			ok:   false,
		},
		{
			name: "too few fields after )",
			in:   "1 (x) S 1 2 3",
			ok:   false,
		},
	}
	for _, c := range cases {
		got, ok := parseProcStatStarttime(c.in)
		if ok != c.ok {
			t.Errorf("%s: ok=%v want %v", c.name, ok, c.ok)
			continue
		}
		if ok && got != c.want {
			t.Errorf("%s: got=%d want %d", c.name, got, c.want)
		}
	}
}

// Наборы, которые роутер описывает только правилами sing-box или ссылкой на
// подписку, применить как DNS/HR-Neo правило нельзя -- они не попадают в
// каталог. Но их число уезжает экрану: молча показать 75 из 87 значит
// соврать размером каталога. (Форма ответа сверена с живым awg-manager
// 2.17.2+r21, где hydraRoute.geoTags исчез вовсе.)
func TestRouteTemplatesJSON_CountsUnappliablePresets(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/presets", func(w http.ResponseWriter, r *http.Request) {
		// Конверт списан с живого роутера: data -- объект с presets внутри.
		_, _ = w.Write([]byte(`{"success":true,"data":{"presets":[
			{"id":"figma","name":"Figma","category":"developer","engines":{"dns":{"domains":["figma.com"]}}},
			{"id":"rkn","name":"Заблокировано в РФ","category":"block","engines":{"singbox":{"ruleSets":[{"tag":"geosite-rkn"}]}}},
			{"id":"apple","name":"Apple","category":"cloud","engines":{"singbox":{"ruleSets":[{"tag":"geosite-apple"}]}}}
		]}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	out, err := RouteTemplatesJSON(context.Background(), awgmgr.New(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	var got wire.RouteTemplates
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Templates) != 1 || got.Templates[0].ID != "figma" {
		t.Fatalf("templates = %+v", got.Templates)
	}
	if got.Skipped != 2 {
		t.Fatalf("skipped = %d, want 2", got.Skipped)
	}
}

func TestGetFirmwareStatus_ParseErrorCarriesExcerpt(t *testing.T) {
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return []byte("\x1b[K\n   Components::Manager: list is being updated, try later.\n"), nil
	}
	_, err := GetFirmwareStatus(context.Background(), exec, nil)
	if err == nil || !strings.Contains(err.Error(), "list is being updated, try later.") {
		t.Fatalf("err = %v", err)
	}
}

func TestGetFirmwareStatus_FirmwareWithoutLocalMeansServerSilent(t *testing.T) {
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return []byte("\x1b[K\n         firmware: \n          sandbox: stable\n"), nil
	}
	_, err := GetFirmwareStatus(context.Background(), exec, nil)
	if err == nil || !strings.HasPrefix(err.Error(), FirmwareServerSilent) {
		t.Fatalf("err = %v", err)
	}
}

func TestGetFirmwareStatus_ExecErrorCarriesExcerpt(t *testing.T) {
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return []byte("Core::Ndss: cannot connect to the server.\n"), errors.New("exit status 1")
	}
	_, err := GetFirmwareStatus(context.Background(), exec, nil)
	if err == nil || !strings.Contains(err.Error(), "cannot connect to the server") {
		t.Fatalf("err = %v", err)
	}
}

func fakeFirmwareExec(before string, after ...string) (ExecFunc, *[]string) {
	var calls []string
	n := 0
	committed := false
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		cmd := strings.Join(args, " ")
		calls = append(calls, cmd)
		switch cmd {
		case "-c components commit":
			committed = true
			return nil, nil
		case "-c show log 400":
			if !committed {
				return []byte(before), nil
			}
			if n < len(after) {
				n++
			}
			return []byte(after[n-1]), nil
		}
		return nil, fmt.Errorf("unexpected %q", cmd)
	}, &calls
}

const logBefore = "I [Sep 30 11:30:37] ndm: Core::System::StartupConfig: configuration saved.\n"

func noWait(t *testing.T) {
	old := firmwareWatch
	oldRCI := firmwareWatchRCI
	firmwareWatch = firmwareWatchCfg{total: 3, sleep: func(context.Context) error { return nil }}
	firmwareWatchRCI = firmwareWatch
	t.Cleanup(func() { firmwareWatch, firmwareWatchRCI = old, oldRCI })
}

func TestInstallFirmware_NdssFailureIsError(t *testing.T) {
	noWait(t)
	after := logBefore +
		"I [Sep 30 11:31:54] ndm: Components::Manager: update task started.\n" +
		"E [Sep 30 11:31:54] ndm: Core::Ndss: [7758] cannot connect to the server.\n" +
		"E [Sep 30 11:31:54] ndm: Components::UpdateTask: request failed (0).\n" +
		"W [Sep 30 11:31:54] ndm: Components::Manager: update interrupted.\n"
	exec, _ := fakeFirmwareExec(logBefore, after)
	_, err := InstallFirmware(context.Background(), exec, nil)
	if err == nil || !strings.HasPrefix(err.Error(), FirmwareInterrupted) || !strings.Contains(err.Error(), "cannot connect to the server") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "[Sep 30") {
		t.Fatalf("метки времени в тексте: %v", err)
	}
}

func TestInstallFirmware_StartedWithoutFailure(t *testing.T) {
	noWait(t)
	after := logBefore + "I [Sep 30 11:31:54] ndm: Components::Manager: update task started.\n"
	exec, rci, _ := fakeFirmware(rciCommitStarted, nil, logBefore, after, after, after)
	msg, err := InstallFirmware(context.Background(), exec, rci)
	if err != nil || msg != FirmwareStartedMsg {
		t.Fatalf("%q %v", msg, err)
	}
}

func TestInstallFirmware_SilenceIsUnconfirmed(t *testing.T) {
	noWait(t)
	exec, _ := fakeFirmwareExec(logBefore, logBefore, logBefore, logBefore)
	msg, err := InstallFirmware(context.Background(), exec, nil)
	// Путь ndmc (RCI нет): к метке дописана пометка, начало строки прежнее.
	if err != nil || !strings.HasPrefix(msg, FirmwareUnconfirmedMsg) {
		t.Fatalf("%q %v", msg, err)
	}
}

func TestInstallFirmware_IgnoresOldLines(t *testing.T) {
	noWait(t)
	old := "W [Sep 29 09:00:00] ndm: Components::Manager: update interrupted.\n"
	after := old + "I [Sep 30 11:31:54] ndm: Components::Manager: update task started.\n"
	exec, rci, _ := fakeFirmware(rciCommitStarted, nil, old, after, after, after)
	msg, err := InstallFirmware(context.Background(), exec, rci)
	if err != nil || msg != FirmwareStartedMsg {
		t.Fatalf("старая строка засчитана: %q %v", msg, err)
	}
}

func TestInstallFirmware_CommitErrorStillError(t *testing.T) {
	noWait(t)
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if strings.Join(args, " ") == "-c components commit" {
			return []byte("Components::Manager: nothing to commit.\n"), errors.New("exit status 1")
		}
		return []byte(logBefore), nil
	}
	_, err := InstallFirmware(context.Background(), exec, nil)
	if err == nil || !strings.Contains(err.Error(), "nothing to commit") {
		t.Fatalf("err = %v", err)
	}
}

func TestInstallFirmware_NdssAloneIsNotFailure(t *testing.T) {
	noWait(t)
	after := logBefore +
		"I [Sep 30 11:31:54] ndm: Components::Manager: update task started.\n" +
		"E [Sep 30 11:31:54] ndm: Core::Ndss: [7758] cannot connect to the server.\n"
	exec, rci, _ := fakeFirmware(rciCommitStarted, nil, logBefore, after, after, after)
	msg, err := InstallFirmware(context.Background(), exec, rci)
	if err != nil || msg != FirmwareStartedMsg {
		t.Fatalf("%q %v", msg, err)
	}
}

func TestInstallFirmware_PreReadFailureIsUnconfirmed(t *testing.T) {
	noWait(t)
	old := "W [Sep 29 09:00:00] ndm: Components::Manager: update interrupted.\n"
	committed := false
	exec := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch strings.Join(args, " ") {
		case "-c components commit":
			committed = true
			return nil, nil
		case "-c show log 400":
			if !committed {
				return nil, errors.New("exit status 1")
			}
			return []byte(old), nil
		}
		return nil, fmt.Errorf("unexpected %v", args)
	}
	msg, err := InstallFirmware(context.Background(), exec, nil)
	// Путь ndmc (RCI нет): к метке дописана пометка, начало строки прежнее.
	if err != nil || !strings.HasPrefix(msg, FirmwareUnconfirmedMsg) {
		t.Fatalf("%q %v", msg, err)
	}
}
