package provision

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// --- (a) streamLines --------------------------------------------------------
//
// streamLines is the one piece of DefaultRelay's streaming loop that can be
// unit-tested without exec (no python3 dependency, portable to Windows CI
// where python3 isn't guaranteed) — see relay.go's doc comment.

func TestStreamLines(t *testing.T) {
	var got []string
	streamLines(strings.NewReader("line1\nline2\n"), func(s string) { got = append(got, s) })
	if len(got) != 2 || got[0] != "line1" || got[1] != "line2" {
		t.Fatalf("got %v", got)
	}
}

func TestStreamLines_HandlesLongLinesOver64KiB(t *testing.T) {
	huge := strings.Repeat("A", 100*1024)
	input := huge + "\n__WG_STEP__ arch_detected arm64\n"
	var got []string
	streamLines(strings.NewReader(input), func(s string) { got = append(got, s) })
	if len(got) != 2 {
		t.Fatalf("got %d lines, want 2", len(got))
	}
	if got[1] != "__WG_STEP__ arch_detected arm64" {
		t.Fatalf("second line = %q, want step marker", got[1])
	}
}

func TestStreamLinesStopsBeforeReadingPastLineLimit(t *testing.T) {
	reader := strings.NewReader(strings.Repeat("a", 513*1024) + "\nnext\n")
	called := 0
	if err := streamLines(reader, func(string) { called++ }); !errors.Is(err, errRelayLineLimit) {
		t.Fatalf("overlong line: %v", err)
	}
	if called != 0 || reader.Len() == 0 {
		t.Fatalf("oversized line was read to the end or published: %d bytes left, %d calls", reader.Len(), called)
	}
}

func TestStreamLinesAcceptsExactLimitWithCRLF(t *testing.T) {
	line := strings.Repeat("a", 512*1024)
	var got []string
	if err := streamLines(strings.NewReader(line+"\r\nnext\n"), func(s string) { got = append(got, s) }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != line || got[1] != "next" {
		t.Fatalf("output at the line limit: %d lines", len(got))
	}
}

// bufio.Scanner's default ScanLines split strips a trailing '\r', so a
// CRLF-emitting script (e.g. one that ends up running through a Windows
// python3, or a router shell that echoes CRLF) behaves identically to an
// LF-only one.
func TestStreamLines_StripsTrailingCR(t *testing.T) {
	var got []string
	streamLines(strings.NewReader("a\r\nb\n"), func(s string) { got = append(got, s) })
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("got %v", got)
	}
}

// A final line with no trailing newline must still reach onLine — relay
// output isn't guaranteed to end with a newline before the process exits.
func TestStreamLines_NoTrailingNewlineStillDeliversLastLine(t *testing.T) {
	var got []string
	streamLines(strings.NewReader("only-line"), func(s string) { got = append(got, s) })
	if len(got) != 1 || got[0] != "only-line" {
		t.Fatalf("got %v", got)
	}
}

func TestStreamLines_EmptyReaderCallsOnLineZeroTimes(t *testing.T) {
	called := 0
	streamLines(strings.NewReader(""), func(string) { called++ })
	if called != 0 {
		t.Fatalf("onLine called %d times for an empty reader, want 0", called)
	}
}

func TestDefaultRelayRejectsOverlongOutput(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not found")
	}
	script := filepath.Join(t.TempDir(), "relay-fixture.py")
	if err := os.WriteFile(script, []byte("print('fixture' * (76 * 1024))\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	called := 0
	_, err := DefaultRelay(ctx, script, []byte(`{}`), func(string) { called++ })
	if !errors.Is(err, errRelayLineLimit) || called != 0 {
		t.Fatalf("overlong subprocess output: %v, %d lines published", err, called)
	}
}

func TestDefaultRelayCancellationClosesInheritedOutput(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not found")
	}
	script := filepath.Join(t.TempDir(), "relay-fixture.py")
	const body = `import os, subprocess, sys, time
child = '''import os, sys, time
deadline = time.monotonic() + 6
while os.path.exists(sys.argv[1]) and time.monotonic() < deadline:
    time.sleep(0.01)
'''
subprocess.Popen([sys.executable, '-c', child, sys.argv[0]])
print('ready', flush=True)
time.sleep(6)
`
	if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := DefaultRelay(ctx, script, []byte(`{}`), func(string) { cancel() })
		result <- err
	}()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled relay: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled relay waited for inherited stdout to close")
	}
}

// --- (b) exitCode ------------------------------------------------------------

func TestExitCode_NilErrIsZero(t *testing.T) {
	if got := exitCode(nil); got != 0 {
		t.Fatalf("exitCode(nil) = %d, want 0", got)
	}
}

// A non-ExitError (the process never produced its own exit status: e.g. it
// never started) has no real rc to report — noExitCode, not a fabricated 0
// or 1, so a caller can't mistake it for a genuine process exit code.
func TestExitCode_NonExitErrorIsNoExitCode(t *testing.T) {
	if got := exitCode(errors.New("boom")); got != noExitCode {
		t.Fatalf("exitCode(generic error) = %d, want %d", got, noExitCode)
	}
}

// --- (c) resolveRelayScript --------------------------------------------------
//
// Ported from backend.resolveRelayScript (internal/backend/agent_revive.go)
// for the import-cycle reason documented in relay.go; these two cases mirror
// agent_revive_test.go's TestResolveRelayScriptSelfProvisionsEmbedded /
// TestResolveRelayScriptUsesInstalledOverride byte-for-byte in intent, just
// against this package's own copy.

func TestResolveRelayScriptSelfProvisionsEmbedded(t *testing.T) {
	path, cleanup, err := resolveRelayScript(filepath.Join(t.TempDir(), "absent.py"))
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("temp relay not readable: %v", err)
	}
	if !strings.HasPrefix(string(b), "#!/usr/bin/env python3") {
		t.Fatalf("temp file is not the embedded relay: %.40q", string(b))
	}
	cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("cleanup should remove the temp relay, stat err=%v", err)
	}
}

func TestResolveRelayScriptUsesInstalledOverride(t *testing.T) {
	override := filepath.Join(t.TempDir(), "awgm-relay.py")
	if err := os.WriteFile(override, []byte("# installed copy\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	path, cleanup, err := resolveRelayScript(override)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if path != override {
		t.Fatalf("should use the installed override, got %q", path)
	}
}

// --- (d) writeJobFile ---------------------------------------------------------

func TestWriteJobFile_WritesContentAndCleansUp(t *testing.T) {
	path, cleanup, err := writeJobFile([]byte(`{"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"a":1}` {
		t.Fatalf("job file content = %q, want %q", b, `{"a":1}`)
	}
	cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("cleanup should remove the job file, stat err=%v", err)
	}
}

// --- (e) DefaultRelay ----------------------------------------------------------
//
// DefaultRelay itself is not exercised end-to-end against a real python3
// process here: python3 is not guaranteed present (this dev box's "python3"
// is a Windows App-Execution-Alias stub that isn't real Python), and even
// where it is, running the actual embedded relay would attempt real network
// I/O — neither is a deterministic, portable unit test. The ctx-cancellation
// contract below IS fully portable: DefaultRelay checks ctx.Err() before
// touching the filesystem or exec at all, so this exercises real production
// code with no dependency on python3/PATH/OS.

func TestDefaultRelay_HonorsAlreadyCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var got []string
	rc, err := DefaultRelay(ctx, "", []byte(`{}`), func(s string) { got = append(got, s) })

	if err == nil {
		t.Fatal("want a non-nil error for an already-canceled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if rc != noExitCode {
		t.Fatalf("rc = %d, want %d", rc, noExitCode)
	}
	if len(got) != 0 {
		t.Fatalf("onLine should never be called: %v", got)
	}
}
