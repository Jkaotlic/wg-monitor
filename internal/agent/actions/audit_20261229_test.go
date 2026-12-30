package actions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
)

func TestDNSReset_BlockedWhenFircActive(t *testing.T) {
	exec := func(_ context.Context, name string, args ...string) ([]byte, error) {
		return []byte("interface ISP\n!\ndns-proxy\n!\n"), nil
	}
	status, out, _ := DNSResetProbed(context.Background(), exec, DNSResetOpts{
		FircActive: func(context.Context) bool { return true },
	})
	if status != "err" || !strings.Contains(out, DNSOverrideActiveCode) || !strings.Contains(out, "AWGM Route") {
		t.Fatalf("expected firc block, got status=%q out=%q", status, out)
	}
}

func TestDNSReset_AllowWithFircProceedsAndStillBlocksOpkgOverride(t *testing.T) {
	execPlain := func(_ context.Context, name string, args ...string) ([]byte, error) {
		return []byte("interface ISP\n!\ndns-proxy\n  https upstream https://dns.yandex.net/dns-query domain ru\n!\n"), nil
	}
	status, out, _ := DNSResetProbed(context.Background(), execPlain, DNSResetOpts{
		DryRun:        true,
		AllowWithFirc: true,
		FircActive:    func(context.Context) bool { return true },
	})
	if status != "ok" {
		t.Fatalf("expected dry-run ok with AllowWithFirc, got status=%q out=%q", status, out)
	}

	execOverride := func(_ context.Context, name string, args ...string) ([]byte, error) {
		return []byte("opkg dns-override\n!\ndns-proxy\n!\n"), nil
	}
	status, out, _ = DNSResetProbed(context.Background(), execOverride, DNSResetOpts{
		DryRun:        true,
		AllowWithFirc: true,
		FircActive:    func(context.Context) bool { return true },
	})
	if status != "err" || !strings.Contains(out, DNSOverrideActiveCode) || strings.Contains(out, "AWGM Route") {
		t.Fatalf("opkg dns-override must remain blocked even with AllowWithFirc, got status=%q out=%q", status, out)
	}
}

func TestPreferredBackend_FallsBackToNativeWGOnOS5WithoutKmod(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/system/info" {
			_, _ = w.Write([]byte(`{"success":true,"data":{"activeBackend":"nativewg","isOS5":true,"kernelModuleLoaded":false,"kernelModuleExists":false}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	conf := []byte("[Interface]\nPrivateKey = k\nRandomTrailers = on\nContentPaddingAddition = 10-100\n[Peer]\nPublicKey = p\nEndpoint = 203.0.113.10:3478\n")
	got := preferredBackend(context.Background(), awgmgr.New(srv.URL), "", conf)
	if got != "nativewg" {
		t.Fatalf("preferredBackend = %q, want nativewg on OS5 without kmod", got)
	}
}

func TestShouldRecreateTunnelForBackend_TwoWay(t *testing.T) {
	if !shouldRecreateTunnelForBackend(awgmgr.Tunnel{Backend: "kernel"}, "nativewg") {
		t.Fatal("expected kernel -> nativewg recreate")
	}
	if !shouldRecreateTunnelForBackend(awgmgr.Tunnel{Backend: "nativewg"}, "kernel") {
		t.Fatal("expected nativewg -> kernel recreate")
	}
	if shouldRecreateTunnelForBackend(awgmgr.Tunnel{Backend: "nativewg"}, "nativewg") {
		t.Fatal("must not recreate when backend unchanged")
	}
}

func TestAWG3EtalonWarnings(t *testing.T) {
	conf := "[Interface]\nPrivateKey = k\nHeaderProtectionKey = hp\nS1 = 8\nS2 = 24\nS3 = 24\nS4 = 40\nRandomTrailers = on\n[Peer]\nPublicKey = p\nEndpoint = 203.0.113.10:3478\n"
	warns := awg3EtalonWarnings(conf)
	if len(warns) < 3 {
		t.Fatalf("expected warnings for missing CPA, S1<12 with HPK, S4>32; got %+v", warns)
	}
}

func TestUnholdBusybox_RefusesLowSpace(t *testing.T) {
	r := &OpkgRunner{
		LockPath: t.TempDir() + "/opkg.lock",
		Exec: func(_ context.Context, name string, args ...string) ([]byte, error) {
			switch name + " " + strings.Join(args, " ") {
			case "opkg flag user busybox":
				return []byte("ok"), nil
			case "opkg status busybox":
				return []byte("Package: busybox\nVersion: 1.38.0-4\nStatus: install user installed\n"), nil
			case "opkg update":
				return []byte("Updated list of available packages.\n"), nil
			case "df -k /opt":
				return []byte("Filesystem 1K-blocks Used Available Use% Mounted on\n/dev/ubi0_0 10000 9500 500 95% /opt\n"), nil
			case "opkg info busybox":
				return []byte("Package: busybox\nStatus: install user not-installed\nInstalled-Size: 600000\nSize: 300000\n"), nil
			case "opkg upgrade busybox":
				t.Fatal("opkg upgrade busybox must not run when /opt lacks space")
			}
			return nil, nil
		},
	}
	st, out := r.UnholdBusybox(context.Background())
	if st != "err" || !strings.Contains(out, "не хватит места") {
		t.Fatalf("expected low-space error, got status=%q out=%q", st, out)
	}
}

func TestParseOpkgCronLogTail_NotOKIsErr(t *testing.T) {
	_, st := parseOpkgCronLogTail("2026-12-29T00:00:00Z result was not ok")
	if st != "err" {
		t.Fatalf("expected err for 'not ok', got %q", st)
	}
	_, st = parseOpkgCronLogTail("2026-12-29T00:00:00Z status=ok")
	if st != "ok" {
		t.Fatalf("expected ok for 'status=ok', got %q", st)
	}
}

func TestIsMovableHRNeoFallthrough_EmptyNonNilRoutes(t *testing.T) {
	r := awgmgr.DNSRoute{
		ID:           "hr:ai",
		Backend:      "hydraroute",
		HRPolicyName: "HydraRoute",
		Routes:       []awgmgr.DNSRouteEntry{},
	}
	if !isMovableHRNeoFallthrough(r) {
		t.Fatal("empty non-nil routes slice must still count as movable HR-Neo fallthrough")
	}
}

func TestEstimatePkgInfoBytes_PrefersCandidateAndIncludesSize(t *testing.T) {
	info := `Package: hrneo
Version: 3.24.0-1
Status: install user installed
Installed-Size: 100000

Package: hrneo
Version: 4.0.0-36
Status: install user not-installed
Installed-Size: 500000
Size: 200000
`
	if got := estimatePkgInfoBytes(info); got != 700000 {
		t.Fatalf("estimatePkgInfoBytes = %d, want 700000", got)
	}
}

func TestDNSProxyRemovalCommand_IPv6Brackets(t *testing.T) {
	got, ok := dnsProxyRemovalCommand("tls upstream [2001:db8::1]")
	if !ok || got != "dns-proxy no tls upstream 2001:db8::1" {
		t.Fatalf("portless IPv6: got %q ok=%t", got, ok)
	}
	got, ok = dnsProxyRemovalCommand("tls upstream [2001:db8::1]:9999")
	if !ok || got != "dns-proxy no tls upstream [2001:db8::1]:9999" {
		t.Fatalf("non-default port IPv6: got %q ok=%t", got, ok)
	}
}

func TestSelfUpdateSwapScript_SetsEntwarePATH(t *testing.T) {
	script := selfUpdateSwapScript("/opt/bin/wg-monitor", "/opt/var/ok", "/opt/var/rej", true)
	if !strings.Contains(script, `/opt/bin:/opt/sbin:/usr/sbin:/usr/bin:/sbin:/bin`) {
		t.Fatal("selfUpdateSwapScript must export Entware PATH")
	}
}
