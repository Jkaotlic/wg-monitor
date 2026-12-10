package checks

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

const (
	defaultEntwareSpaceInterval = 5 * time.Minute
	entwareCriticalFreeKB       = 10 * 1024 // < 10 MiB
	entwareCriticalFreePct      = 5
	entwareLowFreePct           = 10
)

// EntwareSpaceCheck monitors free disk space on Entware (/opt) with a cached
// polling interval so frequent ticks do not spawn redundant df processes.
type EntwareSpaceCheck struct {
	Exec        func(ctx context.Context, name string, args ...string) ([]byte, error)
	MinInterval time.Duration
	Now         func() time.Time

	mu        sync.Mutex
	hasLast   bool
	lastAt    time.Time
	lastCheck wire.Check
}

func (e *EntwareSpaceCheck) Name() string { return "entware_space" }

// Invalidate drops the cached space measurement so the next report probes /opt immediately.
func (e *EntwareSpaceCheck) Invalidate() {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.hasLast = false
	e.lastAt = time.Time{}
	e.mu.Unlock()
}

func (e *EntwareSpaceCheck) Run(ctx context.Context, _ Deps) wire.Check {
	nowFn := e.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
	minInt := e.MinInterval
	if minInt <= 0 {
		minInt = defaultEntwareSpaceInterval
	}

	e.mu.Lock()
	if e.hasLast && now.Sub(e.lastAt) < minInt {
		cached := e.lastCheck
		e.mu.Unlock()
		return cached
	}
	e.mu.Unlock()

	execFn := e.Exec
	if execFn == nil {
		execFn = func(c context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(c, name, args...).CombinedOutput()
		}
	}

	out, err := execFn(ctx, "df", "-k", "/opt")
	if err != nil {
		return Unverified("entware_space", now, "df /opt unavailable", map[string]any{
			"unavailable": true,
			"error":       err.Error(),
		})
	}
	freeKB, totalKB, err := parseDfOptKB(out)
	if err != nil {
		return Unverified("entware_space", now, "df /opt unavailable", map[string]any{
			"unavailable": true,
			"error":       err.Error(),
		})
	}

	freePct := int64(0)
	if totalKB > 0 {
		freePct = (freeKB * 100) / totalKB
	}
	low := totalKB > 0 && freePct < entwareLowFreePct
	details := map[string]any{
		"free_kb":  freeKB,
		"total_kb": totalKB,
		"free_pct": freePct,
		"low":      low,
	}

	var chk wire.Check
	if freeKB < entwareCriticalFreeKB || (totalKB > 0 && freePct < entwareCriticalFreePct) {
		msg := fmt.Sprintf("на /opt осталось %d КБ (%d%%) из %d КБ", freeKB, freePct, totalKB)
		chk = Fail("entware_space", now, msg, details)
	} else {
		chk = OK("entware_space", now, details)
	}
	e.store(now, chk)
	return chk
}

func (e *EntwareSpaceCheck) store(at time.Time, chk wire.Check) {
	e.mu.Lock()
	e.hasLast = true
	e.lastAt = at
	e.lastCheck = chk
	e.mu.Unlock()
}

func parseDfOptKB(out []byte) (freeKB, totalKB int64, err error) {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 2 {
		return 0, 0, fmt.Errorf("unexpected df output")
	}
	fields := strings.Fields(lines[1])
	// Handle Busybox wrapping when filesystem name takes a full line.
	if len(fields) == 1 && len(lines) >= 3 {
		fields = append(fields, strings.Fields(lines[2])...)
	}
	if len(fields) < 4 {
		return 0, 0, fmt.Errorf("unexpected df fields")
	}
	totalKB, err = strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return 0, 0, err
	}
	freeKB, err = strconv.ParseInt(fields[3], 10, 64)
	if err != nil {
		return 0, 0, err
	}
	return freeKB, totalKB, nil
}
