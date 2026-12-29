package backend

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
)

type miniappUnstickResp struct {
	Days       int                    `json:"days"`
	Total      int                    `json:"total"`
	Restarted  int                    `json:"restarted"`
	GaveUp     int                    `json:"gave_up"`
	TopTunnels []db.UnstickTunnelStat `json:"top_tunnels"`
	TopErrors  []db.UnstickErrorStat  `json:"top_errors"`
	Recent     []db.UnstickEventRow   `json:"recent"`
}

func miniappRouterUnstickHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tg, _ := miniappUserFromContext(r.Context())
		routerID, ok := parseMiniappRouterID(r)
		if !ok || !miniappRouterAllowed(d, tg, routerID) {
			writeJSONError(w, http.StatusNotFound, "not_found", "router not found")
			return
		}
		if d.DB == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "db_not_configured", "db not configured")
			return
		}
		days := 7
		if raw := r.URL.Query().Get("days"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				days = n
			}
		}
		if days < 1 {
			days = 1
		}
		if days > 30 {
			days = 30
		}
		since := time.Now().UTC().Add(-time.Duration(days) * 24 * time.Hour)
		sum, err := d.DB.UnstickEvents().SummarySince(routerID, since, 20)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "unstick summary failed")
			return
		}
		resp := miniappUnstickResp{
			Days:       days,
			Total:      sum.Total,
			Restarted:  sum.Restarted,
			GaveUp:     sum.GaveUp,
			TopTunnels: sum.TopTunnels,
			TopErrors:  sum.TopErrors,
			Recent:     sum.Recent,
		}
		if resp.TopTunnels == nil {
			resp.TopTunnels = []db.UnstickTunnelStat{}
		}
		if resp.TopErrors == nil {
			resp.TopErrors = []db.UnstickErrorStat{}
		}
		if resp.Recent == nil {
			resp.Recent = []db.UnstickEventRow{}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(resp)
	}
}
