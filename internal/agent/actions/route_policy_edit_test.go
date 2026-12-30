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

func TestRoutePolicyEditJSON_RemoveDeadAndAddLive(t *testing.T) {
	chain := []awgmgr.AccessPolicyInterface{
		{Name: "OpkgTun12", Order: 0},
		{Name: "Wireguard0", Order: 1},
	}
	var calls []string
	mux := http.NewServeMux()
	writePolicies := func(w http.ResponseWriter) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"data":    []awgmgr.AccessPolicy{{Name: "HydraRoute", Interfaces: chain}},
		})
	}
	mux.HandleFunc("/api/access-policies", func(w http.ResponseWriter, r *http.Request) {
		writePolicies(w)
	})
	mux.HandleFunc("/api/routing/access-policies", func(w http.ResponseWriter, r *http.Request) {
		writePolicies(w)
	})
	mux.HandleFunc("/api/tunnels/all", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[
			{"id":"awg50","name":"Backup","interfaceName":"nwg0","ndmsName":"Wireguard0","enabled":true,"status":"running"},
			{"id":"awg51","name":"Main","interfaceName":"nwg1","ndmsName":"Wireguard1","enabled":true,"status":"running"}
		]}}`))
	})
	mux.HandleFunc("/api/routing/policy-interfaces", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":[
			{"name":"Wireguard0","up":true},
			{"name":"Wireguard1","up":true}
		]}`))
	})
	mux.HandleFunc("/api/access-policies/permit", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodDelete:
			name := r.URL.Query().Get("interface")
			calls = append(calls, "deny:"+name)
			chain = slices.DeleteFunc(slices.Clone(chain), func(it awgmgr.AccessPolicyInterface) bool {
				return strings.EqualFold(it.Name, name)
			})
			_, _ = w.Write([]byte(`{"success":true}`))
		case http.MethodPost:
			var body struct {
				Name      string `json:"name"`
				Interface string `json:"interface"`
				Order     int    `json:"order"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			calls = append(calls, "permit:"+body.Interface)
			if body.Order >= 2 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":true,"message":"invalid order"}`))
				return
			}
			chain = append(chain, awgmgr.AccessPolicyInterface{Name: body.Interface, Order: body.Order})
			_, _ = w.Write([]byte(`{"success":true}`))
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	out, err := RoutePolicyEditJSON(context.Background(), awgmgr.New(srv.URL), RoutePolicyEditRequest{
		PolicyName:   "HydraRoute",
		RemoveIfaces: []string{"OpkgTun12"},
		AddTunnelIDs: []string{"awg51"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var res routePolicyEditResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("bad JSON: %v\n%s", err, out)
	}
	if !slices.Equal(res.Removed, []string{"OpkgTun12"}) || !slices.Equal(res.Added, []string{"Wireguard1"}) {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !slices.Equal(res.Interfaces, []string{"Wireguard0", "Wireguard1"}) {
		t.Fatalf("final interfaces = %v, want [Wireguard0 Wireguard1]", res.Interfaces)
	}
	if !slices.Equal(calls, []string{"deny:OpkgTun12", "permit:Wireguard1"}) {
		t.Fatalf("calls = %v", calls)
	}
}

func TestRoutePolicyEditJSON_Validation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":[{"name":"HydraRoute","interfaces":[{"name":"Wireguard0","order":0}]}]}`))
	}))
	defer srv.Close()
	c := awgmgr.New(srv.URL)

	if _, err := RoutePolicyEditJSON(context.Background(), c, RoutePolicyEditRequest{
		PolicyName:   "NoSuchPolicy",
		RemoveIfaces: []string{"OpkgTun12"},
	}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected policy not found, got %v", err)
	}
	if _, err := RoutePolicyEditJSON(context.Background(), c, RoutePolicyEditRequest{
		PolicyName:   "HydraRoute",
		RemoveIfaces: []string{"bad;iface"},
	}); err == nil || !strings.Contains(err.Error(), "invalid interface") {
		t.Fatalf("expected invalid interface error, got %v", err)
	}
}
