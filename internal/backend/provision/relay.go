package provision

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/Jkaotlic/wg-monitor/internal/awgmrelay"
)

// RelayFunc runs the relay for a marshalled job and calls onLine for every
// stdout line as it arrives. Returns the script rc (0 == success) and error.
// Injectable so the engine can be tested without a real router.
type RelayFunc func(ctx context.Context, relayPath string, jobJSON []byte, onLine func(string)) (rc int, err error)

// noExitCode is returned as rc whenever the relay process never produced a
// real exit status of its own: ctx was already canceled, script/job-file
// provisioning failed, or Start failed. It reuses exec.ExitError.ExitCode's
// own documented sentinel for "process hasn't exited or was terminated by a
// signal" (-1), so a caller comparing rc against a genuine process exit code
// (always 0-255) can't mistake this for one.
const noExitCode = -1

const maxRelayLineBytes = 512 * 1024

var errRelayLineLimit = fmt.Errorf("relay output line exceeds %d bytes", maxRelayLineBytes)

// DefaultRelay streams python3 relay stdout line-by-line via StdoutPipe+bufio.Scanner.
//
// onLine lets the provisioning engine update the job checklist as soon as
// the relay emits a step marker.
//
// ctx must be a server-owned context.WithTimeout supplied by the caller,
// never a request context: an HTTP request's context dies with the
// response, but the relay run has to outlive it. DefaultRelay never
// constructs a background/never-cancel context of its own — it only ever
// acts on the one it is given. exec.CommandContext kills the child the
// moment ctx is done, so the caller's timeout is what bounds a hung or dark
// router; DefaultRelay also checks ctx up front, before touching the
// filesystem, so an already-expired ctx fails fast with no side effects.
//
// relayPath is an optional wizard-installed override (see
// resolveRelayScript); jobJSON is the already-marshalled job config the
// relay reads from a temp file. Both the resolved script (when
// self-provisioned) and the job file are removed before DefaultRelay
// returns, success or failure alike — the job file in particular may carry
// transient credentials that must not persist (mirrors runAWGMRelayJob's
// existing contract in agent_revive.go).
func DefaultRelay(ctx context.Context, relayPath string, jobJSON []byte, onLine func(string)) (int, error) {
	if err := ctx.Err(); err != nil {
		return noExitCode, err
	}

	scriptPath, cleanupScript, err := resolveRelayScript(relayPath)
	if err != nil {
		return noExitCode, fmt.Errorf("provision awgm relay: %w", err)
	}
	defer cleanupScript()

	jobPath, cleanupJob, err := writeJobFile(jobJSON)
	if err != nil {
		return noExitCode, err
	}
	defer cleanupJob()

	cmd := exec.CommandContext(ctx, "python3", scriptPath, jobPath)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return noExitCode, err
	}
	// Alias stderr onto the exact same *os.File value as stdout so
	// exec.Cmd's internal childStderr wiring reuses stdout's single pipe
	// instead of opening a second one (it special-cases "c.Stderr ==
	// c.Stdout" via a plain pointer-equality check to share one fd — see
	// os/exec's childStderr/interfaceEqual). That gives one merged stream,
	// drained by the single streamLines call below, so onLine is only ever
	// invoked from this one goroutine: a caller's onLine (the engine uses it
	// to mutate a Job under Store.Update) never has to be safe for
	// concurrent invocation from two readers. It also interleaves
	// stdout/stderr bytes in true kernel write() order — the same guarantee
	// shell's "2>&1" gives — rather than racing two independent Go pipes
	// against goroutine scheduling.
	cmd.Stderr = cmd.Stdout

	if err := cmd.Start(); err != nil {
		return noExitCode, err
	}
	// An override can spawn a child that inherits stdout and outlives the
	// relay process. Close our end of the pipe when the caller cancels.
	stopRead := context.AfterFunc(ctx, func() { _ = stdout.Close() })
	defer stopRead()

	// Finish reading the pipe before Wait closes it. If reading stopped
	// early, terminate the relay so it cannot block writing to an unread pipe.
	readErr := streamLines(stdout, onLine)
	if readErr != nil {
		_ = stdout.Close()
		_ = cmd.Process.Kill()
	}

	waitErr := cmd.Wait()
	if err := ctx.Err(); err != nil {
		return exitCode(waitErr), err
	}
	if readErr != nil {
		return exitCode(waitErr), readErr
	}
	return exitCode(waitErr), waitErr
}

// streamLines stops on overlong input without publishing a partial line.
func streamLines(r io.Reader, onLine func(string)) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxRelayLineBytes+2) // Allow the CRLF delimiter.
	for scanner.Scan() {
		if len(scanner.Bytes()) > maxRelayLineBytes {
			return errRelayLineLimit
		}
		onLine(strings.TrimRight(scanner.Text(), "\r"))
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return errRelayLineLimit
		}
		return fmt.Errorf("read relay output: %w", err)
	}
	return nil
}

// exitCode derives a relay run's rc from cmd.Wait's returned error: 0 on
// success, the process's real exit code when it ran and exited non-zero
// (exec.ExitError — e.g. the relay's own convention for a failed step), or
// noExitCode for anything else (an error that is not an ExitError: the
// process was never started, or did not exit normally).
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return noExitCode
}

// resolveRelayScript returns the path to the awgm-relay.py to execute.
//
// Use the relay embedded in this release so upgrading the backend also
// upgrades the relay. An explicit override is used when it exists.
// cleanup removes the temporary embedded script.
func resolveRelayScript(override string) (path string, cleanup func(), err error) {
	if override != "" {
		if _, statErr := os.Stat(override); statErr == nil {
			return override, func() {}, nil
		}
	}
	f, err := os.CreateTemp("", "wg-monitor-awgm-relay-*.py")
	if err != nil {
		return "", func() {}, err
	}
	name := f.Name()
	cleanup = func() { _ = os.Remove(name) }
	if err := f.Chmod(0o700); err != nil {
		_ = f.Close()
		cleanup()
		return "", func() {}, err
	}
	if _, err := f.Write(awgmrelay.Script); err != nil {
		_ = f.Close()
		cleanup()
		return "", func() {}, err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", func() {}, err
	}
	return name, cleanup, nil
}

// writeJobFile writes jobJSON to a 0600 temp file for the relay to read —
// mirrors the temp-file block in backend.runRelayProcess
// (internal/backend/agent_revive.go), ported for the same import-cycle
// reason as resolveRelayScript. cleanup removes the file: the job may carry
// transient credentials (e.g. a revive job's router root password, or an
// enrollment token) that must not outlive this single relay run.
func writeJobFile(jobJSON []byte) (path string, cleanup func(), err error) {
	f, err := os.CreateTemp("", "wg-monitor-relayjob-*.json")
	if err != nil {
		return "", func() {}, err
	}
	name := f.Name()
	cleanup = func() { _ = os.Remove(name) }
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		cleanup()
		return "", func() {}, err
	}
	if _, err := f.Write(jobJSON); err != nil {
		_ = f.Close()
		cleanup()
		return "", func() {}, err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", func() {}, err
	}
	return name, cleanup, nil
}
