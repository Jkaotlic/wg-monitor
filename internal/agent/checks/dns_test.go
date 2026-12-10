package checks

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/keenetic"
	"golang.org/x/net/dns/dnsmessage"
)

func TestDNS_AllOK_PlainOnly(t *testing.T) {
	server, stop := startMockUDPDNS(t, [4]byte{1, 2, 3, 4})
	defer stop()
	host, port := splitHostPort(t, server)

	chk := DNS{
		Endpoints: []keenetic.DNSEndpoint{
			{Type: "plain", Host: host, Port: port}, // no NDMSName → use default dialer
		},
		TestDomain:    "example.com",
		FailThreshold: 1,
		IfaceDialFn:   func(_ string) *net.Dialer { return &net.Dialer{} },
	}
	got := chk.Run(context.Background(), Deps{})
	if got.Status != "ok" {
		t.Fatalf("got %+v", got)
	}
}

func TestDNS_DoHOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := r.URL.Query().Get("dns")
		query, _ := base64.RawURLEncoding.DecodeString(raw)
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(buildDoHResponse(t, query, dnsmessage.RCodeSuccess, [4]byte{1, 2, 3, 4}, true))
	}))
	defer srv.Close()

	chk := DNS{
		Endpoints: []keenetic.DNSEndpoint{
			{Type: "doh", URL: srv.URL},
		},
		TestDomain:    "example.com",
		FailThreshold: 1,
		HTTPClient:    srv.Client(),
	}
	got := chk.Run(context.Background(), Deps{})
	if got.Status != "ok" {
		t.Fatalf("got %+v", got)
	}
}

func TestDNS_AllFail_TriggersFail(t *testing.T) {
	chk := DNS{
		Endpoints: []keenetic.DNSEndpoint{
			// Два РАЗЛИЧНЫХ мёртвых адреса: одинаковые строки теперь
			// схлопывает дедупликация, и «упали оба» пришлось бы считать
			// по одной пробе.
			{Type: "plain", Host: "127.0.0.1", Port: 1},
			{Type: "plain", Host: "127.0.0.1", Port: 2},
		},
		TestDomain:      "example.com",
		FailThreshold:   1,
		IfaceDialFn:     func(_ string) *net.Dialer { return &net.Dialer{} },
		PerProbeTimeout: 100 * time.Millisecond,
	}
	got := chk.Run(context.Background(), Deps{})
	if got.Status != "fail" {
		t.Fatalf("expected fail, got %+v", got)
	}
	if got.Details["failed_count"] != 2 {
		t.Fatalf("failed_count=%v details=%+v", got.Details["failed_count"], got.Details)
	}
}

func TestDNS_PartialFailUnderThreshold(t *testing.T) {
	server, stop := startMockUDPDNS(t, [4]byte{1, 2, 3, 4})
	defer stop()
	host, port := splitHostPort(t, server)

	chk := DNS{
		Endpoints: []keenetic.DNSEndpoint{
			{Type: "plain", Host: host, Port: port},     // ok
			{Type: "plain", Host: "127.0.0.1", Port: 1}, // fail
		},
		TestDomain:      "example.com",
		FailThreshold:   2,
		IfaceDialFn:     func(_ string) *net.Dialer { return &net.Dialer{} },
		PerProbeTimeout: 100 * time.Millisecond,
	}
	got := chk.Run(context.Background(), Deps{})
	if got.Status != "ok" {
		t.Fatalf("expected ok with 1/2 fail under threshold=2, got %+v", got)
	}
}

// deadTCPAddr возвращает адрес, на котором точно никто не слушает: занимаем
// порт и тут же отпускаем. Отказ приходит мгновенно, без ожидания таймаута.
func deadTCPAddr(t *testing.T) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	host, port := splitHostPort(t, ln.Addr().String())
	ln.Close()
	return host, port
}

// В эталонном наборе один и тот же DoT-апстрим записан строкой на каждую
// ру-зону -- восемь строк на один сервер. Без дедупликации падение ОДНОГО
// сервера давало восемь провалов из пятнадцати и немедленный FAIL на всём
// парке. Проба обязана идти по различным адресам, а не по строкам.
func TestDNS_DeadHostRepeatedByZonesDoesNotFail(t *testing.T) {
	server, stop := startMockUDPDNS(t, [4]byte{1, 2, 3, 4})
	defer stop()
	liveHost, livePort := splitHostPort(t, server)
	deadHost, deadPort := deadTCPAddr(t)

	var eps []keenetic.DNSEndpoint
	for _, zone := range []string{"", "ru", "su", "xn--p1ai", "xn--80adxhks", "xn--d1acj3b", "xn--p1acf", "tatar"} {
		eps = append(eps, keenetic.DNSEndpoint{Type: "dot", Host: deadHost, Port: deadPort, Zone: zone})
	}
	eps = append(eps, keenetic.DNSEndpoint{Type: "plain", Host: liveHost, Port: livePort})

	chk := DNS{
		Endpoints:       eps,
		TestDomain:      "example.com",
		IfaceDialFn:     func(_ string) *net.Dialer { return &net.Dialer{} },
		PerProbeTimeout: 500 * time.Millisecond,
	}
	got := chk.Run(context.Background(), Deps{})
	if got.Status != "ok" {
		t.Fatalf("падение одного сервера, записанного восемью зонными строками, не должно ронять проверку: %+v", got)
	}
	if got.Details["endpoints"] != 2 {
		t.Errorf("endpoints=%v, хотим 2 различных адреса вместо 9 строк", got.Details["endpoints"])
	}
	if got.Details["failed_count"] != 1 {
		t.Errorf("failed_count=%v, хотим 1 (один упавший сервер, а не восемь строк)", got.Details["failed_count"])
	}
}

// Обратный случай: упали все различные апстримы -- это настоящий отказ
// резолвинга, и он обязан давать FAIL без порога из конфига.
func TestDNS_AllDistinctHostsDownFails(t *testing.T) {
	deadHost1, deadPort1 := deadTCPAddr(t)
	deadHost2, deadPort2 := deadTCPAddr(t)

	var eps []keenetic.DNSEndpoint
	for _, zone := range []string{"", "ru", "su", "tatar"} {
		eps = append(eps, keenetic.DNSEndpoint{Type: "dot", Host: deadHost1, Port: deadPort1, Zone: zone})
	}
	eps = append(eps, keenetic.DNSEndpoint{Type: "dot", Host: deadHost2, Port: deadPort2})

	chk := DNS{
		Endpoints:       eps,
		TestDomain:      "example.com",
		PerProbeTimeout: 500 * time.Millisecond,
	}
	got := chk.Run(context.Background(), Deps{})
	if got.Status != "fail" {
		t.Fatalf("все различные апстримы недоступны -- обязан быть fail: %+v", got)
	}
	if got.Details["failed_count"] != 2 || got.Details["endpoints"] != 2 {
		t.Errorf("endpoints=%v failed_count=%v, хотим 2 и 2", got.Details["endpoints"], got.Details["failed_count"])
	}
}

// Порог считается там, где число различных апстримов уже известно: формула
// external_reach max(2, (N*2+2)/3). При 15 различных адресах это 10, поэтому
// девять упавших -- ещё не отказ резолвинга, а прежний порог из конфига (2)
// объявил бы тревогу по всему парку.
func TestDNS_ThresholdScalesWithDistinctEndpointCount(t *testing.T) {
	var eps []keenetic.DNSEndpoint
	for i := 0; i < 9; i++ {
		deadHost, deadPort := deadTCPAddr(t)
		eps = append(eps, keenetic.DNSEndpoint{Type: "dot", Host: deadHost, Port: deadPort})
	}
	for i := 0; i < 6; i++ {
		server, stop := startMockUDPDNS(t, [4]byte{1, 2, 3, 4})
		defer stop()
		host, port := splitHostPort(t, server)
		eps = append(eps, keenetic.DNSEndpoint{Type: "plain", Host: host, Port: port})
	}

	chk := DNS{
		Endpoints:       eps,
		TestDomain:      "example.com",
		IfaceDialFn:     func(_ string) *net.Dialer { return &net.Dialer{} },
		PerProbeTimeout: 500 * time.Millisecond,
	}
	got := chk.Run(context.Background(), Deps{})
	if got.Details["endpoints"] != 15 || got.Details["failed_count"] != 9 {
		t.Fatalf("endpoints=%v failed_count=%v, хотим 15 и 9: %+v",
			got.Details["endpoints"], got.Details["failed_count"], got.Details)
	}
	if got.Status != "ok" {
		t.Fatalf("9 провалов из 15 при пороге max(2,(15*2+2)/3)=10 -- это ещё не отказ резолвинга: %+v", got)
	}
}

// Потолок порога: нижний предел 2 не может быть больше самого числа
// апстримов. Роутер с единственным резолвером -- обычное дело, и без потолка
// его мёртвый резолвер не дал бы тревоги НИКОГДА: порог 2 при одной пробе
// недостижим. Тревога обязана остаться возможной при любом числе апстримов.
func TestDNS_SingleDeadResolverStillFails(t *testing.T) {
	deadHost, deadPort := deadTCPAddr(t)

	chk := DNS{
		Endpoints: []keenetic.DNSEndpoint{
			{Type: "dot", Host: deadHost, Port: deadPort},
		},
		TestDomain:      "example.com",
		PerProbeTimeout: 500 * time.Millisecond,
		// FailThreshold не задан: порог считает сама проверка.
	}
	got := chk.Run(context.Background(), Deps{})
	if got.Details["endpoints"] != 1 || got.Details["failed_count"] != 1 {
		t.Fatalf("endpoints=%v failed_count=%v, хотим 1 и 1: %+v",
			got.Details["endpoints"], got.Details["failed_count"], got.Details)
	}
	if got.Status != "fail" {
		t.Fatalf("единственный мёртвый резолвер обязан давать тревогу, иначе она умолкает навсегда: %+v", got)
	}
}

// Порог, заданный оператором в конфиге, сильнее вычисленного: он доезжает до
// проверки через buildDNSCheck и обязан побеждать формулу. Здесь вычисленный
// порог был бы max(2,(2*2+2)/3)=2 и одного провала не хватило бы, а явная
// единица делает тревогу из того же прогона.
func TestDNS_ExplicitThresholdBeatsComputed(t *testing.T) {
	server, stop := startMockUDPDNS(t, [4]byte{1, 2, 3, 4})
	defer stop()
	liveHost, livePort := splitHostPort(t, server)
	deadHost, deadPort := deadTCPAddr(t)

	chk := DNS{
		Endpoints: []keenetic.DNSEndpoint{
			{Type: "dot", Host: deadHost, Port: deadPort},
			{Type: "plain", Host: liveHost, Port: livePort},
		},
		TestDomain:      "example.com",
		FailThreshold:   1, // явно заданный оператором
		IfaceDialFn:     func(_ string) *net.Dialer { return &net.Dialer{} },
		PerProbeTimeout: 500 * time.Millisecond,
	}
	got := chk.Run(context.Background(), Deps{})
	if got.Details["endpoints"] != 2 || got.Details["failed_count"] != 1 {
		t.Fatalf("endpoints=%v failed_count=%v, хотим 2 и 1: %+v",
			got.Details["endpoints"], got.Details["failed_count"], got.Details)
	}
	if got.Status != "fail" {
		t.Fatalf("явный порог 1 обязан побеждать вычисленный 2: %+v", got)
	}
}

func TestDNS_NoEndpoints_ReturnsOK(t *testing.T) {
	chk := DNS{Endpoints: nil, TestDomain: "example.com", FailThreshold: 1}
	got := chk.Run(context.Background(), Deps{})
	if got.Status != "ok" {
		t.Fatalf("expected ok on empty endpoints, got %+v", got)
	}
	if got.Details["endpoints"] != 0 {
		t.Fatalf("details: %+v", got.Details)
	}
}

func TestDNS_RefreshesDiscoveredEndpointsOnEachRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := r.URL.Query().Get("dns")
		query, _ := base64.RawURLEncoding.DecodeString(raw)
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(buildDoHResponse(t, query, dnsmessage.RCodeSuccess, [4]byte{1, 2, 3, 4}, true))
	}))
	defer srv.Close()

	calls := 0
	chk := DNS{
		EndpointProvider: func(context.Context) ([]keenetic.DNSEndpoint, error) {
			calls++
			return []keenetic.DNSEndpoint{{Type: "doh", URL: srv.URL}}, nil
		},
		TestDomain:    "example.com",
		FailThreshold: 1,
		HTTPClient:    srv.Client(),
	}

	for i := 0; i < 2; i++ {
		got := chk.Run(context.Background(), Deps{})
		if got.Status != "ok" {
			t.Fatalf("run %d got %+v", i+1, got)
		}
	}
	if calls != 2 {
		t.Fatalf("endpoint provider calls = %d, want 2", calls)
	}
}

func TestDNS_RefreshesIfaceMapOnEachRun(t *testing.T) {
	server, stop := startMockUDPDNS(t, [4]byte{1, 2, 3, 4})
	defer stop()
	host, port := splitHostPort(t, server)

	var dialedIface string
	chk := DNS{
		Endpoints: []keenetic.DNSEndpoint{
			{Type: "plain", Host: host, Port: port, NDMSName: "Wireguard5"},
		},
		TestDomain:    "example.com",
		FailThreshold: 1,
		IfaceDialFn: func(iface string) *net.Dialer {
			dialedIface = iface
			return &net.Dialer{}
		},
		IfaceMap: map[string]string{"Wireguard5": "stale0"},
		IfaceMapProvider: func(context.Context) (map[string]string, error) {
			return map[string]string{"Wireguard5": "nwg5"}, nil
		},
	}

	got := chk.Run(context.Background(), Deps{})
	if got.Status != "ok" {
		t.Fatalf("got %+v", got)
	}
	if dialedIface != "nwg5" {
		t.Fatalf("dialed iface = %q, want refreshed nwg5", dialedIface)
	}
}

func TestDNS_SkipsNDMSEndpointWhenRefreshedIfaceMapDoesNotContainTunnel(t *testing.T) {
	server, stop := startMockUDPDNS(t, [4]byte{1, 2, 3, 4})
	defer stop()
	host, port := splitHostPort(t, server)

	chk := DNS{
		Endpoints: []keenetic.DNSEndpoint{
			{Type: "plain", Host: host, Port: port, NDMSName: "Wireguard5"},
			{Type: "plain", Host: "127.0.0.1", Port: 1, NDMSName: "Wireguard1"},
		},
		TestDomain:      "example.com",
		FailThreshold:   1,
		PerProbeTimeout: 100 * time.Millisecond,
		IfaceDialFn:     func(_ string) *net.Dialer { return &net.Dialer{} },
		IfaceMapProvider: func(context.Context) (map[string]string, error) {
			return map[string]string{"Wireguard5": "nwg5"}, nil
		},
	}

	got := chk.Run(context.Background(), Deps{})
	if got.Status != "ok" {
		t.Fatalf("stale missing NDMS endpoint should be skipped, got %+v", got)
	}
	if got.Details["skipped_count"] != 1 {
		t.Fatalf("skipped_count=%v details=%+v", got.Details["skipped_count"], got.Details)
	}
}

func splitHostPort(t *testing.T, hp string) (string, int) {
	t.Helper()
	host, portStr, err := net.SplitHostPort(hp)
	if err != nil {
		t.Fatalf("SplitHostPort %q: %v", hp, err)
	}
	var port int
	for _, c := range portStr {
		port = port*10 + int(c-'0')
	}
	return host, port
}

// startSlowMockUDPDNS behaves like startMockUDPDNS but delays every reply by
// `delay`, replying to each incoming query on its own goroutine so the
// server itself never serializes concurrently-arriving queries — the only
// thing that can serialize probes is the DNS check's OWN client-side logic.
// Simulates a resolver that is merely slow, not down.
func startSlowMockUDPDNS(t *testing.T, answerIP [4]byte, delay time.Duration) (string, func()) {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	stop := make(chan struct{})
	go func() {
		buf := make([]byte, 4096)
		for {
			select {
			case <-stop:
				return
			default:
			}
			conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
			n, raddr, err := conn.ReadFromUDP(buf)
			if err != nil {
				continue
			}
			query := append([]byte(nil), buf[:n]...)
			go func(query []byte, raddr *net.UDPAddr) {
				select {
				case <-time.After(delay):
				case <-stop:
					return
				}
				var msg dnsmessage.Message
				if err := msg.Unpack(query); err != nil {
					return
				}
				resp := dnsmessage.Message{
					Header: dnsmessage.Header{
						ID:            msg.Header.ID,
						Response:      true,
						Authoritative: true,
					},
					Questions: msg.Questions,
					Answers: []dnsmessage.Resource{{
						Header: dnsmessage.ResourceHeader{
							Name:  msg.Questions[0].Name,
							Type:  dnsmessage.TypeA,
							Class: dnsmessage.ClassINET,
							TTL:   60,
						},
						Body: &dnsmessage.AResource{A: answerIP},
					}},
				}
				out, _ := resp.Pack()
				_, _ = conn.WriteToUDP(out, raddr)
			}(query, raddr)
		}
	}()
	return conn.LocalAddr().String(), func() { close(stop); conn.Close() }
}

// startBlackholeUDP returns a UDP endpoint that accepts queries but never
// replies, simulating a completely unresponsive resolver — used to force
// ProbePlainDNS to block until a deadline fires (the parent ctx's, in
// TestDNS_CanceledProbe_YieldsInconclusiveNotFailure below).
func startBlackholeUDP(t *testing.T) (string, func()) {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	stop := make(chan struct{})
	go func() {
		buf := make([]byte, 4096)
		for {
			select {
			case <-stop:
				return
			default:
			}
			conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
			_, _, _ = conn.ReadFromUDP(buf)
			// never reply
		}
	}()
	return conn.LocalAddr().String(), func() { close(stop); conn.Close() }
}

// TestDNS_ConcurrentProbing_CompletesWithinTightBudget is the Task A2 "(a)"
// test: a slow-but-not-down resolver, probed on 2 endpoints x (1
// reachability + 3 RKN domains) queries. Sequential worst case is
// 2*4*delay = 1.6s; the ctx budget below (1.2s) is comfortably under that,
// so this can only pass if endpoints AND RKN domains are actually probed
// concurrently rather than in the old sequential loop.
func TestDNS_ConcurrentProbing_CompletesWithinTightBudget(t *testing.T) {
	const delay = 250 * time.Millisecond
	srv1, stop1 := startSlowMockUDPDNS(t, [4]byte{1, 2, 3, 4}, delay)
	defer stop1()
	srv2, stop2 := startSlowMockUDPDNS(t, [4]byte{1, 2, 3, 5}, delay)
	defer stop2()
	host1, port1 := splitHostPort(t, srv1)
	host2, port2 := splitHostPort(t, srv2)

	chk := DNS{
		Endpoints: []keenetic.DNSEndpoint{
			{Type: "plain", Host: host1, Port: port1},
			{Type: "plain", Host: host2, Port: port2},
		},
		TestDomain:      "example.com",
		FailThreshold:   1,
		IfaceDialFn:     func(_ string) *net.Dialer { return &net.Dialer{} },
		PerProbeTimeout: 2 * time.Second,
		RKNTestDomains:  []string{"rutracker.org", "lostfilm.tv", "linkedin.com"},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()

	start := time.Now()
	got := chk.Run(ctx, Deps{})
	elapsed := time.Since(start)

	if elapsed > 1000*time.Millisecond {
		t.Fatalf("Run took %v; expected concurrent probing to finish well under the 1.2s budget (sequential worst case is 1.6s)", elapsed)
	}
	if got.Status != "ok" {
		t.Fatalf("expected ok, got %+v", got)
	}
	if got.Details["failed_count"] != 0 {
		t.Fatalf("expected no failures, got details=%+v", got.Details)
	}
	if got.Details["skipped_count"] != 0 {
		t.Fatalf("expected nothing skipped/inconclusive within budget, got details=%+v", got.Details)
	}
	if got.Details["rkn_probed"] != 2 || got.Details["rkn_suspect"] != 0 {
		t.Fatalf("expected both endpoints fully RKN-probed and clean, got details=%+v", got.Details)
	}
}

// TestDNS_CanceledProbe_YieldsInconclusiveNotFailure is the Task A2 "(b)"
// test: the parent ctx expires while a probe is blocked waiting on an
// unresponsive resolver. That must be classified as inconclusive/skipped,
// NOT counted toward failed_count or turned into a check failure.
func TestDNS_CanceledProbe_YieldsInconclusiveNotFailure(t *testing.T) {
	server, stop := startBlackholeUDP(t)
	defer stop()
	host, port := splitHostPort(t, server)

	chk := DNS{
		Endpoints: []keenetic.DNSEndpoint{
			{Type: "plain", Host: host, Port: port},
		},
		TestDomain:    "example.com",
		FailThreshold: 1,
		IfaceDialFn:   func(_ string) *net.Dialer { return &net.Dialer{} },
		// Deliberately much longer than the ctx budget below, so the OUTER
		// ctx — not this probe's own per-probe timeout — is what cuts the
		// probe short.
		PerProbeTimeout: 2 * time.Second,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	got := chk.Run(ctx, Deps{})
	// CHK-02: единственный адрес не опрошен -- «не проверено», не «ok».
	if got.Status != "ok" || got.Details["unverified"] != true {
		t.Fatalf("a canceled/timed-out probe must be inconclusive (ok+unverified), not a check failure; got %+v", got)
	}
	if got.Details["failed_count"] != 0 {
		t.Fatalf("canceled probe must not increment failed_count, got details=%+v", got.Details)
	}
	if got.Details["skipped_count"] != 1 {
		t.Fatalf("canceled probe should be recorded as skipped/inconclusive (skipped_count=1), got details=%+v", got.Details)
	}
}

// TestDNS_RKNSpoofedAnswers_StillFails is the Task A2 "(c)" regression guard:
// every query (reachability AND all RKN-test domains) gets answered with a
// spoof IP, mirroring what RU ISPs return for RKN-blocked domains.
// Reachability must still succeed (the resolver DID answer); the RKN layer
// must still catch the spoofing and fail the check — parallelizing the
// per-domain probes must not weaken real detection.
func TestDNS_RKNSpoofedAnswers_StillFails(t *testing.T) {
	server, stop := startMockUDPDNS(t, [4]byte{0, 0, 0, 0})
	defer stop()
	host, port := splitHostPort(t, server)

	chk := DNS{
		Endpoints: []keenetic.DNSEndpoint{
			{Type: "plain", Host: host, Port: port},
		},
		TestDomain:     "example.com",
		FailThreshold:  1,
		IfaceDialFn:    func(_ string) *net.Dialer { return &net.Dialer{} },
		RKNTestDomains: []string{"rutracker.org", "lostfilm.tv", "linkedin.com"},
	}

	got := chk.Run(context.Background(), Deps{})
	if got.Status != "fail" {
		t.Fatalf("expected fail: all RKN-test domains returned a spoof IP, got %+v", got)
	}
	if got.Details["rkn_probed"] != 1 || got.Details["rkn_suspect"] != 1 {
		t.Fatalf("expected rkn_probed=1 rkn_suspect=1, got details=%+v", got.Details)
	}
	if got.Details["failed_count"] != 0 {
		t.Fatalf("endpoint itself is reachable (answers, just spoofed) — failed_count must stay 0, got details=%+v", got.Details)
	}
}

// TestProbeInconclusive documents and pins the classification rule at the
// center of Task A2: checking err alone is NOT enough. ProbePlainDNS/ProbeDoH
// each enforce PerProbeTimeout via their own internally-derived child
// context, so an ordinary "this resolver never answered" failure produces
// the exact same context.DeadlineExceeded shape as an outer cancellation
// would. The only reliable signal is the state of the ctx the probe was
// actually handed.
func TestProbeInconclusive(t *testing.T) {
	genuineErr := errors.New("connection refused")
	// Shape produced by a probe's OWN PerProbeTimeout firing — unrelated to
	// the outer ctx's state.
	innerTimeoutErr := fmt.Errorf("read: %w", context.DeadlineExceeded)

	t.Run("nil error is never inconclusive", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if probeInconclusive(ctx, nil) {
			t.Fatal("nil error must not be inconclusive")
		}
	})

	t.Run("healthy outer ctx: genuine error counts", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if probeInconclusive(ctx, genuineErr) {
			t.Fatal("genuine error under a healthy ctx must count as a real failure")
		}
	})

	t.Run("healthy outer ctx: inner-timeout-shaped error still counts", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if probeInconclusive(ctx, innerTimeoutErr) {
			t.Fatal("a context.DeadlineExceeded-shaped error must NOT be inconclusive when the outer ctx is still healthy — it means the probe's OWN PerProbeTimeout fired, a genuine reachability failure")
		}
	})

	t.Run("outer ctx canceled: any error is inconclusive", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if !probeInconclusive(ctx, genuineErr) {
			t.Fatal("any error after the outer ctx is canceled must be inconclusive")
		}
	})

	t.Run("outer ctx deadline-exceeded: any error is inconclusive", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Millisecond)
		defer cancel()
		time.Sleep(5 * time.Millisecond)
		if !probeInconclusive(ctx, genuineErr) {
			t.Fatal("any error after the outer ctx deadline has passed must be inconclusive")
		}
	})
}

// pastDeadlineCtx -- контекст, у которого дедлайн уже позади, а Err() ещё
// молчит. Это ровно та гонка, что ловилась в CI: сокет вернул «i/o timeout»
// на дедлайне, а ctx не успел признаться, что он Done.
type pastDeadlineCtx struct {
	context.Context
	deadline time.Time
}

func (c pastDeadlineCtx) Deadline() (time.Time, bool) { return c.deadline, true }
func (c pastDeadlineCtx) Err() error                  { return nil }

func TestProbeInconclusive_DeadlinePassedButCtxNotYetDone(t *testing.T) {
	ctx := pastDeadlineCtx{Context: context.Background(), deadline: time.Now().Add(-time.Millisecond)}
	err := errors.New("read udp 127.0.0.1:1->127.0.0.1:2: i/o timeout")
	if !probeInconclusive(ctx, err) {
		t.Fatal("исчерпанный бюджет проверки не должен выглядеть как отказ резолвера")
	}
	// Ошибки нет -- значит и говорить не о чем, даже за дедлайном.
	if probeInconclusive(ctx, nil) {
		t.Fatal("успешный зонд не бывает неубедительным")
	}
}

// Дедлайн ещё впереди -- ошибка принадлежит цели, а не нам.
func TestProbeInconclusive_BeforeDeadlineStillCounts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if probeInconclusive(ctx, errors.New("connection refused")) {
		t.Fatal("живой бюджет: отказ резолвера обязан считаться отказом")
	}
}

// CHK-02: проверка, которая ничего не проверила, не говорит «ok». Живой
// роутер 27.09 слал dns=ok с {"discovery_error":"ndmc show running-config:
// exit status 1","endpoints":0}. Уходит ok + details.unverified: бэкенд
// принимает только ok|fail, а новый пропускает такое мимо FSM («не проверено»).
func TestDNS_DiscoveryErrorWithNothingToProbeIsUnverified(t *testing.T) {
	chk := DNS{
		TestDomain: "example.com",
		EndpointProvider: func(context.Context) ([]keenetic.DNSEndpoint, error) {
			return nil, errors.New("ndmc show running-config: exit status 1")
		},
	}
	got := chk.Run(context.Background(), Deps{})
	if got.Status != "ok" || got.Details["unverified"] != true {
		t.Fatalf("want ok+unverified when discovery failed and nothing was probed: %+v", got)
	}
	if got.Details["discovery_error"] == nil {
		t.Fatalf("discovery_error lost: %+v", got.Details)
	}
}

// CHK-02: порог считался от всех адресов, включая пропущенные. Один реально
// опрошенный и мёртвый резолвер при двух пропущенных давал «ok».
func TestDNS_ThresholdCountsOnlyProbedEndpoints(t *testing.T) {
	deadHost, deadPort := deadTCPAddr(t)
	chk := DNS{
		Endpoints: []keenetic.DNSEndpoint{
			{Type: "dot", Host: deadHost, Port: deadPort},
			{Type: "plain", Host: "198.51.100.11", Port: 53, NDMSName: "Wireguard1"},
			{Type: "plain", Host: "198.51.100.12", Port: 53, NDMSName: "Wireguard2"},
		},
		TestDomain:      "example.com",
		PerProbeTimeout: 500 * time.Millisecond,
		IfaceDialFn:     func(_ string) *net.Dialer { return &net.Dialer{} },
		IfaceMapProvider: func(context.Context) (map[string]string, error) {
			return map[string]string{}, nil // оба туннельных апстрима пропускаются
		},
	}
	got := chk.Run(context.Background(), Deps{})
	if got.Details["skipped_count"] != 2 || got.Details["failed_count"] != 1 {
		t.Fatalf("setup: skipped=%v failed=%v", got.Details["skipped_count"], got.Details["failed_count"])
	}
	if got.Status != "fail" {
		t.Fatalf("the only probed resolver is dead, want fail: %+v", got)
	}
}

func TestDNS_AllEndpointsSkippedIsUnverified(t *testing.T) {
	chk := DNS{
		Endpoints: []keenetic.DNSEndpoint{
			{Type: "plain", Host: "198.51.100.11", Port: 53, NDMSName: "Wireguard1"},
		},
		TestDomain: "example.com",
		IfaceMapProvider: func(context.Context) (map[string]string, error) {
			return map[string]string{}, nil
		},
	}
	got := chk.Run(context.Background(), Deps{})
	if got.Status != "ok" || got.Details["unverified"] != true {
		t.Fatalf("want ok+unverified when every endpoint was skipped: %+v", got)
	}
}

func TestDNS_RKNOperationalFailureDoesNotProveSpoofing(t *testing.T) {
	for _, mode := range []string{"http_failure", "empty_answer", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				pkt, _ := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
				var q dnsmessage.Message
				if err := q.Unpack(pkt); err != nil {
					t.Error(err)
					return
				}
				basic := q.Questions[0].Name.String() == "example.com."
				if !basic && mode == "timeout" {
					time.Sleep(60 * time.Millisecond)
				}
				if !basic && mode == "http_failure" {
					w.WriteHeader(503)
					return
				}
				_, _ = w.Write(buildDoHResponse(t, pkt, dnsmessage.RCodeSuccess, [4]byte{198, 51, 100, 10}, basic))
			}))
			defer srv.Close()
			got := (DNS{Endpoints: []keenetic.DNSEndpoint{{Type: "doh", URL: srv.URL}}, TestDomain: "example.com", RKNTestDomains: DefaultRKNTestDomains, PerProbeTimeout: 30 * time.Millisecond}).Run(context.Background(), Deps{})
			if got.Status != "ok" || got.Details["rkn_suspect"] != 0 || got.Details["rkn_probed"] != 0 {
				t.Fatalf("operational failure mislabeled spoofing: %+v", got)
			}
		})
	}
}

type dnsTestTransport func(*http.Request) (*http.Response, error)

func (f dnsTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestDNS_RKNMixedReachableVerdicts(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wantStatus string
		unverified bool
	}{
		{name: "inconclusive", wantStatus: "ok", unverified: true},
		{name: "clean", wantStatus: "ok"},
		{name: "suspect", wantStatus: "fail"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: dnsTestTransport(func(req *http.Request) (*http.Response, error) {
				query, _ := base64.RawURLEncoding.DecodeString(req.URL.Query().Get("dns"))
				var pkt dnsmessage.Message
				if err := pkt.Unpack(query); err != nil {
					return nil, err
				}
				status := http.StatusOK
				ip := [4]byte{198, 51, 100, 10}
				if pkt.Questions[0].Name.String() != "example.com." {
					switch {
					case req.URL.Host == "first.example.com", tc.name == "suspect":
						ip = [4]byte{}
					case tc.name == "inconclusive":
						status = http.StatusServiceUnavailable
					}
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(buildDoHResponse(t, query, dnsmessage.RCodeSuccess, ip, true)))}, nil
			})}
			checker := DNS{
				Endpoints: []keenetic.DNSEndpoint{
					{Type: "doh", URL: "https://first.example.com/dns-query"},
					{Type: "doh", URL: "https://second.example.com/dns-query"},
				},
				TestDomain: "example.com", RKNTestDomains: []string{"one.example.com", "two.example.com", "three.example.com"}, HTTPClient: client,
			}
			got := checker.Run(context.Background(), Deps{})
			unverified, _ := got.Details["unverified"].(bool)
			if got.Status != tc.wantStatus || unverified != tc.unverified || got.Details["failed_count"] != 0 {
				t.Fatalf("got %s (unverified=%v, %v); want %s (unverified=%v) with both resolvers reachable", got.Status, unverified, got.Details["error"], tc.wantStatus, tc.unverified)
			}
			if tc.unverified && (got.Details["rkn_probed"] != 1 || got.Details["rkn_suspect"] != 1) {
				t.Fatalf("should retain evidence for the one suspect upstream: %+v", got.Details)
			}
		})
	}
}

func TestDNS_ResolveIfaceMatchesLinuxIfaceName(t *testing.T) {
	var dialedIfaces []string
	chk := DNS{
		Endpoints: []keenetic.DNSEndpoint{
			{Type: "plain", Host: "127.0.0.1", Port: 1, NDMSName: "nwg4"},
			{Type: "plain", Host: "127.0.0.1", Port: 2, NDMSName: "nwg99"},
		},
		TestDomain:      "example.com",
		PerProbeTimeout: 100 * time.Millisecond,
		IfaceDialFn: func(iface string) *net.Dialer {
			dialedIfaces = append(dialedIfaces, iface)
			return &net.Dialer{}
		},
		IfaceMapProvider: func(context.Context) (map[string]string, error) {
			return map[string]string{"Wireguard4": "nwg4"}, nil
		},
	}
	got := chk.Run(context.Background(), Deps{})
	if len(dialedIfaces) != 1 || dialedIfaces[0] != "nwg4" {
		t.Fatalf("dialedIfaces = %v, want [nwg4]", dialedIfaces)
	}
	if got.Details["skipped_count"] != 1 {
		t.Fatalf("skipped_count = %v, want 1 (only nwg99 skipped)", got.Details["skipped_count"])
	}
}

func TestDNS_OpkgOverrideAndHRDNSStopped(t *testing.T) {
	t.Run("hrdns stopped fails even with endpoints", func(t *testing.T) {
		chk := DNS{
			Endpoints: []keenetic.DNSEndpoint{{Type: "plain", Host: "127.0.0.1", Port: 1}},
			EngineProvider: func(context.Context) DNSEngineInfo {
				return DNSEngineInfo{Engine: "hrdns", HRDNSRunning: false}
			},
		}
		got := chk.Run(context.Background(), Deps{})
		if got.Status != "fail" || got.Details["reason"] != "hrdns_not_running" || got.Details["hrdns_running"] != false {
			t.Fatalf("expected hrdns fail, got %+v", got)
		}
	})

	t.Run("override_other ok on ServerAnswered or nil", func(t *testing.T) {
		for _, probeErr := range []error{nil, &DNSReplyError{Prefix: "plain: ", RCode: dnsmessage.RCodeNameError}} {
			var gotServer, gotDomain string
			chk := DNS{
				TestDomain: "example.com",
				EngineProvider: func(context.Context) DNSEngineInfo {
					return DNSEngineInfo{Engine: "override_other"}
				},
				LocalProbe: func(_ context.Context, server, name string) error {
					gotServer, gotDomain = server, name
					return probeErr
				},
			}
			got := chk.Run(context.Background(), Deps{})
			if got.Status != "ok" || got.Details["engine"] != "override_other" || got.Details["local_ok"] != true {
				t.Fatalf("override_other ok expected, got %+v", got)
			}
			if gotServer != "127.0.0.1:53" || gotDomain != "example.com" {
				t.Fatalf("probed (%q, %q), want (127.0.0.1:53, example.com)", gotServer, gotDomain)
			}
		}
	})

	t.Run("override_other fail on local refusal/timeout", func(t *testing.T) {
		chk := DNS{
			TestDomain: "example.com",
			EngineProvider: func(context.Context) DNSEngineInfo {
				return DNSEngineInfo{Engine: "override_other"}
			},
			LocalProbe: func(context.Context, string, string) error {
				return errors.New("connection refused")
			},
		}
		got := chk.Run(context.Background(), Deps{})
		if got.Status != "fail" || got.Details["local_ok"] != false || got.Details["failed_count"] != 1 {
			t.Fatalf("override_other fail expected, got %+v", got)
		}
	})

	t.Run("override_other unverified on canceled ctx", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		chk := DNS{
			TestDomain: "example.com",
			EngineProvider: func(context.Context) DNSEngineInfo {
				return DNSEngineInfo{Engine: "override_other"}
			},
			LocalProbe: func(pctx context.Context, _ string, _ string) error {
				return pctx.Err()
			},
		}
		got := chk.Run(ctx, Deps{})
		if got.Status != "ok" || got.Details["unverified"] != true {
			t.Fatalf("override_other unverified expected, got %+v", got)
		}
	})
}

func TestDNS_DoTAndDoHBindToVPNInterface(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(buildDoHResponse(t, query, dnsmessage.RCodeSuccess, [4]byte{198, 51, 100, 10}, true))
	}))
	defer srv.Close()

	var mu sync.Mutex
	var dialedIfaces []string
	chk := DNS{
		Endpoints: []keenetic.DNSEndpoint{
			{Type: "dot", Host: "127.0.0.1", Port: 1, NDMSName: "Wireguard4"},
			{Type: "doh", URL: srv.URL + "/dns-query", NDMSName: "Wireguard4"},
		},
		TestDomain:      "example.com",
		RKNTestDomains:  []string{"one.example.com"},
		PerProbeTimeout: 300 * time.Millisecond,
		HTTPClient:      srv.Client(),
		IfaceDialFn: func(iface string) *net.Dialer {
			mu.Lock()
			dialedIfaces = append(dialedIfaces, iface)
			mu.Unlock()
			return &net.Dialer{Timeout: 200 * time.Millisecond}
		},
		IfaceMapProvider: func(context.Context) (map[string]string, error) {
			return map[string]string{"Wireguard4": "nwg4"}, nil
		},
	}
	got := chk.Run(context.Background(), Deps{})
	if len(dialedIfaces) < 3 {
		t.Fatalf("expected DoT reachability + DoH reachability + DoH RKN to use IfaceDialFn, got %v (details=%+v)", dialedIfaces, got.Details)
	}
	if !slices.Contains(dialedIfaces, "nwg4") {
		t.Fatalf("expected nwg4 in dialedIfaces, got %v", dialedIfaces)
	}
}
