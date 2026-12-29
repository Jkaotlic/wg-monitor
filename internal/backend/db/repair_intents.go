package db

import (
	"database/sql"
	"time"
)

// RepairIntentSource belongs to the report that opened a hard incident. It is
// queued with the FSM transition and is never inferred from old incidents.
type RepairIntentSource struct {
	ReportAt, ExpiresAt      time.Time
	AgentVersion, TunnelName string
}

type RepairIntent struct {
	RepairIntentSource
	UserID    int64
	CheckName string
	HardSince time.Time
}

type RepairIntentsRepo struct{ d *DB }

func (d *DB) RepairIntents() *RepairIntentsRepo { return &RepairIntentsRepo{d: d} }

func insertRepairIntent(tx *sql.Tx, userID int64, check string, hardSince time.Time, src RepairIntentSource) error {
	_, err := tx.Exec(`INSERT INTO repair_intents(user_id,check_name,hard_since,report_at,expires_at,agent_version,tunnel_name)
	 VALUES(?,?,?,?,?,?,?) ON CONFLICT(user_id,check_name) DO UPDATE SET hard_since=excluded.hard_since,
	 report_at=excluded.report_at,expires_at=excluded.expires_at,lease_until=NULL,
	 agent_version=excluded.agent_version,tunnel_name=excluded.tunnel_name
	 WHERE repair_intents.hard_since < excluded.hard_since`,
		userID, check, hardSince.UTC(), src.ReportAt.UTC(), src.ExpiresAt.UTC(), src.AgentVersion, src.TunnelName)
	return err
}

func (r *RepairIntentsRepo) Ready(now time.Time) ([]RepairIntent, error) {
	if _, err := r.d.db.Exec(`DELETE FROM repair_intents WHERE expires_at <= ?`, now.UTC()); err != nil {
		return nil, err
	}
	rows, err := r.d.db.Query(`SELECT i.user_id,i.check_name,i.hard_since,i.report_at,i.expires_at,i.agent_version,i.tunnel_name
	 FROM repair_intents i JOIN incident_state s ON s.user_id=i.user_id AND s.check_name=i.check_name
	 WHERE s.current_status='hard' AND s.hard_since=i.hard_since
	 AND (i.lease_until IS NULL OR i.lease_until <= ?) ORDER BY i.hard_since LIMIT 32`, now.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var intents []RepairIntent
	for rows.Next() {
		var i RepairIntent
		if err := rows.Scan(&i.UserID, &i.CheckName, &i.HardSince, &i.ReportAt, &i.ExpiresAt, &i.AgentVersion, &i.TunnelName); err != nil {
			return nil, err
		}
		intents = append(intents, i)
	}
	return intents, rows.Err()
}

func (r *RepairIntentsRepo) Claim(i RepairIntent, now, leaseUntil time.Time) (bool, error) {
	res, err := r.d.db.Exec(`UPDATE repair_intents SET lease_until=? WHERE user_id=? AND check_name=? AND hard_since=?
	 AND expires_at > ? AND (lease_until IS NULL OR lease_until <= ?)`, leaseUntil.UTC(), i.UserID, i.CheckName, i.HardSince.UTC(), now.UTC(), now.UTC())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (r *RepairIntentsRepo) Complete(i RepairIntent, leaseUntil time.Time) error {
	_, err := r.d.db.Exec(`DELETE FROM repair_intents WHERE user_id=? AND check_name=? AND hard_since=? AND lease_until=?`,
		i.UserID, i.CheckName, i.HardSince.UTC(), leaseUntil.UTC())
	return err
}

func (r *RepairIntentsRepo) Defer(i RepairIntent, leaseUntil, retryAt time.Time) error {
	_, err := r.d.db.Exec(`UPDATE repair_intents SET lease_until=? WHERE user_id=? AND check_name=? AND hard_since=? AND lease_until=?`,
		retryAt.UTC(), i.UserID, i.CheckName, i.HardSince.UTC(), leaseUntil.UTC())
	return err
}

func (r *RepairIntentsRepo) Pending(userID int64, check string, hardSince, now time.Time) (bool, error) {
	var exists bool
	err := r.d.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM repair_intents WHERE user_id=? AND check_name=? AND hard_since=? AND expires_at > ?)`,
		userID, check, hardSince.UTC(), now.UTC()).Scan(&exists)
	return exists, err
}

func (r *RepairIntentsRepo) Delete(userID int64, checkName string) error {
	_, err := r.d.db.Exec(`DELETE FROM repair_intents WHERE user_id=? AND check_name=?`, userID, checkName)
	return err
}

// Ensure queues a repair intent for an existing hard incident (e.g. escalated
// from awgm_unstick gave_up) if no newer intent already exists for that incident.
func (r *RepairIntentsRepo) Ensure(userID int64, check string, hardSince time.Time, src RepairIntentSource) error {
	tx, err := r.d.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := insertRepairIntent(tx, userID, check, hardSince, src); err != nil {
		return err
	}
	return tx.Commit()
}
