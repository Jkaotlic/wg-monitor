package backend

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func TestMiniappRouterUnstickAccessAndSummary(t *testing.T) {
	env := autorepairEnv(t)
	now := time.Now().UTC()
	if _, err := env.d.SQL().Exec(db.InsertUnstickEventSQL, db.UnstickEventArgs(env.ownedID, wire.UnstickEvent{
		ID: "u1", TunnelID: "awg50", TunnelName: "Основной", From: "broken", Result: "gave_up", Error: "restart failed", At: now.Add(-10 * time.Minute),
	})...); err != nil {
		t.Fatal(err)
	}

	// Stranger is denied with 404.
	rec := env.do(t, 777777, http.MethodGet, "/v1/miniapp/routers/{id}/unstick", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("stranger code=%d, want 404", rec.Code)
	}

	// Owner receives 7-day summary with error detail.
	rec = env.do(t, cabOwner, http.MethodGet, "/v1/miniapp/routers/{id}/unstick?days=7", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("owner code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp miniappUnstickResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Days != 7 || resp.Total != 1 || resp.GaveUp != 1 {
		t.Fatalf("unexpected summary: %+v", resp)
	}
	if len(resp.TopErrors) != 1 || resp.TopErrors[0].Error != "restart failed" {
		t.Fatalf("unexpected top errors: %+v", resp.TopErrors)
	}
	if len(resp.Recent) != 1 || resp.Recent[0].Error != "restart failed" {
		t.Fatalf("unexpected recent: %+v", resp.Recent)
	}
}
