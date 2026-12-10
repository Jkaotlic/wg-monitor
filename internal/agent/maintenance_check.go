package agent

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

const (
	maintenanceVerified = "verified"
	maintenanceDegraded = "degraded"
	maintenanceUnknown  = "unverified"
)

// VerifyMaintenance returns the verdict of a report collected after the work.
// A successful install remains distinct from degraded or unavailable checks.
func (r *Reporter) VerifyMaintenance(ctx context.Context) wire.MaintenanceVerification {
	started := time.Now()
	if err := r.ForceReport(ctx); err != nil {
		return wire.MaintenanceVerification{Status: maintenanceUnknown}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lastDeliveredStartAt.Before(started) {
		return wire.MaintenanceVerification{Status: maintenanceUnknown}
	}
	return r.lastMaintenanceCheck
}

func (r *Reporter) hasCheck(name string) bool {
	for _, c := range r.checks {
		if c != nil && c.Name() == name {
			return true
		}
	}
	return false
}

func maintenanceCheck(checks []wire.Check, requireExternalReach bool) wire.MaintenanceVerification {
	required := map[string]bool{"dns": false, "awg_manager": false, "tunnels": false}
	if requireExternalReach {
		required["external_reach"] = false
	}
	result := wire.MaintenanceVerification{Status: maintenanceVerified}
	for _, check := range checks {
		_, requiredName := required[check.Name]
		if !requiredName && check.Name != "hydraroute" && !strings.HasPrefix(check.Name, "tunnel_") {
			continue
		}
		unverified, _ := check.Details["unverified"].(bool)
		switch {
		case check.Status == "fail" && !unverified:
			result.Failed = append(result.Failed, check.Name)
		case check.Status == "ok" && !unverified:
			if requiredName {
				required[check.Name] = true
			}
		default:
			result.Status = maintenanceUnknown
		}
	}
	if len(result.Failed) > 0 {
		slices.Sort(result.Failed)
		result.Status = maintenanceDegraded
		return result
	}
	for _, ok := range required {
		if !ok {
			result.Status = maintenanceUnknown
			break
		}
	}
	return result
}
