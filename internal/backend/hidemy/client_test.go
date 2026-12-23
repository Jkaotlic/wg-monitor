package hidemy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientServerListFiltersWireGuardServers(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, hasWG := r.URL.Query()["wg"]
		if r.URL.Path != "/api/serverlist.php" || r.URL.Query().Get("out") != "js" || !hasWG {
			t.Fatalf("unexpected endpoint %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		buf, _ := io.ReadAll(r.Body)
		gotBody = string(buf)
		_, _ = w.Write([]byte(`[
			{"name_en":"Germany, Frankfurt","services":{"wg":{"ip":"198.51.100.10"}}},
			{"name_en":"No WireGuard","services":{}},
			{"name":"Netherlands","services":{"wg":{"ip":"198.51.100.20"}}}
		]`))
	}))
	defer srv.Close()

	c := New(srv.URL)
	servers, err := c.ServerList(context.Background(), "123456789012345")
	if err != nil {
		t.Fatal(err)
	}
	if gotBody != "code=123456789012345" {
		t.Fatalf("body = %q", gotBody)
	}
	if len(servers) != 2 {
		t.Fatalf("servers = %+v", servers)
	}
	if servers[0].Name != "Germany, Frankfurt" || servers[0].IP != "198.51.100.10" {
		t.Fatalf("server[0] = %+v", servers[0])
	}
	if servers[1].Name != "Netherlands" || servers[1].IP != "198.51.100.20" {
		t.Fatalf("server[1] = %+v", servers[1])
	}
}

func TestParseServerListAcceptsObjectMap(t *testing.T) {
	servers, err := parseServerList([]byte(`{
		"de1":{"name_en":"Germany","services":{"wg":{"ip":"198.51.100.10"}}},
		"nl1":{"name_en":"Netherlands","services":{"wg":{"ip":"198.51.100.20"}}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) != 2 {
		t.Fatalf("servers = %+v", servers)
	}
	if servers[0].Name != "Germany" || servers[1].Name != "Netherlands" {
		t.Fatalf("servers = %+v", servers)
	}
}

func TestParseServerListAcceptsEnvelope(t *testing.T) {
	servers, err := parseServerList([]byte(`{"data":[
		{"name_en":"Germany","services":{"wg":{"ip":"198.51.100.10"}}}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) != 1 || servers[0].Name != "Germany" {
		t.Fatalf("servers = %+v", servers)
	}
}

func TestClientDownloadAmneziaWG20Config(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/vpn_get_config_wg.php" {
			t.Fatalf("unexpected endpoint %s", r.URL.Path)
		}
		buf, _ := io.ReadAll(r.Body)
		gotBody = string(buf)
		_, _ = w.Write([]byte("[Interface]\nPrivateKey = x\n[Peer]\nPublicKey = y\nEndpoint = 198.51.100.10:51820\n"))
	}))
	defer srv.Close()

	c := New(srv.URL)
	conf, err := c.DownloadAmneziaWG20Config(context.Background(), "123456789012345", "198.51.100.10")
	if err != nil {
		t.Fatal(err)
	}
	if gotBody != "awg=4&code=123456789012345&server=198.51.100.10" {
		t.Fatalf("body = %q", gotBody)
	}
	if !strings.Contains(string(conf), "[Interface]") {
		t.Fatalf("conf = %q", string(conf))
	}
}

func TestClientRejectsBadAccessCodeShape(t *testing.T) {
	c := New("https://example.invalid")
	if _, err := c.ServerList(context.Background(), "abc"); err == nil {
		t.Fatal("expected bad code error")
	}
}

// Неверный, просроченный или «не VPN» код: сервис отвечает HTTP 200 со
// страницей-редиректом на /vpn/fail/ (сверено с боя 16.10). Это не конфиг и не
// «сервис не ответил» -- отказ по коду.
func TestDownloadConfigCodeRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html><head><meta http-equiv="refresh" content="0; url=/vpn/fail/"></head><body>Your code was not found or you have purchased a non-VPN code</body></html>`))
	}))
	defer srv.Close()
	_, err := New(srv.URL).DownloadAmneziaWG20Config(context.Background(), "1234567890", "198.51.100.1")
	if !errors.Is(err, ErrCodeRejected) {
		t.Fatalf("err = %v, want ErrCodeRejected", err)
	}
}

func TestNormalizeAccessCodeAndServerListRejected(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{" 1234-5678–9012—345 ", "123456789012345"},
		{"\ufeff12345\u200b67890\t12345\n", "123456789012345"},
		{"12345 67890", "1234567890"},
	}
	for _, tc := range cases {
		if got := NormalizeAccessCode(tc.in); got != tc.want {
			t.Fatalf("NormalizeAccessCode(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if !ValidAccessCode(tc.in) {
			t.Fatalf("ValidAccessCode(%q) = false, want true", tc.in)
		}
	}

	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf, _ := io.ReadAll(r.Body)
		gotBody = string(buf)
		_, _ = w.Write([]byte(`<html><meta http-equiv="refresh" content="0; url=/vpn/fail/"></html>`))
	}))
	defer srv.Close()

	_, err := New(srv.URL).ServerList(context.Background(), "\ufeff12345-67890\u200b 12345")
	if !errors.Is(err, ErrCodeRejected) {
		t.Fatalf("ServerList err = %v, want ErrCodeRejected", err)
	}
	if gotBody != "code=123456789012345" {
		t.Fatalf("ServerList body = %q, want normalized code", gotBody)
	}
}
