package backend

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
)

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}

func contains(haystack, needle string) bool { return strings.Contains(haystack, needle) }

func TestMiniappTunnelFromEventProjectsWhitelistedFields(t *testing.T) {
	row := db.EventRow{
		CheckName:   "tunnel_awg12",
		Status:      "ok",
		TS:          time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC),
		DetailsJSON: `{"tunnel_id":"awg12","tunnel_name":"amst","status":"running","enabled":true,"handshake_age_sec":45,"ping_check_status":"alive","ping_check_last_latency_ms":12,"default_route_intent":true,"is_active_default":true,"active_default_known":true,"endpoint":"1.2.3.4:51820","address":"10.0.0.2/32","isp_interface":"ISP"}`,
	}

	got, ok := miniappTunnelFromEvent(row)
	if !ok {
		t.Fatal("tunnel_ row must project")
	}
	if got.TunnelID != "awg12" || got.Name != "amst" {
		t.Fatalf("identity: got %+v", got)
	}
	if got.HandshakeAgeSec == nil || *got.HandshakeAgeSec != 45 {
		t.Fatalf("handshake_age_sec not projected: %+v", got.HandshakeAgeSec)
	}
	if got.PingCheckStatus != "alive" || !got.IsActiveDefault || !got.ActiveDefaultKnown {
		t.Fatalf("state: got %+v", got)
	}
	if got.Enabled == nil || !*got.Enabled {
		t.Fatalf("enabled: details carried the key as true, got %+v", got.Enabled)
	}
}

// An agent that hasn't shipped the enabled key yet -- or a details blob that
// simply omits it -- must not be read as "disabled" or, worse, defaulted to
// "enabled" and presented as fact. Absence has to survive as nil.
func TestMiniappTunnelFromEventEnabledUnknownWhenKeyAbsent(t *testing.T) {
	row := db.EventRow{
		CheckName:   "tunnel_awg13",
		Status:      "ok",
		DetailsJSON: `{"tunnel_id":"awg13","tunnel_name":"riga"}`,
	}
	got, ok := miniappTunnelFromEvent(row)
	if !ok {
		t.Fatal("must project")
	}
	if got.Enabled != nil {
		t.Fatalf("enabled must be nil (unknown) when the details omit the key, got %v", *got.Enabled)
	}
}

// The mini app is read by owners and operators, not only the admin. Router
// topology must not ride along just because it happens to sit in the same
// details map.
func TestMiniappTunnelFromEventDropsTopology(t *testing.T) {
	row := db.EventRow{
		CheckName:   "tunnel_awg12",
		Status:      "ok",
		DetailsJSON: `{"tunnel_id":"awg12","endpoint":"1.2.3.4:51820","address":"10.0.0.2/32","isp_interface":"ISP","ndms_name":"Wireguard0","interface":"nwg3"}`,
	}
	got, ok := miniappTunnelFromEvent(row)
	if !ok {
		t.Fatal("must project")
	}
	blob := mustJSON(t, got)
	for _, leak := range []string{"1.2.3.4", "51820", "10.0.0.2", "ISP", "Wireguard0", "nwg3"} {
		if contains(blob, leak) {
			t.Fatalf("topology %q leaked into mini-app JSON: %s", leak, blob)
		}
	}
}

func TestMiniappTunnelFromEventIgnoresNonTunnelRows(t *testing.T) {
	for _, name := range []string{"dns", "external_reach", "hydraroute", "awg_manager", "tunnels"} {
		if _, ok := miniappTunnelFromEvent(db.EventRow{CheckName: name, Status: "ok"}); ok {
			t.Fatalf("%q is not a per-tunnel row", name)
		}
	}
}

// An agent older than Task 1 sends neither key. We must report "unknown",
// never fall back to default_route_intent -- on a two-default router that is
// a coin flip presented as fact.
func TestMiniappTunnelFromEventOldAgentEgressUnknown(t *testing.T) {
	row := db.EventRow{
		CheckName:   "tunnel_awg10",
		Status:      "ok",
		DetailsJSON: `{"tunnel_id":"awg10","tunnel_name":"nkt","default_route_intent":true}`,
	}
	got, ok := miniappTunnelFromEvent(row)
	if !ok {
		t.Fatal("must project")
	}
	if got.ActiveDefaultKnown {
		t.Fatal("old agent sends no active_default_known, want false")
	}
	if got.IsActiveDefault {
		t.Fatal("unknown egress must never be claimed as active")
	}
	if !got.DefaultRouteIntent {
		t.Fatal("intent is still worth showing -- it just isn't the answer")
	}
}

func TestMiniappTunnelFromEventSurvivesGarbageDetails(t *testing.T) {
	// Test error-producing blobs: these trigger unmarshal errors, so Enabled must remain nil.
	for _, blob := range []string{"", "not json", "[]"} {
		got, ok := miniappTunnelFromEvent(db.EventRow{CheckName: "tunnel_awg1", Status: "fail", DetailsJSON: blob})
		if !ok {
			t.Fatalf("details %q: row must still project from its check name", blob)
		}
		if got.TunnelID != "awg1" {
			t.Fatalf("details %q: tunnel id must fall back to the check-name suffix, got %q", blob, got.TunnelID)
		}
		// Enabled must stay nil when details fail to unmarshal: no guessing.
		if got.Enabled != nil {
			t.Fatalf("details %q: enabled must be nil (unknown) when unmarshal fails, got %v", blob, *got.Enabled)
		}
	}

	// "null" is valid JSON that decodes to zero values (pointers remain nil), so it takes
	// the success path but doesn't test the constructor default.
	got, ok := miniappTunnelFromEvent(db.EventRow{CheckName: "tunnel_awg1", Status: "fail", DetailsJSON: "null"})
	if !ok {
		t.Fatalf("details %q: row must still project from its check name", "null")
	}
	if got.TunnelID != "awg1" {
		t.Fatalf("details %q: tunnel id must fall back to the check-name suffix, got %q", "null", got.TunnelID)
	}
}

// Enabled is irrelevant to traffic derivation (that question is "which tunnel
// carries the default route", not "which tunnels are on"), so fixtures below
// leave it nil rather than inventing a true/false that would imply otherwise.

func TestMiniappDeriveTrafficNamesTheLiveEgress(t *testing.T) {
	tunnels := []miniappTunnel{
		{TunnelID: "awg10", Name: "nkt", Status: "ok", DefaultRouteIntent: true, ActiveDefaultKnown: true, IsActiveDefault: false},
		{TunnelID: "awg12", Name: "amst", Status: "ok", DefaultRouteIntent: true, ActiveDefaultKnown: true, IsActiveDefault: true},
	}
	got := miniappDeriveTraffic(tunnels, nil)
	if got.Mode != miniappTrafficVPN {
		t.Fatalf("want mode=%q, got %q", miniappTrafficVPN, got.Mode)
	}
	if got.EgressTunnelID != "awg12" || got.EgressTunnelName != "amst" {
		t.Fatalf("want egress awg12/amst, got %+v", got)
	}
	if !got.ContestedDefault {
		t.Fatal("two tunnels claim defaultRoute -- that is worth telling the operator")
	}
}

// An agent older than Task 1 sends default_route_intent but never
// active_default_known/is_active_default. Falling back to default_route_intent
// here would be a guess dressed up as fact -- both tunnels claim it, and the
// operator's own router really does have two defaultRoute=true tunnels.
func TestMiniappDeriveTrafficUnknownWithOldAgent(t *testing.T) {
	tunnels := []miniappTunnel{
		{TunnelID: "awg10", Status: "ok", DefaultRouteIntent: true},
		{TunnelID: "awg12", Status: "ok", DefaultRouteIntent: true},
	}
	got := miniappDeriveTraffic(tunnels, nil)
	if got.Mode != miniappTrafficUnknown {
		t.Fatalf("old agent cannot answer this -- want %q, got %q", miniappTrafficUnknown, got.Mode)
	}
	if got.EgressTunnelID != "" {
		t.Fatalf("must not guess an egress, got %q", got.EgressTunnelID)
	}
	if !got.ContestedDefault {
		t.Fatal("two claimed defaults is exactly why we cannot answer -- say so")
	}
}

func TestMiniappDeriveTrafficSingboxDecidesPerDestination(t *testing.T) {
	byCheck := map[string]db.EventRow{
		"hydraroute": {CheckName: "hydraroute", Status: "ok", DetailsJSON: `{"singbox_router_active":true}`},
	}
	tunnels := []miniappTunnel{
		{TunnelID: "awg12", Status: "ok", ActiveDefaultKnown: true, IsActiveDefault: true},
	}
	got := miniappDeriveTraffic(tunnels, byCheck)
	if got.Mode != miniappTrafficSingbox {
		t.Fatalf("sing-box routes per destination -- want %q, got %q", miniappTrafficSingbox, got.Mode)
	}
}

func TestMiniappDeriveTrafficDirectWhenNoTunnelCarriesDefault(t *testing.T) {
	tunnels := []miniappTunnel{
		{TunnelID: "awg10", Status: "ok", ActiveDefaultKnown: true, IsActiveDefault: false, DefaultRouteIntent: false},
	}
	got := miniappDeriveTraffic(tunnels, nil)
	if got.Mode != miniappTrafficDirect {
		t.Fatalf("nothing carries the default route -- want %q, got %q", miniappTrafficDirect, got.Mode)
	}
	if got.ContestedDefault {
		t.Fatal("nobody claims default -- nothing is contested")
	}
}

func TestMiniappDeriveTrafficNoTunnelsAtAll(t *testing.T) {
	got := miniappDeriveTraffic(nil, nil)
	if got.Mode != miniappTrafficUnknown {
		t.Fatalf("no tunnels reported yet -- want %q, got %q", miniappTrafficUnknown, got.Mode)
	}
}

// LatestEventsByPrefixSince picks the latest row per check_name independently
// (db/events.go), so one poll's fresh "not the egress" for awg10 can sit next
// to a stale row for awg12 whose blip left active_default_known=false behind.
// awg12's false is not "confirmed not the egress" -- it is "we never asked
// this cycle" -- so declaring direct here would be exactly the guess this
// function exists to refuse.
func TestMiniappDeriveTrafficUnknownWhenSiblingUnknown(t *testing.T) {
	tunnels := []miniappTunnel{
		{TunnelID: "awg10", Status: "ok", ActiveDefaultKnown: true, IsActiveDefault: false},
		{TunnelID: "awg12", Status: "ok", ActiveDefaultKnown: false},
	}
	got := miniappDeriveTraffic(tunnels, nil)
	if got.Mode != miniappTrafficUnknown {
		t.Fatalf("one tunnel's egress status is unreadable -- want %q, got %q", miniappTrafficUnknown, got.Mode)
	}
	if got.EgressTunnelID != "" {
		t.Fatalf("must not guess an egress, got %q", got.EgressTunnelID)
	}
}

// A known tunnel claiming the egress is authoritative regardless of what its
// siblings could or couldn't report -- traffic demonstrably leaves through
// it, and a sibling's ignorance doesn't undo that.
func TestMiniappDeriveTrafficVPNWinsDespiteUnknownSibling(t *testing.T) {
	tunnels := []miniappTunnel{
		{TunnelID: "awg12", Name: "amst", Status: "ok", ActiveDefaultKnown: true, IsActiveDefault: true},
		{TunnelID: "awg10", Status: "ok", ActiveDefaultKnown: false},
	}
	got := miniappDeriveTraffic(tunnels, nil)
	if got.Mode != miniappTrafficVPN {
		t.Fatalf("known egress must win over an unknown sibling -- want %q, got %q", miniappTrafficVPN, got.Mode)
	}
	if got.EgressTunnelID != "awg12" || got.EgressTunnelName != "amst" {
		t.Fatalf("want egress awg12/amst, got %+v", got)
	}
}

func TestMiniappTunnelFromEventProjectsMatrixLatency(t *testing.T) {
	row := db.EventRow{
		CheckName:   "tunnel_awg10",
		Status:      "ok",
		TS:          time.Date(2026, 9, 9, 9, 32, 23, 0, time.UTC),
		DetailsJSON: `{"tunnel_id":"awg10","tunnel_name":"line-a","status":"running","enabled":true,"handshake_age_sec":21,"matrix_latency_ms":84,"matrix_updated_at":"2026-09-09T09:32:23Z"}`,
	}

	got, ok := miniappTunnelFromEvent(row)
	if !ok {
		t.Fatal("tunnel_ row must project")
	}
	if got.MatrixLatencyMs == nil || *got.MatrixLatencyMs != 84 {
		t.Fatalf("matrix_latency_ms = %v, хотим 84", got.MatrixLatencyMs)
	}
	if got.MatrixUpdatedAt != "2026-09-09T09:32:23Z" {
		t.Fatalf("время снимка не доехало: %q — задержка без возраста ничего не стоит", got.MatrixUpdatedAt)
	}
}

// Линия со старого роутера приходит без задержки, и проекция обязана отдать её
// как «нет данных», а не как ноль: ноль на экране читается как «мгновенно».
func TestMiniappTunnelFromEventMatrixLatencyAbsentStaysNil(t *testing.T) {
	row := db.EventRow{
		CheckName:   "tunnel_awg10",
		Status:      "ok",
		TS:          time.Date(2026, 9, 9, 9, 32, 23, 0, time.UTC),
		DetailsJSON: `{"tunnel_id":"awg10","tunnel_name":"line-a","status":"running","enabled":true,"handshake_age_sec":21}`,
	}

	got, ok := miniappTunnelFromEvent(row)
	if !ok {
		t.Fatal("tunnel_ row must project")
	}
	if got.MatrixLatencyMs != nil {
		t.Fatalf("без данных поле обязано быть nil, получили %v", *got.MatrixLatencyMs)
	}
}

// v0.65: сырьё для слова awg-manager на экране («Нет связи», «Сломан»). Белый
// список пропускает его как есть -- слово считает мини-апп.
func TestMiniappTunnelFromEventProjectsAwgmConn(t *testing.T) {
	row := db.EventRow{
		CheckName: "tunnel_awg10",
		Status:    "ok",
		DetailsJSON: `{"tunnel_id":"awg10","status":"broken","address_conflict":true,"awgm_conn":"disconnected",` +
			`"awgm_conn_latency_ms":64,"awgm_conn_reason":"timeout","awgm_status_details":"Не запустился — перезапустите туннель"}`,
	}
	got, ok := miniappTunnelFromEvent(row)
	if !ok {
		t.Fatal("must project")
	}
	blob := mustJSON(t, got)
	for _, want := range []string{`"address_conflict":true`, `"awgm_conn":"disconnected"`, `"awgm_conn_latency_ms":64`,
		`"awgm_conn_reason":"timeout"`, `"awgm_status_details":"Не запустился — перезапустите туннель"`} {
		if !contains(blob, want) {
			t.Fatalf("%s не доехал: %s", want, blob)
		}
	}
}

// Старый агент сырья не шлёт: ключей нет вовсе -- «не спрашивали» не должно
// превратиться ни в «конфликта нет», ни в «связь есть».
func TestMiniappTunnelFromEventAwgmConnAbsentOmitted(t *testing.T) {
	row := db.EventRow{
		CheckName:   "tunnel_awg10",
		Status:      "ok",
		DetailsJSON: `{"tunnel_id":"awg10","status":"running","address_conflict":false}`,
	}
	got, ok := miniappTunnelFromEvent(row)
	if !ok {
		t.Fatal("must project")
	}
	blob := mustJSON(t, got)
	for _, key := range []string{"address_conflict", "awgm_conn", "awgm_conn_latency_ms", "awgm_conn_reason", "awgm_status_details"} {
		if contains(blob, `"`+key+`"`) {
			t.Fatalf("ключ %s без данных: %s", key, blob)
		}
	}
}

func TestGraceKeepsAssignmentButDoesNotProveAvailability(t *testing.T) {
	now := time.Now()
	tunnel := miniappTunnel{TunnelID: "test", Status: "ok", RunState: "stopped", RunGrace: true, TS: now.Format(time.RFC3339)}
	if !miniappTunnelCarriesRules(&tunnel) {
		t.Fatal("grace must retain assigned rules")
	}
	if alive := miniappTunnelAlive(&tunnel, now); alive == nil || *alive {
		t.Fatalf("stopped tunnel reported available: %v", alive)
	}
}

func TestUnusedTunnelSuppressionIsNotProofOfHealth(t *testing.T) {
	rows := []db.EventRow{{CheckName: "tunnel_spare", Status: "ok", DetailsJSON: `{"status":"running","note":"tunnel has no DNS/static routes and pingCheck is disabled"}`}}
	current := miniappCurrentRows(Deps{}, 0, rows)
	if len(current) != 1 || current[0].Status != miniappStatusUnknown {
		t.Fatalf("suppressed check classified as healthy: %+v", current)
	}
}

func TestMiniappTunnelTypeAndAWGMRouteTrafficMode(t *testing.T) {
	got, ok := miniappTunnelFromEvent(db.EventRow{
		CheckName:   "tunnel_sb1",
		Status:      "ok",
		DetailsJSON: `{"tunnel_id":"sb1","tunnel_name":"VLESS NL","tunnel_type":"vless","status":"running"}`,
	})
	if !ok || got.TunnelType != "vless" {
		t.Fatalf("expected tunnel_type=vless, got (%+v, %v)", got, ok)
	}
	tr := miniappDeriveTraffic([]miniappTunnel{got}, map[string]db.EventRow{
		"hydraroute": {CheckName: "hydraroute", Status: "ok", DetailsJSON: `{"awgm_route_active":true}`},
	})
	if tr.Mode != miniappTrafficAWGMRoute || tr.CarrierBasis != miniappCarrierNone {
		t.Fatalf("expected awgm_route mode and carrier_basis=none, got %+v", tr)
	}
}
