package checks

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/keenetic"
	"github.com/Jkaotlic/wg-monitor/internal/agent/redact"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
	"golang.org/x/net/dns/dnsmessage"
)

// DefaultRKNTestDomains: known to be filtered by RU TSPU/ISPs in 2026
// but having unambiguous correct A-records when resolved honestly.
// A spoofed answer (0.0.0.0 / 127.0.0.* / NXDOMAIN / single suspicious IP)
// across all three is a strong signal that the resolver path is RKN-tampered.
var DefaultRKNTestDomains = []string{"rutracker.org", "lostfilm.tv", "linkedin.com"}

// spoofIPs is the set of A-records ISPs commonly return for blocked domains.
var spoofIPs = map[string]struct{}{
	"0.0.0.0":         {},
	"127.0.0.1":       {},
	"127.0.0.10":      {},
	"255.255.255.255": {},
}

// DNS probes every configured/discovered DNS endpoint for two things:
//  1. Reachability — does the resolver answer a basic A-query for TestDomain?
//  2. RKN-cleanliness — for endpoints that ARE reachable, do the RKN-test
//     domains return plausible (non-spoofed) IPs?
//
// Endpoints, and (per reachable endpoint) its RKN-test domains, are probed
// concurrently — see probeEndpoint/rknProbe — so total wall-clock time stays
// close to a single PerProbeTimeout round-trip regardless of how many
// endpoints/domains are configured, instead of their sum. This matters
// because reporter.go bounds every Check.Run to a fixed per-check budget:
// probed sequentially, N endpoints x M RKN domains can blow that budget long
// before finishing, and the parent ctx being canceled/deadline-exceeded
// mid-probe must NOT be scored the same as a genuine spoofed/unreachable
// answer — see probeInconclusive.
//
// Check FAILs when:
//   - >= FailThreshold endpoints are unreachable, OR
//   - all reachable endpoints are RKN-suspect (every one returns spoofed
//     answers for >=2 of the 3 RKN-test domains).
type DNS struct {
	Endpoints        []keenetic.DNSEndpoint
	EndpointProvider func(context.Context) ([]keenetic.DNSEndpoint, error)
	EngineProvider   func(context.Context) DNSEngineInfo
	LocalProbe       func(ctx context.Context, server, name string) error
	TestDomain       string
	FailThreshold    int
	IfaceDialFn      func(iface string) *net.Dialer
	HTTPClient       *http.Client
	PerProbeTimeout  time.Duration
	IfaceMap         map[string]string
	IfaceMapProvider func(context.Context) (map[string]string, error)
	// IfaceExists checks whether a direct Linux interface name (e.g. opkgtun10,
	// eth3) exists on the host when absent from IfaceMap. Injectable for tests.
	IfaceExists    func(iface string) bool
	RKNTestDomains []string // empty → DefaultRKNTestDomains
	// TLSConfig is the base config for DoT probes (cloned per probe, SNI set
	// from the endpoint). nil → system roots; tests supply RootCAs.
	TLSConfig *tls.Config
}

func (DNS) Name() string { return "dns" }

func (c DNS) Run(ctx context.Context, _ Deps) wire.Check {
	start := time.Now()
	if c.PerProbeTimeout <= 0 {
		c.PerProbeTimeout = 3 * time.Second
	}
	httpc := c.HTTPClient
	if httpc == nil {
		httpc = http.DefaultClient
	}
	// RKN-probe is opt-in: empty list disables it. The agent main wires in
	// DefaultRKNTestDomains when auto-discovery is enabled so production
	// configs get RKN-awareness for free; tests that don't set the field
	// stay focused on basic reachability.
	rknDomains := c.RKNTestDomains

	endpoints := append([]keenetic.DNSEndpoint(nil), c.Endpoints...)
	var endpointProviderErr error
	if c.EndpointProvider != nil {
		discovered, err := c.EndpointProvider(ctx)
		if err != nil {
			endpointProviderErr = err
		} else {
			endpoints = append(endpoints, discovered...)
		}
	}
	// Эталонный набор роутера пишет один и тот же апстрим строкой на каждую
	// зону (`tls upstream <host> domain ru|su|tatar|…` — восемь строк на один
	// сервер). Зона говорит, для каких имён роутер его выбирает, и на саму
	// пробу не влияет, поэтому пробуем РАЗЛИЧНЫЕ адреса: иначе падение одного
	// сервера считалось бы восемью провалами и роняло проверку по всему парку.
	endpoints = dedupEndpoints(endpoints)

	ifaceMapFresh := false
	if c.IfaceMapProvider != nil {
		if ifaceMap, err := c.IfaceMapProvider(ctx); err == nil {
			c.IfaceMap = ifaceMap
			ifaceMapFresh = true
		}
	}

	var eng DNSEngineInfo
	if c.EngineProvider != nil {
		eng = c.EngineProvider(ctx)
	}
	if eng.Engine == "hrdns" && !eng.HRDNSRunning {
		return Fail(c.Name(), start, "hrdns (HydraRoute DNS) is not running while opkg dns-override is active", map[string]any{
			"engine":        "hrdns",
			"hrdns_running": false,
			"reason":        "hrdns_not_running",
			"endpoints":     len(endpoints),
		})
	}

	if len(endpoints) == 0 {
		if endpointProviderErr != nil {
			details := map[string]any{
				"endpoints": 0, "note": "no DNS endpoints discovered/configured",
				"discovery_error": redact.DoHText(endpointProviderErr.Error()),
			}
			if eng.Engine != "" {
				details["engine"] = eng.Engine
			}
			// CHK-02: настройки не прочитались -- проверять было нечего, и
			// «ok» тут было бы неправдой.
			return Unverified(c.Name(), start, "dns endpoints could not be read", details)
		}
		if eng.Engine == "override_other" {
			domain := strings.TrimSpace(c.TestDomain)
			if domain == "" {
				domain = "example.com"
			}
			localProbe := c.LocalProbe
			if localProbe == nil {
				timeout := c.PerProbeTimeout
				localProbe = func(pctx context.Context, server, name string) error {
					_, perr := ProbePlainDNS(pctx, server, dnsFQDN(name), nil, timeout)
					return perr
				}
			}
			perr := localProbe(ctx, localResolver, domain)
			details := map[string]any{
				"engine":         "override_other",
				"local_resolver": localResolver,
				"endpoints":      1,
			}
			switch {
			case perr == nil || ServerAnswered(perr):
				details["local_ok"] = true
				details["failed_count"] = 0
				return OK(c.Name(), start, details)
			case probeInconclusive(ctx, perr):
				details["local_ok"] = false
				return Unverified(c.Name(), start, "local DNS override probe timed out", details)
			default:
				details["local_ok"] = false
				details["failed_count"] = 1
				details["local_err"] = perr.Error()
				return Fail(c.Name(), start,
					fmt.Sprintf("local DNS (%s) unreachable under opkg dns-override: %v", localResolver, perr),
					details)
			}
		}
		details := map[string]any{
			"endpoints": 0, "note": "no DNS endpoints discovered/configured",
		}
		if eng.Engine != "" {
			details["engine"] = eng.Engine
		}
		return OK(c.Name(), start, details)
	}

	type epResult struct {
		Type       string         `json:"type"`
		Target     string         `json:"target"`
		NDMSName   string         `json:"ndms_name,omitempty"`
		Skipped    bool           `json:"skipped,omitempty"`
		SkipReason string         `json:"skip_reason,omitempty"`
		Reachable  bool           `json:"reachable"`
		Err        string         `json:"err,omitempty"`
		RKN        map[string]any `json:"rkn,omitempty"`
		RKNStatus  string         `json:"rkn_status,omitempty"` // clean | suspect | n/a
	}

	// probeEndpoint runs the full per-endpoint sequence (NDMS-skip check,
	// reachability, then — if reachable — the RKN probe). Called
	// concurrently, once per endpoint, below; it only ever touches its own
	// local epResult, so there is nothing shared to race on.
	probeEndpoint := func(ep keenetic.DNSEndpoint) epResult {
		r := epResult{Type: ep.Type, Target: epTarget(ep), NDMSName: ep.NDMSName}
		if ep.Type == "doq" {
			r.Skipped = true
			r.SkipReason = "doq transport is not probed"
			r.RKNStatus = "n/a"
			return r
		}
		if c.shouldSkipNDMSEndpoint(ep, ifaceMapFresh) {
			r.Skipped = true
			r.SkipReason = "ndms interface is not present in current awg-manager tunnel map"
			r.RKNStatus = "n/a"
			return r
		}

		err := c.probeOne(ctx, ep, c.TestDomain, httpc)
		switch {
		case err == nil:
			r.Reachable = true
		case probeInconclusive(ctx, err):
			// The check ran out of its time budget (or was canceled) before
			// this probe got a fair shot — that is NOT evidence the resolver
			// is down or tampered with, so it must not count as a failure.
			r.Skipped = true
			r.SkipReason = "check canceled/timed out before probe completed: " + err.Error()
			r.RKNStatus = "n/a"
			return r
		default:
			r.Err = err.Error()
			r.RKNStatus = "n/a"
			return r
		}

		blocked, conclusive, perDomain := c.rknProbe(ctx, ep, rknDomains, httpc)
		r.RKN = perDomain
		switch {
		case !conclusive:
			// Operational failures or split answers leave the probe without
			// a strict majority of explicit verdicts.
			r.RKNStatus = "n/a"
		case blocked:
			r.RKNStatus = "suspect"
		default:
			r.RKNStatus = "clean"
		}
		return r
	}

	// Probe every endpoint concurrently: each goroutine owns exactly one
	// index of `results`, so there is no shared-map/slice race, and
	// endpoints_detail keeps the same order as `endpoints`.
	results := make([]epResult, len(endpoints))
	var wg sync.WaitGroup
	for i, ep := range endpoints {
		wg.Add(1)
		go func(i int, ep keenetic.DNSEndpoint) {
			defer wg.Done()
			results[i] = probeEndpoint(ep)
		}(i, ep)
	}
	wg.Wait()

	failedCount := 0
	skippedCount := 0
	rknBlockedCount := 0
	rknProbedCount := 0
	for _, r := range results {
		switch {
		case r.Skipped:
			skippedCount++
		case !r.Reachable:
			failedCount++
		default:
			switch r.RKNStatus {
			case "suspect":
				rknProbedCount++
				rknBlockedCount++
			case "clean":
				rknProbedCount++
			}
			// Reachable endpoints without a verdict still count when deciding
			// whether all reachable resolvers look suspect.
		}
	}

	// Порог считается здесь, а не в LoadConfig: число апстримов знает только
	// этот прогон — они читаются с роутера через EndpointProvider. Формула та
	// же, что у external_reach (external_reach.go:59-64), с нижним пределом 2,
	// чтобы один недоступный апстрим из многих не был тревогой. Предел не
	// может быть больше числа РЕАЛЬНО опрошенных апстримов (CHK-02: прежде
	// считался от всех, и один опрошенный мёртвый при двух пропущенных давал
	// «ok»). Явно заданное в конфиге значение сильнее вычисленного, но тоже
	// не больше опрошенных.
	probed := len(endpoints) - skippedCount
	threshold := c.FailThreshold
	if threshold <= 0 {
		threshold = (probed*2 + 2) / 3
		if threshold < 2 {
			threshold = 2
		}
	}
	if threshold > probed {
		threshold = probed
	}

	details := map[string]any{
		"endpoints":        len(endpoints),
		"failed_count":     failedCount,
		"skipped_count":    skippedCount,
		"rkn_probed":       rknProbedCount,
		"rkn_suspect":      rknBlockedCount,
		"rkn_test_domains": rknDomains,
		"endpoints_detail": results,
	}
	var dnsWarnings []string
	hasLoop := false
	for _, r := range results {
		if !hasLoop && strings.Contains(r.Err, "lookup ") && strings.Contains(r.Err, "127.0.0.1:53") {
			hasLoop = true
			dnsWarnings = append(dnsWarnings, "dot_hostname_loop")
		}
	}
	allPlain := len(endpoints) > 0
	for _, ep := range endpoints {
		if !strings.EqualFold(strings.TrimSpace(ep.Type), "plain") {
			allPlain = false
			break
		}
	}
	if allPlain {
		dnsWarnings = append(dnsWarnings, "plain_udp_only")
	}
	if len(dnsWarnings) > 0 {
		details["dns_warnings"] = dnsWarnings
	}
	if endpointProviderErr != nil {
		details["discovery_error"] = redact.DoHText(endpointProviderErr.Error())
	}
	if eng.Engine != "" {
		details["engine"] = eng.Engine
	}
	if probed == 0 {
		// Все адреса пропущены (нет интерфейса, проверка не успела) --
		// ни один резолвер не опрошен, «ok» было бы неправдой (CHK-02).
		return Unverified(c.Name(), start, "no DNS endpoint was actually probed", details)
	}
	if failedCount >= threshold {
		return Fail(c.Name(), start,
			fmt.Sprintf("%d/%d endpoints unreachable", failedCount, len(endpoints)),
			details)
	}
	if rknProbedCount > 0 && rknBlockedCount == rknProbedCount {
		if rknProbedCount < probed-failedCount {
			return Unverified(c.Name(), start, "RKN verdict incomplete for reachable DNS endpoints", details)
		}
		return Fail(c.Name(), start,
			fmt.Sprintf("RKN block suspected — all %d reachable endpoints return spoofed answers", rknProbedCount),
			details)
	}
	return OK(c.Name(), start, details)
}

// probeKey — всё, что определяет саму пробу: транспорт, адрес, имя для
// проверки сертификата и интерфейс, через который идёт запрос. Зона (`domain`)
// в ключ не входит намеренно: она относится к выбору апстрима роутером, а не
// к тому, куда и как стучится проба.
func probeKey(ep keenetic.DNSEndpoint) string {
	return fmt.Sprintf("%s\x00%s\x00%d\x00%s\x00%s\x00%s",
		ep.Type, ep.Host, ep.Port, ep.URL, ep.SNI, ep.NDMSName)
}

// dedupEndpoints оставляет по одной записи на каждую различную пробу, сохраняя
// исходный порядок (endpoints_detail остаётся читаемым сверху вниз).
func dedupEndpoints(eps []keenetic.DNSEndpoint) []keenetic.DNSEndpoint {
	seen := make(map[string]struct{}, len(eps))
	out := make([]keenetic.DNSEndpoint, 0, len(eps))
	for _, ep := range eps {
		k := probeKey(ep)
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, ep)
	}
	return out
}

func epTarget(ep keenetic.DNSEndpoint) string {
	switch ep.Type {
	case "plain", "dot", "doq":
		return net.JoinHostPort(strings.Trim(ep.Host, "[]"), strconv.Itoa(ep.Port))
	case "doh":
		return redact.DoHURL(ep.URL)
	}
	return "?"
}

// ProbeEndpoint -- та же проба живости апстрима, что у проверки dns, для
// других проверок (dns_ru): второй копии транспортов не заводим. Карта
// интерфейсов -- та, что лежит в c.IfaceMap; свежую читает PrepareProbe.
func (c DNS) ProbeEndpoint(ctx context.Context, ep keenetic.DNSEndpoint, domain string) error {
	if c.PerProbeTimeout <= 0 {
		c.PerProbeTimeout = 3 * time.Second
	}
	httpc := c.HTTPClient
	if httpc == nil {
		httpc = http.DefaultClient
	}
	return c.probeOne(ctx, ep, domain, httpc)
}

// ErrProbeSkipped -- апстрим привязан к интерфейсу VPN-туннеля, которого
// сейчас нет в карте: проверка dns такой пропускает, и проба -- тоже.
var ErrProbeSkipped = errors.New("ndms interface is not present in current awg-manager tunnel map")

// PrepareProbe -- проба на один прогон, собранная так же, как в Run проверки
// dns: карта интерфейсов VPN-туннелей читается через IfaceMapProvider один
// раз, plain-апстрим с привязкой идёт через свой интерфейс, а апстрим
// отсутствующего интерфейса пропускается (ErrProbeSkipped).
func (c DNS) PrepareProbe(ctx context.Context) func(context.Context, keenetic.DNSEndpoint, string) error {
	fresh := false
	if c.IfaceMapProvider != nil {
		if m, err := c.IfaceMapProvider(ctx); err == nil {
			c.IfaceMap = m
			fresh = true
		}
	}
	return func(ctx context.Context, ep keenetic.DNSEndpoint, domain string) error {
		if ep.Type == "doq" {
			return ErrProbeSkipped
		}
		if c.shouldSkipNDMSEndpoint(ep, fresh) {
			return ErrProbeSkipped
		}
		return c.ProbeEndpoint(ctx, ep, domain)
	}
}

func (c DNS) dialerFor(ep keenetic.DNSEndpoint) *net.Dialer {
	if linuxIface := c.resolveIface(ep.NDMSName); linuxIface != "" && c.IfaceDialFn != nil {
		return c.IfaceDialFn(linuxIface)
	}
	return nil
}

func (c DNS) httpClientFor(ep keenetic.DNSEndpoint, base *http.Client) (*http.Client, func()) {
	d := c.dialerFor(ep)
	if d == nil {
		return base, func() {}
	}
	var tr *http.Transport
	if base != nil {
		if bt, ok := base.Transport.(*http.Transport); ok && bt != nil {
			tr = bt.Clone()
		}
	}
	if tr == nil {
		if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
			tr = dt.Clone()
		} else {
			tr = &http.Transport{}
		}
	}
	tr.DialContext = d.DialContext
	tr.Proxy = nil
	tr.DisableKeepAlives = true
	var timeout time.Duration
	if base != nil {
		timeout = base.Timeout
	}
	return &http.Client{Transport: tr, Timeout: timeout}, tr.CloseIdleConnections
}

// probeOne runs the basic reachability A-query for `domain` over `ep`.
func (c DNS) probeOne(ctx context.Context, ep keenetic.DNSEndpoint, domain string, httpc *http.Client) error {
	switch ep.Type {
	case "plain":
		_, err := ProbePlainDNS(ctx, net.JoinHostPort(strings.Trim(ep.Host, "[]"), strconv.Itoa(ep.Port)), dnsFQDN(domain), c.dialerFor(ep), c.PerProbeTimeout)
		return err
	case "doh":
		client, closeIdle := c.httpClientFor(ep, httpc)
		defer closeIdle()
		_, err := ProbeDoH(ctx, ep.URL, domain, client, c.PerProbeTimeout)
		return err
	case "dot":
		addr, sni := dotTarget(ep)
		_, err := ProbeDoTWithDialer(ctx, addr, sni, domain, c.TLSConfig, c.dialerFor(ep), c.PerProbeTimeout)
		return err
	default:
		return fmt.Errorf("unknown transport %q", ep.Type)
	}
}

// resolveIPs returns A-record IPs (as strings) from `ep` for `domain`,
// or an error. Used by RKN probe — uniform return type across transports.
func (c DNS) resolveIPs(ctx context.Context, ep keenetic.DNSEndpoint, domain string, httpc *http.Client) ([]string, error) {
	switch ep.Type {
	case "plain":
		ips, err := ProbePlainDNS(ctx, net.JoinHostPort(strings.Trim(ep.Host, "[]"), strconv.Itoa(ep.Port)), dnsFQDN(domain), c.dialerFor(ep), c.PerProbeTimeout)
		if err != nil {
			return nil, err
		}
		out := make([]string, 0, len(ips))
		for _, ip := range ips {
			out = append(out, ip.String())
		}
		return out, nil
	case "doh":
		client, closeIdle := c.httpClientFor(ep, httpc)
		defer closeIdle()
		return ProbeDoH(ctx, ep.URL, domain, client, c.PerProbeTimeout)
	case "dot":
		// Without this branch a reachable DoT upstream would error here and be
		// scored RKN-"suspect" — a false alarm moved, not removed.
		addr, sni := dotTarget(ep)
		return ProbeDoTWithDialer(ctx, addr, sni, domain, c.TLSConfig, c.dialerFor(ep), c.PerProbeTimeout)
	default:
		return nil, fmt.Errorf("transport %q not supported for RKN probe", ep.Type)
	}
}

// rknProbe queries the configured domains concurrently. Only explicit spoof
// addresses and NXDOMAIN count as suspect answers. Operational errors have no
// tampering verdict. A strict majority of configured domains must agree;
// missing probes cannot manufacture a majority from one suspect response.
func (c DNS) rknProbe(ctx context.Context, ep keenetic.DNSEndpoint, domains []string, httpc *http.Client) (blocked, conclusive bool, perDomain map[string]any) {
	perDomain = map[string]any{}
	if len(domains) == 0 {
		return false, true, perDomain
	}

	type domainResult struct {
		domain       string
		info         map[string]any
		sus          bool
		inconclusive bool
	}
	results := make([]domainResult, len(domains))
	var wg sync.WaitGroup
	for i, dom := range domains {
		wg.Add(1)
		go func(i int, dom string) {
			defer wg.Done()
			info := map[string]any{}
			ips, err := c.resolveIPs(ctx, ep, dom, httpc)
			switch {
			case err != nil && probeInconclusive(ctx, err):
				info["err"] = err.Error()
				info["inconclusive"] = true
				results[i] = domainResult{domain: dom, info: info, inconclusive: true}
			case err != nil:
				info["err"] = err.Error()
				var reply *DNSReplyError
				if errors.As(err, &reply) && !reply.NoAnswer && reply.RCode == dnsmessage.RCodeNameError {
					info["sus"] = true
					results[i] = domainResult{domain: dom, info: info, sus: true}
				} else {
					// Transport failures, SERVFAIL, REFUSED and CNAME-only
					// responses are not evidence of a forged DNS answer.
					info["inconclusive"] = true
					results[i] = domainResult{domain: dom, info: info, inconclusive: true}
				}
			case len(ips) == 0:
				info["ips"] = []string{}
				info["inconclusive"] = true
				results[i] = domainResult{domain: dom, info: info, inconclusive: true}
			case hasSpoofIP(ips):
				info["ips"] = ips
				info["sus"] = true
				results[i] = domainResult{domain: dom, info: info, sus: true}
			default:
				info["ips"] = ips
				info["sus"] = false
				results[i] = domainResult{domain: dom, info: info}
			}
		}(i, dom)
	}
	wg.Wait()

	susCount := 0
	conclusiveDomains := 0
	for _, res := range results {
		perDomain[res.domain] = res.info
		if res.inconclusive {
			continue
		}
		conclusiveDomains++
		if res.sus {
			susCount++
		}
	}
	if conclusiveDomains == 0 {
		return false, false, perDomain
	}
	// Strict majority of configured domains must agree.
	blocked = susCount*2 > len(domains)
	clean := (conclusiveDomains-susCount)*2 > len(domains)
	return blocked, blocked || clean, perDomain
}

// probeInconclusive reports whether err reflects the check itself running
// out of its time budget (parent ctx canceled or deadline-exceeded) rather
// than a genuine reachability/spoofing verdict about the target.
//
// This can't be decided by inspecting err alone: ProbePlainDNS/ProbeDoH each
// enforce PerProbeTimeout via their OWN internally-derived child context, so
// an ordinary "this resolver never answered" failure produces the exact same
// context.DeadlineExceeded shape as a parent-level cancellation would. The
// one signal that reliably tells them apart is the state of the ctx WE
// handed the probe: if it is still healthy, whatever error came back is the
// probe's own finding about the target and must count toward the verdict; if
// it is already Done, the probe never got a fair shot, so its result carries
// no signal either way and must not be scored as a failure.
func probeInconclusive(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	cerr := ctx.Err()
	if errors.Is(cerr, context.Canceled) || errors.Is(cerr, context.DeadlineExceeded) {
		return true
	}
	// Гонка на самом дедлайне. Сокетный дедлайн, выведенный из ctx, и сам ctx
	// срабатывают в один и тот же момент, но ctx.Err() проставляется своей
	// горутиной. На загруженной машине ошибка чтения ("i/o timeout")
	// возвращается раньше, чем ctx успевает признаться, что он Done, -- и
	// тогда исчерпанный бюджет проверки выглядел бы как «резолвер не
	// отвечает». Отсюда флак в CI: тест на отменённый зонд падал через раз.
	//
	// Момент времени врать не умеет: если дедлайн уже позади, зонд не получил
	// своего шанса, чем бы ни была ошибка.
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return true
	}
	return false
}

func hasSpoofIP(ips []string) bool {
	for _, raw := range ips {
		if _, ok := spoofIPs[raw]; ok {
			return true
		}
		if ip := net.ParseIP(strings.TrimSpace(raw)); ip != nil {
			if ip.IsLoopback() || ip.IsUnspecified() || ip.Equal(net.IPv4bcast) {
				return true
			}
		}
	}
	return false
}

func (c DNS) resolveIface(ndms string) string {
	if ndms == "" {
		return ""
	}
	if iface := c.IfaceMap[ndms]; iface != "" {
		return iface
	}
	for _, iface := range c.IfaceMap {
		if iface == ndms {
			return iface
		}
	}
	if c.IfaceExists != nil && c.IfaceExists(ndms) {
		return ndms
	}
	return ""
}

func (c DNS) shouldSkipNDMSEndpoint(ep keenetic.DNSEndpoint, ifaceMapFresh bool) bool {
	if !ifaceMapFresh || ep.NDMSName == "" {
		return false
	}
	return c.resolveIface(ep.NDMSName) == ""
}
