package actions

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// swapScenario runs the swap script with an isolated init script and /proc.
// The sleep fixture advances the clock, changing process and report state
// at the same steps where the swap script samples them.
//
// Шаги sleep: 1 и 2 -- паузы до замены, дальше каждый шаг -- 5-секундный
// тик опроса (i = шаг - 2).
type swapScenario struct {
	requireReport  bool
	diesAtTick     int // 0 -- не умирает
	okAtTick       int // 0 -- метки report-ok нет
	rejectedAtTick int
	// A wrapper mentions the binary as an argument after the agent dies.
	wrapperStillRunning bool
	oldProcessStays     bool
	missingArtifact     bool
	failInstall         bool
	failBackup          bool
}

type swapResult struct {
	binary string
	backup bool
	stops  int
	starts int
	ticks  int
	err    error
}

func runSwapScenario(t *testing.T, sc swapScenario) swapResult {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	d := t.TempDir()
	bin := filepath.Join(d, "wg-monitor")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(bin, []byte("old"), 0o755))
	if !sc.missingArtifact {
		must(os.WriteFile(bin+".new", []byte("new"), 0o755))
	}
	okMarker, rejMarker := filepath.Join(d, "report-ok"), filepath.Join(d, "report-rejected")
	shims := filepath.Join(d, "shims")
	must(os.MkdirAll(shims, 0o755))
	tickAction := func(tick int, cmd string) string {
		if tick <= 0 {
			return ""
		}
		return `[ "$i" -eq ` + strconv.Itoa(tick) + ` ] && ` + cmd + "\n"
	}
	proc := filepath.Join(d, "proc")
	must(os.MkdirAll(filepath.Join(proc, "456"), 0o755))
	must(os.MkdirAll(filepath.Join(proc, "99"), 0o755))
	if sc.oldProcessStays {
		must(os.Link(bin, filepath.Join(proc, "99", "exe")))
	} else {
		must(os.Symlink("/bin/sh", filepath.Join(proc, "99", "exe")))
	}
	initScript := filepath.Join(d, "init.sh")
	must(os.WriteFile(initScript, []byte(`#!/bin/sh
echo "$1" >> "$D/service"
if [ -e /dev/fd/3 ]; then
	touch "$D/inherited-lock"
fi
case "$1" in
	start)
		touch "$D/running"
		ln "$D/wg-monitor" "$D/proc/456/exe"
		;;
	stop)
		rm -f "$D/running" "$D/proc/456/exe"
		;;
esac
`), 0o755))
	sleepShim := `#!/bin/sh
n=$(cat "$D/sleeps" 2>/dev/null || echo 0); n=$((n+1)); echo $n > "$D/sleeps"
i=$((n-2))
` + tickAction(sc.diesAtTick, `rm -f "$D/running" "$D/proc/456/exe"`) +
		tickAction(sc.okAtTick, `touch "`+okMarker+`"`) +
		tickAction(sc.rejectedAtTick, `touch "`+rejMarker+`"`) + "exit 0\n"
	running := "#!/bin/sh\n[ -f \"$D/running\" ]\n"
	ps := "#!/bin/sh\nexit 0\n"
	if sc.wrapperStillRunning {
		running = "#!/bin/sh\nexit 1\n"
		ps = "#!/bin/sh\necho '  PID USER       VSZ STAT COMMAND'\n" +
			"echo \"   99 root      1000 S    sh /opt/bin/wrapper $D/wg-monitor\"\n" +
			"[ -f \"$D/running\" ] && echo \"  456 root     20000 S    $D/wg-monitor -config /opt/etc/wg-monitor/config.yaml\"\n" +
			"exit 0\n"
	}
	for name, body := range map[string]string{
		"sleep": sleepShim, "pidof": running, "pgrep": running,
		"ps":      ps,
		"killall": "#!/bin/sh\nrm -f \"$D/running\"\nexit 0\n",
	} {
		must(os.WriteFile(filepath.Join(shims, name), []byte(body), 0o755))
	}
	if sc.failInstall {
		must(os.WriteFile(filepath.Join(shims, "mv"), []byte(`#!/bin/sh
[ "$1" = "-f" ] && shift
[ "$1" = "$D/wg-monitor.new" ] && exit 1
exec /bin/mv "$@"
`), 0o755))
	}
	if sc.failBackup {
		must(os.WriteFile(filepath.Join(shims, "cp"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
	}
	script := filepath.Join(d, "swap.sh")
	replace := strings.NewReplacer("/opt/etc/init.d/S99wg-monitor", initScript, "/proc/", proc+"/")
	must(os.WriteFile(script, []byte(replace.Replace(selfUpdateSwapScript(bin, okMarker, rejMarker, sc.requireReport))), 0o755))
	lock, err := os.Create(filepath.Join(d, "lock"))
	must(err)
	defer lock.Close()
	cmd := exec.Command("sh", script)
	cmd.Env = append(os.Environ(), "PATH="+shims+":/usr/bin:/bin", "SELF_UPDATE_PATH="+shims+":/usr/bin:/bin", "D="+d)
	cmd.ExtraFiles = []*os.File{lock}
	out, runErr := cmd.CombinedOutput()
	got, err := os.ReadFile(bin)
	must(err)
	_, statErr := os.Stat(bin + ".bak")
	if statErr != nil && !os.IsNotExist(statErr) {
		t.Fatal(statErr)
	}
	if _, err := os.Stat(filepath.Join(d, "inherited-lock")); !os.IsNotExist(err) {
		t.Fatalf("init script inherited the swap lock descriptor: stat err = %v", err)
	}
	sleeps, _ := os.ReadFile(filepath.Join(d, "sleeps"))
	service, _ := os.ReadFile(filepath.Join(d, "service"))
	steps, _ := strconv.Atoi(strings.TrimSpace(string(sleeps)))
	t.Logf("sleep calls=%s output:\n%s", sleeps, out)
	return swapResult{
		binary: string(got), backup: statErr == nil, ticks: max(0, steps-2), err: runErr,
		stops: strings.Count(string(service), "stop\n"), starts: strings.Count(string(service), "start\n"),
	}
}

// AGENT-11 (ревью): откат -- только если новый бинарь упал в первые 60 с
// или бэкенд ЯВНО отверг его отчёты (4xx: report-rejected), а успешного
// отчёта так и не было за 5 минут. Недоступный бэкенд, 5xx, сеть -- меток
// нет -- новый бинарь остаётся: иначе авария бэкенда откатывала бы парк.
func TestSelfUpdateSwapScriptRollbackRules(t *testing.T) {
	for _, tc := range []struct {
		name string
		sc   swapScenario
		want bool
	}{
		{"reports fine", swapScenario{requireReport: true, okAtTick: 3}, false},
		{"dies within 60s", swapScenario{requireReport: true, diesAtTick: 4}, true},
		{"backend unreachable: no markers", swapScenario{requireReport: true}, false},
		{"reports rejected, never ok", swapScenario{requireReport: true, rejectedAtTick: 3}, true},
		{"rejected then ok", swapScenario{requireReport: true, rejectedAtTick: 3, okAtTick: 6}, false},
		{"dies after 60s is not the update's crash-on-start", swapScenario{requireReport: true, diesAtTick: 20}, false},
		{"pre-marker target: alive 60s is enough", swapScenario{rejectedAtTick: 3}, false},
		{"pre-marker target dies", swapScenario{diesAtTick: 5}, true},
		{"agent dies while a wrapper still mentions its path", swapScenario{requireReport: true, diesAtTick: 4, wrapperStillRunning: true}, true},
		{"agent dies while previous executable inode is still in use", swapScenario{requireReport: true, diesAtTick: 4, oldProcessStays: true}, true},
		{"agent alive without pidof or pgrep", swapScenario{requireReport: true, okAtTick: 3, wrapperStillRunning: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := runSwapScenario(t, tc.sc).binary == "old"; got != tc.want {
				t.Fatalf("rolled back = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSelfUpdateSwapRemovesBackupAfterConfirmedHealth(t *testing.T) {
	for _, tc := range []struct {
		name        string
		scenario    swapScenario
		wantBackup  bool
		minimumTick int
	}{
		{"successful report still requires sixty seconds of liveness", swapScenario{requireReport: true, okAtTick: 3}, false, 12},
		{"legacy release only needs sixty seconds of liveness", swapScenario{}, false, 12},
		{"backend unreachable leaves old backup", swapScenario{requireReport: true}, true, 60},
		{"late successful report after agent stopped leaves backup", swapScenario{requireReport: true, diesAtTick: 18, okAtTick: 19}, true, 19},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runSwapScenario(t, tc.scenario)
			if got.err != nil || got.binary != "new" || got.backup != tc.wantBackup || got.ticks < tc.minimumTick {
				t.Fatalf("swap = %+v, want new binary, backup=%t, at least %d ticks", got, tc.wantBackup, tc.minimumTick)
			}
		})
	}
}

func TestSelfUpdateSwapHandlesStagingFailures(t *testing.T) {
	for _, tc := range []struct {
		name     string
		scenario swapScenario
		restarts int
	}{
		{"missing artifact leaves the running agent alone", swapScenario{missingArtifact: true}, 0},
		{"failed backup leaves the running agent alone", swapScenario{failBackup: true}, 0},
		{"failed install restarts the previous agent", swapScenario{failInstall: true}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runSwapScenario(t, tc.scenario)
			if got.err == nil || got.binary != "old" || got.starts != tc.restarts || got.stops != tc.restarts || got.ticks != 0 {
				t.Fatalf("swap = %+v, want failed swap retaining previous binary, %d restarts, no health polling", got, tc.restarts)
			}
		})
	}
}
