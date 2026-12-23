package callbacks

import (
	"context"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/alertaction"
	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/internal/backend/notify"
	"github.com/Jkaotlic/wg-monitor/internal/backend/tg"
)

// TGClient -- то, чем бот пользуется у tg.Client.
type TGClient interface {
	SendMessage(ctx context.Context, chatID int64, threadID *int64, text, parseMode string, replyTo *int64) (int64, error)
	SendMessageWithReplyKeyboard(ctx context.Context, chatID int64, threadID *int64, text, parseMode string, replyTo *int64, markup any) (int64, error)
	DeleteMessage(ctx context.Context, chatID, messageID int64) error
	AnswerCallbackQuery(ctx context.Context, callbackID, text string) error
	EditMessageText(ctx context.Context, chatID, messageID int64, text, parseMode string, markup *tg.InlineKeyboardMarkup) error
	GetUpdates(ctx context.Context, offset int64, timeoutSec int) ([]tg.Update, error)
}

// Config -- настройки бота и кабинетов. Группы больше нет (цикл 5): ни
// chat_id, ни списка разрешённых групп бот не знает.
type Config struct {
	AdminUserID        int64
	PublicBaseURL      string
	AmneziaSecretsPath string
	HideMyBaseURL      string
	HideMySecretsPath  string
}

// Router -- бот и кабинеты провайдеров. Бот (цикл 5) принимает только:
// /start и аварийную /busybox_hold (админу) в личке, кнопку «Тише на час» (silence), кнопку админа nmute,
// старые кнопки из уже отправленных сообщений (тост «Это теперь в
// приложении») и сторожей секретов и .conf в личке. Всё остальное -- молча.
type Router struct {
	d       *db.DB
	tg      TGClient
	cfg     Config
	silence *SilenceAction
	// memory -- память тревог диспетчера (notify.AlertMemory); nil -- не
	// сообщать. После «Тише на час» нить починки правит тревогу уже со
	// строкой тишины и без кнопок (BOT-06).
	memory           notify.AlertMemory
	busyboxQueue     BusyboxHoldQueue
	entwareRecovery  EntwareRecoveryOps
	entwareConfirmMu sync.Mutex
}

// SetAlertMemory -- кому сообщать о «Тише на час» (alerts.Dispatcher).
// Вызывается до Run.
func (r *Router) SetAlertMemory(m notify.AlertMemory) { r.memory = m }

func NewRouter(d *db.DB, tgClient TGClient, cfg Config) *Router {
	return &Router{d: d, tg: tgClient, cfg: cfg, silence: NewSilenceAction(d)}
}

// Run крутит getUpdates и хранит номер последнего обработанного обновления в
// KV. Ошибки -- с растущей паузой. Выход -- по отмене ctx.
func (r *Router) Run(ctx context.Context) error {
	var attempt int
	offset, _ := r.loadOffset()
	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		updates, err := r.tg.GetUpdates(ctx, offset, 30)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			attempt++
			wait := pollRetryDelay(attempt, err)
			slog.Warn("getUpdates failed; backoff", "err", err, "wait", wait)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(wait):
			}
			continue
		}
		attempt = 0
		for _, u := range updates {
			r.handleUpdate(ctx, u)
			if u.UpdateID >= offset {
				offset = u.UpdateID + 1
			}
		}
		if len(updates) > 0 {
			_ = r.saveOffset(offset)
		}
	}
}

func pollRetryDelay(attempt int, err error) time.Duration {
	backoff := time.Duration(math.Min(math.Pow(2, float64(attempt)), 60)) * time.Second
	retryAfter, _ := tg.RateLimitDelay(err)
	return max(backoff, retryAfter)
}

func (r *Router) handleUpdate(ctx context.Context, u tg.Update) {
	switch {
	case u.CallbackQuery != nil:
		r.HandleCallback(ctx, u.CallbackQuery)
	case u.Message != nil:
		r.HandleMessage(ctx, u.Message)
	}
}

func (r *Router) loadOffset() (int64, error) {
	s, err := r.d.KV().Get("last_update_id")
	if err != nil || s == "" {
		return 0, err
	}
	return strconv.ParseInt(s, 10, 64)
}

func (r *Router) saveOffset(offset int64) error {
	return r.d.KV().Set("last_update_id", strconv.FormatInt(offset, 10))
}

// HandleCallback -- нажатие кнопки. Чат не проверяется: право решает человек
// (админ или роль на роутере), а не место, где висит сообщение.
func (r *Router) HandleCallback(ctx context.Context, q *tg.CallbackQuery) {
	if q == nil {
		return
	}
	if strings.HasPrefix(q.Data, "ewrec:") {
		r.handleEntwareRecoverCallback(ctx, q)
		return
	}
	if q.Message.Chat.ID != 0 && q.Message.Chat.ID == q.From.ID {
		r.recordPerson(q.From)
	}
	// «🔕 Не писать мне про этот роутер» -- два поля, разбирается до Parse.
	if isAdminMuteCallback(q.Data) {
		r.handleAdminMuteCallback(ctx, q)
		return
	}
	// Кнопки, ушедшие в приложение, висят в старых сообщениях: ответ словами.
	if isMovedToAppCallback(q.Data) {
		_ = r.tg.AnswerCallbackQuery(ctx, q.ID, movedToAppToast)
		return
	}
	args, err := Parse(q.Data)
	if err != nil {
		_ = r.tg.AnswerCallbackQuery(ctx, q.ID, "неизвестная кнопка")
		slog.Warn("malformed callback_data", "data", q.Data, "err", err)
		return
	}
	slog.Info("callback", "from", q.From.ID, "data", q.Data)
	role, ok := r.silenceAllowed(ctx, q, args)
	if !ok {
		return
	}
	statusLine, err := r.silence.Apply(ctx, q, args, role)
	if err != nil {
		msg := "Ошибка: " + err.Error()
		if r := []rune(msg); len(r) > 200 {
			msg = string(r[:199]) + "…"
		}
		_ = r.tg.AnswerCallbackQuery(ctx, q.ID, msg)
		slog.Error("silence failed", "err", err)
		return
	}
	_ = r.tg.AnswerCallbackQuery(ctx, q.ID, "")
	// Память тревоги -- это исходная карточка: строку тишины и снятие
	// кнопок получает она, только если нажали под ней. Под напоминанием
	// («Всё ещё …») правится лишь само напоминание -- иначе нить починки
	// вписала бы строку в карточку, под которой никто не нажимал.
	if r.memory != nil && !r.pressedUnderReminder(args, q) {
		r.memory.NoteAlertAction(args.UserID, args.CheckName, statusLine)
	}
	if q.Message.Chat.ID != 0 && q.Message.MessageID != 0 {
		newText := appendWithinLimit(q.Message.Text, "\n\n"+statusLine, 4096)
		kb := tg.InlineKeyboardMarkup{InlineKeyboard: [][]tg.InlineKeyboardButton{}}
		if r.cfg.AdminUserID != 0 && q.From.ID == r.cfg.AdminUserID {
			// Админу оставляем ряд выключения уведомлений по роутеру (B7a),
			// как в miniappSyncAlertMessage.
			kb = tg.InlineKeyboardMarkup{InlineKeyboard: [][]tg.InlineKeyboardButton{{
				{Text: notify.AdminMuteButtonText, CallbackData: notify.AdminMuteCallbackData(args.UserID)},
			}}}
		}
		if err := r.tg.EditMessageText(ctx, q.Message.Chat.ID, q.Message.MessageID, newText, "", &kb); err != nil {
			slog.Warn("editMessageText failed (state already updated)", "err", err)
		}
	}
}

// appendWithinLimit дописывает suffix к base так, чтобы итог не превышал
// limit рун (лимит Telegram editMessageText — 4096).
func appendWithinLimit(base, suffix string, limit int) string {
	if limit <= 0 {
		return ""
	}
	full := base + suffix
	if len([]rune(full)) <= limit {
		return full
	}
	sr := []rune(suffix)
	if len(sr) >= limit {
		return string(sr[:limit])
	}
	keep := limit - len(sr) - 1
	if keep <= 0 {
		return string(sr)
	}
	br := []rune(base)
	return string(br[:keep]) + "…" + suffix
}

// pressedUnderReminder -- кнопку нажали не под исходной карточкой тревоги:
// у этого чата карточка по проверке известна (alert_messages), и это другое
// сообщение. Напоминания в alert_messages не пишутся. Карточка неизвестна
// или база не ответила -- считаем карточкой, как до v0.62.
func (r *Router) pressedUnderReminder(args Args, q *tg.CallbackQuery) bool {
	msgs, err := r.d.AlertMessages().List(args.UserID, args.CheckName)
	if err != nil {
		slog.Warn("silence: карточка тревоги не прочиталась", "router_user_id", args.UserID, "check", args.CheckName, "err", err)
		return false
	}
	card, ok := msgs[q.Message.Chat.ID]
	return ok && card != q.Message.MessageID
}

// silenceAllowed -- право заглушить тревогу роутера: админ, владелец или
// оператор (db.RouterAccessRole). Раньше роль смотрелась только при
// привязанном владельце, и оператор роутера без владельца не мог заглушить
// тревогу, пришедшую ему же в личку. Возвращает роль нажавшего -- ею
// подписана строка тишины (BOT-07).
func (r *Router) silenceAllowed(ctx context.Context, q *tg.CallbackQuery, args Args) (string, bool) {
	u, err := r.d.Users().GetByID(args.UserID)
	if err != nil || u == nil {
		_ = r.tg.AnswerCallbackQuery(ctx, q.ID, "Ошибка: роутер не найден")
		slog.Warn("silence: роутер не найден", "router_user_id", args.UserID, "err", err)
		return "", false
	}
	if r.cfg.AdminUserID != 0 && q.From.ID == r.cfg.AdminUserID {
		return alertaction.RoleAdmin, true
	}
	role, err := r.d.RouterAccessRole(u.ID, q.From.ID)
	if err != nil {
		_ = r.tg.AnswerCallbackQuery(ctx, q.ID, "Ошибка проверки доступа")
		slog.Warn("silence: роль не прочиталась", "router_user_id", u.ID, "from", q.From.ID, "err", err)
		return "", false
	}
	if role == "" {
		_ = r.tg.AnswerCallbackQuery(ctx, q.ID, "это не твой роутер")
		slog.Warn("silence: отказ без доступа", "router_user_id", u.ID, "from", q.From.ID)
		return "", false
	}
	return role, true
}

// HandleMessage -- сообщение боту. Отвечает бот только в личке: сторожа
// секретов и .conf, затем /start и аварийный hold админа. В группах — молча.
func (r *Router) HandleMessage(ctx context.Context, m *tg.Message) {
	if m == nil || !isPrivateMessage(m) {
		return
	}
	// Человек написал боту -- в справочник людей (v0.58), прежде всего тот,
	// кто без доступа нажал /start: админ найдёт его по имени, а не по номеру.
	r.recordPerson(m.From)
	// Секрет кабинета удаляется до всего остального: «/start vpn://…» не
	// должен оставить ключ в переписке.
	if r.handleCabinetSecretMessage(ctx, m) {
		return
	}
	if r.handleConfDocument(ctx, m) {
		return
	}
	if cmd, arg, ok := parseSlashCommand(m.Text); ok && cmd == "/entware_recover" {
		r.handleEntwareRecover(ctx, m, arg)
		return
	}
	if cmd, arg, ok := parseSlashCommand(m.Text); ok && cmd == "/busybox_hold" {
		r.handleBusyboxHold(ctx, m, arg)
		return
	}
	if cmd, arg, ok := parseSlashCommand(m.Text); ok && cmd == "/busybox_unhold" {
		r.handleBusyboxUnhold(ctx, m, arg)
		return
	}
	if cmd, _, ok := parseSlashCommand(m.Text); ok && cmd == "/start" {
		r.handleStart(ctx, m)
	}
}

// isPrivateMessage -- личка с человеком: чат и отправитель совпадают.
func isPrivateMessage(m *tg.Message) bool {
	return m.From.ID != 0 && m.Chat.ID == m.From.ID
}

// recordPerson -- имя и ник отправителя в справочник людей. Ошибка базы не
// мешает ответу: справочник -- подсказка админу, не путь доступа.
func (r *Router) recordPerson(u tg.User) {
	if err := r.d.People().Seen(u.ID, u.FirstName, u.LastName, u.Username, db.PersonSourceBot, time.Now()); err != nil {
		slog.Warn("справочник людей: не записан", "from", u.ID, "err", err)
	}
}
