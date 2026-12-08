package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// Ответы «роутера, которого нет». Собираются из настоящих типов wire, а не из
// строк с JSON: строка разъедется с форматом на первой же правке поля, и
// песочница начнёт показывать экраны, которых в жизни не бывает, -- то есть
// ровно то враньё, против которого написано это приложение.
//
// Экран, который не получил разбираемый ответ, честно говорит «снимок не
// разобрать». Это правильно, но проверять на таком ответе можно только одну
// ветку из десяти -- поэтому здесь лежат данные, а не заглушки.
func sandboxOutput(routerID int64, action string, args map[string]any) string {
	switch action {
	case "opkg_cron_status", "opkg_cron_install", "opkg_inventory_install", "opkg_cron_logs", "opkg_cron_remove":
		return mustJSON(sandboxOpkgCron(action, args))
	case "entware_clean_status", "entware_clean_install", "entware_clean_run", "entware_clean_logs", "entware_clean_remove":
		return mustJSON(sandboxEntwareClean(action, args))
	case "route_status", "tunnels_status":
		snap := routeSnapshot(routerState(routerID))
		if action == "tunnels_status" {
			snap.Rules = nil
		}
		return mustJSON(snap)
	case "tunnel_import":
		// Лесенка автопочинки (v0.54) кладёт конфиг в ТОТ ЖЕ VPN-туннель
		// (target_id): агент отвечает «заменён», и нового туннеля нет.
		if target := argString(args, "target_id", ""); target != "" {
			return fmt.Sprintf("✅ Туннель %q заменён (id=%s)", argString(args, "name", "amnezia_nl"), target)
		}
		// Мастер вытаскивает идентификатор нового туннеля из этой строки:
		// формат ровно тот, что печатает агент. Соврать здесь форматом --
		// значит проверять экран на ответе, которого не бывает.
		id := importTunnel(argString(args, "name", "amnezia_nl"))
		return fmt.Sprintf("✅ Туннель %q создан (id=%s)", argString(args, "name", "amnezia_nl"), id)
	case "tunnel_analyze":
		return mustJSON(sandboxAnalyze(argString(args, "conf", "")))
	case "tunnel_delete":
		id := argString(args, "tunnel_id", "")
		deleteTunnel(id)
		return fmt.Sprintf("tunnel %s deleted", id)
	case "hrneo_inventory":
		return mustJSON(hrneoInventory(routerState(routerID)))
	case "service_restart":
		name := argString(args, "name", "")
		switch name {
		case "hrneo_start", "hrneo_stop":
			setHRNeoRunning(routerID, name == "hrneo_start")
			return "hrneo " + strings.TrimPrefix(name, "hrneo_") + " sent"
		}
		return "песочница: service_restart " + name + " выполнен"
	case "route_policy_promote":
		promoteTunnel(argString(args, "tunnel_id", ""))
		return "политика переведена на " + argString(args, "tunnel_id", "")
	case "tunnel_power":
		on, _ := args["on"].(bool)
		setTunnelPower(argString(args, "tunnel_id", ""), on)
		return "интерфейс переключён"
	case "tunnel_traffic":
		return mustJSON(tunnelTraffic(argString(args, "tunnel_id", "awg12"), argString(args, "period", "24h")))
	case "diag_report":
		return mustJSON(diagReport())
	case "diag_now":
		return mustJSON(diagNowReport(time.Now()))
	case "route_lookup":
		return mustJSON(routeLookup(argString(args, "domain", "")))
	// Гео-теги HydraRoute Neo для вкладки «Гео»: горстка из ~1800 живых, чтобы
	// поиск показал ранжирование и оба типа.
	case "route_geo_tags":
		return mustJSON(wire.RouteGeoTags{Tags: []wire.RouteGeoTag{
			{Kind: "geoip", Name: "RU", Count: 16044},
			{Kind: "geoip", Name: "TELEGRAM", Count: 12},
			{Kind: "geoip", Name: "YOUTUBE", Count: 7},
			{Kind: "geosite", Name: "CATEGORY-YOUTUBE-RU", Count: 2},
			{Kind: "geosite", Name: "GITHUB", Count: 41},
			{Kind: "geosite", Name: "TELEGRAM", Count: 30},
			{Kind: "geosite", Name: "YOUTUBE", Count: 55},
			{Kind: "geosite", Name: "YOUTUBE-MUSIC", Count: 3},
		}})
	// Мастер сверяет адреса выхода этими двумя командами (а не exit_ip_*):
	// адрес через туннель обязан отличаться от прямого, иначе трафик мимо
	// VPN, и шаг проверки честно проваливается.
	case "check_direct", "exit_ip_direct":
		return "Проверка напрямую\nExit IP: 203.0.113.1"
	case "check_via_tunnel", "exit_ip_tunnel", "exit_ip":
		return "Проверка через туннель\nExit IP: 203.0.113.9"
	// Замер выхода по конкретному VPN-туннелю (агент v0.47+): им лесенка
	// автопочинки доказывает ступень. Выход через туннель отличается от
	// прямого -- ступень считается доказанной.
	case "exit_ip_probe":
		changed := true
		return mustJSON(wire.ExitProbe{
			VPNIP: "203.0.113.9", DirectIP: "198.51.100.1", Changed: &changed,
			Source: "awgm", At: time.Now().UTC(),
		})
	case "tunnel_restart":
		return "VPN-туннель " + argString(args, "tunnel_id", "") + " перезапущен"
	// Осмотр -- тем форматом, каким его пишет агент
	// (internal/agent/actions/router_doctor.go): одно замечание, чтобы итог
	// «Проверить все» на экране «Парк» показывал ветку «проблемы у N».
	case "router_doctor":
		return strings.Join([]string{
			"🩺 Проверка роутера",
			"✅ awg-manager API: 2.19.1",
			"✅ tunnels: 2 up",
			"⚠️ pingcheck: disabled",
		}, "\n")
	// Аудит -- настоящим wire.VersionAudit: доступна новая прошивка.
	case "version_audit":
		installed := true
		return mustJSON(wire.VersionAudit{
			AwgmgrVersion:   "2.19.1",
			AwgmgrRunning:   true,
			HrneoInstalled:  &installed,
			HrneoRunning:    true,
			HrneoVersion:    "3.18.3",
			FirmwareCurrent: "4.2.7",
			FirmwareAvail:   "4.3.0",
		})
	case "recheck":
		return "проверки перезапущены"
	default:
		return "песочница: " + action + " выполнен"
	}
}

func argString(args map[string]any, key, def string) string {
	if v, ok := args[key].(string); ok && v != "" {
		return v
	}
	return def
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// Парк из двух линий: одна несёт трафик, вторая готова подхватить. Плюс
// политика с цепочкой и правила -- без них экраны «Туннели» и «Маршруты»
// показывают форму, но не смысл.
// Состояние «роутера» между командами. Мастер замены -- цепочка из шести
// шагов, и каждый следующий смотрит на последствия предыдущего: без памяти
// песочница проверяла бы только первый.
//
// Цикл 4: VPN-туннель можно удалить (deleted), HydraRoute Neo -- остановить
// и запустить (hrneoStopped), главный выход роутера задаётся флагом -egress.
//
// HydraRoute Neo -- единственное, что у роутеров песочницы своё (hrneoStopped
// по id роутера): один роутер засеян остановленным, чтобы лист «Запустить»
// было на чём открыть, пока на остальных проверяется «Остановить».
var sandboxRouter = struct {
	mu           sync.Mutex
	imported     []wire.TunnelMeta
	active       string
	disabled     map[string]bool
	deleted      map[string]bool
	hrneoStopped map[int64]bool
	// own -- VPN-туннели, которые есть только у одного роутера (v0.54:
	// туннель со своего сервера у sandbox-broken). Стоят запасными в общем
	// наборе правил этого роутера.
	own    map[int64][]wire.TunnelMeta
	egress string
	nextID int
	// work -- id роутера sandbox-work: его снимок маршрутов свой (снимок
	// прода workrouter 18.09, seedWorkChecks), а не общий.
	work int64
}{active: "awg12", disabled: map[string]bool{}, deleted: map[string]bool{}, hrneoStopped: map[int64]bool{}, own: map[int64][]wire.TunnelMeta{}, egress: wire.DefaultEgressDirect, nextID: 21}

type routerSnapshotState struct {
	work         bool
	imported     []wire.TunnelMeta
	active       string
	disabled     map[string]bool
	deleted      map[string]bool
	hrneoStopped bool
	own          []wire.TunnelMeta
	egress       string
}

func routerState(routerID int64) routerSnapshotState {
	sandboxRouter.mu.Lock()
	defer sandboxRouter.mu.Unlock()
	st := routerSnapshotState{active: sandboxRouter.active, disabled: map[string]bool{}, deleted: map[string]bool{},
		hrneoStopped: sandboxRouter.hrneoStopped[routerID], egress: sandboxRouter.egress,
		work: routerID != 0 && routerID == sandboxRouter.work}
	st.imported = append(st.imported, sandboxRouter.imported...)
	st.own = append(st.own, sandboxRouter.own[routerID]...)
	for k, v := range sandboxRouter.disabled {
		st.disabled[k] = v
	}
	for k, v := range sandboxRouter.deleted {
		st.deleted[k] = v
	}
	return st
}

// setSandboxEgress -- главный выход роутера: "direct" или id VPN-туннеля
// (флаг -egress). С -egress=awg14 пустой «vpn-spare» -- главный выход, и
// удаление отвечает tunnel_is_default.
func setSandboxEgress(egress string) {
	sandboxRouter.mu.Lock()
	defer sandboxRouter.mu.Unlock()
	sandboxRouter.egress = egress
}

// addRouterTunnel -- VPN-туннель только этого роутера, запасным звеном его
// общего набора правил.
func addRouterTunnel(routerID int64, t wire.TunnelMeta) {
	sandboxRouter.mu.Lock()
	defer sandboxRouter.mu.Unlock()
	for _, have := range sandboxRouter.own[routerID] {
		if have.ID == t.ID {
			return
		}
	}
	sandboxRouter.own[routerID] = append(sandboxRouter.own[routerID], t)
}

func deleteTunnel(id string) {
	if id == "" {
		return
	}
	sandboxRouter.mu.Lock()
	defer sandboxRouter.mu.Unlock()
	sandboxRouter.deleted[id] = true
}

func setHRNeoRunning(routerID int64, on bool) {
	sandboxRouter.mu.Lock()
	defer sandboxRouter.mu.Unlock()
	sandboxRouter.hrneoStopped[routerID] = !on
}

// sandboxAnalyze -- ответ tunnel_analyze в форме агента (actions/analyze.go):
// конфиг со строкой BADCONF модуль «не примет», с WARNCONF -- примет с
// замечанием, прочие -- чистые.
func sandboxAnalyze(confB64 string) map[string]any {
	raw, _ := base64.StdEncoding.DecodeString(confB64)
	conf := string(raw)
	out := map[string]any{"supported": true, "version": "2.0", "errors": []any{}, "warnings": []any{}}
	if strings.Contains(conf, "BADCONF") {
		out["errors"] = []any{map[string]string{"code": "h1_h2_overlap", "message": "H1 и H2 пересекаются: модуль роутера такой конфиг не примет"}}
	}
	if strings.Contains(conf, "WARNCONF") {
		out["warnings"] = []any{map[string]string{"code": "mtu_low", "message": "MTU меньше 1280: возможны обрывы на больших пакетах"}}
	}
	return out
}

// hrneoInventory -- правила HydraRoute Neo в форме wire.HRNeoInventory.
func hrneoInventory(st routerSnapshotState) wire.HRNeoInventory {
	return wire.HRNeoInventory{
		Status: wire.HRStatus{Installed: true, Running: !st.hrneoStopped},
		Rules: []wire.HRNeoRule{
			{ID: "hr-figma", Name: "Figma", Enabled: true, Mode: "policy", PolicyName: "HydraRoute", Domains: []string{"figma.com", "figmausercontent.com"}},
			{ID: "hr-github", Name: "GitHub", Enabled: true, Mode: "policy", PolicyName: "HydraRoute", Domains: []string{"github.com", "githubusercontent.com"}, Routes: []string{"203.0.113.0/24"}},
			{ID: "hr-old", Name: "Старое правило", Enabled: false, Bind: "OpkgTun10", Domains: []string{"old.example.com"}},
		},
	}
}

func importTunnel(name string) string {
	sandboxRouter.mu.Lock()
	defer sandboxRouter.mu.Unlock()
	id := fmt.Sprintf("awg%d", sandboxRouter.nextID)
	sandboxRouter.nextID++
	sandboxRouter.imported = append(sandboxRouter.imported, wire.TunnelMeta{
		ID: id, Name: name, Iface: "nwg" + id, Type: "managed",
		Enabled: true, Available: true, Status: "up",
		HasHandshake: true, HandshakeAge: 5, PingStatus: "ok", RestartMethod: "control",
	})
	return id
}

func promoteTunnel(id string) {
	if id == "" {
		return
	}
	sandboxRouter.mu.Lock()
	defer sandboxRouter.mu.Unlock()
	sandboxRouter.active = id
}

func setTunnelPower(id string, on bool) {
	if id == "" {
		return
	}
	sandboxRouter.mu.Lock()
	defer sandboxRouter.mu.Unlock()
	sandboxRouter.disabled[id] = !on
}

// setWorkRouter -- какой роутер песочницы показывает снимок workrouter.
func setWorkRouter(routerID int64) {
	sandboxRouter.mu.Lock()
	defer sandboxRouter.mu.Unlock()
	sandboxRouter.work = routerID
}

// workRouteSnapshot -- снимок маршрутов sandbox-work в тех же именах и с тем
// же активным звеном, что его проверки (seedWorkChecks): набор HydraRoute
// несёт vpn-hip (awg14), запасной vpn-nl (awg10) поднят, но не отвечает,
// vpn-fi (awg12) в наборе не состоит. Общий снимок песочницы здесь не
// годится: в нём awg10 -- «vpn-de», а активное звено -- awg12, и экраны
// песочницы спорили между собой из-за сида (B1, v0.56).
func workRouteSnapshot(st routerSnapshotState) wire.RouteSnapshot {
	snap := wire.RouteSnapshot{
		HRNeo: wire.HRStatus{Installed: true, Running: !st.hrneoStopped},
		Tunnels: []wire.TunnelMeta{
			{
				ID: "awg14", Name: "vpn-hip", Iface: "opkgtun14", Type: "managed",
				Enabled: true, Available: true, Status: "up",
				HasHandshake: true, HandshakeAge: 88, PingStatus: "disabled",
				DefaultRoute: true, RestartMethod: "control",
			},
			{
				ID: "awg10", Name: "vpn-nl", Iface: "opkgtun10", Type: "managed",
				Enabled: true, Available: true, Status: "up",
				HasHandshake: true, HandshakeAge: 1447, PingStatus: "disabled",
				DefaultRoute: true, RestartMethod: "control",
			},
			{
				ID: "awg12", Name: "vpn-fi", Iface: "opkgtun12", Type: "managed",
				Enabled: true, Available: true, Status: "up",
				HasHandshake: true, HandshakeAge: 21, PingStatus: "ok",
				RestartMethod: "control",
			},
			{ID: "ISP", Name: "Провайдер", Iface: "ISP", Type: "ndms", Enabled: true, Available: true, RestartMethod: "none"},
		},
		// The Figma rule below is bound directly to OpkgTun14.
		Counts: map[string]wire.TunnelCounts{"awg14": {DNS: 1}},
		Policies: []wire.RoutePolicySummary{
			{
				Name: "HydraRoute", Description: "обход блокировок",
				Interfaces: []wire.RoutePolicyInterface{
					{Bind: "OpkgTun14", Name: "vpn-hip", Role: "active", Available: true, Order: 1, TunnelID: "awg14", ViaVPN: true},
					{Bind: "OpkgTun10", Name: "vpn-nl", Role: "fallback", Available: true, Order: 2, TunnelID: "awg10", ViaVPN: true},
				},
				DNS: 32, HRNeo: 32, ActiveTunnelID: "awg14", ViaVPN: true,
			},
		},
		Rules: []wire.RouteRuleSummary{
			{Name: "Figma", Bind: "OpkgTun14", Backend: "hydraroute", Kind: "dns", Enabled: true},
		},
		DefaultEgress: wire.DefaultEgressDirect,
		PolicyModel:   true,
	}
	kept := snap.Tunnels[:0]
	for _, t := range snap.Tunnels {
		if !st.deleted[t.ID] {
			kept = append(kept, t)
		}
	}
	snap.Tunnels = kept
	for i := range snap.Tunnels {
		if st.disabled[snap.Tunnels[i].ID] {
			snap.Tunnels[i].Enabled = false
			snap.Tunnels[i].Status = "down"
		}
	}
	return snap
}

func routeSnapshot(st routerSnapshotState) wire.RouteSnapshot {
	if st.work {
		return workRouteSnapshot(st)
	}
	snap := wire.RouteSnapshot{
		HRNeo: wire.HRStatus{Installed: true, Running: !st.hrneoStopped},
		Tunnels: []wire.TunnelMeta{
			{
				ID: "awg12", Name: "vpn-nl", Iface: "opkgtun12", Type: "managed",
				Enabled: true, Available: true, Status: "up",
				HasHandshake: true, HandshakeAge: 21, PingStatus: "ok",
				DefaultRoute: true, RestartMethod: "control",
			},
			{
				ID: "awg10", Name: "vpn-de", Iface: "opkgtun10", Type: "managed",
				Enabled: true, Available: true, Status: "down",
				HasHandshake: true, HandshakeAge: 3600, PingStatus: "fail", PingFails: 4, PingFailMax: 5,
				RestartMethod: "control",
			},
			// Пустой VPN-туннель: правил нет, в цепочке политики его нет --
			// его и удаляют на приёмке (цикл 4).
			{
				ID: "awg14", Name: "vpn-spare", Iface: "opkgtun14", Type: "managed",
				Enabled: true, Available: true, Status: "up",
				HasHandshake: true, HandshakeAge: 40, PingStatus: "ok",
				RestartMethod: "control",
			},
			// Подключение провайдера: VPN-туннелем не является, удалить нельзя.
			{ID: "ISP", Name: "Провайдер", Iface: "ISP", Type: "ndms", Enabled: true, Available: true, RestartMethod: "none"},
		},
		// Правила привязаны ЛИБО к интерфейсу, либо к политике -- эти
		// множества не пересекаются (сверено с живым роутером: у него
		// counts пуст, а девятнадцать правил висят на политике). Держать
		// одни и те же правила в обоих местах значило бы показывать в
		// песочнице числа, которых на роутере не бывает.
		Counts: map[string]wire.TunnelCounts{
			"awg12": {Static: 4},
			"awg10": {DNS: 2},
		},
		Other: wire.TunnelCounts{DNS: 1},
		Policies: []wire.RoutePolicySummary{
			{
				Name: "HydraRoute", Description: "обход блокировок",
				Interfaces: []wire.RoutePolicyInterface{
					{Bind: "OpkgTun12", Name: "vpn-nl", Role: "active", Available: true, Order: 1, TunnelID: "awg12", ViaVPN: true},
					// Резерв ДОСТУПЕН: иначе движку починки некуда уводить
					// трафик, и весь сценарий с failover не отрепетировать.
					{Bind: "OpkgTun10", Name: "vpn-de", Role: "fallback", Available: true, Order: 2, TunnelID: "awg10", ViaVPN: true},
				},
				DNS: 32, HRNeo: 28, ActiveTunnelID: "awg12", ViaVPN: true,
			},
		},
		Rules: []wire.RouteRuleSummary{
			{Name: "Figma", Bind: "OpkgTun12", Backend: "hydraroute", Kind: "dns", Enabled: true},
			{Name: "GitHub", Bind: "OpkgTun12", Backend: "hydraroute", Kind: "dns", Enabled: true},
			{Name: "офисная сеть", Bind: "OpkgTun10", Backend: "ndms", Kind: "static", Enabled: true},
		},
		DefaultEgress: st.egress,
		PolicyModel:   true,
	}
	snap.Tunnels = append(snap.Tunnels, st.own...)
	for i, t := range st.own {
		snap.Policies[0].Interfaces = append(snap.Policies[0].Interfaces, wire.RoutePolicyInterface{
			Bind: t.Iface, Name: t.Name, Role: "fallback", Available: t.Available, Order: 3 + i,
			TunnelID: t.ID, ViaVPN: true,
		})
	}
	snap.Tunnels = append(snap.Tunnels, st.imported...)
	kept := snap.Tunnels[:0]
	for _, t := range snap.Tunnels {
		if !st.deleted[t.ID] {
			kept = append(kept, t)
		}
	}
	snap.Tunnels = kept
	for i := range snap.Tunnels {
		if st.disabled[snap.Tunnels[i].ID] {
			snap.Tunnels[i].Enabled = false
			snap.Tunnels[i].Status = "down"
		}
	}
	// Политика ведёт туда, куда её перевели: цепочку строим от активного
	// звена, иначе шаг проверки смотрел бы на вчерашнюю картину.
	if st.active != "" {
		snap.Policies[0].ActiveTunnelID = st.active
		if st.active != "awg12" {
			for _, t := range st.imported {
				if t.ID == st.active {
					snap.Policies[0].Interfaces = append([]wire.RoutePolicyInterface{{
						Bind: t.Iface, Name: t.Name, Role: "active", Available: true, Order: 0,
						TunnelID: t.ID, ViaVPN: true,
					}}, snap.Policies[0].Interfaces...)
				}
			}
		}
	}
	return snap
}

// Ряд -- это СКОРОСТИ в байтах в секунду, а объём лежит отдельными суммами:
// складывать точки нельзя, и песочница повторяет эту ловушку намеренно.
func tunnelTraffic(tunnelID, period string) wire.TunnelTraffic {
	base := time.Now().Add(-24 * time.Hour).Unix()
	points := make([]wire.TrafficPoint, 0, 48)
	for i := 0; i < 48; i++ {
		points = append(points, wire.TrafficPoint{
			T:  base + int64(i)*1800,
			RX: float64(40_000 + (i%7)*15_000),
			TX: float64(12_000 + (i%5)*4_000),
		})
	}
	return wire.TunnelTraffic{
		TunnelID: tunnelID, Period: period,
		RXTotal: 5_741_000_000, TXTotal: 3_120_000_000,
		CurrentRx: 61_000, CurrentTx: 17_500,
		Points: points,
	}
}

// Отчёт диагностики -- форма ответа awg-manager /api/diagnostics, которую
// разбирает parseDiag.
func diagReport() map[string]any {
	return map[string]any{
		"generatedAt": time.Now().Format(time.RFC3339),
		"durationMs":  1840,
		"system": map[string]any{
			"appVersion":    "2.17.2",
			"keeneticOS":    "4.3.9",
			"uptime":        "12 дней",
			"totalMemoryMB": 256,
			"kernelModule":  map[string]any{"loaded": true},
		},
		"network": map[string]any{
			"internet": true,
			"dns":      map[string]any{"ok": true, "servers": []string{"1.1.1.1", "8.8.8.8"}},
		},
		"tunnels": []map[string]any{
			{"id": "awg12", "name": "vpn-nl", "status": "up", "handshakeAgeSec": 21},
			{"id": "awg10", "name": "vpn-de", "status": "down"},
		},
	}
}

// Свежий отчёт diag_now -- форма awg-manager 2.18.2 (плоский tests[], у
// проверок VPN-туннеля tunnelId/tunnelName), как в
// internal/backend/alerts/testdata/diag_report_awgm_2_18_2.json. Проверок
// restart_cycle нет намеренно: свежая диагностика туннели не перезапускает.
func diagNowReport(now time.Time) map[string]any {
	test := func(name, desc, status, detail string) map[string]any {
		return map[string]any{"name": name, "description": desc, "status": status, "detail": detail}
	}
	tests := []map[string]any{
		test("wan_connectivity", "WAN up с gateway", "pass", "default via 198.51.100.1 dev eth3"),
		test("ndms_health", "NDMS отвечает", "pass", "5.2 Alpha 8"),
		test("kernel_module", "Модули AmneziaWG", "skip", "Не требуется: NDMS обрабатывает обфускацию нативно"),
		test("clock_skew", "Расхождение времени с эталоном", "pass", "Расхождение 1s (норма)"),
		test("direct_connectivity", "Direct связность (без прокси/туннеля)", "pass", "Direct egress работает (HTTP 204)"),
		test("singbox_runtime", "Sing-box runtime", "skip", "Sing-box не установлен"),
	}
	for i, tun := range []struct{ id, name, endpoint string }{
		{"awg12", "vpn-nl", "203.0.113.21"},
		{"awg10", "vpn-reserve", "203.0.113.22"},
	} {
		per := []map[string]any{
			test("dns_resolve", "Резолв endpoint", "pass", "Endpoint уже IP-адрес"),
			test("endpoint_reachable", "Ping endpoint", "pass", fmt.Sprintf("Round-trip min/avg/max = %d.10/%d.40/%d.90 ms.", 60+i*120, 75+i*130, 88+i*140)),
			test("endpoint_route_check", "Host route до endpoint", "pass", tun.endpoint+" via 198.51.100.1 dev eth3"),
			test("awg_handshake", "Handshake свежий (<3 мин)", "pass", "1 minute, 5 seconds ago"),
			test("tunnel_connectivity", "Связность через туннель", "pass", "IP: "+tun.endpoint),
			test("config_parse", "Валидация конфига", "pass", "Конфиг валиден"),
			test("mtu_check", "MTU интерфейса", "pass", "MTU = 1280"),
			test("pingcheck_health", "PingCheck статус", "skip", "PingCheck не включён"),
			test("dns_leak_check", "DNS leak проверка", "skip", "DNS не настроен в конфигурации туннеля"),
		}
		for _, t := range per {
			t["tunnelId"], t["tunnelName"] = tun.id, tun.name
		}
		tests = append(tests, per...)
	}
	tests = append(tests, test("route_leak_check", "Осиротевшие маршруты", "pass", "Нет осиротевших маршрутов"))
	return map[string]any{
		"version":     "1.0",
		"generatedAt": now.Format(time.RFC3339),
		"durationMs":  16416,
		"tests":       tests,
		"system":      map[string]any{"appVersion": "2.18.2+r1", "backend": "kernel"},
	}
}

// Ответ route_lookup зависит только от имени сайта: снимки экрана обязаны
// повторяться. На каждую ветку ответа -- своё имя; остальное уходит главным
// выходом роутера, а он у песочницы -- провайдер (DefaultEgressDirect).
func routeLookup(domain string) wire.RouteLookupResult {
	viaNL := func(rule, pattern string) wire.RouteLookupMatch {
		return wire.RouteLookupMatch{RuleName: rule, Pattern: pattern, Via: wire.LookupViaTunnel, TunnelID: "awg12", TunnelName: "vpn-nl"}
	}
	res := wire.RouteLookupResult{Domain: domain, Matches: []wire.RouteLookupMatch{}}
	switch domain {
	case "claude.ai":
		res.Verdict, res.TunnelID, res.TunnelName = wire.LookupViaTunnel, "awg12", "vpn-nl"
		res.Matches = append(res.Matches, viaNL("Все AI сервисы", "geosite:ANTHROPIC"))
	case "example.org":
		// Правил нет, а главный выход -- VPN-туннель: ответ «напрямую» здесь
		// был бы враньём, и экран обязан это держать.
		res.Verdict, res.ByDefault, res.TunnelID, res.TunnelName = wire.LookupViaTunnel, true, "awg12", "vpn-nl"
	case "mixed.example.com":
		res.Verdict = wire.LookupMixed
		res.Matches = append(res.Matches,
			viaNL("Все AI сервисы", "mixed.example.com"),
			wire.RouteLookupMatch{RuleName: "Рабочие сайты", Pattern: "example.com", Via: wire.LookupViaDirect},
		)
	case "unknown.example.com":
		res.Verdict = wire.LookupViaUnknown
		res.Notes = []string{"hr_not_running"}
	default: // example.com и всё прочее
		res.Verdict, res.ByDefault = wire.LookupViaDirect, true
	}
	return res
}

// Строка для лога: аргументы команды в одну строчку, чтобы в консоли было
// видно, что именно нажал обход.
func argsLine(args map[string]any) string {
	if len(args) == 0 {
		return "без аргументов"
	}
	parts := make([]string, 0, len(args))
	for k, v := range args {
		// Конфиг несёт приватный ключ: в консоль -- только размер.
		if k == "conf" {
			s, _ := v.(string)
			parts = append(parts, fmt.Sprintf("conf=[скрыто, %d знаков base64]", len(s)))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%v", k, v))
	}
	return strings.Join(parts, " ")
}
