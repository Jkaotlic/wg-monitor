package alerts

import (
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func TestFormatHardTunnelLinkedRoutes(t *testing.T) {
	t.Run("default tunnel with HR-Neo fall-through", func(t *testing.T) {
		got := FormatHard(HardArgs{
			Nickname: "vasya", CheckName: "tunnel_awg11",
			HardSince: time.Now(),
			Check: wire.Check{
				Name: "tunnel_awg11", Status: "fail",
				Details: map[string]any{
					"tunnel_name":   "primary",
					"interface":     "nwg1",
					"routes_dns":    48,
					"routes_dns_hr": 48,
					"routes_static": 3,
				},
			},
		})
		if !strings.Contains(got, "Через этот VPN-туннель идут правила: 48 по именам сайтов, 3 по адресам") {
			t.Fatalf("missing linked-routes line:\n%s", got)
		}

	})
	t.Run("mixed HR-Neo and ndms DNS", func(t *testing.T) {
		got := FormatHard(HardArgs{
			Nickname: "vasya", CheckName: "tunnel_awg11",
			HardSince: time.Now(),
			Check: wire.Check{
				Details: map[string]any{"routes_dns": 10, "routes_dns_hr": 7, "routes_static": 0},
			},
		})
		if !strings.Contains(got, "Через этот VPN-туннель идут правила: 10 по именам сайтов") {
			t.Fatalf("missing mixed-HR line:\n%s", got)
		}
		if strings.Contains(got, "Static") {
			t.Fatalf("Static must be omitted when zero:\n%s", got)
		}
	})
	t.Run("zero routes omits the line entirely", func(t *testing.T) {
		got := FormatHard(HardArgs{
			Nickname: "vasya", CheckName: "tunnel_awg11",
			HardSince: time.Now(),
			Check:     wire.Check{Details: map[string]any{"tunnel_name": "primary"}},
		})
		if strings.Contains(got, "Связано правил:") {
			t.Fatalf("line must be absent when fields missing:\n%s", got)
		}
	})
	t.Run("only static routes", func(t *testing.T) {
		got := FormatHard(HardArgs{
			Nickname: "vasya", CheckName: "tunnel_awg11",
			HardSince: time.Now(),
			Check:     wire.Check{Details: map[string]any{"routes_static": 4}},
		})
		if !strings.Contains(got, "Через этот VPN-туннель идут правила: 4 по адресам") {
			t.Fatalf("missing static-only line:\n%s", got)
		}
	})
}

func TestAlertFormatsStayWithinTelegramLimit(t *testing.T) {
	nickname := strings.Repeat("ё", telegramTextLimit)
	formats := []string{
		FormatHard(HardArgs{Nickname: nickname, CheckName: "dns"}),
		FormatRecovery(RecoveryArgs{Nickname: nickname, CheckName: "dns", HardSince: time.Now(), RecoveredAt: time.Now()}),
		FormatRealert(RealertArgs{Nickname: nickname, CheckName: "dns", HardSince: time.Now()}),
		FormatRouterOffline(nickname, time.Hour),
	}
	for i, text := range formats {
		if n := len([]rune(text)); n > telegramTextLimit {
			t.Errorf("format %d has %d runes, limit %d", i, n, telegramTextLimit)
		}
	}
}

func TestFormatHardGenericFallback(t *testing.T) {
	hardSince := time.Date(2026, 4, 26, 20, 3, 0, 0, time.UTC)
	got := FormatHard(HardArgs{
		Nickname:    "vasya",
		CheckName:   "awg_handshake", // generic
		ConsecFails: 3,
		HardSince:   hardSince,
		Check:       wire.Check{Name: "awg_handshake", Status: "fail", Details: map[string]any{"error": "handshake age 312s > 180s"}},
	})
	for _, want := range []string{"🔴", "vasya", "Что не работает:", "Проверка сообщила о сбое", "проверок подряд без ответа: 3"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "📱") {
		t.Fatalf("static user must not have mobile badge:\n%s", got)
	}
}

func TestFormatHardMobileShowsBadge(t *testing.T) {
	got := FormatHard(HardArgs{
		Nickname: "client-h", CheckName: "awg_handshake",
		HardSince: time.Now(), IsMobile: true,
		Check: wire.Check{Status: "fail", Details: map[string]any{"error": "x"}},
	})
	if !strings.Contains(got, "📱") {
		t.Fatalf("mobile badge missing:\n%s", got)
	}
}

func TestFormatHardTunnelRichBody(t *testing.T) {
	got := FormatHard(HardArgs{
		Nickname:    "vasya",
		CheckName:   "tunnel_awg11",
		ConsecFails: 3,
		HardSince:   time.Date(2026, 4, 29, 14, 30, 0, 0, time.UTC),
		Check: wire.Check{
			Name:   "tunnel_awg11",
			Status: "fail",
			Details: map[string]any{
				"tunnel_name":               "amnezia_for_awg2",
				"interface":                 "nwg0",
				"endpoint":                  "198.51.100.21:37634",
				"isp_interface":             "eth3",
				"handshake_age_sec":         277, // 4m37s
				"ping_check_status":         "dead",
				"ping_check_fail_count":     3,
				"ping_check_fail_threshold": 3,
				"ping_check_restart_count":  2,
				"backend":                   "nativewg",
				"awg_version":               "AWG2.0",
				"mtu":                       1280,
			},
		},
	})
	wants := []string{
		"🔴",
		"VPN-туннель «amnezia_for_awg2» не отвечает",
		"Что не работает:",
		"Сервер VPN-туннеля: 198.51.100.21:37634", "выход провайдера: eth3",
		"Последний обмен ключами:", "4 мин 37 с",
		"Проверка связи: падает", "неудачных попыток 3 из 3",
		"автоперезапусков: 2",
		"Параметры:", "nativewg", "AWG AWG2.0", "MTU 1280",
		"Что это ломает:",
		"Что я думаю:",
		"Что делать:",
	}
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}
}

func TestFormatHardDNSBody(t *testing.T) {
	got := FormatHard(HardArgs{
		Nickname:  "vasya",
		CheckName: "dns",
		HardSince: time.Now(),
		Check: wire.Check{Name: "dns", Status: "fail", Details: map[string]any{
			"endpoints": 4, "failed_count": 0,
			"rkn_probed": 4, "rkn_suspect": 4,
			"error": "RKN block suspected",
		}},
	})
	wants := []string{
		"Роутер не находит сайты по имени",
		"Что не работает:",
		"трафик подменяется",
		"RKN-блокировка вероятна на всех ответивших серверах",
		"Что я думаю:",
		"шифрованный поиск имён",
		"Что это ломает:",
	}
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}
	if strings.Contains(got, "fail") {
		t.Errorf("ordinary-user alert should not expose raw fail token:\n%s", got)
	}
}

func TestFormatHardDNSPartial(t *testing.T) {
	got := FormatHard(HardArgs{
		Nickname:  "vasya",
		CheckName: "dns",
		HardSince: time.Now(),
		Check: wire.Check{Name: "dns", Status: "fail", Details: map[string]any{
			"endpoints":    7,
			"failed_count": 2,
			"endpoints_detail": []any{
				map[string]any{"reachable": false, "type": "plain", "target": "100.64.0.1:53", "ndms_name": "Wireguard3", "err": "read: read udp 1.1.1.1:1->100.64.0.1:53: i/o timeout"},
				map[string]any{"reachable": false, "type": "plain", "target": "8.8.4.4:53", "ndms_name": "Wireguard3", "err": "i/o timeout"},
				map[string]any{"reachable": true, "type": "doh", "target": "https://dns.google/dns-query"},
			},
			"rkn_probed": 5, "rkn_suspect": 0,
		}},
		Neighbors: []NeighborSummary{
			{CheckName: "tunnel_awg11", TunnelName: "main", Interface: "nwg1", Status: "alive", HandshakeAge: 12},
			{CheckName: "tunnel_awg12", TunnelName: "backup", Interface: "nwg0", Status: "alive", HandshakeAge: 8},
		},
	})
	wants := []string{
		"🟡",
		"Часть сайтов может не открываться по имени",
		"На что обратить внимание:",
		"Что может пострадать:",
		"Не отвечают 2 из",
		"plain 100.64.0.1:53 через Wireguard3 — таймаут",
		"plain 8.8.4.4:53 через Wireguard3 — таймаут",
		"RKN-блокировок не видно",
		"Wireguard3",
	}
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}
	// raw Go socket pair must NOT leak through
	if strings.Contains(got, "->100.64.0.1:53") {
		t.Errorf("raw socket pair leaked:\n%s", got)
	}
}

func TestFormatHardDNSReachabilityWithIncompleteTamperingProbe(t *testing.T) {
	got := FormatHard(HardArgs{
		Nickname: "test-router", CheckName: "dns", HardSince: time.Now(),
		Check: wire.Check{Name: "dns", Status: "fail", Details: map[string]any{
			"endpoints": 3, "failed_count": 1, "skipped_count": 0,
			"rkn_probed": 1, "rkn_suspect": 1, "error": "1/3 endpoints unreachable",
		}},
	})
	for _, unsupported := range []string{"на всех ответивших", "На всех проверенных", "провайдер подменяет ответы"} {
		if strings.Contains(got, unsupported) {
			t.Errorf("alert claims a global tampering verdict for one of two reachable resolvers: %q", unsupported)
		}
	}
	if !strings.Contains(got, "Не отвечают 1 из") {
		t.Errorf("alert lost the actual reachability failure: %s", got)
	}
}

func TestFormatHardDNSPartialUsesHumanTunnelContext(t *testing.T) {
	got := FormatHard(HardArgs{
		Nickname:  "del",
		CheckName: "dns",
		HardSince: time.Now(),
		Check: wire.Check{Name: "dns", Status: "fail", Details: map[string]any{
			"endpoints":    4,
			"failed_count": 2,
			"endpoints_detail": []any{
				map[string]any{"reachable": false, "type": "plain", "target": "100.64.0.1:53", "ndms_name": "Wireguard3", "err": "network is unreachable"},
				map[string]any{"reachable": false, "type": "plain", "target": "8.8.4.4:53", "ndms_name": "Wireguard3", "err": "network is unreachable"},
			},
			"rkn_probed": 2, "rkn_suspect": 0,
		}},
		Neighbors: []NeighborSummary{
			{CheckName: "tunnel_awg13", TunnelName: "Germany backup", NDMSName: "Wireguard3", Interface: "nwg3", Status: "alive", HandshakeAge: 12},
			{CheckName: "tunnel_awg14", TunnelName: "US main", NDMSName: "Wireguard4", Interface: "nwg4", Status: "alive", HandshakeAge: 8},
		},
	})
	for _, want := range []string{
		"plain 100.64.0.1:53 через Germany backup (Wireguard3 / nwg3) — сеть недоступна",
		"Оба упавших DNS-сервера идут через Germany backup",
		"Остальные VPN-туннели выглядят живыми",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "начни с Wireguard3") {
		t.Fatalf("advice should use human tunnel name, got:\n%s", got)
	}
}

func TestFormatHardDNSAllFailedWithAliveNeighborsIsAdvisory(t *testing.T) {
	got := FormatHard(HardArgs{
		Nickname:  "testkeen",
		CheckName: "dns",
		HardSince: time.Now(),
		Check: wire.Check{Name: "dns", Status: "fail", Details: map[string]any{
			"endpoints":    2,
			"failed_count": 2,
			"endpoints_detail": []any{
				map[string]any{"reachable": false, "type": "plain", "target": "100.64.0.1:53", "ndms_name": "Wireguard0", "err": "i/o timeout"},
				map[string]any{"reachable": false, "type": "plain", "target": "8.8.8.8:53", "ndms_name": "Wireguard0", "err": "i/o timeout"},
			},
		}},
		Neighbors: []NeighborSummary{
			{CheckName: "tunnel_awg11", TunnelName: "working backup", NDMSName: "Wireguard5", Interface: "nwg5", Status: "alive", HandshakeAge: 30},
			{CheckName: "tunnel_awg12", TunnelName: "working nl", NDMSName: "Wireguard3", Interface: "nwg3", Status: "alive", HandshakeAge: 90},
		},
	})
	for _, want := range []string{
		"🟡",
		"Роутер стал хуже находить сайты по имени",
		"На что обратить внимание:",
		"Остальные VPN-туннели выглядят живыми",
		"интернет на месте",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "🔴") || strings.Contains(got, "нет связи наружу") {
		t.Fatalf("alive neighbor DNS alert must not look like total WAN outage:\n%s", got)
	}
}

func TestFormatHardExternalReachSeverity(t *testing.T) {
	partial := FormatHard(HardArgs{
		Nickname:  "vasya",
		CheckName: "external_reach",
		HardSince: time.Now(),
		Check: wire.Check{Name: "external_reach", Status: "fail", Details: map[string]any{
			"targets_total": 3,
			"targets_failed": []any{
				map[string]any{"name": "youtube", "err": "i/o timeout"},
			},
			"targets_ok": []any{"telegram", "github"},
		}},
	})
	for _, want := range []string{"🟡", "На что обратить внимание:", "Что может пострадать:"} {
		if !strings.Contains(partial, want) {
			t.Fatalf("partial external reach should be advisory, missing %q in:\n%s", want, partial)
		}
	}

	total := FormatHard(HardArgs{
		Nickname:  "vasya",
		CheckName: "external_reach",
		HardSince: time.Now(),
		Check: wire.Check{Name: "external_reach", Status: "fail", Details: map[string]any{
			"targets_total": 2,
			"targets_failed": []any{
				map[string]any{"name": "youtube", "err": "i/o timeout"},
				map[string]any{"name": "telegram", "err": "no route to host"},
			},
			"via_interface": "nwg0",
		}},
	})
	if !strings.Contains(total, "🔴") || !strings.Contains(total, "Что не работает:") {
		t.Fatalf("full external reach outage should stay critical:\n%s", total)
	}
}

func TestFormatHardExternalReachDegradedShowsStatus(t *testing.T) {
	got := FormatHard(HardArgs{
		Nickname:  "vasya",
		CheckName: "external_reach",
		HardSince: time.Now(),
		Check: wire.Check{Name: "external_reach", Status: "fail", Details: map[string]any{
			"targets_total": 3,
			"targets_failed": []any{
				map[string]any{"name": "youtube", "err": "i/o timeout"},
			},
			"targets_ok":       []any{"telegram"},
			"targets_degraded": []any{map[string]any{"name": "instagram", "status": 403}},
		}},
	})
	for _, want := range []string{"Доступны, но вернули отказ", "instagram (403)", "сервис отверг бота"} {
		if !strings.Contains(got, want) {
			t.Fatalf("degraded target should be surfaced with status, missing %q in:\n%s", want, got)
		}
	}
}

func TestFormatHardTunnelPingCheckDisabledNudge(t *testing.T) {
	// Stale handshake on a tunnel whose pingCheck is disabled → advice should
	// nudge enabling pingCheck.
	withNudge := FormatHard(HardArgs{
		Nickname:  "vasya",
		CheckName: "tunnel_awg12",
		HardSince: time.Now(),
		Check: wire.Check{Name: "tunnel_awg12", Status: "fail", Details: map[string]any{
			"tunnel_name":       "NL",
			"handshake_age_sec": 900,
			"ping_check_status": "disabled",
		}},
	})
	// Подсказка осталась, но словами владельца: «проверка связи», а не
	// pingCheck -- этого слова он нигде не видел.
	if !strings.Contains(withNudge, "проверку связи") || !strings.Contains(withNudge, "выключена") {
		t.Fatalf("на молчащей линии с выключенной проверкой связи нужна подсказка её включить:\n%s", withNudge)
	}

	// With pingCheck alive, no nudge (would be noise).
	noNudge := FormatHard(HardArgs{
		Nickname:  "vasya",
		CheckName: "tunnel_awg12",
		HardSince: time.Now(),
		Check: wire.Check{Name: "tunnel_awg12", Status: "fail", Details: map[string]any{
			"tunnel_name":       "NL",
			"handshake_age_sec": 900,
			"ping_check_status": "alive",
		}},
	})
	if strings.Contains(noNudge, "включите проверку связи") {
		t.Fatalf("healthy pingCheck should not trigger the nudge:\n%s", noNudge)
	}
}

func TestFormatHardHydraRouteBody(t *testing.T) {
	got := FormatHard(HardArgs{
		Nickname:  "vasya",
		CheckName: "hydraroute",
		HardSince: time.Now(),
		Check: wire.Check{Name: "hydraroute", Status: "fail", Details: map[string]any{
			"installed": true, "running": false,
			"error": "installed but not running",
		}},
	})
	wants := []string{
		"🟡",
		"HydraRoute (движок умной раздельной маршрутизации) остановлен",
		"На что обратить внимание:",
		"HydraRoute установлен, но сервис остановлен",
		"Что может пострадать:",
		"установлен, но не запущен",
		"перезагрузка роутера",
	}
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}
	if strings.Contains(got, "installed=true") || strings.Contains(got, "running=false") {
		t.Errorf("technical booleans should not leak to TG alert:\n%s", got)
	}
}

func TestFormatHardAwgManagerControlPlane(t *testing.T) {
	got := FormatHard(HardArgs{
		Nickname:  "vasya",
		CheckName: "awg_manager",
		HardSince: time.Now(),
		Check: wire.Check{Name: "awg_manager", Status: "fail", Details: map[string]any{
			"base_url": "http://127.0.0.1:2222",
			"error":    "connection refused",
		}},
	})
	for _, want := range []string{
		"🔴",
		"Панель управления роутера не отвечает",
		"кнопки в приложении",
		"перезагрузите роутер",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "VPN умер") || strings.Contains(got, "всё не работает") {
		t.Fatalf("awg-manager alert must not sound like total VPN outage:\n%s", got)
	}
}

func TestFormatHardWithNeighborsInfluencesDiagnosis(t *testing.T) {
	// Handshake — относительно свежий (60s, не критично), pingCheck не задан,
	// конфликта нет: per-tunnel диагностика не выдаёт строк, и в дело вступает
	// корреляция с соседями. Живые соседи → "проблема локальная".
	got := FormatHard(HardArgs{
		Nickname:  "vasya",
		CheckName: "tunnel_awg11",
		HardSince: time.Now(),
		Check: wire.Check{Name: "tunnel_awg11", Status: "fail", Details: map[string]any{
			"tunnel_name":       "main",
			"interface":         "nwg0",
			"handshake_age_sec": 60,
		}},
		Neighbors: []NeighborSummary{
			{CheckName: "tunnel_awg12", TunnelName: "backup", Interface: "nwg1", Status: "alive", HandshakeAge: 12},
		},
	})
	if !strings.Contains(got, "Соседние VPN-туннели живы") {
		t.Errorf("missing neighbors-alive hypothesis:\n%s", got)
	}
	// Живой сосед -- не доказательство, что трафик на нём (v0.64, B7): красная,
	// пока движок не увёл или цепочка не показала, что трафик идёт мимо.
	if strings.Contains(got, "🟡") {
		t.Errorf("живой сосед ещё не обход:\n%s", got)
	}

	// Мёртвые соседи → диагноз указывает на WAN/провайдера.
	got2 := FormatHard(HardArgs{
		Nickname:  "vasya",
		CheckName: "tunnel_awg11",
		HardSince: time.Now(),
		Check: wire.Check{Name: "tunnel_awg11", Status: "fail", Details: map[string]any{
			"tunnel_name":       "main",
			"interface":         "nwg0",
			"handshake_age_sec": 60,
		}},
		Neighbors: []NeighborSummary{
			{CheckName: "tunnel_awg12", TunnelName: "backup", Interface: "nwg1", Status: "dead", HandshakeAge: 800},
		},
	})
	if !strings.Contains(got2, "WAN") && !strings.Contains(got2, "провайдер") {
		t.Errorf("missing WAN/provider hypothesis:\n%s", got2)
	}
	if !strings.Contains(got2, "🔴") {
		t.Errorf("multi-tunnel outage should stay red:\n%s", got2)
	}
}

func TestFormatRecovery(t *testing.T) {
	since := time.Date(2026, 4, 26, 20, 3, 0, 0, time.UTC)
	got := FormatRecovery(RecoveryArgs{
		Nickname:    "vasya",
		CheckName:   "awg_handshake",
		HardSince:   since,
		RecoveredAt: since.Add(7 * time.Minute),
	})
	for _, want := range []string{"🟢", "vasya", "снова в норме", "Простой:", "7 мин"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %q", want, got)
		}
	}
}

func TestFormatRecovery_TunnelEchoesLinkedRoutesAndName(t *testing.T) {
	since := time.Date(2026, 4, 26, 20, 3, 0, 0, time.UTC)
	got := FormatRecovery(RecoveryArgs{
		Nickname:    "vasya",
		CheckName:   "tunnel_awg11",
		HardSince:   since,
		RecoveredAt: since.Add(12 * time.Minute),
		Check: wire.Check{
			Status: "ok",
			Details: map[string]any{
				"tunnel_name":   "primary",
				"interface":     "nwg1",
				"routes_dns":    48,
				"routes_static": 3,
			},
		},
	})
	if !strings.Contains(got, "primary") {
		t.Errorf("recovery should mention tunnel name: %s", got)
	}
	if !strings.Contains(got, "Снова работают правила: 48 по именам сайтов, 3 по адресам") {
		t.Errorf("recovery footer with linked routes missing: %s", got)
	}
}

func TestFormatRecovery_TunnelWithoutDetails_StillRendersBare(t *testing.T) {
	got := FormatRecovery(RecoveryArgs{
		Nickname:    "vasya",
		CheckName:   "tunnel_awg11",
		HardSince:   time.Now(),
		RecoveredAt: time.Now(),
	})
	if !strings.Contains(got, "снова работает") {
		t.Errorf("bare recovery line missing: %s", got)
	}
	if strings.Contains(got, "Вернулись правила") {
		t.Errorf("footer must be absent when no details: %s", got)
	}
}

func TestFormatRouterOffline(t *testing.T) {
	got := FormatRouterOffline("vasya", 11*time.Minute)
	for _, want := range []string{"vasya", "Роутер не на связи", "Что не работает:", "Что я думаю:", "Что делать:", "11 мин"} {
		if !strings.Contains(got, want) {
			t.Fatalf("got: %s", got)
		}
	}
}

func TestFormatRealert(t *testing.T) {
	hardSince := time.Date(2026, 4, 28, 9, 3, 0, 0, time.UTC)
	msg := FormatRealert(RealertArgs{
		Nickname:     "vasya",
		CheckName:    "awg_handshake",
		HardSince:    hardSince,
		RealertCount: 2,
	})
	for _, want := range []string{"🔁", "vasya", "Всё ещё:", "напомню снова через", "#2"} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q in: %q", want, msg)
		}
	}
}

func TestFormatRealertKeepsAdvisoryToneAndAction(t *testing.T) {
	hardSince := time.Date(2026, 4, 28, 9, 3, 0, 0, time.UTC)
	msg := FormatRealert(RealertArgs{
		Nickname:     "vasya",
		CheckName:    "hydraroute",
		HardSince:    hardSince,
		RealertCount: 1,
		Check: wire.Check{Name: "hydraroute", Status: "fail", Details: map[string]any{
			"installed": true, "running": false,
		}},
	})
	for _, want := range []string{"🟡", "Всё ещё требует внимания:", "На что обратить внимание:", "Что делать:", "перезагрузка роутера"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("missing advisory realert part %q in:\n%s", want, msg)
		}
	}
}

func TestPluralServers(t *testing.T) {
	cases := []struct {
		n    int
		want string
	}{
		{1, "1 сервер"},
		{2, "2 сервера"},
		{4, "4 сервера"},
		{5, "5 серверов"},
		{11, "11 серверов"},
		{14, "14 серверов"},
		{21, "21 сервер"},
		{22, "22 сервера"},
		{25, "25 серверов"},
		{100, "100 серверов"},
		{101, "101 сервер"},
	}
	for _, c := range cases {
		if got := pluralServers(c.n); got != c.want {
			t.Errorf("pluralServers(%d) = %q, want %q", c.n, got, c.want)
		}
	}
}

func TestHumaniseNetErr_CoversCommonErrors(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"read tcp 1.2.3.4:80->5.6.7.8:443: connection reset by peer", "соединение сброшено"},
		{"write: broken pipe", "канал порван"},
		{"write: EPIPE", "канал порван"},
		{"lookup foo.bar: NXDOMAIN", "имя не резолвится"},
		{"context canceled", "отменено"},
	}
	for _, c := range cases {
		if got := humaniseNetErr(c.in); got != c.want {
			t.Errorf("humaniseNetErr(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestHumanAgeSec(t *testing.T) {
	cases := map[int]string{
		5:    "5с",
		90:   "1 мин 30 с",
		3600: "1ч 0м",
		7320: "2ч 2м",
	}
	for in, want := range cases {
		if got := humanAgeSec(in); got != want {
			t.Errorf("humanAgeSec(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestHumaniseNetErr(t *testing.T) {
	cases := map[string]string{
		"read: read udp 1.1.1.1:1->2.2.2.2:53: i/o timeout": "таймаут",
		"connect: connection refused":                       "отказ соединения",
		"dial: no route to host":                            "нет маршрута",
		"":                                                  "ошибка",
	}
	for in, want := range cases {
		if got := humaniseNetErr(in); got != want {
			t.Errorf("humaniseNetErr(%q) = %q, want %q", in, got, want)
		}
	}
}

// Линия упала, но соседняя жива -- значит обход работает, и трафик идёт через
// неё. Гнать человека чинить то, что у него работает, тревога не имеет права:
// приложение в этот же момент честно пишет «работает на запасной линии»
// (miniapp/src/routerHeadline.js), и два голоса одной системы обязаны
// говорить одно и то же. Чинить всё равно надо -- запасная осталась одна, --
// но это предупреждение, а не «всё сломалось».
func TestFormatHardTunnelWithLiveSpareIsHonest(t *testing.T) {
	got := FormatHard(HardArgs{
		Nickname: "router-a", CheckName: "tunnel_awg11",
		HardSince: time.Now(),
		Check: wire.Check{
			Name: "tunnel_awg11", Status: "fail",
			Details: map[string]any{"tunnel_name": "Франкфурт", "interface": "nwg1"},
		},
		Neighbors: []NeighborSummary{
			{CheckName: "tunnel_awg12", TunnelName: "Амстердам", Status: "alive"},
		},
	})

	// Живой сосед не значит, что трафик на нём: обещать обход нельзя, пока увод не
	// подтверждён (v0.64, B7). Подтверждение дописывает в тревогу движок.
	if strings.Contains(got, "обход идёт") || strings.Contains(got, "Пока ничего") {
		t.Fatalf("обещан обход, увод которого не подтверждён:\n%s", got)
	}
	if !strings.Contains(got, "🔴") {
		t.Fatalf("трафик всё ещё ведётся в мёртвый VPN-туннель:\n%s", got)
	}
}

// Упал запасной (тот же признак, что reserve_only_alert у экрана), трафик идёт
// через живого: не красная и не «сейчас туда не доходит» (B5).
func TestFormatHardReserveIsNotCarrierAlarm(t *testing.T) {
	args := HardArgs{
		Nickname: "router-a", CheckName: "tunnel_awg12", HardSince: time.Now(),
		Check:   wire.Check{Name: "tunnel_awg12", Status: "fail", Details: map[string]any{"tunnel_name": "Амстердам", "handshake_age_sec": 900}},
		Traffic: &TrafficFacts{Via: "Франкфурт"},
	}
	got := FormatHard(args)
	for _, want := range []string{"🟡", "Запасной VPN-туннель «Амстердам» не работает", "трафик идёт через «Франкфурт»", "Спешки нет"} {
		if !strings.Contains(got, want) {
			t.Errorf("нет %q:\n%s", want, got)
		}
	}
	for _, bad := range []string{"🔴", "не доходит", "Что это ломает"} {
		if strings.Contains(got, bad) {
			t.Errorf("есть %q:\n%s", bad, got)
		}
	}
	re := FormatRealert(RealertArgs{Nickname: "router-a", CheckName: "tunnel_awg12", HardSince: time.Now(), RealertCount: 1,
		Check: args.Check, Traffic: args.Traffic})
	if strings.Contains(re, "🔴") || !strings.Contains(re, "трафик идёт через «Франкфурт»") {
		t.Errorf("напоминание говорит иначе, чем тревога:\n%s", re)
	}
}

// Упало несущее звено: что с запасным -- факт из цепочки, а не из соседей.
func TestFormatHardCarrierSpareFacts(t *testing.T) {
	base := HardArgs{
		Nickname: "router-a", CheckName: "tunnel_awg11", HardSince: time.Now(),
		Check:     wire.Check{Name: "tunnel_awg11", Status: "fail", Details: map[string]any{"tunnel_name": "Франкфурт", "handshake_age_sec": 900, "routes_dns": 2}},
		Neighbors: []NeighborSummary{{CheckName: "tunnel_awg99", TunnelName: "Посторонний", Status: "ok"}},
	}
	none := base
	none.Traffic = &TrafficFacts{NoSpare: true}
	got := FormatHard(none)
	if !strings.Contains(got, "Живого запасного VPN-туннеля нет") || strings.Contains(got, "пойдёт через запасной") {
		t.Errorf("живой сосед вне цепочки не запасной:\n%s", got)
	}
	spare := base
	spare.Traffic = &TrafficFacts{Spare: "Амстердам"}
	got = FormatHard(spare)
	if !strings.Contains(got, "Запасной VPN-туннель «Амстердам» на связи") || !strings.Contains(got, "🔴") {
		t.Errorf("запасной на связи, а трафик ещё не на нём:\n%s", got)
	}
}

// Сырая ошибка с адресом -- в журнал, не владельцу (B6).
func TestFormatHardNoRawErrorForOwner(t *testing.T) {
	raw := `awgmgr GET /api/system/info: Get "http://127.0.0.1:2222/api/system/info": EOF`
	for _, check := range []string{"awg_manager", "tunnels", "hydraroute", "какая-то_новая_проверка"} {
		got := FormatHard(HardArgs{Nickname: "router-a", CheckName: check, HardSince: time.Now(),
			Check: wire.Check{Name: check, Status: "fail", Details: map[string]any{"error": raw}}})
		if strings.Contains(got, "awgmgr") || strings.Contains(got, "http://") || strings.Contains(got, "EOF") {
			t.Errorf("%s: сырая ошибка в тревоге:\n%s", check, got)
		}
	}
}

// А вот когда живых соседей нет, обход действительно потерян -- и тут тревога
// обязана быть тревогой.
func TestFormatHardTunnelWithoutSpareIsAlarming(t *testing.T) {
	got := FormatHard(HardArgs{
		Nickname: "router-a", CheckName: "tunnel_awg11",
		HardSince: time.Now(),
		Check: wire.Check{
			Name: "tunnel_awg11", Status: "fail",
			Details: map[string]any{"tunnel_name": "Франкфурт", "interface": "nwg1"},
		},
		Neighbors: []NeighborSummary{
			{CheckName: "tunnel_awg12", TunnelName: "Амстердам", Status: "dead"},
		},
	})
	if strings.Contains(got, "запасн") {
		t.Fatalf("живого резерва нет -- обещать обход нельзя:\n%s", got)
	}
}

// После переезда уведомлений в личку советы читает ВЛАДЕЛЕЦ роутера, а не
// оператор со старой панелью бота в теме группы. У него нет ни этих кнопок,
// ни SSH на роутер, ни opkg. Совет, который нельзя выполнить, хуже
// отсутствующего: человек решает, что сломано непоправимо.
func TestAdviceNeverSendsOwnerWhereHeCannotGo(t *testing.T) {
	// Запрещённые обороты: доступ, которого у владельца нет, и кнопки
	// старой панели, которых в личке не существует.
	forbidden := []string{"ssh ", "SSH", "opkg", "logread", "/opt/etc/init.d"}
	oldPanel := []string{"🛠 Обслуживание", "🎛 Туннели", "📊 Что происходит?", "🛡 PingCheck", "🌍 Через туннель?", "🇷🇺 Напрямую?"}

	cases := []struct {
		name  string
		check string
		d     map[string]any
	}{
		{"линия без рукопожатия", "tunnel_awg11", map[string]any{"tunnel_name": "Франкфурт"}},
		{"линия давно молчит", "tunnel_awg11", map[string]any{"tunnel_name": "Франкфурт", "handshake_age_sec": 900}},
		{"линия с выключенной проверкой связи", "tunnel_awg11", map[string]any{"tunnel_name": "Франкфурт", "handshake_age_sec": 900, "ping_check_status": "disabled"}},
		{"конфликт адресов", "tunnel_awg11", map[string]any{"tunnel_name": "Франкфурт", "address_conflict": true}},
		{"имена сайтов не находятся", "dns", map[string]any{"endpoints": 2, "failed_count": 2}},
		{"панель роутера молчит", "awg_manager", map[string]any{}},
		{"реестр линий недоступен", "tunnels", map[string]any{}},
		{"HydraRoute не установлен", "hydraroute", map[string]any{"installed": false}},
		{"HydraRoute остановлен", "hydraroute", map[string]any{"installed": true, "running": false}},
		{"свой DNS-сервер молчит, работают запасные", "resolver_guard", map[string]any{
			"mode": "fallback", "reason": "fallback", "candidate": "198.51.100.53", "since": "2026-09-11T10:00:00Z",
		}},
		{"свой DNS-сервер молчит, запасных нет", "resolver_guard", map[string]any{"reason": "no_live_fallback"}},
		{"запасные DNS-серверы не снялись", "resolver_guard", resolverGuardForeignLeftoverDetails()},
		{"сервер имён для русских сайтов молчит", "dns_ru", dnsRuDownDetails()},
		{"VPN-туннель не меняет адрес", "bypass_leak", bypassLeakDetails("ok")},
		{"линия не поднимается", "awgm_unstick", map[string]any{"reason": "gave_up", "tunnels": []any{map[string]any{
			"tunnel_id": "nwg0", "name": "Франкфурт", "status": "broken", "steps": []any{"restart", "service_restart"}}}}},
		{"сервисы не открываются через VPN-туннель", "external_reach", map[string]any{
			"targets_total": 2, "via_interface": "nwg0",
			"targets_failed": []any{
				map[string]any{"name": "youtube", "err": "i/o timeout"},
				map[string]any{"name": "telegram", "err": "i/o timeout"},
			},
		}},
		{"часть сервисов не открывается", "external_reach", map[string]any{
			"targets_total":  3,
			"targets_failed": []any{map[string]any{"name": "youtube", "err": "i/o timeout"}},
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FormatHard(HardArgs{
				Nickname: "router-a", CheckName: tc.check, HardSince: time.Now(),
				Check: wire.Check{Name: tc.check, Status: "fail", Details: tc.d},
			})
			for _, bad := range forbidden {
				if strings.Contains(got, bad) {
					t.Errorf("владельцу советуют недоступное (%q):\n%s", bad, got)
				}
			}
			for _, bad := range oldPanel {
				if strings.Contains(got, bad) {
					t.Errorf("совет ведёт в старую панель бота (%q):\n%s", bad, got)
				}
			}
		})
	}
}

// Уведомление «роутер не на связи» -- то же самое: его читает владелец.
func TestOfflineAdviceIsForOwner(t *testing.T) {
	got := FormatRouterOffline("router-a", 12*time.Minute)
	for _, bad := range []string{"SSH", "ssh ", "/opt/etc/init.d", "heartbeat"} {
		if strings.Contains(got, bad) {
			t.Errorf("владельцу советуют недоступное или непонятное (%q):\n%s", bad, got)
		}
	}
}

// Тревогу читает владелец роутера, а не инженер. Слова, которых он нигде не
// видел, не объясняют поломку -- они её прячут.
func TestAlertSpeaksHumanRussian(t *testing.T) {
	// «hrneo», «selective», «демон» -- из разбора HydraRoute; «0 из 0» --
	// счётчик попыток выключенной проверки связи, которая ничего не пробовала.
	jargon := []string{"fails", "резолвинг", "heartbeat", "handshake", "апстрим",
		"static-маршрут", "DoH", "/24", "WAN", "UDP", "hrneo", "selective", "демон", "0 из 0",
		"ping", "рестарт"}

	cases := []struct {
		name  string
		check string
		d     map[string]any
	}{
		{"VPN-туннель", "tunnel_awg11", map[string]any{"tunnel_name": "Франкфурт", "handshake_age_sec": 900, "routes_dns": 48, "routes_static": 3}},
		{"проверка связи выключена", "tunnel_awg11", map[string]any{"tunnel_name": "Франкфурт", "handshake_age_sec": 900, "ping_check_status": "disabled"}},
		{"проверка связи включена", "tunnel_awg11", map[string]any{"tunnel_name": "Франкфурт", "handshake_age_sec": 900,
			"ping_check_status": "fail", "ping_check_fail_count": 2, "ping_check_fail_threshold": 3,
			"ping_check_restart_count": 2, "ping_check_last_latency_ms": 120}},
		{"имена сайтов", "dns", map[string]any{"endpoints": 2, "failed_count": 2, "rkn_probed": 2, "rkn_suspect": 2}},
		{"панель роутера", "awg_manager", map[string]any{}},
		{"реестр VPN-туннелей", "tunnels", map[string]any{}},
		{"HydraRoute не установлен", "hydraroute", map[string]any{"installed": false}},
		{"HydraRoute остановлен", "hydraroute", map[string]any{"installed": true, "running": false}},
		{"свой DNS-сервер, запасные работают", "resolver_guard", map[string]any{
			"mode": "fallback", "reason": "fallback", "candidate": "198.51.100.53", "since": "2026-09-11T10:00:00Z",
		}},
		{"свой DNS-сервер, запасные недоступны", "resolver_guard", map[string]any{"reason": "no_live_fallback"}},
		{"свой DNS-сервер, запасные не снялись", "resolver_guard", resolverGuardForeignLeftoverDetails()},
		{"сервер имён для русских сайтов", "dns_ru", dnsRuDownDetails()},
		{"VPN-туннель не меняет адрес", "bypass_leak", bypassLeakDetails("fail")},
		{"линия не поднимается", "awgm_unstick", map[string]any{"reason": "gave_up", "tunnels": []any{map[string]any{
			"tunnel_id": "nwg0", "name": "Франкфурт", "status": "broken", "steps": []any{"restart", "service_restart"}}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FormatHard(HardArgs{
				Nickname: "router-a", CheckName: tc.check, HardSince: time.Now(), ConsecFails: 3,
				Check: wire.Check{Name: tc.check, Status: "fail", Details: tc.d},
			})
			for _, w := range jargon {
				if strings.Contains(got, w) {
					t.Errorf("жаргон %q в тексте для владельца:\n%s", w, got)
				}
			}
			if strings.Contains(got, tc.check) && !strings.HasPrefix(tc.check, "tunnel_") {
				t.Errorf("имя проверки %q в тексте для владельца:\n%s", tc.check, got)
			}
		})
	}
	t.Run("свой DNS-сервер снова работает", func(t *testing.T) {
		since := time.Date(2026, 9, 11, 10, 0, 0, 0, time.UTC)
		got := FormatRecovery(RecoveryArgs{
			Nickname: "router-a", CheckName: "resolver_guard", HardSince: since, RecoveredAt: since.Add(20 * time.Minute),
			Check: wire.Check{Name: "resolver_guard", Status: "ok", Details: map[string]any{"mode": "primary"}},
		})
		for _, w := range append(jargon, "resolver_guard") {
			if strings.Contains(got, w) {
				t.Errorf("жаргон %q в тексте для владельца:\n%s", w, got)
			}
		}
		// При восстановлении у бэкенда есть только свежий ok-отчёт
		// ({mode: primary}) -- причину поломки он не знает. Роутер мог уходить
		// на запасные (fallback), оставаться на молчащем своём
		// (no_live_fallback) или держать запасные рядом с отвечающим своим
		// (foreign_leftover). Во всех трёх случаях верно только «снова работает
		// через свой»: ни «снова отвечает», ни «не отвечал» -- в третьем свой
		// отвечал всё время. И «простоя» не было.
		if !strings.Contains(got, resolverGuardRecoveredHeadline) {
			t.Errorf("нет фразы о восстановлении:\n%s", got)
		}
		for _, bad := range []string{"Простой", "снова отвечает", "не отвечал"} {
			if strings.Contains(got, bad) {
				t.Errorf("восстановление обещает то, чего могло не быть (%q):\n%s", bad, got)
			}
		}
		if !strings.Contains(got, "Неполадка длилась: 20 мин") {
			t.Errorf("нет длительности неполадки:\n%s", got)
		}
	})
}

// resolverGuardForeignLeftoverDetails -- отчёт агента, когда роутер вернулся
// на свой DNS-сервер, а запасные рядом с ним не снялись (v0.30, 4b раунд 4).
func resolverGuardForeignLeftoverDetails() map[string]any {
	return map[string]any{
		"mode": "primary", "reason": "foreign_leftover", "since": "2026-09-11T10:00:00Z",
		"leftover": []any{"https upstream https://cloudflare-dns.com/dns-query", "https upstream https://cloudflare-dns.com/dns-query domain tmdb.org"},
	}
}

// Запасные DNS-серверы не снялись после возврата: свой отвечает, сайты
// открываются, но часть запросов идёт мимо него и его фильтров. Тон --
// «обратить внимание», как у перехода на запасные. Про молчащий свой сервер
// здесь ни слова: он отвечает.
func TestResolverGuardForeignLeftoverSaysWhatHappened(t *testing.T) {
	got := FormatHard(HardArgs{
		Nickname: "router-a", CheckName: "resolver_guard", HardSince: time.Now(), ConsecFails: 2,
		Check: wire.Check{Name: "resolver_guard", Status: "fail", Details: resolverGuardForeignLeftoverDetails()},
	})
	for _, want := range []string{
		"Запасные DNS-серверы не снялись — сайты открываются, но часть запросов идёт мимо фильтров",
		"🟡", "11.09 13:00 МСК", "перезагрузите роутер",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("нет %q:\n%s", want, got)
		}
	}
	for _, bad := range []string{"не отвечает", "cloudflare", "upstream", "tmdb.org", "🔴"} {
		if strings.Contains(got, bad) {
			t.Errorf("лишнее или неверное (%q):\n%s", bad, got)
		}
	}
	if lbl := wakeCheckLabel(wire.Check{Name: "resolver_guard", Status: "fail", Details: resolverGuardForeignLeftoverDetails()}); !strings.Contains(lbl, "запасные DNS-серверы не снялись") || strings.Contains(lbl, "не отвечает") {
		t.Errorf("wake label=%q, want the fallback servers that stayed, not a silent own server", lbl)
	}
}

// Сторож своего DNS-сервера говорит владельцу, что уже случилось с роутером
// и чем это грозит, -- тремя фразами из спеки dns-watchdog. Запасные живы --
// тон «обратить внимание»: сайты открываются. Запасных нет -- тревога.
func TestResolverGuardAlertSaysWhatHappened(t *testing.T) {
	hard := func(d map[string]any) string {
		return FormatHard(HardArgs{
			Nickname: "router-a", CheckName: "resolver_guard", HardSince: time.Now(), ConsecFails: 2,
			Check: wire.Check{Name: "resolver_guard", Status: "fail", Details: d},
		})
	}

	fallback := hard(map[string]any{"mode": "fallback", "reason": "fallback", "candidate": "198.51.100.53", "since": "2026-09-11T10:00:00Z"})
	for _, want := range []string{
		"Свой DNS-сервер не отвечает — роутер временно перешёл на запасные, сайты открываются",
		"🟡", "свой DNS-сервер",
	} {
		if !strings.Contains(fallback, want) {
			t.Errorf("fallback: нет %q:\n%s", want, fallback)
		}
	}
	// Адрес запасного владельцу ничего не говорит.
	if strings.Contains(fallback, "198.51.100.53") {
		t.Errorf("fallback: адрес запасного в тексте для владельца:\n%s", fallback)
	}

	dead := hard(map[string]any{"reason": "no_live_fallback"})
	for _, want := range []string{
		"Свой DNS-сервер не отвечает, а запасные недоступны — сайты по имени могут не открываться",
		"🔴",
	} {
		if !strings.Contains(dead, want) {
			t.Errorf("no_live_fallback: нет %q:\n%s", want, dead)
		}
	}
	if strings.Contains(dead, "сайты открываются") {
		t.Errorf("no_live_fallback обещает, что сайты открываются:\n%s", dead)
	}

	since := time.Date(2026, 9, 11, 10, 0, 0, 0, time.UTC)
	rec := FormatRecovery(RecoveryArgs{
		Nickname: "router-a", CheckName: "resolver_guard", HardSince: since, RecoveredAt: since.Add(20 * time.Minute),
		Check: wire.Check{Name: "resolver_guard", Status: "ok", Details: map[string]any{"mode": "primary"}},
	})
	if !strings.Contains(rec, "Роутер снова работает через свой DNS-сервер") {
		t.Errorf("recovery: нет фразы о восстановлении:\n%s", rec)
	}
	if strings.Contains(rec, "Простой") || strings.Contains(rec, "Роутер вернулся") || strings.Contains(rec, "снова отвечает") {
		t.Errorf("recovery: обещает простой, возврат или молчание своего сервера, которых могло не быть:\n%s", rec)
	}

	if got := wakeCheckLabel(wire.Check{Name: "resolver_guard", Status: "fail"}); !strings.Contains(got, "DNS-сервер") {
		t.Errorf("wake label=%q, want words about the own DNS server", got)
	}
}

// Проверка сторожа становится ok и тогда, когда сторож перестал следить:
// своего DNS-сервера нет в настройках роутера (idle). «Роутер снова работает
// через свой DNS-сервер» тут неправда -- своего сервера в настройках нет. Свежий
// ok-отчёт доходит до FormatRecovery, и текст обязан читать его details.
func TestResolverGuardRecoveryWhenWatchdogStoppedWatching(t *testing.T) {
	since := time.Date(2026, 9, 11, 10, 0, 0, 0, time.UTC)
	rec := func(d map[string]any) string {
		return FormatRecovery(RecoveryArgs{
			Nickname: "router-a", CheckName: "resolver_guard", HardSince: since, RecoveredAt: since.Add(20 * time.Minute),
			Check: wire.Check{Name: "resolver_guard", Status: "ok", Details: d},
		})
	}
	const back = "Роутер снова работает через свой DNS-сервер"

	byHand := rec(map[string]any{
		"mode": "primary", "idle": true, "idle_reason": "own_line_removed_by_hand",
		"leftover": []any{"https upstream https://cloudflare-dns.com/dns-query"},
	})
	// Кончилась ли неполадка, бот не знает -- «Неполадка длилась» было бы
	// обещанием. Точно известно только, сколько сторож о ней сообщал.
	for _, want := range []string{"Сторож DNS больше не следит", "своего DNS-сервера нет в настройках роутера", "вручную", "остались запасные DNS-серверы", "Сторож DNS сообщал о неполадке: 20 мин"} {
		if !strings.Contains(byHand, want) {
			t.Errorf("own_line_removed_by_hand: нет %q:\n%s", want, byHand)
		}
	}
	for _, bad := range []string{back, "cloudflare", "upstream", "Неполадка длилась"} {
		if strings.Contains(byHand, bad) {
			t.Errorf("own_line_removed_by_hand: лишнее (%q):\n%s", bad, byHand)
		}
	}

	dropped := rec(map[string]any{"mode": "primary", "idle": true, "idle_reason": "record_dropped_manual_cleanup"})
	for _, want := range []string{"Сторож DNS больше не следит", "своего DNS-сервера нет в настройках роутера", "вручную"} {
		if !strings.Contains(dropped, want) {
			t.Errorf("record_dropped_manual_cleanup: нет %q:\n%s", want, dropped)
		}
	}
	// Запись сброшена -- запасных сторож за собой не оставил, и сказать про
	// них нечего. А свою строку тут мог убрать и сам сторож при переходе на
	// запасные, так что «свой сервер убрали вручную» было бы неправдой.
	for _, bad := range []string{back, "остались запасные", "свой DNS-сервер убрали"} {
		if strings.Contains(dropped, bad) {
			t.Errorf("record_dropped_manual_cleanup: лишнее (%q):\n%s", bad, dropped)
		}
	}

	// Без причины: своего сервера в настройках нет с самого запуска сторожа --
	// правили ли их вручную, бот не знает.
	plain := rec(map[string]any{"mode": "primary", "idle": true})
	if !strings.Contains(plain, "Сторож DNS больше не следит") || strings.Contains(plain, "вручную") || strings.Contains(plain, back) {
		t.Errorf("idle без причины: нужен честный текст без «вручную»:\n%s", plain)
	}

	// Сторож ещё не прочитал настройки роутера после перезапуска агента: что
	// там сейчас, бот не знает -- и «снова работает» не обещает.
	unread := rec(map[string]any{"mode": "primary", "ready": false})
	if strings.Contains(unread, back) || !strings.Contains(unread, "не знает") {
		t.Errorf("ready:false: не должен обещать возврат на свой сервер:\n%s", unread)
	}

	// Обычное восстановление говорит прежние слова.
	if normal := rec(map[string]any{"mode": "primary"}); !strings.Contains(normal, back) {
		t.Errorf("обычное восстановление: нет %q:\n%s", back, normal)
	}
}

// Зелёный кружок обещает «всё снова в порядке». Это правда только для
// настоящего возврата на свой DNS-сервер. Сторож перестал следить, ещё не
// прочитал роутер или выключен вовсе -- кончилась ли неполадка, бот не знает.
func TestResolverGuardRecoveryBadgeOnlyGreenWhenBackOnOwn(t *testing.T) {
	since := time.Date(2026, 9, 14, 10, 0, 0, 0, time.UTC)
	rec := func(d map[string]any) string {
		return FormatRecovery(RecoveryArgs{
			Nickname: "router-a", CheckName: "resolver_guard", HardSince: since, RecoveredAt: since.Add(20 * time.Minute),
			Check: wire.Check{Name: "resolver_guard", Status: "ok", Details: d},
		})
	}
	back := rec(map[string]any{"mode": "primary"})
	if !strings.Contains(back, "🟢") {
		t.Errorf("настоящий возврат должен быть зелёным:\n%s", back)
	}
	for name, d := range map[string]map[string]any{
		"idle":         {"mode": "primary", "idle": true},
		"ready:false":  {"mode": "primary", "ready": false},
		"watchdog_off": {"reason": "watchdog_off"},
	} {
		out := rec(d)
		if strings.Contains(out, "🟢") || !strings.Contains(out, "🟡") {
			t.Errorf("%s: want 🟡 без 🟢:\n%s", name, out)
		}
	}
	off := rec(map[string]any{"reason": "watchdog_off"})
	for _, want := range []string{"Сторож DNS больше не работает", "мог остаться на запасных DNS-серверах до перезагрузки", "Сторож DNS сообщал о неполадке: 20 мин"} {
		if !strings.Contains(off, want) {
			t.Errorf("watchdog_off: нет %q:\n%s", want, off)
		}
	}
	for _, bad := range []string{"Роутер снова работает через свой DNS-сервер", "watchdog_off", "Неполадка длилась"} {
		if strings.Contains(off, bad) {
			t.Errorf("watchdog_off: лишнее %q:\n%s", bad, off)
		}
	}
}

// foreign_leftover сторож может прислать и в окне удержания, когда свой
// DNS-сервер как раз не отвечает: запасные тогда нарочно не снимаются. Текст
// говорит только то, что известно точно, -- без «свой отвечает», без обещания
// повтора «каждую минуту» (сторож ждёт, пока свой ответит, и интервал задаётся в
// конфиге), без «не записываются в сохранённые настройки» (сохранить может
// человек в веб-панели) и без счётчика «проверок подряд без ответа».
func TestResolverGuardForeignLeftoverClaimsOnlyWhatIsCertain(t *testing.T) {
	got := FormatHard(HardArgs{
		Nickname: "router-a", CheckName: "resolver_guard", HardSince: time.Now(), ConsecFails: 2,
		Check: wire.Check{Name: "resolver_guard", Status: "fail", Details: resolverGuardForeignLeftoverDetails()},
	})
	for _, want := range []string{
		"Запасные DNS-серверы остались в настройках роутера рядом со своим DNS-сервером",
		"при каждой проверке",
		"сторож DNS сам никогда не сохраняет",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("нет %q:\n%s", want, got)
		}
	}
	for _, bad := range []string{
		"Свой DNS-сервер отвечает", "работает через него",
		"каждую минуту",
		"не записываются в его сохранённые настройки", "после перезагрузки их не будет",
		"проверок подряд без ответа",
	} {
		if strings.Contains(got, bad) {
			t.Errorf("утверждает то, чего бот не знает (%q):\n%s", bad, got)
		}
	}
	// Счётчик уместен там, где свой сервер действительно молчит.
	fallback := FormatHard(HardArgs{
		Nickname: "router-a", CheckName: "resolver_guard", HardSince: time.Now(), ConsecFails: 2,
		Check: wire.Check{Name: "resolver_guard", Status: "fail", Details: map[string]any{"mode": "fallback", "reason": "fallback"}},
	})
	if !strings.Contains(fallback, "проверок подряд без ответа: 2") {
		t.Errorf("fallback: счётчик пропал:\n%s", fallback)
	}
}

// Число правил согласуется со словом. «3 правил по адресам» уходило в личку
// из ветки без резерва, где правила перечислены: слово было вбито в шаблон.
func TestAlertRulesCountAgrees(t *testing.T) {
	d := map[string]any{"tunnel_name": "Франкфурт", "handshake_age_sec": 900, "routes_dns": 1, "routes_static": 3}
	got := FormatHard(HardArgs{
		Nickname: "router-a", CheckName: "tunnel_awg11", HardSince: time.Now(), ConsecFails: 3,
		Check: wire.Check{Name: "tunnel_awg11", Status: "fail", Details: d},
	})
	for _, wrong := range []string{"1 правил ", "3 правил ", "1 правила", "3 правило"} {
		if strings.Contains(got, wrong) {
			t.Errorf("число не согласовано со словом: %q\n%s", wrong, got)
		}
	}
	if !strings.Contains(got, "3 по адресам") && !strings.Contains(got, "3 правила по адресам") {
		t.Errorf("тревога не называет правила по адресам:\n%s", got)
	}
}

// Напоминание обещает, когда напомнит снова, -- и обещает по-русски. «Через
// 6h» -- запись для логов, а не для владельца.
func TestRealertSaysWhenInRussian(t *testing.T) {
	got := FormatRealert(RealertArgs{
		Nickname: "router-a", CheckName: "tunnel_awg11", HardSince: time.Now().Add(-3 * time.Hour),
		RealertCount: 1, RealertEvery: 6 * time.Hour,
		Check: wire.Check{Name: "tunnel_awg11", Status: "fail", Details: map[string]any{"tunnel_name": "Франкфурт"}},
	})
	if !strings.Contains(got, "напомню снова через 6 ч") {
		t.Errorf("срок напоминания не по-русски:\n%s", got)
	}
}

// «Линия» отменена владельцем проекта: в приложении это VPN-туннель, полной
// формой в каждом упоминании. Голое «туннель» тоже не годится -- такого слова
// в приложении нет. Сторож проходит тревогу, напоминание и восстановление по
// всем веткам, которые говорят о VPN-туннелях, включая соседей и резерв.
var bareTunnelRe = regexp.MustCompile(`(^|[^-])[Тт]уннел`)

func assertSaysVPNTunnel(t *testing.T, what, got string) {
	t.Helper()
	if strings.Contains(strings.ToLower(got), "лини") {
		t.Errorf("%s: «линия» в тексте для владельца:\n%s", what, got)
	}
	// Имя вкладки в приложении — «Туннели»; во всех остальных местах
	// владелец должен видеть полную форму «VPN-туннель».
	clean := strings.ReplaceAll(got, "«Туннели»", "")
	if bareTunnelRe.MatchString(clean) {
		t.Errorf("%s: голое «туннель» без «VPN-»:\n%s", what, got)
	}
}

func TestAlertSaysVPNTunnelNotLine(t *testing.T) {
	alive := []NeighborSummary{{CheckName: "tunnel_awg12", TunnelName: "Амстердам", NDMSName: "Wireguard3", Interface: "nwg3", Status: "alive"}}
	dead := []NeighborSummary{{CheckName: "tunnel_awg12", TunnelName: "Амстердам", NDMSName: "Wireguard3", Interface: "nwg3", Status: "dead"}}
	dnsViaOne := map[string]any{"endpoints": 2, "failed_count": 2, "endpoints_detail": []any{
		map[string]any{"reachable": false, "type": "plain", "target": "198.51.100.53:53", "ndms_name": "Wireguard3", "err": "i/o timeout"},
		map[string]any{"reachable": false, "type": "plain", "target": "203.0.113.53:53", "ndms_name": "Wireguard3", "err": "i/o timeout"},
	}}
	cases := []struct {
		name  string
		check string
		d     map[string]any
		ns    []NeighborSummary
	}{
		{"без обмена ключами, резерв жив", "tunnel_awg11", map[string]any{"tunnel_name": "Франкфурт"}, alive},
		{"без обмена ключами, резерва нет", "tunnel_awg11", map[string]any{"tunnel_name": "Франкфурт"}, dead},
		{"давно молчит, резерв жив", "tunnel_awg11", map[string]any{"tunnel_name": "Франкфурт", "handshake_age_sec": 900,
			"routes_dns": 48, "routes_static": 3, "endpoint": "198.51.100.21:37634", "ping_check_status": "disabled"}, alive},
		{"давно молчит, резерва нет", "tunnel_awg11", map[string]any{"tunnel_name": "Франкфурт", "handshake_age_sec": 900, "routes_dns": 48}, dead},
		{"давно молчит, правил нет", "tunnel_awg11", map[string]any{"tunnel_name": "Франкфурт", "handshake_age_sec": 900}, nil},
		{"обмен ключами устарел", "tunnel_awg11", map[string]any{"tunnel_name": "Франкфурт", "handshake_age_sec": 300}, nil},
		{"свежий обмен ключами, соседи живы", "tunnel_awg11", map[string]any{"tunnel_name": "Франкфурт", "handshake_age_sec": 60}, alive},
		{"свежий обмен ключами, соседи молчат", "tunnel_awg11", map[string]any{"tunnel_name": "Франкфурт", "handshake_age_sec": 60}, dead},
		{"конфликт адресов", "tunnel_awg11", map[string]any{"tunnel_name": "Франкфурт", "address_conflict": true, "handshake_age_sec": 60}, nil},
		{"имена сайтов через один VPN-туннель, соседи живы", "dns", dnsViaOne, alive},
		{"имена сайтов через один VPN-туннель, соседи молчат", "dns", dnsViaOne, dead},
		{"имена сайтов через один VPN-туннель, соседей нет", "dns", dnsViaOne, nil},
		{"все серверы имён молчат, соседи живы", "dns", map[string]any{"endpoints": 2, "failed_count": 2}, alive},
		{"подмена ответов", "dns", map[string]any{"endpoints": 2, "failed_count": 0, "rkn_probed": 2, "rkn_suspect": 2}, nil},
		{"панель роутера", "awg_manager", map[string]any{}, nil},
		{"список VPN-туннелей", "tunnels", map[string]any{"error": "timeout", "tunnel_count": 3}, nil},
		{"HydraRoute сбоит", "hydraroute", map[string]any{"installed": true, "running": true}, nil},
		{"сервисы не открываются", "external_reach", map[string]any{"targets_total": 2, "via_interface": "nwg0",
			"targets_failed": []any{map[string]any{"name": "youtube", "err": "i/o timeout"}, map[string]any{"name": "telegram", "err": "i/o timeout"}}}, nil},
		{"сервисы не открываются, соседи молчат", "external_reach", map[string]any{"targets_total": 3}, dead},
		{"сервер имён для русских сайтов молчит", "dns_ru", dnsRuDownDetails(), alive},
		{"VPN-туннель не меняет адрес, резерв жив", "bypass_leak", bypassLeakDetails("ok"), alive},
		{"VPN-туннель не меняет адрес, резерва нет", "bypass_leak", bypassLeakDetails("ok"), dead},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chk := wire.Check{Name: tc.check, Status: "fail", Details: tc.d}
			args := HardArgs{Nickname: "router-a", CheckName: tc.check, HardSince: time.Now(), Check: chk, Neighbors: tc.ns}
			if strings.HasPrefix(tc.check, "tunnel_") && tc.ns != nil && neighborsAlive(tc.ns) {
				args.Traffic = &TrafficFacts{Spare: "Амстердам"}
			}
			hard := FormatHard(args)
			assertSaysVPNTunnel(t, "тревога", hard)
			assertSaysVPNTunnel(t, "напоминание", FormatRealert(RealertArgs{
				Nickname: "router-a", CheckName: tc.check, HardSince: time.Now(), RealertCount: 1, Check: chk, Neighbors: tc.ns,
			}))
			assertSaysVPNTunnel(t, "восстановление", FormatRecovery(RecoveryArgs{
				Nickname: "router-a", CheckName: tc.check, HardSince: time.Now().Add(-time.Hour), RecoveredAt: time.Now(),
				Check: wire.Check{Status: "ok", Details: tc.d},
			}))
			if strings.HasPrefix(tc.check, "tunnel_") && !strings.Contains(hard, "VPN-туннель «Франкфурт»") {
				t.Errorf("VPN-туннель называется по имени в ёлочках:\n%s", hard)
			}
			if strings.HasPrefix(tc.check, "tunnel_") && tc.ns != nil && neighborsAlive(tc.ns) &&
				!strings.Contains(hard, "апасной VPN-туннель «Амстердам»") {
				t.Errorf("резерв -- запасной VPN-туннель, мужской род:\n%s", hard)
			}
		})
	}
	bare := FormatRecovery(RecoveryArgs{Nickname: "router-a", CheckName: "tunnel_awg11", HardSince: time.Now(), RecoveredAt: time.Now()})
	assertSaysVPNTunnel(t, "восстановление без подробностей", bare)
	if !strings.Contains(bare, "VPN-туннель снова работает") {
		t.Errorf("голое восстановление тоже про VPN-туннель:\n%s", bare)
	}
}

// HydraRoute владельцу ничего не говорит: это имя он видел разве что в панели
// роутера. При первом упоминании в тексте -- пояснение, дальше просто имя:
// объяснять одно и то же в каждой строке -- шум.
func TestHydraRouteExplainedAtFirstMention(t *testing.T) {
	const explained = "HydraRoute (движок умной раздельной маршрутизации)"
	for _, st := range []struct {
		name string
		d    map[string]any
	}{
		{"не установлен", map[string]any{"installed": false}},
		{"остановлен", map[string]any{"installed": true, "running": false}},
		{"сбой", map[string]any{"installed": true, "running": true}},
	} {
		t.Run(st.name, func(t *testing.T) {
			chk := wire.Check{Name: "hydraroute", Status: "fail", Details: st.d}
			texts := map[string]string{
				"тревога": FormatHard(HardArgs{Nickname: "router-a", CheckName: "hydraroute", HardSince: time.Now(), Check: chk}),
				"напоминание": FormatRealert(RealertArgs{
					Nickname: "router-a", CheckName: "hydraroute", HardSince: time.Now(), RealertCount: 1, Check: chk,
				}),
				"восстановление": FormatRecovery(RecoveryArgs{
					Nickname: "router-a", CheckName: "hydraroute", HardSince: time.Now().Add(-time.Hour), RecoveredAt: time.Now(),
				}),
			}
			for what, got := range texts {
				first := strings.Index(got, "HydraRoute")
				if first < 0 || !strings.HasPrefix(got[first:], explained) {
					t.Errorf("%s: первое упоминание HydraRoute без пояснения:\n%s", what, got)
				}
				if n := strings.Count(got, "движок умной раздельной маршрутизации"); n != 1 {
					t.Errorf("%s: пояснение HydraRoute должно стоять ровно один раз, стоит %d:\n%s", what, n, got)
				}
			}
		})
	}
}

// Инженерные тревоги владельцу переписаны через последствие: он ничего не
// сделает с «реестром туннелей», но должен понять, что кнопки могут не
// сработать.
func TestControlPlaneAlertSpeaksAboutConsequence(t *testing.T) {
	// Проверка реестра линий называется «tunnels» -- категория awgmgr_api
	// нигде не является именем проверки.
	for _, check := range []string{"awg_manager", "tunnels"} {
		got := FormatHard(HardArgs{
			Nickname: "router-a", CheckName: check, HardSince: time.Now(),
			Check: wire.Check{Name: check, Status: "fail"},
		})
		if !strings.Contains(got, "интернет") && !strings.Contains(got, "Интернет") {
			t.Errorf("%s: владельцу надо сказать, мешает ли это интернету:\n%s", check, got)
		}
	}
}

// Под тревогой остались только «Открыть в приложении» и «Тише на час»:
// текст тревоги не имеет права ссылаться на командные кнопки, которых
// больше нет (restart_tunnel/diag_now/pingcheck_now/force_recheck/ack/mute).
func TestHardAndOfflineTextsDoNotReferenceRemovedButtons(t *testing.T) {
	forbidden := []string{
		"«Повторить проверку»", "«Диагностика»", "«Запустить диагностику»",
		"«Тест связи»", "«Запросить отчёт»", "«Перезапустить VPN-туннели»",
		"«Понял»", "«Тихо до утра»",
	}
	texts := map[string]string{
		"FormatHard(tunnel)": FormatHard(HardArgs{
			Nickname: "router-a", CheckName: "tunnel_awg11", HardSince: time.Now(),
			Check: wire.Check{Name: "tunnel_awg11", Status: "fail", Details: map[string]any{"tunnel_name": "vpn-nl"}},
		}),
		"FormatRouterOffline": FormatRouterOffline("router-a", 11*time.Minute),
	}
	for label, got := range texts {
		for _, bad := range forbidden {
			if strings.Contains(got, bad) {
				t.Errorf("%s: ссылается на исчезнувшую кнопку %s:\n%s", label, bad, got)
			}
		}
	}
}

// Автопочинка включена -- тревога последней строкой обещает дописать ход
// починки сюда же. Без неё строки нет. Строка проходит те же сторожа, что и
// вся тревога: читает владелец.
func TestFormatHard_AutoRepairLine(t *testing.T) {
	const line = "Автопочинка включена — начинаю чинить, допишу сюда."
	args := HardArgs{
		Nickname: "router-a", CheckName: "tunnel_awg11", HardSince: time.Now(), ConsecFails: 3,
		Check: wire.Check{Name: "tunnel_awg11", Status: "fail", Details: map[string]any{"tunnel_name": "Франкфурт", "handshake_age_sec": 900}},
	}
	if got := FormatHard(args); strings.Contains(got, "Автопочинка") {
		t.Fatalf("без автопочинки строки быть не может:\n%s", got)
	}
	args.AutoRepair = true
	got := FormatHard(args)
	lines := strings.Split(strings.TrimRight(got, "\n"), "\n")
	if last := lines[len(lines)-1]; !strings.Contains(last, line) {
		t.Fatalf("последняя строка %q, ждали %q:\n%s", last, line, got)
	}
	for _, bad := range []string{"ssh ", "SSH", "opkg", "fails", "handshake", "рестарт", "ping"} {
		if strings.Contains(got, bad) {
			t.Errorf("недопустимое %q в тревоге:\n%s", bad, got)
		}
	}
	tail := lines[len(lines)-1]
	for _, r := range tail {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			t.Fatalf("латиница в строке автопочинки: %q", tail)
		}
	}
}

func TestFormatHard_AwgmUnstickGaveUp(t *testing.T) {
	d := map[string]any{
		"reason": "gave_up",
		"tunnels": []any{map[string]any{
			"tunnel_id": "nwg0", "name": "Франкфурт", "status": "broken",
			"details": "Не запустился — перезапустите туннель", "steps": []any{"restart", "service_restart"},
			"since": "2026-10-09T12:00:00Z",
		}},
	}
	got := FormatHard(HardArgs{Nickname: "home", CheckName: "awgm_unstick", ConsecFails: 3,
		HardSince: time.Date(2026, 10, 9, 12, 5, 0, 0, time.UTC), Check: wire.Check{Name: "awgm_unstick", Status: "fail", Details: d}})
	for _, want := range []string{"VPN-туннель «Франкфурт» не поднимается", "перезапуск VPN-туннеля и awg-manager не помогли",
		"awg-manager пишет: «Не запустился — перезапустите туннель»"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
	for _, bad := range []string{"broken", "gave_up", "awgm_unstick", "service_restart"} {
		if strings.Contains(got, bad) {
			t.Errorf("служебное слово %q:\n%s", bad, got)
		}
	}
	// без details -- без цитаты; два туннеля -- общий заголовок
	d2 := map[string]any{"reason": "gave_up", "tunnels": []any{
		map[string]any{"tunnel_id": "a", "name": "A", "status": "broken", "steps": []any{"restart"}},
		map[string]any{"tunnel_id": "b", "name": "B", "status": "needs_start", "steps": []any{"start"}},
	}}
	got2 := FormatHard(HardArgs{Nickname: "home", CheckName: "awgm_unstick", Check: wire.Check{Name: "awgm_unstick", Status: "fail", Details: d2}})
	if !strings.Contains(got2, "Несколько VPN-туннелей не поднимаются") || strings.Contains(got2, "пишет") ||
		!strings.Contains(got2, "«A»") || !strings.Contains(got2, "«B»") {
		t.Errorf("two tunnels:\n%s", got2)
	}
	// ступени 2 не было (лимит раз в час) -- не врём, что её делали
	if !strings.Contains(got2, "перезапуск VPN-туннеля не помог") {
		t.Errorf("steps without service:\n%s", got2)
	}
}

func TestFormatRecovery_AwgmUnstick(t *testing.T) {
	got := FormatRecovery(RecoveryArgs{Nickname: "home", CheckName: "awgm_unstick",
		HardSince: time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC), RecoveredAt: time.Date(2026, 10, 9, 13, 0, 0, 0, time.UTC),
		Check: wire.Check{Name: "awgm_unstick", Status: "ok", Details: map[string]any{"active": ""}}})
	if !strings.Contains(got, "Зависшие VPN-туннели снова в порядке") {
		t.Errorf("recovery:\n%s", got)
	}
}

func TestFormatHard_AwgmUnstickNoTunnels(t *testing.T) {
	got := FormatHard(HardArgs{Nickname: "home", CheckName: "awgm_unstick",
		Check: wire.Check{Name: "awgm_unstick", Status: "fail", Details: map[string]any{"reason": "gave_up", "tunnels": []any{}}}})
	if !strings.Contains(got, "VPN-туннель не поднимается") || strings.Contains(got, "Несколько") {
		t.Errorf("no tunnels:\n%s", got)
	}
}

func TestFormatHard_AwgmUnstickFlapping(t *testing.T) {
	d := map[string]any{"reason": "gave_up", "tunnels": []any{map[string]any{
		"tunnel_id": "nwg0", "name": "Франкфурт", "status": "broken",
		"steps": []any{}, "flapping": true, "fixes": float64(3),
	}}}
	got := FormatHard(HardArgs{Nickname: "home", CheckName: "awgm_unstick", Check: wire.Check{Name: "awgm_unstick", Status: "fail", Details: d}})
	for _, want := range []string{"VPN-туннель «Франкфурт» не поднимается",
		"«Франкфурт»: зависает снова и снова — за час выводил его 3 раза, больше не трогаю. Похоже на сервер или конфиг."} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "перезапуск") {
		t.Errorf("flapping text must not claim a restart did not help:\n%s", got)
	}
	for _, bad := range []string{"broken", "gave_up", "awgm_unstick", "service_restart", "flapping", "needs_start", "needs_stop", "starting", "stopping"} {
		if strings.Contains(got, bad) {
			t.Errorf("служебное слово %q:\n%s", bad, got)
		}
	}
}

func TestPluralTimes(t *testing.T) {
	for n, want := range map[int]string{3: "раза", 4: "раза", 5: "раз", 11: "раз", 12: "раз", 22: "раза", 25: "раз"} {
		if got := pluralTimes(n); got != want {
			t.Errorf("%d: %q", n, got)
		}
	}
}

func TestFormatHard_EntwareSpaceAndProxyTunnelAndAWGMRoute(t *testing.T) {
	space := FormatHard(HardArgs{
		Nickname:  "home",
		CheckName: "entware_space",
		Check: wire.Check{
			Name:    "entware_space",
			Status:  "fail",
			Details: map[string]any{"free_kb": 8192, "total_kb": 102400, "free_pct": 8, "low": true},
		},
	})
	if !strings.Contains(space, "Заканчивается место на накопителе роутера") || !strings.Contains(space, "8.0 МБ") {
		t.Fatalf("unexpected entware_space alert:\n%s", space)
	}

	proxy := FormatHard(HardArgs{
		Nickname:  "home",
		CheckName: "tunnel_sb0",
		Check: wire.Check{
			Name:    "tunnel_sb0",
			Status:  "fail",
			Details: map[string]any{"tunnel_name": "VLESS", "tunnel_type": "vless"},
		},
	})
	if strings.Contains(proxy, "обмен ключами") {
		t.Fatalf("proxy tunnel alert must not mention handshake:\n%s", proxy)
	}

	ar := FormatHard(HardArgs{
		Nickname:  "home",
		CheckName: "hydraroute",
		Check: wire.Check{
			Name:    "hydraroute",
			Status:  "fail",
			Details: map[string]any{"awgm_route_enabled": true, "awgm_route_active": false},
		},
	})
	if !strings.Contains(ar, "AWGM Route") || strings.Contains(ar, "не установлен") {
		t.Fatalf("hydraroute with awgm_route_enabled must name AWGM Route, not missing HydraRoute:\n%s", ar)
	}
}

func TestHumaniseNetErr_FirewallEPERMAndUTF8SafeFallback(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"write: write udp 203.0.113.10:59312->8.8.8.8:53: write: operation not permitted", "заблокировано файрволом роутера"},
		{"connect: EPERM", "заблокировано файрволом роутера"},
		{"dial tcp: permission denied", "нет доступа"},
		{"tls: x509: certificate signed by unknown authority", "ошибка сертификата TLS"},
		{"read tcp: unexpected EOF", "соединение оборвалось"},
		{"EOF", "соединение оборвалось"},
		{"write udp 198.51.100.1:12345->8.8.8.8:53: custom error", "custom error"},
	}
	for _, c := range cases {
		if got := humaniseNetErr(c.in); got != c.want {
			t.Errorf("humaniseNetErr(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	cyrillicLong := strings.Repeat("ошибка", 15) // > 60 рун, многобайтный UTF-8
	got := humaniseNetErr(cyrillicLong)
	if !utf8.ValidString(got) || len([]rune(got)) > 60 {
		t.Fatalf("humaniseNetErr UTF-8 truncation broke string: valid=%v runes=%d %q", utf8.ValidString(got), len([]rune(got)), got)
	}
}

func TestDNSAlertIgnoresSkippedAndMixedFailureDoesNotBlameTunnel(t *testing.T) {
	d := map[string]any{
		"endpoints":     4,
		"failed_count":  2,
		"skipped_count": 1,
		"endpoints_detail": []any{
			map[string]any{"type": "plain", "target": "8.8.8.8:53", "reachable": false, "err": "operation not permitted"},
			map[string]any{"type": "dot", "target": "1.1.1.1:853", "ndms_name": "Wireguard1", "reachable": false, "err": "i/o timeout"},
			map[string]any{"type": "dot", "target": "9.9.9.9:853", "ndms_name": "Wireguard6", "reachable": false, "skipped": true},
			map[string]any{"type": "doh", "target": "https://dns.yandex.ru/dns-query", "reachable": true},
		},
	}
	ns := []NeighborSummary{
		{CheckName: "tunnel_awg11", TunnelName: "Основной", NDMSName: "Wireguard1", Interface: "nwg1", Status: "alive", HandshakeAge: 5},
		{CheckName: "tunnel_awg16", TunnelName: "Резервный", NDMSName: "Wireguard6", Interface: "nwg6", Status: "alive", HandshakeAge: 5},
	}
	got := FormatHard(HardArgs{
		Nickname: "router-a", CheckName: "dns", HardSince: time.Now(), ConsecFails: 3,
		Check: wire.Check{Name: "dns", Status: "fail", Details: d}, Neighbors: ns,
	})
	for _, bad := range []string{"Все упавшие DNS-серверы", "Оба упавших DNS-сервера", "Резервный", "испортился именно VPN-туннель", "начните с его перезапуска"} {
		if strings.Contains(got, bad) {
			t.Errorf("mixed/skipped DNS failure must not blame one tunnel (%q):\n%s", bad, got)
		}
	}
	if !strings.Contains(got, "заблокировано файрволом роутера") || !strings.Contains(got, "на экране «DNS»") {
		t.Fatalf("expected human EPERM label and «DNS» hint in:\n%s", got)
	}
}

func TestRecoveryHeadline_DistinguishesRoutingEngines(t *testing.T) {
	if got := recoveryHeadline("hydraroute", map[string]any{"awgm_route_active": true}); !strings.Contains(got, "AWGM Route") {
		t.Fatalf("expected AWGM Route recovery headline, got %q", got)
	}
	if got := recoveryHeadline("hydraroute", map[string]any{"singbox_router_enabled": true}); !strings.Contains(got, "sing-box") {
		t.Fatalf("expected sing-box recovery headline, got %q", got)
	}
	if got := recoveryHeadline("hydraroute", map[string]any{"installed": true, "running": true}); !strings.Contains(got, "HydraRoute") {
		t.Fatalf("expected HydraRoute fallback headline, got %q", got)
	}
}
