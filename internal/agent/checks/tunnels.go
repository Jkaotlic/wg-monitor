package checks

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

const (
	defaultHandshakeMaxAge = 180 * time.Second
	maxHandshakeFutureSkew = 2 * time.Minute
	tunnelCheckPrefix      = "tunnel_"
)

// TunnelsCheck emits one wire.Check per tunnel from awg-manager
// /api/tunnels/all and /api/pingcheck/status. Per-tunnel check_name is
// "tunnel_<tunnelId>" e.g. "tunnel_awg11" — that's the FSM key.
//
// HandshakeMaxAge: if non-zero, overrides the default 180s threshold for
// "stale handshake" failure. Tunnels with type != "awg"/"wg" are ignored.
type TunnelsCheck struct {
	Client          *awgmgr.Client
	HandshakeMaxAge time.Duration
	// AwgmDownSince -- открытая серия неудач пингчека awg-manager
	// (pingruns.Tracker.DownSince, v0.47). nil -- без пометки.
	AwgmDownSince func(tunnelID string) (time.Time, bool)
	// Grace -- память обходов для окна терпимости (RunGrace). nil -- без
	// окна: остановленному туннелю правила не засчитываются.
	Grace *RunGrace
	// Confirm independently verifies suspect probes. nil keeps legacy behavior
	// for older integrations; production wires ConfirmTunnel explicitly.
	Confirm func(context.Context, awgmgr.Tunnel) []TunnelProbeResult
	Traffic *TunnelTrafficHistory
}

// defaultRunGraceWindow -- окно терпимости, когда интервал отчётов не задан.
const defaultRunGraceWindow = 2 * time.Minute

// RunGrace -- окно терпимости на разовый перезапуск VPN-туннеля (ping-check,
// смена конфига): туннель, работавший не дольше Window назад, для правил
// считается работающим. Без окна такой отчёт давал «трафик напрямую» и
// глушил падение как у неиспользуемого туннеля (fleet-audit 15.09).
//
// Окно меряется временем, а не числом прогонов: при флапе интерфейса
// хук-отчёты идут раз в 10-20 с, и окно «на два прогона» кончалось бы посреди
// того же перезапуска. Общая на все прогоны проверки; безопасна для
// параллельного вызова.
type RunGrace struct {
	// Window -- ширина окна; агент ставит два интервала плановых отчётов.
	// 0 -- defaultRunGraceWindow.
	Window time.Duration
	// Now -- часы (тесты подменяют); nil -- time.Now.
	Now func() time.Time

	mu         sync.Mutex
	lastUsable map[string]time.Time
}

// Observe отмечает очередной прогон и возвращает туннели в окне терпимости:
// включённые, сейчас не работающие, но работавшие не дольше Window назад.
// Выключенный в настройках туннель окна не получает -- это решение человека,
// а не перезапуск.
func (g *RunGrace) Observe(tunnels []awgmgr.Tunnel) map[string]bool {
	if g == nil {
		return nil
	}
	now := time.Now()
	if g.Now != nil {
		now = g.Now()
	}
	window := g.Window
	if window <= 0 {
		window = defaultRunGraceWindow
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.lastUsable == nil {
		g.lastUsable = map[string]time.Time{}
	}
	present := make(map[string]bool, len(tunnels))
	out := map[string]bool{}
	for _, tu := range tunnels {
		present[tu.ID] = true
		if tunnelRouteFallbackUsable(tu) {
			g.lastUsable[tu.ID] = now
			continue
		}
		if !tu.Enabled {
			delete(g.lastUsable, tu.ID)
			continue
		}
		if last, ok := g.lastUsable[tu.ID]; ok && now.Sub(last) <= window {
			out[tu.ID] = true
		}
	}
	for id := range g.lastUsable {
		if !present[id] {
			delete(g.lastUsable, id)
		}
	}
	return out
}

func (t TunnelsCheck) Group() string { return "tunnels" }

func (t TunnelsCheck) Run(ctx context.Context, _ Deps) []wire.Check {
	start := time.Now()
	maxAge := t.HandshakeMaxAge
	if maxAge <= 0 {
		maxAge = defaultHandshakeMaxAge
	}

	tunnels, err := t.Client.TunnelsAll(ctx)
	if err != nil {
		return []wire.Check{Fail("tunnels", start, err.Error(), nil)}
	}
	// Вопросы о связи (v0.65) идут параллельно со всем обходом, а их ответы
	// дописываются в самом конце: у мёртвого туннеля awg-manager отвечает
	// долго, и ждать его до вердиктов значило бы оставить ленивым запросам
	// (политики доступа в evalTunnel) секунду срока. Ревью v0.65: так у
	// мёртвого звена политики fail становился unverified и тревога глохла.
	// Вердикт не зависит от проверки связи ни данными, ни сроком.
	connCh := make(chan map[string]awgmConn, 1)
	go func() { connCh <- collectAwgmConn(ctx, t.Client, tunnels.Tunnels) }()

	// Index ping-status per tunnelId. If pingcheck/status fails, we still
	// emit checks based on tunnels/all — pingCheck data degrades, not blocks.
	pcByID := map[string]awgmgr.PingCheckTunnel{}
	if pc, perr := t.Client.PingCheckStatus(ctx); perr == nil {
		for _, p := range pc.Tunnels {
			pcByID[p.TunnelID] = p
		}
	}

	// Best-effort: tally per-iface route counts so HARD alerts can show
	// the blast radius ("this tunnel carries N DNS rules"). Fall-through
	// HR-Neo rules (routes=nil, hydraroute backend) are credited to the
	// default-route tunnel — mirrors what RouteRebind would migrate.
	// An incomplete inventory must never be treated as zero routes.
	//
	// activeDefaultID names the tunnel awg-manager actually routes default
	// traffic through (settings.download.routeTag). Several tunnels can each
	// carry defaultRoute=true; without this we'd credit the fall-through blast
	// radius to the first-listed default, which may not be the live egress.
	// Best-effort: on any Settings error we pass "" and keep the legacy
	// first-defaultRoute heuristic.
	activeDefaultID := ""
	if s, serr := t.Client.Settings(ctx); serr == nil {
		activeDefaultID = s.ActiveDefaultTunnelID()
	}
	graced := t.Grace.Observe(tunnels.Tunnels)
	routeCounts := tallyRouteCounts(ctx, t.Client, tunnels.Tunnels, activeDefaultID, graced)

	// Матрица задержек -- один запрос на весь обход: снимок общий для всех
	// линий. Эндпоинт появился в awg-manager 2.18, на старых роутерах его
	// нет, и это деградация данных, а не поломка проверки: линия без
	// задержки остаётся линией.
	matrix, merr := t.Client.MonitoringMatrix(ctx)
	if merr != nil {
		matrix = nil
	}

	carrier := newTunnelCarrierLookup(ctx, t.Client, activeDefaultID)
	probeBlind := matrixTargetDown(matrix, tunnels.Tunnels, maxAge, time.Now())

	out := make([]wire.Check, 0, len(tunnels.Tunnels)+1)
	// Synthetic "tunnels" check tracks awg-manager TunnelsAll endpoint health.
	// On error (above) we emit "tunnels=fail"; on success here we emit
	// "tunnels=ok" so the FSM can transition out of HARD when awg-manager
	// recovers — without this, an old "tunnels=fail" incident has no recovery
	// path because the success branch only emits per-tunnel checks.
	enabledCount := 0
	// "direct" is explicit. Any other routeTag must resolve to a row the
	// screen will receive, or a missing VPN would be reported as direct WAN.
	screenDefault := ""
	if activeDefaultID == wire.DefaultEgressDirect {
		screenDefault = activeDefaultID
	}
	for _, tu := range tunnels.Tunnels {
		if tu.ID == activeDefaultID && tunnelTypeChecked(tu) {
			screenDefault = activeDefaultID
		}
		if tu.Enabled {
			enabledCount++
		}
	}
	out = append(out, OK("tunnels", start, map[string]any{
		"tunnel_count":         len(tunnels.Tunnels),
		"tunnel_count_enabled": enabledCount,
	}))
	for _, tu := range tunnels.Tunnels {
		if !tunnelTypeChecked(tu) {
			continue
		}
		rc := routeCounts[tu.InterfaceName]
		// nil -- списки правил не прочитались: ноль у туннеля тогда значит
		// «не знаем», а не «правил нет».
		rc.Unknown = rc.Unknown || routeCounts == nil
		chk := evalTunnel(tu, pcByID[tu.ID], rc, start, maxAge, screenDefault, matrix, carrier, probeBlind)
		if graced[tu.ID] && chk.Details != nil {
			// Остановлен недавно: правила за ним сохранены окном терпимости.
			chk.Details["run_grace"] = true
		}
		out = append(out, chk)
	}
	annotateAwgmDown(out, t.AwgmDownSince)
	t.Traffic.Annotate(out, tunnels.Tunnels, time.Now())
	confirmSuspectTunnels(ctx, out, tunnels.Tunnels, t.Confirm)
	annotateKernelUnsupported(ctx, out, tunnels.Tunnels, t.Client)
	annotateAwgmConns(out, tunnels.Tunnels, <-connCh)
	return out
}

// annotateKernelUnsupported marks failing enabled kernel-backend tunnels when
// the router reports nativewg / missing amneziawg.ko on KeeneticOS 5.
// SystemInfo is fetched lazily at most once per tick.
func annotateKernelUnsupported(ctx context.Context, checks []wire.Check, tunnels []awgmgr.Tunnel, c *awgmgr.Client) {
	if c == nil {
		return
	}
	byID := make(map[string]awgmgr.Tunnel, len(tunnels))
	for _, tu := range tunnels {
		byID[tu.ID] = tu
	}
	checked := false
	unsupported := false
	for i := range checks {
		if checks[i].Status != "fail" || !strings.HasPrefix(checks[i].Name, tunnelCheckPrefix) {
			continue
		}
		id := strings.TrimPrefix(checks[i].Name, tunnelCheckPrefix)
		tu, ok := byID[id]
		if !ok || !tu.Enabled || !strings.EqualFold(tu.Backend, "kernel") {
			continue
		}
		if tu.Status != "disabled" && tu.Status != "broken" && tu.Status != "needs_start" {
			continue
		}
		if !checked {
			checked = true
			if info, err := c.SystemInfo(ctx); err == nil && info != nil {
				unsupported = strings.EqualFold(info.ActiveBackend, "nativewg") ||
					(info.IsOS5 && !info.KernelModuleLoaded && !info.KernelModuleExists)
			}
		}
		if unsupported {
			if checks[i].Details == nil {
				checks[i].Details = map[string]any{}
			}
			checks[i].Details["kernel_backend_unsupported"] = true
			checks[i].Details["recommended_backend"] = "nativewg"
			if def, _ := checks[i].Details["default_egress"].(bool); def {
				checks[i].Details["default_egress_broken"] = true
			} else if isDef, _ := checks[i].Details["is_active_default"].(bool); isDef {
				checks[i].Details["default_egress_broken"] = true
			}
		}
	}
}

// tunnelCarrierLookup -- несёт ли туннель трафик помимо правил маршрутизации:
// звено цепочки политики доступа или назначенный выход awg-manager
// (routeTag). Политики читаются лениво -- только когда туннель вот-вот
// «заглушат» как неиспользуемый. known=false -- не удалось узнать.
type tunnelCarrierLookup func(tu awgmgr.Tunnel) (carrier, known bool)

func newTunnelCarrierLookup(ctx context.Context, c *awgmgr.Client, activeDefaultID string) tunnelCarrierLookup {
	var (
		loaded  bool
		links   map[string]bool
		linksOK bool
	)
	return func(tu awgmgr.Tunnel) (bool, bool) {
		if activeDefaultID != "" && tu.ID == activeDefaultID {
			return true, true
		}
		if !loaded {
			loaded = true
			links, linksOK = accessPolicyLinks(ctx, c)
			if fircLinks, fircActive, fircOK := fircGroupLinks(ctx, c); fircActive {
				if !fircOK {
					linksOK = false
				} else {
					if links == nil {
						links = map[string]bool{}
					}
					for k := range fircLinks {
						links[k] = true
					}
				}
			}
		}
		if !linksOK {
			return false, false
		}
		for _, alias := range []string{tu.NDMSName, tu.InterfaceName, tu.ID} {
			if k := strings.ToLower(strings.TrimSpace(alias)); k != "" && links[k] {
				return true, true
			}
		}
		return false, true
	}
}

// fircGroupLinks returns interface names referenced by enabled AWGM Route
// (fircd) groups when fircd is active or selected on awg-manager 2.21+.
func fircGroupLinks(ctx context.Context, c *awgmgr.Client) (links map[string]bool, active bool, ok bool) {
	if c == nil {
		return nil, false, false
	}
	ar, err := c.AWGMRouteStatus(ctx)
	if err != nil || ar == nil || (!ar.IsActive() && !ar.IsEnabled()) {
		return nil, false, false
	}
	groups, err := c.FircGroups(ctx)
	if err != nil {
		return nil, true, false
	}
	out := map[string]bool{}
	for _, g := range groups {
		if !g.Enable {
			continue
		}
		for _, iface := range g.Interfaces {
			if k := strings.ToLower(strings.TrimSpace(iface)); k != "" {
				out[k] = true
			}
		}
	}
	return out, true, true
}

// accessPolicyLinks -- все имена звеньев цепочек политик доступа (в нижнем
// регистре). Старая сборка без ручки (404) -- цепочек нет, это известно.
// Любой другой сбой -- неизвестно.
func accessPolicyLinks(ctx context.Context, c *awgmgr.Client) (map[string]bool, bool) {
	policies, err := c.AccessPolicies(ctx)
	if err != nil {
		if awgmgr.IsEndpointMissing(err) {
			return map[string]bool{}, true
		}
		return nil, false
	}
	out := map[string]bool{}
	for _, p := range policies {
		for _, e := range p.Interfaces {
			if k := strings.ToLower(strings.TrimSpace(e.Name)); k != "" {
				out[k] = true
			}
		}
	}
	return out, true
}

// routeCounts is the per-iface tally embedded in tunnel_* check details.
// Zero value means "no rules attached" — the formatter omits the line.
type routeCounts struct {
	DNS    int // total DNS rules pointing at this iface (explicit + fall-through credit)
	DNSHR  int // subset of DNS that are HR-Neo (backend=hydraroute)
	Static int // static-IP rules pointing at this iface
	Client int // client-IP routing rules pointing at this iface
	// Unknown: the rule lists could not be read, so the zeros above are
	// ignorance, not "no rules attached".
	Unknown bool
}

// tallyRouteCounts queries DNS, static and client routes and returns counts
// per interface name (e.g. "nwg1"). Fall-through
// HR-Neo rules (routes=nil, hrPolicyName set) are credited to the policy carrier
// or default-route tunnel. Either DNS/static list failing returns nil. A
// client-routes error marks counts incomplete while retaining known counts.
// graced -- туннели в окне терпимости (RunGrace): для правил они всё ещё
// работают.
func tallyRouteCounts(ctx context.Context, c *awgmgr.Client, tunnels []awgmgr.Tunnel, activeDefaultID string, graced map[string]bool) map[string]routeCounts {
	dns, err := c.ListDNSRoutes(ctx)
	if err != nil {
		return nil
	}
	statics, err := c.ListStaticRoutes(ctx)
	if err != nil {
		return nil
	}
	clients, clientsErr := c.ListClientRoutes(ctx)
	ifaceByAlias := make(map[string]string, len(tunnels)*3)
	out := map[string]routeCounts{}
	for _, tu := range tunnels {
		if clientsErr != nil {
			out[tu.InterfaceName] = routeCounts{Unknown: true}
		}
		if tu.InterfaceName == "" {
			continue
		}
		for _, alias := range []string{tu.InterfaceName, tu.ID, tu.NDMSName} {
			if k := strings.ToLower(strings.TrimSpace(alias)); k != "" {
				ifaceByAlias[k] = tu.InterfaceName
			}
		}
	}
	defaultIface := resolveDefaultIface(tunnels, activeDefaultID, graced)
	policyCarrier := newPolicyCarrierLookup(ctx, c, tunnels)
	bump := func(target string, dns, hr, stat, client int) {
		target = strings.TrimSpace(target)
		if target == "" {
			return
		}
		if mapped, ok := ifaceByAlias[strings.ToLower(target)]; ok {
			target = mapped
		}
		c := out[target]
		c.DNS += dns
		c.DNSHR += hr
		c.Static += stat
		c.Client += client
		out[target] = c
	}
	for _, r := range dns {
		if !r.Enabled {
			continue
		}
		isHR := strings.EqualFold(r.Backend, "hydraroute")
		hr := 0
		if isHR {
			hr = 1
		}
		if len(r.Routes) > 0 {
			// Credit primary route only — mirrors route_status.buildRouteSnapshot.
			// awg-mgr 2.8.1+ introduced automatic failover where a rule can
			// list a backup route after the primary. The blast-radius signal
			// we want here is "if THIS iface dies, how many rules are
			// initially affected?", which is the primary route's count. A
			// follow-up could track failover separately.
			bump(firstNonEmptyTunnel(r.Routes[0].Interface, r.Routes[0].TunnelID), 1, hr, 0, 0)
			continue
		}
		// Fall-through HR-Neo rule → follows its policy: credited to the chain's
		// live link. Первый заявивший основной маршрут тут не ответ: после увода
		// трафика правила оставались бы за мёртвым туннелем, и экран звал бы живой
		// обход аварией (контур S13). Цепочку не узнать -- прежнее правило.
		if isHR && r.HRPolicyName != "" {
			if iface, ok := policyCarrier(r.HRPolicyName); ok {
				bump(iface, 1, 1, 0, 0)
			} else if defaultIface != "" {
				bump(defaultIface, 1, 1, 0, 0)
			}
		}
	}
	for _, r := range statics {
		if !r.Enabled {
			continue
		}
		bump(r.TunnelID, 0, 0, 1, 0)
	}
	for _, r := range clients {
		if !r.Enabled {
			continue
		}
		bump(r.TunnelID, 0, 0, 0, 1)
	}
	return out
}

// newPolicyCarrierLookup -- интерфейс VPN-туннеля, на котором сейчас держится
// политика: первое поднятое звено её цепочки. Политики читаются лениво -- только
// когда встретилось правило на политике, и один раз на обход. ok=false -- не знаем:
// политики не прочитались, такой нет, живого звена нет. Живое звено мимо VPN (WAN)
// -- ok с пустым интерфейсом: правила ведут не в туннель, приписывать некому.
func newPolicyCarrierLookup(ctx context.Context, c *awgmgr.Client, tunnels []awgmgr.Tunnel) func(policy string) (string, bool) {
	var (
		loaded   bool
		policies []awgmgr.AccessPolicy
		up       map[string]bool
	)
	return func(policy string) (string, bool) {
		if !loaded {
			loaded = true
			ps, err := c.AccessPolicies(ctx)
			if err != nil {
				return "", false
			}
			ifaces, err := c.PolicyInterfaces(ctx)
			if err != nil {
				return "", false
			}
			policies, up = ps, make(map[string]bool, len(ifaces))
			for _, i := range ifaces {
				up[strings.ToLower(strings.TrimSpace(i.Name))] = i.Up
			}
		}
		for _, p := range policies {
			if !strings.EqualFold(strings.TrimSpace(p.Name), strings.TrimSpace(policy)) {
				continue
			}
			links := append([]awgmgr.AccessPolicyInterface(nil), p.Interfaces...)
			sort.SliceStable(links, func(i, j int) bool { return links[i].Order < links[j].Order })
			for _, l := range links {
				if !up[strings.ToLower(strings.TrimSpace(l.Name))] {
					continue
				}
				return policyLinkIface(l, tunnels), true
			}
		}
		return "", false
	}
}

// policyLinkIface -- интерфейс туннеля звена: у nativewg звено называется
// NDMS-именем, у opkg-туннеля NDMS-имени нет, и связь идёт по интерфейсу или метке.
func policyLinkIface(l awgmgr.AccessPolicyInterface, tunnels []awgmgr.Tunnel) string {
	for _, tu := range tunnels {
		if strings.EqualFold(l.Name, tu.NDMSName) || strings.EqualFold(l.Name, tu.InterfaceName) || (l.Label != "" && l.Label == tu.Name) {
			return tu.InterfaceName
		}
	}
	return ""
}

// resolveDefaultIface returns the interface of the tunnel awg-manager actually
// routes default / HR-Neo-fall-through traffic through. When awg-manager reports
// an authoritative default via settings.download.routeTag (activeDefaultID), that
// tunnel wins — several tunnels can each carry defaultRoute=true, but only one is
// the live egress. Falls back to the first usable defaultRoute=true tunnel when
// the authoritative id is unknown or doesn't resolve to a usable tunnel. The
// usable gate (vs. plain enabled) keeps a starting/stopped default from absorbing
// fall-through credit it isn't yet carrying.
func resolveDefaultIface(tunnels []awgmgr.Tunnel, activeDefaultID string, graced map[string]bool) string {
	usable := func(tu awgmgr.Tunnel) bool {
		return tunnelRouteFallbackUsable(tu) || (graced[tu.ID] && strings.TrimSpace(tu.InterfaceName) != "")
	}
	// Назначенный выход (routeTag) выигрывает и в окне терпимости, даже у
	// работающего соседа с основным маршрутом: awg-manager шлёт трафик туда,
	// перезапускается он или нет.
	if activeDefaultID != "" {
		for _, tu := range tunnels {
			if tu.ID == activeDefaultID && usable(tu) {
				return tu.InterfaceName
			}
		}
	}
	// Назначенного нет: работающий заявивший основной маршрут важнее того,
	// что в окне терпимости.
	for _, tu := range tunnels {
		if tu.DefaultRoute && tunnelRouteFallbackUsable(tu) {
			return tu.InterfaceName
		}
	}
	for _, tu := range tunnels {
		if tu.DefaultRoute && usable(tu) {
			return tu.InterfaceName
		}
	}
	return ""
}

// evalTunnel renders one tunnel_<id> check. activeDefaultID is the tunnel
// awg-manager actually routes default traffic through (settings.download.routeTag),
// or "" when awg-manager wouldn't tell us. It is NOT the same as the tunnel's own
// defaultRoute flag: several tunnels can each claim defaultRoute=true while only
// one is the live egress, so consumers get both `is_active_default` (the answer)
// and `active_default_known` (whether there IS an answer) rather than being left
// to guess from intent.
//
// probeBlind -- цель пробы лежит (matrixTargetDown): матрица в этом обходе ни
// подтвердить, ни опровергнуть ничего не может.
func evalTunnel(tu awgmgr.Tunnel, pc awgmgr.PingCheckTunnel, rc routeCounts, start time.Time, maxAge time.Duration, activeDefaultID string, matrix *awgmgr.MonitoringMatrix, carrier tunnelCarrierLookup, probeBlind bool) wire.Check {
	name := tunnelCheckPrefix + tu.ID
	details := map[string]any{
		"tunnel_id":            tu.ID,
		"tunnel_name":          tu.Name,
		"interface":            tu.InterfaceName,
		"ndms_name":            tu.NDMSName,
		"endpoint":             tu.Endpoint,
		"address":              tu.Address,
		"isp_interface":        tu.ResolvedISPInterface,
		"backend":              tu.Backend,
		"awg_version":          tu.AWGVersion,
		"mtu":                  tu.MTU,
		"status":               tu.Status,
		"enabled":              tu.Enabled,
		"default_route_intent": tu.DefaultRoute,
		"active_default_known": activeDefaultID != "",
		"is_active_default":    activeDefaultID != "" && tu.ID == activeDefaultID,
		"address_conflict":     tu.HasAddressConflict,
		"rx_bytes":             tu.RxBytes,
		"tx_bytes":             tu.TxBytes,
	}
	if activeDefaultID != "" && tu.ID == activeDefaultID {
		details["default_egress"] = true
		if !tu.Enabled || tu.Status == "disabled" || tu.Status == "broken" {
			details["default_egress_broken"] = true
		}
	}
	if tu.Type != "" {
		details["tunnel_type"] = tu.Type
	}
	if t := tu.LastHandshake.Time(); t != nil {
		details["last_handshake"] = t.UTC().Format(time.RFC3339)
		details["handshake_age_sec"] = int(time.Since(*t).Seconds())
	}
	if t := tu.StartedAt.Time(); t != nil {
		details["started_at"] = t.UTC().Format(time.RFC3339)
	}
	if rc.DNS > 0 || rc.Static > 0 || rc.Client > 0 {
		details["routes_dns"] = rc.DNS
		details["routes_dns_hr"] = rc.DNSHR
		details["routes_static"] = rc.Static
		if rc.Client > 0 {
			details["routes_client"] = rc.Client
		}
	}
	// Задержка из матрицы -- ЧЕРЕЗ туннель, в отличие от ping-check, который
	// с целью вроде 8.8.8.8 меряет аплинк. Кладётся рядом, а не вместо:
	// измерения разные, и подменять одно другим значило бы потерять оба.
	// Ключа нет вовсе, когда данных нет: пустое значение хуже отсутствия --
	// ноль на экране читается как «мгновенно».
	if matrix != nil {
		now := time.Now()
		if ms, observed := matrix.BestLatency(tu.ID, now.Add(-matrixFreshWindow), now.Add(maxHandshakeFutureSkew)); !observed.IsZero() {
			details["matrix_latency_ms"] = ms
			details["matrix_updated_at"] = observed.UTC().Format(time.RFC3339Nano)
		}
	}

	// pingCheck data: prefer the dedicated /api/pingcheck/status (richer)
	// over the brief object embedded in /api/tunnels/all.
	if pc.TunnelID != "" {
		details["ping_check_status"] = pc.Status
		details["ping_check_method"] = pc.Method
		details["ping_check_fail_count"] = pc.FailCount
		if pc.SuccessCount != nil {
			details["ping_check_success_count"] = *pc.SuccessCount
		}
		details["ping_check_fail_threshold"] = pc.FailThreshold
		details["ping_check_restart_count"] = pc.RestartCount
		details["ping_check_last_latency_ms"] = pc.LastLatency
	} else {
		details["ping_check_status"] = tu.PingCheck.Status
		details["ping_check_fail_count"] = tu.PingCheck.FailCount
		details["ping_check_fail_threshold"] = tu.PingCheck.FailThreshold
		details["ping_check_restart_count"] = tu.PingCheck.RestartCount
	}

	// A tunnel that's `enabled=false` in the router config is a deliberate
	// admin choice, not a failure. Don't drag it through the FSM as HARD —
	// no handshake / no pingCheck are *expected* when disabled. Mark OK with
	// a `note` so the renderer can still show "выключен" if anyone looks.
	if !tu.Enabled {
		details["note"] = "tunnel disabled in config"
		return OK(name, start, details)
	}

	reasons := tunnelFailReasons(tu, pc, maxAge)
	// Свежий ответ матрицы снимает единственную претензию «рукопожатие
	// устарело»: линия, ответившая минуту назад, живая. Остальные причины
	// (статус не running, конфликт адресов, провал pingCheck) матрица не
	// отменяет -- они про саму линию, а не про её простой.
	if matrixSaysAlive(matrix, tu.ID, time.Now()) {
		kept := dropStaleHandshakeReason(reasons)
		// Пометка -- только если простой и правда был: иначе она стояла и у
		// несущего со свежим обменом ключами (контур S2).
		if len(kept) == 0 && len(reasons) > 0 {
			details["note"] = "обмен ключами устарел от простоя, но VPN-туннель отвечает на пробу"
		}
		reasons = kept
	}
	// Обратное тоже верно: свежий обмен ключами ещё не значит, что трафик
	// идёт. Удалённая сторона может отвечать на обмен, а данные при этом
	// теряются (workrouter 18.09: nl21 «ок» каждые три минуты, пока
	// awg-manager писал «нет связи»). Матрица -- активная проба через туннель,
	// и её провал при живом соседе перевешивает свежесть обмена.
	// A failed own target is evidence worth independently checking even when
	// every neighbor fails (including a router with only one tunnel). The
	// legacy verdict below still requires a healthy neighbor; confirmation
	// resolves that ambiguity without depending on that same target again.
	if matrixHasFailedOwnTargets(matrix, tu.ID, time.Now()) {
		details["matrix_ok"] = false
	}
	if matrixSaysDead(matrix, tu.ID, time.Now()) {
		details["matrix_ok"] = false
		reasons = append(reasons, probeFailedReason)
	}
	if len(reasons) == 0 {
		return OK(name, start, details)
	}
	// Единственная претензия -- простой, а проба не отвечает ни у кого: старое
	// рукопожатие не доказывает отказ, молчащая проба его не опровергает.
	// Туннель не виноват, но и живым его назвать нечем -- контур S3: тревога
	// «точно лежит» на резервах, пока лежит цель пробы.
	if probeBlind && len(dropStaleHandshakeReason(reasons)) == 0 {
		details["unverified_problems"] = strings.Join(reasons, "; ")
		return Unverified(name, start, "проба не отвечает ни через один VPN-туннель: простой нечем отличить от отказа", details)
	}
	if suppressUnusedTunnelFailure(tu, pc, rc, reasons) {
		switch used, known := tunnelCarrierVerdict(tu, carrier); {
		case !known:
			// Ревью CHK-01: политики не прочитались -- несёт ли туннель
			// трафик, неизвестно. Одна ошибка чтения не роняет туннель в
			// fail: ok + unverified с причиной и настоящими претензиями.
			details["unverified_problems"] = strings.Join(reasons, "; ")
			return Unverified(name, start, "access policies unreadable: cannot tell whether this rule-less tunnel carries traffic", details)
		case !used:
			details["note"] = wire.UnusedTunnelNote
			return OK(name, start, details)
		}
	}
	return Fail(name, start, strings.Join(reasons, "; "), details)
}

// tunnelCarrierVerdict -- CHK-01: туннель без правил всё равно может нести
// трафик (звено политики, назначенный выход). known=false -- политики не
// прочитались.
func tunnelCarrierVerdict(tu awgmgr.Tunnel, carrier tunnelCarrierLookup) (used, known bool) {
	if carrier == nil {
		return false, true
	}
	return carrier(tu)
}

// dropStaleHandshakeReason убирает из причин только «рукопожатие устарело».
func dropStaleHandshakeReason(reasons []string) []string {
	out := reasons[:0:0]
	for _, r := range reasons {
		if strings.HasPrefix(r, "handshake stale") {
			continue
		}
		out = append(out, r)
	}
	return out
}

func tunnelRouteFallbackUsable(tu awgmgr.Tunnel) bool {
	if !tu.Enabled || strings.TrimSpace(tu.InterfaceName) == "" {
		return false
	}
	status := strings.ToLower(strings.TrimSpace(firstNonEmptyTunnel(tu.Status, tu.State)))
	return status == "" || status == "running" || status == "connected"
}

func suppressUnusedTunnelFailure(tu awgmgr.Tunnel, pc awgmgr.PingCheckTunnel, rc routeCounts, reasons []string) bool {
	// «Туннель без правил» из непрочитанных списков не следует: глушить его
	// падение значило бы молча терять тревоги на роутере с большим списком.
	if rc.Unknown || rc.DNS != 0 || rc.Static != 0 || rc.Client != 0 {
		return false
	}
	if !pingCheckDisabled(tu, pc) {
		return false
	}
	for _, reason := range reasons {
		switch {
		case strings.HasPrefix(reason, "status="), strings.HasPrefix(reason, "no handshake"), strings.HasPrefix(reason, "handshake stale"), reason == probeFailedReason:
			continue
		default:
			return false
		}
	}
	return true
}

func pingCheckDisabled(tu awgmgr.Tunnel, pc awgmgr.PingCheckTunnel) bool {
	status := tu.PingCheck.Status
	if pc.TunnelID != "" {
		status = pc.Status
	}
	return strings.EqualFold(strings.TrimSpace(status), "disabled")
}

func firstNonEmptyTunnel(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// matrixSaysAlive -- матрица мониторинга awg-manager только что получила ответ
// ЧЕРЕЗ эту линию.
//
// WireGuard не делает рукопожатий без трафика: у исправной линии, которой
// сейчас не пользуются, оно стареет само по себе. Бьёт это ровно по резервным
// линиям -- они простаивают по определению, и объявлять их упавшими из-за
// возраста рукопожатия значит будить человека ради работающей линии.
//
// Матрица -- активная проба, а не косвенный признак: линия, ответившая
// минуту назад, живая, что бы ни говорил возраст рукопожатия.
func matrixSaysAlive(matrix *awgmgr.MonitoringMatrix, tunnelID string, now time.Time) bool {
	if matrix == nil {
		return false
	}
	// Устаревшая ячейка ничего не доказывает: она могла быть снята до
	// обрыва. Свежесть меряем по времени САМОЙ ячейки (CHK-05): общая
	// отметка матрицы свежа, пока обновляются соседи.
	for _, c := range matrix.Cells {
		if c.TunnelID == tunnelID && c.OK && matrixCellFresh(matrix, c, now) {
			return true
		}
	}
	return false
}

// matrixCellFresh -- ячейка снята не раньше matrixFreshWindow назад. Время
// ячейки (ts) главнее; нет ts -- общая отметка
// матрицы (updatedAt), как было до CHK-05.
func matrixCellFresh(matrix *awgmgr.MonitoringMatrix, c awgmgr.MatrixCell, now time.Time) bool {
	ts := c.ObservedAt(matrix.UpdatedAt)
	age := now.Sub(ts)
	return age >= -maxHandshakeFutureSkew && age <= matrixFreshWindow
}

// probeFailedReason -- причина отказа по матрице; её же узнаёт
// suppressUnusedTunnelFailure.
const probeFailedReason = "probe failed: awg-manager не получает ответа через VPN-туннель"

// matrixSaysDead -- свежая матрица пробовала эту линию, и ВСЕ её пробы
// провалились, а хотя бы одна проба через другой туннель прошла. Второе
// условие отделяет мёртвый туннель от недоступной цели пробы: если не
// отвечает никто, виноват не туннель, и свежий обмен ключами остаётся в силе.
func matrixSaysDead(matrix *awgmgr.MonitoringMatrix, tunnelID string, now time.Time) bool {
	if matrix == nil {
		return false
	}
	failedTargets := make(map[string]bool)
	healthyTargets := make(map[string]bool)
	for _, c := range matrix.Cells {
		// CHK-05: в счёт идут только свежие ячейки -- и свои, и соседей.
		if !matrixCellFresh(matrix, c, now) {
			continue
		}
		if c.TunnelID == tunnelID {
			if c.OK {
				return false
			}
			failedTargets[c.TargetID] = true
			continue
		}
		if c.OK && c.TunnelID != "" && c.TargetID != "" {
			healthyTargets[c.TargetID] = true
		}
	}
	for target := range failedTargets {
		if healthyTargets[target] {
			return true
		}
	}
	return false
}

func matrixHasFailedOwnTargets(matrix *awgmgr.MonitoringMatrix, tunnelID string, now time.Time) bool {
	if matrix == nil {
		return false
	}
	found := false
	for _, c := range matrix.Cells {
		if c.TunnelID != tunnelID || !matrixCellFresh(matrix, c, now) {
			continue
		}
		if c.OK {
			return false
		}
		found = true
	}
	return found
}

// matrixTargetDown -- свежие пробы есть, ни одна не прошла, а хотя бы один
// включённый туннель при этом обменивается ключами. Канал живой -- значит,
// молчит цель пробы, а не туннели. Рукопожатий нет ни у кого -- это уже не цель,
// а общая авария (пропал WAN), и тревоги остаются.
func matrixTargetDown(matrix *awgmgr.MonitoringMatrix, tunnels []awgmgr.Tunnel, maxAge time.Duration, now time.Time) bool {
	if matrix == nil {
		return false
	}
	probed := false
	for _, c := range matrix.Cells {
		if !matrixCellFresh(matrix, c, now) {
			continue
		}
		if c.OK {
			return false
		}
		probed = true
	}
	if !probed {
		return false
	}
	for _, tu := range tunnels {
		if !tu.Enabled || !tunnelExpectsHandshake(tu) {
			continue
		}
		if t := tu.LastHandshake.Time(); t != nil && now.Sub(*t) >= -maxHandshakeFutureSkew && now.Sub(*t) <= maxAge {
			return true
		}
	}
	return false
}

// matrixFreshWindow -- насколько свежей должна быть матрица, чтобы её ответу
// можно было верить как доказательству живости.
const matrixFreshWindow = 5 * time.Minute

func tunnelFailReasons(tu awgmgr.Tunnel, pc awgmgr.PingCheckTunnel, maxAge time.Duration) []string {
	var reasons []string
	if tu.Status != "" && tu.Status != "running" {
		reasons = append(reasons, fmt.Sprintf("status=%s", tu.Status))
	}
	if tu.HasAddressConflict {
		reasons = append(reasons, "address conflict on interface")
	}
	if tunnelExpectsHandshake(tu) {
		if t := tu.LastHandshake.Time(); t == nil {
			reasons = append(reasons, "no handshake ever")
		} else if age := time.Since(*t); age < -maxHandshakeFutureSkew {
			reasons = append(reasons, fmt.Sprintf("handshake timestamp in future (%ds)", int((-age).Seconds())))
		} else if age > maxAge {
			reasons = append(reasons, fmt.Sprintf("handshake stale (%ds > %ds)", int(age.Seconds()), int(maxAge.Seconds())))
		}
	}
	if pc.TunnelID != "" {
		if isPingCheckFailureStatus(pc.Status) {
			reasons = append(reasons, fmt.Sprintf("pingCheck=%s (fails %d/%d)", pc.Status, pc.FailCount, pc.FailThreshold))
		}
		// pc.RestartCount is the cumulative restart counter since awg-manager
		// boot, not a current-failure indicator. A live tunnel with a non-zero
		// restart history was previously kept HARD forever — log only via
		// Details (formatter renders it for context).
	} else if isPingCheckFailureStatus(tu.PingCheck.Status) {
		reasons = append(reasons, fmt.Sprintf("pingCheck=%s (fails %d/%d)", tu.PingCheck.Status, tu.PingCheck.FailCount, tu.PingCheck.FailThreshold))
	}
	return reasons
}

func isPingCheckFailureStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "dead", "down", "fail", "failed", "error", "unreachable":
		return true
	default:
		return false
	}
}

// annotateAwgmDown -- v0.47: у VPN-туннеля, который awg-manager уже признал
// упавшим, details несут время первой неудачи; тревога назовёт его «по
// awg-manager». Статус проверки это не меняет ни в какую сторону.
func annotateAwgmDown(out []wire.Check, since func(string) (time.Time, bool)) {
	if since == nil {
		return
	}
	for i := range out {
		id, ok := strings.CutPrefix(out[i].Name, tunnelCheckPrefix)
		if !ok || id == "" {
			continue
		}
		at, ok := since(id)
		if !ok {
			continue
		}
		if out[i].Details == nil {
			out[i].Details = map[string]any{}
		}
		out[i].Details["awgm_down_since"] = at.UTC().Format(time.RFC3339)
	}
}
