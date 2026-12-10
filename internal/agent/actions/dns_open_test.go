package actions

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// fakeResolveExec отвечает на nslookup к dns-proxy роутера заранее заданным
// выводом. Именно ответ РОУТЕРА и важен: проверка отвечает на вопрос «что
// увидит человек за этим роутером», а не «что видит агент со своей машины».
type fakeResolveExec struct {
	out   string
	err   error
	calls []string
}

func (f *fakeResolveExec) exec(_ context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	return []byte(f.out), f.err
}

const nslookupOK = `Server:    127.0.0.1
Address 1: 127.0.0.1 localhost

Name:      gosuslugi.example.com
Address 1: 198.51.100.7
`

// Имя разрешается ЧЕРЕЗ dns-proxy самого роутера, а не через резолвер агента.
func TestDNSOpenResolvesThroughRouterProxy(t *testing.T) {
	f := &fakeResolveExec{out: nslookupOK}
	swapDial(t, func(string, string, time.Duration) (net.Conn, error) { return nil, errors.New("no net") })

	_, out := DNSOpen(context.Background(), f.exec, "gosuslugi.example.com")

	if len(f.calls) == 0 {
		t.Fatal("роутер не спрошен вовсе")
	}
	if !strings.Contains(f.calls[0], "127.0.0.1") {
		t.Errorf("имя разрешалось не через dns-proxy роутера: %q", f.calls[0])
	}
	if !strings.Contains(out, "198.51.100.7") {
		t.Errorf("в ответе нет адреса, который отдал роутер:\n%s", out)
	}
}

// Разные исходы -- разные статусы. «Имя не разрешилось» и «разрешилось, но сайт
// не открылся» -- разные состояния: первое чинится настройкой DNS, второе
// маршрутом или блокировкой. Слить их в одно значило бы послать человека чинить
// не то.
func TestDNSOpenSeparatesResolveFailureFromConnectFailure(t *testing.T) {
	swapDial(t, func(string, string, time.Duration) (net.Conn, error) { return nil, errors.New("timeout") })

	f := &fakeResolveExec{err: fmt.Errorf("nslookup: not found")}
	statusResolve, outResolve := DNSOpen(context.Background(), f.exec, "nowhere.example.com")

	f2 := &fakeResolveExec{out: nslookupOK}
	statusConnect, outConnect := DNSOpen(context.Background(), f2.exec, "gosuslugi.example.com")

	if statusResolve == statusConnect {
		t.Fatalf("оба исхода дали %q — человека пошлют чинить не то:\nимя: %s\nсоединение: %s",
			statusResolve, outResolve, outConnect)
	}
	if !strings.Contains(outResolve, "не разрешилось") {
		t.Errorf("не сказано, что дело в имени:\n%s", outResolve)
	}
	if !strings.Contains(outConnect, "198.51.100.7") || !strings.Contains(outConnect, "не открыл") {
		t.Errorf("не сказано, что имя разрешилось, а соединение не встало:\n%s", outConnect)
	}
}

// Удачный исход: имя разрешилось и сайт открылся.
func TestDNSOpenSaysOKWhenSiteAnswers(t *testing.T) {
	f := &fakeResolveExec{out: nslookupOK}
	swapDial(t, func(string, string, time.Duration) (net.Conn, error) { return fakeConn{}, nil })

	status, out := DNSOpen(context.Background(), f.exec, "gosuslugi.example.com")
	if status != "ok" {
		t.Fatalf("status = %q, хотим ok\n%s", status, out)
	}
	if !strings.Contains(out, "198.51.100.7") {
		t.Errorf("в ответе нет адреса:\n%s", out)
	}
}

func swapDial(t *testing.T, fn func(network, addr string, d time.Duration) (net.Conn, error)) {
	t.Helper()
	saved := dnsOpenDial
	dnsOpenDial = fn
	t.Cleanup(func() { dnsOpenDial = saved })
}

type fakeConn struct{ net.Conn }

func (fakeConn) Close() error { return nil }

func TestDNSOpen_RejectsUnspecifiedStubAndLeadingDash(t *testing.T) {
	dialCalled := false
	swapDial(t, func(string, string, time.Duration) (net.Conn, error) {
		dialCalled = true
		return fakeConn{}, nil
	})
	// 1. Spoofed 0.0.0.0 answer must NOT connect to 0.0.0.0:443 (router HTTPS).
	f := &fakeResolveExec{out: "Server: 127.0.0.1\nAddress 1: 127.0.0.1\n\nName: blocked.example\nAddress 1: 0.0.0.0\n"}
	st, out := DNSOpen(context.Background(), f.exec, "blocked.example")
	if dialCalled {
		t.Fatalf("must not dial 0.0.0.0:443; status=%s out=%s", st, out)
	}
	if st != "err" {
		t.Fatalf("expected status=err for 0.0.0.0 stub, got %q (%s)", st, out)
	}

	// 2. Leading dash must be rejected before invoking nslookup.
	fDash := &fakeResolveExec{}
	stDash, _ := DNSOpen(context.Background(), fDash.exec, "-type=txt")
	if stDash != "err" || len(fDash.calls) != 0 {
		t.Fatalf("expected leading dash rejected before nslookup, got st=%q calls=%v", stDash, fDash.calls)
	}
}

func TestDNSOpen_PrefersIPv4AndFallsBackAcrossAddresses(t *testing.T) {
	var dialed []string
	swapDial(t, func(_ string, addr string, _ time.Duration) (net.Conn, error) {
		dialed = append(dialed, addr)
		if addr == "198.51.100.10:443" {
			return nil, errors.New("connection refused")
		}
		return fakeConn{}, nil
	})
	// IPv6 listed first, then two IPv4 addresses (first fails, second succeeds).
	out := "Server: 127.0.0.1\nAddress 1: 127.0.0.1\n\nName: dual.example\n" +
		"Address 1: 2001:db8::1\n" +
		"Address 2: 198.51.100.10\n" +
		"Address 3: 198.51.100.20\n"
	f := &fakeResolveExec{out: out}
	st, msg := DNSOpen(context.Background(), f.exec, "dual.example")
	if st != "ok" || !strings.Contains(msg, "198.51.100.20") {
		t.Fatalf("expected ok on fallback IPv4 198.51.100.20, got st=%q msg=%q", st, msg)
	}
	if len(dialed) != 2 || dialed[0] != "198.51.100.10:443" || dialed[1] != "198.51.100.20:443" {
		t.Fatalf("expected IPv4 order without IPv6 first, got %v", dialed)
	}
}
