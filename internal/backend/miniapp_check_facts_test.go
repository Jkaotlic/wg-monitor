package backend

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Экран диагностики печатает строки данных, и строка без значения справа --
// это повод дописать бэкенд, а не поставить прочерк. Значения у проверок
// есть: агент кладёт их в details_json каждого события. Наружу они идут
// БЕЛЫМ СПИСКОМ, а не как есть -- в том же details лежит топология роутера
// (base_url, router_ip), которой мини-аппу видеть незачем.
func TestMiniappEventsCarriesCheckFacts(t *testing.T) {
	d, ownedID, _, telegramUserID := seedMiniappFleet(t)
	now := time.Now()
	seed := map[string]string{
		"dns":            `{"endpoints":3,"failed_count":1,"skipped_count":0,"rkn_probed":2,"rkn_suspect":0,"endpoints_detail":[{"type":"dot","target":"1.1.1.1:853","reachable":true,"rkn_status":"clean"},{"type":"plain","target":"192.168.0.1:53","ndms_name":"ISP","reachable":false,"err":"write udp 192.168.0.1:555->192.168.0.1:53: operation not permitted"}]}`,
		"hydraroute":     `{"installed":true,"running":true,"routes_hrneo":26,"routes_ndms":2,"routes_static":0,"active_backend":"hydraroute","singbox_router_active":false}`,
		"awg_manager":    `{"version":"2.17.2","firmware":"4.3.7","keenetic_os":"4.3.7","router_ip":"192.168.0.1","base_url":"http://192.168.0.1:2222"}`,
		"external_reach": `{"targets_total":3,"targets_failed":[{"name":"ya.ru","err":"timeout"}],"targets_ok":["google.com","cloudflare.com"],"via_interface":"ISP"}`,
		"entware_space":  `{"free_kb":8192,"total_kb":102400,"free_pct":8,"low":true}`,
	}
	for name, details := range seed {
		if err := d.Events().Insert(ownedID, name, "ok", details, now); err != nil {
			t.Fatalf("insert %s: %v", name, err)
		}
	}
	h := NewMux(Deps{DB: d, TelegramBotToken: "test-bot-token", TelegramAdminUserID: 999})

	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v1/miniapp/routers/%d/events", ownedID), nil)
	req.AddCookie(miniappSessionCookieFor(t, "test-bot-token", telegramUserID))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var resp miniappRouterEventsResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	byName := make(map[string]miniappCheckStatus, len(resp.Checks))
	for _, c := range resp.Checks {
		byName[c.CheckName] = c
	}

	dns := byName["dns"].Facts
	if dns == nil || dns.Resolvers == nil || *dns.Resolvers != 3 || dns.ResolversFailed == nil || *dns.ResolversFailed != 1 {
		t.Fatalf("dns facts = %+v, want resolvers=3 failed=1", dns)
	}
	if dns.RKNProbed == nil || *dns.RKNProbed != 2 || dns.RKNSuspect == nil || *dns.RKNSuspect != 0 {
		t.Fatalf("dns facts = %+v, want rkn_probed=2 rkn_suspect=0", dns)
	}

	hr := byName["hydraroute"].Facts
	if hr == nil || hr.RoutesHRNeo == nil || *hr.RoutesHRNeo != 26 || hr.RoutesNDMS == nil || *hr.RoutesNDMS != 2 {
		t.Fatalf("hydraroute facts = %+v, want 26 hr-neo и 2 ndms", hr)
	}
	if hr.ActiveBackend != "hydraroute" {
		t.Fatalf("hydraroute facts = %+v, want active_backend=hydraroute", hr)
	}

	awgm := byName["awg_manager"].Facts
	if awgm == nil || awgm.Version != "2.17.2" || awgm.Firmware != "4.3.7" {
		t.Fatalf("awg_manager facts = %+v, want version 2.17.2 и firmware 4.3.7", awgm)
	}

	ext := byName["external_reach"].Facts
	if ext == nil || ext.TargetsTotal == nil || *ext.TargetsTotal != 3 || ext.TargetsFailed == nil || *ext.TargetsFailed != 1 {
		t.Fatalf("external_reach facts = %+v, want 3 цели и 1 провал", ext)
	}

	space := byName["entware_space"]
	if space.Status != "ok" || len(space.Details) != 1 || space.Details["low"] != true {
		t.Fatalf("entware_space status=%q details=%#v, want ok and only low=true", space.Status, space.Details)
	}

	body := rec.Body.String()
	for _, leak := range []string{"192.168.0.1", "2222", "ISP"} {
		if strings.Contains(body, leak) {
			t.Fatalf("топология %q утекла в мини-апп: %s", leak, body)
		}
	}
	if !strings.Contains(body, `"1.1.1.1:853"`) || !strings.Contains(body, "внутренний DNS") || !strings.Contains(body, "заблокировано файрволом роутера") {
		t.Fatalf("safe dns endpoints_detail missing in response: %s", body)
	}
}

// Старый агент шлёт события без details, и выдумывать за него нечего:
// отсутствие фактов -- это отсутствие поля, а не нули.
func TestMiniappEventsWithoutDetailsHasNoFacts(t *testing.T) {
	d, ownedID, _, telegramUserID := seedMiniappFleet(t)
	if err := d.Events().Insert(ownedID, "dns", "ok", "", time.Now()); err != nil {
		t.Fatalf("insert dns: %v", err)
	}
	h := NewMux(Deps{DB: d, TelegramBotToken: "test-bot-token", TelegramAdminUserID: 999})

	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v1/miniapp/routers/%d/events", ownedID), nil)
	req.AddCookie(miniappSessionCookieFor(t, "test-bot-token", telegramUserID))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var resp miniappRouterEventsResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	for _, c := range resp.Checks {
		if c.CheckName == "dns" && c.Facts != nil {
			t.Fatalf("dns facts = %+v, want nil", c.Facts)
		}
	}
}

// Проверка туннеля своей проекцией уже описана (miniappTunnel), и второй
// набор тех же чисел рядом развёл бы два источника правды об одном.
func TestMiniappTunnelChecksCarryNoFacts(t *testing.T) {
	d, ownedID, _, telegramUserID := seedMiniappFleet(t)
	if err := d.Events().Insert(ownedID, "tunnel_awg12", "ok", `{"tunnel_id":"awg12","handshake_age_sec":12}`, time.Now()); err != nil {
		t.Fatalf("insert tunnel: %v", err)
	}
	h := NewMux(Deps{DB: d, TelegramBotToken: "test-bot-token", TelegramAdminUserID: 999})

	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v1/miniapp/routers/%d/events", ownedID), nil)
	req.AddCookie(miniappSessionCookieFor(t, "test-bot-token", telegramUserID))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var resp miniappRouterEventsResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	for _, c := range resp.Checks {
		if strings.HasPrefix(c.CheckName, "tunnel_") && c.Facts != nil {
			t.Fatalf("%s facts = %+v, want nil", c.CheckName, c.Facts)
		}
	}
}

// Экран обязан напечатать версию модуля ядра -- ровно её. В тех же details
// рядом лежат адрес панели, IP роутера и память: это топология, и белый
// список расширяется на версии, а не «заодно».
func TestMiniappCheckFactsAwgManagerPinsExactKeySet(t *testing.T) {
	facts := miniappCheckFactsFrom("awg_manager", `{
		"version":"2.17.2","firmware":"4.3.5","keenetic_os":"KN-1811",
		"kernel_module_version":"1.0.0","kernel_module_model":"KN-1811","kernel_module_loaded":true,
		"router_ip":"198.51.100.7","base_url":"http://127.0.0.1:2222","total_memory_mb":256
	}`)
	if facts == nil {
		t.Fatal("facts = nil: версии awg_manager обязаны доехать до экрана")
	}
	b, _ := json.Marshal(facts)
	for _, want := range []string{"kmod_version", "kmod_model", "kmod_loaded"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("поле %q не прошло белый список: %s", want, b)
		}
	}
	for _, forbidden := range []string{"router_ip", "base_url", "total_memory_mb", "198.51.100.7"} {
		if strings.Contains(string(b), forbidden) {
			t.Errorf("в фактах мини-аппа утекло %q: %s", forbidden, b)
		}
	}
}

// Старый агент про модуль ядра молчит. Молчание рисуется как «неизвестно»,
// а не как «не загружен»: второе -- это поломка, и выдумывать её нельзя.
func TestMiniappCheckFactsKmodLoadedAbsentStaysUnknown(t *testing.T) {
	facts := miniappCheckFactsFrom("awg_manager", `{"version":"2.17.2"}`)
	if facts == nil {
		t.Fatal("facts = nil: версия панели обязана доехать и без модуля ядра")
	}
	if facts.KmodLoaded != nil {
		t.Error("отсутствие поля обязано отрисоваться как «неизвестно», а не как «не загружен»")
	}
}

// А вот честное «не загружен» обязано доехать именно как false: это ответ
// роутера, и экран должен его показать.
func TestMiniappCheckFactsKmodLoadedFalseIsAnswer(t *testing.T) {
	facts := miniappCheckFactsFrom("awg_manager", `{"version":"2.17.2","kernel_module_loaded":false}`)
	if facts == nil {
		t.Fatal("facts = nil")
	}
	if facts.KmodLoaded == nil {
		t.Fatal("kmod_loaded = nil: «не загружен» выдан за «агент не сказал»")
	}
	if *facts.KmodLoaded {
		t.Error("kmod_loaded = true, хотим false")
	}
}

// Раздел «Раздельный DNS» и строка сторожа читают details. Эндпоинт отдавал
// только facts, и в v0.31.0 раздел рисовался без зон. Details идут белым
// списком: строки апстримов (с адресами серверов) до мини-аппа не доезжают.
func TestMiniappEventsCarriesSplitAndGuardDetails(t *testing.T) {
	d, ownedID, _, telegramUserID := seedMiniappFleet(t)
	now := time.Now()
	seed := map[string]string{
		"dns_split":      `{"zones":{"ru":"yandex_dot","su":"other"},"resolves":"ok","route":"tunnel","route_tunnel":"vpn-nl","checked_at":"2026-09-14T10:00:00Z","debug_upstreams":["tls upstream 203.0.113.53:853"]}`,
		"resolver_guard": `{"mode":"fallback","reason":"fallback","since":"2026-09-14T09:00:00Z","foreign":["https upstream https://cloudflare-dns.com/dns-query"],"ru":"tls upstream 203.0.113.54","leftover":["x-leftover-line"]}`,
		"dns":            `{"endpoints":3,"failed_count":0}`,
	}
	for name, details := range seed {
		if err := d.Events().Insert(ownedID, name, "ok", details, now); err != nil {
			t.Fatalf("insert %s: %v", name, err)
		}
	}
	h := NewMux(Deps{DB: d, TelegramBotToken: "test-bot-token", TelegramAdminUserID: 999})
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v1/miniapp/routers/%d/events", ownedID), nil)
	req.AddCookie(miniappSessionCookieFor(t, "test-bot-token", telegramUserID))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rec.Code)
	}
	var resp miniappRouterEventsResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	by := map[string]miniappCheckStatus{}
	for _, c := range resp.Checks {
		by[c.CheckName] = c
	}
	split := by["dns_split"].Details
	zones, _ := split["zones"].(map[string]any)
	if zones["ru"] != "yandex_dot" || split["resolves"] != "ok" || split["route"] != "tunnel" || split["route_tunnel"] != "vpn-nl" || split["checked_at"] != "2026-09-14T10:00:00Z" {
		t.Fatalf("dns_split details = %#v", split)
	}
	guard := by["resolver_guard"].Details
	if guard["mode"] != "fallback" || guard["reason"] != "fallback" || guard["since"] != "2026-09-14T09:00:00Z" {
		t.Fatalf("resolver_guard details = %#v", guard)
	}
	if by["dns"].Details != nil {
		t.Fatalf("у dns details быть не должно: %#v", by["dns"].Details)
	}
	body := rec.Body.String()
	for _, leak := range []string{"203.0.113", "cloudflare", "x-leftover-line", "debug_upstreams"} {
		if strings.Contains(body, leak) {
			t.Fatalf("%q утекло в мини-апп: %s", leak, body)
		}
	}
}

func TestMiniappCheckDetailsCarriesExtendedDNSSplitFieldsWithoutLeaks(t *testing.T) {
	got := miniappCheckDetailsFrom("dns_split", `{
		"zones":{"ru":"yandex_google"},
		"resolves":"ok",
		"route":"direct",
		"engine":"hrdns",
		"hrdns_running":true,
		"ru_providers":["google","yandex"],
		"foreign_verdict":"cloudflare",
		"foreign_providers":["cloudflare"],
		"foreign_route":"tunnel",
		"foreign_route_tunnel":"vpn-eu",
		"vpn_dns":[{"scope":"group","name":"vpn","iface":"nwg0","transport":"doh","providers":["cloudflare"],"domains":42,"url":"https://secret.example/abc"}],
		"checked_at":"2026-12-09T10:00:00Z"
	}`)
	if got["engine"] != "hrdns" || got["hrdns_running"] != true || got["foreign_verdict"] != "cloudflare" || got["foreign_route_tunnel"] != "vpn-eu" {
		t.Fatalf("extended dns_split details = %#v", got)
	}
	b, _ := json.Marshal(got)
	if strings.Contains(string(b), "secret.example") {
		t.Fatalf("unexpected extra field leaked through vpn_dns: %s", b)
	}
}

// После выключения сторожа (или закрытия инцидента как watchdog_off) его
// последняя строка resolver_guard остаётся в /events до 30 дней -- экран
// продолжал бы рисовать «на запасных» или «работает» для сторожа, который
// давно не бежит. agent_heartbeat едет с каждым отчётом агента, и все
// проверки одного отчёта делят одну метку времени: если heartbeat приехал
// ПОЗЖЕ последней строки resolver_guard, эта строка не текущий ответ, а
// осколок прошлого отчёта.
func TestMiniappEventsDropsResolverGuardStaleBeforeHeartbeat(t *testing.T) {
	d, ownedID, _, telegramUserID := seedMiniappFleet(t)
	guardTS := time.Date(2026, 9, 14, 9, 0, 0, 0, time.UTC)
	heartbeatTS := guardTS.Add(60 * time.Second)
	if err := d.Events().Insert(ownedID, "resolver_guard", "ok", `{"mode":"fallback","reason":"fallback"}`, guardTS); err != nil {
		t.Fatalf("insert resolver_guard: %v", err)
	}
	if err := d.Events().Insert(ownedID, "agent_heartbeat", "ok", "", heartbeatTS); err != nil {
		t.Fatalf("insert agent_heartbeat: %v", err)
	}
	h := NewMux(Deps{DB: d, TelegramBotToken: "test-bot-token", TelegramAdminUserID: 999})
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v1/miniapp/routers/%d/events", ownedID), nil)
	req.AddCookie(miniappSessionCookieFor(t, "test-bot-token", telegramUserID))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var resp miniappRouterEventsResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	for _, c := range resp.Checks {
		if c.CheckName == "resolver_guard" {
			t.Fatalf("resolver_guard старше heartbeat не должен попадать в checks: %+v", c)
		}
	}
}

// Строка сторожа и heartbeat из одного отчёта делят метку времени -- это
// текущий ответ, и его показывать надо.
func TestMiniappEventsKeepsResolverGuardAtSameTimeAsHeartbeat(t *testing.T) {
	d, ownedID, _, telegramUserID := seedMiniappFleet(t)
	// Метка -- от текущего времени: зашитое 14.09.2026 вышло за окно событий
	// (miniappEventsWindow, 30 дней) 15.10 и тест упал без изменений в коде.
	ts := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	if err := d.Events().Insert(ownedID, "resolver_guard", "ok", `{"mode":"primary","reason":""}`, ts); err != nil {
		t.Fatalf("insert resolver_guard: %v", err)
	}
	if err := d.Events().Insert(ownedID, "agent_heartbeat", "ok", "", ts); err != nil {
		t.Fatalf("insert agent_heartbeat: %v", err)
	}
	h := NewMux(Deps{DB: d, TelegramBotToken: "test-bot-token", TelegramAdminUserID: 999})
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v1/miniapp/routers/%d/events", ownedID), nil)
	req.AddCookie(miniappSessionCookieFor(t, "test-bot-token", telegramUserID))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var resp miniappRouterEventsResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range resp.Checks {
		if c.CheckName == "resolver_guard" {
			found = true
		}
	}
	if !found {
		t.Fatal("resolver_guard одной метки времени с heartbeat должен остаться в checks")
	}
}

// Без строки agent_heartbeat вообще (старый агент, ещё не прислал ни одного
// отчёта после обновления) -- сравнивать не с чем, и resolver_guard остаётся.
func TestMiniappEventsKeepsResolverGuardWhenNoHeartbeatRow(t *testing.T) {
	d, ownedID, _, telegramUserID := seedMiniappFleet(t)
	if err := d.Events().Insert(ownedID, "resolver_guard", "ok", `{"mode":"primary"}`, time.Now()); err != nil {
		t.Fatalf("insert resolver_guard: %v", err)
	}
	h := NewMux(Deps{DB: d, TelegramBotToken: "test-bot-token", TelegramAdminUserID: 999})
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v1/miniapp/routers/%d/events", ownedID), nil)
	req.AddCookie(miniappSessionCookieFor(t, "test-bot-token", telegramUserID))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var resp miniappRouterEventsResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range resp.Checks {
		if c.CheckName == "resolver_guard" {
			found = true
		}
	}
	if !found {
		t.Fatal("без строки agent_heartbeat resolver_guard должен остаться в checks")
	}
}

func TestMiniappCheckDetailsGuardBools(t *testing.T) {
	got := miniappCheckDetailsFrom("resolver_guard", `{"mode":"primary","idle":true,"idle_reason":"own_line_removed_by_hand","ready":false}`)
	if got["idle"] != true || got["ready"] != false || got["idle_reason"] != "own_line_removed_by_hand" {
		t.Fatalf("got %#v", got)
	}
	if miniappCheckDetailsFrom("resolver_guard", "") != nil || miniappCheckDetailsFrom("dns", `{"mode":"x"}`) != nil {
		t.Fatal("пустой details и чужая проверка -- nil")
	}
}

func TestMiniappCheckDetailsEntwareSpaceLow(t *testing.T) {
	tests := []struct {
		name        string
		detailsJSON string
		want        any
	}{
		{name: "warning", detailsJSON: `{"low":true}`, want: true},
		{name: "healthy", detailsJSON: `{"low":false}`, want: false},
		{name: "unavailable", detailsJSON: `{"unavailable":true}`},
		{name: "null", detailsJSON: `{"low":null}`},
		{name: "invalid type", detailsJSON: `{"low":"true"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := miniappCheckDetailsFrom("entware_space", tt.detailsJSON)
			if tt.want == nil {
				if got != nil {
					t.Fatalf("details = %#v, want nil", got)
				}
			} else if len(got) != 1 || got["low"] != tt.want {
				t.Fatalf("details = %#v, want only low=%v", got, tt.want)
			}
		})
	}
}

func TestMiniappCheckFactsFrom_HydraClientRoutesAndAutolist(t *testing.T) {
	got := miniappCheckFactsFrom("hydraroute", `{"routes_hrneo":0,"routes_ndms":1,"routes_static":2,"routes_client":3,"autolist_active":true}`)
	if got == nil || got.RoutesClient == nil || *got.RoutesClient != 3 || !got.AutolistActive {
		t.Fatalf("expected routes_client=3 and autolist_active=true, got %+v", got)
	}
	ar := miniappCheckFactsFrom("hydraroute", `{"awgm_route_active":true,"awgm_route_rules":12}`)
	if ar == nil || !ar.AWGMRouteActive || ar.AWGMRouteRules == nil || *ar.AWGMRouteRules != 12 {
		t.Fatalf("expected awgm_route_active=true and awgm_route_rules=12, got %+v", ar)
	}
	sbOnly := miniappCheckFactsFrom("hydraroute", `{"singbox_router_active":true}`)
	if sbOnly == nil || !sbOnly.SingboxRouterActive {
		t.Fatalf("expected non-nil facts when only singbox_router_active=true, got %+v", sbOnly)
	}
	arEnabled := miniappCheckFactsFrom("hydraroute", `{"awgm_route_enabled":true,"awgm_route_mode":"tproxy","awgm_route_version":"1.2.3","singbox_router_enabled":true}`)
	if arEnabled == nil || !arEnabled.AWGMRouteEnabled || arEnabled.AWGMRouteMode != "tproxy" || arEnabled.AWGMRouteVersion != "1.2.3" || !arEnabled.SingboxRouterEnabled {
		t.Fatalf("expected awgm_route_enabled/mode/version and singbox_router_enabled, got %+v", arEnabled)
	}
}

func TestMiniappCheckDetailsDNSAndDNSRu(t *testing.T) {
	dnsGot := miniappCheckDetailsFrom("dns", `{"unverified":true,"error":"hrdns_not_running","endpoints_detail":[{"type":"doh","target":"https://dns.google/secret-token","ndms_name":"Wireguard0","reachable":false,"err":"i/o timeout"}]}`)
	if dnsGot == nil || dnsGot["unverified"] != true || dnsGot["error"] != "HydraRoute DNS не запущен" {
		t.Fatalf("unexpected dns details: %#v", dnsGot)
	}
	eps, ok := dnsGot["endpoints_detail"].([]miniappDNSEndpoint)
	if !ok || len(eps) != 1 || eps[0].Target != "dns.google" || eps[0].Err != "сервер не ответил вовремя" {
		t.Fatalf("unexpected sanitized endpoints_detail: %#v", dnsGot["endpoints_detail"])
	}

	ruGot := miniappCheckDetailsFrom("dns_ru", `{"unverified":false,"error":"all 2 ru upstreams unreachable"}`)
	if ruGot == nil || ruGot["error"] != "российские серверы DNS не отвечают" {
		t.Fatalf("unexpected dns_ru details: %#v", ruGot)
	}
	if _, hasUnverified := ruGot["unverified"]; hasUnverified {
		t.Fatalf("unverified=false should be omitted: %#v", ruGot)
	}
}
