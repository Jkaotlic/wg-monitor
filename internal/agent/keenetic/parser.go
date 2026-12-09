package keenetic

import (
	"regexp"
	"strconv"
	"strings"
)

// DNSEndpoint represents one DNS resolver discovered from the Keenetic NDM
// running-config. Plain DNS is per-interface (NDMSName is set); DoH/DoT are
// global to the dns-proxy and have empty NDMSName.
type DNSEndpoint struct {
	Type     string // "plain", "doh", "dot"
	Host     string // for plain and dot
	Port     int    // for plain (default 53) and dot (typically 853)
	URL      string // for doh
	NDMSName string // NDM-side iface name (e.g. "Wireguard0"); empty for global
	SNI      string // dot: значение квалификатора `sni`; пусто — не задан
	Zone     string // dot/doh: значение квалификатора `domain`; пусто — глобальный апстрим
}

var (
	// ip name-server <IP> "<suffix>" on <NDMSName>
	rePlain = regexp.MustCompile(`^\s*ip\s+name-server\s+(\S+)\s+"([^"]*)"\s+on\s+(\S+)\s*$`)
	// inside `dns-proxy` block: https upstream <URL> [квалификаторы...]
	reDoH = regexp.MustCompile(`^\s*https\s+upstream\s+(\S+)(.*)$`)
	// inside `dns-proxy` block: tls upstream <host>[:<port>] [квалификаторы...]
	// Порт необязателен: KeenOS принимает и записывает строку без него, а
	// значение по умолчанию 853 уже подставляет проба (dns_dot.go:128-131).
	// Скобочная форма IPv6 стоит первой альтернативой: Go выбирает первую
	// подошедшую (leftmost-first), и `[^\s:]+` иначе откусил бы у `[2001:db8::1]`
	// только `[2001`.
	reDoT = regexp.MustCompile(`^\s*tls\s+upstream\s+(\[[^\]]+\]|[^\s:]+)(?::(\d+))?(.*)$`)
)

// parseQualifiers разбирает хвост строки dns-proxy: любое число токенов
// `<ключ> <значение>` плюс одиночные флаги вроде `dnsm`/`dnss`. Прежняя
// регулярка допускала максимум один хвостовой токен, и из-за этого все зонные
// строки и все строки с sni выпадали из разбора молча.
func parseQualifiers(tail string) (sni, zone string) {
	f := strings.Fields(tail)
	for i := 0; i < len(f); i++ {
		switch f[i] {
		case "sni":
			if i+1 < len(f) {
				sni = f[i+1]
				i++
			}
		case "domain":
			if i+1 < len(f) {
				zone = f[i+1]
				i++
			}
		}
	}
	return sni, zone
}

// ParseDNSEndpoints walks `ndmc show running-config` output and returns all
// DNS endpoints in source order: per-interface plain entries first (matching
// the visual order on KeeneticOS web-UI DNS panel), then global DoH/DoT.
//
// Block tracking: `https upstream` and `tls upstream` are only valid inside a
// top-level `dns-proxy` block, terminated by a `!` on its own line.
func ParseDNSEndpoints(cfg string) []DNSEndpoint {
	var out []DNSEndpoint
	inDNSProxy := false
	for _, line := range strings.Split(cfg, "\n") {
		trimmed := strings.TrimRight(line, "\r")
		// Block enter/exit
		if strings.TrimSpace(trimmed) == "dns-proxy" && !strings.HasPrefix(trimmed, " ") {
			inDNSProxy = true
			continue
		}
		if inDNSProxy && strings.TrimSpace(trimmed) == "!" {
			inDNSProxy = false
			continue
		}

		// Plain name-server (anywhere)
		if m := rePlain.FindStringSubmatch(trimmed); m != nil {
			out = append(out, DNSEndpoint{
				Type:     "plain",
				Host:     m[1],
				Port:     53,
				NDMSName: m[3],
			})
			continue
		}

		if !inDNSProxy {
			continue
		}

		if m := reDoH.FindStringSubmatch(trimmed); m != nil {
			_, zone := parseQualifiers(m[2])
			out = append(out, DNSEndpoint{Type: "doh", URL: m[1], Zone: zone})
			continue
		}
		if m := reDoT.FindStringSubmatch(trimmed); m != nil {
			port := 853
			switch {
			case m[2] != "":
				p, err := strconv.Atoi(m[2])
				if err != nil || p < 1 || p > 65535 {
					continue
				}
				port = p
			case strings.HasPrefix(m[3], ":"):
				// `<host>:<мусор>` — порт написан, но не разобран. Подставить
				// молча 853 значило бы проверять не тот адрес, что стоит в
				// конфиге, поэтому строка отбрасывается целиком.
				continue
			}
			sni, zone := parseQualifiers(m[3])
			host := strings.Trim(m[1], "[]")
			out = append(out, DNSEndpoint{Type: "dot", Host: host, Port: port, SNI: sni, Zone: zone})
		}
	}
	return out
}

// CountFQDNGroups считает собственные списки сайтов прошивки: строки верхнего
// уровня `object-group fqdn ...` в running-config. Только факт и число --
// содержимое групп не разбирается и наружу не уходит: живого образца синтаксиса
// нет, а догадка о составе списка была бы выдана за ответ.
func CountFQDNGroups(cfg string) int {
	n := 0
	for _, line := range strings.Split(cfg, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "object-group fqdn") {
			n++
		}
	}
	return n
}

// FQDNGroup describes one KeeneticOS `object-group fqdn <name>` block.
type FQDNGroup struct {
	Name    string
	Domains []string
}

// DNSProxyRoute describes one `dns-proxy route object-group <group> <iface>`
// directive, optionally scoped inside an `ip policy <name>` block.
type DNSProxyRoute struct {
	Group     string
	Interface string
	Policy    string
}

// FirmwareSiteRule joins an `object-group fqdn` domain list with its
// `dns-proxy route` destination in KeeneticOS 5.x running-config.
type FirmwareSiteRule struct {
	GroupName string
	Domains   []string
	Interface string
	Policy    string
}

// ParseFQDNGroups extracts `object-group fqdn <name>` domain lists from
// KeeneticOS running-config. Top-level group declarations only (matching CountFQDNGroups).
func ParseFQDNGroups(cfg string) []FQDNGroup {
	var groups []FQDNGroup
	var cur *FQDNGroup
	seenDomains := map[string]bool{}
	flush := func() {
		if cur != nil {
			groups = append(groups, *cur)
			cur = nil
			clear(seenDomains)
		}
	}
	for _, rawLine := range strings.Split(cfg, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || trimmed == "!" || strings.HasPrefix(trimmed, "#") {
			if trimmed == "!" {
				flush()
			}
			continue
		}
		isIndented := len(line) > 0 && (line[0] == ' ' || line[0] == '\t')
		if !isIndented {
			flush()
			fields := strings.Fields(trimmed)
			if len(fields) >= 3 && strings.EqualFold(fields[0], "object-group") && strings.EqualFold(fields[1], "fqdn") {
				name := trimKeeneticToken(fields[2])
				if name != "" {
					cur = &FQDNGroup{Name: name}
				}
			}
			continue
		}
		if cur == nil {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 2 || strings.EqualFold(fields[0], "no") {
			continue
		}
		if strings.EqualFold(fields[0], "include") || strings.EqualFold(fields[0], "domain") {
			dom := strings.TrimRight(strings.ToLower(trimKeeneticToken(fields[1])), ".")
			if dom != "" && !seenDomains[dom] {
				seenDomains[dom] = true
				cur.Domains = append(cur.Domains, dom)
			}
		}
	}
	flush()
	return groups
}

// ParseDNSProxyRoutes extracts `dns-proxy route object-group <group> <iface>`
// rules both globally and within `ip policy <name>` blocks.
func ParseDNSProxyRoutes(cfg string) []DNSProxyRoute {
	var routes []DNSProxyRoute
	curPolicy := ""
	inDNSProxy := false
	for _, rawLine := range strings.Split(cfg, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if trimmed == "!" {
			curPolicy = ""
			inDNSProxy = false
			continue
		}
		isIndented := len(line) > 0 && (line[0] == ' ' || line[0] == '\t')
		fields := strings.Fields(trimmed)
		if len(fields) == 0 || strings.EqualFold(fields[0], "no") {
			continue
		}
		if !isIndented {
			curPolicy = ""
			inDNSProxy = strings.EqualFold(trimmed, "dns-proxy")
			if len(fields) >= 3 && strings.EqualFold(fields[0], "ip") && strings.EqualFold(fields[1], "policy") {
				curPolicy = trimKeeneticToken(fields[2])
				continue
			}
		}
		if rt, ok := parseDNSProxyRouteFields(fields, curPolicy, inDNSProxy && isIndented); ok {
			routes = append(routes, rt)
		}
	}
	return routes
}

func parseDNSProxyRouteFields(fields []string, policy string, insideDNSProxyBlock bool) (DNSProxyRoute, bool) {
	// Forms:
	//   dns-proxy route object-group <group> <iface> [auto]
	//   route object-group <group> <iface> [auto] (when inside `dns-proxy` block)
	idx := 0
	if len(fields) >= 5 && strings.EqualFold(fields[0], "dns-proxy") &&
		strings.EqualFold(fields[1], "route") && strings.EqualFold(fields[2], "object-group") {
		idx = 3
	} else if insideDNSProxyBlock && len(fields) >= 4 &&
		strings.EqualFold(fields[0], "route") && strings.EqualFold(fields[1], "object-group") {
		idx = 2
	} else {
		return DNSProxyRoute{}, false
	}
	group := trimKeeneticToken(fields[idx])
	iface := trimKeeneticToken(fields[idx+1])
	if group == "" || iface == "" {
		return DNSProxyRoute{}, false
	}
	return DNSProxyRoute{Group: group, Interface: iface, Policy: policy}, true
}

// ParseFirmwareSiteRules joins KeeneticOS 5.x `object-group fqdn` domain groups
// with `dns-proxy route` rules from running-config.
func ParseFirmwareSiteRules(cfg string) []FirmwareSiteRule {
	groups := ParseFQDNGroups(cfg)
	if len(groups) == 0 {
		return nil
	}
	byGroup := make(map[string]FQDNGroup, len(groups))
	for _, g := range groups {
		key := strings.ToLower(strings.TrimSpace(g.Name))
		if key != "" && len(g.Domains) > 0 {
			byGroup[key] = g
		}
	}
	var out []FirmwareSiteRule
	for _, rt := range ParseDNSProxyRoutes(cfg) {
		g, ok := byGroup[strings.ToLower(strings.TrimSpace(rt.Group))]
		if !ok {
			continue
		}
		out = append(out, FirmwareSiteRule{
			GroupName: g.Name,
			Domains:   g.Domains,
			Interface: rt.Interface,
			Policy:    rt.Policy,
		})
	}
	return out
}

// HasOpkgDNSOverride reports whether `opkg dns-override` is active at top level
// in KeeneticOS running-config (routing LAN DNS via Entware such as HydraRoute hrdns).
func HasOpkgDNSOverride(cfg string) bool {
	active := false
	for _, rawLine := range strings.Split(cfg, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if len(line) == 0 || line[0] == ' ' || line[0] == '\t' {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || trimmed == "!" {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) >= 3 && strings.EqualFold(fields[0], "no") &&
			strings.EqualFold(fields[1], "opkg") && strings.EqualFold(fields[2], "dns-override") {
			active = false
			continue
		}
		if len(fields) >= 2 && strings.EqualFold(fields[0], "opkg") && strings.EqualFold(fields[1], "dns-override") {
			active = true
		}
	}
	return active
}

func trimKeeneticToken(s string) string {
	return strings.Trim(strings.TrimSpace(s), `"'`)
}
