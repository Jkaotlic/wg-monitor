package callbacks

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/tg"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
	"golang.org/x/mod/semver"
)

// BusyboxHoldQueue uses the normal agent command channel; no shell input.
type BusyboxHoldQueue interface {
	Enqueue(userID int64, command wire.Command) error
	CommandByID(userID int64, id string) (wire.Command, bool)
	AwaitResult(ctx context.Context, userID int64, id string, timeout time.Duration) (*wire.CommandResult, bool)
}

func (r *Router) SetBusyboxHoldQueue(q BusyboxHoldQueue) { r.busyboxQueue = q }

type busyboxHoldAttempt struct {
	ID        string    `json:"id"`
	ExpiresAt time.Time `json:"expires_at"`
}

type busyboxOpSpec struct {
	slashCmd      string
	action        string
	kvPrefix      string
	idPrefix      string
	minVersion    string
	ttl           time.Duration
	ttlLabel      string
	helpText      string
	queueDownText string
	neverRunText  string
	unconfirmText string
	pendingText   string
	oldAgentText  string
	notSentText   string
	sentText      string
}

var (
	busyboxHoldSpec = busyboxOpSpec{
		slashCmd:      "/busybox_hold",
		action:        "opkg_busybox_hold",
		kvPrefix:      "busybox_hold:",
		idPrefix:      "busybox-hold-",
		minVersion:    "v0.66.3",
		ttl:           15 * time.Minute,
		ttlLabel:      "15 минут",
		helpText:      "/busybox_hold <роутер|all> — запретить обновление BusyBox.\n/busybox_hold status — результаты последней попытки.\nНужен агент v0.66.3+. Остальные пакеты продолжат обновляться.",
		queueDownText: "Канал команд недоступен. Защита не установлена.",
		neverRunText:  "hold через бота ещё не запрашивался.",
		unconfirmText: "результат не получен или очередь перезапущена; защита НЕ подтверждена. Повторите команду.",
		pendingText:   "ответ ожидается; защита ещё НЕ подтверждена.",
		oldAgentText:  "нужно обновить агент до v0.66.3+. Защита не установлена.",
		notSentText:   "команда не отправлена. Защита не установлена.",
		sentText:      "команда отправлена (ожидание до 15 минут). Защита ещё НЕ подтверждена.\nПроверить: /busybox_hold status",
	}
	busyboxUnholdSpec = busyboxOpSpec{
		slashCmd:      "/busybox_unhold",
		action:        "opkg_busybox_unhold",
		kvPrefix:      "busybox_unhold:",
		idPrefix:      "busybox-unhold-",
		minVersion:    "v0.70.7",
		ttl:           25 * time.Minute,
		ttlLabel:      "25 минут",
		helpText:      "/busybox_unhold <роутер|all> — снять блок BusyBox и безопасно обновить его.\n/busybox_unhold status — результаты последней попытки.\nНужен агент v0.70.7+.",
		queueDownText: "Канал команд недоступен. Снятие блока не выполнено.",
		neverRunText:  "unhold через бота ещё не запрашивался.",
		unconfirmText: "результат не получен или очередь перезапущена; снятие блока НЕ подтверждено. Повторите команду.",
		pendingText:   "ответ ожидается; снятие блока ещё НЕ подтверждено.",
		oldAgentText:  "нужно обновить агент до v0.70.7+. Снятие блока не выполнено.",
		notSentText:   "команда не отправлена. Снятие блока не выполнено.",
		sentText:      "команда отправлена (ожидание до 25 минут). Снятие блока ещё НЕ подтверждено.\nПроверить: /busybox_unhold status",
	}
)

func (r *Router) handleBusyboxHold(ctx context.Context, m *tg.Message, arg string) {
	r.handleBusyboxOp(ctx, m, arg, busyboxHoldSpec)
}

func (r *Router) handleBusyboxUnhold(ctx context.Context, m *tg.Message, arg string) {
	r.handleBusyboxOp(ctx, m, arg, busyboxUnholdSpec)
}

func (r *Router) handleBusyboxOp(ctx context.Context, m *tg.Message, arg string, spec busyboxOpSpec) {
	if r.cfg.AdminUserID == 0 || m.From.ID != r.cfg.AdminUserID {
		return
	}
	send := func(text string) {
		// One reply per router, bounded even if a package manager dumps a long error.
		runes := []rune(text)
		if len(runes) > 1800 {
			text = string(runes[:1800]) + "…"
		}
		_, _ = r.tg.SendMessage(ctx, m.Chat.ID, nil, text, "", nil)
	}
	if arg == "" {
		send(spec.helpText)
		return
	}
	if r.busyboxQueue == nil {
		send(spec.queueDownText)
		return
	}
	users, err := r.d.Users().GetAll()
	if err != nil {
		send("Не удалось получить список роутеров.")
		return
	}
	matched := false
	for _, u := range users {
		if arg != "all" && arg != "status" && arg != u.Nickname {
			continue
		}
		matched = true
		key := fmt.Sprintf("%s%d", spec.kvPrefix, u.ID)
		raw, err := r.d.KV().Get(key)
		if err != nil {
			send(u.Nickname + ": не удалось прочитать состояние.")
			continue
		}
		var prev busyboxHoldAttempt
		if raw != "" && json.Unmarshal([]byte(raw), &prev) != nil {
			send(u.Nickname + ": сохранённое состояние повреждено.")
			continue
		}
		if arg == "status" {
			if prev.ID == "" {
				send(u.Nickname + ": " + spec.neverRunText)
				continue
			}
			result, ok := r.busyboxQueue.AwaitResult(ctx, u.ID, prev.ID, 0)
			if ok {
				marker := "❌ "
				if result.Status == "ok" {
					marker = "✅ "
				}
				send(marker + u.Nickname + ": " + result.Status + "\n" + result.Output + "\nРезультат последней команды, не новая проверка.")
			} else if _, known := r.busyboxQueue.CommandByID(u.ID, prev.ID); !known || !time.Now().Before(prev.ExpiresAt) {
				send(u.Nickname + ": " + spec.unconfirmText)
			} else {
				send(u.Nickname + ": " + spec.pendingText)
			}
			continue
		}
		version := ""
		if u.LastDeployedVersion != nil {
			version = *u.LastDeployedVersion
		}
		version = "v" + strings.TrimPrefix(version, "v")
		if !semver.IsValid(version) || semver.Compare(version, spec.minVersion) < 0 {
			send(u.Nickname + ": " + spec.oldAgentText)
			continue
		}
		if prev.ID != "" && time.Now().Before(prev.ExpiresAt) {
			_, done := r.busyboxQueue.AwaitResult(ctx, u.ID, prev.ID, 0)
			if _, known := r.busyboxQueue.CommandByID(u.ID, prev.ID); known && !done {
				send(u.Nickname + ": команда уже отправлена; ответ ожидается. " + spec.slashCmd + " status")
				continue
			}
		}
		attempt := busyboxHoldAttempt{ID: spec.idPrefix + rand.Text(), ExpiresAt: time.Now().Add(spec.ttl)}
		body, _ := json.Marshal(attempt)
		if err := r.busyboxQueue.Enqueue(u.ID, wire.Command{ID: attempt.ID, Action: spec.action, ExpiresAt: attempt.ExpiresAt}); err != nil {
			send(u.Nickname + ": " + spec.notSentText)
			continue
		}
		if err := r.d.KV().Set(key, string(body)); err != nil {
			slog.Warn("busybox command queued but failed to persist attempt", "router_id", u.ID, "action", spec.action, "err", err)
		}
		send(u.Nickname + ": " + spec.sentText)
	}
	if !matched {
		send("Роутер не найден.")
	}
}
