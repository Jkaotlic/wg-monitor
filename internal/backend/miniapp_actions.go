package backend

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/alertaction"
	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/internal/backend/notify"
	"github.com/Jkaotlic/wg-monitor/internal/backend/tg"
)

// miniappEmptyKeyboard is the explicitly-empty inline keyboard used to strip
// buttons from an alert message. Telegram's editMessageReplyMarkup rejects a
// zero-value InlineKeyboardMarkup{} (which marshals to
// {"inline_keyboard":null}); an explicit empty slice
// ({"inline_keyboard":[]}) is the form the Bot API accepts — the same one
// the callback router's post-action edits already rely on
// (internal/backend/callbacks/router.go).
var miniappEmptyKeyboard = tg.InlineKeyboardMarkup{InlineKeyboard: [][]tg.InlineKeyboardButton{}}

// adminOnlyMuteKeyboard -- клавиатура из одного ряда «Не писать мне про этот
// роутер» (B7a). Под тревогой у админа этот ряд есть всегда (рассылка
// дописывает его поверх обычных кнопок, notify.withAdminMuteRow) — полная
// зачистка до miniappEmptyKeyboard, как у остальных получателей, стирала бы
// его: владелец, снявший тревогу через приложение, молча забирал бы у
// админа кнопку выключения до следующей тревоги по этому роутеру.
func adminOnlyMuteKeyboard(routerUserID int64) *tg.InlineKeyboardMarkup {
	return &tg.InlineKeyboardMarkup{InlineKeyboard: [][]tg.InlineKeyboardButton{{
		{Text: notify.AdminMuteButtonText, CallbackData: notify.AdminMuteCallbackData(routerUserID)},
	}}}
}

// miniappIncident is the enriched incident shape exposed by the mini-app:
// includes current suppression state so the UI can render "silenced until X" /
// "acked" instead of blindly offering action buttons.
type miniappIncident struct {
	CheckName     string     `json:"check_name"`
	HardSince     *time.Time `json:"hard_since,omitempty"`
	FailCount     int        `json:"fail_count"`
	SilencedUntil *time.Time `json:"silenced_until,omitempty"`
	Acked         bool       `json:"acked"`
}

func miniappIncidentFromState(st db.IncidentState) miniappIncident {
	return miniappIncident{
		CheckName:     st.CheckName,
		HardSince:     st.HardSince,
		FailCount:     st.ConsecutiveFails,
		SilencedUntil: st.SilencedUntil,
		Acked:         st.Acked,
	}
}

type miniappIncidentResp struct {
	Incident miniappIncident `json:"incident"`
}

var miniappSilenceTTLs = map[string]time.Duration{
	"1h":  time.Hour,
	"4h":  4 * time.Hour,
	"24h": 24 * time.Hour,
}

// miniappIncidentAction is the shared spine for silence/ack/mute: it resolves +
// access-checks the (router, check), loads the incident state, applies the
// caller-supplied mutation, saves, best-effort-syncs the Telegram message, and
// returns the updated incident. mutate returns the new state + the status line
// used for the breadcrumb; role -- кто нажал (alertaction.RoleAdmin или роль
// db.RouterAccessRole), им подписана строка тишины (BOT-07).
func miniappIncidentAction(d Deps, w http.ResponseWriter, r *http.Request, mutate func(st db.IncidentState, role string) (db.IncidentState, string)) {
	telegramUserID, _ := miniappUserFromContext(r.Context())
	routerID, ok := parseMiniappRouterID(r)
	check := r.PathValue("check")
	if !ok || check == "" || !miniappRouterAllowed(d, telegramUserID, routerID) {
		writeJSONError(w, http.StatusNotFound, "not_found", "router not found")
		return
	}
	st, err := d.DB.State().Get(routerID, check)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "state lookup failed")
		return
	}
	if st.CurrentStatus != "hard" {
		writeJSONError(w, http.StatusNotFound, "incident_not_active", "incident is no longer active")
		return
	}
	newSt, statusLine := mutate(st, miniappActorRole(d, telegramUserID, routerID))
	if err := d.DB.State().Save(routerID, check, newSt); err != nil {
		writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "state save failed")
		return
	}
	miniappSyncAlertMessage(d, r, routerID, check, statusLine)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(miniappIncidentResp{Incident: miniappIncidentFromState(newSt)})
}

// miniappActorRole -- кто действует из приложения: админ из конфига, иначе
// роль на роутере. Доступ уже проверен (miniappRouterAllowed); ошибка чтения
// роли -- пустая роль, строка тишины тогда без подписи, а не с чужой.
func miniappActorRole(d Deps, telegramUserID, routerID int64) string {
	if miniappIsAdmin(telegramUserID, d.TelegramAdminUserID) {
		return alertaction.RoleAdmin
	}
	role, err := d.DB.RouterAccessRole(routerID, telegramUserID)
	if err != nil {
		return ""
	}
	return role
}

// miniappSyncAlertMessage снимает кнопки с исходной тревоги и дописывает под
// ней строку о том, что человек сделал через приложение -- каждому получателю
// в его собственном сообщении.
//
// До переезда в личку адрес был один (тема группы) и хватало одного
// last_alert_msg_id. Теперь у каждого своё сообщение, и карту хранит таблица
// alert_messages. Всё best-effort: ошибки Bot API логируются, наружу не идут.
func miniappSyncAlertMessage(d Deps, r *http.Request, routerID int64, checkName, statusLine string) {
	if d.MiniappTG == nil || statusLine == "" || checkName == "" {
		return
	}
	// Кнопки снимаются ниже -- нить починки не должна вернуть их правкой
	// (BOT-06). Текст тревоги прежний: ответ уходит отдельным сообщением.
	if d.AlertMemory != nil {
		d.AlertMemory.NoteAlertAction(routerID, checkName, "")
	}
	msgs, err := d.DB.AlertMessages().List(routerID, checkName)
	if err != nil {
		if d.Logger != nil {
			d.Logger.Warn("miniapp: alert messages lookup failed", "router_id", routerID, "check", checkName, "err", err)
		}
		return
	}
	// Кто выключил уведомления по роутеру, не получает по нему ничего, в том
	// числе приписок к тревогам, пришедшим до выключения (spec D; final
	// review M2). Не прочитали выключатели -- лучше промолчать всем, чем
	// написать тому, кто просил тишины.
	muted, err := d.DB.NotifyMutes().MutedBy(routerID)
	if err != nil {
		if d.Logger != nil {
			d.Logger.Warn("miniapp: notify mutes lookup failed", "router_id", routerID, "err", err)
		}
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	breadcrumb := statusLine + " (через приложение)"
	for chatID, msgID := range msgs {
		if muted[chatID] {
			continue
		}
		kb := &miniappEmptyKeyboard
		if d.TelegramAdminUserID != 0 && chatID == d.TelegramAdminUserID {
			// Админу -- не пустая клавиатура, а ряд выключения (B7a): под
			// тревогой он есть всегда, и полная зачистка стирала бы его.
			kb = adminOnlyMuteKeyboard(routerID)
		}
		if err := d.MiniappTG.EditMessageReplyMarkup(ctx, chatID, msgID, kb); err != nil && d.Logger != nil {
			d.Logger.Warn("miniapp: strip alert buttons failed", "router_id", routerID, "telegram_user_id", chatID, "err", err)
		}
		mid := msgID
		if _, err := d.MiniappTG.SendMessage(ctx, chatID, nil, breadcrumb, "", &mid); err != nil && d.Logger != nil {
			d.Logger.Warn("miniapp: alert breadcrumb failed", "router_id", routerID, "telegram_user_id", chatID, "err", err)
		}
	}
}

func miniappSilenceHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		telegramUserID, _ := miniappUserFromContext(r.Context())
		routerID, ok := parseMiniappRouterID(r)
		check := r.PathValue("check")
		if !ok || check == "" || !miniappRouterAllowed(d, telegramUserID, routerID) {
			writeJSONError(w, http.StatusNotFound, "not_found", "router not found")
			return
		}
		var body struct {
			TTL string `json:"ttl"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid body")
			return
		}
		ttl, ok := miniappSilenceTTLs[body.TTL]
		if !ok {
			writeJSONError(w, http.StatusBadRequest, "bad_ttl", "ttl must be 1h, 4h or 24h")
			return
		}
		miniappIncidentAction(d, w, r, func(st db.IncidentState, role string) (db.IncidentState, string) {
			return alertaction.ApplySilence(st, ttl, time.Now(), role)
		})
	}
}

func miniappAckHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		miniappIncidentAction(d, w, r, func(st db.IncidentState, _ string) (db.IncidentState, string) {
			return alertaction.ApplyAck(st, time.Now())
		})
	}
}

func miniappMuteHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		miniappIncidentAction(d, w, r, func(st db.IncidentState, _ string) (db.IncidentState, string) {
			return alertaction.ApplyMute(st, d.MuteCutoffHour, time.Now())
		})
	}
}

type miniappTransition struct {
	Timestamp string `json:"ts"`     // RFC3339 UTC
	Status    string `json:"status"` // "ok" | "fail"
	Label     string `json:"label"`  // "в норме" | "сбой"
}

type miniappHistoryResp struct {
	Transitions []miniappTransition `json:"transitions"`
	Story       []incidentStoryStep `json:"story"`
	Truncated   bool                `json:"truncated"`
}

// miniappHistoryWindow bounds the history lookback (matches the callback
// History action's 24h window).
const miniappHistoryWindow = 24 * time.Hour

func miniappHistoryLabel(status string) string {
	if status == "fail" {
		return "сбой"
	}
	return "в норме"
}

func miniappHistoryHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		telegramUserID, _ := miniappUserFromContext(r.Context())
		routerID, ok := parseMiniappRouterID(r)
		check := r.PathValue("check")
		if !ok || check == "" || !miniappRouterAllowed(d, telegramUserID, routerID) {
			writeJSONError(w, http.StatusNotFound, "not_found", "router not found")
			return
		}
		if bypassLeakHidden(d, check) {
			// Тихий режим: истории этой проверки экран не видит.
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_ = json.NewEncoder(w).Encode(miniappHistoryResp{})
			return
		}
		events, err := d.DB.Events().ListSince(routerID, check, time.Now().Add(-miniappHistoryWindow))
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "history lookup failed")
			return
		}
		transitions, truncated := alertaction.Transitions(events)
		resp := miniappHistoryResp{Truncated: truncated}
		for _, tr := range transitions {
			resp.Transitions = append(resp.Transitions, miniappTransition{
				Timestamp: tr.TS.UTC().Format(time.RFC3339),
				Status:    tr.Status,
				Label:     miniappHistoryLabel(tr.Status),
			})
		}
		resp.Story = incidentStoryFromCheckRows(check, events)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(resp)
	}
}
