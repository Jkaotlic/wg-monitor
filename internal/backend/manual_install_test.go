package backend

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jkaotlic/wg-monitor/internal/installtmpl"
)

var manualInstallSums = map[string]string{
	"wg-monitor-agent-linux-arm64":  strings.Repeat("a1", 32),
	"wg-monitor-agent-linux-mipsle": strings.Repeat("b2", 32),
}

func writeLocalScriptFixture(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0700); err != nil {
		t.Fatal(err)
	}
}

func runLocalConfigScript(t *testing.T, script, opt, bin string, failChmod bool) ([]byte, error) {
	t.Helper()
	chmod, err := exec.LookPath("chmod")
	if err != nil {
		t.Fatal(err)
	}
	writeLocalScriptFixture(t, filepath.Join(bin, "chmod"), `#!/bin/sh
case "$1:$2" in
  600:"$TEST_OPT"/etc/wg-monitor/config.yaml*|0600:"$TEST_OPT"/etc/wg-monitor/config.yaml*)
    [ "$FAIL_CHMOD" = false ] || exit 78
    [ ! -s "$2" ] || exit 79
    ;;
esac
exec `+shellSingleQuote(chmod)+` "$@"
`)
	script = strings.ReplaceAll(script, "/opt", opt)
	script = strings.ReplaceAll(script, "  path: "+opt+"/var/wg-monitor/state.json", "  path: /opt/var/wg-monitor/state.json")
	cmd := exec.Command("sh", "-c", "umask 022\n"+script)
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TEST_OPT="+opt, fmt.Sprintf("FAIL_CHMOD=%t", failChmod))
	return cmd.CombinedOutput()
}

func TestManualInstallPublishesPrivateConfigBeforeService(t *testing.T) {
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("sha256sum unavailable")
	}
	for _, failChmod := range []bool{false, true} {
		t.Run(fmt.Sprintf("chmod_fail_%t", failChmod), func(t *testing.T) {
			opt := filepath.Join(t.TempDir(), "opt")
			if err := os.Mkdir(opt, 0700); err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			writeLocalScriptFixture(t, filepath.Join(bin, "uname"), "#!/bin/sh\necho arm64\n")
			writeLocalScriptFixture(t, filepath.Join(bin, "curl"), "#!/bin/sh\nprintf mock-binary > \"$4\"\n")
			sums := map[string]string{
				"wg-monitor-agent-linux-arm64":  fmt.Sprintf("%x", sha256.Sum256([]byte("mock-binary"))),
				"wg-monitor-agent-linux-mipsle": manualInstallSums["wg-monitor-agent-linux-mipsle"],
			}
			script := buildManualInstallCommand("https://backend.example.test", "router", "test-fixture", "v0.36.0", sums)
			script = strings.Replace(script, installtmpl.InitScript(), "#!/bin/sh\ntouch \"$TEST_OPT/service-started\"", 1)
			out, err := runLocalConfigScript(t, script, opt, bin, failChmod)
			config := filepath.Join(opt, "etc", "wg-monitor", "config.yaml")
			if failChmod {
				if err == nil {
					t.Fatalf("install continued after failing to secure the config: %s", out)
				}
				for _, path := range []string{config, filepath.Join(opt, "service-started")} {
					if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
						t.Fatalf("unexpected artifact after chmod failure: %s (%v)", path, statErr)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("install failed: %v\n%s", err, out)
			}
			info, err := os.Stat(config)
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("config metadata: %v %v", info, err)
			}
			if _, err := os.Stat(filepath.Join(opt, "service-started")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestBuildManualInstallCommand(t *testing.T) {
	script := buildManualInstallCommand("https://backend.example.com/", "router-new", "tok-0123abcd", "v0.36.0", manualInstallSums)
	for _, want := range []string{
		"NICKNAME='router-new'",
		"BASE='https://backend.example.com/v1/releases/download/v0.36.0'",
		`  url: "https://backend.example.com"`,
		`  token: "tok-0123abcd"`,
		`  nickname: "router-new"`,
		"external_reach:\n  enabled: true\n  bind_to_default: true\n  fail_threshold: 2",
		`ASSET="wg-monitor-agent-linux-$ARCH"`,
		// Суммы -- константы, проверенные сервером по подписи, по архитектурам.
		"arm64) WANT='" + manualInstallSums["wg-monitor-agent-linux-arm64"] + "' ;;",
		"mipsle) WANT='" + manualInstallSums["wg-monitor-agent-linux-mipsle"] + "' ;;",
		"sha256sum",
		`PATH="/opt/sbin:/opt/bin:`,
		"install_https_downloader",
		"<<'WG_MONITOR_AGENT_CONFIG'",
		installtmpl.InitScript(),
		`"$INIT" restart || "$INIT" start`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("в команде нет %q", want)
		}
	}
	// checksums.txt на роутере не скачивается: зеркало /v1/releases/download
	// подпись не проверяет, и сверка с файлом тем же путём ничего не защищает.
	if strings.Contains(script, "checksums.txt") {
		t.Error("команда качает checksums.txt -- суммы должны быть вписаны сервером")
	}
	// Поверх чужого агента не ставим: у него свой токен и своё имя.
	if !strings.Contains(script, `if [ -e "$CONFIG" ] || [ -L "$CONFIG" ]; then`) {
		t.Error("нет отказа при уже установленном агенте")
	}
	if sh, err := exec.LookPath("sh"); err == nil {
		cmd := exec.Command(sh, "-n")
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("sh -n: %v\n%s\n---\n%s", err, out, script)
		}
	}
}

func TestBuildManualInstallCommandEmptyWithoutSafeInputs(t *testing.T) {
	onlyArm := map[string]string{"wg-monitor-agent-linux-arm64": manualInstallSums["wg-monitor-agent-linux-arm64"]}
	notHex := map[string]string{
		"wg-monitor-agent-linux-arm64":  "x'; reboot; '",
		"wg-monitor-agent-linux-mipsle": manualInstallSums["wg-monitor-agent-linux-mipsle"],
	}
	for name, got := range map[string]string{
		"бэкенд без тега":      buildManualInstallCommand("https://backend.example.com", "router-new", "tok", "dev", manualInstallSums),
		"без адреса":           buildManualInstallCommand(" ", "router-new", "tok", "v0.36.0", manualInstallSums),
		"адрес не https":       buildManualInstallCommand("http://backend.example.com", "router-new", "tok", "v0.36.0", manualInstallSums),
		"сумм нет":             buildManualInstallCommand("https://backend.example.com", "router-new", "tok", "v0.36.0", nil),
		"одной суммы нет":      buildManualInstallCommand("https://backend.example.com", "router-new", "tok", "v0.36.0", onlyArm),
		"сумма не шестнадцать": buildManualInstallCommand("https://backend.example.com", "router-new", "tok", "v0.36.0", notHex),
	} {
		if got != "" {
			t.Errorf("%s: ждали пусто, получили %d байт", name, len(got))
		}
	}
}
