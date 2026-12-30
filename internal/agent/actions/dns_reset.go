package actions

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/dnsref"
	"github.com/Jkaotlic/wg-monitor/internal/agent/keenetic"
	"github.com/Jkaotlic/wg-monitor/internal/agent/redact"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// dnsReferenceUpstreams -- набор, который ставит DNSReset. Каждая строка
// подставляется после "dns-proxy": агент выполняет
// `ndmc -c "dns-proxy <строка>"`.
//
// Своей таблицы здесь больше нет. Она была -- и разошлась со сторожем: тут
// лежали три ру-зоны и Google, там семь зон и без Google. Значит «починить
// DNS» кнопкой и «сторожить DNS» ставили на роутер разное, а человек считал,
// что это одно и то же. Теперь обе формы выводятся из dnsref.
var dnsReferenceUpstreams = dnsref.ReferenceDoTLines()

// DNSReset brings a Keenetic/NetCraze router's DNS-proxy to the reference
// DNS-over-TLS set: it wipes every existing `dns-proxy tls/https upstream`
// entry and re-applies dnsReferenceUpstreams, then persists with
// `system configuration save`. All ndmc commands run locally via exec — the
// agent is root in Entware, the same shell the operator would use by hand.
//
// Removal is by identifier only (see dnsProxyRemovalCommand):
// `dns-proxy no tls upstream <IP-or-host>` / `dns-proxy no https upstream <URL>`,
// once per identifier — KeenOS rejects the sni/domain/dnsm qualifiers on
// removal, and one removal of a host drops all its domain-scoped lines.
// Re-running is idempotent (a second pass finds nothing to remove).
//
// Per-interface `ip name-server ... on <iface>` entries (typically created by
// tunnels) are left untouched but listed in the transcript: removing them here
// would just invite recreation on the next tunnel restart, so they belong in
// the tunnel config, not in this reset.
//
// The full transcript (every command + its ndmc output/error) is returned so a
// destructive DNS change is reviewed, not trusted. Status is "ok" when every
// command succeeded, "partial" when some failed (e.g. an upstream that would
// not negate), or "err" when the initial config read failed.
//
// DNSResetOpts -- как выполнять сброс.
type DNSResetOpts struct {
	// Mode selects legacy behavior or one of the preview-bound modes.
	Mode   string
	PlanID string
	Now    func() time.Time
	// DryRun -- предпросмотр: читает конфиг, показывает, что изменилось бы, и
	// НЕ делает ничего: ни команды, ни файла. Человек нажал «посмотреть».
	DryRun bool
	// KeepHosts -- хосты, которые не удаляем. Прежде всего свой резолвер
	// оператора: снести его сбросом значило бы увести сторожа в idle ровно тем
	// действием, которым человек чинит DNS.
	KeepHosts []string
	// SnapshotDir -- куда лечь снимку «до». Транскрипт живёт час и архивом
	// прежних настроек не годится. Без снимка изменение не начинается.
	SnapshotDir string
	// Probe -- проба одного сервера эталона настоящим запросом (v0.57,
	// dnswatch.ProbeLine: та же проба, что у сторожа DNS). nil -- без проб,
	// весь эталон, как до v0.57 (и тесты не ходят в сеть).
	Probe DNSLineProbe
	// Postcheck resolves an ordinary name through the local DNS proxy.
	Postcheck func(context.Context, string) error
	// HRDNSInstalled checks whether HydraRoute DNS (`hrdns`) is active when
	// `opkg dns-override` is set. Nil falls back to hrdns.NewDefault().Status().
	HRDNSInstalled func() bool
	// FircActive checks whether AWGM Route (`fircd`) is active or selected and
	// intercepting LAN DNS (:53 -> :3553 via FIRC_DNSOR).
	FircActive func(context.Context) bool
	// AllowWithFirc permits updating KeeneticOS dns-proxy even when AWGM Route
	// (`fircd`) is active (for fixing system/fallback DNS used by fircd).
	// opkg dns-override remains unconditionally blocked.
	AllowWithFirc bool
}

func (opts DNSResetOpts) now() time.Time {
	if opts.Now != nil {
		return opts.Now()
	}
	return time.Now()
}

// DNSLineProbe спрашивает сервер строки dns-proxy (`tls upstream ...`) имя
// domain; nil -- сервер ответил.
type DNSLineProbe func(ctx context.Context, line, domain string) error

// DNSReset = тот же проход «удалить/применить», что и ApplyDNSProxyUpstreams,
// плюс сохранение. Сохраняет только ручной сброс; сторож -- никогда.
//
// Успехом считается не «команда не вернула ошибку», а СТРОКА, найденная в
// конфиге после применения (решение оператора 13.09.2026 «делаем по факту»).
// Ожидаемый вид строки в коде не закреплён: KeenOS вправе записать её иначе --
// например дописать порт :853, -- и это то же самое по смыслу. Форма в коде
// была бы допущением о чужой прошивке, молча протухающим при её обновлении.
func DNSReset(ctx context.Context, exec ExecFunc, opts DNSResetOpts) (status, output string) {
	status, output, _ = DNSResetProbed(ctx, exec, opts)
	return status, output
}

// DNSResetProbed -- DNSReset плюс пробы эталона (v0.57) отдельным ответом:
// диспетчер кладёт их в Payload, экран рисует их в предпросмотре и в итоге.
func DNSResetProbed(ctx context.Context, exec ExecFunc, opts DNSResetOpts) (status, output string, res wire.DNSResetResult) {
	status, output, res = dnsReset(ctx, exec, opts)
	// AGENT-05: вывод уходит на бэкенд -- секретные пути DoH (свой резолвер,
	// приватные NextDNS/AdGuard) не покидают роутер. Маскируется весь
	// транскрипт целиком: адрес повторяется и в командах, и в ответах ndmc.
	for i := range res.Probes {
		res.Probes[i].Error = redact.DoHText(res.Probes[i].Error)
	}
	if plan := res.Plan; plan != nil {
		for _, lines := range [][]string{plan.Keep, plan.Remove, plan.Add} {
			for i, line := range lines {
				lines[i] = redact.DoHText(line)
			}
		}
		for i := range plan.Skipped {
			plan.Skipped[i].Line = redact.DoHText(plan.Skipped[i].Line)
		}
	}
	return status, redact.DoHText(output), res
}

func dnsReset(ctx context.Context, exec ExecFunc, opts DNSResetOpts) (status, output string, res wire.DNSResetResult) {
	switch opts.Mode {
	case "add_secondary", wire.DNSAddSecondaryPlan:
		return dnsAddSecondary(ctx, exec, opts)
	case wire.DNSReplaceReferencePlan:
		if opts.Probe == nil {
			return "err", "Проверка серверов DNS недоступна. DNS не изменён.", res
		}
	case "":
	default:
		return "err", "unknown DNS reset mode; nothing changed", res
	}
	rc, err := exec(ctx, "ndmc", "-c", "show running-config")
	if err != nil {
		msg := fmt.Sprintf("read running-config failed: %v", err)
		if ex := keenetic.ErrExcerpt(string(rc)); ex != "" {
			msg += ": " + ex
		}
		return "err", msg, res
	}
	if keenetic.HasOpkgDNSOverride(string(rc)) {
		return "err", dnsOverrideBlockedOutput(opts.hrdnsPresent()), res
	}
	if !opts.AllowWithFirc && opts.FircActive != nil && opts.FircActive(ctx) {
		return "err", fircDNSBlockedOutput(), res
	}
	existing := parseDNSProxyUpstreams(string(rc))
	plain := parsePlainNameServers(string(rc))

	var remove, kept []string
	for _, line := range existing {
		if dnsLineKept(line, opts.KeepHosts) {
			kept = append(kept, line)
			continue
		}
		remove = append(remove, line)
	}

	// v0.57: перед применением -- проба каждого сервера эталона. Мёртвые
	// строки в роутер не пишутся; ни одного живого заграничного -- отказ.
	full := dnsReferenceUpstreams
	var dead []string
	if opts.Probe != nil {
		res.Probes = probeDNSReference(ctx, opts.Probe)
		var foreignOK bool
		full, dead, foreignOK = dnsReferenceAlive(res.Probes)
		if !foreignOK {
			return "err", dnsReferenceUnreachableText(res.Probes), res
		}
	}
	// KeenOS groups scoped records by server identifier. Applying another
	// record for a protected identifier could overwrite that server's policy.
	protected := groupDNSLines(kept)
	var conflicts []string
	full = slices.DeleteFunc(slices.Clone(full), func(line string) bool {
		key, _ := dnsProxyRemovalCommand(line)
		if len(protected[key]) == 0 {
			return false
		}
		conflicts = append(conflicts, line)
		return true
	})
	reference, skipped := dnsReferenceWithin(full, kept)
	if !hasDefaultDNSUpstream(reference) && !hasWorkingKeptDefault(ctx, opts.Probe, kept) {
		return "err", "DNS не изменён: после учёта лимита DoT в плане нет рабочего общего DNS-сервера.", res
	}
	if opts.Mode == wire.DNSReplaceReferencePlan {
		if opts.DryRun {
			res.Plan = newDNSPlan(opts, existing, plain, remove, kept, reference, dead, skipped)
			for _, line := range conflicts {
				res.Plan.Skipped = append(res.Plan.Skipped, wire.DNSPlanSkipped{Line: line, Reason: "protected"})
			}
		} else if !dnsPlanMatches(opts, existing, plain, remove, kept, reference) {
			return "err", dnsPlanExpired, res
		}
	}

	var b strings.Builder
	if opts.DryRun {
		fmt.Fprintf(&b, "Предпросмотр сброса DNS — ничего не изменено\n\n")
		writeDNSProbes(&b, res.Probes, dead)
		fmt.Fprintf(&b, "Уберём (%d):\n", len(remove))
		for _, l := range remove {
			fmt.Fprintf(&b, "  − %s\n", l)
		}
		if len(kept) > 0 {
			fmt.Fprintf(&b, "\nОставим как есть (%d):\n", len(kept))
			for _, l := range kept {
				fmt.Fprintf(&b, "  = %s\n", l)
			}
		}
		fmt.Fprintf(&b, "\nЗаменим на эталонные (%d):\n", len(reference))
		for _, l := range reference {
			fmt.Fprintf(&b, "  + %s\n", l)
		}
		if len(skipped) > 0 {
			b.WriteString("\n")
			writeDNSSkipped(&b, skipped)
		}
		return "ok", b.String(), res
	}

	fmt.Fprintf(&b, "DNS reset → reference DNS (DoT/DoH)\n\n")
	writeDNSProbes(&b, res.Probes, dead)
	if len(kept) > 0 {
		fmt.Fprintf(&b, "оставлено как есть (%d):\n", len(kept))
		for _, l := range kept {
			fmt.Fprintf(&b, "  = %s\n", l)
		}
		b.WriteString("\n")
	}
	if len(skipped) > 0 {
		writeDNSSkipped(&b, skipped)
	}
	status, res.Rollback = applyDNSResetTransaction(ctx, exec, opts, &b, rc, existing, kept, remove, reference)

	if len(plain) > 0 {
		fmt.Fprintf(&b, "\nNOTE: %d per-interface name-server entr(y/ies) left untouched "+
			"(tunnel-managed — remove them from the tunnel configs so they are not recreated):\n", len(plain))
		for _, p := range plain {
			fmt.Fprintf(&b, "  • %s\n", p)
		}
	}

	return status, b.String(), res
}

// dnsReferenceWithin assigns the remaining DoT slots to the live reference
// tls upstream lines; https upstream (DoH) lines do not consume KeenOS DoT slots
// and are always kept.
func dnsReferenceWithin(full, kept []string) (reference, skipped []string) {
	room := dnsref.KeeneticDoTLimit
	for _, line := range kept {
		if strings.HasPrefix(line, "tls upstream ") {
			room--
		}
	}
	if room < 0 {
		room = 0
	}
	for _, line := range full {
		if strings.HasPrefix(line, "tls upstream ") {
			if room <= 0 {
				skipped = append(skipped, line)
				continue
			}
			room--
		}
		reference = append(reference, line)
	}
	return reference, skipped
}

func hasDefaultDNSUpstream(lines []string) bool {
	for _, line := range lines {
		if !strings.Contains(" "+strings.Join(strings.Fields(line), " ")+" ", " domain ") {
			return true
		}
	}
	return false
}

func hasWorkingKeptDefault(ctx context.Context, probe DNSLineProbe, kept []string) bool {
	if probe == nil {
		return false
	}
	// Bound the total time even when several protected upstreams are down.
	pctx, cancel := context.WithTimeout(ctx, dnsProbeTimeout)
	defer cancel()
	for _, line := range kept {
		if hasDefaultDNSUpstream([]string{line}) && probeDNSLine(pctx, probe, line, dnsProbeDomain(dnsref.PurposeForeign)) == nil {
			return true
		}
	}
	return false
}

func writeDNSSkipped(b *strings.Builder, skipped []string) {
	fmt.Fprintf(b, "не поместилось в лимит KeenOS (%d адресов), не ставим (%d):\n", dnsref.KeeneticDoTLimit, len(skipped))
	for _, l := range skipped {
		fmt.Fprintf(b, "  · %s\n", l)
	}
	b.WriteString("\n")
}

// ApplyDNSProxyUpstreams swaps dns-proxy upstreams in the router's LIVE config
// only: the identifier-only removal (dnsProxyRemovalCommand, once per
// identifier) for the entries of remove, then `dns-proxy <entry>` for each
// entry of add (sni/domain qualifiers are valid on add), and nothing else — it
// never reads the config and NEVER runs `system configuration save`.
//
// Runtime-only is the whole point (DNS watchdog): a reboot must bring the
// router back to the saved, intended DNS setup (its own resolver first). A
// saved switch would outlive a night-time outage and strand the router on the
// fallback resolver for good.
//
// remove entries are upstream lines as the router echoes them in
// `show running-config` (or as they were added); a line that is not a
// tls/https upstream is reported as failed and never sent in a guessed form.
// A failed command does not stop the rest. Status is "ok" when every command
// succeeded, "partial" otherwise; the transcript lists every command with its
// ndmc output/error.
func ApplyDNSProxyUpstreams(ctx context.Context, exec ExecFunc, remove, add []string) (status string, output string) {
	var b strings.Builder
	b.WriteString("dns-proxy upstreams → live config only (not saved)\n\n")
	failures := applyDNSProxyUpstreams(ctx, exec, &b,
		"remove dns-proxy upstreams", remove,
		"apply dns-proxy upstreams", add)
	if failures > 0 {
		fmt.Fprintf(&b, "\n%d command(s) failed — review above before relying on DNS.\n", failures)
		return "partial", b.String()
	}
	return "ok", b.String()
}

// applyDNSProxyUpstreams is the removal/apply pass shared by DNSReset and
// ApplyDNSProxyUpstreams. It writes both sections to b and returns how many
// commands failed.
func applyDNSProxyUpstreams(ctx context.Context, exec ExecFunc, b *strings.Builder,
	removeTitle string, remove []string, addTitle string, add []string) (failures int) {
	fmt.Fprintf(b, "%s (%d):\n", removeTitle, len(remove))
	if len(remove) == 0 {
		b.WriteString("  (none found)\n")
	}
	// One removal per identifier: `dns-proxy no tls upstream <host>` drops every
	// domain-scoped line of that host, so repeating it would fail on lines that
	// are already gone.
	removed := make(map[string]bool, len(remove))
	for _, line := range remove {
		cmd, ok := dnsProxyRemovalCommand(line)
		if !ok {
			failures++
			fmt.Fprintf(b, "  ✗ %s — not a tls/https upstream line, removal not derived\n", line)
			continue
		}
		if removed[cmd] {
			fmt.Fprintf(b, "  = %s — covered by %s\n", line, cmd)
			continue
		}
		removed[cmd] = true
		if !ndmcStep(ctx, exec, b, cmd) {
			failures++
		}
	}

	fmt.Fprintf(b, "\n%s (%d):\n", addTitle, len(add))
	for _, line := range add {
		if !ndmcStep(ctx, exec, b, "dns-proxy "+line) {
			failures++
		}
	}
	return failures
}

// dnsProxyRemovalCommand turns one dns-proxy upstream line (as echoed by
// `show running-config`, or as it was added) into the ndmc command that
// removes it. Grammar verified on a live Keenetic:
//
//	dns-proxy no tls upstream <IP-or-host>
//	dns-proxy no https upstream <URL>
//
// — the identifier alone. Any sni/domain/dnsm qualifier, and the
// `no dns-proxy …` prefix, fail with `argument parse error`. The identifier
// is the first token after `upstream`; for tls the default port :853 is
// dropped (the verified form is the bare IP/host, and the router may or may
// not echo the port), a non-default port is kept since it names a different
// upstream. ok is false for anything that is not a tls/https upstream line.
func dnsProxyRemovalCommand(line string) (cmd string, ok bool) {
	f := strings.Fields(line)
	if len(f) < 3 || f[1] != "upstream" || (f[0] != "tls" && f[0] != "https") {
		return "", false
	}
	id := f[2]
	if f[0] == "tls" {
		if host, port, err := net.SplitHostPort(id); err == nil {
			if port == "853" {
				id = host
			}
		} else {
			id = strings.Trim(id, "[]")
		}
	}
	return "dns-proxy no " + f[0] + " upstream " + id, true
}

// DNSProxyRemovalCommand exports dnsProxyRemovalCommand for the DNS watchdog:
// two upstream lines share an identifier — one removal drops both — exactly
// when their removal commands are equal.
func DNSProxyRemovalCommand(line string) (cmd string, ok bool) {
	return dnsProxyRemovalCommand(line)
}

// ParseDNSProxyUpstreams exports parseDNSProxyUpstreams for the DNS watchdog,
// which reads the router's live upstreams before and after every switch.
func ParseDNSProxyUpstreams(runningConfig string) []string {
	return parseDNSProxyUpstreams(runningConfig)
}

// ndmcStep runs one `ndmc -c <command>`, appends a ✓/✗ line plus any ndmc
// output to b, and reports whether the command succeeded.
func ndmcStep(ctx context.Context, exec ExecFunc, b *strings.Builder, command string) bool {
	out, runErr := exec(ctx, "ndmc", "-c", command)
	if runErr != nil {
		fmt.Fprintf(b, "  ✗ %s — %v\n", command, runErr)
	} else {
		fmt.Fprintf(b, "  ✓ %s\n", command)
	}
	if trimmed := strings.TrimSpace(string(out)); trimmed != "" {
		fmt.Fprintf(b, "      %s\n", strings.ReplaceAll(trimmed, "\n", "\n      "))
	}
	return runErr == nil
}

// parseDNSProxyUpstreams returns every `tls upstream …` / `https upstream …`
// line inside the top-level `dns-proxy` block of `ndmc show running-config`,
// trimmed to its canonical form (no indentation). Block tracking mirrors
// keenetic.ParseDNSEndpoints: the block opens on a bare top-level `dns-proxy`
// line and closes on a `!`. Form-agnostic on purpose — it captures the line
// verbatim; dnsProxyRemovalCommand derives the removal from it.
func parseDNSProxyUpstreams(cfg string) []string {
	var out []string
	in := false
	for _, raw := range strings.Split(cfg, "\n") {
		line := strings.TrimRight(raw, "\r")
		if strings.TrimSpace(line) == "dns-proxy" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			in = true
			continue
		}
		if !in {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "!" {
			in = false
			continue
		}
		if strings.HasPrefix(trimmed, "tls upstream ") || strings.HasPrefix(trimmed, "https upstream ") {
			out = append(out, trimmed)
		}
	}
	return out
}

// parsePlainNameServers returns every `ip name-server …` line (per-interface
// plain DNS), trimmed. These are reported but not removed by DNSReset.
func parsePlainNameServers(cfg string) []string {
	var out []string
	for _, raw := range strings.Split(cfg, "\n") {
		trimmed := strings.TrimSpace(strings.TrimRight(raw, "\r"))
		if strings.HasPrefix(trimmed, "ip name-server ") {
			out = append(out, trimmed)
		}
	}
	return out
}
