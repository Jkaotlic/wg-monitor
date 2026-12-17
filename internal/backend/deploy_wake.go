// internal/backend/deploy_wake.go
package backend

import (
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// activeCommandChecker -- узкая часть очереди, нужная постановке при
// пробуждении. Отдельный интерфейс с проверкой типа, а не метод в
// CommandSink: у того восемь десятков точек сборки в тестах, и расширение
// интерфейса сломало бы их все ради одной подсказки.
type activeCommandChecker interface {
	HasActiveCommand(userID int64, action string) bool
}

// activeEnqueueChecker -- атомарная «проверить и положить», нужна досылке при
// пробуждении, чтобы закрыть окно между HasActiveCommand и Enqueue (B1).
// Тот же узкий интерфейс-по-типу, что activeCommandChecker: расширять
// CommandSink нельзя по той же причине (восемь десятков сборок в тестах).
type activeEnqueueChecker interface {
	EnqueueIfNoActive(userID int64, cmd wire.Command) (bool, error)
}

// buildSelfUpdateCommand собирает команду обновления агента. Тело одинаковое
// у постановки после рестарта (deploy_resume.go) и у постановки при
// пробуждении, поэтому живёт в одном месте.
func buildSelfUpdateCommand(id, publicBaseURL, publicIP string, now time.Time, assignment db.PendingDeployState) wire.Command {
	cmd := wire.Command{
		ID:          id,
		Action:      "self_update",
		DeploySince: assignment.Since,
		RolloutID:   assignment.RolloutID,
		Args: map[string]any{
			"version":   assignment.Version,
			"repo_base": strings.TrimRight(strings.TrimSpace(publicBaseURL), "/") + "/v1/releases/download",
		},
		IssuedAt: now,
	}
	if ip := strings.TrimSpace(publicIP); ip != "" {
		cmd.Args["repo_resolve_ip"] = ip
	}
	if assignment.AllowDowngrade && assignment.RolloutID == "" {
		cmd.Args["allow_downgrade"] = true
	}
	return cmd
}

// ensurePendingDeployQueued -- досылка назначенного обновления, когда роутер
// вышел на связь: перед выдачей команд в GET /v1/cmd и на отчёте (в ветке
// requeue, когда версия агента ещё не совпала с целью).
//
// Зачем перед выдачей: включившийся агент первым делом опрашивает команды и
// только потом отчитывается (cmd/agent/main.go:132 против :141). Досылка
// только на отчёте опаздывала на весь первый опрос.
//
// Намерение оператора хранится в базе, поэтому источником правды остаётся
// она: пока стоит pending_version, каждый контакт без активной команды --
// новая попытка. Двойную выдачу исключает HasActiveCommand: активной
// считается и непротухшая в очереди, и выданная, пока не отжила свой TTL.
//
// Сдачу (give-up) эта функция НЕ решает: при исчерпанных попытках она просто
// не досылает. Опрос вызывает её раньше первого отчёта и не знает версию
// агента -- объявить «не ставится» здесь было бы преждевременно и давало бы
// ложную тревогу для роутера, который на самом деле уже обновился, но ещё не
// отчитался (review Important #1). Решение о сдаче -- только в handler.go на
// отчёте, после того как версия агента доказана (giveUpIfExhausted).
func ensurePendingDeployQueued(d Deps, uid int64, nickname string, now time.Time) {
	base := strings.TrimRight(strings.TrimSpace(d.PublicBaseURL), "/")
	if d.DB == nil || d.CommandSink == nil || base == "" {
		// Без публичного адреса ссылку на бинарь собрать нечем -- агент по
		// такой команде ничего не скачает.
		return
	}
	agentDeployMu.Lock()
	defer agentDeployMu.Unlock()
	st, err := d.DB.Users().PendingDeploy(uid)
	if err != nil {
		if d.Logger != nil {
			d.Logger.Warn("deploy on contact: read pending", "nickname", nickname, "err", err)
		}
		return
	}
	if st.Version == "" {
		return
	}
	if !rolloutDispatchAllowed(d.DB, st) || rolloutMaintenanceActive(d.CommandSink, uid) && st.RolloutID != "" {
		return
	}
	if pendingDeployExpired(st.Since, now) {
		cleared, err := d.DB.Users().ClearPendingDeploy(uid)
		if d.Logger != nil {
			d.Logger.Info("deploy on contact: pending deploy older than 90 days dropped",
				"nickname", nickname, "target_version", st.Version, "pending_since", st.Since,
				"cleared", cleared, "err", err)
		}
		return
	}
	if st.Attempts >= pendingDeployMaxAttempts {
		// Не сдаёмся здесь -- см. комментарий над функцией. Просто не
		// досылаем; решение примет отчёт, когда докажет версию. Активность всё
		// равно проверяем -- при активной команде и без того нечего логировать
		// каждый контакт молчаливым «ждём отчёт».
		if checker, ok := d.CommandSink.(activeCommandChecker); ok && checker.HasActiveCommand(uid, "self_update") {
			return
		}
		if d.Logger != nil {
			d.Logger.Info("deploy on contact: attempts exhausted; waiting for report to confirm version before giving up",
				"nickname", nickname, "target_version", st.Version, "attempts", st.Attempts)
		}
		return
	}
	enqueuePendingDeployIfNoActive(d, uid, nickname, base, now, st)
}

func rolloutDispatchAllowed(d *db.DB, st db.PendingDeployState) bool {
	if st.RolloutID == "" {
		return true
	}
	allowed, err := d.Rollouts().DispatchAllowed(st.RolloutID, serverVersion)
	return err == nil && allowed
}

func rolloutMaintenanceActive(sink CommandSink, uid int64) bool {
	checker, ok := sink.(activeCommandChecker)
	if !ok {
		return false
	}
	for _, action := range []string{"firmware_install", "awgm_update", "hrneo_update", "opkg_upgrade", "opkg_upgrade_selected", "opkg_feed_disable", "opkg_busybox_hold", "opkg_busybox_unhold", "service_restart"} {
		if checker.HasActiveCommand(uid, action) {
			return true
		}
	}
	return false
}

func matchDeployAssignment(st db.PendingDeployState, cmd wire.Command) bool {
	allowDowngrade, _ := cmd.Args["allow_downgrade"].(bool)
	return st.Version == commandVersionArg(cmd) && st.Since == cmd.DeploySince && st.RolloutID == cmd.RolloutID &&
		st.AllowDowngrade == allowDowngrade
}

func authorizeDeployCommand(d Deps, uid int64, command wire.Command, now time.Time) (bool, error) {
	if command.Action != "self_update" || command.DeploySince == "" || d.DB == nil {
		return true, nil
	}
	agentDeployMu.Lock()
	defer agentDeployMu.Unlock()
	st, err := d.DB.Users().PendingDeploy(uid)
	if err != nil || !matchDeployAssignment(st, command) || pendingDeployExpired(st.Since, now) {
		return false, err
	}
	if command.RolloutID == "" {
		return true, nil
	}
	if rolloutMaintenanceActive(d.CommandSink, uid) {
		return false, nil
	}
	return d.DB.Rollouts().ClaimCommand(command.RolloutID, uid, st.Version, now, serverVersion)
}

// enqueuePendingDeployIfNoActive кладёт свежую команду обновления, только
// если для пользователя ещё нет активной self_update. Предпочитает
// атомарную проверку-и-постановку очереди (activeEnqueueChecker): у
// production-очереди (cmd.Queue) HasActiveCommand и Enqueue раздельными
// вызовами оставляли окно двойной выдачи (B1) -- досылка при пробуждении
// (эта функция) и опрос/отчёт, вызывающие её почти одновременно для одного
// и того же роутера, оба видели «не занято» и оба ставили команду. Без
// такого метода у CommandSink (тестовые дублёры) поведение прежнее:
// раздельные проверка и постановка -- тесты этот путь и покрывают.
//
// Прежняя протухшая команда того же действия вытесняется очередью сама
// (queue.go supersede) в обоих путях.
func enqueuePendingDeployIfNoActive(d Deps, uid int64, nickname, base string, now time.Time, assignment db.PendingDeployState) bool {
	id, err := newCmdID()
	if err != nil {
		if d.Logger != nil {
			d.Logger.Warn("deploy on contact: id gen failed", "nickname", nickname, "err", err)
		}
		return false
	}
	target := assignment.Version
	cmd := buildSelfUpdateCommand(id, base, d.PublicIP, now, assignment)
	if enq, ok := d.CommandSink.(activeEnqueueChecker); ok {
		queued, err := enq.EnqueueIfNoActive(uid, cmd)
		if err != nil {
			if d.Logger != nil {
				d.Logger.Warn("deploy on contact: enqueue failed",
					"nickname", nickname, "target_version", target, "err", err)
			}
			return false
		}
		if !queued {
			return false
		}
		if d.Logger != nil {
			d.Logger.Info("deploy on contact: re-queued self_update",
				"nickname", nickname, "user_id", uid, "target_version", target, "cmd_id", id)
		}
		return true
	}
	if checker, ok := d.CommandSink.(activeCommandChecker); ok && checker.HasActiveCommand(uid, "self_update") {
		return false
	}
	if err := d.CommandSink.Enqueue(uid, cmd); err != nil {
		if d.Logger != nil {
			d.Logger.Warn("deploy on contact: enqueue failed",
				"nickname", nickname, "target_version", target, "err", err)
		}
		return false
	}
	if d.Logger != nil {
		d.Logger.Info("deploy on contact: re-queued self_update",
			"nickname", nickname, "user_id", uid, "target_version", target, "cmd_id", id)
	}
	return true
}
