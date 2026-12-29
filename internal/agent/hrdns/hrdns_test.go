package hrdns

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestDetectorStatusAndProcDetection(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "hrdns.conf")
	init := filepath.Join(dir, "S09hrdns")
	bin := filepath.Join(dir, "hrdns")
	proc := filepath.Join(dir, "proc")
	if err := os.MkdirAll(filepath.Join(proc, "412"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proc, "412", "comm"), []byte("hrdns\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(conf, []byte("# empty\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(init, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte{}, 0o700); err != nil {
		t.Fatal(err)
	}

	d := &Detector{ConfigPath: conf, InitScript: init, BinaryPath: bin, ProcDir: proc}
	st := d.Status()
	if !st.Installed || !st.Running || !st.ConfigExists {
		t.Fatalf("status = %+v, want all true", st)
	}

	if err := os.WriteFile(filepath.Join(proc, "412", "comm"), []byte("other\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st = d.Status()
	if !st.Installed || st.Running || !st.ConfigExists {
		t.Fatalf("stopped status = %+v, want installed+config only", st)
	}
}

func TestParseConfigSplitRUForeignAndVPNGroups(t *testing.T) {
	dir := t.TempDir()
	ruList := filepath.Join(dir, "ru.list")
	if err := os.WriteFile(ruList, []byte("# Russian TLDs\nru\nsu\nxn--p1ai\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	incConf := filepath.Join(dir, "extra.conf")
	if err := os.WriteFile(incConf, []byte(`
server-https https://dns.google/dns-query -group ru -exclude-default-group
server 77.88.8.8 -group ru -exclude-default-group
`), 0o600); err != nil {
		t.Fatal(err)
	}
	mainConf := filepath.Join(dir, "hrdns.conf")
	if err := os.WriteFile(mainConf, []byte(`
# Default foreign servers
server-tls 1.1.1.1:853 -host-name cloudflare-dns.com
server-tls 1.0.0.1 -host-name cloudflare-dns.com

# RU group
server-tls common.dot.dns.yandex.net -group ru -exclude-default-group
conf-file extra.conf
domain-set -name ru-zones -file ru.list
nameserver /domain-set:ru-zones/ru

# VPN-scoped group (also excluded from default)
group-begin vpn
server-https https://cloudflare-dns.com/dns-query -exclude-default-group -interface nwg0
group-end
nameserver /youtube.com/vpn
domain-rules /openai.com/ -nameserver vpn

# Plain ISP server excluded from default (bootstrap only)
server 192.168.1.1 -bootstrap-dns -exclude-default-group
`), 0o600); err != nil {
		t.Fatal(err)
	}

	d := &Detector{ConfigPath: mainConf}
	parsed, err := d.ParseConfig()
	if err != nil {
		t.Fatalf("ParseConfig error: %v", err)
	}

	var globals, vpnBound, ruEps int
	var hasGoogleRU, hasYandexRU, hasCloudflareGlobal, hasVPNCloudflare, hasBootstrap bool
	for _, ep := range parsed.Endpoints {
		if ep.Host == "192.168.1.1" {
			hasBootstrap = true
		}
		if ep.Zone == "" && ep.NDMSName == "" {
			globals++
			if ep.Type == "dot" && ep.SNI == "cloudflare-dns.com" {
				hasCloudflareGlobal = true
			}
		} else if ep.Zone == "" && ep.NDMSName != "" {
			vpnBound++
			if ep.Type == "doh" && ep.URL == "https://cloudflare-dns.com/dns-query" && ep.NDMSName == "nwg0" {
				hasVPNCloudflare = true
			}
		} else if ep.Zone == "ru" {
			ruEps++
			if ep.Type == "doh" && ep.URL == "https://dns.google/dns-query" {
				hasGoogleRU = true
			}
			if ep.Type == "dot" && ep.Host == "common.dot.dns.yandex.net" {
				hasYandexRU = true
			}
		}
	}
	if hasBootstrap {
		t.Fatal("bootstrap-only server leaked into monitored endpoints")
	}
	if globals != 2 || !hasCloudflareGlobal {
		t.Fatalf("globals = %d (want 2 Cloudflare DoT), endpoints=%+v", globals, parsed.Endpoints)
	}
	if vpnBound != 1 || !hasVPNCloudflare {
		t.Fatalf("vpnBound = %d (want 1 VPN-bound Cloudflare DoH), endpoints=%+v", vpnBound, parsed.Endpoints)
	}
	if ruEps != 3 || !hasYandexRU || !hasGoogleRU {
		t.Fatalf("ruEps = %d (want 3: Yandex DoT + Yandex plain + Google DoH), endpoints=%+v", ruEps, parsed.Endpoints)
	}

	// Only "vpn" group should appear in GroupSummaries ("ru" is already covered by RU zones without interface bind).
	if len(parsed.Groups) != 1 {
		t.Fatalf("groups = %+v, want 1 (vpn)", parsed.Groups)
	}
	g := parsed.Groups[0]
	if g.Name != "vpn" || g.Interface != "nwg0" || g.Transport != "doh" || g.Domains != 2 || !slices.Equal(g.Providers, []string{"cloudflare"}) {
		t.Fatalf("vpn group = %+v", g)
	}
}

func TestParseConfigHandlesCyclesDeferredDomainSetAndTLSHostVerify(t *testing.T) {
	dir := t.TempDir()
	confA := filepath.Join(dir, "a.conf")
	confB := filepath.Join(dir, "b.conf")
	setFile := filepath.Join(dir, "ru-late.list")
	if err := os.WriteFile(setFile, []byte("ru\nxn--p1acf\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// confA includes confB, nameserver appears BEFORE domain-set declaration, uses -tls-host-verify.
	if err := os.WriteFile(confA, []byte(`
conf-file b.conf
server-tls 77.88.8.8 -tls-host-verify common.dot.dns.yandex.net -group ru -exclude-default-group
nameserver /domain-set:late-ru/ru
domain-set -name late-ru -file ru-late.list
`), 0o600); err != nil {
		t.Fatal(err)
	}
	// confB creates an include cycle back to confA.
	if err := os.WriteFile(confB, []byte("conf-file a.conf\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	parsed, err := (&Detector{ConfigPath: confA}).ParseConfig()
	if err != nil {
		t.Fatalf("cyclic conf-file should not fail: %v", err)
	}
	zones := map[string]string{}
	for _, ep := range parsed.Endpoints {
		if ep.Zone != "" {
			zones[ep.Zone] = ep.SNI
		}
	}
	if zones["ru"] != "common.dot.dns.yandex.net" || zones["xn--p1acf"] != "common.dot.dns.yandex.net" {
		t.Fatalf("deferred domain-set / -tls-host-verify zones = %#v", zones)
	}
}

func TestParseConfigExcludesBootstrapWithoutExcludeDefaultAndSupportsShortFlags(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "hrdns.conf")
	if err := os.WriteFile(conf, []byte(`
server 8.8.8.8 -bootstrap-dns
server 9.9.9.9 -b
server 1.1.1.1 -bootstrap-dns -group bootstrap
server-https https://dns.yandex.ru/dns-query
server-https https://cloudflare-dns.com/dns-query -e -g g1 -if nwg4 -hn cloudflare-dns.com
nameserver /openai.com/g1
`), 0o600); err != nil {
		t.Fatal(err)
	}

	parsed, err := (&Detector{ConfigPath: conf}).ParseConfig()
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if len(parsed.Endpoints) != 2 ||
		parsed.Endpoints[0].URL != "https://dns.yandex.ru/dns-query" ||
		parsed.Endpoints[1].URL != "https://cloudflare-dns.com/dns-query" ||
		parsed.Endpoints[1].NDMSName != "nwg4" {
		t.Fatalf("endpoints = %+v, want default Yandex DoH + VPN-bound g1 DoH without bootstrap servers", parsed.Endpoints)
	}
	if !slices.Contains(parsed.Warnings, "foreign_plain_bootstrap") {
		t.Fatalf("expected foreign_plain_bootstrap warning, got %+v", parsed.Warnings)
	}
	if len(parsed.Groups) != 1 {
		t.Fatalf("groups = %+v, want 1 group (g1)", parsed.Groups)
	}
	g := parsed.Groups[0]
	if g.Name != "g1" || g.Interface != "nwg4" || g.Transport != "doh" || g.Domains != 1 || !slices.Equal(g.Providers, []string{"cloudflare"}) {
		t.Fatalf("group = %+v, want g1 over nwg4", g)
	}
}

func TestParseConfigHRNeoTargetMultiIfaceAndWarnings(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "hrdns.conf")
	if err := os.WriteFile(conf, []byte(`
force-qtype-SOA 65
rr-ttl-max 60
server 8.8.8.8 -bootstrap-dns
server-https https://dns.adguard-dns.com/dns-query
server-https https://1.1.1.1/dns-query -e -g r1 -if nwg1
server-https https://8.8.8.8/dns-query -e -g r1 -if nwg0
hrneo-target HydraRoute r1
`), 0o600); err != nil {
		t.Fatal(err)
	}
	parsed, err := (&Detector{ConfigPath: conf}).ParseConfig()
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if len(parsed.Groups) != 1 {
		t.Fatalf("groups = %+v, want 1", parsed.Groups)
	}
	g := parsed.Groups[0]
	if g.HRNeoTarget != "HydraRoute" {
		t.Fatalf("HRNeoTarget = %q, want HydraRoute", g.HRNeoTarget)
	}
	if !slices.Equal(g.Interfaces, []string{"nwg0", "nwg1"}) {
		t.Fatalf("Interfaces = %+v, want [nwg0 nwg1]", g.Interfaces)
	}
	for _, want := range []string{"adguard_upstream", "force_qtype_soa_65", "foreign_plain_bootstrap", "rr_ttl_max_low"} {
		if !slices.Contains(parsed.Warnings, want) {
			t.Fatalf("missing warning %q in %+v", want, parsed.Warnings)
		}
	}
}
