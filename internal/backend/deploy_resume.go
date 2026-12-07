// internal/backend/deploy_resume.go
package backend

import (
	"log/slog"
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// deployEnqueuer -- узкая часть CommandSink, нужная возобновлению. Отдельный
// интерфейс, чтобы тест не изображал всю очередь ради одного метода.
type deployEnqueuer interface {
	Enqueue(userID int64, cmd wire.Command) error
	// DropPending снимает прежние команды того же действия. Без него каждый
	// рестарт клал роутеру ещё один self_update: роутер, которого нет на
	// связи, копил их и, вернувшись, пошёл бы за бинарём столько раз, сколько
	// было перезапусков.
	DropPending(userID int64, action string) []wire.Command
}

// ResumePendingDeploys заново ставит в очередь обновления, назначенные до
// рестарта.
//
// Очередь команд живёт в памяти, а отметка «обновление назначено» -- в базе
// (users.pending_version). Рестарт бэкенда стирал первое и оставлял второе:
// роутер месяцами числился «ждёт v0.18.5», хотя команды ему уже никто не
// пошлёт. В дашборде это выглядело ожиданием, а на деле было потерянной
// операцией -- ровно тот случай, когда состояние врёт о происходящем.
//
// Обработчик просроченных команд (deploy_expiry.go) эту дыру не закрывает: он
// срабатывает, когда команда протухает В ЖИВОЙ очереди, а при рестарте она
// исчезает молча.
//
// Намерение оператора хранится в базе, поэтому восстанавливается именно оно:
// та же версия, та же ссылка на бинарь. Команда, ушедшая роутеру, который
// сейчас офлайн, дождётся его в очереди -- как и в первый раз.
func ResumePendingDeploys(d *db.DB, sink deployEnqueuer, publicBaseURL, publicIP string, logger *slog.Logger) int {
	if d == nil || sink == nil {
		return 0
	}
	base := strings.TrimRight(strings.TrimSpace(publicBaseURL), "/")
	if base == "" {
		// Без публичного адреса ссылку на бинарь собрать нечем, и агент по
		// такой команде ничего не скачает. Промолчать здесь -- значит снова
		// оставить роутер в ожидании, которое ничем не кончится.
		if logger != nil {
			logger.Warn("resume deploys: public_base_url not set; pending deploys stay unqueued")
		}
		return 0
	}
	users, err := d.Users().GetAll()
	if err != nil {
		if logger != nil {
			logger.Warn("resume deploys: list users failed", "err", err)
		}
		return 0
	}
	states, err := d.Users().PendingDeployStates()
	if err != nil {
		if logger != nil {
			logger.Warn("resume deploys: read attempts failed", "err", err)
		}
		return 0
	}
	now := time.Now().UTC()
	resumed := 0
	for _, u := range users {
		st, ok := states[u.ID]
		target := strings.TrimSpace(stringValue(u.PendingVersion))
		if !ok || target == "" || st.Version != target {
			continue
		}
		if pendingDeployExpired(stringValue(u.PendingSince), now) {
			cleared, clearErr := d.Users().ClearPendingDeploy(u.ID)
			if logger != nil {
				logger.Info("resume deploys: pending deploy older than 90 days dropped",
					"nickname", u.Nickname, "target_version", target,
					"pending_since", stringValue(u.PendingSince), "cleared", cleared, "err", clearErr)
			}
			continue
		}
		if !rolloutDispatchAllowed(d, st) || st.Attempts >= pendingDeployMaxAttempts {
			if logger != nil {
				logger.Info("resume deploys: attempts exhausted; left to next contact",
					"nickname", u.Nickname, "target_version", target, "attempts", st.Attempts)
			}
			continue
		}
		id, err := newCmdID()
		if err != nil {
			if logger != nil {
				logger.Warn("resume deploys: id gen failed", "nickname", u.Nickname, "err", err)
			}
			continue
		}
		cmd := buildSelfUpdateCommand(id, base, publicIP, now, st)
		dropped := sink.DropPending(u.ID, "self_update")
		if len(dropped) > 0 && logger != nil {
			logger.Info("resume deploys: сняли прежние команды обновления",
				"nickname", u.Nickname, "count", len(dropped))
		}
		if err := sink.Enqueue(u.ID, cmd); err != nil {
			if logger != nil {
				logger.Warn("resume deploys: enqueue failed",
					"nickname", u.Nickname, "target_version", target, "err", err)
			}
			continue
		}
		resumed++
		if logger != nil {
			logger.Info("resume deploys: re-queued self_update after restart",
				"nickname", u.Nickname, "user_id", u.ID, "target_version", target,
				"pending_since", stringValue(u.PendingSince), "cmd_id", id)
		}
	}
	return resumed
}
