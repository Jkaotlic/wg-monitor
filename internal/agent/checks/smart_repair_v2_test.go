package checks

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
	"github.com/Jkaotlic/wg-monitor/internal/agent/keenetic"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func TestIsHostnameTarget(t *testing.T) {
	cases := map[string]bool{
		"common.dot.dns.yandex.net:853":    true,
		"https://dns.yandex.net/dns-query": true,
		"77.88.8.8:853":                    false,
		"https://77.88.8.8/dns-query":      false,
		"[2a02:6b8::feed:0ff]:853":         false,
		"":                                 false,
	}
	for in, want := range cases {
		if got := isHostnameTarget(in); got != want {
			t.Errorf("isHostnameTarget(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestDNSCheck_EmitsHygieneWarnings(t *testing.T) {
	c := DNS{
		Endpoints:       []keenetic.DNSEndpoint{{Type: "plain", Host: "127.0.0.1", Port: 1}},
		PerProbeTimeout: 50 * time.Millisecond,
	}
	got := c.Run(context.Background(), Deps{})
	ws, _ := got.Details["dns_warnings"].([]string)
	found := false
	for _, w := range ws {
		if w == "plain_udp_only" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected plain_udp_only in dns_warnings, got %v", got.Details["dns_warnings"])
	}
}

func TestAnnotateKernelUnsupported_NoClientSafe(t *testing.T) {
	checks := []wire.Check{{Name: "tunnel_awg10", Status: "fail", Details: map[string]any{}}}
	annotateKernelUnsupported(context.Background(), checks, []awgmgr.Tunnel{{ID: "awg10", Enabled: true, Backend: "kernel", Status: "disabled"}}, nil)
	if _, ok := checks[0].Details["kernel_backend_unsupported"]; ok {
		t.Fatal("should not annotate without client")
	}
}

func TestAnnotateKernelUnsupported_OS5NativeWG(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/system/info" {
			_, _ = w.Write([]byte(`{"success":true,"data":{"activeBackend":"nativewg","isOS5":true,"kernelModuleLoaded":false,"kernelModuleExists":false}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	c := awgmgr.New(srv.URL)
	checks := []wire.Check{{Name: "tunnel_awg10", Status: "fail", Details: map[string]any{}}}
	annotateKernelUnsupported(context.Background(), checks, []awgmgr.Tunnel{{ID: "awg10", Enabled: true, Backend: "kernel", Status: "disabled"}}, c)
	if checks[0].Details["kernel_backend_unsupported"] != true {
		t.Fatalf("expected kernel_backend_unsupported=true, got %+v", checks[0].Details)
	}
	if checks[0].Details["recommended_backend"] != "nativewg" {
		t.Fatalf("expected recommended_backend=nativewg, got %+v", checks[0].Details)
	}
}
