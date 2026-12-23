package backend

import (
	"testing"

	"github.com/Jkaotlic/wg-monitor/internal/backend/awg3panel"
)

func TestMiniappTunnelExecutedRules_StoppedHRNeo(t *testing.T) {
	tun := &miniappTunnel{
		TunnelID:     "opkgtun12",
		RunState:     "running",
		RoutesDNS:    3,
		RoutesDNSHR:  3,
		RoutesStatic: 0,
		RoutesClient: 0,
	}
	if got := miniappTunnelExecutedRules(tun, miniappHydraDetails{Running: true}); got != 3 {
		t.Fatalf("running hrneo: got %d, want 3", got)
	}
	if got := miniappTunnelExecutedRules(tun, miniappHydraDetails{Running: false}); got != 0 {
		t.Fatalf("stopped hrneo: got %d, want 0", got)
	}
	if bypass, _ := miniappBypassByRules([]miniappTunnel{*tun}, miniappHydraDetails{Running: false}); bypass {
		t.Fatal("stopped hrneo with only HR DNS rules must not report bypass active")
	}
	if carriers, _ := bypassLeakCarriers([]miniappTunnel{*tun}, miniappHydraDetails{Running: false}); len(carriers) != 0 {
		t.Fatalf("stopped hrneo must not produce bypassLeakCarriers: %+v", carriers)
	}
	if got := miniappTunnelExecutedRules(tun, miniappHydraDetails{Running: false, Unverified: true}); got != 3 {
		t.Fatalf("unverified hrneo: got %d, want 3 (must not drop rules on unknown status)", got)
	}
}

func TestMiniappAwg3KindCode_Conflict(t *testing.T) {
	if got := miniappAwg3KindCode(awg3panel.KindConflict); got != "awg3_state_conflict" {
		t.Fatalf("got %q, want awg3_state_conflict", got)
	}
	if txt := miniappCabinetErrorText("awg3_state_conflict"); txt == miniappCabinetErrorText(errCodeInternal) {
		t.Fatalf("missing user-facing text for awg3_state_conflict")
	}
}
