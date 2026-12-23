package notify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/internal/backend/tg"
)

const noticeLifetime = 48 * time.Hour

type notice struct {
	Check     string                   `json:"check"`
	HardSince time.Time                `json:"hard_since,omitempty"`
	Alert     bool                     `json:"alert,omitempty"`
	Phase     repairPhase              `json:"phase,omitempty"`
	Base      string                   `json:"base,omitempty"`
	Body      string                   `json:"body"`
	Action    string                   `json:"action,omitempty"`
	Mode      string                   `json:"parse_mode,omitempty"`
	Keyboard  *tg.InlineKeyboardMarkup `json:"keyboard,omitempty"`
	AppKeys   *tg.InlineKeyboardMarkup `json:"app_keyboard,omitempty"`
	Silent    bool                     `json:"silent,omitempty"`
	MessageID int64                    `json:"message_id,omitempty"`
	ReplyTo   int64                    `json:"reply_to,omitempty"`
}

func deliveryItem(key string, routerID, chatID int64, n notice, status string, now, next time.Time) db.NotificationDelivery {
	// notice contains only data from supported message templates and Telegram
	// keyboards, all of which are JSON-compatible.
	body, _ := json.Marshal(n)
	return db.NotificationDelivery{
		Key: key, RouterID: routerID, ChatID: chatID, Payload: body,
		Status: status, NextAt: next, ExpiresAt: now.Add(noticeLifetime),
	}
}

// EnableOutbox is called during backend wiring, before any report can start a
// repair. Repair progress and results then enqueue SQLite records and return.
func (r *Repairs) EnableOutbox() { r.outbox = true }

func (r *Repairs) RunDelivery(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	purgeAt := time.Time{}
	for {
		if ctx.Err() != nil {
			return
		}
		if now := r.now(); !now.Before(purgeAt) {
			if err := r.d.DeleteExpiredNotifications(ctx, now); err != nil {
				r.warn("notification delivery cleanup", "err", err)
			}
			purgeAt = now.Add(time.Hour)
		}
		r.DeliverPending(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *Repairs) DeliverPending(ctx context.Context) {
	rows, err := r.d.DueNotifications(ctx, r.now())
	if err != nil {
		if ctx.Err() == nil {
			r.warn("notification delivery lookup", "err", err)
		}
		return
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		r.deliverNotice(ctx, row)
	}
}

func (r *Repairs) setNotice(row db.NotificationDelivery, state string, next time.Time, attempt bool) bool {
	ok, err := r.d.SetNotification(row, state, next, attempt)
	if err != nil {
		r.warn("notification delivery state", "router_id", row.RouterID, "status", state, "err", err)
	}
	return ok && err == nil
}

func dnsAlertUnverified(d *db.DB, routerID int64) (bool, error) {
	// Event timestamps come from the router, while the incident clock is
	// server-side. The caller has already checked the active incident.
	latest, found, err := d.Events().LatestEvent(routerID, "dns")
	if err != nil || !found {
		return false, err
	}
	var details struct {
		Unverified bool `json:"unverified"`
	}
	return json.Unmarshal([]byte(latest.DetailsJSON), &details) == nil && details.Unverified, nil
}

func (r *Repairs) deliverNotice(parent context.Context, row db.NotificationDelivery) {
	now := r.now()
	if row.Status == "sending" {
		// The process may have exited after Telegram accepted a new message.
		// Without a message ID there is no idempotent operation to retry.
		r.setNotice(row, "uncertain", now, false)
		return
	}
	if row.Status == "editing" {
		// Retry edits to the same message after the dispatch lease expires.
		r.setNotice(row, "pending", now, false)
		return
	}
	var n notice
	if err := json.Unmarshal(row.Payload, &n); err != nil {
		r.setNotice(row, "failed", now, false)
		return
	}

	ids, err := RecipientsFor(r.d, row.RouterID, r.fanout.adminID)
	if err != nil {
		r.setNotice(row, "pending", now.Add(time.Minute), false)
		return
	}
	if !slices.Contains(ids, row.ChatID) {
		r.setNotice(row, "suppressed", now, false)
		return
	}
	if n.ReplyTo != 0 {
		current, err := r.d.NotificationGenerationMatches(strings.TrimSuffix(row.Key, "/action"), row.ChatID, row.Generation)
		if err != nil {
			r.setNotice(row, "pending", now.Add(time.Minute), false)
			return
		}
		if !current {
			r.setNotice(row, "superseded", now, false)
			return
		}
	}

	if !n.HardSince.IsZero() {
		current, err := r.d.State().Get(row.RouterID, n.Check)
		if err != nil {
			r.setNotice(row, "pending", now.Add(time.Minute), false)
			return
		}
		open := current.CurrentStatus == "hard" && current.HardSince != nil
		// An older alert must not go out after recovery. A repair result may
		// still be useful after recovery, unless a different incident opened.
		if (open && !current.HardSince.Equal(n.HardSince)) || (n.Alert && !open) {
			r.setNotice(row, "superseded", now, false)
			return
		}
		if n.Alert && n.Check == "dns" {
			unverified, err := dnsAlertUnverified(r.d, row.RouterID)
			if err != nil || unverified {
				r.setNotice(row, "pending", now.Add(time.Minute), false)
				return
			}
		}
	}

	var messageID int64
	if !n.Alert && n.ReplyTo == 0 {
		messageID = n.MessageID
		if !n.HardSince.IsZero() && messageID == 0 {
			ids, err := r.d.AlertMessages().List(row.RouterID, n.Check)
			if err != nil {
				r.setNotice(row, "pending", now.Add(time.Minute), false)
				return
			}
			messageID = ids[row.ChatID]
		}
		if messageID == 0 && n.Phase == phaseProgress {
			r.setNotice(row, "superseded", now, false)
			return
		}
	}
	if messageID != 0 && r.editor != nil {
		r.editNotice(parent, row, n, messageID, now)
		return
	}
	r.sendNotice(parent, row, n, now)
}

func (r *Repairs) editNotice(parent context.Context, row db.NotificationDelivery, n notice, messageID int64, now time.Time) {
	if !r.setNotice(row, "editing", now.Add(time.Minute), true) {
		return
	}
	row.Status = "editing"
	row.Attempts++
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	base, keys := n.Base, n.Keyboard
	if r.texts != nil {
		if text, markup, ok := r.texts.Last(row.RouterID, n.Check); ok {
			base, keys = text, markup
		}
	}
	if strings.TrimSpace(base) == "" {
		if n.Phase == phaseProgress {
			r.setNotice(row, "superseded", now, false)
			return
		}
		r.sendNotice(parent, row, n, now)
		return
	}
	if n.Phase == phaseDone {
		keys = appRowsOnly(keys)
	}
	if r.fanout.isAdmin(row.ChatID) {
		keys = withAdminMuteRow(keys, row.RouterID)
	}
	if n.Phase == phaseDone && keys == nil {
		// В tg.Client nil означает «не менять reply_markup»: пустой слайс
		// снимает старую кнопку «Тише на час» у не-админа без MiniAppBaseURL.
		keys = &tg.InlineKeyboardMarkup{InlineKeyboard: [][]tg.InlineKeyboardButton{}}
	}
	block := n.Body
	if n.Action != "" {
		block += "\n\nНужно ваше участие: " + n.Action + "."
	}
	err := r.editor.EditMessageText(ctx, row.ChatID, messageID, composeRepair(base, n.Phase, block), "", keys)
	var apiErr *tg.APIError
	if errors.As(err, &apiErr) && strings.Contains(strings.ToLower(apiErr.Description), "message is not modified") {
		err = nil
	}
	if err != nil && editErrorKind(err) == editGone && !tg.IsUnreachableChat(err) {
		if n.Phase == phaseProgress {
			r.setNotice(row, "superseded", now, false)
			return
		}
		r.sendNotice(parent, row, n, now)
		return
	}
	if !r.finishNotice(row, err, true, now) || err != nil || n.Action == "" {
		return
	}
	// A separate audible reply is useful where an edit alone is silent.
	reply := notice{
		Check: n.Check, HardSince: n.HardSince, ReplyTo: messageID, Keyboard: n.AppKeys,
		Body: needHumanHead(n.Body) + " Нужно ваше участие: " + n.Action + ".",
	}
	item := deliveryItem(row.Key+"/action", row.RouterID, row.ChatID, reply, "pending", now, now)
	item.Generation = row.Generation
	r.saveNotices([]db.NotificationDelivery{item})
}

func (r *Repairs) sendNotice(parent context.Context, row db.NotificationDelivery, n notice, now time.Time) {
	if !r.setNotice(row, "sending", now.Add(time.Minute), true) {
		return
	}
	row.Status = "sending"
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	var replyTo *int64
	if n.ReplyTo != 0 {
		replyTo = &n.ReplyTo
	}
	text, keys := n.Body, n.Keyboard
	if !n.Alert && replyTo == nil {
		text, keys = n.Phase.badge()+" "+text, n.AppKeys
		if n.Action != "" {
			text += "\n\nНужно ваше участие: " + n.Action + "."
		}
	}
	mid, err := r.fanout.sendOne(ctx, row.ChatID, row.RouterID, text, n.Mode, replyTo, keys, n.Silent)
	if err == nil && mid != 0 && (n.Alert || n.MessageID != 0) {
		if err := r.fanout.rememberCard(row.RouterID, n.Check, row.ChatID, mid, n.HardSince); err != nil {
			r.warn("notification message id", "router_id", row.RouterID, "err", err)
		}
	}
	row.Attempts++
	r.finishNotice(row, err, false, now)
}

func deliveryOutcome(err error, edit bool) string {
	if err == nil {
		return "delivered"
	}
	if tg.IsUnreachableChat(err) {
		return "unreachable"
	}
	if _, limited := tg.RateLimitDelay(err); limited || (edit && (editErrorKind(err) == editTransient ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled))) {
		return "pending"
	}
	var apiErr *tg.APIError
	if errors.As(err, &apiErr) && apiErr.Code >= http.StatusBadRequest && apiErr.Code < http.StatusInternalServerError {
		return "failed"
	}
	if tg.KnownNotSent(err) {
		return "pending"
	}
	return "uncertain"
}

func retryNoticeAt(now time.Time, attempts int, err error) time.Time {
	backoff := 5 * time.Second * time.Duration(1<<min(attempts, 6))
	if delay, limited := tg.RateLimitDelay(err); limited {
		backoff = max(backoff, delay)
	}
	return now.Add(backoff)
}

func (r *Repairs) finishNotice(row db.NotificationDelivery, err error, edit bool, now time.Time) bool {
	status := deliveryOutcome(err, edit)
	if err == nil {
		r.fanout.noteSuccess(row.ChatID)
	} else {
		r.fanout.noteFailure(row.ChatID, row.RouterID, err)
	}
	next := now
	if status == "pending" {
		next = retryNoticeAt(now, row.Attempts, err)
		if !next.Before(row.ExpiresAt) {
			status = "failed"
		}
	}
	return r.setNotice(row, status, next, false)
}

func (r *Repairs) saveNotices(items []db.NotificationDelivery) bool {
	if err := r.d.PutNotifications(items); err != nil {
		r.warn("persist notification delivery", "err", err)
		return false
	}
	return true
}

func (t *repairThread) queueNotice(phase repairPhase, body, action string) bool {
	r := t.r
	if r.outbox && t.gen == 0 {
		return true // another thread owns the active card
	}
	if !r.outbox || t.generation == 0 {
		return false
	}
	now := r.now()
	editIDs := make(map[int64]int64, len(t.targets))
	for _, target := range t.targets {
		editIDs[target.chatID] = target.messageID
	}
	base := notice{Check: t.key.checkName, HardSince: t.hardSince, Phase: phase, Body: body, Action: action,
		Base: t.base, Keyboard: t.kb, AppKeys: t.appKeyboard()}
	available, muted, err := recipientLists(r.d, t.key.routerID, r.fanout.adminID)
	if err != nil {
		r.warn("repair notification recipients", "router_id", t.key.routerID, "err", err)
		return false
	}
	items := make([]db.NotificationDelivery, 0, len(available)+len(muted))
	for _, chatID := range available {
		n := base
		n.MessageID = editIDs[chatID]
		next := now
		if n.MessageID == 0 {
			if phase == phaseProgress {
				continue
			}
			// Allow the initial alert to reach its card first. Resolve the
			// message ID again at delivery time, including after a restart.
			next = now.Add(30 * time.Second)
		}
		items = append(items, deliveryItem(t.eventKey, t.key.routerID, chatID, n, "pending", now, next))
	}
	for _, chatID := range muted {
		items = append(items, deliveryItem(t.eventKey, t.key.routerID, chatID, base, "muted", now, now))
	}
	for i := range items {
		items[i].Generation = t.generation
	}
	return r.saveNotices(items)
}
