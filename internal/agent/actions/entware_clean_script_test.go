package actions

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestEntwareCleanScriptContractAndSyntax(t *testing.T) {
	got, err := (&EntwareCleanManager{}).scriptText()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`OPT_ROOT="/opt"`,
		"BAK_MAX_AGE_DAYS=7",
		"VAR_LOG_MAX_KB=512",
		"VAR_LOG_KEEP_KB=128",
		"clean_old_bak_wgm",
		"rotate_var_logs",
		"top_opt_dirs",
		`log "status=diag top_opt=$top_dirs"`,
		`log "status=ok mem_before_kb=$before mem_after_kb=$after freed_kb=$freed opt_free_before_kb=$free opt_free_kb=$free_after bak_removed=$bak_removed logs_rotated=$logs_rotated"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("script missing %q:\n%s", want, got)
		}
	}
	diagIdx := strings.Index(got, `log "status=diag top_opt=$top_dirs"`)
	okIdx := strings.Index(got, `log "status=ok `)
	if diagIdx < 0 || okIdx < 0 || diagIdx >= okIdx {
		t.Fatalf("status=diag must be logged before status=ok (diag=%d ok=%d)", diagIdx, okIdx)
	}
	if runtime.GOOS != "windows" {
		cmd := exec.Command("sh", "-n")
		cmd.Stdin = strings.NewReader(got)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("sh -n failed: %v\n%s", err, out)
		}
	}
}

func TestEntwareCleanScript_BakLogRotateAndTopOpt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	d := t.TempDir()
	optRoot := filepath.Join(d, "opt")
	dnsDir := filepath.Join(optRoot, "etc", "HydraRoute", "dns")
	logDir := filepath.Join(optRoot, "var", "log")
	bigDir := filepath.Join(optRoot, "bigdir")
	medDir := filepath.Join(optRoot, "meddir")
	for _, p := range []string{dnsDir, logDir, bigDir, medDir} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	oldBak := filepath.Join(dnsDir, "hrdns.conf.bak-wgm")
	freshBak := filepath.Join(dnsDir, "dns.json.bak-wgm")
	oldConf := filepath.Join(dnsDir, "hrdns.conf")
	for _, p := range []string{oldBak, freshBak, oldConf} {
		if err := os.WriteFile(p, []byte("cfg\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tenDaysAgo := time.Now().Add(-10 * 24 * time.Hour)
	thirtyDaysAgo := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(oldBak, tenDaysAgo, tenDaysAgo); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(oldConf, thirtyDaysAgo, thirtyDaysAgo); err != nil {
		t.Fatal(err)
	}

	hugeLog := filepath.Join(logDir, "huge.log")
	tailMarker := "TAIL_MARKER_END\n"
	hugeData := append(bytes.Repeat([]byte("A"), 700*1024-len(tailMarker)), []byte(tailMarker)...)
	if err := os.WriteFile(hugeLog, hugeData, 0o644); err != nil {
		t.Fatal(err)
	}
	smallLog := filepath.Join(logDir, "small.log")
	smallData := bytes.Repeat([]byte("S"), 2*1024)
	if err := os.WriteFile(smallLog, smallData, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(bigDir, "blob"), bytes.Repeat([]byte("B"), 300*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(medDir, "blob"), bytes.Repeat([]byte("M"), 100*1024), 0o644); err != nil {
		t.Fatal(err)
	}

	shims := filepath.Join(d, "shims")
	if err := os.MkdirAll(shims, 0o755); err != nil {
		t.Fatal(err)
	}
	df := "#!/bin/sh\necho 'Filesystem 1K-blocks Used Available Use% Mounted'\necho '/dev/sda1 1000000 1000 900000 1% /opt'\n"
	if err := os.WriteFile(filepath.Join(shims, "df"), []byte(df), 0o755); err != nil {
		t.Fatal(err)
	}

	logPath := filepath.Join(logDir, "wg-monitor", "entware-cleanup.log")
	lockDir := filepath.Join(d, "clean.lock")
	s, err := (&EntwareCleanManager{
		OptRoot: optRoot,
		LogPath: logPath,
		LockDir: lockDir,
	}).scriptText()
	if err != nil {
		t.Fatal(err)
	}
	const oldPath = "PATH=/opt/bin:/opt/sbin:/usr/bin:/usr/sbin:/bin:/sbin\n"
	s = strings.Replace(s, oldPath, "PATH="+shims+":/usr/bin:/bin:/usr/sbin:/sbin\n", 1)
	scriptPath := filepath.Join(d, "clean.sh")
	if err := os.WriteFile(scriptPath, []byte(s), 0o755); err != nil {
		t.Fatal(err)
	}

	if out, err := exec.Command("sh", scriptPath).CombinedOutput(); err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}

	if _, err := os.Stat(oldBak); !os.IsNotExist(err) {
		t.Fatalf("expected old *.bak-wgm to be removed, err=%v", err)
	}
	if _, err := os.Stat(freshBak); err != nil {
		t.Fatalf("expected fresh *.bak-wgm to stay, err=%v", err)
	}
	if _, err := os.Stat(oldConf); err != nil {
		t.Fatalf("expected old non-bak config to stay, err=%v", err)
	}

	gotHuge, err := os.ReadFile(hugeLog)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotHuge) != 128*1024 {
		t.Fatalf("huge.log size = %d, want %d", len(gotHuge), 128*1024)
	}
	if !bytes.HasSuffix(gotHuge, []byte(tailMarker)) {
		t.Fatalf("huge.log lost tail marker")
	}

	gotSmall, err := os.ReadFile(smallLog)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotSmall, smallData) {
		t.Fatalf("small.log was modified")
	}

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logStr := string(rawLog)
	lines := strings.Split(strings.TrimSpace(logStr), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected diag + ok lines in log:\n%s", logStr)
	}
	if !strings.Contains(logStr, "status=diag top_opt=") || !strings.Contains(logStr, "bigdir") {
		t.Fatalf("missing top_opt diag line or bigdir:\n%s", logStr)
	}
	last := lines[len(lines)-1]
	if !strings.Contains(last, "status=ok ") || !strings.Contains(last, "bak_removed=1") || !strings.Contains(last, "logs_rotated=1") {
		t.Fatalf("unexpected final log line: %q\nfull:\n%s", last, logStr)
	}
	if _, lastStatus, _ := parseEntwareCleanLogTail(logStr); lastStatus != "ok" {
		t.Fatalf("parseEntwareCleanLogTail lastStatus = %q, want ok\nlog:\n%s", lastStatus, logStr)
	}
}

// Значения подставляются агентом в строки-заглушки сверху; путь журнала и
// OPT_ROOT -- в кавычках, как раньше (%q).
func TestEntwareCleanScriptSubstitutesValues(t *testing.T) {
	m := &EntwareCleanManager{
		OptRoot:           "/tmp/my opt",
		LogPath:           "/tmp/x y/clean.log",
		MinFreeKB:         111,
		MinMemAvailableKB: 222,
		MaxLogKB:          33,
	}

	got, err := m.scriptText()
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		"\nOPT_ROOT=\"/tmp/my opt\"\n",
		"\nLOG=\"/tmp/x y/clean.log\"\n",
		"\nMIN_FREE_KB=111\n",
		"\nMIN_MEM_AVAILABLE_KB=222\n",
		"\nMAX_LOG_KB=33\n",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("script missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "/opt/var/log/wg-monitor/entware-cleanup.log") {
		t.Fatalf("default log path survived substitution:\n%s", got)
	}
}
