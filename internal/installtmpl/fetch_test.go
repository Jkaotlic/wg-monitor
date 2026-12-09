package installtmpl

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func setupIsolatedFetchEnv(t *testing.T) (root, optBin, sysBin string) {
	t.Helper()
	root = t.TempDir()
	optBin = filepath.Join(root, "opt", "bin")
	optSbin := filepath.Join(root, "opt", "sbin")
	sysBin = filepath.Join(root, "sysbin")
	for _, dir := range []string{optBin, optSbin, sysBin} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"rm", "cat", "printf", "echo"} {
		if p, err := exec.LookPath(tool); err == nil {
			_ = os.Symlink(p, filepath.Join(sysBin, tool))
		}
	}
	return root, optBin, sysBin
}

func writeExecStub(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
}

func runFetchScript(t *testing.T, root, sysBin, url, dst string) ([]byte, int) {
	t.Helper()
	pathExport := strings.ReplaceAll(EntwarePathExport, "/opt", filepath.Join(root, "opt"))
	script := "#!/bin/sh\nset -eu\n" + pathExport + "\n" + FetchScript + "\nfetch " + url + " " + dst + "\n"
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Env = []string{
		"PATH=" + sysBin,
		"TEST_OPT_BIN=" + filepath.Join(root, "opt", "bin"),
	}
	out, err := cmd.CombinedOutput()
	if err == nil {
		return out, 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return out, exitErr.ExitCode()
	}
	t.Fatalf("unexpected exec error: %v\n%s", err, out)
	return nil, -1
}

func TestFetchScriptSyntax(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh unavailable")
	}
	cmd := exec.Command(sh, "-n")
	cmd.Stdin = strings.NewReader("#!/bin/sh\nset -eu\n" + EntwarePathExport + "\n" + FetchScript + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sh -n failed: %v\n%s", err, out)
	}
	if strings.ContainsRune(EntwarePathExport+FetchScript, '\r') {
		t.Fatal("fetch helper contains carriage return")
	}
}

func TestFetchPrefersEntwareCurlOverBusyBoxWget(t *testing.T) {
	root, optBin, sysBin := setupIsolatedFetchEnv(t)
	writeExecStub(t, filepath.Join(sysBin, "wget"), "#!/bin/sh\necho 'wget: not an http or ftp url: '\"$2\" >&2\nexit 1\n")
	writeExecStub(t, filepath.Join(optBin, "curl"), "#!/bin/sh\nprintf 'from-entware-curl' > \"$4\"\n")

	dst := filepath.Join(root, "out.bin")
	out, rc := runFetchScript(t, root, sysBin, "https://example.test/agent", dst)
	if rc != 0 {
		t.Fatalf("rc=%d, want 0\n%s", rc, out)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "from-entware-curl" {
		t.Fatalf("dst=%q err=%v", got, err)
	}
}

func TestFetchPrefersWgetSSLOverBusyBoxWget(t *testing.T) {
	root, optBin, sysBin := setupIsolatedFetchEnv(t)
	writeExecStub(t, filepath.Join(sysBin, "wget"), "#!/bin/sh\necho 'wget: not an http or ftp url: '\"$2\" >&2\nexit 1\n")
	writeExecStub(t, filepath.Join(optBin, "wget-ssl"), "#!/bin/sh\nprintf 'from-wget-ssl' > \"$4\"\n")

	dst := filepath.Join(root, "out.bin")
	out, rc := runFetchScript(t, root, sysBin, "https://example.test/agent", dst)
	if rc != 0 {
		t.Fatalf("rc=%d, want 0\n%s", rc, out)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "from-wget-ssl" {
		t.Fatalf("dst=%q err=%v", got, err)
	}
}

func TestFetchBusyBoxWgetFallsBackToOpkgCurlEvenWhenUpdateFails(t *testing.T) {
	root, optBin, sysBin := setupIsolatedFetchEnv(t)
	writeExecStub(t, filepath.Join(sysBin, "wget"), "#!/bin/sh\nprintf 'partial' > \"$4\"\necho \"wget: not an http or ftp url: $2\" >&2\nexit 1\n")
	writeExecStub(t, filepath.Join(optBin, "opkg"), `#!/bin/sh
case "$1:$2" in
  update:*) exit 1 ;;
  install:curl)
    printf '#!/bin/sh\nprintf "installed-curl" > "$4"\n' > "$TEST_OPT_BIN/curl"
    chmod 700 "$TEST_OPT_BIN/curl"
    exit 0
    ;;
  *) exit 1 ;;
esac
`)
	if chmodPath, err := exec.LookPath("chmod"); err == nil {
		_ = os.Symlink(chmodPath, filepath.Join(sysBin, "chmod"))
	}

	dst := filepath.Join(root, "out.bin")
	out, rc := runFetchScript(t, root, sysBin, "https://example.test/agent", dst)
	if rc != 0 {
		t.Fatalf("rc=%d, want 0\n%s", rc, out)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "installed-curl" {
		t.Fatalf("dst=%q err=%v", got, err)
	}
	if !strings.Contains(string(out), "Installing HTTPS downloader via opkg...") {
		t.Fatalf("expected opkg install message in output: %s", out)
	}
}

func TestFetchBusyBoxWgetFallsBackToOpkgWgetSSLWhenCurlPackageFails(t *testing.T) {
	root, optBin, sysBin := setupIsolatedFetchEnv(t)
	writeExecStub(t, filepath.Join(sysBin, "wget"), "#!/bin/sh\necho \"wget: not an http or ftp url: $2\" >&2\nexit 1\n")
	writeExecStub(t, filepath.Join(optBin, "opkg"), `#!/bin/sh
case "$1:$2" in
  update:*) exit 0 ;;
  install:curl) exit 1 ;;
  install:wget-ssl)
    printf '#!/bin/sh\nprintf "installed-wget-ssl" > "$4"\n' > "$TEST_OPT_BIN/wget-ssl"
    chmod 700 "$TEST_OPT_BIN/wget-ssl"
    exit 0
    ;;
  *) exit 1 ;;
esac
`)
	if chmodPath, err := exec.LookPath("chmod"); err == nil {
		_ = os.Symlink(chmodPath, filepath.Join(sysBin, "chmod"))
	}

	dst := filepath.Join(root, "out.bin")
	out, rc := runFetchScript(t, root, sysBin, "https://example.test/agent", dst)
	if rc != 0 {
		t.Fatalf("rc=%d, want 0\n%s", rc, out)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "installed-wget-ssl" {
		t.Fatalf("dst=%q err=%v", got, err)
	}
}

func TestFetchBusyBoxWgetWithoutOpkgExits12WithMessage(t *testing.T) {
	root, _, sysBin := setupIsolatedFetchEnv(t)
	writeExecStub(t, filepath.Join(sysBin, "wget"), "#!/bin/sh\necho \"wget: not an http or ftp url: $2\" >&2\nexit 1\n")

	dst := filepath.Join(root, "out.bin")
	out, rc := runFetchScript(t, root, sysBin, "https://example.test/agent", dst)
	if rc != 12 {
		t.Fatalf("rc=%d, want 12\n%s", rc, out)
	}
	for _, want := range []string{"not an http or ftp url", "HTTPS downloader (curl/wget-ssl) unavailable"} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

func TestFetchNonHTTPSCapabilityErrorDoesNotInvokeOpkgAndPreservesRC(t *testing.T) {
	root, optBin, sysBin := setupIsolatedFetchEnv(t)
	opkgMarker := filepath.Join(root, "opkg-called")
	writeExecStub(t, filepath.Join(sysBin, "wget"), "#!/bin/sh\necho 'wget: server returned error: HTTP/1.1 404 Not Found' >&2\nexit 8\n")
	writeExecStub(t, filepath.Join(optBin, "opkg"), "#!/bin/sh\necho called > "+opkgMarker+"\nexit 0\n")

	dst := filepath.Join(root, "out.bin")
	out, rc := runFetchScript(t, root, sysBin, "https://example.test/agent", dst)
	if rc != 8 {
		t.Fatalf("rc=%d, want 8\n%s", rc, out)
	}
	if _, err := os.Stat(opkgMarker); !os.IsNotExist(err) {
		t.Fatalf("opkg must not be called on HTTP 404")
	}
	if !strings.Contains(string(out), "404 Not Found") {
		t.Fatalf("expected wget error preserved in stderr: %s", out)
	}
}
