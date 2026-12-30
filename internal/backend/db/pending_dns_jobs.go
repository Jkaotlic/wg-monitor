package db

import (
	"database/sql"
	"errors"
	"time"
	"unicode/utf8"
)

const (
	PendingDNSJobStatusPending = "pending"
	PendingDNSJobStatusDone    = "done"
	PendingDNSJobStatusFailed  = "failed"
	PendingDNSJobStatusExpired = "expired"

	pendingDNSJobMaxOutputLen = 2000
)

type PendingDNSJob struct {
	UserID           int64      `json:"user_id"`
	Engine           string     `json:"engine"`
	DryRun           bool       `json:"dry_run"`
	MinAgentVersion  string     `json:"min_agent_version"`
	Status           string     `json:"status"`
	Attempts         int        `json:"attempts"`
	MaxAttempts      int        `json:"max_attempts"`
	CreatedAt        time.Time  `json:"created_at"`
	ExpiresAt        time.Time  `json:"expires_at"`
	LastDispatchedAt *time.Time `json:"last_dispatched_at,omitempty"`
	LastCmdID        string     `json:"last_cmd_id,omitempty"`
	LastResultStatus string     `json:"last_result_status,omitempty"`
	LastResultOutput string     `json:"last_result_output,omitempty"`
	FinishedAt       *time.Time `json:"finished_at,omitempty"`
}

type PendingDNSJobsRepo struct{ d *DB }

func (d *DB) PendingDNSJobs() *PendingDNSJobsRepo { return &PendingDNSJobsRepo{d: d} }

func (r *PendingDNSJobsRepo) Upsert(job PendingDNSJob) error {
	dryRun := 0
	if job.DryRun {
		dryRun = 1
	}
	if job.MinAgentVersion == "" {
		job.MinAgentVersion = "v0.74.3"
	}
	if job.Status == "" {
		job.Status = PendingDNSJobStatusPending
	}
	if job.MaxAttempts <= 0 {
		job.MaxAttempts = 3
	}
	_, err := r.d.db.Exec(`
INSERT INTO pending_dns_jobs(
	user_id, engine, dry_run, min_agent_version, status, attempts, max_attempts,
	created_at, expires_at, last_dispatched_at, last_cmd_id, last_result_status,
	last_result_output, finished_at
) VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?, NULL, '', '', '', NULL)
ON CONFLICT(user_id) DO UPDATE SET
	engine = excluded.engine,
	dry_run = excluded.dry_run,
	min_agent_version = excluded.min_agent_version,
	status = excluded.status,
	attempts = 0,
	max_attempts = excluded.max_attempts,
	created_at = excluded.created_at,
	expires_at = excluded.expires_at,
	last_dispatched_at = NULL,
	last_cmd_id = '',
	last_result_status = '',
	last_result_output = '',
	finished_at = NULL`,
		job.UserID, job.Engine, dryRun, job.MinAgentVersion, job.Status,
		job.MaxAttempts, job.CreatedAt.UTC(), job.ExpiresAt.UTC(),
	)
	return err
}

func (r *PendingDNSJobsRepo) Get(userID int64) (*PendingDNSJob, error) {
	row := r.d.Reader().QueryRow(`
SELECT user_id, engine, dry_run, min_agent_version, status, attempts, max_attempts,
       created_at, expires_at, last_dispatched_at, last_cmd_id, last_result_status,
       last_result_output, finished_at
FROM pending_dns_jobs WHERE user_id = ?`, userID)
	job, err := scanPendingDNSJob(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &job, nil
}

func (r *PendingDNSJobsRepo) ListAll() ([]PendingDNSJob, error) {
	rows, err := r.d.Reader().Query(`
SELECT user_id, engine, dry_run, min_agent_version, status, attempts, max_attempts,
       created_at, expires_at, last_dispatched_at, last_cmd_id, last_result_status,
       last_result_output, finished_at
FROM pending_dns_jobs ORDER BY created_at DESC, user_id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingDNSJob
	for rows.Next() {
		job, err := scanPendingDNSJob(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, job)
	}
	return out, rows.Err()
}

func (r *PendingDNSJobsRepo) RecordDispatch(userID int64, cmdID string, now time.Time) error {
	_, err := r.d.db.Exec(`
UPDATE pending_dns_jobs
SET attempts = attempts + 1,
    last_dispatched_at = ?,
    last_cmd_id = ?
WHERE user_id = ? AND status = ?`,
		now.UTC(), cmdID, userID, PendingDNSJobStatusPending,
	)
	return err
}

func (r *PendingDNSJobsRepo) RecordResult(userID int64, cmdID, resultStatus, output, nextStatus string, now time.Time) error {
	output = truncateUTF8(output, pendingDNSJobMaxOutputLen)
	var finishedAt any
	if nextStatus == PendingDNSJobStatusDone || nextStatus == PendingDNSJobStatusFailed || nextStatus == PendingDNSJobStatusExpired {
		finishedAt = now.UTC()
	}
	_, err := r.d.db.Exec(`
UPDATE pending_dns_jobs
SET status = ?,
    last_cmd_id = CASE WHEN ? <> '' THEN ? ELSE last_cmd_id END,
    last_result_status = ?,
    last_result_output = ?,
    finished_at = ?
WHERE user_id = ? AND status = ?`,
		nextStatus, cmdID, cmdID, resultStatus, output, finishedAt, userID, PendingDNSJobStatusPending,
	)
	return err
}

func (r *PendingDNSJobsRepo) MarkExpired(userID int64, now time.Time) error {
	_, err := r.d.db.Exec(`
UPDATE pending_dns_jobs
SET status = ?, finished_at = ?
WHERE user_id = ? AND status = ?`,
		PendingDNSJobStatusExpired, now.UTC(), userID, PendingDNSJobStatusPending,
	)
	return err
}

func (r *PendingDNSJobsRepo) Delete(userID int64) (bool, error) {
	res, err := r.d.db.Exec(`DELETE FROM pending_dns_jobs WHERE user_id = ?`, userID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func scanPendingDNSJob(scan func(dest ...any) error) (PendingDNSJob, error) {
	var job PendingDNSJob
	var dryRun int
	var lastDispatched, finished sql.NullTime
	err := scan(
		&job.UserID, &job.Engine, &dryRun, &job.MinAgentVersion, &job.Status,
		&job.Attempts, &job.MaxAttempts, &job.CreatedAt, &job.ExpiresAt,
		&lastDispatched, &job.LastCmdID, &job.LastResultStatus,
		&job.LastResultOutput, &finished,
	)
	if err != nil {
		return job, err
	}
	job.DryRun = dryRun != 0
	job.CreatedAt = job.CreatedAt.UTC()
	job.ExpiresAt = job.ExpiresAt.UTC()
	if lastDispatched.Valid {
		t := lastDispatched.Time.UTC()
		job.LastDispatchedAt = &t
	}
	if finished.Valid {
		t := finished.Time.UTC()
		job.FinishedAt = &t
	}
	return job, nil
}

func truncateUTF8(s string, maxChars int) string {
	if maxChars <= 0 || utf8.RuneCountInString(s) <= maxChars {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxChars])
}
