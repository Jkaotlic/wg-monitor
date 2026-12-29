package alerts

import (
	"strings"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func TestFormatHardDNS_HRDNSNotRunning(t *testing.T) {
	got := FormatHard(HardArgs{
		Nickname:  "home",
		CheckName: "dns",
		HardSince: time.Now(),
		Check: wire.Check{
			Name:   "dns",
			Status: "fail",
			Details: map[string]any{
				"engine":        "hrdns",
				"hrdns_running": false,
				"reason":        "hrdns_not_running",
			},
		},
	})
	for _, want := range []string{"Что не работает:", "HydraRoute DNS (hrdns) не запущен", "S09hrdns"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
}

func TestWriteTunnelParams_NoDoubleAWGPrefix(t *testing.T) {
	got := FormatHard(HardArgs{
		Nickname:  "home",
		CheckName: "tunnel_awg10",
		HardSince: time.Now(),
		Check: wire.Check{
			Name:    "tunnel_awg10",
			Status:  "fail",
			Details: map[string]any{"backend": "nativewg", "awg_version": "awg3.1", "mtu": 1280},
		},
	})
	if strings.Contains(got, "AWG awg3.1") {
		t.Fatalf("double AWG prefix in %q", got)
	}
	if !strings.Contains(got, "awg3.1") {
		t.Fatalf("expected awg3.1 in %q", got)
	}
}

func TestAdviseTunnel_KernelBackendUnsupported(t *testing.T) {
	got := FormatHard(HardArgs{
		Nickname:  "home",
		CheckName: "tunnel_awg10",
		HardSince: time.Now(),
		Check: wire.Check{
			Name:    "tunnel_awg10",
			Status:  "fail",
			Details: map[string]any{"backend": "kernel", "kernel_backend_unsupported": true},
		},
	})
	if !strings.Contains(got, "После обновления прошивки этот тип VPN-туннеля больше не поддерживается") {
		t.Fatalf("missing kernel unsupported hint in:\n%s", got)
	}
	for _, bad := range []string{"kmod", "nativewg", "amneziawg.ko"} {
		if strings.Contains(strings.ToLower(got), bad) {
			t.Fatalf("forbidden jargon %q leaked in:\n%s", bad, got)
		}
	}
}

func TestAdviseDNS_HygieneWarnings(t *testing.T) {
	got := FormatHard(HardArgs{
		Nickname:  "home",
		CheckName: "dns",
		HardSince: time.Now(),
		Check: wire.Check{
			Name:    "dns",
			Status:  "fail",
			Details: map[string]any{"dns_warnings": []string{"dot_hostname_loop", "plain_udp_only"}},
		},
	})
	for _, want := range []string{"сам через себя", "без шифрования"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}

	gotRu := FormatHard(HardArgs{
		Nickname:  "home",
		CheckName: "dns_ru",
		HardSince: time.Now(),
		Check: wire.Check{
			Name:    "dns_ru",
			Status:  "fail",
			Details: map[string]any{"ru_upstreams": 1, "dns_warnings": []string{"single_ru_hostname_upstream"}},
		},
	})
	if !strings.Contains(gotRu, "второй запасной сервер по IP-адресу") {
		t.Fatalf("missing single_ru_hostname_upstream advice in:\n%s", gotRu)
	}
}

func TestAdviseTunnel_DefaultEgressBroken(t *testing.T) {
	got := FormatHard(HardArgs{
		Nickname:  "de4ddy",
		CheckName: "tunnel_awg10",
		HardSince: time.Now(),
		Check: wire.Check{
			Name:   "tunnel_awg10",
			Status: "fail",
			Details: map[string]any{
				"backend":               "kernel",
				"default_egress":        true,
				"default_egress_broken": true,
			},
		},
	})
	if !strings.Contains(got, "главным выходом роутера") {
		t.Fatalf("missing default_egress_broken advice in:\n%s", got)
	}
	for _, bad := range []string{"default_egress", "routeTag", "nativewg", "kmod"} {
		if strings.Contains(strings.ToLower(got), strings.ToLower(bad)) {
			t.Fatalf("forbidden jargon %q leaked in:\n%s", bad, got)
		}
	}
}
