package actions

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// RouteRebind moves all DNS / Static rules whose target is src's iface to
// dst's iface. WAN/system rules are preserved during normal tunnel-to-tunnel
// moves, and are moved only when srcID is wire.RouteOtherID.
//
// Fall-through HR-Neo DNS policy rules (routes==null, backend="hydraroute")
// stay policy-backed and are rebound by hrPolicyInterfaces. Legacy rules
// without hrPolicyInterfaces are attached to dst when src is the default-route
// managed tunnel.
func RouteRebind(ctx context.Context, c *awgmgr.Client, srcID, dstID string) (string, error) {
	res := wire.RouteRebindResult{SrcTunnelID: srcID, DstTunnelID: dstID}
	if srcID == dstID {
		b, _ := json.Marshal(res)
		return string(b), nil
	}
	dst, err := resolveRouteEndpoint(ctx, c, dstID)
	if err != nil {
		return "", fmt.Errorf("resolve dst: %w", err)
	}
	srcIsOther := srcID == wire.RouteOtherID
	src := routeEndpoint{}
	if !srcIsOther {
		src, err = resolveRouteEndpoint(ctx, c, srcID)
		if err != nil {
			return "", fmt.Errorf("resolve src: %w", err)
		}
	}
	if (!srcIsOther && src.Iface == "") || dst.Iface == "" {
		return "", fmt.Errorf("src/dst missing iface: src=%+v dst=%+v", src, dst)
	}
	dstIface := dst.Iface
	dstDNSBindID := routeDNSBindID(dst)
	dstStaticID := routeStaticBindID(dst)
	srcAliases := routeAliasSet(src.Aliases)
	settings, _ := c.Settings(ctx)
	activeDefID := activeDefaultTunnelID(settings)
	srcIsDefaultRoute := src.DefaultRoute
	if activeDefID != "" {
		srcIsDefaultRoute = strings.EqualFold(src.ID, activeDefID)
	}
	defaultIface := ""
	knownIfaces := map[string]bool{}
	if srcIsOther {
		knownIfaces, defaultIface, err = routeKnownIfaces(ctx, c, activeDefID)
		if err != nil {
			return "", fmt.Errorf("resolve WAN/system sources: %w", err)
		}
	}

	// Read both inventories before the first write. This also lets the
	// replacement workflow distinguish a failed preflight from a partial move.
	dns, err := c.ListDNSRoutesForMutation(ctx)
	if err != nil {
		return "", fmt.Errorf("%s: %w", wire.RouteRebindInventoryUnavailableMarker, err)
	}
	statics, err := c.ListStaticRoutes(ctx)
	if err != nil {
		return "", fmt.Errorf("%s: %w", wire.RouteRebindInventoryUnavailableMarker, err)
	}

	// Политики, у которых есть СВОЯ цепочка интерфейсов, держат привязку у
	// себя: правило такой политики привязано не интерфейсом в правиле, а
	// порядком звеньев политики. Переписать ему интерфейс -- это сменить
	// модель маршрутизации, а не перенести правило; менять порядок звеньев
	// умеет route_policy_promote. Найдено на живом роутере 20.08.2026, где
	// флагом defaultRoute помечены все четыре туннеля разом.
	policyOwnsBinding, policiesErr := hrPoliciesWithOwnChain(ctx, c)

	if conflictID, conflict := findReadOnlyRebindConflict(dns, srcAliases, srcIsDefaultRoute, srcIsOther, defaultIface, knownIfaces, policyOwnsBinding); conflict {
		return "", fmt.Errorf("%s: DNS rule %q: %w", wire.RouteRebindReadOnlyMarker, conflictID, awgmgr.ErrHRNeoRulesReadOnly)
	}

	hrTouched := false
	res.DNS, res.HRNeo, hrTouched = rebindDNS(ctx, c, dns, srcAliases, dstIface, dstDNSBindID, srcIsDefaultRoute, srcIsOther, defaultIface, knownIfaces, policyOwnsBinding, policiesErr)
	res.Static = rebindStatic(ctx, c, statics, srcAliases, dstStaticID, dst.NDMSName, srcIsOther, knownIfaces)

	if err := c.RoutingRefresh(ctx); err != nil {
		appendErr(&res.Static, "routing/refresh: "+err.Error())
	}
	if hrTouched {
		hr, err := c.HydraRouteRulesAPIStatus(ctx)
		if err == nil && hr.Installed {
			if err := c.HydraRouteControl(ctx, "restart"); err != nil {
				appendErr(&res.HRNeo, "hr/control restart: "+err.Error())
			}
		}
	}

	b, err := json.Marshal(res)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func findReadOnlyRebindConflict(dns []awgmgr.DNSRoute, srcAliases map[string]bool, srcIsDefaultRoute, srcIsOther bool, defaultIface string, knownIfaces, policyOwnsBinding map[string]bool) (string, bool) {
	for _, r := range dns {
		if !r.ReadOnly {
			continue
		}
		// Local files store policy names in HRPolicyName, policy interfaces in
		// HRPolicyInterfaces, and direct interface targets in Routes.
		hrName := strings.TrimSpace(r.HRPolicyName)
		directSource := hrName != "" && routeBindMatches(hrName, srcAliases)
		legacyDefault := srcIsDefaultRoute && isMovableHRNeoFallthrough(r) && !policyOwnsBinding[strings.ToLower(hrName)]
		otherSource := srcIsOther && hrName != "" && routeBindIsOther(hrName, knownIfaces) && !(isMovableHRNeoFallthrough(r) && defaultIface != "")
		for _, iface := range r.HRPolicyInterfaces {
			trimmed := strings.TrimSpace(iface)
			if trimmed == "" {
				continue
			}
			if routeBindMatches(trimmed, srcAliases) {
				directSource = true
			}
			if srcIsOther && routeBindIsOther(trimmed, knownIfaces) {
				otherSource = true
			}
		}
		for _, entry := range r.Routes {
			if routeBindMatches(entry.Interface, srcAliases) || routeBindMatches(entry.TunnelID, srcAliases) {
				directSource = true
			}
			target := strings.TrimSpace(firstNonEmptyRoute(entry.Interface, entry.TunnelID))
			if srcIsOther && routeBindIsOther(target, knownIfaces) {
				otherSource = true
			}
		}
		if directSource || legacyDefault || otherSource {
			return r.ID, true
		}
	}
	return "", false
}

func getTunnel(ctx context.Context, c *awgmgr.Client, id string) (*awgmgr.Tunnel, error) {
	var env awgmgr.Envelope[awgmgr.Tunnel]
	if err := c.GetEnv(ctx, "/api/tunnels/get?id="+url.QueryEscape(id), &env); err != nil {
		return nil, err
	}
	if !env.Success {
		return nil, fmt.Errorf("tunnels/get id=%s: success=false", id)
	}
	return &env.Data, nil
}

func routeKnownIfaces(ctx context.Context, c *awgmgr.Client, activeDefID string) (map[string]bool, string, error) {
	known := map[string]bool{}
	activeDefaultIface := ""
	fallbackDefaultIface := ""
	tunnels, err := c.TunnelsAll(ctx)
	if err != nil {
		return nil, "", err
	}
	for _, t := range tunnels.Tunnels {
		ep := managedRouteEndpoint(t)
		if ep.Iface == "" {
			continue
		}
		for _, alias := range ep.Aliases {
			known[routeAliasKey(alias)] = true
		}
		if activeDefID != "" && strings.EqualFold(t.ID, activeDefID) && activeDefaultIface == "" {
			activeDefaultIface = ep.Iface
		}
		if ep.DefaultRoute && fallbackDefaultIface == "" {
			fallbackDefaultIface = ep.Iface
		}
	}
	if routing, err := c.RoutingTunnels(ctx); err == nil {
		for _, t := range routing {
			ep := ndmsRouteEndpoint(t)
			if ep.Iface != "" {
				for _, alias := range ep.Aliases {
					known[routeAliasKey(alias)] = true
				}
			}
		}
	}
	defaultIface := activeDefaultIface
	if defaultIface == "" {
		defaultIface = fallbackDefaultIface
	}
	return known, defaultIface, nil
}

// rebindDNS walks all DNS rules, swaps explicit routes from src to dst, and
// (when src is the default-route managed tunnel) attaches HR-Neo fall-through
// policy rules to dst via hrPolicyInterfaces.
//
// Returns: total category result, the HRNeo sub-count (subset of total),
// and whether any hydraroute rule was actually written.
func rebindDNS(ctx context.Context, c *awgmgr.Client, all []awgmgr.DNSRoute, srcAliases map[string]bool, dstIface, dstDNSBindID string, srcIsDefaultRoute bool, srcIsOther bool, defaultIface string, knownIfaces map[string]bool, policyOwnsBinding map[string]bool, policiesErr error) (total wire.CategoryResult, hrNeo wire.CategoryResult, hrTouched bool) {
	for _, r := range all {
		if r.ReadOnly {
			continue
		}
		isHR := isHydraRouteBackend(r)
		updated := r
		newRoutes, didChange := rewriteRoutes(r.Routes, srcAliases, dstIface, dstDNSBindID)
		if !didChange && srcIsOther {
			newRoutes, didChange = rewriteOtherRoutes(r.Routes, dstIface, dstDNSBindID, knownIfaces)
		}
		if !didChange && srcIsOther && len(r.Routes) == 0 && !(isMovableHRNeoFallthrough(r) && defaultIface != "") {
			newRoutes = []awgmgr.DNSRouteEntry{{Interface: dstIface, TunnelID: dstDNSBindID, Fallback: "auto"}}
			didChange = true
		}
		if !didChange && !srcIsOther && policiesErr != nil && isMovableHRNeoFallthrough(r) {
			// AGENT-08: политики не прочитались -- чья привязка у правила,
			// неизвестно. Вслепую не трогаем, итог -- partial с причиной.
			msg := fmt.Sprintf("dns/skip id=%s: routing/access-policies unreadable, policy rule left as is: %v", r.ID, policiesErr)
			total.Failed++
			total.Errors = append(total.Errors, msg)
			hrNeo.Failed++
			hrNeo.Errors = append(hrNeo.Errors, msg)
			continue
		}
		if !didChange && !srcIsOther {
			// Привязка правила политики принадлежит политике: у неё своя
			// цепочка, и дописывать интерфейс в само правило нельзя.
			attachToRule := srcIsDefaultRoute && !policyOwnsBinding[strings.ToLower(strings.TrimSpace(r.HRPolicyName))]
			if newPolicyIfaces, changed := rebindHRNeoPolicyInterfaces(r, srcAliases, dstIface, attachToRule); changed {
				updated.HRPolicyInterfaces = newPolicyIfaces
				ensureHRNeoPolicyDefaults(&updated)
				didChange = true
			}
		}
		if !didChange {
			continue
		}
		updated.Routes = newRoutes
		if err := c.UpdateDNSRoute(ctx, updated); err != nil {
			total.Failed++
			total.Errors = append(total.Errors, fmt.Sprintf("dns/update id=%s: %v", r.ID, err))
			if isHR {
				hrNeo.Failed++
			}
			continue
		}
		total.OK++
		if isHR {
			hrNeo.OK++
			hrTouched = true
		}
	}
	return
}

// hrPoliciesWithOwnChain -- имена политик, у которых есть собственная цепочка
// интерфейсов. Старая сборка без ручки (404) -- множество пустое, поведение
// прежнее: перенос дописывает интерфейс правилу, как до модели политик.
// Любой другой сбой -- ошибка (AGENT-08): «не прочитались» не значит «нет».
func hrPoliciesWithOwnChain(ctx context.Context, c *awgmgr.Client) (map[string]bool, error) {
	out := map[string]bool{}
	policies, err := c.AccessPolicies(ctx)
	if err != nil {
		if awgmgr.IsEndpointMissing(err) {
			return out, nil
		}
		return out, err
	}
	for _, p := range policies {
		if len(p.Interfaces) == 0 {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(p.Name))
		if name != "" {
			out[name] = true
		}
	}
	return out, nil
}

func isMovableHRNeoFallthrough(r awgmgr.DNSRoute) bool {
	if len(r.Routes) > 0 || !isHydraRouteBackend(r) || strings.TrimSpace(r.HRPolicyName) == "" {
		return false
	}
	return !isDirectProviderHRNeoPolicy(r)
}

func isHydraRouteBackend(r awgmgr.DNSRoute) bool {
	return strings.EqualFold(strings.TrimSpace(r.Backend), "hydraroute")
}

func rebindHRNeoPolicyInterfaces(r awgmgr.DNSRoute, srcAliases map[string]bool, dstIface string, srcIsDefaultRoute bool) ([]string, bool) {
	if !isMovableHRNeoFallthrough(r) {
		return nil, false
	}
	if len(r.HRPolicyInterfaces) == 0 {
		if !srcIsDefaultRoute {
			return nil, false
		}
		return []string{dstIface}, true
	}
	out := make([]string, 0, len(r.HRPolicyInterfaces))
	seen := map[string]bool{}
	changed := false
	for _, bind := range r.HRPolicyInterfaces {
		bind = strings.TrimSpace(bind)
		if bind == "" {
			continue
		}
		if routeBindMatches(bind, srcAliases) {
			bind = dstIface
			changed = true
		}
		key := strings.ToLower(bind)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, bind)
	}
	if !changed {
		return nil, false
	}
	return out, true
}

func ensureHRNeoPolicyDefaults(r *awgmgr.DNSRoute) {
	if strings.TrimSpace(r.HRPolicyName) == "" {
		r.HRPolicyName = defaultHydraRoutePolicyName
	}
	if strings.TrimSpace(r.HRRouteMode) == "" {
		r.HRRouteMode = "policy"
	}
}

func isDirectProviderHRNeoPolicy(r awgmgr.DNSRoute) bool {
	mode := strings.ToLower(strings.TrimSpace(r.HRRouteMode))
	switch mode {
	case "direct", "provider", "wan", "isp":
		return true
	}
	policy := strings.ToLower(strings.TrimSpace(r.HRPolicyName))
	for _, marker := range []string{"direct", "provider", "wan", "isp", "провайдер", "напрям"} {
		if strings.Contains(policy, marker) {
			return true
		}
	}
	return false
}

// rewriteRoutes returns a copy of routes with every entry whose interface or
// tunnelId matches any source alias remapped to dstIface. The boolean indicates
// whether any entry was rewritten.
func rewriteRoutes(routes []awgmgr.DNSRouteEntry, srcAliases map[string]bool, dstIface, dstDNSBindID string) ([]awgmgr.DNSRouteEntry, bool) {
	if len(routes) == 0 {
		return routes, false
	}
	out := make([]awgmgr.DNSRouteEntry, len(routes))
	changed := false
	for i, e := range routes {
		out[i] = e
		if routeBindMatches(e.Interface, srcAliases) || routeBindMatches(e.TunnelID, srcAliases) {
			out[i].Interface = dstIface
			out[i].TunnelID = dstDNSBindID
			changed = true
		}
	}
	return out, changed
}

func rewriteOtherRoutes(routes []awgmgr.DNSRouteEntry, dstIface, dstDNSBindID string, knownIfaces map[string]bool) ([]awgmgr.DNSRouteEntry, bool) {
	if len(routes) == 0 {
		return routes, false
	}
	out := make([]awgmgr.DNSRouteEntry, len(routes))
	changed := false
	for i, e := range routes {
		out[i] = e
		if routeBindIsOther(firstNonEmptyRoute(e.Interface, e.TunnelID), knownIfaces) {
			out[i].Interface = dstIface
			out[i].TunnelID = dstDNSBindID
			changed = true
		}
	}
	return out, changed
}

func routeBindIsOther(bind string, knownIfaces map[string]bool) bool {
	k := routeAliasKey(bind)
	return k == "" || !knownIfaces[k]
}

func rebindStatic(ctx context.Context, c *awgmgr.Client, all []awgmgr.StaticRoute, srcAliases map[string]bool, dstStaticID, dstNDMSName string, srcIsOther bool, knownIfaces map[string]bool) wire.CategoryResult {
	var res wire.CategoryResult
	dstNDMSName = strings.TrimSpace(dstNDMSName)
	for _, r := range all {
		if srcIsOther {
			if !routeBindIsOther(r.TunnelID, knownIfaces) {
				continue
			}
		} else if !routeBindMatches(r.TunnelID, srcAliases) {
			continue
		}
		updated := r
		updated.TunnelID = dstStaticID
		err := c.UpdateStaticRoute(ctx, updated)
		if err != nil && strings.Contains(err.Error(), "HTTP 400") && dstNDMSName != "" && !strings.EqualFold(dstNDMSName, dstStaticID) {
			updated.TunnelID = dstNDMSName
			err = c.UpdateStaticRoute(ctx, updated)
		}
		if err != nil {
			res.Failed++
			res.Errors = append(res.Errors, fmt.Sprintf("static/update id=%s: %v", r.ID, err))
			continue
		}
		res.OK++
	}
	return res
}

func appendErr(c *wire.CategoryResult, s string) {
	c.Errors = append(c.Errors, s)
}
