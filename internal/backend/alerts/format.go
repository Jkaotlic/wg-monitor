package alerts

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/notify"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// HardArgs feeds FormatHard. Check carries the raw probe payload from the
// agent (post-pivot: rich Details from awg-manager). IsMobile gates the
// 📱 badge in the title.
//
// Neighbors is optional context — short summaries of OTHER tunnels of the
// same user. Used both as a source of correlation hints in the diagnose
// helper and as a "других VPN-туннелей" hint in the advice line.
type HardArgs struct {
	Nickname    string
	CheckName   string
	ConsecFails int
	HardSince   time.Time
	IsMobile    bool
	Check       wire.Check
	Neighbors   []NeighborSummary
	// AutoRepair -- у VPN-туннеля включена автопочинка: тревога последней
	// строкой обещает дописать ход починки сюда же (notify.Repairs правит
	// это сообщение).
	AutoRepair bool
	// Traffic -- где сейчас идёт трафик; nil -- не знаем.
	Traffic *TrafficFacts
}

// TrafficFacts -- что известно о трафике в момент тревоги про VPN-туннель.
// Считает backend теми же функциями, что и экран: живой сосед сам по себе не
// значит, что трафик уже на нём -- без работающего ping-check политика так и ведёт
// его в мёртвое первое звено, пока движок не уведёт. Поэтому «трафик идёт через»
// тревога говорит только про Via.
type TrafficFacts struct {
	// Via -- упал запасной (тот же признак, что reserve_only_alert на экране), а
	// трафик идёт через этот живой VPN-туннель.
	Via string
	// Spare -- упало звено, несущее трафик; это первый живой запасной той же
	// цепочки. Трафик на нём ещё не идёт.
	Spare string
	// NoSpare -- упало звено, несущее трафик, а живого запасного в цепочке нет.
	NoSpare bool
}

// Ключи TrafficFacts в копии details: через них факт доходит до функций текста,
// не меняя сигнатуры десятка соседних категорий.
const (
	trafficViaKey     = "traffic_via"
	trafficSpareKey   = "traffic_spare"
	trafficNoSpareKey = "traffic_no_spare"
)

func withTraffic(d map[string]any, f *TrafficFacts) map[string]any {
	if f == nil {
		return d
	}
	out := make(map[string]any, len(d)+2)
	for k, v := range d {
		out[k] = v
	}
	if f.Via != "" {
		out[trafficViaKey] = f.Via
	}
	if f.Spare != "" {
		out[trafficSpareKey] = f.Spare
	}
	if f.NoSpare {
		out[trafficNoSpareKey] = true
	}
	return out
}

// noLiveSpare -- живого запасного нет: цепочка знает это точно (сосед вне цепочки
// подхватить трафик не может), без цепочки судим по соседям.
func noLiveSpare(d map[string]any, ns []NeighborSummary) bool {
	if no, _ := d[trafficNoSpareKey].(bool); no {
		return true
	}
	_, ok := liveSpare(ns)
	return !ok
}

// AutoRepairLine -- последняя строка тревоги, когда автопочинка включена.
// Сам текст -- в notify: нить починки вырезает его из тревоги.
const AutoRepairLine = notify.AutoRepairLine

type NeighborSummary struct {
	CheckName    string // e.g. "tunnel_awg11"
	TunnelName   string // pretty name from Details
	NDMSName     string // Keenetic interface name, e.g. "Wireguard3"
	Interface    string // "nwg1"
	Status       string // "alive" / "dead" / "ok" / "fail"
	HandshakeAge int    // seconds, 0 if unknown
}

type RecoveryArgs struct {
	Nickname    string
	CheckName   string
	HardSince   time.Time
	RecoveredAt time.Time
	// Check carries the LAST KNOWN event payload (status==ok recovery event).
	// Optional — empty Details degrades the recovery message to the bare
	// one-liner. For tunnel_* checks this lets us name the tunnel and echo
	// how many DNS/Static rules just came back online.
	Check wire.Check
}

// FormatHard renders a HARD alert as three sections — «что не работает /
// что я думаю / что делать». Returns plain text (no MarkdownV2 — too many
// escaping landmines in dynamic strings like endpoint hostnames).
func FormatHard(a HardArgs) string {
	mobileBadge := ""
	if a.IsMobile {
		mobileBadge = "📱"
	}
	details := withTraffic(a.Check.Details, a.Traffic)
	tone := toneFor(a.CheckName, details, a.Neighbors)
	headline := categoryHeadline(a.CheckName, details, a.Neighbors)

	sections := []CardSection{{
		Title: tone.ProblemTitle,
		Lines: linesFromWriter(func(b *strings.Builder) {
			writeWhatBroke(b, a.CheckName, details, a.Neighbors)
		}),
	}}
	if impact := impactFor(a.CheckName, details, a.Neighbors); impact != "" {
		sections = append(sections, CardSection{Title: tone.ImpactTitle, Lines: []string{impact}})
	}

	if h := diagnose(a.CheckName, details, a.Neighbors); h != "" {
		sections = append(sections, CardSection{Title: "Что я думаю", Lines: []string{h}})
	}

	if adv := suggestAction(a.CheckName, details, a.Neighbors); adv != "" {
		sections = append(sections, CardSection{Title: notify.AdviceTitle, Lines: []string{adv}})
	}
	if a.AutoRepair {
		sections = append(sections, CardSection{Lines: []string{AutoRepairLine}})
	}

	meta := []string{
		KV("проверка", checkHumanName(a.CheckName)),
	}
	// «Без ответа» -- неправда для запасных, не снявшихся рядом со своим: свой
	// DNS-сервер при этом может и отвечать.
	// У bypass_leak ответ был -- адрес не тот; порог бэкенд отсчитал сам.
	if a.ConsecFails > 0 && checkCategory(a.CheckName) != "bypass_leak" &&
		!(checkCategory(a.CheckName) == "resolver_guard" && resolverGuardForeignLeftover(a.Check.Details)) {
		meta = append(meta, fmt.Sprintf("проверок подряд без ответа: %d", a.ConsecFails))
	}
	if !a.HardSince.IsZero() {
		meta = append(meta, "с "+a.HardSince.In(mscLoc()).Format("02.01 15:04 МСК"))
	}
	label := fmt.Sprintf("[%s]", a.Nickname)
	if mobileBadge != "" {
		label = mobileBadge + " " + label
	}
	return Card{
		Badge:    tone.Badge,
		Label:    label,
		Summary:  headline,
		Meta:     meta,
		Sections: sections,
	}.Render(telegramCardOpts)
}

// FormatRecovery renders a recovery message in the same human tone as
// FormatHard — short, no AI-style sections. For tunnel_* checks the
// previously-known Details (tunnel name, linked routes count) are echoed
// so the operator sees what specifically came back, not just "что-то".
func FormatRecovery(a RecoveryArgs) string {
	d := a.RecoveredAt.Sub(a.HardSince).Round(time.Minute)
	headline := recoveryHeadline(a.CheckName, a.Check.Details)
	downtime := fmt.Sprintf("Простой: %s", durFmt(d))
	var lines []string
	if checkCategory(a.CheckName) == "resolver_guard" {
		// Простоя могло и не быть: на запасных сайты открывались, а владельцу
		// так и сказали. И свой DNS-сервер мог отвечать всё это время -- когда
		// не снялись запасные (foreign_leftover); причину здесь не знаем.
		downtime = fmt.Sprintf("Неполадка длилась: %s", durFmt(d))
		if note := resolverGuardRecoveryNote(a.Check.Details); len(note) > 0 {
			// Сторож перестал следить или ещё не прочитал роутер: кончилась ли
			// неполадка, бот не знает -- знает только, сколько о ней сообщали.
			lines = note
			downtime = fmt.Sprintf("Сторож DNS сообщал о неполадке: %s", durFmt(d))
		}
	}
	lines = append(lines, downtime)
	if strings.HasPrefix(a.CheckName, "tunnel_") {
		lines = append(lines, linesFromWriter(func(b *strings.Builder) {
			writeTunnelRecoveryFooter(b, a.Check.Details)
		})...)
	}
	meta := []string{KV("проверка", checkHumanName(a.CheckName))}
	if !a.RecoveredAt.IsZero() {
		meta = append(meta, KV("когда", a.RecoveredAt.In(mscLoc()).Format("02.01 15:04 МСК")))
	}
	badge := "🟢"
	if checkCategory(a.CheckName) == "resolver_guard" && len(resolverGuardRecoveryNote(a.Check.Details)) > 0 {
		// Кончилась ли неполадка, бот не знает -- зелёный обещал бы это.
		badge = "🟡"
	}
	return Card{
		Badge:    badge,
		Label:    fmt.Sprintf("[%s]", a.Nickname),
		Summary:  headline,
		Meta:     meta,
		Sections: []CardSection{{Title: "Итог", Lines: lines}},
	}.Render(telegramCardOpts)
}

// writeTunnelRecoveryFooter appends a one-line summary of what rides this
// tunnel — same Details keys as the HARD-side blast-radius line. Silent
// when both counts are zero (or the agent didn't report them).
func writeTunnelRecoveryFooter(b *strings.Builder, d map[string]any) {
	rDNS, _ := intOrZero(d, "routes_dns")
	rStatic, _ := intOrZero(d, "routes_static")
	if rDNS == 0 && rStatic == 0 {
		return
	}
	var parts []string
	if rDNS > 0 {
		parts = append(parts, fmt.Sprintf("%d по именам сайтов", rDNS))
	}
	if rStatic > 0 {
		parts = append(parts, fmt.Sprintf("%d по адресам", rStatic))
	}
	fmt.Fprintf(b, "\nСнова работают правила: %s", strings.Join(parts, ", "))
}

// Слова о молчащем роутере. Первая тревога (FormatRouterOffline), напоминание
// и восстановление по agent_heartbeat говорят об одном событии и обязаны
// говорить одинаково: раньше напоминание приходило как «Проверка
// agent_heartbeat падает».
const (
	routerOfflineHeadline  = "Роутер не на связи"
	routerOfflineRecovered = "Роутер снова на связи"
	routerOfflineAdvice    = "Проверьте, включён ли роутер и горят ли на нём лампочки. Если включён — проверьте, есть ли интернет у провайдера. Когда роутер вернётся, бот напишет сам."
)

// FormatRouterOffline renders a router-offline message (heartbeat watcher).
// Includes a short hint at what to check first.
func FormatRouterOffline(nickname string, since time.Duration) string {
	return Card{
		Badge:   "🔴",
		Label:   fmt.Sprintf("[%s]", nickname),
		Summary: routerOfflineHeadline,
		Meta:    []string{KV("молчит", durFmt(since.Round(time.Minute)))},
		Sections: []CardSection{
			{Title: "Что не работает", Lines: []string{"Роутер молчит " + durFmt(since.Round(time.Minute)) + " — за это время он не прислал ни одного отчёта."}},
			{Title: "Что я думаю", Lines: []string{"Либо роутер выключен или перезагружается, либо у него пропал интернет."}},
			{Title: "Что делать", Lines: []string{routerOfflineAdvice}},
		},
	}.Render(telegramCardOpts)
}

// RealertArgs feeds FormatRealert. Check carries the LAST KNOWN payload from
// the agent so the reminder shows the same context as the original alert.
type RealertArgs struct {
	Nickname     string
	CheckName    string
	HardSince    time.Time
	RealertCount int
	IsMobile     bool
	Check        wire.Check
	Neighbors    []NeighborSummary
	RealertEvery time.Duration
	// Traffic -- как в HardArgs: напоминание говорит про трафик то же, что тревога.
	Traffic *TrafficFacts
}

// FormatRealert renders a STILL-DOWN reminder. Skips the "что я думаю" /
// "что делать" sections — the operator already saw them in the original
// HARD alert. Just rolls forward the time + repeats the broken-stuff list.
func FormatRealert(args RealertArgs) string {
	mobileBadge := ""
	if args.IsMobile {
		mobileBadge = "📱"
	}
	details := withTraffic(args.Check.Details, args.Traffic)
	tone := toneFor(args.CheckName, details, args.Neighbors)
	headline := categoryHeadline(args.CheckName, details, args.Neighbors)

	var sections []CardSection
	if args.Check.Name != "" {
		sections = append(sections, CardSection{
			Title: tone.ProblemTitle,
			Lines: linesFromWriter(func(b *strings.Builder) {
				writeWhatBroke(b, args.CheckName, details, args.Neighbors)
			}),
		})
		if impact := impactFor(args.CheckName, details, args.Neighbors); impact != "" {
			sections = append(sections, CardSection{Title: tone.ImpactTitle, Lines: []string{impact}})
		}
		if adv := suggestAction(args.CheckName, details, args.Neighbors); adv != "" {
			sections = append(sections, CardSection{Title: "Что делать", Lines: []string{adv}})
		}
	}

	age := time.Since(args.HardSince).Round(time.Minute)
	cadence := args.RealertEvery
	if cadence <= 0 {
		cadence = 6 * time.Hour
	}
	label := fmt.Sprintf("[%s]", args.Nickname)
	if mobileBadge != "" {
		label = mobileBadge + " " + label
	}
	return Card{
		Badge:   "🔁" + tone.Badge,
		Label:   label,
		Summary: tone.RealertPrefix + headline,
		Meta: []string{
			KV("проверка", checkHumanName(args.CheckName)),
			"с " + args.HardSince.In(mscLoc()).Format("02.01 15:04 МСК"),
			durFmt(age) + " назад",
			"напомню снова через " + durFmt(cadence),
			fmt.Sprintf("#%d", args.RealertCount),
		},
		Sections: sections,
	}.Render(telegramCardOpts)
}

const telegramTextLimit = 4096

var telegramCardOpts = CardOpts{MaxRunes: telegramTextLimit}

type alertTone struct {
	Badge         string
	ProblemTitle  string
	ImpactTitle   string
	RealertPrefix string
}

func toneFor(checkName string, d map[string]any, ns []NeighborSummary) alertTone {
	badge := categorySeverity(checkName, d, ns)
	if badge == "🟡" {
		return alertTone{
			Badge:         badge,
			ProblemTitle:  "На что обратить внимание",
			ImpactTitle:   "Что может пострадать",
			RealertPrefix: "Всё ещё требует внимания: ",
		}
	}
	return alertTone{
		Badge:         badge,
		ProblemTitle:  "Что не работает",
		ImpactTitle:   "Что это ломает",
		RealertPrefix: "Всё ещё: ",
	}
}

func linesFromWriter(write func(*strings.Builder)) []string {
	var b strings.Builder
	write(&b)
	var out []string
	for _, line := range strings.Split(b.String(), "\n") {
		line = strings.TrimSpace(line)
		line = strings.TrimPrefix(line, "• ")
		line = strings.TrimPrefix(line, "- ")
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

// categorySeverity returns 🔴 / 🟡 based on how broken things actually are.
// FSM already decided this is HARD; severity is a visual hint about scale,
// not a gate on alerting.
func categorySeverity(checkName string, d map[string]any, ns []NeighborSummary) string {
	switch checkCategory(checkName) {
	case "tunnel":
		if tunnelProbeOnly(d) {
			return "🟡"
		}
		// Жёлтая -- только когда трафик и правда идёт мимо упавшего. Живой сосед
		// сам по себе ничего не доказывает: пока движок не увёл, трафик ведётся в
		// мёртвое первое звено.
		if strOrEmpty(d, trafficViaKey) != "" {
			return "🟡"
		}
		return "🔴"
	case "dns":
		total, _ := intOrZero(d, "endpoints")
		failed, _ := intOrZero(d, "failed_count")
		if allReachableDNSSuspect(d) {
			return "🔴"
		}
		if total > 0 && failed > 0 && failed < total {
			return "🟡" // часть серверов жива — деградация, не полный отказ
		}
		if total > 0 && failed == total && len(ns) > 0 && neighborsAlive(ns) {
			return "🟡"
		}
	case "hydraroute":
		awgmRouteOn, _ := boolOrFalse(d, "awgm_route_enabled")
		awgmRouteActive, _ := boolOrFalse(d, "awgm_route_active")
		sbOn, _ := boolOrFalse(d, "singbox_router_enabled")
		sbActive, _ := boolOrFalse(d, "singbox_router_active")
		if awgmRouteOn || awgmRouteActive || sbOn || sbActive {
			return "🟡"
		}
		installed, _ := boolOrFalse(d, "installed")
		running, _ := boolOrFalse(d, "running")
		if installed && !running {
			return "🟡"
		}
	case "entware_space":
		freePct, hasPct := intOrZero(d, "free_pct")
		freeKB, hasKB := intOrZero(d, "free_kb")
		if (hasPct && freePct <= 5) || (hasKB && freeKB < 4096) {
			return "🔴"
		}
		return "🟡"
	case "external_reach":
		total, _ := intOrZero(d, "targets_total")
		failed := mapsSlice(d, "targets_failed")
		if total >= 3 && len(failed)*2 < total {
			return "🟡"
		}
	case "bypass_leak":
		// Сервисы через обход открываются (или их не проверяли) -- «обратить
		// внимание»: может, VPN-сервер просто выходит в интернет через того же
		// провайдера. Красный -- только когда сервисы и правда не открываются.
		if strOrEmpty(d, "external_reach") != "fail" {
			return "🟡"
		}
	case "resolver_guard":
		// Запасные DNS-серверы работают -- сайты открываются, это «обратить
		// внимание», а не пожар. Запасных нет -- тревога. Запасные не снялись
		// рядом со своим -- сайты тоже открываются.
		if resolverGuardOnFallback(d) || resolverGuardForeignLeftover(d) {
			return "🟡"
		}
	}
	return "🔴"
}

// hydraRouteExplained -- первое упоминание HydraRoute в тексте для владельца.
// Само имя ему ничего не говорит; дальше по тексту -- просто «HydraRoute».
const hydraRouteExplained = "HydraRoute (движок умной раздельной маршрутизации)"

// categoryHeadline returns the human-readable problem statement for the
// header — e.g. "Часть сайтов может не открываться по имени" /
// "VPN-туннель «Франкфурт» не отвечает". Replaces the old
// "<check name> — DOWN" pattern.
func categoryHeadline(checkName string, d map[string]any, ns []NeighborSummary) string {
	switch checkCategory(checkName) {
	case "tunnel":
		name := quotedTunnelName(d)
		if tunnelProbeOnly(d) {
			return fmt.Sprintf("Не прошла контрольная проверка VPN-туннеля %s", name)
		}
		// Упал запасной: обход работает, и тревожный тон гнал бы человека чинить
		// то, что у него работает. Приложение в этот момент говорит то же самое
		// (reserve_only_alert). Про упавшее несущее звено «обход идёт» не
		// говорим: живой сосед ещё не значит, что трафик на нём.
		if via := strOrEmpty(d, trafficViaKey); via != "" {
			return fmt.Sprintf("Запасной VPN-туннель %s не работает, трафик идёт через «%s»", name, via)
		}
		if tunnelFailureUnconfirmed(d) {
			return fmt.Sprintf("VPN-туннель %s: проверка не прошла", name)
		}
		return fmt.Sprintf("VPN-туннель %s не отвечает", name)
	case "dns":
		total, _ := intOrZero(d, "endpoints")
		failed, _ := intOrZero(d, "failed_count")
		if total > 0 && failed > 0 && failed < total {
			return "Часть сайтов может не открываться по имени"
		}
		if total > 0 && failed == total && len(ns) > 0 && neighborsAlive(ns) {
			return "Роутер стал хуже находить сайты по имени"
		}
		return "Роутер не находит сайты по имени"
	case "hydraroute":
		awgmRouteOn, _ := boolOrFalse(d, "awgm_route_enabled")
		awgmRouteActive, _ := boolOrFalse(d, "awgm_route_active")
		sbOn, _ := boolOrFalse(d, "singbox_router_enabled")
		sbActive, _ := boolOrFalse(d, "singbox_router_active")
		switch {
		case awgmRouteOn || awgmRouteActive:
			return "Система маршрутизации AWGM Route даёт сбой"
		case sbOn || sbActive:
			return "Маршрутизация sing-box на роутере даёт сбой"
		}
		installed, _ := boolOrFalse(d, "installed")
		running, _ := boolOrFalse(d, "running")
		switch {
		case !installed:
			return hydraRouteExplained + " не установлен"
		case !running:
			return hydraRouteExplained + " остановлен"
		}
		return hydraRouteExplained + " даёт сбой"
	case "entware_space":
		return "Заканчивается место на накопителе роутера"
	case "awg_manager":
		return "Панель управления роутера не отвечает"
	case "awgmgr_api":
		return "Бот не видит список VPN-туннелей роутера"
	case "external_reach":
		total, _ := intOrZero(d, "targets_total")
		failed := mapsSlice(d, "targets_failed")
		if total > 0 && len(failed) > 0 && len(failed) < total {
			return "Часть внешних сервисов недоступна"
		}
		return "Сервисы не открываются через обход"
	case "resolver_guard":
		return resolverGuardHeadline(d)
	case "dns_ru":
		return dnsRuHeadline
	case "bypass_leak":
		return fmt.Sprintf(bypassLeakHeadline, quotedTunnelName(d))
	case "awgm_unstick":
		return unstickHeadline(d)
	}
	if checkName == "agent_heartbeat" {
		return routerOfflineHeadline
	}
	return "Проверка " + checkName + " падает"
}

func recoveryHeadline(checkName string, d map[string]any) string {
	switch checkCategory(checkName) {
	case "tunnel":
		if d != nil {
			if tname, _ := d["tunnel_name"].(string); strings.TrimSpace(tname) != "" {
				return "VPN-туннель «" + strings.TrimSpace(tname) + "» снова работает"
			}
		}
		return "VPN-туннель снова работает"
	case "dns":
		return "Роутер снова находит сайты по имени"
	case "hydraroute":
		awgmRouteOn, _ := boolOrFalse(d, "awgm_route_enabled")
		awgmRouteActive, _ := boolOrFalse(d, "awgm_route_active")
		sbOn, _ := boolOrFalse(d, "singbox_router_enabled")
		sbActive, _ := boolOrFalse(d, "singbox_router_active")
		switch {
		case awgmRouteOn || awgmRouteActive:
			return "Система маршрутизации AWGM Route снова работает"
		case sbOn || sbActive:
			return "Маршрутизация sing-box на роутере снова работает"
		}
		return hydraRouteExplained + " снова работает"
	case "awg_manager":
		return "Панель управления роутера снова отвечает"
	case "awgmgr_api":
		return "Бот снова видит список VPN-туннелей"
	case "external_reach":
		return "Внешние сервисы снова доступны"
	case "entware_space":
		return "Свободное место на накопителе роутера снова в норме"
	case "awgm_unstick":
		return "Зависшие VPN-туннели снова в порядке"
	case "resolver_guard":
		// При восстановлении у диспетчера есть только свежий ok-отчёт, причина
		// поломки ему неизвестна. Роутер мог уходить на запасные (fallback),
		// оставаться на молчащем своём (no_live_fallback) или держать запасные
		// рядом со своим (foreign_leftover) -- верно во всех трёх случаях
		// только «снова через свой». Но ok бывает и без своего сервера: сторож
		// перестал следить (idle) или ещё не прочитал роутер (ready:false) --
		// тогда и заголовок другой.
		switch {
		case resolverGuardWatchdogOff(d):
			return resolverGuardOffHeadline
		case resolverGuardIdle(d):
			return resolverGuardIdleHeadline
		case resolverGuardUnread(d):
			return resolverGuardUnreadHeadline
		}
		return resolverGuardRecoveredHeadline
	case "dns_ru":
		if strOrEmpty(d, "reason") == DNSRuGoneReason {
			return dnsRuGoneHeadline
		}
		return dnsRuRecoveredHeadline
	case "bypass_leak":
		return fmt.Sprintf(bypassLeakRecoveredHeadline, quotedTunnelName(d))
	}
	if checkName == "agent_heartbeat" {
		return routerOfflineRecovered
	}
	return "Проверка " + checkName + " снова в норме"
}

// writeWhatBroke writes the "что не работает" body for a check category.
// Translates raw Go errors into human labels (timeout/refused/no-route/etc.)
// and drops internal IPs/socket pairs that operators flagged as noise.
func writeWhatBroke(b *strings.Builder, checkName string, d map[string]any, ns []NeighborSummary) {
	// Молчащий роутер подробностей не присылает по определению: общая
	// строка «агент не прислал подробностей» тут неправда, он не прислал
	// ничего.
	if checkName == "agent_heartbeat" {
		b.WriteString("  Роутер перестал присылать отчёты — что с ним сейчас, бот не знает.\n")
		return
	}
	switch checkCategory(checkName) {
	case "tunnel":
		writeTunnelWhatBroke(b, d)
	case "dns":
		writeDNSWhatBroke(b, d, ns)
	case "hydraroute":
		writeHydraRouteWhatBroke(b, d)
	case "awg_manager":
		writeAwgManagerWhatBroke(b, d)
	case "awgmgr_api":
		writeAwgmgrAPIWhatBroke(b, d)
	case "external_reach":
		writeExternalReachWhatBroke(b, d)
	case "resolver_guard":
		writeResolverGuardWhatBroke(b, d)
	case "dns_ru":
		writeDNSRuWhatBroke(b, d)
	case "bypass_leak":
		b.WriteString(bypassLeakWhatBroke + "\n")
	case "awgm_unstick":
		writeUnstickWhatBroke(b, d)
	case "entware_space":
		writeEntwareSpaceWhatBroke(b, d)
	default:
		writeGenericWhatBroke(b, d)
	}
}

func writeTunnelWhatBroke(b *strings.Builder, d map[string]any) {
	if ep := strOrEmpty(d, "endpoint"); ep != "" {
		if isp := strOrEmpty(d, "isp_interface"); isp != "" {
			fmt.Fprintf(b, "  Сервер VPN-туннеля: %s (выход провайдера: %s)\n", ep, isp)
		} else {
			fmt.Fprintf(b, "  Сервер VPN-туннеля: %s\n", ep)
		}
	}
	if !isProxyTunnelType(strOrEmpty(d, "tunnel_type")) {
		if age, ok := intOrZero(d, "handshake_age_sec"); ok {
			fmt.Fprintf(b, "  Последний обмен ключами: %s назад\n", humanAgeSec(age))
		} else {
			b.WriteString("  Данные о последнем обмене ключами отсутствуют\n")
		}
	}
	if pc := strOrEmpty(d, "ping_check_status"); pc != "" {
		fc, _ := intOrZero(d, "ping_check_fail_count")
		ft, _ := intOrZero(d, "ping_check_fail_threshold")
		var extras []string
		if rc, _ := intOrZero(d, "ping_check_restart_count"); rc > 0 {
			extras = append(extras, fmt.Sprintf("автоперезапусков: %d", rc))
		}
		if lat, ok := intOrZero(d, "ping_check_last_latency_ms"); ok && lat > 0 {
			extras = append(extras, fmt.Sprintf("последний ответ за %d мс", lat))
		}
		// Выключенная проверка ничего не пробовала: «0 из 0» -- счётчик, а не
		// ответ. Попытки называются, только когда есть порог, до которого
		// проверка их считает.
		if pc == "disabled" || ft == 0 {
			fmt.Fprintf(b, "  Проверка связи: %s", humanPingStatus(pc))
		} else {
			fmt.Fprintf(b, "  Проверка связи: %s — неудачных попыток %d из %d", humanPingStatus(pc), fc, ft)
		}
		if len(extras) > 0 {
			fmt.Fprintf(b, " (%s)", strings.Join(extras, " · "))
		}
		b.WriteString("\n")
	}
	// v0.47: агент пометил, с какой пробы awg-manager считает VPN-туннель
	// упавшим. Источник назван, чтобы владелец не путал с нашим замером.
	if since := strOrEmpty(d, "awgm_down_since"); since != "" {
		if t, err := time.Parse(time.RFC3339, since); err == nil {
			fmt.Fprintf(b, "  По awg-manager связь пропадает с %s\n", t.In(mscLoc()).Format("02.01 15:04 МСК"))
		}
	}
	if conflict, ok := boolOrFalse(d, "address_conflict"); ok && conflict {
		b.WriteString("  ⚠ конфликт адресов на интерфейсе\n")
	}
	writeTunnelLinkedRoutes(b, d)
	be := strOrEmpty(d, "backend")
	awgVer := strOrEmpty(d, "awg_version")
	mtu, _ := intOrZero(d, "mtu")
	if be != "" || awgVer != "" || mtu > 0 {
		var parts []string
		if be != "" {
			parts = append(parts, be)
		}
		if awgVer != "" {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(awgVer)), "awg") {
				parts = append(parts, awgVer)
			} else {
				parts = append(parts, "AWG "+awgVer)
			}
		}
		if mtu > 0 {
			parts = append(parts, fmt.Sprintf("MTU %d", mtu))
		}
		fmt.Fprintf(b, "  Параметры: %s\n", strings.Join(parts, " · "))
	}
}

// writeTunnelLinkedRoutes renders the "Связано правил:" line when the agent
// reported how many DNS / Static rules ride this tunnel. Silent when both
// counts are zero or the agent is pre-rc6 (no fields). Helps the operator
// see the blast radius — especially when a default-route tunnel with many
// fall-through HR-Neo rules dies and DNS resolution stalls for everything.
func writeTunnelLinkedRoutes(b *strings.Builder, d map[string]any) {
	rDNS, _ := intOrZero(d, "routes_dns")
	rHR, _ := intOrZero(d, "routes_dns_hr")
	rStatic, _ := intOrZero(d, "routes_static")
	if rDNS == 0 && rStatic == 0 {
		return
	}
	var parts []string
	if rDNS > 0 {
		parts = append(parts, fmt.Sprintf("%d по именам сайтов", rDNS))
	}
	if rStatic > 0 {
		parts = append(parts, fmt.Sprintf("%d по адресам", rStatic))
	}
	_ = rHR // разбивка по механизму -- инженерная деталь, она живёт в приложении
	fmt.Fprintf(b, "  Через этот VPN-туннель идут правила: %s\n", strings.Join(parts, ", "))
}

func allReachableDNSSuspect(d map[string]any) bool {
	total, _ := intOrZero(d, "endpoints")
	failed, _ := intOrZero(d, "failed_count")
	skipped, _ := intOrZero(d, "skipped_count")
	probed, _ := intOrZero(d, "rkn_probed")
	suspect, _ := intOrZero(d, "rkn_suspect")
	return probed > 0 && suspect == probed && probed >= total-failed-skipped
}

func isHRDNSNotRunning(d map[string]any) bool {
	if strOrEmpty(d, "reason") == "hrdns_not_running" {
		return true
	}
	if strOrEmpty(d, "engine") == "hrdns" {
		if running, ok := boolOrFalse(d, "hrdns_running"); ok && !running {
			return true
		}
	}
	return false
}

func writeDNSWhatBroke(b *strings.Builder, d map[string]any, ns []NeighborSummary) {
	if isHRDNSNotRunning(d) {
		b.WriteString("  HydraRoute DNS (hrdns) не запущен при активном opkg dns-override\n")
		return
	}
	total, _ := intOrZero(d, "endpoints")
	failed, _ := intOrZero(d, "failed_count")
	rknSus, _ := intOrZero(d, "rkn_suspect")
	rknProbed, _ := intOrZero(d, "rkn_probed")
	allSuspect := allReachableDNSSuspect(d)

	if total > 0 {
		switch {
		case failed == 0 && allSuspect:
			fmt.Fprintf(b, "  Серверы отвечают (%d), но похоже трафик подменяется\n", rknProbed)
		case failed == 0:
			fmt.Fprintf(b, "  Серверы отвечают, но результат проверки всё равно плохой (всего %d)\n", total)
		case failed == total:
			fmt.Fprintf(b, "  Не отвечает ни один из %s\n", pluralServers(total))
		default:
			fmt.Fprintf(b, "  Не отвечают %d из %s\n", failed, pluralServers(total))
		}
	}
	if failed > 0 {
		for _, ep := range mapsSlice(d, "endpoints_detail") {
			reachable, _ := ep["reachable"].(bool)
			skipped, _ := ep["skipped"].(bool)
			if reachable || skipped {
				continue
			}
			tp, _ := ep["type"].(string)
			tg, _ := ep["target"].(string)
			ndms, _ := ep["ndms_name"].(string)
			errStr, _ := ep["err"].(string)
			label := tg
			if tp != "" {
				label = tp + " " + label
			}
			if ndms != "" {
				label += " через " + humanTunnelLabelByNDMS(ndms, ns)
			}
			fmt.Fprintf(b, "    • %s — %s\n", label, humaniseNetErr(errStr))
		}
	}
	if rknProbed > 0 {
		switch {
		case rknSus == 0:
			fmt.Fprintf(b, "  RKN-блокировок не видно (проверено %d)\n", rknProbed)
		case allSuspect:
			b.WriteString("  RKN-блокировка вероятна на всех ответивших серверах\n")
		case rknSus == rknProbed:
			fmt.Fprintf(b, "  Есть признаки подмены. Подозрительных серверов — %d, по остальным доступным данных пока мало\n", rknSus)
		default:
			fmt.Fprintf(b, "  RKN-блокировка похоже на %d из %d\n", rknSus, rknProbed)
		}
	}
}

func isProxyTunnelType(tt string) bool {
	switch strings.ToLower(strings.TrimSpace(tt)) {
	case "singbox", "sing-box", "awgm-box", "vless", "vmess", "trojan", "hysteria", "hysteria2", "tuic", "shadowsocks", "ss", "xray", "desync":
		return true
	default:
		return false
	}
}

func writeEntwareSpaceWhatBroke(b *strings.Builder, d map[string]any) {
	freeKB, hasFree := intOrZero(d, "free_kb")
	totalKB, hasTotal := intOrZero(d, "total_kb")
	pct, hasPct := intOrZero(d, "free_pct")
	if hasFree && hasTotal && totalKB > 0 {
		if hasPct {
			fmt.Fprintf(b, "  На накопителе Entware свободно %.1f МБ из %.1f МБ (%d%%)\n", float64(freeKB)/1024.0, float64(totalKB)/1024.0, pct)
			return
		}
		fmt.Fprintf(b, "  На накопителе Entware свободно %.1f МБ из %.1f МБ\n", float64(freeKB)/1024.0, float64(totalKB)/1024.0)
		return
	}
	if hasPct {
		fmt.Fprintf(b, "  На накопителе Entware осталось около %d%% свободного места\n", pct)
		return
	}
	b.WriteString("  На накопителе Entware осталось мало свободного места\n")
}

func writeHydraRouteWhatBroke(b *strings.Builder, d map[string]any) {
	awgmRouteOn, _ := boolOrFalse(d, "awgm_route_enabled")
	awgmRouteActive, _ := boolOrFalse(d, "awgm_route_active")
	sbOn, _ := boolOrFalse(d, "singbox_router_enabled")
	sbActive, _ := boolOrFalse(d, "singbox_router_active")
	if awgmRouteOn || awgmRouteActive {
		b.WriteString("  Маршрутизация работает через AWGM Route, но проверка сообщила о сбое\n")
		return
	}
	if sbOn || sbActive {
		b.WriteString("  Маршрутизация работает через sing-box, но проверка сообщила о сбое\n")
		return
	}
	installed, _ := boolOrFalse(d, "installed")
	running, _ := boolOrFalse(d, "running")
	switch {
	case installed && running:
		b.WriteString("  HydraRoute установлен и запущен, но проверка всё равно видит сбой\n")
	case installed:
		b.WriteString("  HydraRoute установлен, но сервис остановлен\n")
	default:
		b.WriteString("  HydraRoute не установлен\n")
	}
}

func writeAwgManagerWhatBroke(b *strings.Builder, d map[string]any) {
	v := strOrEmpty(d, "version")
	fw := strOrEmpty(d, "firmware")
	be := strOrEmpty(d, "active_backend")
	if v != "" || fw != "" || be != "" {
		var parts []string
		if v != "" {
			parts = append(parts, "v"+v)
		}
		if fw != "" {
			parts = append(parts, "fw "+fw)
		}
		if be != "" {
			parts = append(parts, "backend "+be)
		}
		fmt.Fprintf(b, "  awg-manager · %s\n", strings.Join(parts, " · "))
	}
	// Сырая ошибка (адрес, текст клиента) -- в журнал (Dispatcher.DeliverHard):
	// владельцу она ни о чём не говорит.
	if strOrEmpty(d, "error") != "" {
		b.WriteString("  Панель роутера не ответила на запрос бота\n")
	}
}

func writeAwgmgrAPIWhatBroke(b *strings.Builder, d map[string]any) {
	if strOrEmpty(d, "error") != "" {
		b.WriteString("  Панель роутера не отдала список VPN-туннелей\n")
	}
	if cnt, ok := intOrZero(d, "tunnel_count"); ok && cnt > 0 {
		fmt.Fprintf(b, "  VPN-туннелей видно: %d\n", cnt)
	}
}

func writeExternalReachWhatBroke(b *strings.Builder, d map[string]any) {
	failed := mapsSlice(d, "targets_failed")
	okList := strSlice(d, "targets_ok")
	degraded := mapsSlice(d, "targets_degraded")
	total, _ := intOrZero(d, "targets_total")
	if total > 0 {
		fmt.Fprintf(b, "  Не отвечают %d из %d целей\n", len(failed), total)
	}
	for _, t := range failed {
		name, _ := t["name"].(string)
		errStr, _ := t["err"].(string)
		fmt.Fprintf(b, "    • %s — %s\n", name, humaniseNetErr(errStr))
	}
	if len(okList) > 0 {
		fmt.Fprintf(b, "  Работают: %s\n", strings.Join(okList, ", "))
	}
	// Reachable-but-refused targets: the network path works, the service just
	// answered 4xx (typically bot-detection 403/429). Surface them with the code
	// so the operator isn't misled into thinking the tunnel is the problem.
	if len(degraded) > 0 {
		var parts []string
		for _, t := range degraded {
			name, _ := t["name"].(string)
			status, _ := intOrZero(t, "status")
			parts = append(parts, fmt.Sprintf("%s (%d)", name, status))
		}
		fmt.Fprintf(b, "  Доступны, но вернули отказ: %s — это не сбой связи, сервис отверг бота\n", strings.Join(parts, ", "))
	}
	if iface, _ := d["via_interface"].(string); iface != "" {
		fmt.Fprintf(b, "  Через интерфейс: %s\n", iface)
	}
}

// Сторож своего DNS-сервера (проверка resolver_guard, спека dns-watchdog).
// Агент присылает fail в трёх случаях: роутер уже переведён на живой
// запасной (reason=fallback, mode=fallback); живых запасных нет и настройки
// роутера не тронуты (reason=no_live_fallback); роутер вернулся на свой, а
// запасные рядом с ним не снялись и перехватывают часть запросов
// (reason=foreign_leftover, mode=primary). Заголовки -- из спеки и решений
// v0.30 дословно: без «DoH», «апстрима» и «резолвинга».
const (
	resolverGuardFallbackHeadline        = "Свой DNS-сервер не отвечает — роутер временно перешёл на запасные, сайты открываются"
	resolverGuardNoFallbackHeadline      = "Свой DNS-сервер не отвечает, а запасные недоступны — сайты по имени могут не открываться"
	resolverGuardForeignLeftoverHeadline = "Запасные DNS-серверы не снялись — сайты открываются, но часть запросов идёт мимо фильтров"
	resolverGuardRecoveredHeadline       = "Роутер снова работает через свой DNS-сервер"
	resolverGuardIdleHeadline            = "Сторож DNS больше не следит: своего DNS-сервера нет в настройках роутера"
	resolverGuardUnreadHeadline          = "Сторож DNS пока не прочитал настройки роутера"
	resolverGuardIdleWatchAgain          = "Сторож DNS ничего не возвращает в настройки сам и снова начнёт следить, когда свой DNS-сервер там появится."
	resolverGuardOffHeadline             = "Сторож DNS больше не работает"
)

func resolverGuardNoFallback(d map[string]any) bool {
	return strOrEmpty(d, "reason") == "no_live_fallback"
}

// resolverGuardForeignLeftover -- роутер на своём DNS-сервере, но запасные
// остались рядом: сайты открываются, фильтры своего обходятся. Отвечает ли сам
// свой сервер, отсюда не видно: в окне удержания запасные нарочно не снимают,
// пока он молчит.
func resolverGuardForeignLeftover(d map[string]any) bool {
	return strOrEmpty(d, "reason") == "foreign_leftover"
}

// resolverGuardIdle -- ok-отчёт сторожа, который перестал следить: своего
// DNS-сервера нет в настройках роутера (details.idle, спека dns-watchdog).
func resolverGuardIdle(d map[string]any) bool {
	idle, _ := boolOrFalse(d, "idle")
	return idle
}

// resolverGuardUnread -- ok-отчёт сторожа, который после запуска агента ещё
// не прочитал настройки роутера (details.ready=false): что там, неизвестно.
func resolverGuardUnread(d map[string]any) bool {
	ready, ok := d["ready"].(bool)
	return ok && !ready
}

// resolverGuardWatchdogOff -- восстановление, которое бэкенд собрал сам: HARD
// был открыт, а свежий отчёт пришёл без проверки сторожа (выключен правкой
// файла, сломан конфиг, агент откатили). Что с DNS роутера, никто не знает.
func resolverGuardWatchdogOff(d map[string]any) bool {
	return strOrEmpty(d, "reason") == "watchdog_off"
}

// resolverGuardRecoveryNote -- что сказать в итоге восстановления, когда ok
// не значит «снова через свой». Пусто -- обычное восстановление.
func resolverGuardRecoveryNote(d map[string]any) []string {
	switch {
	case resolverGuardWatchdogOff(d):
		return []string{"Роутер мог остаться на запасных DNS-серверах до перезагрузки. Проверьте настройки DNS роутера или перезагрузите его."}
	case resolverGuardIdle(d):
		var out []string
		switch strOrEmpty(d, "idle_reason") {
		case "own_line_removed_by_hand":
			out = append(out, "Свой DNS-сервер убрали из настроек роутера вручную. "+resolverGuardIdleWatchAgain)
		case "record_dropped_manual_cleanup":
			// Свою строку тут мог убрать и сам сторож при переходе на запасные --
			// «свой убрали вручную» было бы неправдой. Вручную точно правили
			// настройки DNS: ни своего, ни поставленных сторожем там нет.
			out = append(out, "Настройки DNS на роутере поменяли вручную. "+resolverGuardIdleWatchAgain)
		default:
			out = append(out, resolverGuardIdleWatchAgain)
		}
		if hasNonEmptyList(d, "leftover") {
			out = append(out, "В настройках остались запасные DNS-серверы, которые сторож ставил на время: пока своего DNS-сервера там нет, он их не убирает.")
		}
		return out
	case resolverGuardUnread(d):
		return []string{"После перезапуска агента сторож DNS ещё не прочитал настройки роутера и о неполадке не сообщает. Работает ли роутер через свой DNS-сервер, бот сейчас не знает."}
	}
	return nil
}

// resolverGuardOnFallback -- роутер уже работает через запасной. Без reason,
// но с mode=fallback -- тоже переход: режим агент знает точно.
func resolverGuardOnFallback(d map[string]any) bool {
	if resolverGuardNoFallback(d) {
		return false
	}
	return strOrEmpty(d, "reason") == "fallback" || strOrEmpty(d, "mode") == "fallback"
}

// resolverGuardHeadline не обещает «сайты открываются», пока агент этого не
// сказал: незнакомая причина получает нейтральную фразу.
func resolverGuardHeadline(d map[string]any) string {
	switch {
	case resolverGuardNoFallback(d):
		return resolverGuardNoFallbackHeadline
	case resolverGuardForeignLeftover(d):
		return resolverGuardForeignLeftoverHeadline
	case resolverGuardOnFallback(d):
		return resolverGuardFallbackHeadline
	}
	return "Свой DNS-сервер не отвечает"
}

// writeResolverGuardWhatBroke -- что уже случилось с роутером. Адрес
// запасного (details.candidate) владельцу ничего не говорит и не печатается.
func writeResolverGuardWhatBroke(b *strings.Builder, d map[string]any) {
	switch {
	case resolverGuardNoFallback(d):
		b.WriteString("  Роутер не дождался ответа от своего DNS-сервера, а запасные тоже не ответили — переключаться было некуда, настройки роутера не тронуты.\n")
	case resolverGuardForeignLeftover(d):
		// Не «свой отвечает»: в окне удержания запасные остаются, пока свой как
		// раз молчит. Точно известно одно -- они стоят рядом со своим.
		b.WriteString("  Запасные DNS-серверы остались в настройках роутера рядом со своим DNS-сервером — часть адресов сайтов роутер узнаёт у них.\n")
		if since, err := time.Parse(time.RFC3339, strOrEmpty(d, "since")); err == nil {
			fmt.Fprintf(b, "  Так с %s.\n", since.In(mscLoc()).Format("02.01 15:04 МСК"))
		}
	case resolverGuardOnFallback(d):
		b.WriteString("  Роутер не дождался ответа от своего DNS-сервера и сам переключился на запасные — адреса сайтов сейчас находят они.\n")
		if since, err := time.Parse(time.RFC3339, strOrEmpty(d, "since")); err == nil {
			fmt.Fprintf(b, "  На запасных с %s.\n", since.In(mscLoc()).Format("02.01 15:04 МСК"))
		}
	default:
		b.WriteString("  Роутер не дождался ответа от своего DNS-сервера.\n")
	}
}

func writeGenericWhatBroke(b *strings.Builder, d map[string]any) {
	// Сырая ошибка -- в журнал (Dispatcher.DeliverHard), как у панели роутера.
	if strOrEmpty(d, "error") != "" {
		b.WriteString("  Проверка сообщила о сбое. Подробности -- в журнале бота.\n")
	} else {
		b.WriteString("  Проверка сказала, что есть сбой, но агент не прислал подробностей.\n")
	}
}

func humanTunnelLabelByNDMS(ndms string, ns []NeighborSummary) string {
	if ndms == "" {
		return ""
	}
	for _, n := range ns {
		if n.NDMSName != ndms && n.Interface != ndms {
			continue
		}
		return humanTunnelLabel(n)
	}
	return ndms
}

func humanTunnelLabel(n NeighborSummary) string {
	name := strings.TrimSpace(n.TunnelName)
	ndms := strings.TrimSpace(n.NDMSName)
	if ndms == "" {
		ndms = strings.TrimSpace(n.Interface)
	}
	if name == "" {
		return ndms
	}
	var refs []string
	if ndms != "" && ndms != name {
		refs = append(refs, ndms)
	}
	if n.Interface != "" && n.Interface != name && n.Interface != ndms {
		refs = append(refs, n.Interface)
	}
	if len(refs) == 0 {
		return name
	}
	return fmt.Sprintf("%s (%s)", name, strings.Join(refs, " / "))
}

func humanTunnelNameByNDMS(ndms string, ns []NeighborSummary) string {
	if ndms == "" {
		return ""
	}
	for _, n := range ns {
		if n.NDMSName != ndms && n.Interface != ndms {
			continue
		}
		if strings.TrimSpace(n.TunnelName) != "" {
			return strings.TrimSpace(n.TunnelName)
		}
		return humanTunnelLabel(n)
	}
	return ndms
}

func impactFor(checkName string, d map[string]any, ns []NeighborSummary) string {
	switch checkCategory(checkName) {
	case "dns":
		return "Домены могут не открываться или уходить не туда: сайты, приложения и правила маршрутизации зависят от DNS."
	case "tunnel":
		if tunnelProbeOnly(d) {
			return "Независимая проверка через VPN-туннель отвечает. Сбой контрольной цели сам по себе не означает, что сайты через VPN недоступны."
		}
		// Упал запасной -- ничего не сломано, но подхватить трафик стало некому:
		// и пугать незачем, и молчать нельзя.
		if via := strOrEmpty(d, trafficViaKey); via != "" {
			return fmt.Sprintf("Пока ничего: трафик идёт через «%s», сайты открываются как обычно. "+
				"Но если «%s» упадёт, этот запасной VPN-туннель трафик не подхватит.", via, via)
		}
		spareNote := ""
		if no, _ := d[trafficNoSpareKey].(bool); no {
			spareNote = " Живого запасного VPN-туннеля нет — увести трафик некуда."
		} else if sp := strOrEmpty(d, trafficSpareKey); sp != "" {
			spareNote = fmt.Sprintf(" Запасной VPN-туннель «%s» на связи.", sp)
		}
		if tunnelFailureUnconfirmed(d) {
			return "Сайты, направленные через этот VPN-туннель, могут быть недоступны. По имеющимся проверкам общий отказ передачи данных не установлен." + spareNote
		}
		var parts []string
		if rDNS, _ := intOrZero(d, "routes_dns"); rDNS > 0 {
			parts = append(parts, fmt.Sprintf("%d по именам сайтов", rDNS))
		}
		if rStatic, _ := intOrZero(d, "routes_static"); rStatic > 0 {
			parts = append(parts, fmt.Sprintf("%d по адресам", rStatic))
		}
		// «Правила: 1 по именам сайтов» -- та же форма, что в «На что обратить
		// внимание»: с ней любое число звучит правильно, а «%d правил» давало
		// «3 правил» и «идут 1 правило».
		if len(parts) > 0 {
			return "Через этот VPN-туннель идут правила: " + strings.Join(parts, " и ") + " — они не работают, пока VPN-туннель не поднимется. Обычные сайты, банки и госуслуги открываются как всегда." + spareNote
		}
		return "То, что должно ходить через этот VPN-туннель, сейчас туда не доходит. Обычные сайты, банки и госуслуги открываются как всегда." + spareNote
	case "hydraroute":
		return "Правила по именам сайтов перестают направлять их в нужные VPN-туннели: часть сайтов пойдёт напрямую или не откроется."
	case "awg_manager", "awgmgr_api":
		return "Интернет от этого не пропадает: VPN-туннели работают сами по себе. Но кнопки в приложении — «Починить», перезапуск VPN-туннеля, правка маршрутов — могут не сработать, пока связь с роутером не вернётся."
	case "external_reach":
		return "Через этот VPN-туннель сервисы не открываются: дело либо в самом VPN-туннеле, либо в правилах, которые через него ведут."
	case "entware_space":
		return "При нехватке места пакеты Entware, журналы и обновления агента не смогут сохраняться на накопитель."
	case "dns_ru":
		return dnsRuImpact
	case "resolver_guard":
		switch {
		case resolverGuardNoFallback(d):
			return "Сайты и приложения могут не открываться: чтобы найти сайт по имени, роутеру сейчас не у кого спросить."
		case resolverGuardForeignLeftover(d):
			return "Сайты открываются. Но то, что настроено на вашем DNS-сервере, действует не для всех запросов: часть из них идёт через запасные, мимо него."
		case resolverGuardOnFallback(d):
			return "Пока ничего заметного: сайты открываются через запасные DNS-серверы. Но то, что настроено на вашем DNS-сервере, пока не действует."
		}
	}
	return ""
}

func humanPingStatus(s string) string {
	switch s {
	case "alive", "ok", "running":
		return "живая"
	case "dead", "fail", "failed":
		return "падает"
	case "disabled":
		return "выключена"
	}
	return s
}

// diagnose returns a one-paragraph hypothesis about the root cause —
// «Что я думаю». Looks at neighbors, RKN, all-via-one-interface patterns.
// Empty string if there's nothing useful to add (rare).
func diagnose(checkName string, d map[string]any, ns []NeighborSummary) string {
	switch checkCategory(checkName) {
	case "dns":
		return diagnoseDNS(d, ns)
	case "tunnel":
		return diagnoseTunnel(d, ns)
	case "hydraroute":
		return diagnoseHydraRoute(d)
	case "awg_manager":
		return "Панель роутера не ответила на запрос состояния. Обычно это значит, что она перезапускается или роутер сильно загружен."
	case "awgmgr_api":
		return "Список VPN-туннелей бот читает у панели роутера. Если она не отвечает — либо перезапускается, либо на роутере поменяли доступ к ней."
	case "external_reach":
		return diagnoseExternalReach(d, ns)
	case "entware_space":
		return "На накопителе закончилось свободное место (обычно из-за старых логов или кэша пакетов)."
	case "dns_ru":
		return dnsRuDiagnoseFor(ns)
	case "resolver_guard":
		switch {
		case resolverGuardNoFallback(d):
			return "Не отвечает ни свой DNS-сервер, ни запасные. Так бывает, когда у роутера пропал интернет целиком или провайдер мешает защищённым запросам имён."
		case resolverGuardForeignLeftover(d):
			// Не «каждую минуту»: интервал задаётся в конфиге, а пока свой
			// DNS-сервер не отвечает на проверку, уборка нарочно ждёт.
			return "Обычно так бывает, когда роутер не выполнил команду убрать запасные DNS-серверы после возврата на свой. Роутер повторяет попытку при каждой проверке, когда свой DNS-сервер отвечает."
		case resolverGuardOnFallback(d):
			return "Обычно так бывает, когда недоступен сервер, на котором работает ваш DNS-сервер, или дорога до него. Роутер продолжает его проверять и вернётся сам, как только тот ответит."
		}
	}
	return ""
}

// failedDNSIface возвращает имя единственного VPN-интерфейса, если все реально
// упавшие (не пропущенные) DNS-апстримы шли через него, и число таких падений.
func failedDNSIface(d map[string]any) (string, int) {
	failedIfaces := map[string]int{}
	failedObserved := 0
	for _, ep := range mapsSlice(d, "endpoints_detail") {
		reachable, _ := ep["reachable"].(bool)
		skipped, _ := ep["skipped"].(bool)
		if reachable || skipped {
			continue
		}
		failedObserved++
		ndms, _ := ep["ndms_name"].(string)
		if ndms != "" {
			failedIfaces[ndms]++
		}
	}
	if failedObserved == 0 || len(failedIfaces) != 1 {
		return "", failedObserved
	}
	for k, n := range failedIfaces {
		if n == failedObserved {
			return k, failedObserved
		}
	}
	return "", failedObserved
}

func diagnoseDNS(d map[string]any, ns []NeighborSummary) string {
	if isHRDNSNotRunning(d) {
		return "При включённом opkg dns-override роутер ждёт ответов от локального HydraRoute DNS (hrdns), но процесс не запущен — запросы имён не обслуживаются."
	}
	if allReachableDNSSuspect(d) {
		return "На всех проверенных серверах ответы похожи на блокировку: серверы имён живы, но ответ подменяют по дороге. Помогает шифрованный поиск имён или другой сервер."
	}

	total, _ := intOrZero(d, "endpoints")
	failedCount, _ := intOrZero(d, "failed_count")
	if ndms, failedObserved := failedDNSIface(d); ndms != "" && failedObserved > 0 {
		label := humanTunnelLabelByNDMS(ndms, ns)
		name := humanTunnelNameByNDMS(ndms, ns)
		prefix := "Все упавшие DNS-серверы"
		if failedCount == 2 {
			prefix = "Оба упавших DNS-сервера"
		}
		if neighborsAlive(ns) && len(ns) > 0 {
			return fmt.Sprintf("%s идут через %s. Остальные VPN-туннели выглядят живыми, значит интернет на месте. Скорее всего испортился именно VPN-туннель «%s» — поиск имён просто заметил это первым.", prefix, label, name)
		}
		if !neighborsAlive(ns) && len(ns) > 0 {
			return fmt.Sprintf("%s идут через %s, и соседние VPN-туннели тоже молчат. Похоже, дело не в VPN-туннеле, а выше: провайдер или сам роутер.", prefix, label)
		}
		return fmt.Sprintf("%s идут через %s. Похоже на сбой самого VPN-туннеля или правила, а не поиска имён.", prefix, label)
	}

	if failedCount > 0 && failedCount < total {
		return "Лежит часть серверов, остальные отвечают. Резолв в целом работает — это деградация, не полный отказ."
	}
	if failedCount == total && total > 0 {
		if len(ns) > 0 && neighborsAlive(ns) {
			return "Серверы имён не ответили, но соседние VPN-туннели живы. Похоже на проблему самого сервера имён или устаревшего правила, а не на пропавший интернет."
		}
		return "Не отвечает ни один сервер имён. Либо у роутера пропал интернет, либо все эти серверы легли разом — что бывает редко."
	}
	return ""
}

// A successful independent probe only disproves a probe-target outage. It
// cannot clear a stopped interface, address conflict or configured watchdog.
func tunnelProbeOnly(d map[string]any) bool {
	conflict, _ := boolOrFalse(d, "address_conflict")
	return strOrEmpty(d, "failure_kind") == "probe_target" &&
		strOrEmpty(d, "tunnel_confirmation") == "reachable" &&
		!conflict && strOrEmpty(d, "ping_check_status") != "dead"
}

func tunnelFailureUnconfirmed(d map[string]any) bool {
	conflict, _ := boolOrFalse(d, "address_conflict")
	kind := strOrEmpty(d, "failure_kind")
	return !conflict && kind != "address_conflict" && kind != "interface" &&
		strOrEmpty(d, "ping_check_status") != "dead" &&
		strOrEmpty(d, "tunnel_confirmation") != "unreachable"
}

func diagnoseTunnel(d map[string]any, ns []NeighborSummary) string {
	age, hasAge := intOrZero(d, "handshake_age_sec")
	pc := strOrEmpty(d, "ping_check_status")
	conflict, hasConflict := boolOrFalse(d, "address_conflict")

	var parts []string
	if (hasConflict && conflict) || strOrEmpty(d, "failure_kind") == "address_conflict" {
		parts = append(parts, "У VPN-туннеля конфликт адресов: он пытается подняться с тем же адресом, что и другой VPN-туннель. Сам по себе такой VPN-туннель не поднимется.")
	}
	if strOrEmpty(d, "failure_kind") == "interface" {
		parts = append(parts, "Интерфейс VPN-туннеля остановлен: проверьте его состояние в приложении.")
	}
	if !isProxyTunnelType(strOrEmpty(d, "tunnel_type")) {
		switch {
		case !hasAge:
			parts = append(parts, "Данные о последнем обмене ключами отсутствуют: неизвестно, когда VPN-туннель устанавливал связь.")
		case age > 180:
			parts = append(parts, fmt.Sprintf("Обмен ключами устарел (%s назад). Возможны простой VPN-туннеля или потеря связи; один возраст обмена ключами не доказывает отказ передачи данных.", humanAgeSec(age)))
		}
	}
	if pc == "dead" {
		parts = append(parts, "Настроенная проверка связи сообщает о сбое: её цель не отвечает. Это отдельный сигнал от обмена ключами.")
	}
	if probeOK, has := boolOrFalse(d, "matrix_ok"); has && !probeOK {
		parts = append(parts, "Контрольная проверка awg-manager через VPN-туннель не прошла; это результат проверки одной цели.")
	}
	switch strOrEmpty(d, "tunnel_confirmation") {
	case "reachable":
		parts = append(parts, "Независимая HTTPS-проверка через VPN-туннель отвечает. Сбой контрольной цели не подтверждает общий отказ VPN-туннеля.")
	case "unreachable":
		parts = append(parts, "Независимые HTTPS-проверки не получили ответа через VPN-туннель: сбой передачи данных подтверждён для проверенных целей, но его причину эти пробы не определяют.")
	case "unknown":
		parts = append(parts, "Независимая проверка недоступна или не завершена: отказ передачи данных не подтверждён, восстановление тоже не установлено.")
	default:
		if probeOK, has := boolOrFalse(d, "matrix_ok"); has && !probeOK {
			parts = append(parts, "Независимого подтверждения нет: общий отказ передачи данных не подтверждён.")
		}
	}
	if len(parts) == 0 && len(ns) > 0 && neighborsAlive(ns) {
		parts = append(parts, "Соседние VPN-туннели живы: полный обрыв интернета менее вероятен. Причину сбоя этого VPN-туннеля ещё нужно проверить.")
	}
	if len(parts) == 0 && len(ns) > 0 && !neighborsAlive(ns) {
		parts = append(parts, "Соседние VPN-туннели тоже не на связи. Похоже на проблему уровнем выше — у провайдера или в самом роутере.")
	}
	return strings.Join(parts, " ")
}

func diagnoseHydraRoute(d map[string]any) string {
	awgmRouteOn, _ := boolOrFalse(d, "awgm_route_enabled")
	awgmRouteActive, _ := boolOrFalse(d, "awgm_route_active")
	sbOn, _ := boolOrFalse(d, "singbox_router_enabled")
	sbActive, _ := boolOrFalse(d, "singbox_router_active")
	if awgmRouteOn || awgmRouteActive {
		return "Роутер настроен на маршрутизацию через AWGM Route, но проверка вернула ошибку — стоит проверить статус правил в панели роутера."
	}
	if sbOn || sbActive {
		return "Роутер настроен на маршрутизацию через sing-box, но проверка вернула ошибку — проверьте правила в панели роутера."
	}
	installed, _ := boolOrFalse(d, "installed")
	running, _ := boolOrFalse(d, "running")
	switch {
	case !installed:
		return "HydraRoute не установлен — без него правила по именам сайтов не работают."
	case !running:
		return "HydraRoute установлен, но не запущен: скорее всего, он упал или его остановили вручную."
	}
	return "HydraRoute запущен, но проверка возвращает ошибку. Скорее всего сбой в конфиге — какое-то правило ссылается на несуществующий VPN-туннель."
}

func diagnoseExternalReach(d map[string]any, ns []NeighborSummary) string {
	iface, _ := d["via_interface"].(string)
	failed := mapsSlice(d, "targets_failed")
	total, _ := intOrZero(d, "targets_total")
	switch {
	case total > 0 && len(failed) == total && iface != "":
		return fmt.Sprintf("Через VPN-туннель %s не открылся ни один сервис — он не пропускает трафик наружу. Дело либо в самом VPN-туннеле, либо в его маршрутизации.", iface)
	case len(failed) > 0 && len(failed) < total:
		return "Часть целей живы, часть нет — это похоже на блокировку конкретных сервисов, а не общий сбой связи."
	}
	if len(ns) > 0 && !neighborsAlive(ns) {
		return "Соседние VPN-туннели тоже не на связи — похоже, дело в провайдере."
	}
	return ""
}

// suggestAction returns a one-paragraph next-step advice — «Что делать».
// References the inline buttons attached to this alert and other panels
// (Maintenance, smart-reply) where appropriate.
func suggestAction(checkName string, d map[string]any, ns []NeighborSummary) string {
	switch checkCategory(checkName) {
	case "dns":
		return adviseDNS(d, ns)
	case "tunnel":
		return adviseTunnel(d, ns)
	case "hydraroute":
		return adviseHydraRoute(d)
	case "awg_manager", "awgmgr_api":
		return "Само по себе это не мешает интернету. Откройте приложение — там на экране «Диагностика» видно, вернулась ли связь с панелью роутера. Если не вернулась за полчаса, перезагрузите роутер."
	case "external_reach":
		return adviseExternalReach(d, ns)
	case "entware_space":
		return "Откройте приложение, раздел «Настройки» → «Обслуживание», и очистите место на накопителе (доступно администратору)."
	case "dns_ru":
		return dnsRuAdvise(d)
	case "awgm_unstick":
		return "Откройте VPN-туннель в приложении: если конфиг выдан кабинетом — замените его, иначе пересоздайте VPN-туннель."
	case "bypass_leak":
		// Про запасной -- только когда он и правда на связи.
		if spare, ok := liveSpare(ns); ok {
			return bypassLeakAdvice + " " + fmt.Sprintf(bypassLeakSpare, spareHumanName(spare))
		}
		return bypassLeakAdvice
	case "resolver_guard":
		switch {
		case resolverGuardNoFallback(d):
			return "Откройте приложение, экран «Диагностика»: там видно, есть ли у роутера интернет. Если интернета нет — дело у провайдера. Если есть — напишите тому, кто настраивал DNS-сервер."
		case resolverGuardForeignLeftover(d):
			// Сторож меняет только текущие настройки и никогда их не сохраняет --
			// это всё, что агент обещает. Если человек сохранил настройки в
			// веб-панели, запасные переживут и перезагрузку.
			return "Ничего делать не нужно: роутер сам убирает запасные и пришлёт сообщение, когда закончит. Если за пару часов этого не случится — перезагрузите роутер: сторож DNS сам никогда не сохраняет настройки роутера, и после перезагрузки поставленных им запасных не будет, если только настройки не сохраняли вручную в веб-панели роутера."
		case resolverGuardOnFallback(d):
			return "Ничего делать не нужно: когда свой DNS-сервер снова ответит, роутер сам вернётся на него и пришлёт сообщение. Если этого не случится за пару часов — напишите тому, кто настраивал DNS-сервер."
		}
	}
	if checkName == "agent_heartbeat" {
		return routerOfflineAdvice
	}
	return "Откройте приложение — на экране «Туннели» видно, что с роутером происходит."
}

func adviseDNS(d map[string]any, ns []NeighborSummary) string {
	if isHRDNSNotRunning(d) {
		return "Запустите или перезапустите службу HydraRoute DNS (S09hrdns) на роутере (или откройте HRweb)."
	}
	if allReachableDNSSuspect(d) {
		return "Похоже, провайдер подменяет ответы на запросы имён. Откройте приложение, экран «Туннели» — там видно, через какой VPN-туннель уходят эти запросы; их стоит увести в обход." + dnsWarningsAdvice(d)
	}

	if iface, _ := failedDNSIface(d); iface != "" {
		label := humanTunnelLabelByNDMS(iface, ns)
		name := humanTunnelNameByNDMS(iface, ns)
		if neighborsAlive(ns) {
			return fmt.Sprintf("Откройте приложение, экран «Туннели», и найдите VPN-туннель %s — начните с его перезапуска.", label) + dnsWarningsAdvice(d)
		}
		return fmt.Sprintf("Откройте приложение, экран «Диагностика»: там видно, работает ли интернет напрямую. Если напрямую работает, а через обход нет — дело в VPN-туннеле «%s».", name) + dnsWarningsAdvice(d)
	}
	return "Подождите минуту — сервер имён мог не ответить разово. Если не вернётся, откройте приложение: на экране «DNS» видно состояние серверов имён." + dnsWarningsAdvice(d)
}

func hasDNSWarning(d map[string]any, code string) bool {
	switch ws := d["dns_warnings"].(type) {
	case []string:
		for _, w := range ws {
			if w == code {
				return true
			}
		}
	case []any:
		for _, w := range ws {
			if s, ok := w.(string); ok && s == code {
				return true
			}
		}
	}
	return false
}

func dnsWarningsAdvice(d map[string]any) string {
	var parts []string
	if hasDNSWarning(d, "dot_hostname_loop") {
		parts = append(parts, "Адрес сервера имён указан именем и пытается определиться сам через себя — добавьте серверы по IP-адресу.")
	}
	if hasDNSWarning(d, "plain_udp_only") {
		parts = append(parts, "Все серверы имён настроены без шифрования — переведите их на защищённый режим (DoH).")
	}
	if len(parts) == 0 {
		return ""
	}
	return " " + strings.Join(parts, " ")
}

func dnsRuAdvise(d map[string]any) string {
	if hasDNSWarning(d, "single_ru_hostname_upstream") {
		return dnsRuAdvice + " Для русских сайтов задан один сервер имён по доменному имени — добавьте второй запасной сервер по IP-адресу."
	}
	return dnsRuAdvice
}

func adviseTunnel(d map[string]any, ns []NeighborSummary) string {
	age, hasAge := intOrZero(d, "handshake_age_sec")
	defaultBroken, _ := boolOrFalse(d, "default_egress_broken")
	defaultBrokenHint := ""
	if defaultBroken {
		defaultBrokenHint = " Этот VPN-туннель выбран главным выходом роутера, но сейчас выключен или не работает — переключите главный выход на рабочий VPN-туннель."
	}
	if unsupported, _ := boolOrFalse(d, "kernel_backend_unsupported"); unsupported {
		return "После обновления прошивки этот тип VPN-туннеля больше не поддерживается роутером — пересоздайте или замените его в приложении, роутер сам выберет рабочий режим." + defaultBrokenHint
	}
	if conflict, hasConflict := boolOrFalse(d, "address_conflict"); (hasConflict && conflict) || strOrEmpty(d, "failure_kind") == "address_conflict" {
		return "У этого VPN-туннеля адрес совпал с адресом другого VPN-туннеля — сам он не поднимется. Нажмите «Починить» в приложении: оно перевыпустит настройки VPN-туннеля заново." + defaultBrokenHint
	}
	if tunnelProbeOnly(d) {
		return "Проверьте доступность контрольной цели awg-manager и повторите проверку. По этому результату перезапуск VPN-туннеля не требуется." + defaultBrokenHint
	}
	if via := strOrEmpty(d, trafficViaKey); via != "" {
		return "Спешки нет: трафик идёт через «" + via + "». Нажмите «Починить» в приложении, чтобы запасной VPN-туннель снова был готов подхватить трафик." + defaultBrokenHint
	}
	if !hasAge {
		// Про увод трафика говорим только когда уводить есть куда: обещать
		// обход, которого нет, -- то же враньё, что и молчать о нём.
		if !noLiveSpare(d, ns) {
			return "Проверьте, открываются ли сайты через этот VPN-туннель. Если связи нет, нажмите «Починить» в приложении; доступен запасной VPN-туннель." + defaultBrokenHint
		}
		return "Проверьте, открываются ли сайты через этот VPN-туннель. Если связи нет, нажмите «Починить» в приложении." + defaultBrokenHint
	}
	var base string
	if age > 600 {
		base = "Нажмите «Починить» в приложении — обычно помогает."
		if !noLiveSpare(d, ns) {
			base += " Пока чинит, трафик пойдёт через запасной VPN-туннель."
		}
	} else {
		base = "Подождите пару минут — связь могла моргнуть. Если не вернётся, нажмите «Починить» в приложении."
	}
	// pingCheck выключен → бот судит о связи только по возрасту handshake, а он
	// у idle-туннеля устаревает сам по себе. Подсказываем включить активную
	// проверку, чтобы отличать простой от настоящего обрыва.
	if pingCheckIsDisabled(d) {
		base += " Заодно включите проверку связи для этого VPN-туннеля на экране «Настройки»: сейчас она выключена, и бот судит о VPN-туннеле по косвенным признакам."
	}
	return base + defaultBrokenHint
}

// pingCheckIsDisabled reports whether the tunnel's awg-manager pingCheck watchdog
// is turned off. When it is, handshake age is the only liveness signal — which
// goes stale on idle tunnels even when they're healthy.
func pingCheckIsDisabled(d map[string]any) bool {
	return strings.EqualFold(strings.TrimSpace(strOrEmpty(d, "ping_check_status")), "disabled")
}

func adviseHydraRoute(d map[string]any) string {
	awgmRouteOn, _ := boolOrFalse(d, "awgm_route_enabled")
	awgmRouteActive, _ := boolOrFalse(d, "awgm_route_active")
	sbOn, _ := boolOrFalse(d, "singbox_router_enabled")
	sbActive, _ := boolOrFalse(d, "singbox_router_active")
	if awgmRouteOn || awgmRouteActive || sbOn || sbActive {
		return "Откройте приложение, раздел «Маршруты», или напишите тому, кто настраивал роутер."
	}
	installed, _ := boolOrFalse(d, "installed")
	running, _ := boolOrFalse(d, "running")
	switch {
	case !installed:
		return "Умная маршрутизация на роутере не установлена — без неё правила по именам сайтов не работают. Это ставится один раз; напишите тому, кто настраивал роутер."
	case !running:
		return "Умная маршрутизация остановлена. Обычно помогает перезагрузка роутера; если не помогла — напишите тому, кто его настраивал."
	}
	return "Откройте приложение, экран «Туннели» — возможно, одно из правил ссылается на VPN-туннель, которого больше нет."
}

// adviseExternalReach -- совет владельцу, а не оператору старой панели бота:
// кнопок «🎛 Туннели» и «🇷🇺 Напрямую?» у него нет, есть приложение.
func adviseExternalReach(d map[string]any, ns []NeighborSummary) string {
	iface, _ := d["via_interface"].(string)
	failed := mapsSlice(d, "targets_failed")
	total, _ := intOrZero(d, "targets_total")
	if total > 0 && len(failed) == total && iface != "" {
		return fmt.Sprintf("VPN-туннель %s не пропускает трафик наружу. Откройте приложение, экран «Туннели», и нажмите «Починить» у этого VPN-туннеля.", iface)
	}
	if len(ns) > 0 && !neighborsAlive(ns) {
		return "Откройте приложение, экран «Диагностика»: там видно, работает ли интернет напрямую. Если и напрямую наружу не выходит — дело у провайдера."
	}
	return "Откройте приложение, экран «Туннели» — там видно, через какой VPN-туннель идёт трафик до этих сервисов."
}

// neighborsAlive returns true when at least one neighbor is in alive/ok status.
// Used to distinguish "местная проблема туннеля" from "WAN-сбой".
// checkHumanName -- как проверка называется для человека. Техническое имя
// («tunnel_awg12», «awgmgr_api») он нигде не видел, а в подписи тревоги оно
// стояло первым.
func checkHumanName(check string) string {
	if name, ok := CheckNames[check]; ok {
		return name
	}
	if checkCategory(check) == "tunnel" {
		return "VPN-туннель"
	}
	return check
}

// liveSpare -- первый живой соседний VPN-туннель. Это и есть тот обход,
// который сейчас работает вместо упавшего: у роутера их обычно два, и второй
// молчит ровно до того момента, когда понадобится.
func liveSpare(ns []NeighborSummary) (NeighborSummary, bool) {
	for _, n := range ns {
		if isLiveStatus(n.Status) {
			return n, true
		}
	}
	return NeighborSummary{}, false
}

// noTunnelName -- подпись VPN-туннеля, у которого нет ни имени, ни интерфейса.
const noTunnelName = "без имени"

// tunnelHumanName -- как VPN-туннель называет человек. Идентификатор
// («awg12») он нигде не видел; имя даёт ему то, что он узнает в приложении.
func tunnelHumanName(d map[string]any) string {
	if tname, _ := d["tunnel_name"].(string); strings.TrimSpace(tname) != "" {
		return strings.TrimSpace(tname)
	}
	if iface, _ := d["interface"].(string); strings.TrimSpace(iface) != "" {
		return strings.TrimSpace(iface)
	}
	return noTunnelName
}

// quotedTunnelName -- имя VPN-туннеля для текста: в ёлочках, как в
// приложении. Безымянному ёлочки не нужны: «без имени» -- не имя.
func quotedTunnelName(d map[string]any) string {
	name := tunnelHumanName(d)
	if name == noTunnelName {
		return name
	}
	return "«" + name + "»"
}

// spareHumanName -- имя запасного VPN-туннеля для строки про обход.
func spareHumanName(n NeighborSummary) string {
	if strings.TrimSpace(n.TunnelName) != "" {
		return strings.TrimSpace(n.TunnelName)
	}
	if strings.TrimSpace(n.Interface) != "" {
		return strings.TrimSpace(n.Interface)
	}
	return strings.TrimPrefix(n.CheckName, "tunnel_")
}

func neighborsAlive(ns []NeighborSummary) bool {
	for _, n := range ns {
		if isLiveStatus(n.Status) {
			return true
		}
	}
	return false
}

// humaniseNetErr collapses a raw Go network error into a short human label.
// Operators don't need «read: read udp 100.87.154.163:58948->100.64.0.1:53:
// i/o timeout» — they need «timeout».
func humaniseNetErr(s string) string {
	if s == "" {
		return "ошибка"
	}
	low := strings.ToLower(s)
	switch {
	case strings.Contains(low, "i/o timeout"), strings.Contains(low, "timeout"):
		return "таймаут"
	case strings.Contains(low, "connection refused"):
		return "отказ соединения"
	case strings.Contains(low, "connection reset"):
		return "соединение сброшено"
	case strings.Contains(low, "broken pipe"), strings.Contains(low, "epipe"):
		return "канал порван"
	case strings.Contains(low, "no route to host"):
		return "нет маршрута"
	case strings.Contains(low, "network is unreachable"):
		return "сеть недоступна"
	case strings.Contains(low, "no such host"), strings.Contains(low, "nxdomain"):
		return "имя не резолвится"
	case strings.Contains(low, "x509:"), strings.Contains(low, "certificate"):
		return "ошибка сертификата TLS"
	case strings.Contains(low, "tls"):
		return "TLS-ошибка"
	case strings.Contains(low, "operation not permitted"), strings.Contains(low, "eperm"):
		return "заблокировано файрволом роутера"
	case strings.Contains(low, "permission denied"), strings.Contains(low, "eacces"):
		return "нет доступа"
	case strings.Contains(low, "host is down"), strings.Contains(low, "network is down"), strings.Contains(low, "no such network interface"):
		return "интерфейс недоступен"
	case strings.Contains(low, "unexpected eof"), low == "eof", strings.HasSuffix(low, ": eof"):
		return "соединение оборвалось"
	case strings.Contains(low, "context deadline"):
		return "таймаут"
	case strings.Contains(low, "context canceled"):
		return "отменено"
	}
	s = stripNetOpPrefix(s)
	const max = 60
	if r := []rune(s); len(r) > max {
		return string(r[:max-1]) + "…"
	}
	return s
}

func stripNetOpPrefix(s string) string {
	low := strings.ToLower(s)
	if strings.Contains(s, "->") || strings.HasPrefix(low, "read ") || strings.HasPrefix(low, "write ") || strings.HasPrefix(low, "dial ") {
		if idx := strings.LastIndex(s, ": "); idx >= 0 && idx+2 < len(s) {
			tail := strings.TrimSpace(s[idx+2:])
			if tail != "" && !strings.Contains(tail, "->") {
				return tail
			}
		}
	}
	return s
}

// checkCategory classifies a check name so the formatter can dispatch.
// We don't trust the agent to label us — we infer from the name shape.
func checkCategory(name string) string {
	switch {
	case strings.HasPrefix(name, "tunnel_"):
		return "tunnel"
	case name == "dns":
		return "dns"
	case name == "hydraroute":
		return "hydraroute"
	case name == "awg_manager":
		return "awg_manager"
	case name == "tunnels":
		return "awgmgr_api"
	case name == "external_reach":
		return "external_reach"
	case name == "resolver_guard":
		return "resolver_guard"
	case name == "dns_ru":
		return "dns_ru"
	case name == "bypass_leak":
		return "bypass_leak"
	case name == "awgm_unstick":
		return "awgm_unstick"
	case name == "entware_space":
		return "entware_space"
	}
	return "generic"
}

func strSlice(d map[string]any, key string) []string {
	v, ok := d[key]
	if !ok {
		return nil
	}
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// hasNonEmptyList: details[key] is a non-empty list -- []any after JSON, or
// []string when a Go caller builds the details directly.
func hasNonEmptyList(d map[string]any, key string) bool {
	switch x := d[key].(type) {
	case []any:
		return len(x) > 0
	case []string:
		return len(x) > 0
	}
	return false
}

func mapsSlice(d map[string]any, key string) []map[string]any {
	v, ok := d[key]
	if !ok {
		return nil
	}
	switch x := v.(type) {
	case []map[string]any:
		return x
	case []any:
		out := make([]map[string]any, 0, len(x))
		for _, e := range x {
			if m, ok := e.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

func isLiveStatus(s string) bool {
	switch s {
	case "alive", "ok", "running":
		return true
	}
	return false
}

func strOrEmpty(d map[string]any, key string) string {
	if d == nil {
		return ""
	}
	if v, ok := d[key].(string); ok {
		return v
	}
	return ""
}

// intOrZero accepts JSON numbers (float64), Go ints, and int64s — JSON
// decoding into map[string]any always yields float64 for numerics, but
// in-process tests often build the map with int literals.
func intOrZero(d map[string]any, key string) (int, bool) {
	if d == nil {
		return 0, false
	}
	v, ok := d[key]
	if !ok {
		return 0, false
	}
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	}
	return 0, false
}

func boolOrFalse(d map[string]any, key string) (bool, bool) {
	if d == nil {
		return false, false
	}
	if v, ok := d[key].(bool); ok {
		return v, true
	}
	return false, false
}

// pluralServers returns "1 сервер" / "2 сервера" / "5 серверов" — Russian
// plural form so headlines read naturally instead of "5 серверов" for one.
// Russian one/few/many: 1, 21, 31… → "сервер"; 2-4, 22-24… → "сервера";
// 5-20, 25-30… → "серверов"; 11-14 → "серверов" (special case).
func pluralServers(n int) string {
	mod10 := n % 10
	mod100 := n % 100
	switch {
	case mod100 >= 11 && mod100 <= 14:
		return fmt.Sprintf("%d серверов", n)
	case mod10 == 1:
		return fmt.Sprintf("%d сервер", n)
	case mod10 >= 2 && mod10 <= 4:
		return fmt.Sprintf("%d сервера", n)
	}
	return fmt.Sprintf("%d серверов", n)
}

func humanAgeSec(s int) string {
	if s < 60 {
		return fmt.Sprintf("%dс", s)
	}
	m := s / 60
	rs := s % 60
	if m < 60 {
		if rs > 0 {
			return fmt.Sprintf("%d мин %d с", m, rs)
		}
		return fmt.Sprintf("%d мин", m)
	}
	h := m / 60
	rm := m % 60
	return fmt.Sprintf("%dч %dм", h, rm)
}

// durFmt -- длительность по-русски. Английские «12m» и «2h30m» в тексте,
// который читает владелец роутера, ничем не лучше остального жаргона.
func durFmt(d time.Duration) string {
	if d < time.Minute {
		return "меньше минуты"
	}
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	if h > 0 {
		if m == 0 {
			return fmt.Sprintf("%d ч", h)
		}
		return fmt.Sprintf("%d ч %d мин", h, m)
	}
	return fmt.Sprintf("%d мин", m)
}

// mscLoc возвращает один и тот же *time.Location, инициализированный лениво
// под sync.Once. До этого LoadLocation парсил tzdata на каждое форматирование
// HARD/STILL-DOWN/Smart-reply (~ms на VPS), сейчас один раз за процесс.
var (
	mscLocOnce sync.Once
	mscLocVal  *time.Location
)

func mscLoc() *time.Location {
	mscLocOnce.Do(func() {
		loc, err := time.LoadLocation("Europe/Moscow")
		if err != nil {
			mscLocVal = time.FixedZone("МСК", 3*3600)
			return
		}
		mscLocVal = loc
	})
	return mscLocVal
}

// Серверы имён для русских сайтов (проверка dns_ru агента v0.55, спека C):
// сервер, которому роутер отдал русские зоны, молчит, а заграничные
// отвечают. Тревога своя: проверка dns такого не видит -- для неё это один
// голос из нескольких.
// dnsRuHumanName -- подпись из общей таблицы, для середины фразы.
var dnsRuHumanName = lowerFirst(CheckNames["dns_ru"])

const (
	dnsRuHeadline          = "Русские сайты могут не открываться"
	dnsRuWhatBroke         = "Русские сайты (банки, госуслуги) могут не открываться: не отвечает сервер имён для русских сайтов"
	dnsRuImpact            = "Банки, госуслуги, магазины и другие русские сайты могут не открываться или открываться через раз, пока сервер не ответит."
	dnsRuDiagnose          = "Обычно так бывает при сбое у самого сервера имён или по дороге к нему у провайдера. Заграничные серверы имён при этом отвечают, поэтому общая проверка поиска сайтов молчит, а эта — нет."
	dnsRuDiagnoseBoth      = "Обычно так бывает при сбое у самого сервера имён или по дороге к нему у провайдера. Общая проверка поиска сайтов тоже в аварии — из-за этих же серверов для русских сайтов; это одна поломка, а не две."
	dnsRuAdvice            = "Чаще всего это проходит само за несколько минут — бот напишет, когда сервер снова ответит. Если русские сайты не открываются дольше получаса, перезагрузите роутер. Не помогло — напишите тому, кто настраивал роутер."
	dnsRuRecoveredHeadline = "Сервер имён для русских сайтов снова отвечает"
	dnsRuGoneHeadline      = "В настройках роутера больше нет отдельного сервера имён для русских сайтов"
)

// neighborDNSCheck -- соседская запись «общая проверка dns сейчас в аварии
// (HARD)». Её добавляет диспетчер к тревоге dns_ru (collectDNSRuNeighbors).
const neighborDNSCheck = "dns"

// dnsRuDiagnoseFor -- «общая проверка поиска сайтов молчит» верна, только
// пока проверка dns не в аварии: порог dns -- 2 из 3 серверов, и два русских
// сервера против одного заграничного роняют обе проверки сразу.
func dnsRuDiagnoseFor(ns []NeighborSummary) string {
	for _, n := range ns {
		if n.CheckName == neighborDNSCheck && n.Status == "hard" {
			return dnsRuDiagnoseBoth
		}
	}
	return dnsRuDiagnose
}

func writeDNSRuWhatBroke(b *strings.Builder, d map[string]any) {
	b.WriteString(dnsRuWhatBroke + ".\n")
	if n, ok := intOrZero(d, "ru_upstreams"); ok && n > 1 {
		fmt.Fprintf(b, "Не ответил ни один из %d серверов имён для русских сайтов.\n", n)
	}
	if resolves, ok := boolOrFalse(d, "router_resolves"); ok && resolves {
		b.WriteString("Заграничные серверы имён отвечают — остальные сайты открываются.\n")
	}
}

// DNSRuGoneReason -- причина, с которой бэкенд сам закрывает тревогу dns_ru,
// когда строка проверки пропала из свежего отчёта: ру-апстримов в настройках
// роутера больше нет (или агент откатили).
const DNSRuGoneReason = "ru_upstreams_gone"

// Трафик мимо VPN-туннеля (вердикт бэкенда bypass_leak, v0.56, спека A):
// правила уводят сайты в VPN-туннель, а адрес в интернете с ним тот же, что
// и без него.
// #nosec G101 -- не секрет: тексты тревоги для человека
const (
	bypassLeakHeadline          = "VPN-туннель %s работает, но не меняет ваш адрес"
	bypassLeakWhatBroke         = "Роутер отправляет через этот VPN-туннель сайты из ваших правил, но в интернете вы выходите с тем же адресом, что и без него. Заблокированные сайты, скорее всего, не откроются. Если всё открывается — это особенность вашего VPN-сервера, делать ничего не нужно."
	bypassLeakAdvice            = "Проверьте VPN-туннель на экране роутера и при необходимости замените конфиг."
	bypassLeakSpare             = "Запасной VPN-туннель «%s» на связи — правила можно перевести на него."
	bypassLeakRecoveredHeadline = "VPN-туннель %s снова меняет ваш адрес"
)

// Сторож зависаний awg-manager (проверка awgm_unstick, v0.59).

type unstickTunnel struct {
	name, details string
	service       bool
	flapping      bool
	fixes         int
}

func unstickTunnels(d map[string]any) []unstickTunnel {
	raw, _ := d["tunnels"].([]any)
	out := make([]unstickTunnel, 0, len(raw))
	for _, r := range raw {
		m, ok := r.(map[string]any)
		if !ok {
			continue
		}
		u := unstickTunnel{name: strOrEmpty(m, "name"), details: strOrEmpty(m, "details")}
		if u.name == "" {
			u.name = strOrEmpty(m, "tunnel_id")
		}
		if f, _ := m["flapping"].(bool); f {
			u.flapping = true
			u.fixes, _ = intOrZero(m, "fixes")
		}
		steps, _ := m["steps"].([]any)
		for _, s := range steps {
			if s == "service_restart" {
				u.service = true
			}
		}
		out = append(out, u)
	}
	return out
}

func unstickHeadline(d map[string]any) string {
	ts := unstickTunnels(d)
	switch len(ts) {
	case 0:
		return "VPN-туннель не поднимается"
	case 1:
		return fmt.Sprintf("VPN-туннель «%s» не поднимается", ts[0].name)
	}
	return "Несколько VPN-туннелей не поднимаются"
}

func writeUnstickWhatBroke(b *strings.Builder, d map[string]any) {
	for _, u := range unstickTunnels(d) {
		if u.flapping {
			fmt.Fprintf(b, "«%s»: зависает снова и снова — за час выводил его %d %s, больше не трогаю. Похоже на сервер или конфиг.\n",
				u.name, u.fixes, pluralTimes(u.fixes))
			continue
		}
		tried := "перезапуск VPN-туннеля не помог"
		if u.service {
			tried = "перезапуск VPN-туннеля и awg-manager не помогли"
		}
		fmt.Fprintf(b, "«%s»: %s.", u.name, tried)
		if u.details != "" {
			fmt.Fprintf(b, " awg-manager пишет: «%s».", u.details)
		}
		b.WriteString("\n")
	}
}

// pluralTimes -- «раз»/«раза» после числа.
func pluralTimes(n int) string {
	if m := n % 100; m < 12 || m > 14 {
		if r := n % 10; r >= 2 && r <= 4 {
			return "раза"
		}
	}
	return "раз"
}
