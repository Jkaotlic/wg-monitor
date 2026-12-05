package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAWGMPinStore_TOFUThenEnforce(t *testing.T) {
	store := &awgmPinStore{path: filepath.Join(t.TempDir(), "awgm_pins")}

	// First contact: accept and record (TOFU).
	if err := store.verify("awg.example", []byte("certA")); err != nil {
		t.Fatalf("first verify should TOFU-accept: %v", err)
	}
	// Same cert later: accept.
	if err := store.verify("awg.example", []byte("certA")); err != nil {
		t.Fatalf("matching cert should accept: %v", err)
	}
	// Different cert for the same host: reject (possible MITM).
	if err := store.verify("awg.example", []byte("certB")); err == nil {
		t.Fatal("changed cert for pinned host must be rejected")
	}
	// A different host pins independently.
	if err := store.verify("awg.other", []byte("certB")); err != nil {
		t.Fatalf("new host should TOFU-accept independently: %v", err)
	}
}

func TestAWGMPinStore_PersistsAcrossInstances(t *testing.T) {
	path := filepath.Join(t.TempDir(), "awgm_pins")
	first := &awgmPinStore{path: path}
	if err := first.verify("awg.example", []byte("certA")); err != nil {
		t.Fatalf("seed pin: %v", err)
	}
	// A fresh store reading the same file must enforce the recorded pin.
	second := &awgmPinStore{path: path}
	if err := second.verify("awg.example", []byte("certZ")); err == nil {
		t.Fatal("reloaded pin store must reject a changed cert")
	}
	if err := second.verify("awg.example", []byte("certA")); err != nil {
		t.Fatalf("reloaded pin store must accept the original cert: %v", err)
	}
}

func TestAWGMHost(t *testing.T) {
	cases := map[string]string{
		"https://awg.example/":       "awg.example",
		"https://AWG.Example:2222/x": "awg.example",
		"awg.example":                "awg.example",
	}
	for in, want := range cases {
		if got := awgmHost(in); got != want {
			t.Fatalf("awgmHost(%q)=%q, want %q", in, got, want)
		}
	}
}

func TestAWGMRelayTLSFingerprintUsesExistingPin(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("HOME", cache)
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("LOCALAPPDATA", cache)
	t.Setenv("AWGM_INSECURE_TLS", "1")
	const fingerprint = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := newAWGMPinStore().save(map[string]string{"panel.example.test": fingerprint}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ url, want string }{
		{"PANEL.example.test:8443/path", fingerprint},
		{"https://unset.example.test", ""},
		{"http://panel.example.test", ""},
	} {
		got, err := awgmRelayTLSFingerprint(tc.url)
		if err != nil || got != tc.want {
			t.Errorf("awgmRelayTLSFingerprint(%q) = %q, %v; want %q", tc.url, got, err, tc.want)
		}
	}
	t.Setenv("AWGM_INSECURE_TLS", "")
	if got, err := awgmRelayTLSFingerprint("https://panel.example.test"); got != "" || err != nil {
		t.Fatalf("normal TLS must use system CAs: got %q, %v", got, err)
	}
}

func TestAWGMRelayTLSFingerprintRejectsInvalidSavedPin(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("HOME", cache)
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("LOCALAPPDATA", cache)
	t.Setenv("AWGM_INSECURE_TLS", "1")
	if err := newAWGMPinStore().save(map[string]string{"panel.example.test": "sha256:" + strings.Repeat("z", 64)}); err != nil {
		t.Fatal(err)
	}
	if _, err := awgmRelayTLSFingerprint("https://panel.example.test"); err == nil {
		t.Fatal("malformed saved fingerprint must fail configuration")
	}
}
