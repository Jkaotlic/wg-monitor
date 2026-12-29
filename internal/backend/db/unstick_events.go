package db

import (
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// InsertUnstickEventSQL -- запись события сторожа зависаний. Повтор того же
// события (журнал пришёл ещё раз) ничего не пишет: RowsAffected 0.
// Экспортирован, чтобы приём отчёта писал в своей транзакции.
const InsertUnstickEventSQL = `
INSERT INTO awgm_unstick_events(user_id, event_id, tunnel_id, tunnel_name, from_status, steps, result, to_status, error, at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(user_id, event_id) DO NOTHING`

// UnstickEventArgs -- аргументы InsertUnstickEventSQL в его порядке.
func UnstickEventArgs(userID int64, e wire.UnstickEvent) []any {
	return []any{userID, wire.ClipText(e.ID), wire.ClipText(e.TunnelID), wire.ClipText(e.TunnelName), wire.ClipText(e.From),
		strings.Join(e.Steps, ","), wire.ClipText(e.Result), wire.ClipText(e.To), wire.ClipText(e.Error), factTS(e.At)}
}

type UnstickEventsRepo struct{ d *DB }

func (d *DB) UnstickEvents() *UnstickEventsRepo { return &UnstickEventsRepo{d: d} }

// PruneBefore удаляет события старше cutoff.
func (r *UnstickEventsRepo) PruneBefore(cutoff time.Time) (int64, error) {
	res, err := r.d.db.Exec(`DELETE FROM awgm_unstick_events WHERE at < ?`, factTS(cutoff))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Count -- число событий роутера (тесты, диагностика).
func (r *UnstickEventsRepo) Count(userID int64) (int, error) {
	var n int
	err := r.d.db.QueryRow(`SELECT COUNT(*) FROM awgm_unstick_events WHERE user_id = ?`, userID).Scan(&n)
	return n, err
}

// UnstickTunnelStat -- агрегат срабатываний сторожа зависаний по одному туннелю.
type UnstickTunnelStat struct {
	Nickname   string `json:"nickname,omitempty"`
	TunnelID   string `json:"tunnel_id"`
	TunnelName string `json:"tunnel_name,omitempty"`
	Total      int    `json:"total"`
	Restarted  int    `json:"restarted"`
	GaveUp     int    `json:"gave_up"`
	LastAt     string `json:"last_at,omitempty"`
	LastError  string `json:"last_error,omitempty"`
}

// UnstickErrorStat -- частая причина сбоя перезапуска.
type UnstickErrorStat struct {
	Error string `json:"error"`
	Count int    `json:"count"`
}

// UnstickEventRow -- одно событие сторожа зависаний для ленты разбора.
type UnstickEventRow struct {
	EventID    string `json:"event_id"`
	TunnelID   string `json:"tunnel_id"`
	TunnelName string `json:"tunnel_name,omitempty"`
	FromStatus string `json:"from_status"`
	ToStatus   string `json:"to_status,omitempty"`
	Steps      string `json:"steps,omitempty"`
	Result     string `json:"result"`
	Error      string `json:"error,omitempty"`
	At         string `json:"at"`
}

// UnstickSummary -- сводка срабатываний awgm_unstick_events за окно времени.
type UnstickSummary struct {
	Total      int                 `json:"total"`
	Restarted  int                 `json:"restarted"`
	GaveUp     int                 `json:"gave_up"`
	TopTunnels []UnstickTunnelStat `json:"top_tunnels,omitempty"`
	TopErrors  []UnstickErrorStat  `json:"top_errors,omitempty"`
	Recent     []UnstickEventRow   `json:"recent,omitempty"`
}

// SummarySince aggregates awgm_unstick_events with at >= since.
// When userID > 0 it scopes to one router and includes up to recentLimit
// newest events. When userID == 0 it aggregates across the fleet with router
// nicknames attached to top tunnels.
func (r *UnstickEventsRepo) SummarySince(userID int64, since time.Time, recentLimit int) (UnstickSummary, error) {
	cutoff := factTS(since)
	var out UnstickSummary

	if userID > 0 {
		err := r.d.Reader().QueryRow(
			`SELECT COUNT(*),
			        COALESCE(SUM(CASE WHEN result IN ('fixed', 'recovered', 'restarted') THEN 1 ELSE 0 END), 0),
			        COALESCE(SUM(CASE WHEN result = 'gave_up' THEN 1 ELSE 0 END), 0)
			   FROM awgm_unstick_events
			  WHERE user_id = ? AND at >= ?`,
			userID, cutoff,
		).Scan(&out.Total, &out.Restarted, &out.GaveUp)
		if err != nil {
			return out, err
		}
		if out.Total == 0 {
			return out, nil
		}
		rows, err := r.d.Reader().Query(
			`SELECT tunnel_id, MAX(tunnel_name), COUNT(*),
			        COALESCE(SUM(CASE WHEN result IN ('fixed', 'recovered', 'restarted') THEN 1 ELSE 0 END), 0),
			        COALESCE(SUM(CASE WHEN result = 'gave_up' THEN 1 ELSE 0 END), 0),
			        MAX(at),
			        COALESCE((SELECT e2.error FROM awgm_unstick_events e2
			                   WHERE e2.user_id = e.user_id AND e2.tunnel_id = e.tunnel_id
			                     AND e2.at >= ? AND e2.error <> ''
			                   ORDER BY e2.at DESC LIMIT 1), '')
			   FROM awgm_unstick_events e
			  WHERE e.user_id = ? AND e.at >= ?
			  GROUP BY e.tunnel_id
			  ORDER BY COUNT(*) DESC, MAX(e.at) DESC
			  LIMIT 10`,
			cutoff, userID, cutoff,
		)
		if err != nil {
			return out, err
		}
		defer rows.Close()
		for rows.Next() {
			var s UnstickTunnelStat
			if err := rows.Scan(&s.TunnelID, &s.TunnelName, &s.Total, &s.Restarted, &s.GaveUp, &s.LastAt, &s.LastError); err != nil {
				return out, err
			}
			out.TopTunnels = append(out.TopTunnels, s)
		}
		if err := rows.Err(); err != nil {
			return out, err
		}
		errRows, err := r.d.Reader().Query(
			`SELECT error, COUNT(*)
			   FROM awgm_unstick_events
			  WHERE user_id = ? AND at >= ? AND error <> ''
			  GROUP BY error
			  ORDER BY COUNT(*) DESC, error ASC
			  LIMIT 5`,
			userID, cutoff,
		)
		if err != nil {
			return out, err
		}
		defer errRows.Close()
		for errRows.Next() {
			var es UnstickErrorStat
			if err := errRows.Scan(&es.Error, &es.Count); err != nil {
				return out, err
			}
			out.TopErrors = append(out.TopErrors, es)
		}
		if err := errRows.Err(); err != nil {
			return out, err
		}
		if recentLimit > 0 {
			recRows, err := r.d.Reader().Query(
				`SELECT event_id, tunnel_id, tunnel_name, from_status, to_status, steps, result, error, at
				   FROM awgm_unstick_events
				  WHERE user_id = ? AND at >= ?
				  ORDER BY at DESC
				  LIMIT ?`,
				userID, cutoff, recentLimit,
			)
			if err != nil {
				return out, err
			}
			defer recRows.Close()
			for recRows.Next() {
				var ev UnstickEventRow
				if err := recRows.Scan(&ev.EventID, &ev.TunnelID, &ev.TunnelName, &ev.FromStatus, &ev.ToStatus, &ev.Steps, &ev.Result, &ev.Error, &ev.At); err != nil {
					return out, err
				}
				out.Recent = append(out.Recent, ev)
			}
			if err := recRows.Err(); err != nil {
				return out, err
			}
		}
		return out, nil
	}

	// Fleet-wide aggregation (userID == 0).
	err := r.d.Reader().QueryRow(
		`SELECT COUNT(*),
		        COALESCE(SUM(CASE WHEN result IN ('fixed', 'recovered', 'restarted') THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(CASE WHEN result = 'gave_up' THEN 1 ELSE 0 END), 0)
		   FROM awgm_unstick_events
		  WHERE at >= ?`,
		cutoff,
	).Scan(&out.Total, &out.Restarted, &out.GaveUp)
	if err != nil {
		return out, err
	}
	if out.Total == 0 {
		return out, nil
	}
	rows, err := r.d.Reader().Query(
		`SELECT u.nickname, e.tunnel_id, MAX(e.tunnel_name), COUNT(*),
		        COALESCE(SUM(CASE WHEN e.result IN ('fixed', 'recovered', 'restarted') THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(CASE WHEN e.result = 'gave_up' THEN 1 ELSE 0 END), 0),
		        MAX(e.at),
		        COALESCE((SELECT e2.error FROM awgm_unstick_events e2
		                   WHERE e2.user_id = e.user_id AND e2.tunnel_id = e.tunnel_id
		                     AND e2.at >= ? AND e2.error <> ''
		                   ORDER BY e2.at DESC LIMIT 1), '')
		   FROM awgm_unstick_events e
		   JOIN users u ON u.id = e.user_id
		  WHERE e.at >= ?
		  GROUP BY e.user_id, e.tunnel_id
		  ORDER BY COUNT(*) DESC, MAX(e.at) DESC
		  LIMIT 10`,
		cutoff, cutoff,
	)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var s UnstickTunnelStat
		if err := rows.Scan(&s.Nickname, &s.TunnelID, &s.TunnelName, &s.Total, &s.Restarted, &s.GaveUp, &s.LastAt, &s.LastError); err != nil {
			return out, err
		}
		out.TopTunnels = append(out.TopTunnels, s)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	errRows, err := r.d.Reader().Query(
		`SELECT error, COUNT(*)
		   FROM awgm_unstick_events
		  WHERE at >= ? AND error <> ''
		  GROUP BY error
		  ORDER BY COUNT(*) DESC, error ASC
		  LIMIT 5`,
		cutoff,
	)
	if err != nil {
		return out, err
	}
	defer errRows.Close()
	for errRows.Next() {
		var es UnstickErrorStat
		if err := errRows.Scan(&es.Error, &es.Count); err != nil {
			return out, err
		}
		out.TopErrors = append(out.TopErrors, es)
	}
	return out, errRows.Err()
}
