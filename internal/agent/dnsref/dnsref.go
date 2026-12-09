// Package dnsref -- ОДИН источник правды об эталонном раздельном DNS.
//
// До него таблица жила в двух местах и разошлась: сторож
// (dnswatch/defaults.go) знал семь ру-зон и не держал Google, ручной сброс
// (actions/dns_reset.go) знал три зоны и Google держал. Значит «починить DNS»
// кнопкой и «сторожить DNS» ставили на роутер разное — а человек считал, что
// это одно и то же.
//
// Пакет отдельный, а не внутри dnswatch, намеренно: зависимость из сторожа в
// actions пошла бы против нынешнего направления (actions уже экспортирует
// помощники сторожу), и вышел бы цикл.
//
// Состав v2 (`keenetic-split-dns-v2`): шесть русских зон (Яндекс DoT + Google
// DoH в качестве резерва), заграничные/остальные (Cloudflare DoT), а также
// сторож и закреплённые CDN-зоны. Google используется только для резерва RU-зон
// и не попадает в заграничный пул.
//
// Настройки остаются в конфиге агента: значения отсюда — только ДЕФОЛТ для
// них. Второго места для тех же списков не заводим, иначе болезнь вернётся.
package dnsref

import (
	"net"
	"net/netip"
	"net/url"
	"strings"
)

// Purpose -- зачем апстрим в наборе. Роль важна сама по себе: апстримы не
// равны между собой, и проверка, считающая их равными, молчит при отказе того
// единственного, что несёт все русские зоны.
type Purpose string

const (
	PurposeRU      Purpose = "ru"      // русские зоны (Яндекс DoT + Google DoH), мимо VPN-туннеля
	PurposeForeign Purpose = "foreign" // всё остальное (Cloudflare DoT)
	PurposePinned  Purpose = "pinned"  // CDN-зоны, закреплённые за одним резолвером
)

// ReferenceUpstream -- строка эталона ручного сброса вместе с её ролью.
type ReferenceUpstream struct {
	Line    string
	Purpose Purpose
}

const (
	yandexDoTHost     = "common.dot.dns.yandex.net"
	googleDoHURL      = "https://dns.google/dns-query"
	googleDoTHost     = "dns.google"
	cloudflareDoTHost = "cloudflare-dns.com"
)

// ProfileVersion identifies the DNS policy used by a preview for both reset modes.
const ProfileVersion = "keenetic-split-dns-v2"

const (
	foreignDoTPrimary = "tls upstream 1.1.1.1 sni cloudflare-dns.com"
	SecondaryDoTLine  = "tls upstream 1.0.0.1 sni cloudflare-dns.com"
)

// Таблица. Ни один срез наружу не отдаётся как есть — только копией: иначе
// вызывающий, дописавший элемент, испортит источник правды для всех.
var (
	// .tatar убран 18.09.2026 решением оператора: KeenOS держит не больше
	// восьми DoT-серверов, а с ним эталон выходил на девять.
	ruZones = []string{"ru", "su", "xn--p1ai", "xn--80adxhks", "xn--d1acj3b", "xn--p1acf"}

	// Кандидаты сторожа. Каждая строка -- готовая подкоманда ndmc без
	// префикса `dns-proxy`; сторож их пробует и НИКОГДА не сохраняет.
	ruCandidates = []string{
		"tls upstream " + yandexDoTHost,
		"https upstream https://" + yandexDoTHost + "/dns-query",
		"https upstream " + googleDoHURL,
	}

	// Quad9 убран 09.10.2026: из России не отвечает (решение оператора).
	// Заграничный пул держится без Google (Google используется как резерв для RU-зон).
	foreignCandidates = []string{
		"https upstream https://freedns.controld.com/p0",
		"https upstream https://cloudflare-dns.com/dns-query",
		foreignDoTPrimary,
		SecondaryDoTLine,
	}

	pinnedZones = []string{"themoviedb.org", "tmdb.org", "b-cdn.net", "phncdn.com", "pornhub.com", "rncdn7.com"}

	// Заграничная часть эталона ручного сброса. В отличие от кандидатов
	// сторожа это DoT: набор сохраняется в конфиг роутера и должен работать
	// без сторожа вовсе.
	// Quad9 заменён вторым адресом Cloudflare 09.10.2026: из России Quad9 не
	// отвечает; два адреса -- запас, если один зарежут по IP.
	referenceForeignDoT = []string{
		foreignDoTPrimary,
		SecondaryDoTLine,
	}
)

// KeeneticDoTLimit -- сколько DoT-серверов держит dns-proxy KeenOS («server
// list limit exceeded, the maximum is 8 addresses»). Строка на каждую зону
// считается отдельным адресом; DoH-строки (https upstream) в этот лимит не входят.
const KeeneticDoTLimit = 8

// ruCanary -- имя в ру-зоне, которым проверка dns_split спрашивает dns-proxy
// роутера, отвечает ли он вообще.
const ruCanary = "ya.ru"

const pinnedCandidate = "https upstream https://cloudflare-dns.com/dns-query"

// RUZones -- русские зоны, которые обязаны уходить к русскому профилю (Яндекс + Google).
func RUZones() []string { return copyOf(ruZones) }

// YandexDoTHost -- хост DoT Яндекса. Отдельной функцией, чтобы проверки
// сравнивали с источником, а не с литералом у себя.
func YandexDoTHost() string { return yandexDoTHost }

// GoogleDoHURL -- URL DoH Google (резерв русских зон в эталоне).
func GoogleDoHURL() string { return googleDoHURL }

// GoogleDoTHost -- хост Google DNS для маршрутной проверки и классификации.
func GoogleDoTHost() string { return googleDoTHost }

// CloudflareDoTHost -- хост Cloudflare DNS для маршрутной проверки и классификации.
func CloudflareDoTHost() string { return cloudflareDoTHost }

// CountDoTLines -- сколько строк эталона занимают DoT-слоты KeenOS (`tls upstream ...`).
func CountDoTLines(lines []string) int {
	n := 0
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "tls upstream ") {
			n++
		}
	}
	return n
}

// IdentifyProvider классифицирует DNS-апстрим по хосту, SNI или DoH URL
// в короткий канонический ключ без раскрытия приватных адресов/путей.
func IdentifyProvider(host, sni, rawURL string) string {
	candidates := make([]string, 0, 3)
	for _, raw := range []string{sni, host} {
		if h := normHostOrIP(raw); h != "" {
			candidates = append(candidates, h)
		}
	}
	if u, err := url.Parse(strings.TrimSpace(rawURL)); err == nil {
		if h := normHostOrIP(u.Hostname()); h != "" {
			candidates = append(candidates, h)
		}
	}
	for _, h := range candidates {
		if p := classifyHostOrIP(h); p != "" {
			return p
		}
	}
	return "custom"
}

func normHostOrIP(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(s); err == nil {
		s = h
	}
	s = strings.Trim(s, "[]")
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(s)), ".")
}

func matchDomain(host, base string) bool {
	return host == base || strings.HasSuffix(host, "."+base)
}

func classifyHostOrIP(h string) string {
	if addr, err := netip.ParseAddr(h); err == nil {
		addr = addr.Unmap()
		switch {
		case addr.Is4() && netip.MustParsePrefix("77.88.8.0/24").Contains(addr):
			return "yandex"
		case strings.HasPrefix(addr.String(), "2a02:6b8:") && strings.Contains(addr.String(), ":feed:"):
			return "yandex"
		case h == "8.8.8.8" || h == "8.8.4.4" || h == "2001:4860:4860::8888" || h == "2001:4860:4860::8844":
			return "google"
		case h == "1.1.1.1" || h == "1.0.0.1" || h == "1.1.1.2" || h == "1.0.0.2" || h == "1.1.1.3" || h == "1.0.0.3" ||
			h == "2606:4700:4700::1111" || h == "2606:4700:4700::1001" ||
			h == "2606:4700:4700::1112" || h == "2606:4700:4700::1002" ||
			h == "2606:4700:4700::1113" || h == "2606:4700:4700::1003":
			return "cloudflare"
		case h == "9.9.9.9" || h == "9.9.9.10" || h == "9.9.9.11" ||
			(addr.Is4() && netip.PrefixFrom(netip.AddrFrom4([4]byte{149, 112, 112, 0}), 24).Contains(addr)) ||
			h == "2620:fe::fe" || h == "2620:fe::9":
			return "quad9"
		case h == "94.140.14.14" || h == "94.140.15.15" || h == "94.140.14.15" || h == "94.140.15.16" ||
			h == "94.140.14.140" || h == "94.140.14.141" || h == "2a10:50c0::ad1:ff" || h == "2a10:50c0::ad2:ff":
			return "adguard"
		default:
			return ""
		}
	}
	switch {
	case matchDomain(h, "dns.yandex.net") || h == "dns.yandex.ru" || h == "dns.yandex.com":
		return "yandex"
	case matchDomain(h, "dns.google") || h == "dns.google.com":
		return "google"
	case matchDomain(h, "cloudflare-dns.com") || h == "one.one.one.one":
		return "cloudflare"
	case matchDomain(h, "controld.com"):
		return "controld"
	case matchDomain(h, "quad9.net"):
		return "quad9"
	case matchDomain(h, "adguard-dns.com") || h == "dns.adguard.com":
		return "adguard"
	case matchDomain(h, "nextdns.io"):
		return "nextdns"
	default:
		return ""
	}
}

// ReferenceUpstreams -- эталон ручного сброса с ролью каждой строки.
// Сначала заграничная часть (Cloudflare DoT), затем русские зоны (Яндекс DoT +
// Google DoH как резерв, который не занимает лимит 8 DoT KeeneticOS).
func ReferenceUpstreams() []ReferenceUpstream {
	out := make([]ReferenceUpstream, 0, len(referenceForeignDoT)+len(ruZones)*2)
	for _, l := range referenceForeignDoT {
		out = append(out, ReferenceUpstream{Line: l, Purpose: PurposeForeign})
	}
	for _, z := range ruZones {
		out = append(out, ReferenceUpstream{Line: "tls upstream " + yandexDoTHost + " domain " + z, Purpose: PurposeRU})
	}
	for _, z := range ruZones {
		out = append(out, ReferenceUpstream{Line: "https upstream " + googleDoHURL + " domain " + z, Purpose: PurposeRU})
	}
	return out
}

// ReferenceDoTLines -- то, что ручной сброс ставит на роутер и СОХРАНЯЕТ:
// строки ReferenceUpstreams без ролей, в том же порядке.
func ReferenceDoTLines() []string {
	ups := ReferenceUpstreams()
	out := make([]string, 0, len(ups))
	for _, u := range ups {
		out = append(out, u.Line)
	}
	return out
}

// ZonePurpose -- роль строки dns-proxy в НАСТРОЙКАХ роутера по её зоне
// (квалификатор `domain`). Кому роутер отдал русскую зону, тот и несёт
// русские сайты -- Яндекс это или нет; строка без зоны -- общий,
// заграничный апстрим.
func ZonePurpose(zone string) Purpose {
	z := strings.TrimRight(strings.ToLower(strings.TrimSpace(zone)), ".")
	for _, r := range ruZones {
		if z == r {
			return PurposeRU
		}
	}
	for _, p := range pinnedZones {
		if z == p {
			return PurposePinned
		}
	}
	return PurposeForeign
}

// RUCandidates -- формы для сторожа, в порядке предпочтения. Никогда не
// сохраняются: сторож правит конфиг только на время аварии.
func RUCandidates() []string { return copyOf(ruCandidates) }

// ForeignCandidates -- заграничные формы для сторожа, в порядке предпочтения.
func ForeignCandidates() []string { return copyOf(foreignCandidates) }

// PinnedZones -- CDN-зоны, закреплённые за одним резолвером: иначе их ответы
// уводят трафик на чужие узлы.
func PinnedZones() []string { return copyOf(pinnedZones) }

// PinnedCandidate -- резолвер, несущий PinnedZones, пока он жив.
func PinnedCandidate() string { return pinnedCandidate }

// zoneCanaries -- известные имена в русских зонах для пробы сервера, которому
// отдана зона. Для зоны без записи здесь берётся nic.<зона>: проба считает
// ответ «такого имени нет» живым сервером, так что имя может и не
// существовать -- важно, чтобы вопрос был из ЭТОЙ зоны.
var zoneCanaries = map[string]string{
	"ru":       ruCanary,
	"xn--p1ai": "xn--d1abbgf6aiiy.xn--p1ai", // президент.рф
}

// ZoneCanary -- имя для пробы сервера, которому роутер отдал зону.
func ZoneCanary(zone string) string {
	z := strings.TrimRight(strings.ToLower(strings.TrimSpace(zone)), ".")
	if n, ok := zoneCanaries[z]; ok {
		return n
	}
	if z == "" {
		return ruCanary
	}
	return "nic." + z
}

// RUCanary -- имя для пробы живости раздельного DNS.
func RUCanary() string { return ruCanary }

func copyOf(src []string) []string {
	out := make([]string, len(src))
	copy(out, src)
	return out
}
