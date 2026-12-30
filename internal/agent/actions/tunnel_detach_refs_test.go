package actions

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
)

func TestTunnelDetachRefsJSON_SwitchDefaultAndRemoveOrphanOutbound(t *testing.T) {
	activeTag := "awg-awg10"
	var deletedTags []string
	var toggled []string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tunnels/all", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
			{"id":"awg10","name":"old","interfaceName":"opkgtun10","status":"disabled","enabled":true,"defaultRoute":true},
			{"id":"awg50","name":"new","interfaceName":"nwg0","status":"running","enabled":true,"defaultRoute":false}
		]}}`))
	})
	mux.HandleFunc("/api/settings/get", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"data":    map[string]any{"download": map[string]string{"routeKind": "awg", "routeTag": activeTag}},
		})
	})
	mux.HandleFunc("/api/settings/update", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Download struct {
				RouteTag string `json:"routeTag"`
			} `json:"download"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		activeTag = body.Download.RouteTag
		_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
	})
	mux.HandleFunc("/api/control/toggle-default-route", func(w http.ResponseWriter, r *http.Request) {
		toggled = append(toggled, r.URL.Query().Get("id"))
		_, _ = w.Write([]byte(`{"success":true}`))
	})
	mux.HandleFunc("/api/singbox/router/status", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":{"enabled":false,"active":false}}`))
	})
	mux.HandleFunc("/api/singbox/awg-outbounds/tags", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":[
			{"tag":"awg-awg10","iface":"opkgtun10","kind":"managed"},
			{"tag":"awg-awg50","iface":"nwg0","kind":"managed"}
		]}`))
	})
	mux.HandleFunc("/api/singbox/awg-outbounds/delete", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Tag string `json:"tag"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		deletedTags = append(deletedTags, body.Tag)
		_, _ = w.Write([]byte(`{"success":true}`))
	})
	mux.HandleFunc("/api/routing/refresh", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	out, err := TunnelDetachRefsJSON(context.Background(), awgmgr.New(srv.URL), TunnelDetachRefsRequest{
		TunnelID:               "awg10",
		NewDefaultTunnelID:     "awg50",
		RemoveSingboxOutbounds: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var res tunnelDetachRefsResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("bad JSON: %v\n%s", err, out)
	}
	if res.DefaultSwitchedTo != "awg50" || activeTag != "awg-awg50" {
		t.Fatalf("default not switched: res=%+v activeTag=%q", res, activeTag)
	}
	if !slices.Equal(toggled, []string{"awg50"}) {
		t.Fatalf("toggled = %v, want [awg50]", toggled)
	}
	if !slices.Equal(deletedTags, []string{"awg-awg10"}) || !slices.Equal(res.RemovedSingboxTags, []string{"awg-awg10"}) {
		t.Fatalf("deletedTags=%v res=%+v", deletedTags, res)
	}
}

func TestTunnelDetachRefsJSON_RefusesWhenSingboxActive(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tunnels/all", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[{"id":"awg10","interfaceName":"opkgtun10","status":"disabled"}]}}`))
	})
	mux.HandleFunc("/api/settings/get", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
	})
	mux.HandleFunc("/api/singbox/router/status", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":{"enabled":true,"active":true}}`))
	})
	mux.HandleFunc("/api/singbox/awg-outbounds/delete", func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("must not delete singbox outbound when singbox router is active")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	_, err := TunnelDetachRefsJSON(context.Background(), awgmgr.New(srv.URL), TunnelDetachRefsRequest{
		TunnelID:               "awg10",
		RemoveSingboxOutbounds: true,
	})
	if err == nil || !strings.Contains(err.Error(), "sing-box router is active") {
		t.Fatalf("expected active sing-box refusal, got %v", err)
	}
}

func TestTunnelDetachRefsJSON_FallsBackToIfaceDownloadRoute(t *testing.T) {
	routeKind := "awg"
	routeTag := "awg-awg10"
	var deleted []string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tunnels/all", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
			{"id":"awg10","name":"old","interfaceName":"opkgtun10","status":"disabled","enabled":true,"defaultRoute":true},
			{"id":"awg50","name":"new","interfaceName":"nwg0","status":"running","enabled":true,"defaultRoute":true}
		]}}`))
	})
	mux.HandleFunc("/api/settings/get", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"data":    map[string]any{"download": map[string]string{"routeKind": routeKind, "routeTag": routeTag}},
		})
	})
	mux.HandleFunc("/api/settings/update", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Download struct {
				RouteKind string `json:"routeKind"`
				RouteTag  string `json:"routeTag"`
			} `json:"download"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Download.RouteKind == "awg" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":true,"message":"selected outbound \"awg-awg50\" kind \"awg\" is unavailable for download transport","code":"INVALID_DOWNLOAD_ROUTE"}`))
			return
		}
		routeKind = body.Download.RouteKind
		routeTag = body.Download.RouteTag
		_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
	})
	mux.HandleFunc("/api/singbox/router/status", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":{"enabled":false,"active":false}}`))
	})
	mux.HandleFunc("/api/singbox/awg-outbounds/tags", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":[{"tag":"awg-awg10","iface":"opkgtun10","kind":"managed"}]}`))
	})
	mux.HandleFunc("/api/singbox/awg-outbounds/delete", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Tag string `json:"tag"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if routeTag == body.Tag {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":true,"message":"awg outbound is referenced"}`))
			return
		}
		deleted = append(deleted, body.Tag)
		_, _ = w.Write([]byte(`{"success":true}`))
	})
	mux.HandleFunc("/api/routing/refresh", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	out, err := TunnelDetachRefsJSON(context.Background(), awgmgr.New(srv.URL), TunnelDetachRefsRequest{
		TunnelID:               "awg10",
		NewDefaultTunnelID:     "awg50",
		RemoveSingboxOutbounds: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if routeKind != "iface" || routeTag != "nwg0" {
		t.Fatalf("download route = %s/%s, want iface/nwg0", routeKind, routeTag)
	}
	if !slices.Equal(deleted, []string{"awg-awg10"}) {
		t.Fatalf("deleted = %v, want [awg-awg10] (out=%s)", deleted, out)
	}
}
