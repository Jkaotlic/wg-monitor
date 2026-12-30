package backend

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Jkaotlic/wg-monitor/internal/backend/heartbeat"
	"github.com/Jkaotlic/wg-monitor/internal/backend/notify"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
)

const dashboardSessionCookieName = "wg_dashboard_session"
const dashboardSessionTTL = 12 * time.Hour

var dashboardNow = time.Now

// DashboardAuthMiddleware gates /dashboard and /v1/dashboard/* with the
// dashboard token loaded at startup. Empty expected tokens must never be wired.
func DashboardAuthMiddleware(expected string, logger *slog.Logger) func(http.Handler) http.Handler {
	logReject := func(r *http.Request, reason string) {
		if logger == nil {
			return
		}
		logger.Warn("dashboard auth: rejected",
			"reason", reason, "remote", r.RemoteAddr, "path", r.URL.Path,
		)
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hdr := r.Header.Get("Authorization")
			const prefix = "Bearer "
			if strings.HasPrefix(hdr, prefix) {
				presented := strings.TrimPrefix(hdr, prefix)
				if presented != "" && subtle.ConstantTimeCompare([]byte(presented), []byte(expected)) == 1 {
					next.ServeHTTP(w, r)
					return
				}
				logReject(r, "token-mismatch")
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if dashboardSessionValid(r, expected) {
				next.ServeHTTP(w, r)
				return
			}
			logReject(r, "missing-auth")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		})
	}
}

// dashboardRescuePath -- аварийная страница (цикл 3): вход, если приложение
// не грузится. Сюда же ведут закладки на удалённый старый дашборд.
const dashboardRescuePath = "/dashboard/rescue/"

func registerDashboardRoutes(mux *http.ServeMux, d Deps, entrance *remoteRateLimiter) {
	dashAuth := DashboardAuthMiddleware(d.DashboardToken, d.Logger)
	mux.Handle("GET /dashboard", requestIDMiddleware()(http.RedirectHandler("/dashboard/", http.StatusFound)))
	// Веб-управление = мини-апп в браузере: оболочка данных не несёт, как
	// /miniapp/, поэтому без авторизации; вход делает само приложение.
	shell := webShellHandler(d.Logger)
	mux.Handle("GET /dashboard/{$}", requestIDMiddleware()(shell))
	mux.Handle("GET /dashboard/login", requestIDMiddleware()(shell))
	// Старый дашборд удалён: всё, что в нём было, живёт в приложении. Старые
	// закладки -- на аварийную страницу.
	toRescue := requestIDMiddleware()(http.RedirectHandler(dashboardRescuePath, http.StatusFound))
	mux.Handle("GET /dashboard/classic", toRescue)
	mux.Handle("GET /dashboard/classic/{rest...}", toRescue)
	mux.Handle("GET /dashboard/rescue", toRescue)
	mux.Handle("GET "+dashboardRescuePath+"{$}", requestIDMiddleware()(rescuePageHandler()))
	entranceLimit := remoteRateLimitMiddleware(entrance, d.Logger)
	mux.Handle("POST /v1/dashboard/login", requestIDMiddleware()(entranceLimit(noStoreAuthHeaders(dashboardLoginHandler(d)))))
	// Обмен личной ссылки на обычную сессию дашборда. Вход публичный по
	// построению -- гейт у него сам грант, поэтому лимит попыток здесь не
	// украшение, а часть защиты.
	mux.Handle("POST /v1/dashboard/web-link/redeem", requestIDMiddleware()(entranceLimit(noStoreAuthHeaders(webLinkRedeemHandler(d)))))
	mux.Handle("POST /v1/dashboard/logout", requestIDMiddleware()(noStoreAuthHeaders(dashboardLogoutHandler())))
	mux.Handle("GET /v1/dashboard/summary", requestIDMiddleware()(dashAuth(dashboardSummaryHandler(d))))
	mux.Handle("PUT /v1/dashboard/agents/{nickname}", requestIDMiddleware()(dashAuth(dashboardEditAgentHandler(d))))
	mux.Handle("POST /v1/dashboard/agents/{nickname}/deploy", requestIDMiddleware()(dashAuth(wizardDeployHandler(d))))
	mux.Handle("POST /v1/dashboard/agents/{nickname}/deploy/cancel", requestIDMiddleware()(dashAuth(dashboardCancelDeployHandler(d))))
	mux.Handle("GET /v1/dashboard/agents/{nickname}/dns-job", requestIDMiddleware()(dashAuth(dashboardGetDNSJobHandler(d))))
	mux.Handle("POST /v1/dashboard/agents/{nickname}/dns-job", requestIDMiddleware()(dashAuth(dashboardSetDNSJobHandler(d))))
	mux.Handle("DELETE /v1/dashboard/agents/{nickname}/dns-job", requestIDMiddleware()(dashAuth(dashboardDeleteDNSJobHandler(d))))
	mux.Handle("POST /v1/dashboard/backend/deploy", requestIDMiddleware()(dashAuth(wizardBackendDeployHandler(d))))
	mux.Handle("POST /v1/dashboard/agents/{nickname}/commands", requestIDMiddleware()(dashAuth(dashboardCommandHandler(d))))
	mux.Handle("POST /v1/dashboard/agents/{nickname}/maintenance", requestIDMiddleware()(dashAuth(wizardMaintenanceHandler(d))))
	mux.Handle("GET /v1/dashboard/commands/{cmd_id}", requestIDMiddleware()(dashAuth(wizardCmdResultHandler(d))))
	// Router-provisioning engine (register/install a new router, poll its
	// progress, repair repoint/reinstall — see internal/backend/provision and
	// provision_handler.go). Same dashAuth-gated pattern as every other
	// operator-only endpoint above: never exposed unauthenticated.
	mux.Handle("POST /v1/dashboard/provision", requestIDMiddleware()(dashAuth(dashboardProvisionHandler(d))))
	mux.Handle("GET /v1/dashboard/provision/{job_id}", requestIDMiddleware()(dashAuth(dashboardProvisionPollHandler(d))))
	mux.Handle("POST /v1/dashboard/agents/{nickname}/repair", requestIDMiddleware()(dashAuth(dashboardRepairHandler(d))))
}

// dashboardCancelDeployHandler cancels a pending agent deploy: it drops any
// queued self_update (so it never fires when a sleeping mobile agent wakes) and
// unconditionally clears the pending_version marker. Idempotent — returns 200
// with cleared=false if there was nothing pending.
func dashboardCancelDeployHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, errCodeMethodNotAll, "method not allowed")
			return
		}
		if d.DB == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "db_not_configured", "db not configured")
			return
		}
		nickname := r.PathValue("nickname")
		if nickname == "" {
			writeJSONError(w, http.StatusBadRequest, errCodeBadJSON, "nickname required")
			return
		}
		u, err := d.DB.Users().GetByNickname(nickname)
		if err != nil {
			if errors.Is(err, db.ErrUserNotFound) {
				writeJSONError(w, http.StatusNotFound, "user_not_found", "nickname not registered")
				return
			}
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, err.Error())
			return
		}
		if u == nil {
			writeJSONError(w, http.StatusNotFound, "user_not_found", "nickname not registered")
			return
		}
		cleared, dropped, err := cancelAgentDeploy(d, u)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, err.Error())
			return
		}
		if d.Logger != nil {
			d.Logger.Info("dashboard cancel pending deploy",
				"nickname", nickname, "user_id", u.ID, "cleared", cleared, "dropped_commands", dropped)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(struct {
			OK              bool `json:"ok"`
			Cleared         bool `json:"cleared"`
			DroppedCommands int  `json:"dropped_commands"`
		}{OK: true, Cleared: cleared, DroppedCommands: dropped})
	}
}

func dashboardLoginHandler(d Deps) http.Handler {
	type loginRequest struct {
		Token string `json:"token"`
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !requireJSONContentType(w, r) {
			return
		}
		var req loginRequest
		if !decodeWizardJSON(w, r, &req) {
			return
		}
		if req.Token == "" || subtle.ConstantTimeCompare([]byte(req.Token), []byte(d.DashboardToken)) != 1 {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "unauthorized")
			return
		}
		http.SetCookie(w, dashboardSessionCookie(r, d.DashboardToken))
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(struct {
			OK bool `json:"ok"`
		}{OK: true})
	})
}

func dashboardLogoutHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Гасим и куку мини-аппа: в веб-управлении она главнее куки дашборда,
		// и оставленная вернула бы человека в приложение сразу после «Выйти».
		for _, name := range []string{dashboardSessionCookieName, miniappSessionCookieName} {
			http.SetCookie(w, &http.Cookie{
				Name:     name,
				Value:    "",
				Path:     "/",
				MaxAge:   -1,
				HttpOnly: true,
				SameSite: http.SameSiteStrictMode,
			})
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func dashboardSessionCookie(r *http.Request, token string) *http.Cookie {
	return &http.Cookie{
		Name:     dashboardSessionCookieName,
		Value:    dashboardSessionValue(token, dashboardNow().Add(dashboardSessionTTL)),
		Path:     "/",
		MaxAge:   int(dashboardSessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   requestIsHTTPS(r),
		SameSite: http.SameSiteStrictMode,
	}
}

func dashboardSessionValid(r *http.Request, token string) bool {
	cookie, err := r.Cookie(dashboardSessionCookieName)
	if err != nil || cookie.Value == "" {
		return false
	}
	parts := strings.Split(cookie.Value, ":")
	if len(parts) != 3 || parts[0] != "v3" {
		return false
	}
	expUnix, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return false
	}
	expiresAt := time.Unix(expUnix, 0).UTC()
	if !dashboardNow().Before(expiresAt) {
		return false
	}
	want := dashboardSessionValue(token, expiresAt)
	return subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(want)) == 1
}

// dashboardSessionEpoch is a server-side secret mixed into every session HMAC.
// It is random per process start and can be rotated on demand, which lets the
// operator invalidate ALL outstanding dashboard sessions (e.g. a cookie leaked
// from a browser) without rotating the dashboard token itself (SEC-05). A side
// effect is that a backend restart logs dashboard sessions out — acceptable for
// an operator-driven tool, and a mild hardening on its own.
var (
	dashboardSessionEpochMu sync.RWMutex
	dashboardSessionEpoch   = newDashboardSessionEpoch()
)

func newDashboardSessionEpoch() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failure is near-impossible; fall back to a per-start value
		// so the epoch still differs across process lifetimes.
		return strconv.FormatInt(dashboardNow().UnixNano(), 16)
	}
	return hex.EncodeToString(b)
}

func currentDashboardSessionEpoch() string {
	dashboardSessionEpochMu.RLock()
	defer dashboardSessionEpochMu.RUnlock()
	return dashboardSessionEpoch
}

// RotateDashboardSessions invalidates every outstanding dashboard session
// cookie. Intended for "log out everywhere" without changing the token.
func RotateDashboardSessions() {
	dashboardSessionEpochMu.Lock()
	defer dashboardSessionEpochMu.Unlock()
	dashboardSessionEpoch = newDashboardSessionEpoch()
}

func dashboardSessionValue(token string, expiresAt time.Time) string {
	exp := strconv.FormatInt(expiresAt.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(token))
	_, _ = mac.Write([]byte("wg-monitor-dashboard-session-v1"))
	_, _ = mac.Write([]byte(":"))
	_, _ = mac.Write([]byte(currentDashboardSessionEpoch()))
	_, _ = mac.Write([]byte(":"))
	_, _ = mac.Write([]byte(exp))
	return "v3:" + exp + ":" + hex.EncodeToString(mac.Sum(nil))
}

func requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

type dashboardSummary struct {
	Status        string                   `json:"status"`
	Version       string                   `json:"version"`
	LatestVersion string                   `json:"latest_version"`
	GeneratedAt   string                   `json:"generated_at"`
	Totals        dashboardSummaryTotals   `json:"totals"`
	Telegram      dashboardTelegramSummary `json:"telegram"`
	Agents        []dashboardSummaryAgent  `json:"agents"`
	// Watchdog -- состояние сторожа heartbeat. Пустой указатель означает, что
	// сторож в этой сборке не подключён; молчащий сторож и сторож, которому
	// не о чем сообщить, снаружи выглядят одинаково, и панель -- единственное
	// место, где эту разницу видно без ssh на саму машину.
	Watchdog *dashboardWatchdog `json:"watchdog,omitempty"`
	// Notify -- дыры в доставке уведомлений. До переезда в личку их не
	// существовало: тема группы принимала всех и всегда. Теперь бот может
	// не иметь права написать человеку (Telegram отвечает 403, пока тот сам
	// не заговорил), а у роутера может не оказаться ни владельца, ни
	// операторов. Оба состояния тихие, и панель -- единственное место, где
	// их видно.
	Notify dashboardNotifyGaps `json:"notify"`
	// Backup -- состояние ночного бэкапа; нет поля -- источник не подключён.
	Backup *backupSummary `json:"backup,omitempty"`
	// DB -- размер state.db/WAL и фрагментация freelist для раннего предупреждения.
	DB *db.DBStats `json:"db,omitempty"`
}

type dashboardNotifyGaps struct {
	Unreachable []dashboardUnreachable `json:"unreachable"`
	// RoutersWithoutRecipients -- имена роутеров, которым уведомление
	// адресовать некому.
	RoutersWithoutRecipients      []string `json:"routers_without_recipients"`
	RoutersWithAllRecipientsMuted []string `json:"routers_with_all_recipients_muted"`
}

type dashboardUnreachable struct {
	TelegramUserID int64  `json:"telegram_user_id"`
	LastError      string `json:"last_error"`
	UpdatedAt      string `json:"updated_at"`
}

type dashboardWatchdog struct {
	Alive         bool   `json:"alive"`
	Reason        string `json:"reason"`
	ScansTotal    int64  `json:"scans_total"`
	LastScanAt    string `json:"last_scan_at,omitempty"`
	LastScanMs    int64  `json:"last_scan_ms"`
	StaleUsers    int64  `json:"stale_users"`
	Suppressed    int64  `json:"suppressed_users"`
	SleepSent     int64  `json:"sleep_sent_total"`
	OfflineSent   int64  `json:"offline_sent_total"`
	OfflineErrors int64  `json:"offline_errors_total"`
	// LastOfflineError* -- почему не ушло последнее «роутер не на связи», по
	// какому роутеру и когда. Без них offline_errors_total говорит только «что-то
	// падает», а причина остаётся в docker-логе Pi, куда удалённо не попасть.
	// Пусто, пока ни одна отправка не упала.
	LastOfflineError       string `json:"last_offline_error,omitempty"`
	LastOfflineErrorRouter string `json:"last_offline_error_router,omitempty"`
	LastOfflineErrorAt     string `json:"last_offline_error_at,omitempty"`
	// «Могло дойти» -- не ошибка: отдельно от offline_errors_total.
	OfflineMaybeDelivered           int64  `json:"offline_maybe_delivered_total"`
	LastOfflineMaybeDelivered       string `json:"last_offline_maybe_delivered,omitempty"`
	LastOfflineMaybeDeliveredRouter string `json:"last_offline_maybe_delivered_router,omitempty"`
	LastOfflineMaybeDeliveredAt     string `json:"last_offline_maybe_delivered_at,omitempty"`
}

type dashboardTelegramSummary struct {
	PrimaryChatID int64   `json:"primary_chat_id"`
	ExtraChatIDs  []int64 `json:"extra_chat_ids"`
}

type dashboardSummaryTotals struct {
	Agents         int `json:"agents"`
	Online         int `json:"online"`
	Sleeping       int `json:"sleeping"`
	Offline        int `json:"offline"`
	Alerts         int `json:"alerts"`
	PendingDeploys int `json:"pending_deploys"`
}

type dashboardSummaryAgent struct {
	ID       int64  `json:"id"`
	Nickname string `json:"nickname"`
	Kind     string `json:"kind"`
	Status   string `json:"status"`
	// Stale -- отчёт устарел по тем же порогам, что offline/sleeping, и
	// независимо от тревог: status "alert" у молчащего роутера не значит, что
	// он на связи (MINI-01). Без omitempty: false тоже ответ.
	Stale bool `json:"stale"`
	// Reach -- каким был бы status без тревог: online | sleeping | offline
	// по возрасту отчёта и порогам static/mobile. Фронт берёт его, если есть.
	Reach            string              `json:"reach"`
	ExpectedExitIP   string              `json:"expected_exit_ip"`
	AWGIface         string              `json:"awg_iface"`
	LastSeenAt       *time.Time          `json:"last_seen_at,omitempty"`
	LastSeenAgeSec   *int64              `json:"last_seen_age_sec,omitempty"`
	SSHHost          string              `json:"ssh_host"`
	SSHPort          int64               `json:"ssh_port"`
	SSHUser          string              `json:"ssh_user"`
	Arch             string              `json:"arch"`
	AgentVersion     string              `json:"agent_version"`
	Ring             string              `json:"ring"`
	PendingVersion   string              `json:"pending_version"`
	PendingSince     string              `json:"pending_since"`
	LastDeploy       string              `json:"last_deploy"`
	DeployMode       string              `json:"deploy_mode"`
	AWGMURL          string              `json:"awgm_url"`
	AWGMAuth         string              `json:"awgm_auth"`
	ExpectedMAC      string              `json:"expected_mac"`
	TelegramChatID   int64               `json:"telegram_chat_id"`
	TelegramThreadID int64               `json:"telegram_thread_id"`
	HasTopic         bool                `json:"has_topic"`
	ActiveIncidents  []dashboardIncident `json:"active_incidents"`
	PendingDNSJob    *db.PendingDNSJob   `json:"pending_dns_job,omitempty"`
	// Updates -- кому в парке пора обновляться, из снимка версий. Пустой
	// список означает «новостей нет»; про то, почему про какой-то компонент
	// неизвестно, админ читает на экране самого роутера.
	Updates []dashboardUpdateRow `json:"updates,omitempty"`
}

type dashboardIncident struct {
	CheckName string `json:"check_name"`
	HardSince string `json:"hard_since"`
	FailCount int    `json:"fail_count"`
}

type dashboardStatusPolicy struct {
	StaticStaleAfter   time.Duration
	MobileStaleAfter   time.Duration
	MobileOfflineAfter time.Duration
}

const (
	defaultDashboardStaticStaleAfter   = 5 * time.Minute
	defaultDashboardMobileStaleAfter   = 30 * time.Minute
	defaultDashboardMobileOfflineAfter = 24 * time.Hour
)

func dashboardStatusPolicyFromDeps(d Deps) dashboardStatusPolicy {
	p := dashboardStatusPolicy{
		StaticStaleAfter:   defaultDashboardStaticStaleAfter,
		MobileStaleAfter:   defaultDashboardMobileStaleAfter,
		MobileOfflineAfter: defaultDashboardMobileOfflineAfter,
	}
	if d.DashboardStaleAfterStatic > 0 {
		p.StaticStaleAfter = d.DashboardStaleAfterStatic
	}
	if d.DashboardStaleAfterMobile > 0 {
		p.MobileStaleAfter = d.DashboardStaleAfterMobile
	}
	if p.MobileOfflineAfter < p.MobileStaleAfter {
		p.MobileOfflineAfter = p.MobileStaleAfter
	}
	return p
}

func dashboardSummaryHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.DB == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "db_not_configured", "db not configured")
			return
		}
		resp, err := buildDashboardSummary(d.DB, time.Now().UTC(), dashboardStatusPolicyFromDeps(d))
		if err != nil {
			if d.Logger != nil {
				d.Logger.Error("dashboard summary failed", "err", err)
			}
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "dashboard summary failed")
			return
		}
		// Свой дедлайн: сводка о парке не должна ждать GitHub дольше пары
		// секунд -- строка «доступна версия N» справочная, а парк нужен всегда.
		lookupCtx, cancelLookup := context.WithTimeout(r.Context(), dashboardLatestLookupBudget)
		latest, err := lookupDashboardLatestVersion(lookupCtx)
		cancelLookup()
		if err != nil && d.Logger != nil {
			d.Logger.Warn("dashboard latest release lookup failed", "err", err)
		}
		if latest == "" {
			latest = serverVersion
		}
		resp.LatestVersion = latest
		// Кому в парке пора обновляться. Из снимка версий, не из GitHub по
		// каждому роутеру: сравнение берётся из общего кэша апстрима.
		dashboardRouterUpdates(r.Context(), d, resp.Agents)
		resp.Telegram = dashboardTelegramSummary{
			PrimaryChatID: d.TelegramPrimaryChatID,
			ExtraChatIDs:  append([]int64(nil), d.TelegramExtraChatIDs...),
		}
		if d.HeartbeatStats != nil {
			st := d.HeartbeatStats()
			verdict := heartbeat.Judge(st, time.Now().UTC())
			wd := &dashboardWatchdog{
				Alive:         verdict.Alive,
				Reason:        verdict.Reason,
				ScansTotal:    st.ScansTotal,
				LastScanMs:    st.LastScanMs,
				StaleUsers:    st.StaleUsers,
				Suppressed:    st.Suppressed,
				SleepSent:     st.SleepSent,
				OfflineSent:   st.OfflineSent,
				OfflineErrors: st.OfflineErrors,

				OfflineMaybeDelivered: st.OfflineMaybeDelivered,
			}
			if !st.LastScanAt.IsZero() {
				wd.LastScanAt = st.LastScanAt.Format(time.RFC3339)
			}
			if st.LastOfflineError != "" {
				wd.LastOfflineError = st.LastOfflineError
				wd.LastOfflineErrorRouter = st.LastOfflineErrorRouter
				wd.LastOfflineErrorAt = st.LastOfflineErrorAt.UTC().Format(time.RFC3339)
			}
			if st.LastOfflineMaybeDelivered != "" {
				wd.LastOfflineMaybeDelivered = st.LastOfflineMaybeDelivered
				wd.LastOfflineMaybeDeliveredRouter = st.LastOfflineMaybeDeliveredRouter
				wd.LastOfflineMaybeDeliveredAt = st.LastOfflineMaybeDeliveredAt.UTC().Format(time.RFC3339)
			}
			resp.Watchdog = wd
		}
		resp.Notify = buildDashboardNotifyGaps(d)
		if d.BackupStatus != nil {
			b := d.BackupStatus.Summary()
			resp.Backup = &b
		}
		if st, err := d.DB.Stats(r.Context()); err == nil {
			resp.DB = &st
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(resp)
	}
}

// buildDashboardNotifyGaps собирает дыры в доставке. Списки всегда массивы,
// даже пустые: панель их перебирает, а omitempty на срезе отдал бы null --
// на этих граблях проект уже стоял в ленте происшествий.
func buildDashboardNotifyGaps(d Deps) dashboardNotifyGaps {
	gaps := dashboardNotifyGaps{
		Unreachable:                   []dashboardUnreachable{},
		RoutersWithoutRecipients:      []string{},
		RoutersWithAllRecipientsMuted: []string{},
	}
	if d.DB == nil {
		return gaps
	}
	targets, err := d.DB.Unreachable().List()
	if err != nil {
		if d.Logger != nil {
			d.Logger.Warn("dashboard: unreachable list failed", "err", err)
		}
	} else {
		for _, t := range targets {
			gaps.Unreachable = append(gaps.Unreachable, dashboardUnreachable{
				TelegramUserID: t.TelegramUserID,
				LastError:      t.LastError,
				UpdatedAt:      t.UpdatedAt.Format(time.RFC3339),
			})
		}
	}
	users, err := d.DB.Users().GetAll()
	if err != nil {
		if d.Logger != nil {
			d.Logger.Warn("dashboard: users list failed", "err", err)
		}
		return gaps
	}
	for _, u := range users {
		// Без админа: он слышит все роутеры, и с ним этот список был бы пуст
		// всегда (notify.OwnerAndOperators).
		people, assigned, err := notify.OwnerAndOperators(d.DB, u.ID)
		if err != nil {
			if d.Logger != nil {
				d.Logger.Warn("dashboard: recipients lookup failed", "user_id", u.ID, "err", err)
			}
			continue
		}
		if len(people) > 0 {
			continue
		}
		if assigned > 0 {
			gaps.RoutersWithAllRecipientsMuted = append(gaps.RoutersWithAllRecipientsMuted, u.Nickname)
		} else {
			gaps.RoutersWithoutRecipients = append(gaps.RoutersWithoutRecipients, u.Nickname)
		}
	}
	return gaps
}

func buildDashboardSummary(database *db.DB, now time.Time, policy dashboardStatusPolicy) (dashboardSummary, error) {
	users, err := database.Users().GetAll()
	if err != nil {
		return dashboardSummary{}, err
	}
	hards, err := database.State().AllActiveHard()
	if err != nil {
		return dashboardSummary{}, err
	}
	jobs, err := database.PendingDNSJobs().ListAll()
	if err != nil {
		return dashboardSummary{}, err
	}
	jobsByUser := make(map[int64]*db.PendingDNSJob, len(jobs))
	for i := range jobs {
		j := jobs[i]
		jobsByUser[j.UserID] = &j
	}
	hardsByUser := make(map[int64][]dashboardIncident)
	for _, hard := range hards {
		incident := dashboardIncident{
			CheckName: hard.CheckName,
			FailCount: hard.FailCount,
		}
		if !hard.HardSince.IsZero() {
			incident.HardSince = hard.HardSince.UTC().Format(time.RFC3339)
		}
		hardsByUser[hard.UserID] = append(hardsByUser[hard.UserID], incident)
	}

	resp := dashboardSummary{
		Status:      "ok",
		Version:     serverVersion,
		GeneratedAt: now.UTC().Format(time.RFC3339),
	}
	for _, user := range users {
		agent := dashboardAgentFromUser(user, hardsByUser[user.ID], now, policy)
		agent.PendingDNSJob = jobsByUser[user.ID]
		resp.Agents = append(resp.Agents, agent)
		resp.Totals.Agents++
		switch agent.Status {
		case "alert":
			resp.Totals.Alerts++
		case "online":
			resp.Totals.Online++
		case "sleeping":
			resp.Totals.Sleeping++
		case "offline":
			resp.Totals.Offline++
		}
		if agent.PendingVersion != "" {
			resp.Totals.PendingDeploys++
		}
	}
	return resp, nil
}

type dashboardGitHubRelease struct {
	TagName     string    `json:"tag_name"`
	PublishedAt time.Time `json:"published_at"`
	Draft       bool      `json:"draft"`
}

type dashboardLatestCache struct {
	version  string
	at       time.Time
	failedAt time.Time
}

const dashboardLatestCacheTTL = 5 * time.Minute

// Пауза после неудачного похода за списком релизов. Панель парка не имеет
// права зависеть от доступности GitHub: когда сеть до api.github.com
// пропадала, КАЖДЫЙ запрос сводки ждал полный таймаут в 12 секунд, а релей
// рвал соединение раньше -- дашборд переставал открываться целиком из-за
// одной справочной строки «доступна версия N».
const dashboardLatestFailTTL = 2 * time.Minute

// Верхняя граница на сам поход: сводка -- это ответ о парке, и справочная
// строка не должна задерживать его дольше пары секунд.
const dashboardLatestLookupBudget = 3 * time.Second
const dashboardGitHubReleasesURL = "https://api.github.com/repos/Jkaotlic/wg-monitor/releases?per_page=30"
const maxDashboardGitHubReleaseListBytes = 1 << 20

var (
	lookupDashboardLatestVersion = fetchDashboardLatestVersion
	dashboardLatestMu            sync.Mutex
	dashboardLatestCached        dashboardLatestCache
)

// SetLatestVersionLookup подменяет поход за последним выпуском. Нужен
// песочнице мини-аппа (cmd/miniapp-sandbox, флаг -latest): приёмка раскладки
// не должна зависеть от сети и от того, какой выпуск сегодня последний.
// Боевой бэкенд его не зовёт.
func SetLatestVersionLookup(fn func(ctx context.Context) (string, error)) {
	if fn != nil {
		lookupDashboardLatestVersion = fn
	}
}

func fetchDashboardLatestVersion(ctx context.Context) (string, error) {
	return cachedDashboardLatestVersion(ctx, fetchDashboardLatestVersionUncached, time.Now())
}

// cachedDashboardLatestVersion -- кэш поверх похода в сеть, с памятью о
// неудаче. Свежий кэш отдаётся без сети; после недавнего провала сеть не
// трогается вовсе, и наружу идёт последняя известная версия (пустая, если её
// никогда не было) -- без ошибки, потому что для сводки это не поломка.
func cachedDashboardLatestVersion(ctx context.Context, fetch func(context.Context) (string, error), now time.Time) (string, error) {
	dashboardLatestMu.Lock()
	cached := dashboardLatestCached
	dashboardLatestMu.Unlock()

	if cached.version != "" && now.Sub(cached.at) < dashboardLatestCacheTTL {
		return cached.version, nil
	}
	if !cached.failedAt.IsZero() && now.Sub(cached.failedAt) < dashboardLatestFailTTL {
		return cached.version, nil
	}

	version, err := fetch(ctx)
	dashboardLatestMu.Lock()
	if err != nil {
		dashboardLatestCached.failedAt = now
	} else {
		dashboardLatestCached = dashboardLatestCache{version: version, at: now}
	}
	dashboardLatestMu.Unlock()
	if err != nil {
		return "", err
	}
	return version, nil
}

func fetchDashboardLatestVersionUncached(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dashboardGitHubReleasesURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "wg-monitor-dashboard/"+serverVersion)
	// Shares releaseFetchTransport (release_verify.go): api.github.com is the
	// same dual-stack GitHub infra whose IPv6 path blackholes TLS from some
	// networks, and this call gates provisioning (provision_handler.go resolves
	// the version here first). Pinning IPv4 removes the stall that made the old
	// 4s deadline fire; the timeout is loosened to 12s as a backstop for a
	// genuinely slow-but-working handshake — the 5-minute cache above keeps
	// cold fetches rare, so the dashboard stays responsive.
	client := &http.Client{Timeout: 12 * time.Second, Transport: releaseFetchTransport}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("github releases: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("github releases HTTP %d", resp.StatusCode)
	}
	return decodeDashboardLatestRelease(resp.Body)
}

func decodeDashboardLatestRelease(r io.Reader) (string, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxDashboardGitHubReleaseListBytes+1))
	if err != nil {
		return "", err
	}
	if len(body) > maxDashboardGitHubReleaseListBytes {
		return "", fmt.Errorf("github releases response too large: limit %d bytes", maxDashboardGitHubReleaseListBytes)
	}
	var releases []dashboardGitHubRelease
	if err := json.Unmarshal(body, &releases); err != nil {
		return "", fmt.Errorf("decode github releases: %w", err)
	}
	version := dashboardOperatorLatestRelease(releases)
	if version == "" {
		return "", errors.New("github releases returned no usable tags")
	}
	return version, nil
}

func dashboardOperatorLatestRelease(releases []dashboardGitHubRelease) string {
	var best dashboardGitHubRelease
	for _, rel := range releases {
		if rel.Draft || rel.TagName == "" {
			continue
		}
		if best.TagName == "" || dashboardReleaseNewer(rel, best) {
			best = rel
		}
	}
	return best.TagName
}

func dashboardReleaseNewer(a, b dashboardGitHubRelease) bool {
	if sameDashboardRCSeries(a.TagName, b.TagName) {
		return compareDashboardReleaseTags(a.TagName, b.TagName) > 0
	}
	if !a.PublishedAt.IsZero() || !b.PublishedAt.IsZero() {
		if a.PublishedAt.After(b.PublishedAt) {
			return true
		}
		if a.PublishedAt.Before(b.PublishedAt) {
			return false
		}
	}
	return compareDashboardReleaseTags(a.TagName, b.TagName) > 0
}

func sameDashboardRCSeries(a, b string) bool {
	ar, aok := parseDashboardReleaseTagRank(a)
	br, bok := parseDashboardReleaseTagRank(b)
	if !aok || !bok || !strings.Contains(a, "-rc") || !strings.Contains(b, "-rc") {
		return false
	}
	for i := 0; i < 3; i++ {
		if ar[i] != br[i] {
			return false
		}
	}
	return true
}

func compareDashboardReleaseTags(a, b string) int {
	av, aok := parseDashboardReleaseTagRank(a)
	bv, bok := parseDashboardReleaseTagRank(b)
	if !aok || !bok {
		return strings.Compare(a, b)
	}
	for i := range av {
		if av[i] > bv[i] {
			return 1
		}
		if av[i] < bv[i] {
			return -1
		}
	}
	return 0
}

func parseDashboardReleaseTagRank(tag string) ([4]int, bool) {
	var rank [4]int
	tag = strings.TrimPrefix(strings.TrimSpace(tag), "v")
	main, rcRaw, hasRC := strings.Cut(tag, "-rc")
	parts := strings.Split(main, ".")
	if len(parts) != 3 {
		return rank, false
	}
	for i, p := range parts {
		n, ok := parseDashboardReleaseRankNumber(p)
		if !ok {
			return rank, false
		}
		rank[i] = n
	}
	if !hasRC {
		rank[3] = 1 << 30
		return rank, true
	}
	rc, ok := parseDashboardReleaseRankNumber(rcRaw)
	if !ok {
		return rank, false
	}
	rank[3] = rc
	return rank, true
}

func parseDashboardReleaseRankNumber(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for _, ch := range s {
		if ch < '0' || ch > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}

func dashboardAgentFromUser(user db.User, incidents []dashboardIncident, now time.Time, policy dashboardStatusPolicy) dashboardSummaryAgent {
	age := dashboardLastSeenAge(user, now)
	// Сначала -- что говорит возраст отчёта; тревога перекрывает status, но
	// не stale.
	status := "online"
	if age == nil {
		status = "offline"
	} else if user.IsMobile() {
		gap := time.Duration(*age) * time.Second
		if gap >= policy.MobileOfflineAfter {
			status = "offline"
		} else if gap >= policy.MobileStaleAfter {
			status = "sleeping"
		}
	} else if time.Duration(*age)*time.Second >= policy.StaticStaleAfter {
		status = "offline"
	}
	reach := status
	stale := status != "online"
	if len(incidents) > 0 {
		status = "alert"
	}

	var lastSeenAge *int64
	if age != nil {
		v := *age
		lastSeenAge = &v
	}

	agent := dashboardSummaryAgent{
		ID:              user.ID,
		Nickname:        user.Nickname,
		Kind:            user.Kind,
		Status:          status,
		Stale:           stale,
		Reach:           reach,
		ExpectedExitIP:  user.ExpectedExitIP,
		AWGIface:        user.AWGIface,
		LastSeenAt:      utcTimePtr(user.LastSeenAt),
		LastSeenAgeSec:  lastSeenAge,
		SSHHost:         stringValue(user.SSHHost),
		SSHPort:         int64Value(user.SSHPort),
		SSHUser:         stringValue(user.SSHUser),
		Arch:            stringValue(user.Arch),
		AgentVersion:    stringValue(user.LastDeployedVersion),
		Ring:            stringValue(user.Ring),
		PendingVersion:  stringValue(user.PendingVersion),
		PendingSince:    stringValue(user.PendingSince),
		LastDeploy:      stringValue(user.LastDeploy),
		DeployMode:      stringValue(user.DeployMode),
		AWGMURL:         safeDashboardAWGMURL(stringValue(user.AWGMURL)),
		AWGMAuth:        stringValue(user.AWGMAuth),
		ExpectedMAC:     stringValue(user.ExpectedMAC),
		HasTopic:        user.TelegramThreadID != nil && *user.TelegramThreadID != 0,
		ActiveIncidents: incidents,
	}
	if user.TelegramChatID != nil {
		agent.TelegramChatID = *user.TelegramChatID
	}
	if user.TelegramThreadID != nil {
		agent.TelegramThreadID = *user.TelegramThreadID
	}
	return agent
}

func safeDashboardAWGMURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if err := validateDashboardAWGMURL(raw); err != nil {
		return ""
	}
	return raw
}

func dashboardLastSeenAge(user db.User, now time.Time) *int64 {
	if user.LastSeenAt == nil {
		return nil
	}
	age := int64(now.UTC().Sub(user.LastSeenAt.UTC()).Seconds())
	if age < 0 {
		age = 0
	}
	return &age
}

// dashboardEditAgentReq carries the operator-editable router/deploy metadata.
// System-managed fields (versions, pending deploy markers) are intentionally
// absent — the handler preserves them from the current row.
type dashboardEditAgentReq struct {
	Kind             string `json:"kind"`
	TelegramThreadID int64  `json:"telegram_thread_id"`
	DeployMode       string `json:"deploy_mode"`
	AWGMURL          string `json:"awgm_url"`
	AWGMAuth         string `json:"awgm_auth"`
	SSHHost          string `json:"ssh_host"`
	SSHPort          int64  `json:"ssh_port"`
	SSHUser          string `json:"ssh_user"`
	Arch             string `json:"arch"`
	Ring             string `json:"ring"`
	ExpectedMAC      string `json:"expected_mac"`
}

// validateAgentEdit -- проверки правки метаданных роутера без HTTP; общие у
// дашборда и мини-аппа. Нормализует Kind и Arch на месте.
func validateAgentEdit(req *dashboardEditAgentReq) *repairStartError {
	req.Kind = strings.TrimSpace(req.Kind)
	if req.Kind != "" && !db.IsValidKind(req.Kind) {
		return &repairStartError{http.StatusBadRequest, "invalid_kind", "kind must be static or mobile"}
	}
	arch, err := normalizeAgentDeployArch(req.Arch)
	if err != nil {
		return &repairStartError{http.StatusBadRequest, "invalid_arch", err.Error()}
	}
	req.Arch = arch
	if err := validateDashboardAWGMURL(req.AWGMURL); err != nil {
		return &repairStartError{http.StatusBadRequest, "invalid_awgm_url", err.Error()}
	}
	return nil
}

// dashboardEditAgentHandler updates an existing agent's router/deploy metadata
// (AWG Manager URL = router domain, SSH host, arch, ring, deploy mode, expected
// MAC, telegram topic) without re-enrolling. It merges with the current row so
// blank fields are preserved — UpdateDeployInfo overwrites ring/deploy_mode/
// awgm_*/expected_mac unconditionally, which would otherwise wipe them on a
// partial edit. Pair with the update_backend_url command to "resurrect" an
// agent after its domain changes.
func dashboardEditAgentHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			writeJSONError(w, http.StatusMethodNotAllowed, errCodeMethodNotAll, "method not allowed")
			return
		}
		if d.DB == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "db_not_configured", "db not configured")
			return
		}
		nickname := r.PathValue("nickname")
		if nickname == "" {
			writeJSONError(w, http.StatusBadRequest, errCodeBadJSON, "nickname required")
			return
		}
		if !requireJSONContentType(w, r) {
			return
		}
		var req dashboardEditAgentReq
		if !decodeWizardJSON(w, r, &req) {
			return
		}
		if serr := validateAgentEdit(&req); serr != nil {
			writeJSONError(w, serr.Status, serr.Code, serr.Message)
			return
		}
		current, err := d.DB.Users().GetByNickname(nickname)
		if err != nil {
			if errors.Is(err, db.ErrUserNotFound) {
				writeJSONError(w, http.StatusNotFound, "user_not_found", "nickname not registered")
				return
			}
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, err.Error())
			return
		}
		if current == nil {
			writeJSONError(w, http.StatusNotFound, "user_not_found", "nickname not registered")
			return
		}
		if d.testDashboardEditRead != nil {
			d.testDashboardEditRead() // крючок теста гонки DEP-02
		}
		if err := d.DB.Users().UpdateAgentMetadata(nickname, dashboardEditMetadata(req)); err != nil {
			if errors.Is(err, db.ErrUserNotFound) {
				writeJSONError(w, http.StatusNotFound, "user_not_found", "nickname not registered")
				return
			}
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, err.Error())
			return
		}
		if d.Logger != nil {
			d.Logger.Info("dashboard agent edited", "nickname", nickname)
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// dashboardEditMetadata -- правка из запроса; пустое поле -- «не менять»
// (UpdateAgentMetadata сливает с текущим значением в самой записи, DEP-02).
func dashboardEditMetadata(req dashboardEditAgentReq) db.AgentMetadata {
	return db.AgentMetadata{
		Kind:        req.Kind,
		ThreadID:    req.TelegramThreadID,
		SSHHost:     strings.TrimSpace(req.SSHHost),
		SSHPort:     req.SSHPort,
		SSHUser:     strings.TrimSpace(req.SSHUser),
		Arch:        strings.TrimSpace(req.Arch),
		Ring:        strings.TrimSpace(req.Ring),
		DeployMode:  strings.TrimSpace(req.DeployMode),
		AWGMURL:     strings.TrimSpace(req.AWGMURL),
		AWGMAuth:    strings.TrimSpace(req.AWGMAuth),
		ExpectedMAC: strings.TrimSpace(req.ExpectedMAC),
	}
}

func validateDashboardAWGMURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("AWG Manager URL must be an absolute http(s) URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("AWG Manager URL scheme must be http or https")
	}
	return nil
}

func stringValue(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func int64Value(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

func utcTimePtr(v *time.Time) *time.Time {
	if v == nil {
		return nil
	}
	out := v.UTC()
	return &out
}
