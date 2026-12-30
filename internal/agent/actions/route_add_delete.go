package actions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func RouteAddPlanJSON(ctx context.Context, c *awgmgr.Client, req wire.RouteAddRequest) (string, error) {
	plan, err := buildRouteAddPlan(ctx, c, req)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(plan)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func RouteAddJSON(ctx context.Context, c *awgmgr.Client, req wire.RouteAddRequest) (string, error) {
	plan, err := buildRouteAddPlan(ctx, c, req)
	if err != nil {
		return "", err
	}
	req = plan.Request
	if req.DraftHash != "" && req.DraftHash != plan.Hash {
		return "", fmt.Errorf("route_add: preview changed, refresh and try again")
	}
	if !plan.CanApply {
		return "", fmt.Errorf("route_add: blocking overlap found")
	}
	if err := c.RoutingRefresh(ctx); err != nil {
		return "", fmt.Errorf("route_add: refresh routing before create: %w", err)
	}
	t, err := resolveRouteEndpoint(ctx, c, req.TunnelID)
	if err != nil {
		return "", fmt.Errorf("resolve route target: %w", err)
	}
	hrTouched := false
	createReconciled := false
	routeID := plan.Route.ID
	switch strings.ToLower(req.Kind) {
	case "dns":
		dnsBindID := routeDNSBindID(t)
		rule := awgmgr.DNSRoute{
			Name:          req.Name,
			Domains:       req.Targets,
			ManualDomains: req.Targets,
			Enabled:       true,
			Backend:       "ndms",
			Routes:        []awgmgr.DNSRouteEntry{{Interface: t.Iface, TunnelID: dnsBindID, Fallback: "auto"}},
		}
		if req.UseHRNeo {
			rule = hrNeoPolicyRoute(req.Name, req.Targets, t.Iface, dnsBindID)
			hrTouched = true
		}
		if err := c.CreateDNSRoute(ctx, rule); err != nil {
			if errors.Is(err, awgmgr.ErrHRNeoRulesReadOnly) {
				return "", err
			}
			reconciled, ok := reconcileAppliedRouteAdd(ctx, c, plan.Route)
			if !ok {
				return "", err
			}
			createReconciled = true
			routeID = reconciled.ID
			plan.Route = reconciled
		}
	case "static":
		rule := awgmgr.StaticRoute{Name: req.Name, TunnelID: routeStaticBindID(t), Subnets: req.Targets, Fallback: "auto", Enabled: true}
		err := c.CreateStaticRoute(ctx, rule)
		if err != nil && strings.Contains(err.Error(), "HTTP 400") && t.NDMSName != "" && !strings.EqualFold(t.NDMSName, rule.TunnelID) {
			rule.TunnelID = t.NDMSName
			err = c.CreateStaticRoute(ctx, rule)
		}
		if err != nil {
			reconciled, ok := reconcileAppliedRouteAdd(ctx, c, plan.Route)
			if !ok {
				return "", err
			}
			createReconciled = true
			routeID = reconciled.ID
			plan.Route = reconciled
		}
	default:
		return "", fmt.Errorf("route_add: unknown kind %q", req.Kind)
	}
	// Идентификатор правила присваивает РОУТЕР, и до сверки с живым списком
	// у нас на руках только синтетический ключ плана ("new:dns:Figma").
	// Отдать его наружу -- значит пообещать вызывающему id, по которому
	// ничего не найдётся: именно так и вышло на живом роутере 20.08.2026,
	// где созданное правило приехало как list_1. У ветки ошибки эта сверка
	// была всегда; успеху она нужна ровно так же.
	if !createReconciled {
		if reconciled, ok := reconcileAppliedRouteAdd(ctx, c, plan.Route); ok {
			routeID = reconciled.ID
			plan.Route = reconciled
		}
	}
	hrRestarted, refreshErr := refreshRoutingAndMaybeHR(ctx, c, hrTouched)
	warning := ""
	if createReconciled {
		warning = "route_add applied, but create response failed; reconciled from live route list"
	}
	if refreshErr != nil {
		warning = appendRouteWarning(warning, "route_add applied, but post-change refresh failed: "+refreshErr.Error())
	}
	res := wire.RouteApplyResult{Action: "add", Kind: req.Kind, RouteID: routeID, RouteName: req.Name, HRNeoRestarted: hrRestarted, Warning: warning}
	b, err := json.Marshal(res)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func RouteTemplatesJSON(ctx context.Context, c *awgmgr.Client) (string, error) {
	if c == nil {
		return "", fmt.Errorf("route_templates: awg-manager client is required")
	}
	presets, err := c.Presets(ctx)
	if err != nil {
		return "", fmt.Errorf("route_templates: presets: %w", err)
	}
	templates := wire.RouteTemplates{Templates: make([]wire.RouteTemplate, 0, len(presets))}
	for _, preset := range presets {
		id := strings.TrimSpace(preset.ID)
		if id == "" {
			continue
		}
		dns := cleanRouteTargets(preset.Engines.DNS.Domains)
		// geoTags остались от прежних сборок awg-manager. На 2.17.2+r21 их в
		// ответе нет вовсе -- наборы описываются sing-box rule-set'ами, --
		// но поле читается по-прежнему: роутеры во флоте разных версий.
		hr := cleanRouteTargets(preset.Engines.HydraRoute.GeoTags)
		if len(dns) == 0 && len(hr) == 0 {
			// Набор из одних rule-set'ов или ссылки на подписку правилом
			// DNS/HR-Neo не выражается. Показать его кнопкой значило бы
			// пообещать действие, которого нет; поэтому он считается
			// пропущенным и число уезжает экрану.
			templates.Skipped++
			continue
		}
		name := strings.TrimSpace(preset.Name)
		if name == "" {
			name = id
		}
		templates.Templates = append(templates.Templates, wire.RouteTemplate{
			ID:       id,
			Name:     name,
			Category: strings.TrimSpace(preset.Category),
			DNS:      dns,
			HRNeo:    hr,
		})
	}
	b, err := json.Marshal(templates)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// RouteGeoTagsJSON отдаёт все гео-теги HydraRoute Neo роутера одним списком:
// экран ищет по ним сам, без похода к роутеру на каждую букву. У роутера бывает
// два комплекта файлов (свой awg-manager и внешний HydraRoute) -- теги
// сливаются по типу и имени, число записей берётся наибольшее. Нечитаемый
// файл пропускается; не прочитался ни один -- ошибка, а не пустой список.
func RouteGeoTagsJSON(ctx context.Context, c *awgmgr.Client) (string, error) {
	if c == nil {
		return "", fmt.Errorf("route_geo_tags: awg-manager client is required")
	}
	files, err := c.GeoFiles(ctx)
	if err != nil {
		return "", fmt.Errorf("route_geo_tags: geo files: %w", err)
	}
	merged := map[string]wire.RouteGeoTag{}
	read := 0
	var lastErr error
	for _, f := range files {
		kind := strings.ToLower(strings.TrimSpace(f.Type))
		if (kind != "geosite" && kind != "geoip") || strings.TrimSpace(f.Path) == "" {
			continue
		}
		tags, err := c.GeoTags(ctx, f.Path)
		if err != nil {
			lastErr = err
			continue
		}
		read++
		for _, t := range tags {
			name := strings.ToUpper(strings.TrimSpace(t.Name))
			if name == "" {
				continue
			}
			key := kind + ":" + name
			if prev, ok := merged[key]; !ok || t.Count > prev.Count {
				merged[key] = wire.RouteGeoTag{Kind: kind, Name: name, Count: t.Count}
			}
		}
	}
	if read == 0 && lastErr != nil {
		return "", fmt.Errorf("route_geo_tags: %w", lastErr)
	}
	out := wire.RouteGeoTags{Tags: make([]wire.RouteGeoTag, 0, len(merged))}
	for _, t := range merged {
		out.Tags = append(out.Tags, t)
	}
	sort.Slice(out.Tags, func(i, j int) bool {
		if out.Tags[i].Kind != out.Tags[j].Kind {
			return out.Tags[i].Kind < out.Tags[j].Kind
		}
		return out.Tags[i].Name < out.Tags[j].Name
	})
	b, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// allRouteTargetsCIDR -- все ли цели сети. Static с доменом -- ошибка
// вызывающего: она обязана дойти до отказа «must be CIDR or IP», а не тихо
// стать DNS-правилом HR Neo.
func allRouteTargetsCIDR(targets []string) bool {
	for _, target := range targets {
		if normalizeRouteTarget(target).Type != "cidr" {
			return false
		}
	}
	return len(targets) > 0
}

// hrNeoAPIActive checks whether automatic rule creation can use HydraRoute Neo.
func hrNeoAPIActive(ctx context.Context, c *awgmgr.Client) (bool, error) {
	if c == nil {
		return false, nil
	}
	hr, err := c.HydraRouteRulesAPIStatus(ctx)
	return err == nil && hr.Installed && hr.Running, err
}

func RouteDeletePlanJSON(ctx context.Context, c *awgmgr.Client, req wire.RouteDeleteRequest) (string, error) {
	plan, err := buildRouteDeletePlan(ctx, c, req)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(plan)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func RouteDeleteJSON(ctx context.Context, c *awgmgr.Client, req wire.RouteDeleteRequest) (string, error) {
	plan, err := buildRouteDeletePlan(ctx, c, req)
	if err != nil {
		return "", err
	}
	if req.PreviewHash != "" && req.PreviewHash != plan.Hash {
		return "", fmt.Errorf("route_delete: preview changed, refresh and try again")
	}
	hrTouched := strings.EqualFold(plan.Route.Backend, "hydraroute")
	deleteReconciled := false
	switch plan.Route.Kind {
	case "dns":
		if err := c.DeleteDNSRoute(ctx, plan.Route.ID); err != nil {
			if errors.Is(err, awgmgr.ErrHRNeoRulesReadOnly) || !reconcileAppliedRouteDelete(ctx, c, plan.Route.Kind, plan.Route.ID) {
				return "", err
			}
			deleteReconciled = true
		}
	case "static":
		if err := c.DeleteStaticRoute(ctx, plan.Route.ID); err != nil {
			if !reconcileAppliedRouteDelete(ctx, c, plan.Route.Kind, plan.Route.ID) {
				return "", err
			}
			deleteReconciled = true
		}
	default:
		return "", fmt.Errorf("route_delete: unknown kind %q", req.Kind)
	}
	hrRestarted, refreshErr := refreshRoutingAndMaybeHR(ctx, c, hrTouched)
	warning := ""
	if deleteReconciled {
		warning = "route_delete applied, but delete response failed; reconciled from live route list"
	}
	if refreshErr != nil {
		warning = appendRouteWarning(warning, "route_delete applied, but post-change refresh failed: "+refreshErr.Error())
	}
	res := wire.RouteApplyResult{Action: "delete", Kind: plan.Route.Kind, RouteID: plan.Route.ID, RouteName: plan.Route.Name, HRNeoRestarted: hrRestarted, Warning: warning}
	b, err := json.Marshal(res)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func buildRouteAddPlan(ctx context.Context, c *awgmgr.Client, req wire.RouteAddRequest) (wire.RouteAddPlan, error) {
	req.Kind = strings.ToLower(strings.TrimSpace(req.Kind))
	req.Name = strings.TrimSpace(req.Name)
	req.TunnelID = strings.TrimSpace(req.TunnelID)
	req.TemplateID = strings.TrimSpace(req.TemplateID)
	req.Targets = cleanRouteTargets(req.Targets)
	// An active AWG Manager integration is the default for DNS and CIDR
	// rules. Resolve the engine before expanding a preset's geo targets.
	staticCandidate := req.Kind == "static" && allRouteTargetsCIDR(req.Targets)
	dnsCandidate := req.Kind == "dns" || (req.Kind == "" && req.TemplateID != "")
	var hrAPIErr error
	if staticCandidate || dnsCandidate {
		var active bool
		active, hrAPIErr = hrNeoAPIActive(ctx, c)
		if req.UseHRNeo && hrAPIErr != nil {
			return wire.RouteAddPlan{}, fmt.Errorf("route_add_plan: %w", hrAPIErr)
		}
		if active {
			req.Kind = "dns"
			req.UseHRNeo = true
		}
	}
	if req.TemplateID != "" {
		var err error
		req, err = materializeRouteTemplate(ctx, c, req)
		if err != nil {
			return wire.RouteAddPlan{}, err
		}
	}
	if req.Kind != "dns" && req.Kind != "static" {
		return wire.RouteAddPlan{}, fmt.Errorf("route_add_plan: kind must be dns or static")
	}
	if req.Name == "" || req.TunnelID == "" || len(req.Targets) == 0 {
		return wire.RouteAddPlan{}, fmt.Errorf("route_add_plan: name, tunnel_id and targets are required")
	}
	if req.Kind == "dns" && !req.UseHRNeo {
		for _, target := range req.Targets {
			if _, _, geo := splitGeoTag(target); geo {
				if errors.Is(hrAPIErr, awgmgr.ErrHRNeoRulesReadOnly) {
					return wire.RouteAddPlan{}, fmt.Errorf("route_add_plan: geo tag %q: %w", target, hrAPIErr)
				}
				return wire.RouteAddPlan{}, fmt.Errorf("route_add_plan: geo tag %q needs HydraRoute Neo, and it is not running on this router", target)
			}
			// DNS-правило NDMS разворачивает только имена: сеть в нём молча
			// ничего не ведёт. Без Neo сеть -- это статический маршрут.
			if normalizeRouteTarget(target).Type == "cidr" {
				if errors.Is(hrAPIErr, awgmgr.ErrHRNeoRulesReadOnly) {
					return wire.RouteAddPlan{}, fmt.Errorf("route_add_plan: network %q: %w", target, hrAPIErr)
				}
				return wire.RouteAddPlan{}, fmt.Errorf("route_add_plan: network %q in a DNS rule needs HydraRoute Neo; without it use a static route", target)
			}
		}
	}
	if req.Kind == "static" {
		for _, target := range req.Targets {
			if normalizeRouteTarget(target).Type != "cidr" {
				return wire.RouteAddPlan{}, fmt.Errorf("route_add_plan: static target %q must be CIDR or IP", target)
			}
		}
	}
	// Mechanism-aware: a sing-box router routes per its own policy and ignores
	// NDMS/HR-Neo routes, so adding one here would create dead config. Refuse
	// with a clear reason instead (route templates + rebind apply to
	// NDMS/HR-Neo routers; sing-box route config is a follow-up).
	if sb, sberr := c.EffectiveSingboxRouter(ctx); sberr == nil && sb != nil && sb.Active {
		return wire.RouteAddPlan{}, fmt.Errorf("route_add: router routes via sing-box (deviceMode %q) — NDMS/HR-Neo routes do not take effect here; manage routing in the sing-box config", sb.DeviceMode)
	}
	if ar, arerr := c.AWGMRouteStatus(ctx); arerr == nil && ar != nil && ar.IsActive() {
		return wire.RouteAddPlan{}, fmt.Errorf("route_add: router routes via AWGM Route (firc, mode %q) — NDMS/HR-Neo routes do not take effect here; manage routing via AWGM Route", strings.TrimSpace(ar.Mode))
	}
	t, err := resolveRouteEndpoint(ctx, c, req.TunnelID)
	if err != nil {
		return wire.RouteAddPlan{}, fmt.Errorf("resolve route target: %w", err)
	}
	existing, err := liveRouteSummaries(ctx, c)
	if err != nil {
		return wire.RouteAddPlan{}, err
	}
	route := wire.RouteRuleSummary{
		ID:      "new:" + req.Kind + ":" + req.Name,
		Name:    req.Name,
		Kind:    req.Kind,
		Enabled: true,
		Bind:    t.Iface,
		Targets: rawTargets(req.Targets),
	}
	if req.Kind == "dns" {
		route.Backend = "ndms"
		if req.UseHRNeo {
			route.Backend = "hydraroute"
		}
	}
	overlaps := classifyRouteOverlaps(route, existing)
	overlaps = append(overlaps, routeAddWarnings(route)...)
	canApply := true
	for _, o := range overlaps {
		if o.Severity == "block" {
			canApply = false
			break
		}
	}
	route = normalizeRouteRuleSummary(route)
	plan := wire.RouteAddPlan{Request: req, Route: route, Overlaps: overlaps, CanApply: canApply}
	plan.Hash = routeHash(plan.Route)
	return plan, nil
}

func routeAddWarnings(route wire.RouteRuleSummary) []wire.RouteOverlap {
	var out []wire.RouteOverlap
	normalized := normalizeRouteRuleSummary(route)
	for _, target := range normalized.Targets {
		if target.Value == "0.0.0.0/0" || target.Value == "::/0" {
			out = append(out, wire.RouteOverlap{Severity: "warn", Reason: "default-route-like target", Existing: normalized, Target: target})
		}
	}
	return out
}

func materializeRouteTemplate(ctx context.Context, c *awgmgr.Client, req wire.RouteAddRequest) (wire.RouteAddRequest, error) {
	if c == nil {
		return req, fmt.Errorf("route_add_plan: awg-manager client is required for template %q", req.TemplateID)
	}
	presets, err := c.Presets(ctx)
	if err != nil {
		return req, fmt.Errorf("route_add_plan: presets: %w", err)
	}
	var preset *awgmgr.Preset
	for i := range presets {
		if strings.EqualFold(strings.TrimSpace(presets[i].ID), req.TemplateID) {
			preset = &presets[i]
			break
		}
	}
	if preset == nil {
		return req, fmt.Errorf("route_add_plan: template %q not found", req.TemplateID)
	}
	if req.Kind == "" {
		req.Kind = "dns"
	}
	if req.Name == "" {
		req.Name = strings.TrimSpace(preset.Name)
		if req.Name == "" {
			req.Name = preset.ID
		}
	}
	targets := append([]string{}, req.Targets...)
	targets = append(targets, preset.Engines.DNS.Domains...)
	if req.UseHRNeo {
		targets = append(targets, preset.Engines.HydraRoute.GeoTags...)
	}
	req.Targets = cleanRouteTargets(targets)
	return req, nil
}

func buildRouteDeletePlan(ctx context.Context, c *awgmgr.Client, req wire.RouteDeleteRequest) (wire.RouteDeletePlan, error) {
	req.Kind = strings.ToLower(strings.TrimSpace(req.Kind))
	req.RouteID = strings.TrimSpace(req.RouteID)
	if req.Kind != "dns" && req.Kind != "static" {
		return wire.RouteDeletePlan{}, fmt.Errorf("route_delete_plan: kind must be dns or static")
	}
	if req.RouteID == "" {
		return wire.RouteDeletePlan{}, fmt.Errorf("route_delete_plan: route_id is required")
	}
	rules, err := liveRouteSummaries(ctx, c)
	if err != nil {
		return wire.RouteDeletePlan{}, err
	}
	for _, rule := range rules {
		if rule.Kind == req.Kind && rule.ID == req.RouteID {
			if rule.ReadOnly {
				return wire.RouteDeletePlan{}, fmt.Errorf("route_delete_plan: DNS rule %q: %w", rule.ID, awgmgr.ErrHRNeoRulesReadOnly)
			}
			rule = normalizeRouteRuleSummary(rule)
			plan := wire.RouteDeletePlan{Route: rule, Warnings: deleteWarnings(rule), CanApply: true}
			plan.Hash = routeHash(rule)
			return plan, nil
		}
	}
	return wire.RouteDeletePlan{}, fmt.Errorf("route_delete_plan: route %s/%s not found", req.Kind, req.RouteID)
}

func reconcileAppliedRouteAdd(ctx context.Context, c *awgmgr.Client, expected wire.RouteRuleSummary) (wire.RouteRuleSummary, bool) {
	rules, err := liveRouteSummaries(ctx, c)
	if err != nil {
		return wire.RouteRuleSummary{}, false
	}
	expected = normalizeRouteRuleSummary(expected)
	for _, rule := range rules {
		rule = normalizeRouteRuleSummary(rule)
		// Привязка сравнивается БЕЗ учёта регистра: план берёт имя интерфейса
		// из каталога маршрутизации ("opkgtun12"), а созданное правило
		// возвращается с ndms-написанием ("OpkgTun12"). Это одно и то же
		// имя, и строгое сравнение здесь не находило собственное правило
		// сразу после его создания -- видно только на живом роутере.
		if rule.ReadOnly || rule.Kind != expected.Kind || rule.Name != expected.Name || rule.Backend != expected.Backend {
			continue
		}
		if !strings.EqualFold(rule.Bind, expected.Bind) {
			continue
		}
		if !routeTargetSetsEqual(rule.Targets, expected.Targets) {
			continue
		}
		return rule, true
	}
	return wire.RouteRuleSummary{}, false
}

func reconcileAppliedRouteDelete(ctx context.Context, c *awgmgr.Client, kind, routeID string) bool {
	rules, err := liveRouteSummaries(ctx, c)
	if err != nil {
		return false
	}
	for _, rule := range rules {
		if rule.Kind == kind && rule.ID == routeID {
			return false
		}
	}
	return true
}

func routeTargetSetsEqual(a, b []wire.RouteTarget) bool {
	aset := routeTargetSet(a)
	bset := routeTargetSet(b)
	if len(aset) != len(bset) {
		return false
	}
	for key := range aset {
		if !bset[key] {
			return false
		}
	}
	return true
}

func routeTargetSet(values []wire.RouteTarget) map[string]bool {
	out := make(map[string]bool, len(values))
	for _, value := range values {
		normalized := normalizeRouteTarget(value.Value)
		out[normalized.Type+"\x00"+normalized.Value] = true
	}
	return out
}

func dedupeRouteTargets(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		key := strings.ToLower(strings.TrimSpace(v))
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, v)
	}
	return out
}

func liveRouteSummaries(ctx context.Context, c *awgmgr.Client) ([]wire.RouteRuleSummary, error) {
	var (
		dns     []awgmgr.DNSRoute
		statics []awgmgr.StaticRoute
	)
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) { dns, err = c.ListDNSRoutes(gctx); return })
	g.Go(func() (err error) { statics, err = c.ListStaticRoutes(gctx); return })
	if err := g.Wait(); err != nil {
		return nil, err
	}
	out := make([]wire.RouteRuleSummary, 0, len(dns)+len(statics))
	for _, r := range dns {
		bind := ""
		if len(r.Routes) > 0 {
			bind = firstNonEmptyRoute(r.Routes[0].Interface, r.Routes[0].TunnelID)
		} else if ifaces := cleanRoutePolicyInterfaces(r.HRPolicyInterfaces); len(ifaces) > 0 {
			bind = strings.Join(ifaces, ", ")
		}
		// domains и manualDomains у живого роутера пересекаются: одна и та же
		// цель приезжает дважды. В превью это читается как две разные цели,
		// поэтому повторы схлопываются здесь -- один раз для всех, кто
		// пользуется этим списком.
		// Сети правила HR Neo (и geoip-теги) лежат в subnets: без них превью
		// не видит пересечения с ними, а сверка не находит только что
		// созданное правило из одних сетей.
		targets := dedupeRouteTargets(append(append(append([]string{}, r.Domains...), r.ManualDomains...), r.Subnets...))
		out = append(out, normalizeRouteRuleSummary(wire.RouteRuleSummary{
			ID: r.ID, Name: r.Name, Kind: "dns", Backend: r.Backend, Enabled: r.Enabled, ReadOnly: r.ReadOnly, Bind: bind, Targets: rawTargets(targets),
		}))
	}
	for _, r := range statics {
		out = append(out, normalizeRouteRuleSummary(wire.RouteRuleSummary{
			ID: r.ID, Name: r.Name, Kind: "static", Enabled: r.Enabled, Bind: r.TunnelID, Targets: rawTargets(r.Subnets),
		}))
	}
	return out, nil
}

func deleteWarnings(rule wire.RouteRuleSummary) []wire.RouteOverlap {
	var out []wire.RouteOverlap
	for _, target := range rule.Targets {
		if target.Value == "0.0.0.0/0" || target.Value == "::/0" {
			out = append(out, wire.RouteOverlap{Severity: "warn", Reason: "default-route-like target", Existing: rule, Target: target})
		}
	}
	if strings.HasPrefix(rule.Bind, "wan") || strings.HasPrefix(rule.Bind, "eth") || strings.EqualFold(rule.Bind, "system") {
		out = append(out, wire.RouteOverlap{Severity: "warn", Reason: "WAN/system bind", Existing: rule})
	}
	if len(rule.Targets) >= 20 {
		out = append(out, wire.RouteOverlap{Severity: "warn", Reason: fmt.Sprintf("large route: %d targets", len(rule.Targets)), Existing: rule})
	}
	if strings.EqualFold(rule.Backend, "hydraroute") {
		out = append(out, wire.RouteOverlap{Severity: "warn", Reason: "HydraRoute-backed rule; HR-Neo will be restarted", Existing: rule})
	}
	return out
}

func refreshRoutingAndMaybeHR(ctx context.Context, c *awgmgr.Client, hrTouched bool) (bool, error) {
	if err := c.RoutingRefresh(ctx); err != nil {
		return false, err
	}
	if !hrTouched {
		return false, nil
	}
	hr, err := c.HydraRouteRulesAPIStatus(ctx)
	if err != nil || !hr.Installed {
		return false, nil
	}
	if err := c.HydraRouteControl(ctx, "restart"); err != nil {
		return false, err
	}
	return true, nil
}

func rawTargets(values []string) []wire.RouteTarget {
	out := make([]wire.RouteTarget, 0, len(values))
	for _, value := range values {
		out = append(out, wire.RouteTarget{Value: value})
	}
	return out
}

func cleanRouteTargets(values []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, value := range values {
		for _, part := range strings.FieldsFunc(value, func(r rune) bool { return r == '\n' || r == ',' || r == ';' || r == ' ' || r == '\t' }) {
			part = strings.TrimSpace(part)
			if part == "" || seen[part] {
				continue
			}
			seen[part] = true
			out = append(out, part)
		}
	}
	return out
}

func routeHash(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

func appendRouteWarning(existing, next string) string {
	existing = strings.TrimSpace(existing)
	next = strings.TrimSpace(next)
	if existing == "" {
		return next
	}
	if next == "" {
		return existing
	}
	return existing + "; " + next
}

func firstNonEmptyRoute(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
