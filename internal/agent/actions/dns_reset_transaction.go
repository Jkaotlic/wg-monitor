package actions

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/dnsref"
)

const dnsResetApplyTimeout = 75 * time.Second
const dnsResetRollbackTimeout = 40 * time.Second

// applyDNSResetTransaction verifies the effective profile and the router's own
// DNS answers before saving. Recovery has its own time budget after a timeout.
func applyDNSResetTransaction(ctx context.Context, exec ExecFunc, opts DNSResetOpts, b *strings.Builder,
	rc []byte, before, keep, remove, add []string) (status, rollback string) {
	if opts.SnapshotDir == "" {
		b.WriteString("снимок «до» не записан: каталог не настроен, DNS не изменён\n")
		return "err", ""
	}
	snapshot, err := writeDNSSnapshot(opts.SnapshotDir, string(rc))
	if err != nil {
		fmt.Fprintf(b, "снимок «до» не записан: %v, DNS не изменён\n", err)
		return "err", ""
	}
	fmt.Fprintf(b, "снимок «до»: %s\n\n", snapshot)
	if ctx.Err() != nil {
		fmt.Fprintln(b, "Время операции истекло, DNS не изменён.")
		return "err", ""
	}
	actx, cancel := context.WithTimeout(ctx, dnsResetApplyTimeout)
	defer cancel()
	failed := applyDNSProxyUpstreams(actx, exec, b, "remove existing dns-proxy upstreams", remove, "apply reference upstreams", add)
	want := append(slices.Clone(keep), add...)
	got, readErr := readDNSUpstreams(actx, exec)
	verified := confirmDNSState(b, got, want, readErr)
	if failed == 0 && verified && opts.checkLocalDNS(actx, b) && actx.Err() == nil {
		b.WriteString("\nsave:\n")
		if ndmcStep(actx, exec, b, "system configuration save") {
			return "ok", ""
		}
		// The save reply can be lost after the router applied it. Save the
		// restored state once it is verified to undo a possibly persisted change.
		return "partial", rollbackDNSReset(ctx, exec, opts, b, before, remove, add, true)
	}
	b.WriteString("\nКонфиг не сохранён: применение DNS не подтверждено.\n")
	return "partial", rollbackDNSReset(ctx, exec, opts, b, before, remove, add, false)
}

func rollbackDNSReset(ctx context.Context, exec ExecFunc, opts DNSResetOpts, b *strings.Builder,
	before, remove, add []string, saveRestored bool) string {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dnsResetRollbackTimeout)
	defer cancel()
	b.WriteString("\nВосстановление прежних DNS-настроек:\n")
	live, err := readDNSUpstreams(rctx, exec)
	var removeLive, restore []string
	if err != nil {
		// A failed read cannot prove that a command was not executed. Remove
		// only planned additions and re-apply the original lines for those IDs.
		removeLive = add
		touched := groupDNSLines(append(slices.Clone(remove), add...))
		for _, line := range before {
			if key, _ := dnsProxyRemovalCommand(line); len(touched[key]) != 0 {
				restore = append(restore, line)
			}
		}
	} else {
		originalGroups := groupDNSLines(before)
		liveGroups := groupDNSLines(live)
		planned := groupDNSLines(append(slices.Clone(remove), add...))
		for _, line := range live {
			key, _ := dnsProxyRemovalCommand(line)
			if len(planned[key]) != 0 && !sameDNSLines(originalGroups[key], liveGroups[key]) {
				removeLive = append(removeLive, line)
			}
		}
		for _, line := range before {
			key, _ := dnsProxyRemovalCommand(line)
			if !sameDNSLines(originalGroups[key], liveGroups[key]) && (len(planned[key]) != 0 || len(liveGroups[key]) == 0) {
				restore = append(restore, line)
			}
		}
	}
	applyDNSProxyUpstreams(rctx, exec, b, "Убираем применённые записи", removeLive, "Возвращаем прежние записи", restore)
	got, readErr := readDNSUpstreams(rctx, exec)
	if !confirmDNSState(b, got, before, readErr) {
		b.WriteString("Откат не подтверждён. Проверьте рабочий DNS и снимок на роутере.\n")
		return "unverified"
	}
	if saveRestored && !ndmcStep(rctx, exec, b, "system configuration save") {
		b.WriteString("Рабочая конфигурация восстановлена, сохранение прежней конфигурации не подтверждено.\n")
		return "unverified"
	}
	b.WriteString("Рабочая DNS-конфигурация восстановлена.\n")
	if !opts.checkLocalDNS(rctx, b) {
		return "restored_dns_unverified"
	}
	return "restored"
}

func groupDNSLines(lines []string) map[string][]string {
	groups := make(map[string][]string, len(lines))
	for _, line := range lines {
		if cmd, ok := dnsProxyRemovalCommand(line); ok {
			groups[cmd] = append(groups[cmd], line)
		}
	}
	return groups
}

func readDNSUpstreams(ctx context.Context, exec ExecFunc) ([]string, error) {
	rc, err := exec(ctx, "ndmc", "-c", "show running-config")
	if err != nil {
		return nil, err
	}
	return parseDNSProxyUpstreams(string(rc)), nil
}

func sameDNSLines(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	counts := make(map[string]int, len(want))
	for _, line := range want {
		counts[dnsLineKey(line)]++
	}
	for _, line := range got {
		key := dnsLineKey(line)
		if counts[key] == 0 {
			return false
		}
		counts[key]--
	}
	return true
}

func confirmDNSState(b *strings.Builder, got, want []string, err error) bool {
	b.WriteString("\nподтверждение по факту:\n")
	if err != nil {
		fmt.Fprintf(b, "  ✗ не удалось перечитать DNS-конфигурацию: %v\n", err)
		return false
	}
	if sameDNSLines(got, want) {
		fmt.Fprintf(b, "  ✓ подтверждено: все %d DNS-строк совпали\n", len(want))
		return true
	}
	for _, line := range want {
		if !slices.ContainsFunc(got, func(l string) bool { return dnsLineKey(l) == dnsLineKey(line) }) {
			fmt.Fprintf(b, "  ✗ отсутствует: %s\n", line)
		}
	}
	b.WriteString("  ✗ рабочие DNS-настройки отличаются от плана\n")
	return false
}

func (opts DNSResetOpts) checkLocalDNS(ctx context.Context, b *strings.Builder) bool {
	if opts.Postcheck == nil {
		return true
	}
	passed := true
	for _, domain := range []string{dnsProbeDomain(dnsref.PurposeForeign), dnsProbeDomain(dnsref.PurposeRU)} {
		pctx, cancel := context.WithTimeout(ctx, dnsProbeTimeout)
		err := opts.Postcheck(pctx, domain)
		cancel()
		if err != nil {
			fmt.Fprintf(b, "  ✗ локальный DNS: %s: %v\n", domain, err)
			passed = false
		} else {
			fmt.Fprintf(b, "  ✓ локальный DNS: %s получил ответ\n", domain)
		}
	}
	return passed
}
