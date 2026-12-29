// Package retention runs periodic maintenance on the backend SQLite DB:
// prunes old events, runs VACUUM to reclaim space, and checkpoints the WAL
// so it doesn't grow unbounded after a crash. All three operations are
// individually opt-out via zero-valued config.
package retention

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
)

var errVacuumMoreWork = errors.New("retention: more free pages remain")

// Config governs periodic DB maintenance. Each field 0 disables that operation.
type Config struct {
	EventsDays         int           // delete events older than this; 0 disables
	VacuumInterval     time.Duration // VACUUM cadence; 0 disables
	WALCheckpointEvery time.Duration // wal_checkpoint(TRUNCATE) cadence; 0 disables
}

// Policy is the long-running coordinator. Call Run from a goroutine; cancel
// the context to stop. Each operation runs on its own ticker.
type Policy struct {
	DB     *db.DB
	Cfg    Config
	Logger *slog.Logger
	Now    func() time.Time // overridable for tests
}

func (p *Policy) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Run starts the policy. Three independent tickers fire prune, vacuum, and
// checkpoint at their configured intervals. Returns when ctx is cancelled.
func (p *Policy) Run(ctx context.Context) {
	startupDelay := 5 * time.Second
	pruneEvery := 24 * time.Hour
	var wg sync.WaitGroup
	start := func(name string, every, delay time.Duration, fn func(context.Context) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.runLoop(ctx, name, every, delay, fn)
		}()
	}
	if p.Cfg.EventsDays > 0 {
		start("prune", pruneEvery, startupDelay, p.prune)
	}
	if p.Cfg.VacuumInterval > 0 {
		// Stagger vacuum away from daily prune so it does not collide immediately on SQLite locks.
		start("vacuum", p.Cfg.VacuumInterval, startupDelay+10*time.Second, p.vacuum)
	}
	if p.Cfg.WALCheckpointEvery > 0 {
		start("wal_checkpoint", p.Cfg.WALCheckpointEvery, startupDelay+2*time.Second, p.checkpoint)
	}
	<-ctx.Done()
	wg.Wait()
}

func errorRetryDelay(every time.Duration) time.Duration {
	const maxBackoff = 30 * time.Minute
	if every <= 0 || every < maxBackoff {
		return every
	}
	return maxBackoff
}

// runLoop fires fn every `every`, first after `initialDelay`. Scheduling is
// fixed-phase: each fire time is computed as the previous scheduled time plus
// `every` (using the real wall clock, since it drives a real time.Timer), NOT
// as "now + every" after fn returns. That distinction matters because fn's
// own duration would otherwise accumulate as drift on every cycle — a slow
// VACUUM or prune would permanently push every later fire back by its
// runtime. If fn overruns a whole `every` window, the next fire is scheduled
// immediately (no negative/zero timer) rather than trying to catch up on
// every missed tick.
func (p *Policy) runLoop(ctx context.Context, name string, every, initialDelay time.Duration, fn func(context.Context) error) {
	// Расписание считается от отметки о прошлом проходе, а не от старта
	// процесса: иначе «раз в неделю» означало бы «раз в неделю И на каждый
	// рестарт», и серия выкаток превращалась бы в серию тяжёлых проходов по
	// базе (см. firstDelay).
	startIn := firstDelay(p.loadLastRun(name), every, initialDelay, p.now())
	if p.Logger != nil {
		p.Logger.Info("retention: проход запланирован", "op", name, "через", startIn, "интервал", every)
	}
	timer := time.NewTimer(startIn)
	defer timer.Stop()
	next := time.Now().Add(startIn)
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if err := fn(ctx); err != nil {
			if errors.Is(err, errVacuumMoreWork) {
				p.Logger.Info("retention: operation needs follow-up run", "op", name, "err", err)
			} else {
				p.Logger.Warn("retention: operation failed", "op", name, "err", err)
			}
			// A failed run may already have consumed its entire retry interval.
			// Give the report writer the full backoff after maintenance releases it.
			next = time.Now().Add(errorRetryDelay(every))
		} else {
			// Отметка ставится только на удачном проходе: неудачный должен
			// повториться, а не считаться сделанным на неделю вперёд.
			p.saveLastRun(name, p.now())
			next = next.Add(every)
		}
		delay := time.Until(next)
		if delay < 0 {
			delay = 0
		}
		timer.Reset(delay)
	}
}

// updateRemindersKeepDismissed -- сколько живёт СКРЫТАЯ новость об обновлении.
// Через 90 дней строка уже ничего не решает: та версия давно не последняя, а
// новая версия завела бы свою строку (ключ включает версию).
const updateRemindersKeepDismissed = 90 * 24 * time.Hour

// compactOKDetailsKeep -- как долго старые ok-строки events хранят полный
// details_json. Свежее состояние всегда лежит в latest_events; из истории
// подробности читаются только для resolver_guard, bypass_leak и сбоев.
const compactOKDetailsKeep = 24 * time.Hour

const compactOKLastIDKey = "retention.compact_ok_last_id"

func (p *Policy) loadCompactOKCursor() int64 {
	if p.DB == nil {
		return 0
	}
	raw, err := p.DB.KV().Get(compactOKLastIDKey)
	if err != nil || strings.TrimSpace(raw) == "" {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func (p *Policy) saveCompactOKCursor(id int64) {
	if p.DB == nil || id <= 0 {
		return
	}
	if err := p.DB.KV().Set(compactOKLastIDKey, strconv.FormatInt(id, 10)); err != nil && p.Logger != nil {
		p.Logger.Warn("retention: сохранить курсор сжатия ok-строк не удалось", "err", err)
	}
}

func (p *Policy) prune(ctx context.Context) error {
	cutoff := p.now().Add(-time.Duration(p.Cfg.EventsDays) * 24 * time.Hour)
	deleted, err := p.DB.Events().PruneBeforeContext(ctx, cutoff)
	if err != nil {
		return err
	}
	compactCursor := p.loadCompactOKCursor()
	compactCutoff := p.now().Add(-compactOKDetailsKeep)
	compactedOK, nextCompactCursor, cerr := p.DB.Events().CompactOKDetailsBeforeContext(ctx, compactCutoff, compactCursor)
	if cerr != nil && p.Logger != nil {
		p.Logger.Warn("retention: compact ok details_json failed", "err", cerr)
	}
	if nextCompactCursor > compactCursor {
		p.saveCompactOKCursor(nextCompactCursor)
	}
	flapCutoff := cutoff.UTC().Format(time.DateOnly)
	flapsDeleted := int64(0)
	if res, err := p.DB.SQL().ExecContext(ctx, `DELETE FROM daily_soft_flaps WHERE date < ?`, flapCutoff); err != nil {
		p.Logger.Warn("retention: daily_soft_flaps prune failed", "err", err)
	} else {
		flapsDeleted, _ = res.RowsAffected()
	}
	// v0.47: серии пингчека awg-manager живут столько же, сколько события.
	if n, err := p.DB.PingRuns().PruneBefore(cutoff); err != nil {
		p.Logger.Warn("retention: awgm_ping_runs prune failed", "err", err)
	} else if n > 0 {
		p.Logger.Info("retention: awgm_ping_runs pruned", "deleted", n)
	}
	// v0.59: журнал сторожа зависаний живёт столько же, сколько события.
	if n, err := p.DB.UnstickEvents().PruneBefore(cutoff); err != nil {
		p.Logger.Warn("retention: awgm_unstick_events prune failed", "err", err)
	} else if n > 0 {
		p.Logger.Info("retention: awgm_unstick_events pruned", "deleted", n)
	}
	orphanCutoff := p.now().Add(-7 * 24 * time.Hour).UTC()
	orphanDeleted := int64(0)
	// BUG-02: сирота -- состояние удалённого роутера или проверки, которую
	// роутер больше не шлёт, ПОКА сам отчитывается (удалённый туннель).
	// Роутер, молчащий дольше недели, своих инцидентов не теряет: иначе по
	// возвращении -- повторная «первая» тревога, а «починилось» не приходит.
	// Оба EXISTS -- поиск по индексам events, а не сбор недели событий.
	if res, err := p.DB.SQL().ExecContext(ctx,
		`DELETE FROM incident_state
		  WHERE user_id NOT IN (SELECT id FROM users)
		     OR (EXISTS (SELECT 1 FROM events e
		                  WHERE e.user_id = incident_state.user_id AND e.ts >= ?)
		         AND NOT EXISTS (SELECT 1 FROM events e
		                  WHERE e.user_id = incident_state.user_id
		                    AND e.check_name = incident_state.check_name
		                    AND e.ts >= ?))`, orphanCutoff, orphanCutoff); err != nil {
		p.Logger.Warn("retention: incident_state orphan prune failed", "err", err)
	} else {
		orphanDeleted, _ = res.RowsAffected()
	}
	latestOrphansDeleted := int64(0)
	if res, err := p.DB.SQL().ExecContext(ctx,
		`DELETE FROM latest_events
		  WHERE user_id NOT IN (SELECT id FROM users)
		     OR (EXISTS (SELECT 1 FROM events e
		                  WHERE e.user_id = latest_events.user_id AND e.ts >= ?)
		         AND NOT EXISTS (SELECT 1 FROM events e
		                  WHERE e.user_id = latest_events.user_id
		                    AND e.check_name = latest_events.check_name
		                    AND e.ts >= ?))`, orphanCutoff, orphanCutoff); err != nil {
		p.Logger.Warn("retention: latest_events orphan prune failed", "err", err)
	} else {
		latestOrphansDeleted, _ = res.RowsAffected()
	}
	// Гранты на вход в веб-управление чистятся здесь же, а не своей
	// горутиной: проход суточный, и второго расписания ради одной таблицы
	// заводить незачем.
	//
	// Порог -- сутки ПОСЛЕ смерти ссылки, а не момент смерти: строка нужна,
	// чтобы было с чем сверить журнал обмена, когда разбираются, кто и
	// откуда входил.
	webLinkCutoff := p.now().Add(-24 * time.Hour).UTC()
	webLinksDeleted := int64(0)
	if n, err := p.DB.WebLinks().PruneBefore(webLinkCutoff); err != nil {
		p.Logger.Warn("retention: web_links prune failed", "err", err)
	} else {
		webLinksDeleted = n
	}
	// Новости об обновлениях: чистим только давно СКРЫТЫЕ. Новость, которую
	// никто не скрывал, живёт, пока не сменится версия, -- удалить её значило
	// бы забыть про невыполненное обновление и показать его потом заново как
	// свежее. Своей горутины здесь нет намеренно: строк столько же, сколько
	// роутеров, и обслуживание у них общее с остальной базой.
	remindersDeleted, remErr := p.DB.UpdateReminders().PruneDismissedBefore(p.now().Add(-updateRemindersKeepDismissed))
	if remErr != nil {
		p.Logger.Warn("retention: update reminders prune failed", "err", remErr)
		remindersDeleted = 0
	}
	journalCutoff := p.now().Add(-90 * 24 * time.Hour).UTC()
	journalDeleted := p.pruneTableInBatches(ctx, "operation_journal", `started_at < ?`, journalCutoff)
	rolloutCutoff := p.now().Add(-30 * 24 * time.Hour).UTC()
	rolloutDeleted := p.pruneTableInBatches(ctx, "rollout_jobs", `state IN ('complete','failed','cancelled') AND updated_at < ?`, rolloutCutoff)
	// Space reclamation runs in vacuum on its own connection. Prune will
	// otherwise hold the same single writer connection as report ingestion.
	p.Logger.Info("retention: pruned",
		"before", cutoff.UTC(),
		"events_deleted", deleted,
		"ok_details_compacted", compactedOK,
		"daily_flaps_deleted", flapsDeleted,
		"incident_orphans_deleted", orphanDeleted,
		"latest_events_orphans_deleted", latestOrphansDeleted,
		"web_links_deleted", webLinksDeleted,
		"update_reminders_deleted", remindersDeleted,
		"journal_deleted", journalDeleted,
		"rollout_deleted", rolloutDeleted)
	return nil
}

func (p *Policy) pruneTableInBatches(ctx context.Context, table, whereClause string, arg any) int64 {
	const batchSize = 256
	query := fmt.Sprintf(`DELETE FROM %s WHERE rowid IN (SELECT rowid FROM %s WHERE %s LIMIT %d)`, table, table, whereClause, batchSize)
	var total int64
	for {
		if ctx.Err() != nil {
			return total
		}
		res, err := p.DB.SQL().ExecContext(ctx, query, arg)
		if err != nil {
			p.Logger.Warn("retention: prune batch failed", "table", table, "err", err)
			return total
		}
		n, _ := res.RowsAffected()
		total += n
		if n < batchSize {
			return total
		}
		select {
		case <-ctx.Done():
			return total
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// vacuum reclaims free pages. In-place full VACUUM holds an exclusive lock on
// the whole database for its entire duration, which on a busy backend blocks
// /v1/report writes until busy_timeout and produces false OFFLINE alerts
// (BE-01). Instead we convert the DB to incremental auto-vacuum once (the only
// full VACUUM that ever runs — it rewrites the file to apply the mode change),
// then every later tick runs PRAGMA incremental_vacuum, which frees pages
// incrementally without locking the database for minutes.
func (p *Policy) vacuum(ctx context.Context) error {
	start := p.now()
	maint, err := sql.Open("sqlite", "file:"+p.DB.Path()+"?_pragma=busy_timeout(150)")
	if err != nil {
		return err
	}
	defer maint.Close()
	maint.SetMaxOpenConns(1)

	const incremental = 2 // SQLite auto_vacuum: 0=NONE, 1=FULL, 2=INCREMENTAL
	var mode int
	if err := maint.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&mode); err != nil {
		return fmt.Errorf("read auto_vacuum: %w", err)
	}
	if mode != incremental {
		if _, err := maint.ExecContext(ctx, "PRAGMA auto_vacuum=INCREMENTAL"); err != nil {
			return fmt.Errorf("set auto_vacuum incremental: %w", err)
		}
		// The mode change only takes effect once the file is rewritten.
		if _, err := maint.ExecContext(ctx, "VACUUM"); err != nil {
			p.Logger.Warn("retention: VACUUM (incremental conversion) failed", "duration_ms", p.now().Sub(start).Milliseconds(), "err", err)
			return err
		}
		p.Logger.Info("retention: converted DB to incremental auto-vacuum", "duration_ms", p.now().Sub(start).Milliseconds())
		return nil
	}
	// Keep the total page budget close to the previous 64×1000 while
	// releasing the write lock more frequently on slow storage.
	var afterFree int64
	for chunk := 0; chunk < 1000; chunk++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := runIncrementalVacuumChunk(ctx, maint, chunk); err != nil {
			if chunk > 0 && isSQLiteBusyErr(err) {
				p.Logger.Info("retention: incremental_vacuum paused under write lock", "chunks", chunk, "duration_ms", p.now().Sub(start).Milliseconds())
				return errVacuumMoreWork
			}
			p.Logger.Warn("retention: incremental_vacuum failed", "duration_ms", p.now().Sub(start).Milliseconds(), "err", err)
			return err
		}
		if err := maint.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&afterFree); err != nil {
			return fmt.Errorf("read freelist_count: %w", err)
		}
		if afterFree == 0 {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	p.Logger.Info("retention: incremental_vacuum done", "duration_ms", p.now().Sub(start).Milliseconds(), "freelist_left", afterFree)
	if afterFree > 0 {
		return errVacuumMoreWork
	}
	return nil
}

func runIncrementalVacuumChunk(ctx context.Context, maint *sql.DB, chunk int) error {
	attempts := 1
	if chunk > 0 {
		attempts = 3
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		chunkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, lastErr = maint.ExecContext(chunkCtx, "PRAGMA incremental_vacuum(64)")
		cancel()
		if lastErr == nil || !isSQLiteBusyErr(lastErr) || attempt == attempts-1 {
			return lastErr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return lastErr
}

func isSQLiteBusyErr(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "locked") || strings.Contains(low, "busy")
}

func (p *Policy) checkpoint(ctx context.Context) error {
	var busy, log, checkpointed sql.NullInt64
	row := p.DB.SQL().QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	if err := row.Scan(&busy, &log, &checkpointed); err != nil {
		return err
	}
	p.Logger.Info("retention: WAL checkpoint", "busy", busy.Int64, "log_pages", log.Int64, "checkpointed_pages", checkpointed.Int64)
	return nil
}
