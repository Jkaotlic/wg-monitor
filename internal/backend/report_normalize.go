package backend

import (
	"strings"

	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

const tunnelHandshakeHealthyMaxAgeSec = 180

func normalizeReportedCheck(c wire.Check) wire.Check {
	if isLegacyDNSIncompleteVerdict(c) {
		c.Status = "ok"
		c.Details = cloneDetails(c.Details)
		delete(c.Details, "error")
		c.Details["unverified"] = true
		c.Details["unverified_reason"] = "RKN verdict incomplete for reachable DNS endpoints"
		return c
	}
	if isDisabledTunnelReport(c) && c.Status != "ok" {
		c.Status = "ok"
		d := cloneDetails(c.Details)
		delete(d, "error")
		d["note"] = "tunnel disabled in config"
		c.Details = d
		return c
	}
	if !isLegacyPingCheckDisabledFalseFail(c) {
		return c
	}
	c.Status = "ok"
	d := cloneDetails(c.Details)
	delete(d, "error")
	d["note"] = "pingcheck disabled; tunnel healthy by handshake"
	c.Details = d
	return c
}

func isLegacyDNSIncompleteVerdict(c wire.Check) bool {
	// The old agent used this error only for suspected tampering. A separate
	// reachability failure must still be passed to the alert state machine.
	if c.Name != "dns" || c.Status != "fail" || !strings.HasPrefix(stringDetail(c.Details, "error"), "RKN block suspected — all ") {
		return false
	}
	total, totalOK := intDetail(c.Details, "endpoints")
	failed, failedOK := intDetail(c.Details, "failed_count")
	skipped, skippedOK := intDetail(c.Details, "skipped_count")
	probed, _ := intDetail(c.Details, "rkn_probed")
	suspect, _ := intDetail(c.Details, "rkn_suspect")
	return totalOK && failedOK && skippedOK && failed >= 0 && skipped >= 0 &&
		probed > 0 && suspect == probed && probed < total-failed-skipped
}

func isLegacyPingCheckDisabledFalseFail(c wire.Check) bool {
	if !strings.HasPrefix(c.Name, "tunnel_") || strings.ToLower(c.Status) != "fail" || c.Details == nil {
		return false
	}
	d := c.Details
	pc := strings.ToLower(strings.TrimSpace(stringDetail(d, "ping_check_status")))
	if pc != "disabled" && pc != "off" && pc != "inactive" {
		return false
	}
	if failCount, ok := intDetail(d, "ping_check_fail_count"); ok && failCount > 0 {
		return false
	}
	if status := strings.ToLower(strings.TrimSpace(stringDetail(d, "status"))); status != "" && status != "running" {
		return false
	}
	if enabled, ok := boolDetail(d, "enabled"); ok && !enabled {
		return false
	}
	if conflict, ok := boolDetail(d, "address_conflict"); ok && conflict {
		return false
	}
	// Провал активной пробы через туннель -- не ложный fail: удалённая сторона
	// отвечает на обмен ключами, а данные не идут, свежесть обмена тут ничего
	// не доказывает.
	if matrixOK, ok := boolDetail(d, "matrix_ok"); ok && !matrixOK {
		return false
	}
	age, ok := intDetail(d, "handshake_age_sec")
	return ok && age >= 0 && age <= tunnelHandshakeHealthyMaxAgeSec
}

func isDisabledTunnelOK(c wire.Check) bool {
	if !strings.HasPrefix(c.Name, "tunnel_") || strings.ToLower(strings.TrimSpace(c.Status)) != "ok" {
		return false
	}
	return isDisabledTunnelReport(c)
}

func isDisabledTunnelReport(c wire.Check) bool {
	if !strings.HasPrefix(c.Name, "tunnel_") || c.Details == nil {
		return false
	}
	enabled, ok := boolDetail(c.Details, "enabled")
	if ok && !enabled {
		return true
	}
	status := strings.ToLower(strings.TrimSpace(stringDetail(c.Details, "status")))
	if status == "disabled" || status == "stopped" {
		note := strings.ToLower(strings.TrimSpace(stringDetail(c.Details, "note")))
		if strings.Contains(note, "disabled") {
			return true
		}
	}
	return false
}

func cloneDetails(in map[string]any) map[string]any {
	out := make(map[string]any, len(in)+1)
	for k, v := range in {
		out[k] = v
	}
	return out
}

func stringDetail(d map[string]any, key string) string {
	if v, ok := d[key].(string); ok {
		return v
	}
	return ""
}

func boolDetail(d map[string]any, key string) (bool, bool) {
	switch v := d[key].(type) {
	case bool:
		return v, true
	default:
		return false, false
	}
}

func intDetail(d map[string]any, key string) (int, bool) {
	switch v := d[key].(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	case jsonNumber:
		i, err := v.Int64()
		return int(i), err == nil
	default:
		return 0, false
	}
}

type jsonNumber interface {
	Int64() (int64, error)
}
