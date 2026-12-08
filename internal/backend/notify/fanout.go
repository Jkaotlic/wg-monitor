// internal/backend/notify/fanout.go
package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/internal/backend/tg"
)

// Sender -- та часть tg.Client, которая нужна рассылке. Узкий интерфейс, а не
// весь клиент: тестам не нужен HTTPS-сервер, чтобы проверить веер.
type Sender interface {
	SendMessage(ctx context.Context, chatID int64, threadID *int64, text, parseMode string, replyTo *int64) (int64, error)
}

// ErrNoneDelivered -- получатели были, но не дошло никому. Отличается от
// «слать некому» (получателей ноль) намеренно: первое означает, что Telegram
// или сеть подвели и тревогу надо повторить, второе -- что повторять её
// некому и напоминания будут молотить впустую.
//
// Получатели, до которых не достучаться, пока человек сам не откроет дверь
// (tg.IsUnreachableChat), считаются как «слать некому»: повтор на каждом
// обходе их не вернёт. 11.09.2026 сторож ровно так слал «роутер не на связи»
// в «chat not found» на каждом обходе -- 1112 ошибок из 1112 обходов. Такие
// люди видны оператору в сводке дашборда (notify.unreachable), а отметку
// снимает первая удачная доставка -- в срок обычного напоминания.
var ErrNoneDelivered = errors.New("уведомление не доставлено ни одному получателю")

// ErrNoAvailableRecipients indicates that no eligible recipient received a notice.
var ErrNoAvailableRecipients = errors.New("нет доступных получателей")

var ErrAlertSuperseded = errors.New("incident changed before notification")
var ErrAlertUnverified = errors.New("latest DNS check is unverified")

// MaybeDelivered -- рассылка провалилась так, что Telegram мог сообщение уже
// доставить: получатели были (ErrNoneDelivered), а ошибка -- не из тех, что
// значат «заведомо не отправлено» (tg.KnownNotSent): таймаут ответа, срок
// контекста, обрыв чтения. Повтор того же сообщения дал бы человеку дубль.
// Ошибка составления списка получателей (база) -- не отправлено ничего.
// Общая для HARD-тревог и «Роутер не на связи» (FRESH-02).
func MaybeDelivered(err error) bool {
	return errors.Is(err, ErrNoneDelivered) && !tg.KnownNotSent(err)
}

// Fanout рассылает одно уведомление всем, кому оно адресовано.
type Fanout struct {
	d      *db.DB
	s      Sender
	logger *slog.Logger
	// adminID -- Telegram-номер админа из конфига, 0 -- не настроен. Админ
	// получает всё по всем роутерам (RecipientsFor), и только ему под каждым
	// сообщением ряд «Не писать мне про этот роутер».
	adminID int64
}

func NewFanout(d *db.DB, s Sender, logger *slog.Logger, adminID int64) *Fanout {
	return &Fanout{d: d, s: s, logger: logger, adminID: adminID}
}

func (f *Fanout) isAdmin(chatID int64) bool {
	return f.adminID != 0 && chatID == f.adminID
}

// sendOne -- отправка одному адресату. Админу к клавиатуре дописывается ряд
// выключения (или создаётся клавиатура из одного этого ряда). Остальным --
// ровно прежний вызов: с кнопками, если они есть и отправитель их умеет,
// иначе простым сообщением.
//
// silent -- без звука (disable_notification): тревога по проверке, которую
// человек попросил не беспокоить (BOT-02). Отправитель тихих сообщений не
// умеет -- уходит обычное: тревога со звуком лучше потерянной.
func (f *Fanout) sendOne(ctx context.Context, chatID, routerUserID int64, text, parseMode string, replyTo *int64, kb *tg.InlineKeyboardMarkup, silent bool) (int64, error) {
	if f.isAdmin(chatID) {
		kb = withAdminMuteRow(kb, routerUserID)
	}
	if silent {
		if ss, ok := f.s.(SilentKeyboardSender); ok {
			return ss.SendSilentMessageWithKeyboard(ctx, chatID, nil, text, parseMode, replyTo, kb)
		}
	}
	if ks, ok := f.s.(KeyboardSender); ok && kb != nil {
		return ks.SendMessageWithKeyboard(ctx, chatID, nil, text, parseMode, replyTo, kb)
	}
	return f.s.SendMessage(ctx, chatID, nil, text, parseMode, replyTo)
}

// Send доставляет текст каждому получателю роутера и возвращает, скольким
// дошло.
//
// Ошибка доставки одному не отменяет остальных: до переезда адрес был один
// (тема группы), и падение отправки означало «никто не узнал». Теперь
// адресатов несколько, и чужая закрытая личка не имеет права глушить чужую
// тревогу.
//
// Ошибку возвращает только невозможность СОСТАВИТЬ список получателей -- это
// поломка базы, а не Telegram.
func (f *Fanout) Send(ctx context.Context, routerUserID int64, text, parseMode string) (int, error) {
	targets, err := RecipientsFor(f.d, routerUserID, f.adminID)
	if err != nil {
		return 0, err
	}
	delivered := 0
	var sendErrors fanoutSendErrors
	for _, chatID := range targets {
		if _, err := f.sendOne(ctx, chatID, routerUserID, text, parseMode, nil, nil, false); err != nil {
			if !f.noteFailure(chatID, routerUserID, err) {
				sendErrors.add(err)
			}
			continue
		}
		delivered++
		f.noteSuccess(chatID)
	}
	return f.result(delivered, len(targets), sendErrors.err())
}

// result -- общий вердикт рассылки. lastErr -- последняя ошибка, которую есть
// смысл повторять; недоступные получатели в неё не попадают. Поэтому «не дошло
// никому, и все были недоступны» -- это ноль без ошибки, то есть «слать
// некому», а не ErrNoneDelivered.
//
// Исходную ошибку Telegram оборачиваем внутрь: по ней вызывающий разбирает,
// был ли это лимит частоты, и решает, когда повторить.
func (f *Fanout) result(delivered, targets int, lastErr error) (int, error) {
	if delivered == 0 && lastErr != nil {
		return 0, fmt.Errorf("%w: получателей %d: %w", ErrNoneDelivered, targets, lastErr)
	}
	return delivered, nil
}

// SendKeyboard рассылает текст с кнопками, НЕ запоминая сообщения. Нужен
// напоминаниям: «починилось» обязано отвечать на корневую тревогу, а не на
// последнее напоминание.
func (f *Fanout) SendKeyboard(ctx context.Context, routerUserID int64, text, parseMode string, kb *tg.InlineKeyboardMarkup) (int, error) {
	targets, err := RecipientsFor(f.d, routerUserID, f.adminID)
	if err != nil {
		return 0, err
	}
	delivered := 0
	var sendErrors fanoutSendErrors
	for _, chatID := range targets {
		_, sendErr := f.sendOne(ctx, chatID, routerUserID, text, parseMode, nil, kb, false)
		if sendErr != nil {
			if !f.noteFailure(chatID, routerUserID, sendErr) {
				sendErrors.add(sendErr)
			}
			continue
		}
		delivered++
		f.noteSuccess(chatID)
	}
	return f.result(delivered, len(targets), sendErrors.err())
}

// SilentKeyboardSender -- тихая отправка с кнопками (disable_notification).
type SilentKeyboardSender interface {
	Sender
	SendSilentMessageWithKeyboard(ctx context.Context, chatID int64, threadID *int64, text, parseMode string, replyTo *int64, markup *tg.InlineKeyboardMarkup) (int64, error)
}

// errNoSilentSender -- отправитель не умеет тихих сообщений. Мягкое
// напоминание тогда не уходит вовсе: напоминание со звуком -- уже не мягкое,
// а пропуск повторится в следующий обход.
var errNoSilentSender = errors.New("отправитель не умеет тихих сообщений")

// SendSilentKeyboard рассылает текст с кнопками БЕЗ звука, не запоминая
// сообщений. Семантика итога та же, что у SendKeyboard: (0, nil) -- «слать
// некому» (получателей нет или все недоступны), ErrNoneDelivered -- были, но
// никому не дошло. Админу к кнопкам дописывается ряд выключения.
func (f *Fanout) SendSilentKeyboard(ctx context.Context, routerUserID int64, text, parseMode string, kb *tg.InlineKeyboardMarkup) (int, error) {
	ss, ok := f.s.(SilentKeyboardSender)
	if !ok {
		return 0, errNoSilentSender
	}
	targets, err := RecipientsFor(f.d, routerUserID, f.adminID)
	if err != nil {
		return 0, err
	}
	delivered := 0
	var sendErrors fanoutSendErrors
	for _, chatID := range targets {
		markup := kb
		if f.isAdmin(chatID) {
			markup = withAdminMuteRow(kb, routerUserID)
		}
		if _, sendErr := ss.SendSilentMessageWithKeyboard(ctx, chatID, nil, text, parseMode, nil, markup); sendErr != nil {
			if !f.noteFailure(chatID, routerUserID, sendErr) {
				sendErrors.add(sendErr)
			}
			continue
		}
		delivered++
		f.noteSuccess(chatID)
	}
	return f.result(delivered, len(targets), sendErrors.err())
}

// noteFailure -- общая обработка неудачной доставки. Возвращает true, если
// получатель недоступен до тех пор, пока сам не откроет дверь: такую ошибку
// повторять бессмысленно, и в вердикт рассылки она не идёт.
func (f *Fanout) noteFailure(chatID, routerUserID int64, err error) bool {
	unreachable := tg.IsUnreachableChat(err)
	if unreachable {
		if markErr := f.d.Unreachable().Mark(chatID, err.Error()); markErr != nil && f.logger != nil {
			f.logger.Warn("не удалось пометить недоступного", "telegram_user_id", chatID, "err", markErr)
		}
	}
	if f.logger != nil {
		f.logger.Warn("уведомление не доставлено",
			"telegram_user_id", chatID, "router_user_id", routerUserID, "err", err)
	}
	return unreachable
}

// noteSuccess снимает отметку недоступности: человек подхватился.
func (f *Fanout) noteSuccess(chatID int64) {
	if err := f.d.Unreachable().Clear(chatID); err != nil && f.logger != nil {
		f.logger.Warn("не удалось снять отметку недоступности", "telegram_user_id", chatID, "err", err)
	}
}

// KeyboardSender -- отправка с кнопками. Отдельным интерфейсом, потому что
// уведомления без кнопок (отчёт о починке, результат деплоя) обходятся
// Sender'ом и не должны тащить лишнюю зависимость в свои тесты.
type KeyboardSender interface {
	Sender
	SendMessageWithKeyboard(ctx context.Context, chatID int64, threadID *int64, text, parseMode string, replyTo *int64, markup *tg.InlineKeyboardMarkup) (int64, error)
}

// SendTracked рассылает тревогу и запоминает, кому какое сообщение ушло.
// Дальше «восстановилось» отвечает каждому на его собственное сообщение, а
// мини-апп дописывает в него статус.
//
// Если отправитель не умеет кнопок, уведомление уходит без них: потерять
// кнопку лучше, чем потерять тревогу. silent -- без звука (см. sendOne).
func (f *Fanout) SendTracked(ctx context.Context, routerUserID int64, checkName, text, parseMode string, kb *tg.InlineKeyboardMarkup, silent bool) (int, error) {
	return f.sendTracked(ctx, routerUserID, checkName, text, parseMode, kb, silent, time.Time{})
}

func (f *Fanout) SendTrackedHard(ctx context.Context, routerUserID int64, checkName, text, parseMode string, kb *tg.InlineKeyboardMarkup, silent bool, openedAt time.Time) (int, error) {
	return f.sendTracked(ctx, routerUserID, checkName, text, parseMode, kb, silent, openedAt)
}

func (f *Fanout) sendTracked(ctx context.Context, routerUserID int64, checkName, text, parseMode string, kb *tg.InlineKeyboardMarkup, silent bool, openedAt time.Time) (int, error) {
	state, err := f.d.State().Get(routerUserID, checkName)
	if !openedAt.IsZero() {
		if err != nil {
			return 0, err
		}
		if state.CurrentStatus != "hard" || state.HardSince == nil || !state.HardSince.Equal(openedAt) {
			return 0, ErrAlertSuperseded
		}
		if checkName == "dns" {
			unverified, err := dnsAlertUnverified(f.d, routerUserID)
			if err != nil {
				return 0, err
			}
			if unverified {
				return 0, ErrAlertUnverified
			}
		}
	}
	targets, muted, err := recipientLists(f.d, routerUserID, f.adminID)
	if err != nil {
		return 0, err
	}
	var key string
	var n notice
	if state.CurrentStatus == "hard" && state.HardSince != nil {
		key = fmt.Sprintf("hard/%d/%s/%d", routerUserID, checkName, state.HardSince.UnixNano())
		n = notice{Check: checkName, HardSince: *state.HardSince, Alert: true, Body: text, Mode: parseMode, Keyboard: kb, Silent: silent}
	}
	var states []db.NotificationDelivery
	record := func(chatID int64, status string, sendErr error) {
		if key == "" {
			return
		}
		now := time.Now().UTC()
		next := now
		if status == "pending" {
			next = retryNoticeAt(now, 0, sendErr)
		}
		states = append(states, deliveryItem(key, routerUserID, chatID, n, status, now, next))
	}
	for _, chatID := range muted {
		record(chatID, "muted", nil)
	}
	delivered := 0
	// notSentErr -- последний заведомый отказ, maybeErr -- последняя ошибка
	// «могло дойти». Вердикт хранит обе (I-2): «могло дойти» не даёт
	// DeliverHard снять отметку (иначе realert прислал бы дубль карточки),
	// а 429 остаётся виден tg.RateLimitDelay для паузы обхода.
	var sendErrors fanoutSendErrors
	for _, chatID := range targets {
		var (
			mid     int64
			sendErr error
		)
		if cerr := ctx.Err(); cerr != nil {
			// Общий срок рассылки кончился на прежних получателях: этому
			// запрос не уходит вовсе -- заведомо не отправлено.
			sendErr = tg.NotSent(fmt.Errorf("срок рассылки истёк до отправки: %w", cerr))
		} else {
			mid, sendErr = f.sendOne(ctx, chatID, routerUserID, text, parseMode, nil, kb, silent)
		}
		if sendErr != nil {
			record(chatID, deliveryOutcome(sendErr, false), sendErr)
			if !f.noteFailure(chatID, routerUserID, sendErr) {
				sendErrors.add(sendErr)
			}
			continue
		}
		delivered++
		record(chatID, "delivered", nil)
		if err := f.rememberCard(routerUserID, checkName, chatID, mid, openedAt); err != nil && f.logger != nil {
			f.logger.Warn("не удалось запомнить сообщение тревоги",
				"telegram_user_id", chatID, "check", checkName, "err", err)
		}
		f.noteSuccess(chatID)
	}
	if delivered == 0 && sendErrors.maybe == nil {
		// The alert dispatcher already owns retry of a wholly failed alert.
		// The outbox retries individual recipients only after partial delivery.
		for i := range states {
			if states[i].Status == "pending" {
				states[i].Status = "alert_retry"
			}
		}
	}
	if err := f.d.PutNotifications(states); err != nil && f.logger != nil {
		f.logger.Warn("persist alert delivery", "router_id", routerUserID, "check", checkName, "err", err)
	}
	return f.result(delivered, len(targets), sendErrors.err())
}

func (f *Fanout) rememberCard(routerID int64, check string, chatID, messageID int64, hardSince time.Time) error {
	if !hardSince.IsZero() {
		return f.d.AlertMessages().PutForHardSince(routerID, check, chatID, messageID, hardSince)
	}
	return f.d.AlertMessages().Put(routerID, check, chatID, messageID)
}

// ReplyToEach отвечает каждому получателю на его собственное сообщение о
// поломке. Кому сообщения не досталось (был недоступен, подключился позже),
// получает обычное сообщение без привязки -- лучше без ветки переписки, чем
// вообще без «починилось».
//
// Вердикт -- как у рассылки тревоги: ErrNoneDelivered, если получатели были,
// но не дошло никому (повторять стоит), nil -- если дошло хоть кому-то или
// слать некому (BOT-01: раньше сбой молча терялся). silent -- без звука (см.
// sendOne).
func (f *Fanout) ReplyToEach(ctx context.Context, routerUserID int64, checkName, text, parseMode string, silent bool) error {
	targets, err := RecipientsFor(f.d, routerUserID, f.adminID)
	if err != nil {
		return err
	}
	msgs, err := f.d.AlertMessages().List(routerUserID, checkName)
	if err != nil {
		return err
	}
	delivered := 0
	var sendErrors fanoutSendErrors
	for _, chatID := range targets {
		var replyTo *int64
		if mid, ok := msgs[chatID]; ok {
			replyTo = &mid
		}
		if _, err := f.sendOne(ctx, chatID, routerUserID, text, parseMode, replyTo, nil, silent); err != nil {
			if !f.noteFailure(chatID, routerUserID, err) {
				sendErrors.add(err)
			}
			continue
		}
		delivered++
		f.noteSuccess(chatID)
	}
	_, err = f.result(delivered, len(targets), sendErrors.err())
	return err
}

// ReplyKeyboardSender -- отправка с любым reply_markup. Нижних клавиатур у
// бота больше нет (цикл 5): сюда всегда приходит tg.InlineKeyboardMarkup --
// кнопки под сообщением, как под тревогой. Имя метода осталось прежним ради
// вызывающих (см. tg/client.go, SendMessageWithReplyKeyboard).
type ReplyKeyboardSender interface {
	Sender
	SendMessageWithReplyKeyboard(ctx context.Context, chatID int64, threadID *int64, text, parseMode string, replyTo *int64, markup any) (int64, error)
}

// SendWithReplyKeyboard рассылает текст с кнопками под сообщением. Если
// отправитель reply_markup не умеет, уведомление уходит без кнопок: потерять
// кнопки лучше, чем потерять сообщение.
func (f *Fanout) SendWithReplyKeyboard(ctx context.Context, routerUserID int64, text, parseMode string, markup any) (int, error) {
	targets, err := RecipientsFor(f.d, routerUserID, f.adminID)
	if err != nil {
		return 0, err
	}
	rks, hasKeyboard := f.s.(ReplyKeyboardSender)
	delivered := 0
	var sendErrors fanoutSendErrors
	for _, chatID := range targets {
		var sendErr error
		m := f.replyMarkupFor(chatID, routerUserID, markup)
		if hasKeyboard && m != nil {
			_, sendErr = rks.SendMessageWithReplyKeyboard(ctx, chatID, nil, text, parseMode, nil, m)
		} else {
			// Разметки нет или отправитель её не умеет: админ всё равно
			// получает ряд выключения через sendOne.
			_, sendErr = f.sendOne(ctx, chatID, routerUserID, text, parseMode, nil, nil, false)
		}
		if sendErr != nil {
			if !f.noteFailure(chatID, routerUserID, sendErr) {
				sendErrors.add(sendErr)
			}
			continue
		}
		delivered++
		f.noteSuccess(chatID)
	}
	return f.result(delivered, len(targets), sendErrors.err())
}

type fanoutSendErrors struct {
	notSent error
	maybe   error
}

func (e *fanoutSendErrors) add(err error) {
	if err == nil {
		return
	}
	if tg.KnownNotSent(err) {
		// Preserve a rate-limit signal because it controls poller backoff.
		if _, rateLimited := tg.RateLimitDelay(e.notSent); !rateLimited {
			e.notSent = err
		}
		return
	}
	e.maybe = err
}

func (e fanoutSendErrors) err() error {
	switch {
	case e.maybe != nil && e.notSent != nil:
		return errors.Join(e.notSent, fmt.Errorf("%w: %w", tg.ErrMaybeDelivered, e.maybe))
	case e.maybe != nil:
		return e.maybe
	default:
		return e.notSent
	}
}

// replyMarkupFor -- разметка для конкретного адресата рассылки. Приходит сюда
// tg.InlineKeyboardMarkup (отчёт о пробуждении), и админу к ней дописывается
// ряд «🔕 Не писать мне про этот роутер». Разметку другого вида (её сегодня
// никто не шлёт) метод отдаёт как есть.
func (f *Fanout) replyMarkupFor(chatID, routerUserID int64, markup any) any {
	if !f.isAdmin(chatID) {
		return markup
	}
	switch m := markup.(type) {
	case tg.InlineKeyboardMarkup:
		return *withAdminMuteRow(&m, routerUserID)
	case *tg.InlineKeyboardMarkup:
		return withAdminMuteRow(m, routerUserID)
	}
	return markup
}
