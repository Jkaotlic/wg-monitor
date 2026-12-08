package actions

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/dnsref"
	"github.com/Jkaotlic/wg-monitor/internal/agent/redact"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

const dnsPlanLifetime = 4 * time.Minute
const dnsPlanExpired = "План DNS истёк или условия изменились. Запросите новый предпросмотр. DNS не изменён."

func dnsPlanID(now time.Time, deadline int64, mode string, current, plain, remove, keep, add []string) string {
	// Hash the actual DNS config and the exact selected operations. The token
	// carries the expiry and no DNS secrets. A new probe result that changes
	// the selected operations invalidates an accepted preview.
	lines := []any{dnsref.ProfileVersion, mode, current, plain, remove, keep, add}
	encoded, _ := json.Marshal(lines)
	if deadline == 0 {
		deadline = now.Add(dnsPlanLifetime).Unix()
	}
	return fmt.Sprintf("%d-%x", deadline, sha256.Sum256(encoded))
}

func dnsPlanMatches(opts DNSResetOpts, current, plain, remove, keep, add []string) bool {
	stamp, _, _ := strings.Cut(opts.PlanID, "-")
	deadline, err := strconv.ParseInt(stamp, 10, 64)
	now := opts.now()
	if err != nil || deadline <= now.Unix() || deadline > now.Add(dnsPlanLifetime).Unix() {
		return false
	}
	return opts.PlanID == dnsPlanID(now, deadline, opts.Mode, current, plain, remove, keep, add)
}

func newDNSPlan(opts DNSResetOpts, current, plain, remove, keep, add, unavailable, capacity []string) *wire.DNSPlan {
	plan := &wire.DNSPlan{
		ID:   dnsPlanID(opts.now(), 0, opts.Mode, current, plain, remove, keep, add),
		Mode: opts.Mode, Profile: dnsref.ProfileVersion, ValidFor: int(dnsPlanLifetime.Seconds()),
		Keep: slices.Clone(keep), Remove: slices.Clone(remove), Add: slices.Clone(add),
		Commands: dnsPlanCommands(remove, add),
	}
	for _, line := range unavailable {
		plan.Skipped = append(plan.Skipped, wire.DNSPlanSkipped{Line: line, Reason: "unreachable"})
	}
	for _, line := range capacity {
		plan.Skipped = append(plan.Skipped, wire.DNSPlanSkipped{Line: line, Reason: "dot_limit"})
	}
	return plan
}

func dnsPlanCommands(remove, add []string) string {
	var commands []string
	for _, line := range remove {
		cmd, ok := dnsProxyRemovalCommand(line)
		if !ok || redact.DoHText(cmd) != cmd {
			return ""
		}
		if !slices.Contains(commands, cmd) {
			commands = append(commands, cmd)
		}
	}
	for _, line := range add {
		commands = append(commands, "dns-proxy "+line)
	}
	for i, cmd := range commands {
		commands[i] = "ndmc -c '" + strings.ReplaceAll(cmd, "'", "'\\''") + "'"
	}
	return strings.Join(commands, "\n")
}
