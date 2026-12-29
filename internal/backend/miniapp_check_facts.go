package backend

import (
	"encoding/json"
	"net"
	"net/url"
	"strings"
)

// miniappCheckFacts — измеримое, что проверка узнала о роутере.
//
// Это БЕЛЫЙ СПИСОК, а не проброс events.details_json наружу, ровно по той же
// причине, что и miniappTunnel: в том же details агент держит топологию
// (base_url, router_ip, via_interface, поимённые списки целей), которая
// уместна на админском дашборде и не должна доезжать до оператора мини-аппа.
// Сюда попадают только числа и версии — то, что экран диагностики печатает
// значением строки данных.
//
// Указатели там, где значимо ОТСУТСТВИЕ: агент постарше или неразобранный
// details обязан отрисоваться как «неизвестно», а не как ноль. Ноль про
// проваленные резолверы и «мы не знаем, сколько их» — разные ответы.
type miniappCheckFacts struct {
	// dns
	Resolvers       *int `json:"resolvers,omitempty"`
	ResolversFailed *int `json:"resolvers_failed,omitempty"`
	RKNProbed       *int `json:"rkn_probed,omitempty"`
	RKNSuspect      *int `json:"rkn_suspect,omitempty"`
	// hydraroute
	RoutesHRNeo          *int   `json:"routes_hr_neo,omitempty"`
	RoutesNDMS           *int   `json:"routes_ndms,omitempty"`
	RoutesStatic         *int   `json:"routes_static,omitempty"`
	RoutesClient         *int   `json:"routes_client,omitempty"`
	ActiveBackend        string `json:"active_backend,omitempty"`
	SingboxRouterActive  bool   `json:"singbox_router_active,omitempty"`
	SingboxRouterEnabled bool   `json:"singbox_router_enabled,omitempty"`
	AutolistActive       bool   `json:"autolist_active,omitempty"`
	AWGMRouteActive      bool   `json:"awgm_route_active,omitempty"`
	AWGMRouteEnabled     bool   `json:"awgm_route_enabled,omitempty"`
	AWGMRouteMode        string `json:"awgm_route_mode,omitempty"`
	AWGMRouteVersion     string `json:"awgm_route_version,omitempty"`
	AWGMRouteRules       *int   `json:"awgm_route_rules,omitempty"`
	// awg_manager
	Version  string `json:"version,omitempty"`
	Firmware string `json:"firmware,omitempty"`
	// Модуль ядра AmneziaWG: обновление панели может его сменить, и тогда
	// туннели поднимутся только после перезагрузки роутера. KmodLoaded --
	// указатель: молчание старого агента обязано отрисоваться как
	// «неизвестно», а «не загружен» -- это уже поломка, и путать их нельзя.
	KmodVersion string `json:"kmod_version,omitempty"`
	KmodModel   string `json:"kmod_model,omitempty"`
	KmodLoaded  *bool  `json:"kmod_loaded,omitempty"`
	// external_reach
	TargetsTotal    *int `json:"targets_total,omitempty"`
	TargetsFailed   *int `json:"targets_failed,omitempty"`
	TargetsDegraded *int `json:"targets_degraded,omitempty"`
}

// checkDetails — форма details_json, из которой белый список и собирается.
// Ключи здесь и в internal/agent/checks обязаны совпадать; расходятся они
// молча, поэтому тест на каждую группу полей сидит рядом.
type checkDetails struct {
	// dns (checks/dns.go)
	Endpoints   *int `json:"endpoints"`
	FailedCount *int `json:"failed_count"`
	RKNProbed   *int `json:"rkn_probed"`
	RKNSuspect  *int `json:"rkn_suspect"`
	// hydraroute (checks/hydraroute.go)
	RoutesHRNeo          *int   `json:"routes_hrneo"`
	RoutesNDMS           *int   `json:"routes_ndms"`
	RoutesStatic         *int   `json:"routes_static"`
	RoutesClient         *int   `json:"routes_client"`
	ActiveBackend        string `json:"active_backend"`
	SingboxRouterActive  bool   `json:"singbox_router_active"`
	SingboxRouterEnabled bool   `json:"singbox_router_enabled"`
	AutolistActive       bool   `json:"autolist_active"`
	AWGMRouteActive      bool   `json:"awgm_route_active"`
	AWGMRouteEnabled     bool   `json:"awgm_route_enabled"`
	AWGMRouteMode        string `json:"awgm_route_mode"`
	AWGMRouteVersion     string `json:"awgm_route_version"`
	AWGMRouteRules       *int   `json:"awgm_route_rules"`
	// awg_manager (checks/awgmgr_check.go)
	Version     string `json:"version"`
	Firmware    string `json:"firmware"`
	KmodVersion string `json:"kernel_module_version"`
	KmodModel   string `json:"kernel_module_model"`
	KmodLoaded  *bool  `json:"kernel_module_loaded"`
	// external_reach (checks/external_reach.go): провалы и деградации приезжают
	// СПИСКАМИ объектов с именами и ошибками целей. Наружу идёт их количество:
	// «1 из 3» — это ответ, а имена целей — то, чего мини-аппу знать незачем.
	TargetsTotal    *int              `json:"targets_total"`
	TargetsFailed   []json.RawMessage `json:"targets_failed"`
	TargetsDegraded []json.RawMessage `json:"targets_degraded"`
}

// miniappCheckFactsFrom строит проекцию по имени проверки. Имя обязательно:
// одни и те же ключи у разных проверок значат разное (routes_static есть и у
// hydraroute, и у туннеля), и разбирать details «вообще» значило бы смешать
// их в одну кучу.
//
// Проверки туннелей своей проекции здесь не получают: у них уже есть
// miniappTunnel, и второй набор тех же чисел рядом развёл бы два источника
// правды об одном.
func miniappCheckFactsFrom(checkName, detailsJSON string) *miniappCheckFacts {
	if strings.TrimSpace(detailsJSON) == "" || strings.HasPrefix(checkName, miniappTunnelPrefix) {
		return nil
	}
	var d checkDetails
	if err := json.Unmarshal([]byte(detailsJSON), &d); err != nil {
		return nil
	}
	switch checkName {
	case "dns":
		if d.Endpoints == nil && d.FailedCount == nil && d.RKNProbed == nil {
			return nil
		}
		return &miniappCheckFacts{
			Resolvers:       d.Endpoints,
			ResolversFailed: d.FailedCount,
			RKNProbed:       d.RKNProbed,
			RKNSuspect:      d.RKNSuspect,
		}
	case "hydraroute":
		if d.RoutesHRNeo == nil && d.RoutesNDMS == nil && d.RoutesStatic == nil && d.RoutesClient == nil &&
			!d.AutolistActive && !d.SingboxRouterActive && !d.SingboxRouterEnabled &&
			!d.AWGMRouteActive && !d.AWGMRouteEnabled && d.AWGMRouteRules == nil && d.ActiveBackend == "" {
			return nil
		}
		return &miniappCheckFacts{
			RoutesHRNeo:          d.RoutesHRNeo,
			RoutesNDMS:           d.RoutesNDMS,
			RoutesStatic:         d.RoutesStatic,
			RoutesClient:         d.RoutesClient,
			ActiveBackend:        d.ActiveBackend,
			SingboxRouterActive:  d.SingboxRouterActive,
			SingboxRouterEnabled: d.SingboxRouterEnabled,
			AutolistActive:       d.AutolistActive,
			AWGMRouteActive:      d.AWGMRouteActive,
			AWGMRouteEnabled:     d.AWGMRouteEnabled,
			AWGMRouteMode:        d.AWGMRouteMode,
			AWGMRouteVersion:     d.AWGMRouteVersion,
			AWGMRouteRules:       d.AWGMRouteRules,
		}
	case "awg_manager":
		if d.Version == "" && d.Firmware == "" && d.KmodVersion == "" {
			return nil
		}
		return &miniappCheckFacts{
			Version:     d.Version,
			Firmware:    d.Firmware,
			KmodVersion: d.KmodVersion,
			KmodModel:   d.KmodModel,
			KmodLoaded:  d.KmodLoaded,
		}
	case "external_reach":
		if d.TargetsTotal == nil {
			return nil
		}
		failed := len(d.TargetsFailed)
		degraded := len(d.TargetsDegraded)
		facts := &miniappCheckFacts{TargetsTotal: d.TargetsTotal, TargetsFailed: &failed}
		if degraded > 0 {
			facts.TargetsDegraded = &degraded
		}
		return facts
	default:
		return nil
	}
}

// miniappCheckDetailsFrom — белый список details для проверок, чей ответ экран
// строит из формы, а не из чисел. Ключи совпадают с агентом:
// checks/dns_split.go, dnswatch/check.go и checks/entware_space.go.
// Строки апстримов сторожа (foreign, ru, leftover, missing) несут адреса
// серверов и наружу не идут.
type miniappVPNDNSItem struct {
	Scope     string   `json:"scope"`
	Name      string   `json:"name,omitempty"`
	Iface     string   `json:"iface,omitempty"`
	Transport string   `json:"transport,omitempty"`
	Providers []string `json:"providers,omitempty"`
	Domains   int      `json:"domains,omitempty"`
}

type miniappDNSEndpoint struct {
	Type       string `json:"type,omitempty"`
	Target     string `json:"target,omitempty"`
	Skipped    bool   `json:"skipped,omitempty"`
	SkipReason string `json:"skip_reason,omitempty"`
	Reachable  bool   `json:"reachable"`
	Err        string `json:"err,omitempty"`
	RKNStatus  string `json:"rkn_status,omitempty"`
}

func isCGNATIP(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	return ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127
}

func sanitizeMiniappDNSIP(ip net.IP) (string, bool) {
	if ip == nil {
		return "", false
	}
	if ip.IsLoopback() {
		return "локальный DNS", true
	}
	if ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || isCGNATIP(ip) {
		return "внутренний DNS", true
	}
	return "", false
}

func sanitizeMiniappDNSTarget(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://") {
		u, err := url.Parse(s)
		if err != nil || u.Host == "" {
			return "DoH-сервер"
		}
		if label, internal := sanitizeMiniappDNSIP(net.ParseIP(u.Hostname())); internal {
			return label
		}
		return u.Host
	}
	host := s
	if h, _, err := net.SplitHostPort(s); err == nil {
		host = h
	}
	if label, internal := sanitizeMiniappDNSIP(net.ParseIP(strings.Trim(host, "[]"))); internal {
		return label
	}
	return s
}

func sanitizeMiniappDNSError(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	low := strings.ToLower(s)
	switch {
	case strings.Contains(low, "hrdns_not_running") || strings.Contains(low, "hrdns") && strings.Contains(low, "not running"):
		return "HydraRoute DNS не запущен"
	case strings.Contains(low, "operation not permitted") || strings.Contains(low, "eperm"):
		return "заблокировано файрволом роутера"
	case strings.Contains(low, "permission denied"):
		return "нет доступа"
	case strings.Contains(low, "no such host"):
		return "адрес сервера не найден"
	case strings.Contains(low, "connection refused"):
		return "сервер отклонил подключение"
	case strings.Contains(low, "timeout") || strings.Contains(low, "timed out") || strings.Contains(low, "deadline exceeded"):
		return "сервер не ответил вовремя"
	case strings.Contains(low, "x509") || strings.Contains(low, "certificate") || strings.Contains(low, "tls"):
		return "ошибка защищённого соединения"
	case strings.Contains(low, "eof") || strings.Contains(low, "connection reset"):
		return "соединение оборвалось"
	case strings.Contains(low, "network is unreachable") || strings.Contains(low, "no route to host"):
		return "сеть недоступна"
	case strings.Contains(low, "ru upstreams unreachable"):
		return "российские серверы DNS не отвечают"
	default:
		return "ошибка проверки DNS"
	}
}

func miniappCheckDetailsFrom(checkName, detailsJSON string) map[string]any {
	var strKeys, boolKeys []string
	switch checkName {
	case "dns", "dns_ru":
		// handled below via unverified/error allowlist (+ endpoints_detail for dns)
	case "dns_split":
		strKeys = []string{"resolves", "route", "route_tunnel", "checked_at", "engine", "foreign_verdict", "foreign_route", "foreign_route_tunnel"}
		boolKeys = []string{"hrdns_running"}
	case "resolver_guard":
		strKeys = []string{"mode", "reason", "since", "idle_reason"}
		boolKeys = []string{"idle", "ready"}
	case "entware_space":
		boolKeys = []string{"low"}
	default:
		return nil
	}
	if strings.TrimSpace(detailsJSON) == "" {
		return nil
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal([]byte(detailsJSON), &raw) != nil {
		return nil
	}
	out := map[string]any{}
	if checkName == "dns" || checkName == "dns_ru" {
		var unverified bool
		if v, ok := raw["unverified"]; ok && json.Unmarshal(v, &unverified) == nil && unverified {
			out["unverified"] = true
		}
		var errMsg string
		if v, ok := raw["error"]; ok && json.Unmarshal(v, &errMsg) == nil {
			if clean := sanitizeMiniappDNSError(errMsg); clean != "" {
				out["error"] = clean
			}
		}
		var warnings []string
		if v, ok := raw["dns_warnings"]; ok && json.Unmarshal(v, &warnings) == nil && len(warnings) > 0 {
			out["dns_warnings"] = warnings
		}
		if checkName == "dns" {
			var eps []struct {
				Type       string `json:"type"`
				Target     string `json:"target"`
				Skipped    bool   `json:"skipped"`
				SkipReason string `json:"skip_reason"`
				Reachable  bool   `json:"reachable"`
				Err        string `json:"err"`
				RKNStatus  string `json:"rkn_status"`
			}
			if v, ok := raw["endpoints_detail"]; ok && json.Unmarshal(v, &eps) == nil && len(eps) > 0 {
				safe := make([]miniappDNSEndpoint, 0, len(eps))
				for _, ep := range eps {
					safe = append(safe, miniappDNSEndpoint{
						Type:       ep.Type,
						Target:     sanitizeMiniappDNSTarget(ep.Target),
						Skipped:    ep.Skipped,
						SkipReason: ep.SkipReason,
						Reachable:  ep.Reachable,
						Err:        sanitizeMiniappDNSError(ep.Err),
						RKNStatus:  ep.RKNStatus,
					})
				}
				out["endpoints_detail"] = safe
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	for _, k := range strKeys {
		var s string
		if v, ok := raw[k]; ok && json.Unmarshal(v, &s) == nil && s != "" {
			out[k] = s
		}
	}
	for _, k := range boolKeys {
		var b *bool
		if v, ok := raw[k]; ok && json.Unmarshal(v, &b) == nil && b != nil {
			out[k] = *b
		}
	}
	if checkName == "dns_split" {
		var zones map[string]string
		if v, ok := raw["zones"]; ok && json.Unmarshal(v, &zones) == nil && len(zones) > 0 {
			out["zones"] = zones
		}
		for _, k := range []string{"ru_providers", "foreign_providers", "hrdns_warnings"} {
			var provs []string
			if v, ok := raw[k]; ok && json.Unmarshal(v, &provs) == nil && len(provs) > 0 {
				out[k] = provs
			}
		}
		var vpnDNS []miniappVPNDNSItem
		if v, ok := raw["vpn_dns"]; ok && json.Unmarshal(v, &vpnDNS) == nil && len(vpnDNS) > 0 {
			out["vpn_dns"] = vpnDNS
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
