package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

type EventsRepo struct{ d *DB }

func (d *DB) Events() *EventsRepo { return &EventsRepo{d: d} }

func (e *EventsRepo) Insert(userID int64, checkName, status, detailsJSON string, ts time.Time) error {
	_, err := e.d.db.Exec(
		`INSERT INTO events(user_id, check_name, status, details_json, ts) VALUES (?, ?, ?, ?, ?)`,
		userID, checkName, status, detailsJSON, ts.UTC(),
	)
	return err
}

// LatestPerUser returns the timestamp of the most recent event across all checks for one user.
// Returns zero time and nil error if the user has no events yet.
func (e *EventsRepo) LatestPerUser(userID int64) (time.Time, error) {
	var tsStr sql.NullString
	err := e.d.Reader().QueryRow(`SELECT MAX(ts) FROM latest_events WHERE user_id = ?`, userID).Scan(&tsStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, nil
		}
		return time.Time{}, err
	}
	if !tsStr.Valid {
		return time.Time{}, nil
	}
	return parseEventTS(tsStr.String)
}

// LatestReportContact also works when retention has pruned the original
// events, or a hook reported contact without any check rows.
func (e *EventsRepo) LatestReportContact(ctx context.Context, userID int64) (time.Time, error) {
	var lastSeen sql.NullTime
	var event sql.NullString
	err := e.d.Reader().QueryRowContext(ctx, `SELECT last_seen_at,
		(SELECT MAX(ts) FROM latest_events WHERE user_id = users.id)
		FROM users WHERE id = ?`, userID).Scan(&lastSeen, &event)
	if err != nil {
		return time.Time{}, err
	}
	if event.Valid {
		t, err := parseEventTS(event.String)
		if err != nil {
			return time.Time{}, err
		}
		if t.After(lastSeen.Time) {
			return t, nil
		}
	}
	return lastSeen.Time, nil
}

// LatestPerUserAll returns one (user_id → MAX(ts)) entry per user that has at
// least one event. Uses latest_events(user_id, ts DESC) index seek per user.
// Users with no events at all are absent from the map.
const latestPerUserAllQuery = `SELECT u.id, (SELECT MAX(le.ts) FROM latest_events le WHERE le.user_id = u.id) FROM users u`

func (e *EventsRepo) LatestPerUserAll() (map[int64]time.Time, error) {
	rows, err := e.d.Reader().Query(latestPerUserAllQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]time.Time)
	for rows.Next() {
		var uid int64
		var tsStr sql.NullString
		if err := rows.Scan(&uid, &tsStr); err != nil {
			return nil, err
		}
		if !tsStr.Valid {
			continue
		}
		t, err := parseEventTS(tsStr.String)
		if err != nil {
			return nil, fmt.Errorf("latest event for user %d: %w", uid, err)
		}
		out[uid] = t
	}
	return out, rows.Err()
}

// LatestEvent returns the most recent event for (userID, checkName).
// Returns (zero, false, nil) when there are no events. Used by realert to
// pull last-known Details for the rich STILL-DOWN format and by control-panel
// init to derive the user's tunnel list from recent reports.
func (e *EventsRepo) LatestEvent(userID int64, checkName string) (EventRow, bool, error) {
	var r EventRow
	var tsStr string
	err := e.d.Reader().QueryRow(
		`SELECT event_id, user_id, check_name, status, details_json, ts
		   FROM latest_events
		  WHERE user_id = ? AND check_name = ?`,
		userID, checkName,
	).Scan(&r.ID, &r.UserID, &r.CheckName, &r.Status, &r.DetailsJSON, &tsStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return EventRow{}, false, nil
		}
		return EventRow{}, false, err
	}
	t, err := parseEventTS(tsStr)
	if err != nil {
		return EventRow{}, false, err
	}
	r.TS = t
	return r, true, nil
}

// RecentEvents -- до n последних строк (userID, checkName), свежие вперёд.
// Точечная выборка по уникальному индексу (user_id, check_name, ts): таблица
// горячая, поэтому всегда с малым LIMIT.
func (e *EventsRepo) RecentEvents(userID int64, checkName string, n int) ([]EventRow, error) {
	rows, err := e.d.Reader().Query(
		`SELECT id, user_id, check_name, status, details_json, ts
		   FROM events
		  WHERE user_id = ? AND check_name = ?
		  ORDER BY ts DESC LIMIT ?`,
		userID, checkName, n,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EventRow
	for rows.Next() {
		var r EventRow
		var tsStr string
		if err := rows.Scan(&r.ID, &r.UserID, &r.CheckName, &r.Status, &r.DetailsJSON, &tsStr); err != nil {
			return nil, err
		}
		t, err := parseEventTS(tsStr)
		if err != nil {
			return nil, err
		}
		r.TS = t
		out = append(out, r)
	}
	return out, rows.Err()
}

// LatestEventTSWithStatus -- время самой свежей строки (userID, checkName)
// с заданным статусом не раньше since. Точечная выборка по уникальному
// индексу (user_id, check_name, ts) в обратном порядке: обычно первая же
// строка подходит. ok=false -- такой строки в окне нет.
func (e *EventsRepo) LatestEventTSWithStatus(userID int64, checkName, status string, since time.Time) (time.Time, bool, error) {
	var tsStr string
	err := e.d.Reader().QueryRow(
		`SELECT ts FROM events
		  WHERE user_id = ? AND check_name = ? AND ts >= ? AND status = ?
		  ORDER BY ts DESC LIMIT 1`,
		userID, checkName, since.UTC(), status,
	).Scan(&tsStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, err
	}
	t, err := parseEventTS(tsStr)
	if err != nil {
		return time.Time{}, false, err
	}
	return t, true, nil
}

// LatestEventsByPrefix returns the most recent event for each distinct
// check_name starting with `prefix`, for a single user. Used by the
// alerts formatter to render "neighbouring tunnels" context next to a
// failing tunnel — we want the latest known status of each sibling
// without doing a full per-name query in Go.
//
// Equivalent to LatestEventsByPrefixSince with since=0.
func (e *EventsRepo) LatestEventsByPrefix(userID int64, prefix string) ([]EventRow, error) {
	return e.LatestEventsByPrefixSince(userID, prefix, time.Time{})
}

// LatestEventsByPrefixSince is LatestEventsByPrefix with an additional
// freshness filter: only returns rows whose latest ts is at-or-after `since`.
// A zero time disables the filter (matches LatestEventsByPrefix exactly).
//
// The filter exists so panels like Tunnels Panel don't render long-dead
// tunnels: when an entity is removed from awg-manager, the agent stops
// emitting events for it, but the historical row remains as "the latest"
// forever. Callers pass `now - threshold` to elide stale entities.
func (e *EventsRepo) LatestEventsByPrefixSince(userID int64, prefix string, since time.Time) ([]EventRow, error) {
	// Escape SQL LIKE wildcards (_ and %) inside the user-supplied prefix so
	// callers passing "tunnel_" don't accidentally match "tunnels" (where _
	// is a single-char wildcard). The literal backslash before _/% is
	// declared via ESCAPE clause.
	escaped := strings.ReplaceAll(prefix, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `%`, `\%`)
	escaped = strings.ReplaceAll(escaped, `_`, `\_`)

	// Прыжок по индексу вместо просмотра окна.
	//
	// Прежний запрос отбирал строки роутера за период и на каждой считал
	// коррелированный MAX(ts) -- то есть проходил всё, что роутер прислал.
	// На живой базе это 180 тысяч строк на роутер: 1 секунда на запрос и 12
	// на список из одиннадцати. Экран флота открывался эти самые 12 секунд.
	//
	// Здесь сначала собираются ИМЕНА проверок (рекурсивный CTE идёт по
	// уникальному индексу (user_id, check_name, ts), беря следующее имя за
	// один поиск), и только потом по одной свежей строке на имя. Работы
	// становится столько, сколько у роутера проверок, а не сколько он
	// прислал событий: 2.6 мс вместо секунды, проверено на живой базе
	// 20.08.2026.
	q := `SELECT event_id, user_id, check_name, status, details_json, ts
	        FROM latest_events
	       WHERE user_id = ?
	         AND check_name LIKE ? ESCAPE '\'`
	args := []any{userID, escaped + "%"}
	if !since.IsZero() {
		q += ` AND ts >= ?`
		args = append(args, since.UTC())
	}
	rows, err := e.d.Reader().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EventRow
	for rows.Next() {
		var r EventRow
		var tsStr string
		if err := rows.Scan(&r.ID, &r.UserID, &r.CheckName, &r.Status, &r.DetailsJSON, &tsStr); err != nil {
			return nil, err
		}
		t, err := parseEventTS(tsStr)
		if err != nil {
			return nil, err
		}
		r.TS = t
		out = append(out, r)
	}
	return out, rows.Err()
}

func (e *EventsRepo) PruneBefore(cutoff time.Time) (int64, error) {
	return e.PruneBeforeContext(context.Background(), cutoff)
}

// PruneBeforeContext releases the single database connection after each
// batch so new reports and heartbeat scans can run during daily retention.
func (e *EventsRepo) PruneBeforeContext(ctx context.Context, cutoff time.Time) (int64, error) {
	const batchSize = 256
	var deleted int64
	for {
		res, err := e.d.db.ExecContext(ctx, `DELETE FROM events WHERE id IN (
			SELECT id FROM events WHERE ts < ? ORDER BY ts, id LIMIT ?
		)`, cutoff.UTC(), batchSize)
		if err != nil {
			return deleted, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return deleted, err
		}
		deleted += n
		if n < batchSize {
			return deleted, nil
		}
		select {
		case <-ctx.Done():
			return deleted, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// CompactOKDetailsBeforeContext replaces verbose details_json with '{}' for
// old "ok" rows strictly before cutoff, walking events by primary key id from
// afterID. Rows for checks whose historical details_json is still queried
// (resolver_guard, bypass_leak) and all non-"ok" rows are left untouched.
// latest_events is unaffected because it is maintained only by an AFTER INSERT
// trigger. Scanning stops at the first row with ts >= cutoff and returns the
// last scanned id strictly before it as nextAfterID.
func (e *EventsRepo) CompactOKDetailsBeforeContext(ctx context.Context, cutoff time.Time, afterID int64) (compacted int64, nextAfterID int64, err error) {
	const batchSize = 512
	cursor := afterID
	cutoffUTC := cutoff.UTC()

	type rowMeta struct {
		id        int64
		tsStr     string
		status    string
		checkName string
		details   string
	}

	for {
		if ctx.Err() != nil {
			return compacted, cursor, ctx.Err()
		}
		rows, qerr := e.d.Reader().QueryContext(ctx,
			`SELECT id, ts, status, check_name, COALESCE(details_json, '')
			   FROM events
			  WHERE id > ?
			  ORDER BY id
			  LIMIT ?`,
			cursor, batchSize,
		)
		if qerr != nil {
			return compacted, cursor, qerr
		}
		batch := make([]rowMeta, 0, batchSize)
		for rows.Next() {
			var r rowMeta
			if serr := rows.Scan(&r.id, &r.tsStr, &r.status, &r.checkName, &r.details); serr != nil {
				_ = rows.Close()
				return compacted, cursor, serr
			}
			batch = append(batch, r)
		}
		if rerr := rows.Err(); rerr != nil {
			_ = rows.Close()
			return compacted, cursor, rerr
		}
		_ = rows.Close()
		if len(batch) == 0 {
			return compacted, cursor, nil
		}

		var ids []any
		hitFresh := false
		for _, r := range batch {
			ts, perr := parseEventTS(r.tsStr)
			if perr != nil {
				// Leave unparseable rows untouched and advance past them so
				// a bad timestamp does not stall compaction forever.
				cursor = r.id
				continue
			}
			if !ts.Before(cutoffUTC) {
				hitFresh = true
				break
			}
			cursor = r.id
			if r.status != "ok" {
				continue
			}
			if r.checkName == "resolver_guard" || r.checkName == "bypass_leak" {
				continue
			}
			if r.details == "" || r.details == "{}" {
				continue
			}
			ids = append(ids, r.id)
		}

		if len(ids) > 0 {
			placeholders := strings.Repeat("?,", len(ids))
			placeholders = placeholders[:len(placeholders)-1]
			// #nosec G202 -- placeholders are generated "?" tokens only
			res, uerr := e.d.db.ExecContext(ctx,
				`UPDATE events SET details_json = '{}' WHERE id IN (`+placeholders+`)`,
				ids...,
			)
			if uerr != nil {
				return compacted, afterID, uerr
			}
			if n, _ := res.RowsAffected(); n > 0 {
				compacted += n
			}
			afterID = cursor
		}

		if hitFresh || len(batch) < batchSize {
			return compacted, cursor, nil
		}
		select {
		case <-ctx.Done():
			return compacted, cursor, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// EventRow holds a single event from the events table.
type EventRow struct {
	ID          int64
	UserID      int64
	CheckName   string
	Status      string
	DetailsJSON string
	TS          time.Time
}

// ListSince returns all events for (userID, checkName) with ts >= since, ordered by ts ASC.
func (e *EventsRepo) ListSince(userID int64, checkName string, since time.Time) ([]EventRow, error) {
	rows, err := e.d.Reader().Query(
		`SELECT id, user_id, check_name, status, details_json, ts
		   FROM events
		  WHERE user_id = ? AND check_name = ? AND ts >= ?
		  ORDER BY ts ASC`,
		userID, checkName, since.UTC(),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EventRow
	for rows.Next() {
		var r EventRow
		var tsStr string
		if err := rows.Scan(&r.ID, &r.UserID, &r.CheckName, &r.Status, &r.DetailsJSON, &tsStr); err != nil {
			return nil, err
		}
		// Parse timestamp stored by SQLite (UTC RFC3339 or Go time string).
		t, err := parseEventTS(tsStr)
		if err != nil {
			return nil, err
		}
		r.TS = t
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListAllSince returns every event for userID with ts >= since, newest first,
// capped at limit rows. Separate from ListSince on purpose: that one answers
// "history of THIS check" (one incident's story), this one answers "what
// happened on this router" (a timeline across all checks), and the two differ
// in both the WHERE clause and the sort direction a reader expects.
func (e *EventsRepo) ListAllSince(userID int64, since time.Time, limit int) ([]EventRow, error) {
	return e.ListAllSinceExcept(userID, since, limit, "")
}

// ListAllSinceExcept -- ListAllSince без строк проверки except (пусто -- без
// исключений). Исключение -- в самой выборке, до LIMIT: отброшенные после
// обрезки строки съедали бы предел.
func (e *EventsRepo) ListAllSinceExcept(userID int64, since time.Time, limit int, except string) ([]EventRow, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := e.d.Reader().Query(
		`SELECT id, user_id, check_name, status,
		        CASE WHEN check_name = 'resolver_guard' THEN details_json ELSE '{}' END,
		        ts
		   FROM events
		  WHERE user_id = ? AND ts >= ? AND check_name <> ?
		  ORDER BY ts DESC
		  LIMIT ?`,
		userID, since.UTC(), except, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EventRow
	for rows.Next() {
		var r EventRow
		var tsStr string
		if err := rows.Scan(&r.ID, &r.UserID, &r.CheckName, &r.Status, &r.DetailsJSON, &tsStr); err != nil {
			return nil, err
		}
		t, err := parseEventTS(tsStr)
		if err != nil {
			return nil, err
		}
		r.TS = t
		out = append(out, r)
	}
	return out, rows.Err()
}

// parseEventTS handles both "2006-01-02T15:04:05Z07:00" (RFC3339) and
// "2006-01-02 15:04:05.999999999 -0700 MST" (Go time.String) formats.
func parseEventTS(s string) (time.Time, error) {
	// Strip Go's monotonic clock suffix if present.
	if i := strings.Index(s, " m="); i > 0 {
		s = s[:i]
	}
	// Try RFC3339 / RFC3339Nano first (standard SQLite DATETIME stored via time.UTC()).
	formats := []string{
		time.RFC3339Nano,
		time.RFC3339,
		time.DateTime,
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05 -0700 MST",
		"2006-01-02T15:04:05.999999999Z07:00",
	}
	for _, f := range formats {
		if t, err := time.Parse(f, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("parseEventTS: unrecognised format %q", s)
}
