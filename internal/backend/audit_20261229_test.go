package backend

import (
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func TestDeriveStatusEvidence_IncludesClientAndPolicyRoutes(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	ts := now.Format(time.RFC3339)
	tunnels := []miniappTunnel{
		{TunnelID: "awg51", Status: "ok", RunState: "running", AwgmConn: "connected", TS: ts, RoutesClient: 3},
	}
	alive := true
	traffic := miniappTraffic{
		Mode:            miniappTrafficSplit,
		CarrierTunnelID: "awg51",
		CarrierAlive:    &alive,
		CarrierBasis:    miniappCarrierPolicy,
	}
	ev := deriveStatusEvidence(tunnels, traffic, now)
	if ev.AffectedRoutes != 3 {
		t.Fatalf("AffectedRoutes = %d, want 3 (client routes)", ev.AffectedRoutes)
	}

	tunnels[0].RoutesClient = 0
	checks := map[string]db.EventRow{
		"hydraroute": {
			Status:      "ok",
			TS:          now,
			DetailsJSON: `{"policies":[{"name":"HydraRoute","active_tunnel_id":"awg51","dns":17}]}`,
		},
	}
	ev2 := deriveStatusEvidenceFromChecks(tunnels, traffic, checks, now)
	if ev2.AffectedRoutes != 17 {
		t.Fatalf("AffectedRoutes from policy = %d, want 17", ev2.AffectedRoutes)
	}
}

func TestIsLegacyPingCheckDisabledFalseFail_RejectsNegativeAge(t *testing.T) {
	c := wire.Check{
		Name:   "tunnel_awg10",
		Status: "fail",
		Details: map[string]any{
			"status":            "running",
			"enabled":           true,
			"ping_check_status": "disabled",
			"handshake_age_sec": -10,
			"error":             "pingCheck=fail",
		},
	}
	if isLegacyPingCheckDisabledFalseFail(c) {
		t.Fatal("negative handshake_age_sec must not be treated as healthy")
	}
}

func TestMiniappTunnelFromEvent_ExposesBackendAndAWGVersion(t *testing.T) {
	row := db.EventRow{
		CheckName:   "tunnel_awg51",
		Status:      "ok",
		TS:          time.Now().UTC(),
		DetailsJSON: `{"tunnel_id":"awg51","tunnel_name":"main","tunnel_type":"awg","backend":"nativewg","awg_version":"3.1","status":"running"}`,
	}
	got, ok := miniappTunnelFromEvent(row)
	if !ok {
		t.Fatal("expected tunnel parsed")
	}
	if got.Backend != "nativewg" || got.AWGVersion != "3.1" {
		t.Fatalf("Backend=%q AWGVersion=%q, want nativewg / 3.1", got.Backend, got.AWGVersion)
	}
}
