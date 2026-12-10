package actions

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"
)

// dnsOpenDial -- точка подмены для тестов: дозвон до сайта без сети проверить
// иначе нечем, а подпись DNSOpen менять ради этого не хочется.
var dnsOpenDial func(network, addr string, timeout time.Duration) (net.Conn, error)

func dialDNSOpen(ctx context.Context, addr string) (net.Conn, error) {
	if dnsOpenDial != nil {
		return dnsOpenDial("tcp", addr, dnsOpenTimeout)
	}
	return (&net.Dialer{Timeout: dnsOpenTimeout}).DialContext(ctx, "tcp", addr)
}

func isValidDNSOpenDomain(d string) bool {
	if d == "" || len(d) > 253 || strings.HasPrefix(d, "-") {
		return false
	}
	for i := 0; i < len(d); i++ {
		c := d[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return true
}

// dnsOpenTimeout -- бюджет на дозвон. Проверка отвечает человеку, который
// нажал кнопку и ждёт, поэтому лучше сказать «не открылся» быстро, чем висеть.
const dnsOpenTimeout = 4 * time.Second

// DNSOpen отвечает на вопрос «открывается ли сайт с этого роутера»: имя
// разрешается ЧЕРЕЗ dns-proxy самого роутера, затем на полученный адрес идёт
// TCP на 443.
//
// Разрешать имя резолвером агента было бы подменой вопроса: важно, что увидит
// человек за этим роутером, а не что видит агент со своей машины.
//
// Исходы разделены намеренно:
//
//	err     -- имя не разрешилось: чинить настройку DNS;
//	partial -- имя разрешилось, но сайт не открылся: чинить маршрут или
//	           разбираться с блокировкой;
//	ok      -- открылся.
//
// Слить два первых исхода в один значило бы послать человека чинить не то.
func DNSOpen(ctx context.Context, exec ExecFunc, domain string) (status, output string) {
	domain = strings.TrimSpace(domain)
	if !isValidDNSOpenDomain(domain) {
		return "err", "некорректное имя сайта"
	}

	out, err := exec(ctx, "nslookup", domain, "127.0.0.1")
	addrs := parseNslookupAddrs(string(out))
	if err != nil || len(addrs) == 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "Имя %s не разрешилось через локальный DNS роутера.\n", domain)
		if err != nil {
			fmt.Fprintf(&b, "Ошибка: %v\n", err)
		}
		if s := strings.TrimSpace(string(out)); s != "" {
			fmt.Fprintf(&b, "\nОтвет роутера:\n%s\n", s)
		}
		b.WriteString("\nЭто вопрос настройки DNS, а не маршрута.\n")
		return "err", b.String()
	}

	const maxDNSOpenDialAddrs = 4
	limit := len(addrs)
	if limit > maxDNSOpenDialAddrs {
		limit = maxDNSOpenDialAddrs
	}
	var lastAddr string
	var lastErr error
	for _, addr := range addrs[:limit] {
		if ctx.Err() != nil {
			if lastErr == nil {
				lastAddr = addr
				lastErr = ctx.Err()
			}
			break
		}
		conn, dialErr := dialDNSOpen(ctx, net.JoinHostPort(addr, "443"))
		if dialErr == nil {
			_ = conn.Close()
			return "ok", fmt.Sprintf("Имя %s разрешилось в %s, сайт открылся (TCP 443).\n", domain, addr)
		}
		lastAddr = addr
		lastErr = dialErr
	}
	return "partial", fmt.Sprintf(
		"Имя %s разрешилось в %s, но сайт не открыл соединение на 443.\nОшибка: %v\n\n"+
			"Имя работает — дело в маршруте или блокировке, а не в DNS.\n",
		domain, lastAddr, lastErr)
}

// parseNslookupAddrs достаёт адреса из вывода nslookup (сначала IPv4, затем
// IPv6, без повторов). Первым там идёт сам сервер (петля), поэтому петлевые
// адреса пропускаем: иначе проверка радостно открывала бы сама себя.
func parseNslookupAddrs(out string) []string {
	var v4, v6 []string
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "Address") {
			continue
		}
		i := strings.Index(line, ":")
		if i < 0 {
			continue
		}
		for _, f := range strings.Fields(line[i+1:]) {
			ip := net.ParseIP(f)
			if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
				continue
			}
			s := ip.String()
			if seen[s] {
				continue
			}
			seen[s] = true
			if ip.To4() != nil {
				v4 = append(v4, s)
			} else {
				v6 = append(v6, s)
			}
			break
		}
	}
	return append(v4, v6...)
}
