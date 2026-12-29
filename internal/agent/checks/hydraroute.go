package checks

import (
	"context"
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// HydraRouteCheck queries /api/system/hydraroute-status and interprets it
// through the configured routing mechanisms. A stopped HydraRoute is a problem
// only when enabled HR-Neo/HydraRoute rules need it.
type HydraRouteCheck struct {
	Client *awgmgr.Client
	// Policies читает сводку политик доступа (actions.PolicyBriefs, проводка в
	// cmd/agent): checks не может импортировать actions -- тот импортирует
	// checks. Получает уже прочитанный список DNS-правил. nil -- сводки нет.
	Policies func(ctx context.Context, dns []awgmgr.DNSRoute) ([]wire.PolicyBrief, error)
}

func (h HydraRouteCheck) Name() string { return "hydraroute" }

func (h HydraRouteCheck) Run(ctx context.Context, _ Deps) wire.Check {
	start := time.Now()
	st, err := h.Client.HydraRouteStatus(ctx)
	endpointMissing := false
	if err != nil {
		if !awgmgr.IsEndpointMissing(err) {
			// Статус не прочитался: об установке и запуске проверка ничего не узнала.
			// Fail здесь превращался в тревогу «HydraRoute не установлен» при молчащем
			// awg-manager (контур S11); о самом демоне говорит проверка awg_manager.
			return Unverified("hydraroute", start, "HydraRoute status unreadable: "+err.Error(), nil)
		}
		endpointMissing = true
		st = &awgmgr.HydraRouteStatus{}
	}
	mechs, mechErr := h.detectRouteMechanisms(ctx)
	details := map[string]any{
		"installed": st.Installed,
		"running":   st.Running,
	}
	if endpointMissing {
		details["hydraroute_endpoint_missing"] = true
	}
	mechs.addDetails(details)
	if mechErr != nil {
		details["mechanism_probe_error"] = mechErr.Error()
	}
	// On an active sing-box router, HR-Neo/HydraRoute is bypassed — sing-box is
	// the real router (deviceMode routes per its own policy via the AWG tunnels)
	// — so a stopped or absent HydraRoute is not an incident, even when stale
	// enabled hydraroute DNS rules still linger in awg-manager config.
	if mechs.SingboxRouterActive {
		details["ignored_singbox_router"] = true
		return OK("hydraroute", start, details)
	}
	if mechs.SingboxRouterEnabled && !mechs.SingboxRouterActive {
		return Fail("hydraroute", start, "sing-box router enabled but not active", details)
	}
	if mechs.AWGMRouteActive {
		details["ignored_awgm_route"] = true
		return OK("hydraroute", start, details)
	}
	if mechs.AWGMRouteEnabled && !mechs.AWGMRouteActive {
		return Fail("hydraroute", start, "AWGM Route enabled but not active", details)
	}
	h.addPolicies(ctx, mechs, details)
	if endpointMissing {
		if mechErr != nil {
			return Unverified("hydraroute", start, "routing rules unreadable: cannot tell whether HydraRoute is needed", details)
		}
		if mechs.hrneoRequired() {
			return Unverified("hydraroute", start, "HydraRoute status endpoint missing while HR-Neo routes are active", details)
		}
		return OK("hydraroute", start, details)
	}
	if !st.Installed {
		if mechs.hrneoRequired() {
			return Fail("hydraroute", start, "required by active HR-Neo routes but not installed", details)
		}
		if mechErr != nil {
			// CHK-07: правила не прочитались -- нужен ли HydraRoute,
			// неизвестно; «ok» было бы неправдой, тревога -- догадкой.
			return Unverified("hydraroute", start, "routing rules unreadable: cannot tell whether HydraRoute is needed", details)
		}
		return OK("hydraroute", start, details)
	}
	if !st.Running {
		if mechs.hrneoRequired() {
			return Fail("hydraroute", start, "installed but not running; HR-Neo routes are active", details)
		}
		if mechErr == nil {
			details["ignored_not_running"] = true
			return OK("hydraroute", start, details)
		}
		return Unverified("hydraroute", start, "routing rules unreadable: cannot tell whether installed HydraRoute is needed", details)
	}
	return OK("hydraroute", start, details)
}

type routeMechanisms struct {
	// dns -- прочитанный список DNS-правил; nil, если чтение не удалось.
	// Нужен сводке политик, чтобы не читать его второй раз.
	dns                  []awgmgr.DNSRoute
	dnsRead              bool
	HRNeoRoutes          int
	NDMSRoutes           int
	StaticRoutes         int
	StaticRoutesError    string
	ClientRoutes         int
	ClientRoutesError    string
	SingboxInstalled     bool
	SingboxRouterEnabled bool
	SingboxRouterActive  bool
	SingboxRuleCount     int
	SingboxRuleSetCount  int
	SingboxDeviceCount   int
	SingboxVersion       string
	AutolistKnown        bool
	AutolistActive       bool
	AutolistError        string
	ActiveBackend        string
	SystemInfoError      string
	AWGMRouteEnabled     bool
	AWGMRouteActive      bool
	AWGMRouteMode        string
	AWGMRouteVersion     string
	AWGMRouteRuleCount   int
}

func (h HydraRouteCheck) detectRouteMechanisms(ctx context.Context) (routeMechanisms, error) {
	var out routeMechanisms
	// Best-effort: check sing-box router first (/api/singbox/router/status on
	// 2.21.x+ with settings fallback for <= 2.20.x) so active sing-box routers
	// don't depend on multi-MB route lists succeeding.
	if sb, err := h.Client.EffectiveSingboxRouter(ctx); err == nil && sb != nil {
		out.SingboxRouterEnabled = sb.Enabled
		out.SingboxRouterActive = sb.Active
		out.SingboxRuleCount = sb.RuleCount
		out.SingboxRuleSetCount = sb.RuleSetCount
		out.SingboxDeviceCount = sb.DeviceCount
	}
	if al, err := h.Client.AutolistStatus(ctx); err == nil && al != nil && al.Installed && al.Enabled {
		out.AutolistKnown = true
		out.AutolistActive = al.Running
		if !al.Running && al.LastError != "" {
			out.AutolistError = al.LastError
		}
	}
	if ar, err := h.Client.AWGMRouteStatus(ctx); err == nil && ar != nil {
		out.AWGMRouteEnabled = ar.IsEnabled()
		out.AWGMRouteActive = ar.IsActive()
		out.AWGMRouteMode = strings.TrimSpace(ar.Mode)
		out.AWGMRouteVersion = strings.TrimSpace(ar.Version)
		out.AWGMRouteRuleCount = ar.EffectiveRuleCount()
	}
	dns, err := h.Client.ListDNSRoutes(ctx)
	if err != nil {
		return out, err
	}
	out.dns, out.dnsRead = dns, true
	for _, route := range dns {
		if !route.Enabled {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(route.Backend)) {
		case "hydraroute":
			out.HRNeoRoutes++
		case "ndms":
			out.NDMSRoutes++
		}
	}
	statics, err := h.Client.ListStaticRoutes(ctx)
	if err != nil {
		// hrneoRequired() depends only on HRNeoRoutes from ListDNSRoutes; keep
		// ListStaticRoutes best-effort so a static-route timeout doesn't turn
		// healthy NDMS/kernel routers into chronic "unverified" spam.
		out.StaticRoutesError = err.Error()
	} else {
		for _, route := range statics {
			if route.Enabled {
				out.StaticRoutes++
			}
		}
	}
	clients, err := h.Client.ListClientRoutes(ctx)
	if err != nil {
		out.ClientRoutesError = err.Error()
	} else {
		for _, route := range clients {
			if route.Enabled {
				out.ClientRoutes++
			}
		}
	}
	info, err := h.Client.SystemInfo(ctx)
	if err != nil {
		out.SystemInfoError = err.Error()
		return out, nil
	}
	out.ActiveBackend = strings.TrimSpace(info.ActiveBackend)
	out.SingboxInstalled = info.Singbox.Installed || strings.Contains(strings.ToLower(out.ActiveBackend), "sing")
	out.SingboxVersion = strings.TrimSpace(info.Singbox.Version)
	return out, nil
}

// addPolicies кладёт в details сводку политик: кто несёт обход сейчас и что
// в запасе (details["policies"]). Экран без неё угадывал несущий туннель и
// красил живой обход тревогой запасного (workrouter, 18.09.2026). Ошибка
// чтения -- policies_error, проверка от неё не падает: HydraRoute не сломан.
// Сборка без политик -- поля нет вовсе. Без прочитанных правил сводку не
// строим: её счётчики были бы нулями от незнания.
func (h HydraRouteCheck) addPolicies(ctx context.Context, m routeMechanisms, details map[string]any) {
	if h.Policies == nil || !m.dnsRead {
		return
	}
	briefs, err := h.Policies(ctx, m.dns)
	if err != nil {
		details["policies_error"] = err.Error()
		return
	}
	if briefs != nil {
		details["policies"] = briefs
	}
}

func (m routeMechanisms) hrneoRequired() bool {
	return m.HRNeoRoutes > 0
}

func (m routeMechanisms) addDetails(details map[string]any) {
	details["routes_hrneo"] = m.HRNeoRoutes
	details["routes_ndms"] = m.NDMSRoutes
	details["routes_static"] = m.StaticRoutes
	if m.ClientRoutes > 0 {
		details["routes_client"] = m.ClientRoutes
	}
	details["hrneo_required"] = m.hrneoRequired()
	if m.ActiveBackend != "" {
		details["active_backend"] = m.ActiveBackend
	}
	details["singbox_installed"] = m.SingboxInstalled
	details["singbox_router_active"] = m.SingboxRouterActive
	if m.SingboxRouterEnabled && !m.SingboxRouterActive {
		details["singbox_router_enabled"] = true
	}
	if m.SingboxRuleCount > 0 {
		details["singbox_rules"] = m.SingboxRuleCount
	}
	if m.SingboxRuleSetCount > 0 {
		details["singbox_rulesets"] = m.SingboxRuleSetCount
	}
	if m.SingboxDeviceCount > 0 {
		details["singbox_devices"] = m.SingboxDeviceCount
	}
	if m.AutolistKnown {
		details["autolist_active"] = m.AutolistActive
		if m.AutolistError != "" {
			details["autolist_error"] = m.AutolistError
		}
	}
	if m.AWGMRouteActive || m.AWGMRouteEnabled {
		details["awgm_route_active"] = m.AWGMRouteActive
		if m.AWGMRouteEnabled && !m.AWGMRouteActive {
			details["awgm_route_enabled"] = true
		}
		if m.AWGMRouteMode != "" {
			details["awgm_route_mode"] = m.AWGMRouteMode
		}
		if m.AWGMRouteVersion != "" {
			details["awgm_route_version"] = m.AWGMRouteVersion
		}
		if m.AWGMRouteRuleCount > 0 {
			details["awgm_route_rules"] = m.AWGMRouteRuleCount
		}
	}
	if m.SingboxVersion != "" {
		details["singbox_version"] = m.SingboxVersion
	}
	if m.SystemInfoError != "" {
		details["system_info_error"] = m.SystemInfoError
	}
	if m.StaticRoutesError != "" {
		details["static_routes_error"] = m.StaticRoutesError
	}
	if m.ClientRoutesError != "" {
		details["client_routes_error"] = m.ClientRoutesError
	}
}
