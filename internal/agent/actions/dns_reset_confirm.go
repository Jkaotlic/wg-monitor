package actions

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// dnsLineKept -- оставляем ли строку конфига нетронутой. Прежде всего это свой
// резолвер оператора: снести его сбросом значило бы увести сторожа в idle ровно
// тем действием, которым человек чинит DNS.
func dnsLineKept(line string, keep []string) bool {
	if len(keep) == 0 {
		return false
	}
	f := strings.Fields(line)
	if len(f) < 3 {
		return false
	}
	id := f[2]
	if f[0] == "https" {
		u, err := url.Parse(id)
		if err != nil {
			return false
		}
		id = u.Hostname()
	} else if host, _, err := net.SplitHostPort(id); err == nil {
		id = host
	}
	for _, host := range keep {
		if host != "" && strings.EqualFold(strings.TrimSuffix(id, "."), strings.TrimSuffix(host, ".")) {
			return true
		}
	}
	return false
}

// ownResolverHosts превращает адрес своего резолвера (cfg.DNSWatchdog.Endpoint,
// вида https://host/<секрет>) в список хостов для KeepHosts. Знание о том, что
// эндпоинт -- это URL, живёт здесь, а не в сборке агента.
//
// Секретный путь наружу не выносится: берётся только имя хоста. Пустой или
// неразбираемый адрес -> защищать нечего, и это НЕ ошибка: сторож может быть не
// настроен вовсе.
func ownResolverHosts(endpoint string) []string {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return nil
	}
	if u, err := url.Parse(endpoint); err == nil && u.Hostname() != "" {
		return []string{u.Hostname()}
	}
	// Адрес без схемы URL не разбирает как хост, а в конфиге он допустим.
	if host, _, err := net.SplitHostPort(endpoint); err == nil && host != "" {
		return []string{host}
	}
	if !strings.ContainsAny(endpoint, "/: ") {
		return []string{endpoint}
	}
	return nil
}

// writeDNSSnapshot кладёт конфиг «до» файлом на роутер и возвращает путь.
// Транскрипт команды живёт час и архивом прежних настроек не годится, а
// аварийное восстановление использует состояние до изменения и сверяет его
// с живой конфигурацией. Файл остаётся для проверки и ручного восстановления.
func writeDNSSnapshot(dir, content string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	now := time.Now()
	f, err := os.CreateTemp(dir, fmt.Sprintf("dns-before-%d.%09d-*.txt", now.Unix(), now.Nanosecond()))
	if err != nil {
		return "", err
	}
	name := f.Name()
	cleanup := func() { _ = f.Close(); _ = os.Remove(name) }
	if err := f.Chmod(0o600); err != nil {
		cleanup()
		return "", err
	}
	if _, err := f.WriteString(content); err != nil {
		cleanup()
		return "", err
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	pruneDNSSnapshots(dir, 5)
	return name, nil
}

// pruneDNSSnapshots uses age, so legacy second-only names and unique retry
// snapshots share the same retention policy.
func pruneDNSSnapshots(dir string, keep int) {
	files, err := filepath.Glob(filepath.Join(dir, "dns-before-*.txt"))
	if err != nil {
		return
	}
	type snapshot struct {
		path     string
		modified time.Time
	}
	var snapshots []snapshot
	for _, name := range files {
		info, err := os.Stat(name)
		if err == nil && info.Mode().IsRegular() {
			snapshots = append(snapshots, snapshot{name, info.ModTime()})
		}
	}
	sort.Slice(snapshots, func(i, j int) bool {
		if snapshots[i].modified.Equal(snapshots[j].modified) {
			return snapshots[i].path < snapshots[j].path
		}
		return snapshots[i].modified.Before(snapshots[j].modified)
	})
	for i := 0; i < len(snapshots)-keep; i++ {
		_ = os.Remove(snapshots[i].path)
	}
}

// dnsLineKey normalizes the default DoT port, the optional implicit SNI, and
// KeeneticOS's echoed `dnsm` flag on DoH upstreams.
// The actual SNI, domain and other qualifiers are checked before saving.
func dnsLineKey(line string) string {
	f := strings.Fields(line)
	if len(f) < 3 || f[1] != "upstream" || (f[0] != "tls" && f[0] != "https") {
		return ""
	}
	if f[0] == "tls" {
		id := f[2]
		if host, port, err := net.SplitHostPort(id); err == nil && port == "853" {
			f[2] = host
		}
		for i := 3; i+1 < len(f); i++ {
			if f[i] == "sni" && strings.EqualFold(f[i+1], f[2]) {
				f = append(f[:i], f[i+2:]...)
				break
			}
		}
	}
	if f[0] == "https" {
		// KeeneticOS 5.x echoes the default `dnsm` flag on DoH upstreams
		// (`https upstream <url> dnsm domain <zone>`) even when added without it.
		out := make([]string, 0, len(f))
		out = append(out, f[:3]...)
		for i := 3; i < len(f); i++ {
			prev := f[i-1]
			if f[i] == "dnsm" && prev != "domain" && prev != "sni" {
				continue
			}
			out = append(out, f[i])
		}
		f = out
	}
	return strings.Join(f, " ")
}
