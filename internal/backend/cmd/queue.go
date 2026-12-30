// Package cmd is the in-memory command channel between backend and agents.
//
// Жизнь команды: мини-апп (или дашборд) ставит wire.Command человеку → агент
// забирает её долгим опросом GET /v1/cmd → выполняет → POST /v1/cmd/result
// возвращает итог сюда, и его забирает опрос того, кто команду поставил.
// Рестарт бэкенда очередь теряет: человек повторяет действие (ничего денежного
// и внешнего команда не меняет, пока агент её не выполнил).
package cmd

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// resultEntry пара́ет полезную нагрузку с временем создания, чтобы уборщик
// Sweep вымётывал протухшее (LOGIC-02). Без этого карта росла бы всё время
// жизни процесса.
var ErrDuplicateResult = errors.New("duplicate command result")
var ErrUnissuedResult = errors.New("command result does not match an issued command")

// ErrQueueFull -- у пользователя уже maxPendingPerUser невыданных команд
// (BUG-01). Без потолка очередь спящего роутера росла бы всё время жизни
// процесса: рестарт — единственное, что её обнуляет.
var ErrQueueFull = errors.New("command queue is full")

// maxPendingPerUser -- потолок невыданных команд одного пользователя. Связка
// с Sweep: протухшее вымётывается по TTL, а cap ограничивает живое. Значение
// с запасом выше любой штатной пачки (массовая постановка из мини-аппа — до
// ~50 за всплеск), но всё ещё конечное: цикл-баг клиента не раздует процесс.
const maxPendingPerUser = 64

type resultEntry struct {
	result     wire.CommandResult
	recordedAt time.Time
	// action -- действие команды, продублированное рядом с её результатом.
	//
	// Дубль не от лени: граница по роли на опросе результата
	// (miniappCommandResultHandler) обязана знать действие, а запись о
	// выдаче живёт МЕНЬШЕ результата. Sweep чистит issued по issuedAt, а
	// results по recordedAt одним cutoff, и issuedAt всегда раньше -- значит
	// issued вымётывается первым, и без этого поля действие становилось бы
	// «неизвестным» при живом результате. Здесь оно живёт ровно столько же,
	// сколько сам результат.
	action string
	// Authorization for service_restart also depends on the target. Store only
	// an allowlisted owner-only name for that check after issued is swept.
	ownerOnlyService string
}

type commandEntry struct {
	cmd      wire.Command
	issuedAt time.Time
	// activeUntil -- до какого момента выданная команда держит досылку.
	// Ноль -- по TTL действия (прежнее поведение). Ставит ReleaseActive,
	// когда агент уже ответил и держать повтор до конца TTL незачем.
	activeUntil time.Time
}

// ExpiredCommandHandler observes commands dropped before issue, either because
// their TTL expired at dequeue time or because a newer command superseded them.
type ExpiredCommandHandler func(userID int64, cmd wire.Command)

// Queue is per-user FIFO queues plus a per-(user,id) result map.
// Concurrent-safe. Single mutex is fine — operations are short and the fleet
// is ~10 users, not 10k.
type Queue struct {
	mu      sync.Mutex
	pending map[int64][]wire.Command // userID → FIFO
	results map[int64]map[string]resultEntry
	issued  map[int64]map[string]commandEntry
	changed chan struct{} // current notification, closed and cleared on change
	onDrop  ExpiredCommandHandler
	logger  *slog.Logger // optional; nil → slog.Default()
	// limits -- потолок одновременных выдач по действию (SetDispatchLimit).
	limits map[string]dispatchLimit
}

// dispatchLimit -- сколько команд действия может быть в работе у всего парка
// разом: выдана агенту, ответа нет, и с выдачи прошло меньше window.
type dispatchLimit struct {
	max    int
	window time.Duration
}

// SetLogger overrides the queue's structured logger. Used by main to inject
// the JSON-handler with `component=cmd_queue` (OBS-08). Tests skip this.
func (q *Queue) SetLogger(l *slog.Logger) {
	q.logger = l
}

func (q *Queue) SetExpiredCommandHandler(h ExpiredCommandHandler) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.onDrop = h
}

// SetDispatchLimit ограничивает, скольким агентам разом выдаётся action.
// Сверх потолка команда остаётся в очереди (и считается активной -- досылка
// вторую не положит), а опрос отдаёт следующую за ней команду другого
// действия. Место освобождает ответ агента или истёкшее window -- агент мог
// уйти в перезагрузку, не ответив. max <= 0 снимает ограничение.
func (q *Queue) SetDispatchLimit(action string, maxInFlight int, window time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if maxInFlight <= 0 {
		delete(q.limits, action)
		return
	}
	if q.limits == nil {
		q.limits = make(map[string]dispatchLimit)
	}
	q.limits[action] = dispatchLimit{max: maxInFlight, window: window}
}

// dispatchBlockedLocked -- упёрлось ли действие в потолок одновременных выдач.
func (q *Queue) dispatchBlockedLocked(action string, now time.Time) bool {
	lim, ok := q.limits[action]
	if !ok {
		return false
	}
	n := 0
	for uid, bucket := range q.issued {
		for id, e := range bucket {
			if e.cmd.Action != action || now.Sub(e.issuedAt) >= lim.window {
				continue
			}
			if _, answered := q.results[uid][id]; answered {
				continue
			}
			n++
		}
	}
	return n >= lim.max
}

func (q *Queue) log() *slog.Logger {
	if q.logger != nil {
		return q.logger
	}
	return slog.Default()
}

func New() *Queue {
	return &Queue{
		pending: make(map[int64][]wire.Command),
		results: make(map[int64]map[string]resultEntry),
		issued:  make(map[int64]map[string]commandEntry),
	}
}

func (q *Queue) notifyLocked() {
	if q.changed != nil {
		close(q.changed)
		q.changed = nil
	}
}

// waitLocked captures the notification under the same lock as the predicate.
// Closing the channel, cancelling the context, or firing the timer remains
// observable even if it happens before this waiter reaches the select.
func (q *Queue) waitLocked(ctx context.Context, timeout <-chan time.Time) {
	if q.changed == nil {
		q.changed = make(chan struct{})
	}
	changed := q.changed
	q.mu.Unlock()
	select {
	case <-changed:
	case <-ctx.Done():
	case <-timeout:
	}
	q.mu.Lock()
}

func defaultCommandTTL(action string) time.Duration {
	switch action {
	case "self_update":
		return 30 * time.Minute
	case "firmware_install", "service_restart", "awgm_update", "hrneo_update":
		return 10 * time.Minute
	default:
		return 15 * time.Minute
	}
}

// CommandTTL -- сколько команда этого действия ждёт агента в очереди. Экспорт
// нужен мини-аппу: ответ на постановку спящему роутеру называет это число
// («выполнится, если он проснётся в течение N минут»).
func CommandTTL(action string) time.Duration {
	return defaultCommandTTL(action)
}

func commandExpired(cmd wire.Command, now time.Time) bool {
	return !cmd.ExpiresAt.IsZero() && !now.Before(cmd.ExpiresAt)
}

func supersedesPending(action string) bool {
	return action == "self_update"
}

func (q *Queue) prepareCommand(userID int64, cmd wire.Command) (wire.Command, error) {
	if cmd.ID == "" {
		q.log().Warn("queue enqueue rejected", "reason", "id-empty", "user_id", userID, "action", cmd.Action)
		return wire.Command{}, errors.New("command id is required")
	}
	if !wire.IsValidCommandAction(cmd.Action) {
		q.log().Warn("queue enqueue rejected", "reason", "invalid-action", "user_id", userID, "action", cmd.Action)
		return wire.Command{}, errors.New("invalid command action: " + cmd.Action)
	}
	if cmd.IssuedAt.IsZero() {
		cmd.IssuedAt = time.Now().UTC()
	}
	if cmd.ExpiresAt.IsZero() {
		cmd.ExpiresAt = cmd.IssuedAt.Add(defaultCommandTTL(cmd.Action))
	}
	return cmd, nil
}

func (q *Queue) enqueueLocked(userID int64, cmd wire.Command) (int, []wire.Command, error) {
	var dropped []wire.Command
	if supersedesPending(cmd.Action) {
		filtered := q.pending[userID][:0]
		for _, existing := range q.pending[userID] {
			if existing.Action == cmd.Action {
				dropped = append(dropped, existing)
				continue
			}
			filtered = append(filtered, existing)
		}
		if len(filtered) == 0 {
			delete(q.pending, userID)
		} else {
			q.pending[userID] = filtered
		}
	}
	if len(q.pending[userID]) >= maxPendingPerUser {
		q.log().Warn("queue enqueue rejected", "reason", "queue-full", "user_id", userID, "action", cmd.Action, "pending", len(q.pending[userID]))
		return len(q.pending[userID]), dropped, ErrQueueFull
	}
	q.pending[userID] = append(q.pending[userID], cmd)
	return len(q.pending[userID]), dropped, nil
}

func notifyDroppedCommands(userID int64, h ExpiredCommandHandler, dropped []wire.Command) {
	if h == nil {
		return
	}
	for _, cmd := range dropped {
		h(userID, cmd)
	}
}

// Enqueue appends cmd to userID's queue and wakes any waiter.
// Validates ID non-empty and Action whitelist.
func (q *Queue) Enqueue(userID int64, cmd wire.Command) error {
	cmd, err := q.prepareCommand(userID, cmd)
	if err != nil {
		return err
	}
	q.mu.Lock()
	pendingLen, dropped, err := q.enqueueLocked(userID, cmd)
	onDrop := q.onDrop
	if err == nil {
		q.notifyLocked()
	}
	q.mu.Unlock()
	notifyDroppedCommands(userID, onDrop, dropped)
	if err != nil {
		return err
	}
	q.log().Debug("queue enqueue", "user_id", userID, "cmd_id", cmd.ID, "action", cmd.Action, "pending", pendingLen)
	return nil
}

// DropPending removes all queued (not-yet-issued) commands of the given action
// for a user and returns them. Backs the operator's "cancel pending deploy"
// action: dropping a queued self_update means it never fires when a sleeping
// agent later wakes. The expired-command handler is NOT invoked — the caller
// owns the pending-state cleanup (so it can clear unconditionally).
func (q *Queue) DropPending(userID int64, action string) []wire.Command {
	q.mu.Lock()
	defer q.mu.Unlock()
	queue := q.pending[userID]
	if len(queue) == 0 {
		return nil
	}
	var dropped []wire.Command
	filtered := queue[:0]
	for _, existing := range queue {
		if existing.Action == action {
			dropped = append(dropped, existing)
			continue
		}
		filtered = append(filtered, existing)
	}
	if len(filtered) == 0 {
		delete(q.pending, userID)
	} else {
		q.pending[userID] = filtered
	}
	if len(dropped) > 0 {
		q.log().Debug("queue drop pending", "user_id", userID, "action", action, "dropped", len(dropped))
	}
	return dropped
}

// DropPendingByPrefix removes queued pending commands for userID matching both
// action and ID prefix without disturbing unrelated manual commands.
func (q *Queue) DropPendingByPrefix(userID int64, action, prefix string) []wire.Command {
	q.mu.Lock()
	defer q.mu.Unlock()
	queue := q.pending[userID]
	if len(queue) == 0 {
		return nil
	}
	var dropped []wire.Command
	filtered := queue[:0]
	for _, existing := range queue {
		if existing.Action == action && strings.HasPrefix(existing.ID, prefix) {
			dropped = append(dropped, existing)
			continue
		}
		filtered = append(filtered, existing)
	}
	if len(filtered) == 0 {
		delete(q.pending, userID)
	} else {
		q.pending[userID] = filtered
	}
	if len(dropped) > 0 {
		q.log().Debug("queue drop pending by prefix", "user_id", userID, "action", action, "prefix", prefix, "dropped", len(dropped))
	}
	return dropped
}

// DiscardUndelivered removes a command claimed by Dequeue but denied by the
// assignment gate before any response was sent. It frees the dispatch slot.
func (q *Queue) DiscardUndelivered(userID int64, commandID string) {
	q.mu.Lock()
	delete(q.issued[userID], commandID)
	q.notifyLocked()
	q.mu.Unlock()
}

// DropPendingRollout releases queued slots for a stopped campaign without
// touching manual commands or work previously issued to an agent.
func (q *Queue) DropPendingRollout(rolloutID string) []wire.Command {
	byRouter := q.DropPendingRolloutByRouter(rolloutID)
	var dropped []wire.Command
	for _, cmds := range byRouter {
		dropped = append(dropped, cmds...)
	}
	return dropped
}

// DropPendingRolloutByRouter releases queued slots for a stopped campaign
// grouped by router ID so callers can finish router-scoped operations.
func (q *Queue) DropPendingRolloutByRouter(rolloutID string) map[int64][]wire.Command {
	if rolloutID == "" {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	var dropped map[int64][]wire.Command
	for userID, commands := range q.pending {
		kept := commands[:0]
		for _, cmd := range commands {
			if cmd.RolloutID == rolloutID {
				if dropped == nil {
					dropped = make(map[int64][]wire.Command)
				}
				dropped[userID] = append(dropped[userID], cmd)
			} else {
				kept = append(kept, cmd)
			}
		}
		if len(kept) == 0 {
			delete(q.pending, userID)
		} else {
			q.pending[userID] = kept
		}
	}
	return dropped
}

// Dequeue returns the head command for userID. If empty, waits up to
// holdTimeout for an Enqueue or until ctx is done. Returns (nil, false) if
// timed out or ctx cancelled. Otherwise (cmd, true).
func (q *Queue) Dequeue(ctx context.Context, userID int64, holdTimeout time.Duration) (*wire.Command, bool) {
	deadline := time.Now().Add(holdTimeout)
	timer := time.NewTimer(holdTimeout)
	defer timer.Stop()

	q.mu.Lock()
	defer q.mu.Unlock()
	for {
		// Опрос уже оборван: команду, выданную в мёртвое соединение, агент не
		// получит, а self_update держала бы место в раздаче до конца окна.
		if ctx.Err() != nil {
			return nil, false
		}
		if idx := q.nextDispatchableLocked(userID, time.Now()); idx >= 0 {
			cmds := q.pending[userID]
			head := cmds[idx]
			var tail []wire.Command
			if idx == 0 {
				// Realloc when slack >= 4× live entries to release the underlying
				// array (BUG-22). Stays an O(1) amortised pop in the steady-state
				// small-queue case.
				tail = cmds[1:]
				if len(tail) > 16 && cap(tail) > 4*len(tail) {
					fresh := make([]wire.Command, len(tail))
					copy(fresh, tail)
					tail = fresh
				}
			} else {
				// Придержанная команда (SetDispatchLimit) остаётся на своём месте,
				// забираем стоящую за ней.
				tail = make([]wire.Command, 0, len(cmds)-1)
				tail = append(tail, cmds[:idx]...)
				tail = append(tail, cmds[idx+1:]...)
			}
			if len(tail) == 0 {
				delete(q.pending, userID)
			} else {
				q.pending[userID] = tail
			}
			if commandExpired(head, time.Now()) {
				if head.Action != "self_update" || q.onDrop == nil {
					q.log().Warn("queue drop expired command", "user_id", userID, "cmd_id", head.ID, "action", head.Action)
				}
				if h := q.onDrop; h != nil {
					q.mu.Unlock()
					h(userID, head)
					q.mu.Lock()
				}
				continue
			}
			bucket, ok := q.issued[userID]
			if !ok {
				bucket = make(map[string]commandEntry)
				q.issued[userID] = bucket
			}
			bucket[head.ID] = commandEntry{cmd: head, issuedAt: time.Now()}
			return &head, true
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return nil, false
		}
		q.waitLocked(ctx, timer.C)
	}
}

// ReturnUndelivered возвращает в голову очереди команду, которую Dequeue
// выдал, а ответ с ней до агента не дошёл (опрос оборвался). Запись о выдаче
// снимается -- место в раздаче (SetDispatchLimit) свободно сразу, а не через
// окно. Если на ответ уже есть результат, команда дошла -- ничего не делаем;
// если за это время положили новую self_update, старая не возвращается.
func (q *Queue) ReturnUndelivered(userID int64, cmd wire.Command) {
	q.mu.Lock()
	if _, answered := q.results[userID][cmd.ID]; answered {
		q.mu.Unlock()
		return
	}
	if bucket := q.issued[userID]; bucket != nil {
		delete(bucket, cmd.ID)
		if len(bucket) == 0 {
			delete(q.issued, userID)
		}
	}
	back := true
	for _, c := range q.pending[userID] {
		if c.ID == cmd.ID || (supersedesPending(cmd.Action) && c.Action == cmd.Action) {
			back = false
			break
		}
	}
	if back {
		q.pending[userID] = append([]wire.Command{cmd}, q.pending[userID]...)
	}
	q.notifyLocked()
	q.mu.Unlock()
	q.log().Info("queue return undelivered", "user_id", userID, "cmd_id", cmd.ID, "action", cmd.Action, "requeued", back)
}

// nextDispatchableLocked -- индекс первой команды userID, которую можно
// отдать сейчас: протухшую (её Dequeue выбросит) или не упёршуюся в потолок
// выдач. -1 -- отдавать нечего.
func (q *Queue) nextDispatchableLocked(userID int64, now time.Time) int {
	for i, c := range q.pending[userID] {
		if commandExpired(c, now) || !q.dispatchBlockedLocked(c.Action, now) {
			return i
		}
	}
	return -1
}

// RecordResult stores result under (userID, result.ID) and wakes any AwaitResult waiter.
//
// Status validation: пустой статус — отказ (явный bug в агенте). Любой
// non-empty статус принимаем — log-and-accept policy (см. handler.go).
// Whitelist enforcement (validCommandResultStatuses) был причиной потери
// данных при rolling-upgrade флота с новым агентом, эмитящим неизвестный
// backend'у статус.
func (q *Queue) RecordResult(userID int64, result wire.CommandResult) error {
	if result.ID == "" {
		q.log().Warn("queue record result rejected", "reason", "id-empty", "user_id", userID)
		return errors.New("result id is required")
	}
	if result.Status == "" {
		q.log().Warn("queue record result rejected", "reason", "status-empty", "user_id", userID, "cmd_id", result.ID)
		return errors.New("result status is required")
	}
	q.mu.Lock()
	bucket := q.results[userID]
	if _, exists := bucket[result.ID]; exists {
		q.mu.Unlock()
		q.log().Debug("queue duplicate result ignored", "user_id", userID, "cmd_id", result.ID, "status", result.Status)
		return ErrDuplicateResult
	}
	issued, ok := q.issued[userID][result.ID]
	if !ok {
		q.mu.Unlock()
		q.log().Warn("queue record result rejected", "reason", "cmd-not-issued", "user_id", userID, "cmd_id", result.ID)
		return ErrUnissuedResult
	}
	if bucket == nil {
		bucket = make(map[string]resultEntry)
		q.results[userID] = bucket
	}
	bucket[result.ID] = resultEntry{
		result:           result,
		recordedAt:       time.Now(),
		action:           issued.cmd.Action,
		ownerOnlyService: ownerOnlyServiceName(issued.cmd.Action, issued.cmd.Args),
	}
	q.notifyLocked()
	q.mu.Unlock()
	q.log().Debug("queue record result", "user_id", userID, "cmd_id", result.ID, "status", result.Status)
	return nil
}

// ResultRecordedAt -- когда очередь записала результат команды (userID, id).
// false -- результата нет (ещё не пришёл или уже выметен Sweep). Мини-апп по
// этому времени отличает свежий ответ роутера от пролежавшего: решение об
// удалении VPN-туннеля принимается только по свежему снимку.
func (q *Queue) ResultRecordedAt(userID int64, id string) (time.Time, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	r, ok := q.results[userID][id]
	if !ok {
		return time.Time{}, false
	}
	return r.recordedAt, true
}

// RequiresOwner reports whether a command's arguments require the owner's role.
func RequiresOwner(action string, args map[string]any) bool {
	return ownerOnlyServiceName(action, args) != ""
}

func ownerOnlyServiceName(action string, args map[string]any) string {
	if action != "service_restart" {
		return ""
	}
	name, _ := args["name"].(string)
	switch name {
	case "hrneo_start", "hrneo_stop":
		return name
	default:
		return ""
	}
}

// CommandByID returns the pending or issued command for (userID, cmdID).
// Once Sweep removes the issued command, the recorded result supplies the
// identity and the arguments required to check access to it.
func (q *Queue) CommandByID(userID int64, cmdID string) (wire.Command, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	// SEC-02: ещё не выданная команда тоже известна. Без этого гейт роли на
	// опросе результата пропускал ожидание, пока команда стояла в очереди,
	// и отдавал ответ, пришедший за время этого ожидания.
	for _, c := range q.pending[userID] {
		if c.ID == cmdID {
			return c, true
		}
	}
	if bucket, ok := q.issued[userID]; ok {
		if entry, ok := bucket[cmdID]; ok {
			return entry.cmd, true
		}
	}
	if bucket, ok := q.results[userID]; ok {
		if entry, ok := bucket[cmdID]; ok && entry.action != "" {
			c := wire.Command{ID: cmdID, Action: entry.action}
			if entry.ownerOnlyService != "" {
				c.Args = map[string]any{"name": entry.ownerOnlyService}
			}
			return c, true
		}
	}
	return wire.Command{}, false
}

// HasActiveCommand сообщает, есть ли у пользователя команда этого действия
// в работе: либо непротухшая в очереди, либо уже выданная агенту и ещё не
// отжившая свой TTL.
//
// Нужен постановке обновления при пробуждении (backend/deploy_wake.go):
// агент шлёт отчёт раз в минуту, и без этой проверки каждый следующий отчёт
// клал бы роутеру ещё один self_update, пока тот качает бинарь.
//
// Выданная команда считается активной не бессрочно: агент может уйти в
// перезагрузку, не вернув результата, и тогда запись в issued провисит до
// ближайшего Sweep. Порог -- собственный TTL действия: после него попытка
// считается потерянной, и следующий отчёт вправе начать заново.
func (q *Queue) HasActiveCommand(userID int64, action string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.hasActiveCommandLocked(userID, action, time.Now())
}

// hasActiveCommandLocked -- тело HasActiveCommand, вызываемое уже под q.mu.
// Отдельная функция нужна EnqueueIfNoActive: проверка и постановка обязаны
// разделить одну блокировку, иначе между ними остаётся окно (см. его
// комментарий).
func (q *Queue) hasActiveCommandLocked(userID int64, action string, now time.Time) bool {
	for _, c := range q.pending[userID] {
		if c.Action == action && !commandExpired(c, now) {
			return true
		}
	}
	ttl := defaultCommandTTL(action)
	for _, e := range q.issued[userID] {
		if e.cmd.Action != action {
			continue
		}
		if !e.activeUntil.IsZero() {
			if now.Before(e.activeUntil) {
				return true
			}
			continue
		}
		if now.Sub(e.issuedAt) < ttl {
			return true
		}
	}
	return false
}

// ReleaseActive отпускает выданную команду раньше её TTL: через cooldown она
// перестаёт считаться активной, и досылка вправе положить новую. Нужна
// ответу «прокси релизов занят» (backend/deploy_attempts.go): агент уже
// вернул результат, а ждать полчаса TTL ради повтора -- значит обновлять парк
// до вечера. Продлить активность дальше TTL нельзя. false -- такой выданной
// команды нет.
func (q *Queue) ReleaseActive(userID int64, cmdID string, cooldown time.Duration) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	e, ok := q.issued[userID][cmdID]
	if !ok {
		return false
	}
	until := time.Now().Add(cooldown)
	if ttlEnd := e.issuedAt.Add(defaultCommandTTL(e.cmd.Action)); until.After(ttlEnd) {
		until = ttlEnd
	}
	e.activeUntil = until
	q.issued[userID][cmdID] = e
	return true
}

// EnqueueIfNoActive кладёт cmd, только если у userID сейчас нет активной
// команды того же действия (см. HasActiveCommand). Атомарная замена паре
// раздельных вызовов HasActiveCommand+Enqueue (deploy_wake.go): у раздельных
// вызовов было окно между проверкой и постановкой, где второй параллельный
// контакт (например опрос и отчёт одного роутера почти одновременно) тоже
// успевал увидеть «не занято» и тоже поставить команду -- к тому моменту
// первая уже могла уйти из pending в issued (её выдал Dequeue), и supersede
// в enqueueLocked её не находил, так что в очереди оказывались две self_update
// разом (B1, минус backend, 2026-09-15).
//
// Возвращает (true, nil), когда постановка прошла, и (false, nil), когда
// действие уже занято -- это не ошибка, а нормальный исход досылки.
func (q *Queue) EnqueueIfNoActive(userID int64, cmd wire.Command) (bool, error) {
	cmd, err := q.prepareCommand(userID, cmd)
	if err != nil {
		return false, err
	}
	q.mu.Lock()
	if q.hasActiveCommandLocked(userID, cmd.Action, time.Now()) {
		q.mu.Unlock()
		return false, nil
	}
	pendingLen, dropped, err := q.enqueueLocked(userID, cmd)
	onDrop := q.onDrop
	if err == nil {
		q.notifyLocked()
	}
	q.mu.Unlock()
	notifyDroppedCommands(userID, onDrop, dropped)
	if err != nil {
		return false, err
	}
	q.log().Debug("queue enqueue if no active", "user_id", userID, "cmd_id", cmd.ID, "action", cmd.Action, "pending", pendingLen)
	return true, nil
}

// AwaitResult blocks until RecordResult lands a matching (userID,id) entry,
// or the timeout/ctx-cancel hits. Useful for the TG callback handler that
// wants to display the action's outcome inline.
func (q *Queue) AwaitResult(ctx context.Context, userID int64, id string, timeout time.Duration) (*wire.CommandResult, bool) {
	deadline := time.Now().Add(timeout)
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	q.mu.Lock()
	defer q.mu.Unlock()
	for {
		if bucket, ok := q.results[userID]; ok {
			if r, found := bucket[id]; found {
				out := r.result
				return &out, true
			}
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			slog.Debug("AwaitResult timeout", "user_id", userID, "cmd_id", id, "waited", timeout)
			return nil, false
		}
		q.waitLocked(ctx, timer.C)
	}
}

// Sweep evicts result and issued entries older than ttl and pending commands
// whose TTL has already expired. Caller drives the schedule (see
// cmd/backend/main.go); not auto-spawned to keep the package dependency-free
// of context plumbing. Returns the number of evicted results and pending
// commands.
//
// BUG-01: раньше pending с истёкшим ExpiresAt жил в очереди до перезапуска
// процесса, если роутер так и не проснулся — TTL проверялся только на
// Dequeue. Для парка, где роутеры спят неделями, это и утечка памяти, и
// вечно «висящая» команда на экранах. Просроченные pending уходят через тот
// же ExpiredCommandHandler, что и на Dequeue. Для self_update назначение
// остаётся в базе и будет заново поставлено в очередь при контакте агента.
func (q *Queue) Sweep(ttl time.Duration) (results, pending int) {
	if ttl <= 0 {
		return 0, 0
	}
	cutoff := time.Now().Add(-ttl)
	now := time.Now()
	type droppedCmd struct {
		userID int64
		cmd    wire.Command
	}
	var dropped []droppedCmd
	q.mu.Lock()
	for uid, bucket := range q.results {
		for id, e := range bucket {
			if e.recordedAt.Before(cutoff) {
				delete(bucket, id)
				results++
			}
		}
		if len(bucket) == 0 {
			delete(q.results, uid)
		}
	}
	for uid, bucket := range q.issued {
		for id, e := range bucket {
			if e.issuedAt.Before(cutoff) {
				delete(bucket, id)
			}
		}
		if len(bucket) == 0 {
			delete(q.issued, uid)
		}
	}
	for uid, queue := range q.pending {
		filtered := queue[:0]
		for _, c := range queue {
			if commandExpired(c, now) {
				dropped = append(dropped, droppedCmd{userID: uid, cmd: c})
				pending++
				continue
			}
			filtered = append(filtered, c)
		}
		if len(filtered) == 0 {
			delete(q.pending, uid)
		} else {
			q.pending[uid] = filtered
		}
	}
	onDrop := q.onDrop
	q.mu.Unlock()
	for _, d := range dropped {
		if d.cmd.Action != "self_update" || onDrop == nil {
			q.log().Warn("queue sweep expired pending command", "user_id", d.userID, "cmd_id", d.cmd.ID, "action", d.cmd.Action)
		}
		if onDrop != nil {
			onDrop(d.userID, d.cmd)
		}
	}
	return results, pending
}
