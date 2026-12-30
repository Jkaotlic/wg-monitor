package actions

import (
	"context"
	"fmt"
	"strings"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
)

const defaultHydraRoutePolicyName = "HydraRoute"

// hrNeoPolicyRoute builds an HR-Neo rule pinned to one interface.
//
// hrRouteMode is an enum: "policy" takes the binding from the named policy and
// ignores the rule's own interface fields, "interface" pins the rule itself.
// Setting mode="policy" AND a non-empty interface list — which is what this
// function used to do — is self-contradictory: the rule silently followed the
// policy instead of the requested tunnel.
//
// The pin goes into Routes, not into HRPolicyInterfaces: that is where
// awg-manager reads an interface-target rule from. The two fields of the entry
// are NOT the same namespace — `interface` is the kernel iface ("nwg1",
// "opkgtun11") while `tunnelId` is the stable bind id, exactly as the NDMS
// branch of route_add already sends it. HRPolicyName stays empty so nothing
// re-reads this rule as policy-bound.
//
// Geo tags are written the way awg-manager stores them on a live router
// (workrouter, 2026-10-27): geosite:* among the domains, geoip:* among the
// subnets, both in ManualDomains. A geoip tag in Domains is never expanded.
// Plain networks (203.0.113.0/24, a bare IP) go to the subnets the same way.
func hrNeoPolicyRoute(name string, targets []string, iface, bindID string) awgmgr.DNSRoute {
	var domains, subnets, manual []string
	for _, target := range targets {
		if kind, tag, ok := splitGeoTag(target); ok {
			target = kind + ":" + tag
			if kind == "geoip" {
				subnets = append(subnets, target)
				manual = append(manual, target)
				continue
			}
		} else if normalizeRouteTarget(target).Type == "cidr" {
			subnets = append(subnets, target)
			manual = append(manual, target)
			continue
		}
		domains = append(domains, target)
		manual = append(manual, target)
	}
	return awgmgr.DNSRoute{
		Name:          name,
		Domains:       domains,
		Subnets:       subnets,
		ManualDomains: manual,
		Enabled:       true,
		Backend:       "hydraroute",
		HRRouteMode:   "interface",
		Routes:        []awgmgr.DNSRouteEntry{{Interface: iface, TunnelID: bindID, Fallback: "auto"}},
	}
}

// addTunnelToHydraRoutePolicies makes a freshly imported tunnel reachable as a
// standby for the router's access policies.
//
// On the policy model (awg-manager 2.16+) the binding lives on the policy, so
// the change is a permit call per policy, not an edit of every rule. On older
// builds the legacy per-rule path below still applies.
//
// Two invariants carry over from the legacy implementation and must not be
// relaxed:
//
//   - a policy with an EMPTY chain is left alone. An empty chain means "follow
//     the global default"; appending into it would make the fresh tunnel that
//     policy's sole and therefore active interface, hijacking all of its
//     traffic the moment a config is imported.
//   - the new interface goes to the END of the chain (order = len(chain)), so
//     it is a fallback, never the active egress.
//
// And one invariant is new, because its absence WAS the defect: the chain is
// re-read after the write and the interface must be there. Reporting success
// without checking is what let this function silently do nothing for months.
// It takes the whole tunnel, not just its iface: the name /api/access-policies
// accepts is the NDMS one ("Wireguard0", "OpkgTun12"), and reaching it from a
// kernel iface ("nwg0") needs every alias the tunnel has.
func addTunnelToHydraRoutePolicies(ctx context.Context, c *awgmgr.Client, t awgmgr.Tunnel) (int, error) {
	iface := strings.TrimSpace(t.InterfaceName)
	if iface == "" {
		return 0, nil
	}
	policies, err := c.AccessPolicies(ctx)
	switch {
	case err != nil && awgmgr.IsEndpointMissing(err):
		// No such endpoint — a build old enough to keep the binding on the rule.
		return addIfaceToHydraRouteRules(ctx, c, iface)
	case err != nil:
		// The endpoint exists and the read failed. Falling back to the legacy
		// path here would edit rules whose binding no longer lives there and
		// report success for a tunnel that never entered routing.
		return 0, fmt.Errorf("routing/access-policies: %w", err)
	case len(policies) == 0:
		// Policy model present but nothing configured — nothing to permit into.
		return addIfaceToHydraRouteRules(ctx, c, iface)
	}
	polIfaces, err := c.PolicyInterfaces(ctx)
	if err != nil {
		return 0, fmt.Errorf("routing/policy-interfaces: %w", err)
	}
	resolver := newPolicyIfaceResolver(nil, polIfaces)
	permitName, ok := resolver.permitName(t.NDMSName, t.InterfaceName, t.Name, t.ID)
	if !ok {
		return 0, fmt.Errorf("access policies do not offer interface %q (the router lists %d policy interfaces)", iface, len(polIfaces))
	}
	// Только политики HydraRoute Neo (жалоба оператора 28.09.2026: выпуск
	// конфига дописывал туннель и в «RU» -- политику «российское напрямую»).
	// До этого цикл брал ЛЮБУЮ политику с непустой цепочкой, и имя функции
	// обещало больше, чем она соблюдала: ограничение «только HydraRoute»
	// жило лишь в старой ветке по правилам и потерялось при переходе на
	// модель политик.
	targets := hydraRoutePolicyTargets(ctx, c, policies)
	knownIfaces := make(map[string]bool, len(polIfaces))
	for _, pi := range polIfaces {
		if k := strings.ToLower(strings.TrimSpace(pi.Name)); k != "" {
			knownIfaces[k] = true
		}
	}
	changed := 0
	for _, p := range policies {
		if !targets[strings.ToLower(strings.TrimSpace(p.Name))] || policyChainHasInterface(p, permitName) {
			continue
		}
		if err := c.PermitPolicyInterface(ctx, p.Name, permitName, len(p.Interfaces)); err != nil {
			if !strings.Contains(strings.ToLower(err.Error()), "invalid order") {
				return changed, fmt.Errorf("access-policies/permit %s/%s: %w", p.Name, permitName, err)
			}
			pruned := pruneDeadOpkgTunPolicySlots(ctx, c, p, knownIfaces)
			if pruned == 0 {
				return changed, fmt.Errorf("access-policies/permit %s/%s: %w", p.Name, permitName, err)
			}
			order := len(p.Interfaces) - pruned
			if order < 0 {
				order = 0
			}
			if retryErr := c.PermitPolicyInterface(ctx, p.Name, permitName, order); retryErr != nil {
				return changed, fmt.Errorf("access-policies/permit %s/%s (after pruning %d dead OpkgTun slot(s)): %w", p.Name, permitName, pruned, retryErr)
			}
		}
		changed++
	}
	if changed == 0 {
		return 0, nil
	}
	// Перечитывать ОБЯЗАТЕЛЬНО мимо кэша NDMS. Обычный список политик
	// отдаётся кэшированным, и сразу после permit кэш ещё показывает цепочку
	// до записи: успешная привязка прочиталась бы как "интерфейс не появился",
	// а импортированный туннель был бы объявлен немаршрутизируемым. Не менять
	// на AccessPolicies -- этот отказ виден только против живого роутера.
	//
	// Но и наоборот: свежее чтение живёт в неймспейсе /api/access-policies
	// (?refresh=true есть только там), а сюда мы дошли, успешно прочитав
	// /api/routing/access-policies. Сборка, обслуживающая routing-путь и не
	// обслуживающая простой, ответит 404 именно на проверке -- и сработавший
	// permit был бы объявлен провалом, то есть ровно тем ложным отказом,
	// против которого свежее чтение и заведено. На отсутствие эндпоинта
	// откатываемся на кэшированный список: проверка кэшем слабее свежей
	// (устаревший ответ может дать ложный "интерфейс не появился"), но это
	// всё же настоящая проверка, и она лучше, чем рапорт об ошибке на успехе.
	// Любой другой отказ свежего чтения остаётся ошибкой: 500 не означает
	// "эндпоинта нет", и проверять постусловие в этот момент нечем.
	after, err := c.AccessPoliciesFresh(ctx)
	if err != nil && awgmgr.IsEndpointMissing(err) {
		after, err = c.AccessPolicies(ctx)
	}
	if err != nil {
		return changed, fmt.Errorf("verify access policies after permit: %w", err)
	}
	for _, p := range after {
		if len(p.Interfaces) == 0 || !targets[strings.ToLower(strings.TrimSpace(p.Name))] {
			continue
		}
		if !policyChainHasInterface(p, permitName) {
			return changed, fmt.Errorf("interface %q did not appear in policy %q after permit", permitName, p.Name)
		}
	}
	return changed, nil
}

// hydraRoutePolicyTargets -- политики, в которые свежий туннель встаёт
// резервом: ключ -- имя политики в нижнем регистре. Политика берётся, только
// если выполнены оба условия:
//
//   - её называет правило HydraRoute Neo, привязанное к политике (пустое
//     hrPolicyName -- политика по умолчанию «HydraRoute», как в route_status);
//   - в её цепочке уже стоит VPN-туннель awg-manager. Цепочка из одного
//     провайдера -- это обход наоборот («российское напрямую»), даже если
//     правило вроде geoip:ru ведёт именно в неё.
//
// Политика по умолчанию «HydraRoute» -- кандидат всегда, даже если её не
// называет ни одно правило: так вела себя и старая ветка по правилам
// (isHydraRoutePolicyRule), а цепочку-провайдера отсекает второе условие.
// Выключенное правило политику не называет. Пустая цепочка по-прежнему не
// трогается (см. addTunnelToHydraRoutePolicies).
//
// Откаты только сужают выбор: не прочитались правила -- кандидат одна
// политика по умолчанию; не прочитались туннели -- отличить провайдера от
// VPN нечем, и кандидатом тоже остаётся одна политика по умолчанию (иначе
// «RU», названная правилом geoip:ru, снова получила бы туннель -- ровно
// исходная жалоба).
func hydraRoutePolicyTargets(ctx context.Context, c *awgmgr.Client, policies []awgmgr.AccessPolicy) map[string]bool {
	names := map[string]bool{strings.ToLower(defaultHydraRoutePolicyName): true}
	if rules, err := c.ListDNSRoutes(ctx); err == nil {
		for _, r := range rules {
			if !r.Enabled || !isHydraRouteBackend(r) || len(r.Routes) > 0 || isDirectProviderHRNeoPolicy(r) {
				continue
			}
			names[strings.ToLower(strings.TrimSpace(nonEmptyString(r.HRPolicyName, defaultHydraRoutePolicyName)))] = true
		}
	}
	var tunnelIfaces map[string]bool
	if all, err := c.TunnelsAll(ctx); err == nil && all != nil {
		tunnelIfaces = map[string]bool{}
		for _, list := range [][]awgmgr.Tunnel{all.Tunnels, all.System, all.External} {
			for _, t := range list {
				for _, alias := range []string{t.InterfaceName, t.NDMSName} {
					if alias = strings.ToLower(strings.TrimSpace(alias)); alias != "" {
						tunnelIfaces[alias] = true
					}
				}
			}
		}
	}
	if tunnelIfaces == nil {
		names = map[string]bool{strings.ToLower(defaultHydraRoutePolicyName): true}
	}
	targets := map[string]bool{}
	for _, p := range policies {
		key := strings.ToLower(strings.TrimSpace(p.Name))
		if len(p.Interfaces) == 0 || !names[key] {
			continue
		}
		if tunnelIfaces != nil && !policyChainHasTunnel(p, tunnelIfaces) {
			continue
		}
		targets[key] = true
	}
	return targets
}

func policyChainHasTunnel(p awgmgr.AccessPolicy, tunnelIfaces map[string]bool) bool {
	for _, link := range p.Interfaces {
		if tunnelIfaces[strings.ToLower(strings.TrimSpace(link.Name))] {
			return true
		}
	}
	return false
}

func policyChainHasInterface(p awgmgr.AccessPolicy, iface string) bool {
	for _, existing := range p.Interfaces {
		if strings.EqualFold(strings.TrimSpace(existing.Name), iface) {
			return true
		}
	}
	return false
}

// pruneDeadOpkgTunPolicySlots removes stale OpkgTun* slots from a policy when
// KeeneticOS rejects adding a new interface because dead slots filled the order
// range (e.g. "invalid order: 3."). Existing interfaces (even temporarily
// down) and WAN interfaces are never touched.
func pruneDeadOpkgTunPolicySlots(ctx context.Context, c *awgmgr.Client, p awgmgr.AccessPolicy, knownIfaces map[string]bool) int {
	pruned := 0
	for _, link := range p.Interfaces {
		name := strings.TrimSpace(link.Name)
		lower := strings.ToLower(name)
		if !strings.HasPrefix(lower, "opkgtun") {
			continue
		}
		if knownIfaces[lower] {
			continue
		}
		if err := c.DenyPolicyInterface(ctx, p.Name, name); err == nil {
			pruned++
		}
	}
	return pruned
}

// addIfaceToHydraRouteRules is the legacy per-rule model: it edits every
// HR-Neo DNS rule directly. Runs when the router serves no access policies.
func addIfaceToHydraRouteRules(ctx context.Context, c *awgmgr.Client, iface string) (int, error) {
	iface = strings.TrimSpace(iface)
	if iface == "" {
		return 0, nil
	}
	all, err := c.ListDNSRoutes(ctx)
	if err != nil {
		return 0, fmt.Errorf("dns/list: %w", err)
	}
	changed := 0
	for _, rule := range all {
		if rule.ReadOnly || !isHydraRoutePolicyRule(rule) || routePolicyHasInterface(rule, iface) {
			continue
		}
		existing := cleanRoutePolicyInterfaces(rule.HRPolicyInterfaces)
		// Leave global-default policies (empty interface chain) untouched: they
		// follow the live default route, and appending into an empty list would
		// make the new tunnel their sole/active interface — hijacking all their
		// traffic onto a freshly imported tunnel. Only policies that already pin
		// an explicit chain get the new tunnel, where it lands as a fallback.
		if len(existing) == 0 {
			continue
		}
		updated := rule
		updated.HRPolicyInterfaces = append(existing, iface)
		if updated.HRPolicyName == "" {
			updated.HRPolicyName = defaultHydraRoutePolicyName
		}
		if updated.HRRouteMode == "" {
			updated.HRRouteMode = "policy"
		}
		if err := c.UpdateDNSRoute(ctx, updated); err != nil {
			return changed, fmt.Errorf("dns/update id=%s: %w", rule.ID, err)
		}
		changed++
	}
	return changed, nil
}

func isHydraRoutePolicyRule(rule awgmgr.DNSRoute) bool {
	if !strings.EqualFold(strings.TrimSpace(rule.Backend), "hydraroute") {
		return false
	}
	if len(rule.Routes) > 0 {
		return false
	}
	if isDirectProviderHRNeoPolicy(rule) {
		return false
	}
	policy := strings.TrimSpace(rule.HRPolicyName)
	return policy == "" || strings.EqualFold(policy, defaultHydraRoutePolicyName)
}

func routePolicyHasInterface(rule awgmgr.DNSRoute, iface string) bool {
	for _, existing := range rule.HRPolicyInterfaces {
		if strings.EqualFold(strings.TrimSpace(existing), iface) {
			return true
		}
	}
	return false
}

func cleanRoutePolicyInterfaces(values []string) []string {
	out := make([]string, 0, len(values))
	seen := map[string]bool{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		key := strings.ToLower(value)
		if value == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, value)
	}
	return out
}

// tunnelInHydraRoutePolicy: туннель уже стоит в цепочке одной из политик
// HydraRoute Neo. Ошибка любого чтения -- false: фраза «проверьте политику»
// безопаснее молчаливого ok.
func tunnelInHydraRoutePolicy(ctx context.Context, c *awgmgr.Client, t awgmgr.Tunnel) bool {
	policies, err := c.AccessPolicies(ctx)
	if err != nil || len(policies) == 0 {
		return false
	}
	polIfaces, err := c.PolicyInterfaces(ctx)
	if err != nil {
		return false
	}
	permitName, ok := newPolicyIfaceResolver(nil, polIfaces).permitName(t.NDMSName, t.InterfaceName, t.Name, t.ID)
	if !ok {
		return false
	}
	targets := hydraRoutePolicyTargets(ctx, c, policies)
	for _, p := range policies {
		if targets[strings.ToLower(strings.TrimSpace(p.Name))] && policyChainHasInterface(p, permitName) {
			return true
		}
	}
	return false
}
