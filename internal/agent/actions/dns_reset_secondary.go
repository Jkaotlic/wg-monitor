package actions

import (
	"context"
	"fmt"
	"net"
	"strings"

	"github.com/Jkaotlic/wg-monitor/internal/agent/dnsref"
	"github.com/Jkaotlic/wg-monitor/internal/agent/hrdns"
	"github.com/Jkaotlic/wg-monitor/internal/agent/keenetic"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// DNSOverrideActiveCode marks dns_reset refusals when Keenetic `opkg dns-override`
// delegates DNS to HydraRoute DNS or another Entware resolver.
const DNSOverrideActiveCode = "dns_override_active"

func (opts DNSResetOpts) hrdnsPresent() bool {
	if opts.HRDNSInstalled != nil {
		return opts.HRDNSInstalled()
	}
	st := hrdns.NewDefault().Status()
	return st.Installed || st.Running
}

func dnsOverrideBlockedOutput(hrdnsInstalled bool) string {
	if hrdnsInstalled {
		return DNSOverrideActiveCode + ": на роутере активен HydraRoute DNS (opkg dns-override) — встроенный dns-proxy отключён. Настраивайте и распределяйте DNS в HRweb."
	}
	return DNSOverrideActiveCode + ": на роутере включён opkg dns-override (сторонний DNS в Entware) — встроенный dns-proxy роутера отключён. Настраивайте DNS в активной службе Entware."
}

func fircDNSBlockedOutput() string {
	return DNSOverrideActiveCode + ": на роутере активен AWGM Route (fircd) — DNS клиентов перехватывается в fircd (FIRC_DNSOR). Настраивайте DNS и группы в разделе AWGM Route."
}

// This fixed mode adds redundancy without replacing the operator's DNS policy.
// There is deliberately no caller-controlled upstream or shell command.
const dnsSecondaryLine = dnsref.SecondaryDoTLine

func dnsSecondaryKey(line string) string {
	f := strings.Fields(line)
	if len(f) >= 3 && f[0] == "tls" {
		if host, port, err := net.SplitHostPort(f[2]); err == nil && port == "853" {
			f[2] = host
		}
	}
	return strings.Join(f, " ")
}

func dnsAddSecondary(ctx context.Context, exec ExecFunc, opts DNSResetOpts) (string, string, wire.DNSResetResult) {
	var res wire.DNSResetResult
	rc, err := exec(ctx, "ndmc", "-c", "show running-config")
	if err != nil {
		return "err", "cannot read running-config; DNS unchanged", res
	}
	if keenetic.HasOpkgDNSOverride(string(rc)) {
		return "err", dnsOverrideBlockedOutput(opts.hrdnsPresent()), res
	}
	if !opts.AllowWithFirc && opts.FircActive != nil && opts.FircActive(ctx) {
		return "err", fircDNSBlockedOutput(), res
	}
	existing := parseDNSProxyUpstreams(string(rc))
	plain := parsePlainNameServers(string(rc))
	bound := opts.Mode == wire.DNSAddSecondaryPlan
	tlsCount := 0
	alreadyConfigured := false
	for _, line := range existing {
		if dnsSecondaryKey(line) == dnsSecondaryLine {
			alreadyConfigured = true
			continue
		}
		if strings.HasPrefix(line, "tls upstream ") {
			tlsCount++
		}
		if dnsServerID(line) == dnsServerID(dnsSecondaryLine) {
			return "err", "1.0.0.1 already has different DNS settings; nothing changed", res
		}
	}
	if opts.DryRun && alreadyConfigured && !bound {
		return "ok", "Preview only; secondary DNS already configured; nothing changed", res
	}
	if !alreadyConfigured && tlsCount >= dnsref.KeeneticDoTLimit {
		return "err", "DoT upstream limit reached; nothing changed", res
	}
	if opts.Probe == nil {
		return "err", "secondary DNS probe unavailable; nothing changed", res
	}
	pctx, cancel := context.WithTimeout(ctx, dnsProbeTimeout)
	defer cancel()
	err = probeDNSLine(pctx, opts.Probe, dnsSecondaryLine, dnsProbeDomain(dnsref.PurposeForeign))
	probe := wire.DNSProbe{Server: dnsServerID(dnsSecondaryLine), Purpose: string(dnsref.PurposeForeign), OK: err == nil}
	if err != nil {
		probe.Error = truncateProbeError(err.Error())
	}
	res.Probes = []wire.DNSProbe{probe}
	if err != nil {
		return "err", "secondary DNS probe failed; nothing changed: " + probe.Error, res
	}
	var add []string
	if !alreadyConfigured {
		add = []string{dnsSecondaryLine}
	}
	if bound {
		if opts.DryRun {
			res.Plan = newDNSPlan(opts, existing, plain, nil, existing, add, nil, nil)
		} else if !dnsPlanMatches(opts, existing, plain, nil, existing, add) {
			return "err", dnsPlanExpired, res
		}
	}
	if opts.DryRun {
		if alreadyConfigured {
			return "ok", "Preview only; secondary DNS already configured; nothing changed", res
		}
		return "ok", "Preview only; existing DNS unchanged. Add: dns-proxy " + dnsSecondaryLine, res
	}
	if bound {
		if alreadyConfigured {
			return "ok", "Резервный DNS уже настроен и отвечает. Настройки сохранены без изменений.", res
		}
		var b strings.Builder
		b.WriteString("Добавление резервного DNS с сохранением действующих серверов.\n")
		status, rollback := applyDNSResetTransaction(ctx, exec, opts, &b, rc, existing, existing, nil, add)
		res.Rollback = rollback
		return status, b.String(), res
	}
	if opts.SnapshotDir == "" {
		return "err", "snapshot directory unavailable; nothing changed", res
	}
	snapshot, err := writeDNSSnapshot(opts.SnapshotDir, string(rc))
	if err != nil {
		return "err", fmt.Sprintf("snapshot failed; nothing changed: %v", err), res
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Add secondary DNS; preserve existing upstreams\nsnapshot: %s\n", snapshot)
	if !alreadyConfigured && !ndmcStep(ctx, exec, &b, "dns-proxy "+dnsSecondaryLine) {
		return "partial", b.String() + "DNS add failed; configuration not saved", res
	}
	after, err := exec(ctx, "ndmc", "-c", "show running-config")
	if err != nil {
		return "partial", b.String() + "cannot confirm running-config; configuration not saved", res
	}
	present := map[string]bool{}
	for _, line := range parseDNSProxyUpstreams(string(after)) {
		present[dnsSecondaryKey(line)] = true
	}
	for _, line := range append(existing, dnsSecondaryLine) {
		if !present[dnsSecondaryKey(line)] {
			return "partial", b.String() + "DNS preservation/addition not confirmed; configuration not saved", res
		}
	}
	b.WriteString("All previous upstreams and secondary DNS confirmed\n")
	if !ndmcStep(ctx, exec, &b, "system configuration save") {
		return "partial", b.String() + "configuration save failed", res
	}
	return "ok", b.String(), res
}
