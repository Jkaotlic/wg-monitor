package db

import (
	"database/sql"
	"errors"
	"time"
)

var ErrRolloutChanged = errors.New("rollout assignment changed")

func migrateRolloutDelivery(d *sql.DB) error {
	if err := addColumnIfMissing(d, "users", "pending_rollout_id",
		`ALTER TABLE users ADD COLUMN pending_rollout_id TEXT`); err != nil {
		return err
	}
	if err := addColumnIfMissing(d, "rollout_jobs", "backend_version",
		`ALTER TABLE rollout_jobs ADD COLUMN backend_version TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if err := addColumnIfMissing(d, "rollout_jobs", "pause_router",
		`ALTER TABLE rollout_jobs ADD COLUMN pause_router TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if err := addColumnIfMissing(d, "rollout_jobs", "pause_check",
		`ALTER TABLE rollout_jobs ADD COLUMN pause_check TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	for _, column := range []struct{ name, sql string }{
		{"dispatched_at", `ALTER TABLE rollout_targets ADD COLUMN dispatched_at TIMESTAMP`},
		{"revoked_at", `ALTER TABLE rollout_targets ADD COLUMN revoked_at TIMESTAMP`},
		{"deferred", `ALTER TABLE rollout_targets ADD COLUMN deferred INTEGER NOT NULL DEFAULT 0`},
		{"healthy_reports", `ALTER TABLE rollout_targets ADD COLUMN healthy_reports INTEGER NOT NULL DEFAULT 0`},
		{"last_healthy_at", `ALTER TABLE rollout_targets ADD COLUMN last_healthy_at TIMESTAMP`},
		{"install_reported_at", `ALTER TABLE rollout_targets ADD COLUMN install_reported_at TIMESTAMP`},
	} {
		if err := addColumnIfMissing(d, "rollout_targets", column.name, column.sql); err != nil {
			return err
		}
	}
	return nil
}

type RolloutJob struct {
	ID                   string     `json:"id"`
	TargetVersion        string     `json:"target_version"`
	State                string     `json:"state"`
	CreatedBy            int64      `json:"created_by,omitempty"`
	CreatedAt            time.Time  `json:"created_at"`
	UpdatedAt            time.Time  `json:"updated_at"`
	ObservationStartedAt *time.Time `json:"observation_started_at,omitempty"`
	PauseReason          string     `json:"pause_reason,omitempty"`
	PauseRouter          string     `json:"pause_router,omitempty"`
	PauseCheck           string     `json:"pause_check,omitempty"`
	BackendVersion       string     `json:"-"`
}

type RolloutTarget struct {
	JobID             string     `json:"-"`
	RouterID          int64      `json:"router_id"`
	Ordinal           int        `json:"ordinal"`
	Role              string     `json:"role"`
	Status            string     `json:"status"`
	CommandID         string     `json:"-"`
	QueuedAt          *time.Time `json:"queued_at,omitempty"`
	ObservedAt        *time.Time `json:"observed_at,omitempty"`
	DispatchedAt      *time.Time `json:"dispatched_at,omitempty"`
	RevokedAt         *time.Time `json:"revoked_at,omitempty"`
	Deferred          bool       `json:"deferred,omitempty"`
	HealthyReports    int        `json:"healthy_reports,omitempty"`
	InstallReportedAt *time.Time `json:"install_reported_at,omitempty"`
	Pending           bool       `json:"pending,omitempty"`
}

type RolloutsRepo struct{ d *DB }

func (d *DB) Rollouts() *RolloutsRepo { return &RolloutsRepo{d: d} }

func (r *RolloutsRepo) Create(job RolloutJob, routerIDs []int64, replacePausedID string) error {
	return r.CreateWithCanaries(job, routerIDs, 1, replacePausedID)
}

func (r *RolloutsRepo) CreateWithCanaries(job RolloutJob, routerIDs []int64, canaries int, replacePausedID string) error {
	tx, err := r.d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if replacePausedID != "" {
		// Retire only the paused job the caller checked. A failed insert rolls
		// back retirement too, including the cancellation of its assignments.
		res, err := tx.Exec(`UPDATE rollout_jobs SET state='cancelled',updated_at=? WHERE id=? AND state='paused'`,
			job.UpdatedAt.UTC(), replacePausedID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("paused rollout changed")
		}
		if err := revokeRolloutAssignments(tx, replacePausedID, job.UpdatedAt); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO rollout_jobs(id,target_version,state,created_by,created_at,updated_at,backend_version) VALUES(?,?,?,?,?,?,?)`,
		job.ID, job.TargetVersion, job.State, job.CreatedBy, job.CreatedAt.UTC(), job.UpdatedAt.UTC(), job.BackendVersion); err != nil {
		return err
	}
	for i, routerID := range routerIDs {
		role := "fleet"
		if i < canaries {
			role = "canary"
		}
		if _, err := tx.Exec(`INSERT INTO rollout_targets(job_id,router_id,ordinal,role) VALUES(?,?,?,?)`, job.ID, routerID, i, role); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r *RolloutsRepo) Get(id string) (RolloutJob, []RolloutTarget, error) {
	var job RolloutJob
	var observed sql.NullTime
	if err := r.d.db.QueryRow(`SELECT id,target_version,state,created_by,created_at,updated_at,observation_started_at,pause_reason,pause_router,pause_check,backend_version FROM rollout_jobs WHERE id=?`, id).
		Scan(&job.ID, &job.TargetVersion, &job.State, &job.CreatedBy, &job.CreatedAt, &job.UpdatedAt, &observed, &job.PauseReason, &job.PauseRouter, &job.PauseCheck, &job.BackendVersion); err != nil {
		return job, nil, err
	}
	job.CreatedAt, job.UpdatedAt = job.CreatedAt.UTC(), job.UpdatedAt.UTC()
	if observed.Valid {
		at := observed.Time.UTC()
		job.ObservationStartedAt = &at
	}
	rows, err := r.d.db.Query(`SELECT job_id,router_id,ordinal,role,status,command_id,queued_at,observed_at,
		dispatched_at,revoked_at,deferred,healthy_reports,install_reported_at,
		EXISTS(SELECT 1 FROM users WHERE users.id=router_id AND pending_rollout_id=job_id AND pending_version IS NOT NULL)
		FROM rollout_targets WHERE job_id=? ORDER BY ordinal`, id)
	if err != nil {
		return job, nil, err
	}
	defer rows.Close()
	targets := []RolloutTarget{}
	for rows.Next() {
		var target RolloutTarget
		var queued, seen, dispatched, revoked, installed sql.NullTime
		if err := rows.Scan(&target.JobID, &target.RouterID, &target.Ordinal, &target.Role, &target.Status, &target.CommandID, &queued, &seen,
			&dispatched, &revoked, &target.Deferred, &target.HealthyReports, &installed, &target.Pending); err != nil {
			return job, nil, err
		}
		if queued.Valid {
			at := queued.Time.UTC()
			target.QueuedAt = &at
		}
		if seen.Valid {
			at := seen.Time.UTC()
			target.ObservedAt = &at
		}
		if dispatched.Valid {
			at := dispatched.Time.UTC()
			target.DispatchedAt = &at
		}
		if revoked.Valid {
			at := revoked.Time.UTC()
			target.RevokedAt = &at
		}
		if installed.Valid {
			at := installed.Time.UTC()
			target.InstallReportedAt = &at
		}
		targets = append(targets, target)
	}
	return job, targets, rows.Err()
}

// Deferred finds a completed campaign whose sleeping targets still have an
// owned assignment. It remains stoppable and does not occupy the active slot.
func (r *RolloutsRepo) Deferred() (RolloutJob, error) {
	var id string
	err := r.d.db.QueryRow(`SELECT j.id FROM rollout_jobs j WHERE j.state='complete'
		AND EXISTS(SELECT 1 FROM users WHERE pending_rollout_id=j.id AND pending_version=j.target_version)
		ORDER BY j.created_at DESC LIMIT 1`).Scan(&id)
	if err != nil {
		return RolloutJob{}, err
	}
	job, _, err := r.Get(id)
	return job, err
}

func (r *RolloutsRepo) Active() (RolloutJob, []RolloutTarget, error) {
	var id string
	if err := r.d.db.QueryRow(`SELECT id FROM rollout_jobs WHERE state NOT IN ('complete','failed','cancelled') ORDER BY created_at DESC LIMIT 1`).Scan(&id); err != nil {
		return RolloutJob{}, nil, err
	}
	return r.Get(id)
}

func (r *RolloutsRepo) Transition(id, from, to, reason string, at time.Time) error {
	return r.TransitionWithDetail(id, from, to, reason, "", "", at)
}

func (r *RolloutsRepo) TransitionWithDetail(id, from, to, reason, pauseRouter, pauseCheck string, at time.Time) error {
	res, err := r.d.db.Exec(`UPDATE rollout_jobs SET state=?,pause_reason=?,pause_router=?,pause_check=?,updated_at=?,observation_started_at=CASE WHEN ?='observing' THEN COALESCE(observation_started_at,?) ELSE observation_started_at END WHERE id=? AND state=?`,
		to, reason, pauseRouter, pauseCheck, at.UTC(), to, at.UTC(), id, from)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("rollout state changed")
	}
	return nil
}

func (r *RolloutsRepo) MarkTargetQueued(jobID string, routerID int64, commandID string, at time.Time) (bool, error) {
	res, err := r.d.db.Exec(`UPDATE rollout_targets SET status='queued',command_id=?,queued_at=? WHERE job_id=? AND router_id=? AND status='planned'
		AND EXISTS(SELECT 1 FROM rollout_jobs j WHERE j.id=job_id AND j.state IN ('planned','canary_pending','observing','rolling'))`, commandID, at.UTC(), jobID, routerID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (r *RolloutsRepo) SetTargetDeferred(jobID string, routerID int64) error {
	_, err := r.d.db.Exec(`UPDATE rollout_targets SET deferred=1 WHERE job_id=? AND router_id=? AND status='queued' AND dispatched_at IS NULL`, jobID, routerID)
	return err
}

func (r *RolloutsRepo) RecordHealthyReport(jobID string, routerID int64, seenAt time.Time) error {
	_, err := r.d.db.Exec(`UPDATE rollout_targets SET healthy_reports=healthy_reports+1,last_healthy_at=?
		WHERE job_id=? AND router_id=? AND status IN ('queued','observed') AND (last_healthy_at IS NULL OR last_healthy_at < ?)`,
		seenAt.UTC(), jobID, routerID, seenAt.UTC())
	return err
}

func (r *RolloutsRepo) RecordInstallReport(jobID string, routerID int64, now time.Time) error {
	_, err := r.d.db.Exec(`UPDATE rollout_targets SET install_reported_at=COALESCE(install_reported_at,?)
		WHERE job_id=? AND router_id=? AND revoked_at IS NULL AND dispatched_at IS NOT NULL`, now.UTC(), jobID, routerID)
	return err
}

func (r *RolloutsRepo) DispatchAllowed(jobID, backendVersion string) (bool, error) {
	var allowed bool
	err := r.d.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM rollout_jobs WHERE id=? AND state IN ('canary_pending','observing','rolling','complete')
		AND (backend_version='' OR backend_version=?))`, jobID, backendVersion).Scan(&allowed)
	return allowed, err
}

// ClaimCommand is the delivery boundary. It commits in the same database
// as cancellation, so a dequeued update either wins this claim and shows up
// as issued or loses and is never sent to the agent.
func (r *RolloutsRepo) ClaimCommand(jobID string, routerID int64, version string, at time.Time, backendVersion string) (bool, error) {
	res, err := r.d.db.Exec(`UPDATE rollout_targets SET dispatched_at=COALESCE(dispatched_at,?),deferred=0
		WHERE job_id=? AND router_id=? AND status='queued' AND revoked_at IS NULL
		  AND EXISTS(SELECT 1 FROM users u JOIN rollout_jobs j ON j.id=u.pending_rollout_id
			WHERE u.id=? AND j.id=? AND u.pending_version=? AND j.target_version=?
			  AND j.state IN ('canary_pending','observing','rolling','complete') AND (j.backend_version='' OR j.backend_version=?))`,
		at.UTC(), jobID, routerID, routerID, jobID, version, version, backendVersion)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// FailStaleCampaigns requires a new choice after the backend version changes.
// It also retires completed campaigns that still have sleeping targets.
func (r *RolloutsRepo) FailStaleCampaigns(backendVersion string, now time.Time) error {
	rows, err := r.d.db.Query(`SELECT j.id FROM rollout_jobs j WHERE j.backend_version<>'' AND j.backend_version<>?
		AND (j.state NOT IN ('complete','failed','cancelled') OR (j.state='complete' AND EXISTS(
			SELECT 1 FROM users WHERE pending_rollout_id=j.id AND pending_version=j.target_version)))`, backendVersion)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := r.Fail(id, "backend_changed", now); err != nil {
			return err
		}
	}
	return nil
}

func (r *RolloutsRepo) SetTargetCommand(jobID string, routerID int64, commandID string) error {
	_, err := r.d.db.Exec(`UPDATE rollout_targets SET command_id=? WHERE job_id=? AND router_id=? AND status='queued'`, commandID, jobID, routerID)
	return err
}

func (r *RolloutsRepo) SkipTarget(jobID string, routerID int64) error {
	_, err := r.d.db.Exec(`UPDATE rollout_targets SET status='skipped' WHERE job_id=? AND router_id=? AND status='queued'`, jobID, routerID)
	return err
}

func (r *RolloutsRepo) MarkTargetObserved(jobID string, routerID int64, at time.Time) error {
	_, err := r.d.db.Exec(`UPDATE rollout_targets SET status='observed',observed_at=COALESCE(observed_at,?),deferred=0 WHERE job_id=? AND router_id=? AND status IN ('queued','observed')`, at.UTC(), jobID, routerID)
	return err
}

func (r *RolloutsRepo) Cancel(id string, at time.Time) error {
	return r.stop(id, "cancelled", "", "", "", at)
}

func (r *RolloutsRepo) Fail(id, reason string, at time.Time) error {
	return r.FailWithDetail(id, reason, "", "", at)
}

func (r *RolloutsRepo) FailWithDetail(id, reason, pauseRouter, pauseCheck string, at time.Time) error {
	return r.stop(id, "failed", reason, pauseRouter, pauseCheck, at)
}

func (r *RolloutsRepo) stop(id, state, reason, pauseRouter, pauseCheck string, at time.Time) error {
	tx, err := r.d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE rollout_jobs SET state=?,pause_reason=?,pause_router=?,pause_check=?,updated_at=? WHERE id=? AND
		(state NOT IN ('complete','failed','cancelled') OR (state='complete' AND EXISTS(
			SELECT 1 FROM users WHERE pending_rollout_id=rollout_jobs.id AND pending_version=rollout_jobs.target_version)))`,
		state, reason, pauseRouter, pauseCheck, at.UTC(), id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	if err := revokeRolloutAssignments(tx, id, at); err != nil {
		return err
	}
	return tx.Commit()
}

func revokeRolloutAssignments(tx *sql.Tx, id string, at time.Time) error {
	if _, err := tx.Exec(`UPDATE rollout_targets SET revoked_at=?
		WHERE job_id=? AND dispatched_at IS NULL AND status<>'observed' AND
			(status='planned' OR EXISTS(SELECT 1 FROM users WHERE users.id=router_id AND pending_rollout_id=?))`,
		at.UTC(), id, id); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE users SET pending_version=NULL,pending_since=NULL,pending_rollout_id=NULL,pending_attempts=0,pending_last_error=NULL,pending_allow_downgrade=0
		WHERE pending_rollout_id=?`, id)
	return err
}
