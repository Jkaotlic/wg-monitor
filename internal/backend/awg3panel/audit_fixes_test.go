package awg3panel

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestNewestNamedSkipsDisabledPeers(t *testing.T) {
	peers := []Peer{
		{ID: "old-on", Name: "wgmon-home", Enabled: true, CreatedAt: "2026-09-01T10:00:00Z"},
		{ID: "new-off", Name: "wgmon-home", Enabled: false, CreatedAt: "2026-12-01T10:00:00Z"},
	}
	got, ok := newestNamed(peers, "wgmon-home")
	if !ok || got.ID != "old-on" {
		t.Fatalf("newestNamed = (%+v, %v), want old-on", got, ok)
	}
	if _, ok := newestNamed([]Peer{{ID: "only-off", Name: "wgmon-home", Enabled: false, CreatedAt: "2026-12-01T10:00:00Z"}}, "wgmon-home"); ok {
		t.Fatal("disabled-only peer must not be reused")
	}
}

func TestClassifyStatusConflict(t *testing.T) {
	err := classifyStatus(reply{
		status: http.StatusConflict,
		ctype:  "application/json",
		body:   []byte(`{"error":"conf drift"}`),
	}, true)
	if KindOf(err) != KindConflict {
		t.Fatalf("KindOf = %q, want %q (%v)", KindOf(err), KindConflict, err)
	}
	var pe *Error
	if err == nil {
		t.Fatal("expected error")
	}
	if pe = err.(*Error); pe.Msg != "conf drift" {
		t.Fatalf("Msg = %q, want conf drift", pe.Msg)
	}
}

func TestSummaryDecodesWarnings(t *testing.T) {
	var s Summary
	raw := []byte(`{"interface":"awg0","peers_total":2,"mimicry_mismatch":"Jc mismatch","config_warnings":["warn-a"],"dpi_warnings":["warn-b"]}`)
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	if s.MimicryMismatch != "Jc mismatch" {
		t.Fatalf("MimicryMismatch = %q", s.MimicryMismatch)
	}
	if len(s.ConfigWarnings) != 1 || s.ConfigWarnings[0] != "warn-a" {
		t.Fatalf("ConfigWarnings = %#v", s.ConfigWarnings)
	}
	if len(s.DPIWarnings) != 1 || s.DPIWarnings[0] != "warn-b" {
		t.Fatalf("DPIWarnings = %#v", s.DPIWarnings)
	}
}
