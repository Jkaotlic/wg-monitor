package agent

import (
	"testing"

	"github.com/Jkaotlic/wg-monitor/internal/agent/checks"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func TestMaintenanceCheck_ExternalReachRequirement(t *testing.T) {
	baseChecks := []wire.Check{
		{Name: "dns", Status: "ok"},
		{Name: "awg_manager", Status: "ok"},
		{Name: "tunnels", Status: "ok"},
	}

	got := maintenanceCheck(baseChecks, false)
	if got.Status != maintenanceVerified {
		t.Fatalf("without external_reach configured: status=%q want=%q", got.Status, maintenanceVerified)
	}

	gotReq := maintenanceCheck(baseChecks, true)
	if gotReq.Status != maintenanceUnknown {
		t.Fatalf("with external_reach configured but absent: status=%q want=%q", gotReq.Status, maintenanceUnknown)
	}

	withExt := append(append([]wire.Check(nil), baseChecks...), wire.Check{Name: "external_reach", Status: "ok"})
	if got := maintenanceCheck(withExt, true); got.Status != maintenanceVerified {
		t.Fatalf("with external_reach present and ok: status=%q want=%q", got.Status, maintenanceVerified)
	}
}

func TestReporter_HasCheck(t *testing.T) {
	r := &Reporter{checks: []checks.Check{checks.ExternalReachCheck{}}}
	if !r.hasCheck("external_reach") {
		t.Fatal("expected hasCheck(external_reach) == true")
	}
	if r.hasCheck("dns") {
		t.Fatal("expected hasCheck(dns) == false")
	}
}
