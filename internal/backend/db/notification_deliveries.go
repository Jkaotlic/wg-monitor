package db

import (
	"context"
	"time"
)

type NotificationDelivery struct {
	Key        string
	RouterID   int64
	ChatID     int64
	Payload    []byte
	Status     string
	Generation int64
	Revision   int64
	Attempts   int
	NextAt     time.Time
	ExpiresAt  time.Time
}

func (d *DB) PutNotifications(deliveries []NotificationDelivery) error {
	if len(deliveries) == 0 {
		return nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, item := range deliveries {
		_, err := tx.Exec(`INSERT INTO notification_deliveries(event_key,router_id,chat_id,payload,status,generation,next_at,expires_at)
			VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(event_key,chat_id) DO UPDATE SET
			payload=excluded.payload,status=excluded.status,generation=excluded.generation,revision=revision+1,attempts=0,
			next_at=excluded.next_at,expires_at=excluded.expires_at WHERE excluded.generation>=notification_deliveries.generation`,
			item.Key, item.RouterID, item.ChatID, item.Payload, item.Status, item.Generation, item.NextAt.Unix(), item.ExpiresAt.Unix())
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d *DB) NextRepairNotificationGeneration() (int64, error) {
	var generation int64
	err := d.db.QueryRow(`INSERT INTO tg_state (key,value) VALUES ('repair_notification_generation','1')
		ON CONFLICT(key) DO UPDATE SET value=CAST(value AS INTEGER)+1 RETURNING value`).Scan(&generation)
	return generation, err
}

func (d *DB) NotificationGenerationMatches(key string, chatID, generation int64) (bool, error) {
	var current bool
	err := d.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM notification_deliveries WHERE event_key=? AND chat_id=? AND generation=?)`,
		key, chatID, generation).Scan(&current)
	return current, err
}

func (d *DB) DueNotifications(ctx context.Context, now time.Time) ([]NotificationDelivery, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT event_key,router_id,chat_id,payload,status,generation,revision,attempts,next_at,expires_at
		FROM notification_deliveries WHERE status IN ('pending','editing','sending') AND next_at<=? AND expires_at>?
		ORDER BY next_at,event_key,chat_id LIMIT 64`, now.Unix(), now.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []NotificationDelivery
	for rows.Next() {
		var item NotificationDelivery
		var next, expires int64
		if err := rows.Scan(&item.Key, &item.RouterID, &item.ChatID, &item.Payload, &item.Status, &item.Generation, &item.Revision, &item.Attempts, &next, &expires); err != nil {
			return nil, err
		}
		item.NextAt, item.ExpiresAt = time.Unix(next, 0), time.Unix(expires, 0)
		items = append(items, item)
	}
	return items, rows.Err()
}

// SetNotification updates only the revision and state that were read. A new
// progress or final event can replace a pending event while Telegram is busy.
func (d *DB) SetNotification(item NotificationDelivery, status string, next time.Time, attempt bool) (bool, error) {
	res, err := d.db.Exec(`UPDATE notification_deliveries SET status=?,next_at=?,attempts=attempts+?
		WHERE event_key=? AND chat_id=? AND revision=? AND status=?`,
		status, next.Unix(), attempt, item.Key, item.ChatID, item.Revision, item.Status)
	if err != nil {
		return false, err
	}
	count, err := res.RowsAffected()
	return count == 1, err
}

func (d *DB) DeleteExpiredNotifications(ctx context.Context, now time.Time) error {
	_, err := d.db.ExecContext(ctx, `DELETE FROM notification_deliveries WHERE expires_at<=?`, now.Unix())
	return err
}
