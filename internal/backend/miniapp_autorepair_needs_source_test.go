package backend

import (
	"net/http"
	"testing"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func TestAutorepair_NeedsSourceFlagAndReissueReset(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg50", "Основной")

	// Enable with empty provider and policy.Reissue=true: server should clear
	// contradictory Reissue and report needs_source=true.
	rec := env.do(t, cabOwner, http.MethodPut, "/v1/miniapp/routers/{id}/tunnels/awg50/autorepair",
		`{"enabled":true,"provider":"","option":"","policy":{"failover":true,"restart":true,"reissue":true,"failback":true}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("put empty source code=%d body=%s", rec.Code, rec.Body.String())
	}
	resp := decodeAutorepair(t, rec.Body.Bytes())
	if !resp.Enabled || !resp.NeedsSource {
		t.Fatalf("expected enabled=true needs_source=true, got %+v", resp)
	}
	if resp.Policy.Reissue {
		t.Fatalf("expected contradictory policy.reissue cleared when provider is empty, got %+v", resp.Policy)
	}

	// Enable with HideMy.name option: needs_source must be false.
	rec = env.do(t, cabOwner, http.MethodPut, "/v1/miniapp/routers/{id}/tunnels/awg50/autorepair",
		`{"enabled":true,"provider":"hidemyname","option":"nl"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("put hidemyname code=%d body=%s", rec.Code, rec.Body.String())
	}
	resp = decodeAutorepair(t, rec.Body.Bytes())
	if !resp.Enabled || resp.NeedsSource {
		t.Fatalf("expected enabled=true needs_source=false, got %+v", resp)
	}

	// Direct legacy DB row with enabled=true and provider="" also reports needs_source=true.
	if err := env.d.TunnelRepairSettings().Put(db.TunnelRepairSetting{
		UserID: env.ownedID, TunnelID: "awg50", Enabled: true, TunnelName: "Основной",
		Policy: &wire.AutoRepairPolicy{Restart: true},
	}); err != nil {
		t.Fatal(err)
	}
	rec = env.do(t, cabOwner, http.MethodGet, "/v1/miniapp/routers/{id}/tunnels/awg50/autorepair", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("get code=%d body=%s", rec.Code, rec.Body.String())
	}
	resp = decodeAutorepair(t, rec.Body.Bytes())
	if !resp.NeedsSource {
		t.Fatalf("expected needs_source=true on legacy empty-provider row, got %+v", resp)
	}
}
