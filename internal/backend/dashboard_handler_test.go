package backend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/internal/backend/heartbeat"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// failingOfflineSender -- отправка «роутер не на связи», которая всегда падает.
type failingOfflineSender struct{ err error }

func (f failingOfflineSender) SendBackOnline(context.Context, int64, string, time.Time) error {
	return f.err
}

func (f failingOfflineSender) SendOffline(context.Context, int64, string, time.Duration) error {
	return f.err
}

// offline_errors_total в проде равнялся scans_total: уведомление падало на
// каждом обходе, а почему -- знал только docker-лог Pi. Сводка обязана назвать
// причину и роутер сама, не выдав при этом токен бота.
func TestDashboardSummaryShowsLastOfflineError(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	old := lookupDashboardLatestVersion
	lookupDashboardLatestVersion = func(context.Context) (string, error) { return "", nil }
	t.Cleanup(func() { lookupDashboardLatestVersion = old })

	uid, err := d.Users().Insert("router-a", "token-a", "198.51.100.10", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := d.Events().Insert(uid, "agent_heartbeat", "ok", "", now.Add(-10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	sendErr := errors.New(`telegram sendMessage: Post "https://api.telegram.org/bot123:ABC/sendMessage": Bad Request: chat not found`)
	w := heartbeat.NewWatcher(d, failingOfflineSender{err: sendErr}, heartbeat.Config{StaleAfter: 5 * time.Minute, ScanEvery: time.Hour})
	w.SetNow(func() time.Time { return now })

	h := NewMux(Deps{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		DB:             d,
		DashboardToken: "secret",
		HeartbeatStats: w.Snapshot,
	})
	watchdog := func() map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/dashboard/summary", nil)
		req.Header.Set("Authorization", "Bearer secret")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("want 200, got %d body=%s", rec.Code, rec.Body.String())
		}
		var got struct {
			Watchdog map[string]any `json:"watchdog"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Watchdog == nil {
			t.Fatalf("блока watchdog нет: %s", rec.Body.String())
		}
		return got.Watchdog
	}

	// Ошибок ещё не было -- полей нет, панели нечего показывать.
	before := watchdog()
	for _, k := range []string{"last_offline_error", "last_offline_error_router", "last_offline_error_at"} {
		if v, ok := before[k]; ok && v != "" {
			t.Fatalf("до первой ошибки %s=%v, ждали пусто", k, v)
		}
	}

	w.ScanForTest(context.Background())

	after := watchdog()
	text, _ := after["last_offline_error"].(string)
	if !strings.Contains(text, "chat not found") {
		t.Fatalf("last_offline_error=%q, ждали причину от Telegram", text)
	}
	if strings.Contains(text, "bot123:ABC") || strings.Contains(text, "ABC") {
		t.Fatalf("в сводку утёк токен бота: %q", text)
	}
	if got := after["last_offline_error_router"]; got != "router-a" {
		t.Fatalf("last_offline_error_router=%v, ждали router-a", got)
	}
	if got := after["last_offline_error_at"]; got != now.Format(time.RFC3339) {
		t.Fatalf("last_offline_error_at=%v, ждали %s", got, now.Format(time.RFC3339))
	}
}

func TestDashboardRoutesAbsentWhenTokenEmpty(t *testing.T) {
	h := NewMux(Deps{})
	req := httptest.NewRequest(http.MethodGet, "/v1/dashboard/summary", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d body=%s", rec.Code, rec.Body.String())
	}

	pageReq := httptest.NewRequest(http.MethodGet, "/dashboard/", nil)
	pageRec := httptest.NewRecorder()
	h.ServeHTTP(pageRec, pageReq)
	if pageRec.Code != http.StatusNotFound {
		t.Fatalf("dashboard page: want 404, got %d body=%s", pageRec.Code, pageRec.Body.String())
	}
}

func TestDashboardSessionCookieHasExpiryAndRejectsExpiredValue(t *testing.T) {
	oldNow := dashboardNow
	now := time.Date(2026, 6, 11, 12, 0, 0, 0, time.UTC)
	dashboardNow = func() time.Time { return now }
	t.Cleanup(func() { dashboardNow = oldNow })

	req := httptest.NewRequest(http.MethodPost, "/v1/dashboard/login", nil)
	cookie := dashboardSessionCookie(req, "secret")
	if !strings.HasPrefix(cookie.Value, "v3:") {
		t.Fatalf("cookie value=%q, want v3 with expiry", cookie.Value)
	}
	if cookie.MaxAge <= 0 {
		t.Fatalf("cookie MaxAge=%d, want positive expiry", cookie.MaxAge)
	}
	authReq := httptest.NewRequest(http.MethodGet, "/dashboard/", nil)
	authReq.AddCookie(cookie)
	if !dashboardSessionValid(authReq, "secret") {
		t.Fatal("fresh session cookie should be valid")
	}

	dashboardNow = func() time.Time { return now.Add(dashboardSessionTTL + time.Second) }
	if dashboardSessionValid(authReq, "secret") {
		t.Fatal("expired session cookie should be rejected")
	}
}

func TestDashboardSession_RotateRevokesOutstandingCookies(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/dashboard/login", nil)
	cookie := dashboardSessionCookie(req, "secret")
	authReq := httptest.NewRequest(http.MethodGet, "/dashboard/", nil)
	authReq.AddCookie(cookie)
	if !dashboardSessionValid(authReq, "secret") {
		t.Fatal("freshly issued session should be valid")
	}
	RotateDashboardSessions()
	if dashboardSessionValid(authReq, "secret") {
		t.Fatal("session must be rejected after RotateDashboardSessions (SEC-05)")
	}
	// A session issued after rotation is valid again (new epoch).
	fresh := httptest.NewRequest(http.MethodGet, "/dashboard/", nil)
	fresh.AddCookie(dashboardSessionCookie(req, "secret"))
	if !dashboardSessionValid(fresh, "secret") {
		t.Fatal("session issued after rotation should be valid")
	}
}

func TestDashboardAuth_MissingHeader_401(t *testing.T) {
	h := DashboardAuthMiddleware("expected-token", nil)(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) },
	))
	req := httptest.NewRequest(http.MethodGet, "/v1/dashboard/summary", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", rec.Code)
	}
}

func TestDashboardAuth_WrongToken_401(t *testing.T) {
	h := DashboardAuthMiddleware("expected-token", nil)(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) },
	))
	req := httptest.NewRequest(http.MethodGet, "/v1/dashboard/summary", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", rec.Code)
	}
}

func TestDashboardAuth_RightToken_200(t *testing.T) {
	h := DashboardAuthMiddleware("expected-token", nil)(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) },
	))
	req := httptest.NewRequest(http.MethodGet, "/v1/dashboard/summary", nil)
	req.Header.Set("Authorization", "Bearer expected-token")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rec.Code)
	}
}

func TestDashboardSummaryRouteRequiresAuth(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	h := NewMux(Deps{DB: d, DashboardToken: "secret"})

	missing := httptest.NewRecorder()
	h.ServeHTTP(missing, httptest.NewRequest(http.MethodGet, "/v1/dashboard/summary", nil))
	if missing.Code != http.StatusUnauthorized {
		t.Fatalf("missing token: want 401, got %d", missing.Code)
	}

	okReq := httptest.NewRequest(http.MethodGet, "/v1/dashboard/summary", nil)
	okReq.Header.Set("Authorization", "Bearer secret")
	ok := httptest.NewRecorder()
	h.ServeHTTP(ok, okReq)
	if ok.Code != http.StatusOK {
		t.Fatalf("authorized: want 200, got %d body=%s", ok.Code, ok.Body.String())
	}

	login := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/v1/dashboard/login", strings.NewReader(`{"token":"secret"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(login, loginReq)
	if login.Code != http.StatusOK {
		t.Fatalf("login: want 200, got %d body=%s", login.Code, login.Body.String())
	}
	cookies := login.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != dashboardSessionCookieName || cookies[0].Value == "" || !cookies[0].HttpOnly {
		t.Fatalf("bad session cookie: %+v", cookies)
	}
	cookieReq := httptest.NewRequest(http.MethodGet, "/v1/dashboard/summary", nil)
	cookieReq.AddCookie(cookies[0])
	cookieResp := httptest.NewRecorder()
	h.ServeHTTP(cookieResp, cookieReq)
	if cookieResp.Code != http.StatusOK {
		t.Fatalf("cookie auth: want 200, got %d body=%s", cookieResp.Code, cookieResp.Body.String())
	}
}

func TestDashboardOperatorLatestReleasePrefersNewestPublishedRC(t *testing.T) {
	releases := []dashboardGitHubRelease{
		{TagName: "v0.13.0", PublishedAt: time.Date(2026, 6, 8, 10, 0, 0, 0, time.UTC)},
		{TagName: "v0.13.0-rc119", PublishedAt: time.Date(2026, 6, 10, 7, 54, 0, 0, time.UTC)},
		{TagName: "v0.13.0-rc120", PublishedAt: time.Date(2026, 6, 10, 9, 26, 0, 0, time.UTC)},
	}

	got := dashboardOperatorLatestRelease(releases)

	if got != "v0.13.0-rc120" {
		t.Fatalf("latest=%q, want v0.13.0-rc120", got)
	}
}

func TestDashboardOperatorLatestReleaseOrdersRCNumbersWhenPublishedAtTies(t *testing.T) {
	releases := []dashboardGitHubRelease{
		{TagName: "v0.13.0-rc99"},
		{TagName: "v0.13.0-rc120"},
		{TagName: "v0.13.0-rc7"},
	}

	got := dashboardOperatorLatestRelease(releases)

	if got != "v0.13.0-rc120" {
		t.Fatalf("latest=%q, want v0.13.0-rc120", got)
	}
}

func TestDashboardOperatorLatestReleaseDoesNotChooseLowerPublishedLater(t *testing.T) {
	releases := []dashboardGitHubRelease{
		{TagName: "v0.13.0-rc132", PublishedAt: time.Date(2026, 6, 11, 10, 0, 0, 0, time.UTC)},
		{TagName: "v0.13.0-rc131", PublishedAt: time.Date(2026, 6, 11, 12, 0, 0, 0, time.UTC)},
	}

	got := dashboardOperatorLatestRelease(releases)

	if got != "v0.13.0-rc132" {
		t.Fatalf("latest=%q, want v0.13.0-rc132", got)
	}
}

func TestParseDashboardReleaseTagRankRejectsSignedComponents(t *testing.T) {
	cases := []string{
		"v0.13.0-rc-1",
		"v0.13.0-rc+1",
		"v0.-1.0",
		"v+0.13.0",
	}
	for _, tag := range cases {
		t.Run(tag, func(t *testing.T) {
			if _, ok := parseDashboardReleaseTagRank(tag); ok {
				t.Fatalf("parseDashboardReleaseTagRank(%q) ok=true, want false", tag)
			}
		})
	}
}

func TestDecodeDashboardLatestReleaseRejectsOversizedGitHubResponse(t *testing.T) {
	_, err := decodeDashboardLatestRelease(strings.NewReader("[" + strings.Repeat(" ", (1<<20)+1)))
	if err == nil {
		t.Fatal("expected oversized GitHub response to fail")
	}
	if !strings.Contains(err.Error(), "too large") {
		t.Fatalf("expected too large error, got %v", err)
	}
}

func TestDashboardSummaryIncludesLatestVersion(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	old := lookupDashboardLatestVersion
	lookupDashboardLatestVersion = func(context.Context) (string, error) { return "v0.13.0-rc120", nil }
	t.Cleanup(func() { lookupDashboardLatestVersion = old })
	h := NewMux(Deps{DB: d, DashboardToken: "secret"})
	req := httptest.NewRequest(http.MethodGet, "/v1/dashboard/summary", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Version       string `json:"version"`
		LatestVersion string `json:"latest_version"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.LatestVersion != "v0.13.0-rc120" {
		t.Fatalf("latest_version=%q", got.LatestVersion)
	}
	if got.Version == "" {
		t.Fatalf("version missing")
	}
}

func TestDashboardSummaryIncludesFleetCounts(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	onlineID, err := d.Users().Insert("client-g", "token-a", "1.1.1.1", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Users().UpdateLastSeen(onlineID); err != nil {
		t.Fatal(err)
	}
	if err := d.Users().UpdateLastSeenAgentVersion(onlineID, "v0.13.0"); err != nil {
		t.Fatal(err)
	}

	alertID, err := d.Users().InsertWithKind("client-a", "token-b", "2.2.2.2", "awg1", db.KindMobile)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Users().MarkPendingDeploy(alertID, "v0.13.1", "2026-06-10T12:00:00Z"); err != nil {
		t.Fatal(err)
	}
	hardSince := time.Date(2026, 6, 10, 11, 0, 0, 0, time.UTC)
	if err := d.State().Save(alertID, "agent_heartbeat", db.IncidentState{
		UserID:           alertID,
		CheckName:        "agent_heartbeat",
		CurrentStatus:    "hard",
		ConsecutiveFails: 4,
		HardSince:        &hardSince,
	}); err != nil {
		t.Fatal(err)
	}

	h := NewMux(Deps{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		DB:             d,
		DashboardToken: "secret",
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/dashboard/summary", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Totals struct {
			Agents         int `json:"agents"`
			Online         int `json:"online"`
			Offline        int `json:"offline"`
			Alerts         int `json:"alerts"`
			PendingDeploys int `json:"pending_deploys"`
		} `json:"totals"`
		Agents []struct {
			Nickname        string `json:"nickname"`
			Kind            string `json:"kind"`
			Status          string `json:"status"`
			AgentVersion    string `json:"agent_version"`
			PendingVersion  string `json:"pending_version"`
			ActiveIncidents []struct {
				CheckName string `json:"check_name"`
				FailCount int    `json:"fail_count"`
			} `json:"active_incidents"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Totals.Agents != 2 || got.Totals.Online != 1 || got.Totals.Alerts != 1 || got.Totals.PendingDeploys != 1 {
		t.Fatalf("totals=%+v", got.Totals)
	}
	if got.Totals.Offline != 0 {
		t.Fatalf("offline=%d want 0 because hard incident is counted as alert", got.Totals.Offline)
	}
	if len(got.Agents) != 2 {
		t.Fatalf("agents len=%d", len(got.Agents))
	}
	if got.Agents[0].Nickname != "client-g" || got.Agents[0].Status != "online" || got.Agents[0].AgentVersion != "v0.13.0" {
		t.Fatalf("first agent=%+v", got.Agents[0])
	}
	if got.Agents[1].Nickname != "client-a" || got.Agents[1].Kind != db.KindMobile || got.Agents[1].Status != "alert" {
		t.Fatalf("second agent=%+v", got.Agents[1])
	}
	if got.Agents[1].PendingVersion != "v0.13.1" {
		t.Fatalf("pending_version=%q", got.Agents[1].PendingVersion)
	}
	if len(got.Agents[1].ActiveIncidents) != 1 || got.Agents[1].ActiveIncidents[0].CheckName != "agent_heartbeat" || got.Agents[1].ActiveIncidents[0].FailCount != 4 {
		t.Fatalf("incidents=%+v", got.Agents[1].ActiveIncidents)
	}
}

func TestDashboardSummaryOmitsUnsafeStoredAWGMURL(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Users().Insert("client-a", "tok", "1.2.3.4", "awg0"); err != nil {
		t.Fatal(err)
	}
	if err := d.Users().UpdateDeployInfo("client-a", db.DeployInfo{AWGMURL: "javascript:alert(1)"}); err != nil {
		t.Fatal(err)
	}

	got, err := buildDashboardSummary(d, time.Now().UTC(), dashboardStatusPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Agents) != 1 {
		t.Fatalf("agents len=%d", len(got.Agents))
	}
	if got.Agents[0].AWGMURL != "" {
		t.Fatalf("unsafe awgm_url leaked into dashboard summary: %q", got.Agents[0].AWGMURL)
	}
}

func TestDashboardSummaryMarksStaleAgentsNotOnline(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	now := time.Date(2026, 6, 11, 12, 0, 0, 0, time.UTC)
	freshMobileID, err := d.Users().InsertWithKind("fresh-car", "token-a", "1.1.1.1", "awg0", db.KindMobile)
	if err != nil {
		t.Fatal(err)
	}
	sleepingMobileID, err := d.Users().InsertWithKind("sleeping-car", "token-b", "2.2.2.2", "awg0", db.KindMobile)
	if err != nil {
		t.Fatal(err)
	}
	oldMobileID, err := d.Users().InsertWithKind("old-car", "token-c", "3.3.3.3", "awg0", db.KindMobile)
	if err != nil {
		t.Fatal(err)
	}
	staleStaticID, err := d.Users().InsertWithKind("static-stale", "token-d", "4.4.4.4", "awg0", db.KindStatic)
	if err != nil {
		t.Fatal(err)
	}
	setDashboardTestLastSeen(t, d, freshMobileID, now.Add(-2*time.Minute))
	setDashboardTestLastSeen(t, d, sleepingMobileID, now.Add(-2*time.Hour))
	setDashboardTestLastSeen(t, d, oldMobileID, now.Add(-25*time.Hour))
	setDashboardTestLastSeen(t, d, staleStaticID, now.Add(-6*time.Minute))

	got, err := buildDashboardSummary(d, now, dashboardStatusPolicyFromDeps(Deps{}))
	if err != nil {
		t.Fatal(err)
	}
	statuses := map[string]string{}
	for _, agent := range got.Agents {
		statuses[agent.Nickname] = agent.Status
	}
	if statuses["fresh-car"] != "online" {
		t.Fatalf("fresh mobile status = %q", statuses["fresh-car"])
	}
	if statuses["sleeping-car"] != "sleeping" {
		t.Fatalf("2h mobile status = %q, want sleeping", statuses["sleeping-car"])
	}
	if statuses["old-car"] != "offline" {
		t.Fatalf("25h mobile status = %q, want offline", statuses["old-car"])
	}
	if statuses["static-stale"] != "offline" {
		t.Fatalf("6m static status = %q, want offline", statuses["static-stale"])
	}
	if got.Totals.Online != 1 || got.Totals.Sleeping != 1 || got.Totals.Offline != 2 {
		t.Fatalf("totals=%+v", got.Totals)
	}
}

func TestDashboardSummaryIncludesTelegramMetadata(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	userID, err := d.Users().InsertWithKind("client-g", "token-a", "1.1.1.1", "awg0", db.KindMobile)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Users().UpdateTelegramTopic(userID, -100200, 123); err != nil {
		t.Fatal(err)
	}

	h := NewMux(Deps{
		DB:                    d,
		DashboardToken:        "secret",
		TelegramPrimaryChatID: -100100,
		TelegramExtraChatIDs:  []int64{-100200},
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/dashboard/summary", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Telegram struct {
			PrimaryChatID int64   `json:"primary_chat_id"`
			ExtraChatIDs  []int64 `json:"extra_chat_ids"`
		} `json:"telegram"`
		Agents []struct {
			Nickname         string `json:"nickname"`
			TelegramChatID   int64  `json:"telegram_chat_id"`
			TelegramThreadID int64  `json:"telegram_thread_id"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Telegram.PrimaryChatID != -100100 {
		t.Fatalf("primary_chat_id=%d", got.Telegram.PrimaryChatID)
	}
	if len(got.Telegram.ExtraChatIDs) != 1 || got.Telegram.ExtraChatIDs[0] != -100200 {
		t.Fatalf("extra_chat_ids=%v", got.Telegram.ExtraChatIDs)
	}
	if len(got.Agents) != 1 {
		t.Fatalf("agents=%d", len(got.Agents))
	}
	if got.Agents[0].Nickname != "client-g" || got.Agents[0].TelegramChatID != -100200 || got.Agents[0].TelegramThreadID != 123 {
		t.Fatalf("agent metadata=%+v", got.Agents[0])
	}
}

func TestDashboardCancelPendingDeploy(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	userID, err := d.Users().Insert("sleepy", "tok-sleepy-0000000000000000", "1.2.3.4", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Users().MarkPendingDeploy(userID, "v0.13.0", "2026-06-19T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	sink := &dashboardActionSink{}
	h := NewMux(Deps{DB: d, CommandSink: sink, DashboardToken: "secret"})
	req := httptest.NewRequest(http.MethodPost, "/v1/dashboard/agents/sleepy/deploy/cancel", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK              bool `json:"ok"`
		Cleared         bool `json:"cleared"`
		DroppedCommands int  `json:"dropped_commands"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK || !resp.Cleared {
		t.Fatalf("expected ok+cleared, got %+v", resp)
	}
	if len(sink.droppedActions) != 1 || sink.droppedActions[0] != "self_update" {
		t.Fatalf("should drop the queued self_update, got %v", sink.droppedActions)
	}
	u, err := d.Users().GetByNickname("sleepy")
	if err != nil {
		t.Fatal(err)
	}
	if u.PendingVersion != nil {
		t.Fatalf("pending should be cleared, got %q", *u.PendingVersion)
	}
}

func TestDashboardCommandDispatchEnqueuesSafeAgentCommand(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	userID, err := d.Users().Insert("client-b", "tok", "1.2.3.4", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	sink := &dashboardActionSink{}
	h := NewMux(Deps{DB: d, CommandSink: sink, DashboardToken: "secret"})
	req := httptest.NewRequest(http.MethodPost, "/v1/dashboard/agents/client-b/commands",
		strings.NewReader(`{"action":"diag_now","args":{"ignored":"value"}}`))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(sink.enqueued) != 1 || sink.enqueuedUsers[0] != userID {
		t.Fatalf("unexpected enqueue: users=%v cmds=%+v", sink.enqueuedUsers, sink.enqueued)
	}
	cmd := sink.enqueued[0]
	if cmd.Action != "diag_now" || len(cmd.Args) != 0 {
		t.Fatalf("bad command: %+v", cmd)
	}
}

func TestDashboardCommandDispatchEnqueuesAwgmUpdate(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	userID, err := d.Users().Insert("client-b", "tok", "1.2.3.4", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	sink := &dashboardActionSink{}
	h := NewMux(Deps{DB: d, CommandSink: sink, DashboardToken: "secret"})
	req := httptest.NewRequest(http.MethodPost, "/v1/dashboard/agents/client-b/commands",
		strings.NewReader(`{"action":"awgm_update","args":{"force":true}}`))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(sink.enqueued) != 1 || sink.enqueuedUsers[0] != userID {
		t.Fatalf("unexpected enqueue: users=%v cmds=%+v", sink.enqueuedUsers, sink.enqueued)
	}
	cmd := sink.enqueued[0]
	if cmd.Action != "awgm_update" || len(cmd.Args) != 0 {
		t.Fatalf("bad command: %+v", cmd)
	}
}

func TestDashboardCommandDispatch_PolicyEditDetachRefsAndDNSAllowFirc(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	uid, err := d.Users().Insert("client-c", "tok", "1.2.3.4", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.SQL().Exec(`UPDATE users SET last_deployed_version='v0.74.2' WHERE id=?`, uid); err != nil {
		t.Fatal(err)
	}
	sink := &dashboardActionSink{}
	h := NewMux(Deps{DB: d, CommandSink: sink, DashboardToken: "secret"})

	send := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/dashboard/agents/client-c/commands", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	if rec := send(`{"action":"route_policy_edit","args":{"policy_name":"HydraRoute","remove_ifaces":["OpkgTun12"],"add_tunnel_ids":["awg51"]}}`); rec.Code != http.StatusAccepted {
		t.Fatalf("route_policy_edit status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := send(`{"action":"route_policy_edit","args":{"policy_name":"HydraRoute"}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty route_policy_edit status=%d, want 400", rec.Code)
	}
	if rec := send(`{"action":"tunnel_detach_refs","args":{"tunnel_id":"awg10","new_default_tunnel_id":"awg50","remove_singbox_outbounds":true}}`); rec.Code != http.StatusAccepted {
		t.Fatalf("tunnel_detach_refs status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := send(`{"action":"tunnel_detach_refs","args":{"tunnel_id":"awg10","new_default_tunnel_id":"awg10"}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("same default tunnel_detach_refs status=%d, want 400", rec.Code)
	}
	if rec := send(`{"action":"dns_reset","args":{"dry_run":true,"allow_firc_system_dns":true}}`); rec.Code != http.StatusAccepted {
		t.Fatalf("dns_reset allow_firc status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := sink.enqueued[len(sink.enqueued)-1].Args["allow_firc_system_dns"]; got != true {
		t.Fatalf("allow_firc_system_dns not forwarded: %+v", sink.enqueued[len(sink.enqueued)-1].Args)
	}
	if rec := send(`{"action":"dns_reset","args":{"dry_run":true,"allow_firc_system_dns":"yes"}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad allow_firc_system_dns status=%d, want 400", rec.Code)
	}
	if rec := send(`{"action":"dns_engine_setup","args":{"engine":"auto","dry_run":true}}`); rec.Code != http.StatusAccepted {
		t.Fatalf("dns_engine_setup auto status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := send(`{"action":"dns_engine_setup","args":{"engine":"firc"}}`); rec.Code != http.StatusAccepted {
		t.Fatalf("dns_engine_setup firc status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := send(`{"action":"dns_engine_setup","args":{"engine":"hrdns"}}`); rec.Code != http.StatusAccepted {
		t.Fatalf("dns_engine_setup hrdns status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := send(`{"action":"dns_engine_setup","args":{"engine":"coredns"}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad dns_engine_setup engine status=%d, want 400", rec.Code)
	}
}

func TestDashboardCommandDispatchRejectsHiddenDestructiveTunnelDelete(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Users().Insert("client-b", "tok", "1.2.3.4", "awg0"); err != nil {
		t.Fatal(err)
	}
	sink := &dashboardActionSink{}
	h := NewMux(Deps{DB: d, CommandSink: sink, DashboardToken: "secret"})
	req := httptest.NewRequest(http.MethodPost, "/v1/dashboard/agents/client-b/commands",
		strings.NewReader(`{"action":"tunnel_delete","args":{"tunnel_id":"awg10"}}`))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(sink.enqueued) != 0 {
		t.Fatalf("destructive dashboard command must not enqueue: %+v", sink.enqueued)
	}
}

func TestDashboardCommandDispatchEnqueuesOpkgCronInstall(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	userID, err := d.Users().Insert("client-b", "tok", "1.2.3.4", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	sink := &dashboardActionSink{}
	h := NewMux(Deps{DB: d, CommandSink: sink, DashboardToken: "secret"})
	req := httptest.NewRequest(http.MethodPost, "/v1/dashboard/agents/client-b/commands",
		strings.NewReader(`{"action":"opkg_cron_install","args":{"schedule":"04:30","extra":"ignored"}}`))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(sink.enqueued) != 1 || sink.enqueuedUsers[0] != userID {
		t.Fatalf("unexpected enqueue: users=%v cmds=%+v", sink.enqueuedUsers, sink.enqueued)
	}
	cmd := sink.enqueued[0]
	if cmd.Action != "opkg_cron_install" || cmd.Args["schedule"] != "04:30" {
		t.Fatalf("bad command: %+v", cmd)
	}
	if _, ok := cmd.Args["extra"]; ok {
		t.Fatalf("unsafe extra arg leaked: %+v", cmd.Args)
	}
}

func TestDashboardCommandDispatchEnqueuesEntwareCleanInstall(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	userID, err := d.Users().Insert("client-b", "tok", "1.2.3.4", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	sink := &dashboardActionSink{}
	h := NewMux(Deps{DB: d, CommandSink: sink, DashboardToken: "secret"})
	req := httptest.NewRequest(http.MethodPost, "/v1/dashboard/agents/client-b/commands",
		strings.NewReader(`{"action":"entware_clean_install","args":{"schedule":"05:15","extra":"ignored"}}`))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(sink.enqueued) != 1 || sink.enqueuedUsers[0] != userID {
		t.Fatalf("unexpected enqueue: users=%v cmds=%+v", sink.enqueuedUsers, sink.enqueued)
	}
	cmd := sink.enqueued[0]
	if cmd.Action != "entware_clean_install" || cmd.Args["schedule"] != "05:15" {
		t.Fatalf("bad command: %+v", cmd)
	}
	if _, ok := cmd.Args["extra"]; ok {
		t.Fatalf("unsafe extra arg leaked: %+v", cmd.Args)
	}
}

func TestDashboardCommandDispatchRejectsBadOpkgCronSchedule(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Users().Insert("client-b", "tok", "1.2.3.4", "awg0"); err != nil {
		t.Fatal(err)
	}
	h := NewMux(Deps{DB: d, CommandSink: &dashboardActionSink{}, DashboardToken: "secret"})
	req := httptest.NewRequest(http.MethodPost, "/v1/dashboard/agents/client-b/commands",
		strings.NewReader(`{"action":"opkg_cron_install","args":{"schedule":"04:30; rm -rf /"}}`))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestDashboardCommandDispatchRejectsUnsafeBackendURLUpdate(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Users().Insert("client-b", "tok", "1.2.3.4", "awg0"); err != nil {
		t.Fatal(err)
	}
	sink := &dashboardActionSink{}
	h := NewMux(Deps{DB: d, CommandSink: sink, DashboardToken: "secret"})
	req := httptest.NewRequest(http.MethodPost, "/v1/dashboard/agents/client-b/commands",
		strings.NewReader(`{"action":"update_backend_url","args":{"url":"https://localhost."}}`))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(sink.enqueued) != 0 {
		t.Fatalf("unsafe backend URL update was enqueued: %+v", sink.enqueued)
	}
}

func TestDashboardCommandDispatchRejectsHiddenBackendURLUpdate(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Users().Insert("client-b", "tok", "1.2.3.4", "awg0"); err != nil {
		t.Fatal(err)
	}
	sink := &dashboardActionSink{}
	h := NewMux(Deps{DB: d, CommandSink: sink, DashboardToken: "secret"})
	req := httptest.NewRequest(http.MethodPost, "/v1/dashboard/agents/client-b/commands",
		strings.NewReader(`{"action":"update_backend_url","args":{"url":"https://User:Pass@WG.Example.Test/path/?debug=1#frag","extra":"ignored"}}`))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(sink.enqueued) != 0 {
		t.Fatalf("hidden backend URL update must not enqueue: %+v", sink.enqueued)
	}
}

func TestDashboardDeployEnqueuesSelfUpdateAndMarksPending(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	userID, err := d.Users().Insert("testkeen", "tok", "1.2.3.4", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	sink := &dashboardActionSink{}
	h := NewMux(Deps{DB: d, CommandSink: sink, DashboardToken: "secret"})
	req := httptest.NewRequest(http.MethodPost, "/v1/dashboard/agents/testkeen/deploy",
		strings.NewReader(`{"target_version":"v0.13.1"}`))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", "wg.example.test")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(sink.enqueued) != 1 || sink.enqueuedUsers[0] != userID {
		t.Fatalf("unexpected enqueue: users=%v cmds=%+v", sink.enqueuedUsers, sink.enqueued)
	}
	cmd := sink.enqueued[0]
	if cmd.Action != "self_update" || cmd.Args["version"] != "v0.13.1" || cmd.Args["repo_base"] != "https://wg.example.test/v1/releases/download" {
		t.Fatalf("bad deploy command: %+v", cmd)
	}
	u, err := d.Users().GetByNickname("testkeen")
	if err != nil {
		t.Fatal(err)
	}
	if u.PendingVersion == nil || *u.PendingVersion != "v0.13.1" {
		t.Fatalf("pending_version=%v", u.PendingVersion)
	}
}

func TestDashboardDeployRejectsWhenAnotherVersionIsPending(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	userID, err := d.Users().Insert("testkeen", "tok", "1.2.3.4", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	// Назначена та же версия, что просят: повтор -- отказ. Более свежая версия
	// назначенную вытесняет (TestAgentDeployCoreNewerTargetSupersedesPending).
	if err := d.Users().MarkPendingDeploy(userID, "v0.13.0-rc132", "2026-06-10T12:00:00Z"); err != nil {
		t.Fatal(err)
	}
	sink := &dashboardActionSink{}
	h := NewMux(Deps{DB: d, CommandSink: sink, DashboardToken: "secret"})
	req := httptest.NewRequest(http.MethodPost, "/v1/dashboard/agents/testkeen/deploy",
		strings.NewReader(`{"target_version":"v0.13.0-rc132"}`))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", "wg.example.test")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(sink.enqueued) != 0 {
		t.Fatalf("pending deploy should not enqueue another command: %+v", sink.enqueued)
	}
	u, err := d.Users().GetByNickname("testkeen")
	if err != nil {
		t.Fatal(err)
	}
	if u.PendingVersion == nil || *u.PendingVersion != "v0.13.0-rc132" {
		t.Fatalf("pending_version=%v", u.PendingVersion)
	}
}

func TestDashboardCommandResultPollsByNickname(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	userID, err := d.Users().Insert("testkeen", "tok", "1.2.3.4", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	sink := &dashboardActionSink{
		results: map[string]wire.CommandResult{
			"cmd-1": {ID: "cmd-1", Status: "ok", Output: "done", DurationMs: 42},
		},
	}
	h := NewMux(Deps{DB: d, CommandSink: sink, DashboardToken: "secret"})
	req := httptest.NewRequest(http.MethodGet, "/v1/dashboard/commands/cmd-1?nickname=testkeen&wait_sec=0", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if sink.awaitUserID != userID || sink.awaitCmdID != "cmd-1" {
		t.Fatalf("await user=%d cmd=%q", sink.awaitUserID, sink.awaitCmdID)
	}
	var got wire.CommandResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != "cmd-1" || got.Status != "ok" || got.Output != "done" {
		t.Fatalf("result=%+v", got)
	}
}

func setDashboardTestLastSeen(t *testing.T, d *db.DB, userID int64, ts time.Time) {
	t.Helper()
	_, err := d.SQL().Exec(`UPDATE users SET last_seen_at = ? WHERE id = ?`, ts.UTC().Format(time.RFC3339Nano), userID)
	if err != nil {
		t.Fatal(err)
	}
}

type dashboardActionSink struct {
	enqueued      []wire.Command
	enqueuedUsers []int64
	results       map[string]wire.CommandResult
	// commands -- выданные агенту команды по их идентификатору, как их
	// помнит настоящая очередь (Queue.CommandByID читает issued). Карта
	// заполняется только теми тестами, которым нужно «результат уже есть, и
	// он от вот этого действия»; у остальных она nil, и поведение прежнее.
	commands       map[string]wire.Command
	awaitUserID    int64
	awaitCmdID     string
	droppedActions []string
}

func (s *dashboardActionSink) Dequeue(context.Context, int64, time.Duration) (*wire.Command, bool) {
	return nil, false
}

func (s *dashboardActionSink) RecordResult(int64, wire.CommandResult) error {
	return nil
}

// CommandByID -- как настоящая очередь (SEC-02): известны команды из карты
// commands, поставленные в очередь (enqueued) и уже отвеченные (results).
func (s *dashboardActionSink) CommandByID(_ int64, cmdID string) (wire.Command, bool) {
	if cmd, ok := s.commands[cmdID]; ok {
		return cmd, true
	}
	for _, c := range s.enqueued {
		if c.ID == cmdID {
			return c, true
		}
	}
	if _, ok := s.results[cmdID]; ok {
		return wire.Command{ID: cmdID}, true
	}
	return wire.Command{}, false
}

func (s *dashboardActionSink) Enqueue(userID int64, cmd wire.Command) error {
	s.enqueuedUsers = append(s.enqueuedUsers, userID)
	s.enqueued = append(s.enqueued, cmd)
	return nil
}

func (s *dashboardActionSink) DropPending(_ int64, action string) []wire.Command {
	s.droppedActions = append(s.droppedActions, action)
	return nil
}

func (s *dashboardActionSink) AwaitResult(_ context.Context, userID int64, id string, _ time.Duration) (*wire.CommandResult, bool) {
	s.awaitUserID = userID
	s.awaitCmdID = id
	if s.results == nil {
		return nil, false
	}
	res, ok := s.results[id]
	if !ok {
		return nil, false
	}
	return &res, true
}

// После переезда в личку появились два состояния, которых раньше не
// существовало: человек, которому бот не может написать, и роутер, у которого
// вообще нет адресата. Раньше и то и другое принимала тема группы. Оба обязаны
// быть видны оператору -- иначе тревога исчезает молча.
func TestDashboardSummaryShowsNotifyGaps(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// Роутер без владельца и операторов -- слать некому.
	if _, err := d.Users().Insert("router-orphan", "token-o", "1.1.1.1", "awg0"); err != nil {
		t.Fatal(err)
	}
	// Роутер с владельцем, которому бот не смог написать.
	owned, err := d.Users().Insert("router-owned", "token-w", "2.2.2.2", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Users().SetTelegramUserID(owned, 1001); err != nil {
		t.Fatal(err)
	}
	if err := d.Unreachable().Mark(1001, "bot can't initiate conversation with a user"); err != nil {
		t.Fatal(err)
	}

	h := NewMux(Deps{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		DB:             d,
		DashboardToken: "secret",
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/dashboard/summary", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rec.Code, rec.Body.String())
	}

	var got struct {
		Notify struct {
			Unreachable []struct {
				TelegramUserID int64  `json:"telegram_user_id"`
				LastError      string `json:"last_error"`
			} `json:"unreachable"`
			RoutersWithoutRecipients []string `json:"routers_without_recipients"`
		} `json:"notify"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Notify.Unreachable) != 1 || got.Notify.Unreachable[0].TelegramUserID != 1001 {
		t.Fatalf("недоступные=%v, ждали 1001", got.Notify.Unreachable)
	}
	if got.Notify.Unreachable[0].LastError == "" {
		t.Fatal("без причины оператор не поймёт, что чинить")
	}
	if len(got.Notify.RoutersWithoutRecipients) != 1 || got.Notify.RoutersWithoutRecipients[0] != "router-orphan" {
		t.Fatalf("роутеры без адресата=%v, ждали router-orphan", got.Notify.RoutersWithoutRecipients)
	}
}

// Пустые списки обязаны быть массивами, а не null: панель их перебирает, и
// omitempty на срезе уже ловил этот класс ошибок в ленте происшествий.
func TestDashboardSummaryNotifyGapsAreArraysNotNull(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	owned, err := d.Users().Insert("router-owned", "token-w", "2.2.2.2", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Users().SetTelegramUserID(owned, 1001); err != nil {
		t.Fatal(err)
	}

	h := NewMux(Deps{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		DB:             d,
		DashboardToken: "secret",
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/dashboard/summary", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	body := rec.Body.String()
	if !strings.Contains(body, `"unreachable":[]`) {
		t.Fatalf("пустой список недоступных обязан быть массивом: %s", body)
	}
	if !strings.Contains(body, `"routers_without_recipients":[]`) {
		t.Fatalf("пустой список роутеров без адресата обязан быть массивом: %s", body)
	}
}

// Админ теперь получатель всех роутеров. Если сводка посчитает его, «роутеры
// без получателей» опустеют навсегда, и сирота снова станет невидимым.
func TestDashboardSummaryRoutersWithoutRecipientsIgnoresAdmin(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Users().Insert("router-orphan", "token-o", "198.51.100.1", "awg0"); err != nil {
		t.Fatal(err)
	}

	uid, err := d.Users().Insert("router-muted", "token-m", "198.51.100.2", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.RouterOperators().Add(uid, 1001, 1002); err != nil {
		t.Fatal(err)
	}
	if err := d.NotifyMutes().SetMuted(1001, uid, true); err != nil {
		t.Fatal(err)
	}

	h := NewMux(Deps{
		Logger:              slog.New(slog.NewTextHandler(io.Discard, nil)),
		DB:                  d,
		DashboardToken:      "secret",
		TelegramAdminUserID: 9000,
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/dashboard/summary", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Notify struct {
			RoutersWithoutRecipients []string `json:"routers_without_recipients"`
			Muted                    []string `json:"routers_with_all_recipients_muted"`
		} `json:"notify"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Notify.Muted) != 1 || got.Notify.Muted[0] != "router-muted" {
		t.Fatalf("expected a separately classified muted router, got %v", got.Notify.Muted)
	}
	if len(got.Notify.RoutersWithoutRecipients) != 1 || got.Notify.RoutersWithoutRecipients[0] != "router-orphan" {
		t.Fatalf("роутеры без адресата=%v, ждали router-orphan при настроенном админе", got.Notify.RoutersWithoutRecipients)
	}
}

// «Могло дойти» в сводке панели -- свой счётчик и строка, не ошибка.
func TestDashboardSummaryMaybeDeliveredSeparateFromErrors(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	old := lookupDashboardLatestVersion
	lookupDashboardLatestVersion = func(context.Context) (string, error) { return "", nil }
	t.Cleanup(func() { lookupDashboardLatestVersion = old })
	at := time.Date(2026, 10, 26, 9, 0, 0, 0, time.UTC)
	stats := heartbeat.Stats{ScansTotal: 3, LastScanAt: time.Now(), ScanEvery: time.Minute,
		OfflineMaybeDelivered: 2, LastOfflineMaybeDelivered: "context deadline exceeded",
		LastOfflineMaybeDeliveredRouter: "router-a", LastOfflineMaybeDeliveredAt: at}
	h := NewMux(Deps{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		DB:             d,
		DashboardToken: "secret",
		HeartbeatStats: func() heartbeat.Stats { return stats },
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/dashboard/summary", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Watchdog map[string]any `json:"watchdog"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	wd := got.Watchdog
	if wd == nil {
		t.Fatalf("блока watchdog нет: %s", rec.Body.String())
	}
	want := map[string]any{
		"offline_maybe_delivered_total":       float64(2),
		"last_offline_maybe_delivered":        "context deadline exceeded",
		"last_offline_maybe_delivered_router": "router-a",
		"last_offline_maybe_delivered_at":     "2026-10-26T09:00:00Z",
		"offline_errors_total":                float64(0),
	}
	for k, v := range want {
		if wd[k] != v {
			t.Fatalf("%s=%v, ждали %v; watchdog=%v", k, wd[k], v, wd)
		}
	}
	if v, ok := wd["last_offline_error"]; ok && v != "" {
		t.Fatalf("«могло дойти» попало в последнюю ошибку: %v", v)
	}
}

func TestDashboardSummaryIncludesDBStats(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	old := lookupDashboardLatestVersion
	lookupDashboardLatestVersion = func(context.Context) (string, error) { return "v0.66.10", nil }
	t.Cleanup(func() { lookupDashboardLatestVersion = old })

	h := NewMux(Deps{DB: d, DashboardToken: "secret"})
	req := httptest.NewRequest(http.MethodGet, "/v1/dashboard/summary", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		DB *db.DBStats `json:"db"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.DB == nil || got.DB.SizeBytes <= 0 || got.DB.PageCount <= 0 || got.DB.AutoVacuum != 2 {
		t.Fatalf("unexpected summary db stats: %+v (body=%s)", got.DB, rec.Body.String())
	}
}
