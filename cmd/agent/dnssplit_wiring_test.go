package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent"
	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
	"github.com/Jkaotlic/wg-monitor/internal/agent/checks"
	"github.com/Jkaotlic/wg-monitor/internal/agent/dnsref"
	"github.com/Jkaotlic/wg-monitor/internal/agent/hrdns"
	"github.com/Jkaotlic/wg-monitor/internal/agent/keenetic"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// Сборка берёт всё из эталона: все ру-зоны, хост Яндекса и канарейку живости.
func TestBuildDNSSplitCheck_TakesEverythingFromReference(t *testing.T) {
	c := buildDNSSplitCheck(awgmgr.New("http://127.0.0.1:1"))
	if c == nil {
		t.Fatal("проверка не собрана")
	}
	if !slices.Equal(c.Zones, dnsref.RUZones()) {
		t.Errorf("зоны %v, хотим %v", c.Zones, dnsref.RUZones())
	}
	if c.YandexHost != dnsref.YandexDoTHost() {
		t.Errorf("хост Яндекса %q, хотим %q", c.YandexHost, dnsref.YandexDoTHost())
	}
	if c.Canary != dnsref.RUCanary() {
		t.Errorf("канарейка %q, хотим %q", c.Canary, dnsref.RUCanary())
	}
	if c.MinInterval != 10*time.Minute {
		t.Errorf("MinInterval = %v, хотим 10m: агент отчитывается куда чаще", c.MinInterval)
	}
	if c.Endpoints == nil || c.Engine == nil || c.Resolve == nil || c.RouteLookup == nil {
		t.Error("Endpoints, Engine, Resolve или RouteLookup не проведены — проверка всегда отвечала бы «неизвестно»")
	}
}

// Переходник не заводит второй инструмент маршрута: он разбирает ответ
// существующего route_lookup, а его неудачу отдаёт ошибкой, не выдумкой.
func TestDNSSplitRouteLookup_ParsesRouteLookupAnswer(t *testing.T) {
	var asked string
	rl := dnsSplitRouteLookup(func(_ context.Context, host string) (string, error) {
		asked = host
		return `{"domain":"common.dot.dns.yandex.net","verdict":"tunnel","tunnel_id":"awg3","tunnel_name":"vpn-nl","by_default":true,"matches":[]}`, nil
	})
	got, err := rl(context.Background(), "common.dot.dns.yandex.net")
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if asked != "common.dot.dns.yandex.net" {
		t.Errorf("спросили про %q", asked)
	}
	if got.Verdict != wire.LookupViaTunnel || got.TunnelName != "vpn-nl" {
		t.Errorf("разобрано %+v", got)
	}

	failing := dnsSplitRouteLookup(func(context.Context, string) (string, error) { return "", errors.New("awg-manager молчит") })
	if _, err := failing(context.Background(), "x.example.com"); err == nil {
		t.Error("ошибка route_lookup проглочена")
	}
	garbage := dnsSplitRouteLookup(func(context.Context, string) (string, error) { return "не json", nil })
	if _, err := garbage(context.Background(), "x.example.com"); err == nil {
		t.Error("мусор вместо ответа принят за ответ")
	}
}

// Адрес сервера для проб: у локального dns-proxy порт уже указан, у голого
// адреса — нет, IPv6 берётся в скобки.
func TestDNSServerAddr(t *testing.T) {
	cases := map[string]string{
		"127.0.0.1:53":              "127.0.0.1:53",
		"9.9.9.9":                   "9.9.9.9:53",
		"common.dot.dns.yandex.net": "common.dot.dns.yandex.net:53",
		"2620:fe::fe":               "[2620:fe::fe]:53",
	}
	for in, want := range cases {
		if got := dnsServerAddr(in); got != want {
			t.Errorf("dnsServerAddr(%q) = %q, хотим %q", in, got, want)
		}
	}
}

// Проверка обязана попасть в отчёт агента. Без этого теста её регистрацию можно
// удалить бесследно: всё компилируется, все тесты зелёные, экран вечно говорит
// «появится после обновления агента».
func TestSingleChecks_IncludeDNSSplit(t *testing.T) {
	list := buildSingleChecks(&agent.Config{}, awgmgr.New("http://127.0.0.1:1"), nil)
	for _, c := range list {
		if _, ok := c.(*checks.DNSSplit); ok {
			return
		}
	}
	names := make([]string, 0, len(list))
	for _, c := range list {
		names = append(names, c.Name())
	}
	t.Errorf("dns_split нет среди проверок отчёта (или она не по указателю — кеш не переживёт вызова): %v", names)
}

// После настоящего сброса DNS раннер зовёт хук, и тот обязан отпустить кеш
// ИМЕННО той проверки, что стоит в отчёте, а не свежей копии.
func TestDNSChangedHook_InvalidatesReportedSplit(t *testing.T) {
	list := buildSingleChecks(&agent.Config{}, awgmgr.New("http://127.0.0.1:1"), nil)
	var split *checks.DNSSplit
	for _, c := range list {
		if s, ok := c.(*checks.DNSSplit); ok {
			split = s
		}
	}
	if split == nil {
		t.Fatal("dns_split нет в отчёте")
	}
	var reads int
	split.Endpoints = func(context.Context) ([]keenetic.DNSEndpoint, error) { reads++; return nil, nil }
	split.Resolve = func(context.Context, string, string) ([]string, error) { return []string{"198.51.100.7"}, nil }
	split.RouteLookup = func(context.Context, string) (wire.RouteLookupResult, error) {
		return wire.RouteLookupResult{Verdict: wire.LookupViaDirect}, nil
	}
	split.Run(context.Background(), checks.Deps{})
	hook := dnsChangedHook(list, nil)
	if hook == nil {
		t.Fatal("хук не собран — сброс DNS не отпустит кеш")
	}
	hook()
	split.Run(context.Background(), checks.Deps{})
	if reads != 2 {
		t.Errorf("настройки прочитаны %d раз, ожидалось 2: хук не отпустил кеш проверки из отчёта", reads)
	}
}

// Раннер из сборки агента несёт все три защиты сброса DNS: путь конфига (рядом
// ляжет снимок «до»), свой резолвер оператора и хук сброса кеша.
func TestBuildRunner_WiresDNSResetGuards(t *testing.T) {
	cfg := &agent.Config{}
	cfg.DNSWatchdog.Endpoint = "https://dns.example.com/path"
	awg := awgmgr.New("http://127.0.0.1:1")
	list := buildSingleChecks(cfg, awg, nil)
	r := buildRunner(cfg, "/opt/etc/wg-monitor/config.yaml", awg, nil, nil, list, nil)
	if r.ConfigPath != "/opt/etc/wg-monitor/config.yaml" {
		t.Errorf("ConfigPath = %q: снимок «до» не ляжет рядом с конфигом", r.ConfigPath)
	}
	if r.DNSWatchdogStatePath != cfg.State.DNSWatchdogStatePath() {
		t.Errorf("DNSWatchdogStatePath = %q, want %q: без него отказ выключения сторожа молчит", r.DNSWatchdogStatePath, cfg.State.DNSWatchdogStatePath())
	}
	if r.OwnResolverEndpoint != cfg.DNSWatchdog.Endpoint {
		t.Errorf("OwnResolverEndpoint = %q: сброс снёс бы свой резолвер", r.OwnResolverEndpoint)
	}
	if r.DNSChanged == nil {
		t.Error("DNSChanged не проведён: после сброса проверка раздельного DNS отвечала бы по старым настройкам")
	}
}

// Сводка политик в проверке hydraroute проведена: без читателя экран снова
// угадывает несущий туннель (workrouter, 18.09.2026).
func TestSingleChecks_HydraRouteReadsPolicies(t *testing.T) {
	list := buildSingleChecks(&agent.Config{}, awgmgr.New("http://127.0.0.1:1"), nil)
	for _, c := range list {
		if h, ok := c.(checks.HydraRouteCheck); ok {
			if h.Policies == nil {
				t.Error("HydraRouteCheck.Policies не проведён")
			}
			return
		}
	}
	t.Error("hydraroute нет среди проверок отчёта")
}

type stubCmdRunner struct{ out string }

func (s stubCmdRunner) Run(context.Context, string, ...string) (string, error) {
	return s.out, nil
}

func TestReadActiveDNSViaDetectsHRDNSOnOverride(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "hrdns.conf")
	if err := os.WriteFile(conf, []byte("server-tls 1.1.1.1 -host-name cloudflare-dns.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hd := &hrdns.Detector{
		ConfigPath: conf,
		InitScript: filepath.Join(dir, "missing-init"),
		BinaryPath: filepath.Join(dir, "missing-bin"),
		IsRunning:  func() bool { return true },
	}
	eps, eng, err := readActiveDNSVia(context.Background(), stubCmdRunner{
		out: "opkg dns-override\ndns-proxy\n    tls upstream 9.9.9.9\n!\n",
	}, hd)
	if err != nil {
		t.Fatalf("readActiveDNSVia: %v", err)
	}
	if eng.Engine != "hrdns" || !eng.HRDNSRunning {
		t.Fatalf("eng = %+v, want hrdns running", eng)
	}
	if len(eps) != 1 || eps[0].Host != "1.1.1.1" {
		t.Fatalf("eps = %+v, want 1.1.1.1 from hrdns.conf", eps)
	}
}

type failingCmdRunner struct{ err error }

func (f failingCmdRunner) Run(context.Context, string, ...string) (string, error) {
	return "", f.err
}

func TestReadActiveDNSVia_OverrideOtherReturnsNoDNSProxyAndErrorKeepsEngine(t *testing.T) {
	hd := &hrdns.Detector{
		ConfigPath: "/nonexistent/hrdns.conf",
		InitScript: "/nonexistent/S99hrdns",
		BinaryPath: "/nonexistent/hrdns",
		IsRunning:  func() bool { return false },
	}
	eps, eng, err := readActiveDNSVia(context.Background(), stubCmdRunner{
		out: "opkg dns-override\ndns-proxy\n    tls upstream 9.9.9.9\n!\n",
	}, hd)
	if err != nil {
		t.Fatalf("readActiveDNSVia: %v", err)
	}
	if eng.Engine != "override_other" {
		t.Fatalf("eng = %+v, want override_other", eng)
	}
	if len(eps) != 0 {
		t.Fatalf("eps = %+v, want nil/empty under override_other", eps)
	}

	// Ошибка ndmc не должна сбрасывать прошлый движок (override_other) на keenetic.
	_, errEng, rerr := readActiveDNSVia(context.Background(), failingCmdRunner{err: context.DeadlineExceeded}, hd)
	if rerr == nil {
		t.Fatal("expected error from failing ndmc")
	}
	if errEng.Engine != "override_other" {
		t.Fatalf("engine after ndmc error = %+v, want preserved override_other", errEng)
	}
}

func TestRunningConfigCache_CoalescesConcurrentReadsAndInvalidates(t *testing.T) {
	var reads atomic.Int32
	c := newRunningConfigCache(5*time.Second, func(context.Context) ([]keenetic.DNSEndpoint, checks.DNSEngineInfo, error) {
		reads.Add(1)
		time.Sleep(20 * time.Millisecond)
		return []keenetic.DNSEndpoint{{Type: "dot", Host: "1.1.1.1", Port: 853}}, checks.DNSEngineInfo{Engine: "keenetic"}, nil
	})
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			eps, eng, err := c.get(context.Background())
			if err != nil || len(eps) != 1 || eng.Engine != "keenetic" {
				t.Errorf("unexpected result: eps=%+v eng=%+v err=%v", eps, eng, err)
			}
		}()
	}
	wg.Wait()
	if reads.Load() != 1 {
		t.Fatalf("expected 1 coalesced read, got %d", reads.Load())
	}
	c.Invalidate()
	if _, _, err := c.get(context.Background()); err != nil {
		t.Fatal(err)
	}
	if reads.Load() != 2 {
		t.Fatalf("expected read after Invalidate, got %d", reads.Load())
	}
}

func TestReadActiveDNSVia_ErrorClearsStaleGroups(t *testing.T) {
	prev := checks.DNSEngineInfo{
		Engine:       "hrdns",
		HRDNSRunning: true,
		Groups:       []hrdns.GroupSummary{{Name: "vpn", Interface: "nwg0"}},
	}
	old := lastDNSEngine.Swap(&prev)
	defer lastDNSEngine.Store(old)

	_, eng, err := readActiveDNSVia(context.Background(), failingCmdRunner{err: errors.New("ndmc down")}, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if eng.Engine != "hrdns" || len(eng.Groups) != 0 {
		t.Fatalf("expected Engine preserved without stale Groups, got %+v", eng)
	}
}
