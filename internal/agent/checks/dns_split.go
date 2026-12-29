package checks

import (
	"context"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/dnsref"
	"github.com/Jkaotlic/wg-monitor/internal/agent/hrdns"
	"github.com/Jkaotlic/wg-monitor/internal/agent/keenetic"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// DNSEngineInfo describes the active DNS resolver subsystem on the router.
type DNSEngineInfo struct {
	Engine       string               // "keenetic" | "hrdns" | "override_other"
	HRDNSRunning bool                 // meaningful when Engine == "hrdns"
	Groups       []hrdns.GroupSummary // non-default/VPN-scoped groups from hrdns.conf
	Warnings     []string             // privacy-safe hrdns tuning warnings
}

// VPNDNSItem is a privacy-safe summary of a VPN-scoped DNS upstream or group.
type VPNDNSItem struct {
	Scope     string   `json:"scope"`               // "vpn" | "group"
	Name      string   `json:"name,omitempty"`      // hrdns group name
	Iface     string   `json:"iface,omitempty"`     // NDMS / tunnel interface
	Transport string   `json:"transport,omitempty"` // plain | dot | doh | doq | mixed
	Providers []string `json:"providers,omitempty"` // canonical provider tags
	Domains   int      `json:"domains,omitempty"`   // mapped custom domains count
}

// DNSSplit -- читающая проверка раздельного DNS: какой DNS-движок активен,
// куда идут русские зоны (Яндекс, Яндекс+Google, др.), куда идут заграничные
// запросы (Cloudflare, свой резолвер, др.), какие есть VPN/групповые DNS, и
// идёт ли запрос к Яндексу мимо VPN-туннеля.
//
// Она НЕ УМЕЕТ FAIL вовсе: тревоги про DNS несут проверки dns, dns_ru и
// resolver_guard; вердикт лежит в details, а статус всегда ok.
type DNSSplit struct {
	// Zones -- какие зоны проверяем (обычно dnsref.RUZones()).
	Zones []string
	// YandexHost -- DoT-хост Яндекса (dnsref.YandexDoTHost()).
	YandexHost string
	// Canary -- имя, которым проверяем, что локальный DNS роутера вообще отвечает.
	Canary string
	// Endpoints читает апстримы активного DNS-движка роутера.
	Endpoints func(ctx context.Context) ([]keenetic.DNSEndpoint, error)
	// Engine возвращает сведения об активном движке (keenetic / hrdns / override_other).
	// nil трактуется как "keenetic".
	Engine func(ctx context.Context) DNSEngineInfo
	// Resolve спрашивает имя у конкретного сервера.
	Resolve func(ctx context.Context, server, name string) ([]string, error)
	// RouteLookup -- «куда пойдёт хост» (actions.RouteLookup*).
	RouteLookup func(ctx context.Context, host string) (wire.RouteLookupResult, error)

	PerProbeTimeout time.Duration
	// MinInterval -- как часто пересчитывать вердикт. 0 -- считать каждый раз.
	MinInterval time.Duration
	Now         func() time.Time

	mu        sync.Mutex
	cached    map[string]any
	cachedAt  time.Time
	cacheHeld time.Duration
}

// Вердикты зоны. Различаются, потому что человеку чинить разное.
const (
	zoneYandexDoT    = "yandex_dot"    // Яндекс по DoT
	zoneYandexGoogle = "yandex_google" // Яндекс + Google (эталон v2)
	zoneYandexDoH    = "yandex_doh"    // Яндекс, но не DoT (DoH/DoQ)
	zoneGoogle       = "google"        // только Google по шифрованному соединению
	zoneMixed        = "mixed"         // поделена с посторонним резолвером
	zoneOther        = "other"         // отдана постороннему резолверу
	zoneNone         = "none"          // отдельного правила нет -- уходит на общие серверы
	zoneUnknown      = "unknown"       // настройки не прочитались
)

const (
	foreignCloudflare = "cloudflare"
	foreignCustom     = "custom"
	foreignOther      = "other"
	foreignRUResolver = "ru_resolver"
	foreignPlainISP   = "plain_isp"
	foreignNone       = "none"
	foreignUnknown    = "unknown"
)

func (c *DNSSplit) Name() string { return "dns_split" }

// localResolver -- локальный DNS роутера (dns-proxy или перехватывающий его hrdns).
const localResolver = "127.0.0.1:53"

const unknownRetryDivisor = 10

func (c *DNSSplit) Run(ctx context.Context, _ Deps) wire.Check {
	start := time.Now()
	now := c.now()

	c.mu.Lock()
	if c.cached != nil && c.cacheHeld > 0 && now.Sub(c.cachedAt) < c.cacheHeld {
		details := c.cached
		c.mu.Unlock()
		return OK(c.Name(), start, details)
	}
	c.mu.Unlock()

	eps, endpointsOK := c.readEndpoints(ctx)
	anyUnknown := !endpointsOK

	eng := DNSEngineInfo{Engine: "keenetic"}
	if c.Engine != nil {
		eng = c.Engine(ctx)
		if eng.Engine == "" {
			eng.Engine = "keenetic"
		}
	}

	zones, ruProviders := c.zoneVerdicts(eps, endpointsOK)
	for _, v := range zones {
		if v == zoneUnknown {
			anyUnknown = true
		}
	}
	resolves := c.resolveProbe(ctx)
	if resolves != "ok" {
		anyUnknown = true
	}
	route, tunnel := c.routeVerdictFor(ctx, c.YandexHost)
	if route == "unknown" {
		anyUnknown = true
	}

	foreignVerdict, foreignProviders, foreignHost := analyzeForeign(eps, endpointsOK)
	if eng.Engine == "hrdns" && endpointsOK && (foreignVerdict == foreignRUResolver || foreignVerdict == foreignNone) {
		if gv, gprovs, ghost := analyzeForeignHRDNSGroups(eps, eng.Groups); gv != "" {
			foreignVerdict, foreignProviders = gv, gprovs
			if ghost != "" {
				foreignHost = ghost
			}
		}
	}
	if foreignVerdict == foreignUnknown {
		anyUnknown = true
	}
	foreignRoute, foreignTunnel := c.routeVerdictFor(ctx, foreignHost)
	if foreignHost == "" {
		foreignRoute, foreignTunnel = "unknown", ""
	}
	vpnDNS := collectVPNDNS(eps, endpointsOK, eng.Groups)

	details := map[string]any{
		"zones":           zones,
		"resolves":        resolves,
		"route":           route,
		"engine":          eng.Engine,
		"foreign_verdict": foreignVerdict,
		"foreign_route":   foreignRoute,
		"checked_at":      now.UTC().Format(time.RFC3339),
	}
	if route == wire.LookupViaTunnel && tunnel != "" {
		details["route_tunnel"] = tunnel
	}
	if foreignRoute == wire.LookupViaTunnel && foreignTunnel != "" {
		details["foreign_route_tunnel"] = foreignTunnel
	}
	if eng.Engine == "hrdns" {
		details["hrdns_running"] = eng.HRDNSRunning
		if !eng.HRDNSRunning {
			anyUnknown = true
		}
		if len(eng.Warnings) > 0 {
			details["hrdns_warnings"] = slices.Clone(eng.Warnings)
		}
	}
	if len(ruProviders) > 0 {
		details["ru_providers"] = ruProviders
	}
	if len(foreignProviders) > 0 {
		details["foreign_providers"] = foreignProviders
	}
	if len(vpnDNS) > 0 {
		details["vpn_dns"] = vpnDNS
	}

	hold := c.MinInterval
	if anyUnknown && hold > 0 {
		hold /= unknownRetryDivisor
	}
	c.mu.Lock()
	c.cached, c.cachedAt, c.cacheHeld = details, now, hold
	c.mu.Unlock()

	return OK(c.Name(), start, details)
}

func (c *DNSSplit) Invalidate() {
	c.mu.Lock()
	c.cached = nil
	c.mu.Unlock()
}

func (c *DNSSplit) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *DNSSplit) probeTimeout() time.Duration {
	if c.PerProbeTimeout > 0 {
		return c.PerProbeTimeout
	}
	return 2 * time.Second
}

func (c *DNSSplit) readEndpoints(ctx context.Context) ([]keenetic.DNSEndpoint, bool) {
	if c.Endpoints == nil {
		return nil, false
	}
	eps, err := c.Endpoints(ctx)
	if err != nil {
		return nil, false
	}
	return eps, true
}

func (c *DNSSplit) zoneVerdicts(eps []keenetic.DNSEndpoint, ok bool) (map[string]string, []string) {
	out := make(map[string]string, len(c.Zones))
	zoneSet := make(map[string]bool, len(c.Zones))
	for _, z := range c.Zones {
		nz := splitNormHost(z)
		zoneSet[nz] = true
		if !ok {
			out[z] = zoneUnknown
			continue
		}
		out[z] = c.zoneVerdict(nz, eps)
	}
	if !ok {
		return out, nil
	}
	provSet := make(map[string]bool)
	for _, ep := range eps {
		if ep.Zone == "" || !zoneSet[splitNormHost(ep.Zone)] {
			continue
		}
		provSet[endpointProvider(ep)] = true
	}
	return out, sortedKeys(provSet)
}

func (c *DNSSplit) zoneVerdict(zone string, eps []keenetic.DNSEndpoint) string {
	yandex := splitNormHost(c.YandexHost)
	var yDoT, yDoH, gEnc, other bool
	for _, ep := range eps {
		if ep.Zone == "" || splitNormHost(ep.Zone) != zone {
			continue
		}
		prov := endpointProvider(ep)
		switch {
		case prov == "yandex" || (yandex != "" && (splitNormHost(ep.Host) == yandex || splitNormHost(ep.SNI) == yandex || splitDoHHost(ep.URL) == yandex)):
			switch ep.Type {
			case "dot":
				yDoT = true
			case "doh", "doq":
				yDoH = true
			default:
				other = true
			}
		case prov == "google":
			if ep.Type == "dot" || ep.Type == "doh" || ep.Type == "doq" {
				gEnc = true
			} else {
				other = true
			}
		default:
			other = true
		}
	}
	switch {
	case other && (yDoT || yDoH || gEnc):
		return zoneMixed
	case other:
		return zoneOther
	case (yDoT || yDoH) && gEnc:
		return zoneYandexGoogle
	case yDoT:
		return zoneYandexDoT
	case yDoH:
		return zoneYandexDoH
	case gEnc:
		return zoneGoogle
	default:
		return zoneNone
	}
}

func analyzeForeign(eps []keenetic.DNSEndpoint, ok bool) (verdict string, providers []string, lookupHost string) {
	if !ok {
		return foreignUnknown, nil, ""
	}
	provSet := make(map[string]bool)
	var hasGlobal, hasYandex, hasEncCF, hasEncCustom, hasEncOther, hasPlain bool
	var cfHost, encHost, anyHost string
	for _, ep := range eps {
		if ep.Zone != "" || ep.NDMSName != "" {
			continue
		}
		hasGlobal = true
		prov := endpointProvider(ep)
		provSet[prov] = true
		h := endpointLookupHost(ep)
		if anyHost == "" && h != "" {
			anyHost = h
		}
		encrypted := ep.Type == "dot" || ep.Type == "doh" || ep.Type == "doq"
		if prov == "yandex" {
			hasYandex = true
		}
		if encrypted {
			if encHost == "" && h != "" {
				encHost = h
			}
			switch prov {
			case "cloudflare":
				hasEncCF = true
				if cfHost == "" && h != "" {
					cfHost = h
				}
			case "custom":
				hasEncCustom = true
			default:
				hasEncOther = true
			}
		} else if ep.Type == "plain" {
			hasPlain = true
		}
	}
	providers = sortedKeys(provSet)
	switch {
	case cfHost != "":
		lookupHost = cfHost
	case encHost != "":
		lookupHost = encHost
	default:
		lookupHost = anyHost
	}
	switch {
	case !hasGlobal:
		verdict = foreignNone
	case hasYandex:
		verdict = foreignRUResolver
	case hasEncCF:
		verdict = foreignCloudflare
	case hasEncCustom:
		verdict = foreignCustom
	case hasEncOther:
		verdict = foreignOther
	case hasPlain:
		verdict = foreignPlainISP
	default:
		verdict = foreignNone
	}
	return verdict, providers, lookupHost
}

func analyzeForeignHRDNSGroups(eps []keenetic.DNSEndpoint, groups []hrdns.GroupSummary) (verdict string, providers []string, lookupHost string) {
	provSet := map[string]bool{}
	var hasEncCF, hasEncCustom, hasEncOther bool
	var cfHost, encHost string
	for _, ep := range eps {
		if ep.Zone != "" || ep.NDMSName == "" {
			continue
		}
		if ep.Type != "dot" && ep.Type != "doh" && ep.Type != "doq" {
			continue
		}
		prov := endpointProvider(ep)
		if prov == "" || prov == "yandex" {
			continue
		}
		provSet[prov] = true
		h := endpointLookupHost(ep)
		if encHost == "" && h != "" {
			encHost = h
		}
		switch prov {
		case "cloudflare":
			hasEncCF = true
			if cfHost == "" && h != "" {
				cfHost = h
			}
		case "custom":
			hasEncCustom = true
		default:
			hasEncOther = true
		}
	}
	for _, g := range groups {
		if g.Transport == "plain" || g.Transport == "" {
			continue
		}
		for _, prov := range g.Providers {
			if prov == "" || prov == "yandex" {
				continue
			}
			provSet[prov] = true
			switch prov {
			case "cloudflare":
				hasEncCF = true
			case "custom":
				hasEncCustom = true
			default:
				hasEncOther = true
			}
		}
	}
	if len(provSet) == 0 {
		return "", nil, ""
	}
	switch {
	case hasEncCF:
		verdict = foreignCloudflare
		lookupHost = cfHost
	case hasEncCustom:
		verdict = foreignCustom
		lookupHost = encHost
	case hasEncOther:
		verdict = foreignOther
		lookupHost = encHost
	default:
		return "", nil, ""
	}
	return verdict, sortedKeys(provSet), lookupHost
}

func collectVPNDNS(eps []keenetic.DNSEndpoint, ok bool, groups []hrdns.GroupSummary) []VPNDNSItem {
	if !ok {
		return nil
	}
	var out []VPNDNSItem
	type ifaceKey struct {
		iface     string
		transport string
	}
	seen := make(map[ifaceKey]int)
	for _, ep := range eps {
		if ep.NDMSName == "" {
			continue
		}
		prov := endpointProvider(ep)
		k := ifaceKey{iface: ep.NDMSName, transport: ep.Type}
		if idx, exists := seen[k]; exists {
			if !slices.Contains(out[idx].Providers, prov) {
				out[idx].Providers = append(out[idx].Providers, prov)
				sort.Strings(out[idx].Providers)
			}
			continue
		}
		seen[k] = len(out)
		out = append(out, VPNDNSItem{
			Scope:     "vpn",
			Iface:     ep.NDMSName,
			Transport: ep.Type,
			Providers: []string{prov},
		})
	}
	for _, g := range groups {
		out = append(out, VPNDNSItem{
			Scope:     "group",
			Name:      g.Name,
			Iface:     g.Interface,
			Transport: g.Transport,
			Providers: slices.Clone(g.Providers),
			Domains:   g.Domains,
		})
	}
	return out
}

func (c *DNSSplit) resolveProbe(ctx context.Context) string {
	if c.Resolve == nil || c.Canary == "" {
		return "unknown"
	}
	ctx, cancel := context.WithTimeout(ctx, c.probeTimeout())
	defer cancel()
	addrs, err := c.Resolve(ctx, localResolver, c.Canary)
	if err != nil || len(addrs) == 0 {
		return "fail"
	}
	return "ok"
}

func (c *DNSSplit) routeVerdictFor(ctx context.Context, host string) (verdict, tunnel string) {
	if c.RouteLookup == nil || strings.TrimSpace(host) == "" {
		return "unknown", ""
	}
	ctx, cancel := context.WithTimeout(ctx, c.probeTimeout())
	defer cancel()
	res, err := c.RouteLookup(ctx, host)
	if err != nil || res.Verdict == "" {
		return "unknown", ""
	}
	name := res.TunnelName
	if name == "" {
		name = res.TunnelID
	}
	return res.Verdict, name
}

func endpointProvider(ep keenetic.DNSEndpoint) string {
	return dnsref.IdentifyProvider(ep.Host, ep.SNI, ep.URL)
}

func endpointLookupHost(ep keenetic.DNSEndpoint) string {
	if ep.URL != "" {
		if h := splitDoHHost(ep.URL); h != "" {
			return h
		}
	}
	if sni := splitNormHost(ep.SNI); sni != "" {
		return sni
	}
	return splitNormHost(ep.Host)
}

func sortedKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		if k != "" {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func splitNormHost(s string) string {
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(s)), ".")
}

func splitDoHHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return splitNormHost(u.Hostname())
}
