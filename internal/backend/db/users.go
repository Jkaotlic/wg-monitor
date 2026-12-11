package db

import (
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	ErrUserNotFound  = errors.New("user not found")
	ErrDeployPending = errors.New("deploy already pending")
)

const (
	KindStatic = "static"
	KindMobile = "mobile"
)

func IsValidKind(k string) bool { return k == KindStatic || k == KindMobile }

type User struct {
	ID               int64
	Nickname         string
	TokenHash        string
	ExpectedExitIP   string
	AWGIface         string
	Kind             string
	TelegramThreadID *int64
	TelegramChatID   *int64
	// TelegramUserID is the numeric Telegram user id of the router's owner,
	// set via CLI bind-tg-user or in the mini app (Access). NULL until bound;
	// callbacks router uses it to gate non-admin button taps to the rightful
	// owner. There is no automatic bind on a tap any more.
	TelegramUserID *int64
	CreatedAt      time.Time
	LastSeenAt     *time.Time
	// Wizard-sync deploy metadata (v0.12.0). All NULL for routers added
	// before sync existed. Filled by PUT /v1/wizard/agents/{nickname} after
	// a successful wizard deploy. NEVER read by the agent — wizard-only.
	SSHHost             *string
	SSHPort             *int64
	SSHUser             *string
	Arch                *string
	LastDeployedVersion *string
	Ring                *string
	PendingVersion      *string
	PendingSince        *string
	LastDeploy          *string
	DeployMode          *string
	AWGMURL             *string
	AWGMAuth            *string
	ExpectedMAC         *string
}

// IsMobile reports whether this user is a mobile (4G in-vehicle) router.
// Used by the heartbeat watcher to apply a longer grace window.
func (u User) IsMobile() bool { return u.Kind == KindMobile }

// EffectiveTelegramChatID returns the router's owning operator group. NULL or
// zero keeps backward-compatible routing through the primary configured chat.
func (u User) EffectiveTelegramChatID(defaultChatID int64) int64 {
	if u.TelegramChatID != nil && *u.TelegramChatID != 0 {
		return *u.TelegramChatID
	}
	return defaultChatID
}

type UsersRepo struct{ d *DB }

func (d *DB) Users() *UsersRepo { return &UsersRepo{d: d} }

func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func nullEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Insert creates a static-kind user (default for fixed home/office routers).
// Use InsertWithKind to create a mobile-kind user.
func (u *UsersRepo) Insert(nickname, rawToken, expectedExitIP, awgIface string) (int64, error) {
	return u.InsertWithKind(nickname, rawToken, expectedExitIP, awgIface, KindStatic)
}

func (u *UsersRepo) InsertWithKind(nickname, rawToken, expectedExitIP, awgIface, kind string) (int64, error) {
	if !IsValidKind(kind) {
		return 0, fmt.Errorf("users.Insert: invalid kind %q (want static|mobile)", kind)
	}
	res, err := u.d.db.Exec(
		`INSERT INTO users(nickname, token_hash, expected_exit_ip, awg_iface, kind) VALUES (?, ?, ?, ?, ?)`,
		nickname, hashToken(rawToken), expectedExitIP, awgIface, kind,
	)
	if err != nil {
		return 0, fmt.Errorf("users.Insert: %w", err)
	}
	return res.LastInsertId()
}

// UpsertEnrollment creates or rotates a router's raw-token enrollment from the
// trusted deploy wizard. It preserves an existing Telegram topic when threadID
// is omitted so VPS migrations do not detach already-linked router panels.
func (u *UsersRepo) UpsertEnrollment(nickname, rawToken, kind string, threadID int64) (int64, error) {
	if !IsValidKind(kind) {
		return 0, fmt.Errorf("users.UpsertEnrollment: invalid kind %q (want static|mobile)", kind)
	}
	_, err := u.d.db.Exec(`
INSERT INTO users(nickname, token_hash, expected_exit_ip, awg_iface, kind, telegram_thread_id)
VALUES (?, ?, '0.0.0.0', 'awg0', ?, NULLIF(?, 0))
ON CONFLICT(nickname) DO UPDATE SET
  token_hash=excluded.token_hash,
  kind=excluded.kind,
  telegram_thread_id=COALESCE(excluded.telegram_thread_id, users.telegram_thread_id)
`, nickname, hashToken(rawToken), kind, threadID)
	if err != nil {
		return 0, fmt.Errorf("users.UpsertEnrollment: %w", err)
	}
	got, err := u.GetByNickname(nickname)
	if err != nil {
		return 0, err
	}
	return got.ID, nil
}

// userColsFull lists every column read by single-row Get*. GetAll uses a
// shorter projection (no token_hash, no created_at) and has its own scanner.
const userColsFull = `id, nickname, token_hash, expected_exit_ip, awg_iface, kind, telegram_thread_id, telegram_chat_id, telegram_user_id, created_at, last_seen_at, ssh_host, ssh_port, ssh_user, arch, last_deployed_version, deploy_ring, pending_version, pending_since, last_deploy, deploy_mode, awgm_url, awgm_auth, expected_mac`

type userScanner interface {
	Scan(dest ...any) error
}

func scanUserFull(s userScanner) (*User, error) {
	var got User
	var threadID sql.NullInt64
	var tgChatID sql.NullInt64
	var tgUserID sql.NullInt64
	var lastSeen sql.NullTime
	var sshHost sql.NullString
	var sshPort sql.NullInt64
	var sshUser sql.NullString
	var arch sql.NullString
	var lastDepVer sql.NullString
	var ring sql.NullString
	var pendingVersion sql.NullString
	var pendingSince sql.NullString
	var lastDeploy sql.NullString
	var deployMode sql.NullString
	var awgmURL sql.NullString
	var awgmAuth sql.NullString
	var expectedMAC sql.NullString
	if err := s.Scan(
		&got.ID, &got.Nickname, &got.TokenHash, &got.ExpectedExitIP, &got.AWGIface, &got.Kind,
		&threadID, &tgChatID, &tgUserID, &got.CreatedAt, &lastSeen,
		&sshHost, &sshPort, &sshUser, &arch, &lastDepVer, &ring, &pendingVersion, &pendingSince,
		&lastDeploy, &deployMode, &awgmURL, &awgmAuth, &expectedMAC,
	); err != nil {
		return nil, err
	}
	if threadID.Valid {
		v := threadID.Int64
		got.TelegramThreadID = &v
	}
	if tgChatID.Valid {
		v := tgChatID.Int64
		got.TelegramChatID = &v
	}
	if tgUserID.Valid {
		v := tgUserID.Int64
		got.TelegramUserID = &v
	}
	if lastSeen.Valid {
		v := lastSeen.Time
		got.LastSeenAt = &v
	}
	if sshHost.Valid {
		v := sshHost.String
		got.SSHHost = &v
	}
	if sshPort.Valid {
		v := sshPort.Int64
		got.SSHPort = &v
	}
	if sshUser.Valid {
		v := sshUser.String
		got.SSHUser = &v
	}
	if arch.Valid {
		v := arch.String
		got.Arch = &v
	}
	if lastDepVer.Valid {
		v := lastDepVer.String
		got.LastDeployedVersion = &v
	}
	if ring.Valid {
		v := ring.String
		got.Ring = &v
	}
	if pendingVersion.Valid {
		v := pendingVersion.String
		got.PendingVersion = &v
	}
	if pendingSince.Valid {
		v := pendingSince.String
		got.PendingSince = &v
	}
	if lastDeploy.Valid {
		v := lastDeploy.String
		got.LastDeploy = &v
	}
	if deployMode.Valid {
		v := deployMode.String
		got.DeployMode = &v
	}
	if awgmURL.Valid {
		v := awgmURL.String
		got.AWGMURL = &v
	}
	if awgmAuth.Valid {
		v := awgmAuth.String
		got.AWGMAuth = &v
	}
	if expectedMAC.Valid {
		v := expectedMAC.String
		got.ExpectedMAC = &v
	}
	return &got, nil
}

func (u *UsersRepo) GetByToken(rawToken string) (*User, error) {
	target := hashToken(rawToken)
	row := u.d.db.QueryRow(`SELECT `+userColsFull+` FROM users WHERE token_hash = ?`, target)
	got, err := scanUserFull(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrUserNotFound
		}
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(got.TokenHash), []byte(target)) != 1 {
		// SHA-256 collision is astronomically unlikely; this branch is paranoia.
		return nil, ErrUserNotFound
	}
	return got, nil
}

func (u *UsersRepo) GetByID(id int64) (*User, error) {
	row := u.d.db.QueryRow(`SELECT `+userColsFull+` FROM users WHERE id = ?`, id)
	got, err := scanUserFull(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrUserNotFound
		}
		return nil, err
	}
	return got, nil
}

func (u *UsersRepo) GetByNickname(nickname string) (*User, error) {
	row := u.d.db.QueryRow(`SELECT `+userColsFull+` FROM users WHERE nickname = ?`, nickname)
	got, err := scanUserFull(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrUserNotFound
		}
		return nil, err
	}
	return got, nil
}

func (u *UsersRepo) GetAll() ([]User, error) {
	rows, err := u.d.db.Query(
		`SELECT id, nickname, expected_exit_ip, awg_iface, kind, telegram_thread_id, telegram_chat_id, telegram_user_id, created_at, last_seen_at, ssh_host, ssh_port, ssh_user, arch, last_deployed_version, deploy_ring, pending_version, pending_since, last_deploy, deploy_mode, awgm_url, awgm_auth, expected_mac FROM users ORDER BY id`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var got User
		var threadID sql.NullInt64
		var tgChatID sql.NullInt64
		var tgUserID sql.NullInt64
		var lastSeen sql.NullTime
		var sshHost sql.NullString
		var sshPort sql.NullInt64
		var sshUser sql.NullString
		var arch sql.NullString
		var lastDepVer sql.NullString
		var ring sql.NullString
		var pendingVersion sql.NullString
		var pendingSince sql.NullString
		var lastDeploy sql.NullString
		var deployMode sql.NullString
		var awgmURL sql.NullString
		var awgmAuth sql.NullString
		var expectedMAC sql.NullString
		if err := rows.Scan(
			&got.ID, &got.Nickname, &got.ExpectedExitIP, &got.AWGIface, &got.Kind,
			&threadID, &tgChatID, &tgUserID, &got.CreatedAt, &lastSeen,
			&sshHost, &sshPort, &sshUser, &arch, &lastDepVer, &ring, &pendingVersion, &pendingSince,
			&lastDeploy, &deployMode, &awgmURL, &awgmAuth, &expectedMAC,
		); err != nil {
			return nil, err
		}
		if threadID.Valid {
			v := threadID.Int64
			got.TelegramThreadID = &v
		}
		if tgChatID.Valid {
			v := tgChatID.Int64
			got.TelegramChatID = &v
		}
		if tgUserID.Valid {
			v := tgUserID.Int64
			got.TelegramUserID = &v
		}
		if lastSeen.Valid {
			v := lastSeen.Time
			got.LastSeenAt = &v
		}
		if sshHost.Valid {
			v := sshHost.String
			got.SSHHost = &v
		}
		if sshPort.Valid {
			v := sshPort.Int64
			got.SSHPort = &v
		}
		if sshUser.Valid {
			v := sshUser.String
			got.SSHUser = &v
		}
		if arch.Valid {
			v := arch.String
			got.Arch = &v
		}
		if lastDepVer.Valid {
			v := lastDepVer.String
			got.LastDeployedVersion = &v
		}
		if ring.Valid {
			v := ring.String
			got.Ring = &v
		}
		if pendingVersion.Valid {
			v := pendingVersion.String
			got.PendingVersion = &v
		}
		if pendingSince.Valid {
			v := pendingSince.String
			got.PendingSince = &v
		}
		if lastDeploy.Valid {
			v := lastDeploy.String
			got.LastDeploy = &v
		}
		if deployMode.Valid {
			v := deployMode.String
			got.DeployMode = &v
		}
		if awgmURL.Valid {
			v := awgmURL.String
			got.AWGMURL = &v
		}
		if awgmAuth.Valid {
			v := awgmAuth.String
			got.AWGMAuth = &v
		}
		if expectedMAC.Valid {
			v := expectedMAC.String
			got.ExpectedMAC = &v
		}
		out = append(out, got)
	}
	return out, rows.Err()
}

func (u *UsersRepo) UpdateLastSeen(id int64) error {
	_, err := u.d.db.Exec(`UPDATE users SET last_seen_at = CURRENT_TIMESTAMP WHERE id = ?`, id)
	return err
}

// UpdateThreadID пишет номер темы группы. Тем в боте больше нет (цикл 5), но
// колонка жива: её показывает мастер развёртывания и дашборд, а провижн
// переносит при переустановке.
func (u *UsersRepo) UpdateThreadID(id, threadID int64) error {
	_, err := u.d.db.Exec(`UPDATE users SET telegram_thread_id = ? WHERE id = ?`, threadID, id)
	return err
}

// UpdateTelegramTopic binds a router topic to an operator group. chatID=0 keeps
// the topic on the primary configured group for backward-compatible callers.
func (u *UsersRepo) UpdateTelegramTopic(id, chatID, threadID int64) error {
	if threadID == 0 {
		if chatID == 0 {
			_, err := u.d.db.Exec(`UPDATE users SET telegram_chat_id = NULL, telegram_thread_id = NULL WHERE id = ?`, id)
			return err
		}
		_, err := u.d.db.Exec(`UPDATE users SET telegram_chat_id = ?, telegram_thread_id = NULL WHERE id = ?`, chatID, id)
		return err
	}
	if chatID == 0 {
		_, err := u.d.db.Exec(`UPDATE users SET telegram_chat_id = NULL, telegram_thread_id = ? WHERE id = ?`, threadID, id)
		return err
	}
	_, err := u.d.db.Exec(`UPDATE users SET telegram_chat_id = ?, telegram_thread_id = ? WHERE id = ?`, chatID, threadID, id)
	return err
}

// SetTelegramUserID binds the router to a specific Telegram user id.
// Used by the `bind-tg-user` CLI and the mini app. Pass 0 to clear the
// binding; nothing re-binds it automatically afterwards.
func (u *UsersRepo) SetTelegramUserID(id, tgUserID int64) error {
	if tgUserID == 0 {
		_, err := u.d.db.Exec(`UPDATE users SET telegram_user_id = NULL WHERE id = ?`, id)
		return err
	}
	_, err := u.d.db.Exec(`UPDATE users SET telegram_user_id = ? WHERE id = ?`, tgUserID, id)
	return err
}

// DeployInfo carries the wizard-side metadata pushed via
// PUT /v1/wizard/agents/{nickname}. SSH identity fields are partial-update:
// empty strings or zero port preserve existing DB values. This lets AWGM-only
// routers sync version/pending metadata even when direct SSH coordinates are
// unknown or intentionally unused.
type DeployInfo struct {
	Kind                string
	ThreadID            int64
	SSHHost             string
	SSHPort             int64
	SSHUser             string
	Arch                string
	LastDeployedVersion string
	Ring                string
	PendingVersion      string
	PendingSince        string
	LastDeploy          string
	DeployMode          string
	AWGMURL             string
	AWGMAuth            string
	ExpectedMAC         string
}

// UpdateDeployInfo upserts the wizard-side deploy fields by nickname. Returns
// ErrUserNotFound when no row matches (we do NOT auto-create — agent
// enrollment goes through the existing wg-monitor-cli add-user path).
func (u *UsersRepo) UpdateDeployInfo(nickname string, info DeployInfo) error {
	if info.Kind != "" && !IsValidKind(info.Kind) {
		return fmt.Errorf("users.UpdateDeployInfo: invalid kind %q (want static|mobile)", info.Kind)
	}
	res, err := u.d.db.Exec(
		`UPDATE users SET
		    kind=CASE WHEN ? = '' THEN kind ELSE ? END,
		    telegram_thread_id=CASE WHEN ? = 0 THEN telegram_thread_id ELSE ? END,
		    ssh_host=CASE WHEN ? = '' THEN ssh_host ELSE ? END,
		    ssh_port=CASE WHEN ? = 0 THEN ssh_port ELSE ? END,
		    ssh_user=CASE WHEN ? = '' THEN ssh_user ELSE ? END,
		    arch=CASE WHEN ? = '' THEN arch ELSE ? END,
		    last_deployed_version=?, deploy_ring=?,
		    pending_rollout_id=CASE WHEN pending_version IS ? AND pending_since IS ? THEN pending_rollout_id ELSE NULL END,
		    pending_allow_downgrade=CASE WHEN pending_version IS ? AND pending_since IS ? THEN pending_allow_downgrade ELSE 0 END,
		    pending_version=?, pending_since=?,
		    last_deploy=?, deploy_mode=?, awgm_url=?, awgm_auth=?, expected_mac=?
		  WHERE nickname=?`,
		info.Kind, info.Kind, info.ThreadID, info.ThreadID,
		info.SSHHost, info.SSHHost, info.SSHPort, info.SSHPort,
		info.SSHUser, info.SSHUser, info.Arch, info.Arch, info.LastDeployedVersion,
		nullEmpty(info.Ring), nullEmpty(info.PendingVersion), nullEmpty(info.PendingSince),
		nullEmpty(info.PendingVersion), nullEmpty(info.PendingSince),
		nullEmpty(info.PendingVersion), nullEmpty(info.PendingSince),
		nullEmpty(info.LastDeploy), nullEmpty(info.DeployMode), nullEmpty(info.AWGMURL),
		nullEmpty(info.AWGMAuth), nullEmpty(info.ExpectedMAC), nickname,
	)
	if err != nil {
		return fmt.Errorf("users.UpdateDeployInfo: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrUserNotFound
	}
	return nil
}

// TunnelsInventoryOKAt -- время последнего отчёта роутера с tunnels=ok
// (GHOST-01). ok=false -- отметки нет (не было или до миграции).
func (u *UsersRepo) TunnelsInventoryOKAt(id int64) (time.Time, bool, error) {
	var v sql.NullString
	err := u.d.db.QueryRow(`SELECT tunnels_inventory_ok_at FROM users WHERE id = ?`, id).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil || !v.Valid || v.String == "" {
		return time.Time{}, false, err
	}
	t, err := parseEventTS(v.String)
	if err != nil {
		return time.Time{}, false, err
	}
	return t, true, nil
}

// SetTunnelsInventoryOKAt двигает отметку только вперёд: запоздавший
// повтор старого отчёта её не откатывает.
func (u *UsersRepo) SetTunnelsInventoryOKAt(id int64, ts time.Time) error {
	_, err := u.d.db.Exec(TunnelsInventoryOKAtSQL, ts.UTC(), id, ts.UTC())
	return err
}

// TunnelsInventoryOKAtSQL -- та же запись для транзакции приёма отчёта:
// аргументы (ts, user_id, ts).
const TunnelsInventoryOKAtSQL = `UPDATE users SET tunnels_inventory_ok_at = ?
	 WHERE id = ? AND (tunnels_inventory_ok_at IS NULL OR tunnels_inventory_ok_at < ?)`

// AgentMetadata -- то, что правит дашборд в карточке роутера. Пустое поле
// (0 для чисел) -- «не менять».
type AgentMetadata struct {
	Kind        string
	ThreadID    int64
	SSHHost     string
	SSHPort     int64
	SSHUser     string
	Arch        string
	Ring        string
	DeployMode  string
	AWGMURL     string
	AWGMAuth    string
	ExpectedMAC string
}

// UpdateAgentMetadata -- правка карточки роутера одной записью, без
// read-modify-write (DEP-02): служебные поля раскатки (last_deployed_version,
// pending_*, last_deploy) не трогаются вовсе, поэтому отчёт агента, снявший
// назначенное обновление между чтением и записью правки, не откатывается.
func (u *UsersRepo) UpdateAgentMetadata(nickname string, m AgentMetadata) error {
	if m.Kind != "" && !IsValidKind(m.Kind) {
		return fmt.Errorf("users.UpdateAgentMetadata: invalid kind %q (want static|mobile)", m.Kind)
	}
	res, err := u.d.db.Exec(
		`UPDATE users SET
		    kind=CASE WHEN ? = '' THEN kind ELSE ? END,
		    telegram_thread_id=CASE WHEN ? = 0 THEN telegram_thread_id ELSE ? END,
		    ssh_host=CASE WHEN ? = '' THEN ssh_host ELSE ? END,
		    ssh_port=CASE WHEN ? = 0 THEN ssh_port ELSE ? END,
		    ssh_user=CASE WHEN ? = '' THEN ssh_user ELSE ? END,
		    arch=CASE WHEN ? = '' THEN arch ELSE ? END,
		    deploy_ring=CASE WHEN ? = '' THEN deploy_ring ELSE ? END,
		    deploy_mode=CASE WHEN ? = '' THEN deploy_mode ELSE ? END,
		    awgm_url=CASE WHEN ? = '' THEN awgm_url ELSE ? END,
		    awgm_auth=CASE WHEN ? = '' THEN awgm_auth ELSE ? END,
		    expected_mac=CASE WHEN ? = '' THEN expected_mac ELSE ? END
		  WHERE nickname=?`,
		m.Kind, m.Kind, m.ThreadID, m.ThreadID, m.SSHHost, m.SSHHost, m.SSHPort, m.SSHPort,
		m.SSHUser, m.SSHUser, m.Arch, m.Arch, m.Ring, m.Ring, m.DeployMode, m.DeployMode,
		m.AWGMURL, m.AWGMURL, m.AWGMAuth, m.AWGMAuth, m.ExpectedMAC, m.ExpectedMAC, nickname,
	)
	if err != nil {
		return fmt.Errorf("users.UpdateAgentMetadata: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrUserNotFound
	}
	return nil
}

// MarkPendingDeploy records a wizard-enqueued target version that has not yet
// been confirmed by the agent heartbeat.
func (u *UsersRepo) MarkPendingDeploy(id int64, targetVersion, pendingSince string) error {
	return u.MarkPendingDeployAssignment(id, PendingDeployState{Version: targetVersion, Since: pendingSince})
}

func (u *UsersRepo) MarkPendingDeployAssignment(id int64, assignment PendingDeployState) error {
	rolloutID := assignment.RolloutID
	res, err := u.d.db.Exec(
		`UPDATE users
		    SET pending_version = ?, pending_since = ?,
		        pending_attempts = 0, pending_last_error = NULL, pending_rollout_id = NULLIF(?, ''),
		        pending_allow_downgrade = ?
		  WHERE id = ?
		    AND (pending_version IS NULL OR pending_version = '')
		    AND (? = '' OR EXISTS (
		        SELECT 1 FROM rollout_jobs j JOIN rollout_targets t ON t.job_id = j.id
		         WHERE j.id = ? AND t.router_id = users.id AND j.target_version = ?
		           AND j.state IN ('planned', 'observing', 'rolling') AND t.status = 'queued'
		    ))`,
		assignment.Version, assignment.Since, rolloutID, assignment.AllowDowngrade && rolloutID == "",
		id, rolloutID, rolloutID, assignment.Version,
	)
	if err != nil {
		return fmt.Errorf("users.MarkPendingDeploy: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		existing, getErr := u.GetByID(id)
		if getErr != nil {
			return getErr
		}
		if existing != nil && existing.PendingVersion != nil && *existing.PendingVersion != "" {
			return ErrDeployPending
		}
		return ErrRolloutChanged
	}
	return nil
}

// ClearPendingDeployIfMatches clears a pending deploy marker only when it still
// points at targetVersion. This keeps a late result from an older self_update
// attempt from erasing a newer pending target.
func (u *UsersRepo) ClearPendingDeployIfMatches(id int64, targetVersion string, assignment ...string) (bool, error) {
	if targetVersion == "" {
		return false, nil
	}
	res, err := u.d.db.Exec(
		`UPDATE users
		    SET pending_version = NULL,
		        pending_since = NULL, pending_rollout_id = NULL, pending_allow_downgrade = 0
		  WHERE id = ? AND pending_version = ? AND (? = '' OR pending_since = ?)`,
		id, targetVersion, deployAssignment(assignment), deployAssignment(assignment),
	)
	if err != nil {
		return false, fmt.Errorf("users.ClearPendingDeployIfMatches: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// ClearPendingDeploy unconditionally clears the pending deploy marker for an
// agent, regardless of which version it points at. Backs the operator-driven
// "cancel pending deploy" action — e.g. to unstick a sleeping mobile router that
// was queued an old version it will never confirm. Returns true if a marker was
// actually cleared.
func (u *UsersRepo) ClearPendingDeploy(id int64) (bool, error) {
	res, err := u.d.db.Exec(
		`UPDATE users
		    SET pending_version = NULL,
		        pending_since = NULL, pending_rollout_id = NULL, pending_allow_downgrade = 0
		  WHERE id = ? AND pending_version IS NOT NULL`,
		id,
	)
	if err != nil {
		return false, fmt.Errorf("users.ClearPendingDeploy: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	// Счёт попыток и причину неудачи сбрасываем отдельно и безусловно: после
	// сдачи отметки уже нет, а причина ещё висит, и отмена обязана убрать и её.
	// cleared при этом по-прежнему говорит только про отметку.
	if _, err := u.d.db.Exec(
		`UPDATE users SET pending_attempts = 0, pending_last_error = NULL
		  WHERE id = ? AND (pending_attempts != 0 OR pending_last_error IS NOT NULL)`, id); err != nil {
		return false, fmt.Errorf("users.ClearPendingDeploy attempts: %w", err)
	}
	return n > 0, nil
}

// MaxPendingLastErrorBytes -- сколько текста ошибки агента храним. Хвост
// вывода длиннее экрана и тревоги, а база -- не журнал.
const MaxPendingLastErrorBytes = 1000

// PendingDeployState -- назначенное обновление агента целиком.
type PendingDeployState struct {
	Version        string // пусто -- отметки нет
	Since          string // RFC3339, как писал MarkPendingDeploy
	Attempts       int    // сколько раз команда уходила агенту
	LastError      string // сырой текст последней неудачи, до MaxPendingLastErrorBytes
	RolloutID      string
	AllowDowngrade bool
}

// PendingDeploy читает назначенное обновление одного роутера.
func (u *UsersRepo) PendingDeploy(id int64) (PendingDeployState, error) {
	var version, since, lastErr, rolloutID sql.NullString
	var attempts int
	var allowDowngrade bool
	err := u.d.db.QueryRow(
		`SELECT pending_version, pending_since, pending_attempts, pending_last_error, pending_rollout_id, pending_allow_downgrade
		 FROM users WHERE id = ?`, id,
	).Scan(&version, &since, &attempts, &lastErr, &rolloutID, &allowDowngrade)
	if errors.Is(err, sql.ErrNoRows) {
		return PendingDeployState{}, ErrUserNotFound
	}
	if err != nil {
		return PendingDeployState{}, fmt.Errorf("users.PendingDeploy: %w", err)
	}
	return PendingDeployState{
		Version:        strings.TrimSpace(version.String),
		Since:          since.String,
		Attempts:       attempts,
		LastError:      lastErr.String,
		RolloutID:      rolloutID.String,
		AllowDowngrade: allowDowngrade,
	}, nil
}

// PendingDeployStates -- то же для всего парка одним запросом (экран «Парк»).
func (u *UsersRepo) PendingDeployStates() (map[int64]PendingDeployState, error) {
	rows, err := u.d.db.Query(
		`SELECT id, pending_version, pending_since, pending_attempts, pending_last_error, pending_rollout_id, pending_allow_downgrade FROM users`)
	if err != nil {
		return nil, fmt.Errorf("users.PendingDeployStates: %w", err)
	}
	defer rows.Close()
	out := make(map[int64]PendingDeployState)
	for rows.Next() {
		var id int64
		var version, since, lastErr, rolloutID sql.NullString
		var attempts int
		var allowDowngrade bool
		if err := rows.Scan(&id, &version, &since, &attempts, &lastErr, &rolloutID, &allowDowngrade); err != nil {
			return nil, fmt.Errorf("users.PendingDeployStates scan: %w", err)
		}
		out[id] = PendingDeployState{
			Version:        strings.TrimSpace(version.String),
			Since:          since.String,
			Attempts:       attempts,
			LastError:      lastErr.String,
			RolloutID:      rolloutID.String,
			AllowDowngrade: allowDowngrade,
		}
	}
	return out, rows.Err()
}

// IncrementPendingAttempts засчитывает выдачу команды обновления агенту.
// Двигает счёт, только если отметка всё ещё указывает на эту цель: выдача
// команды прошлой цели к новой постановке отношения не имеет.
func deployAssignment(assignment []string) string {
	if len(assignment) == 0 {
		return ""
	}
	return assignment[0]
}

func (u *UsersRepo) IncrementPendingAttempts(id int64, targetVersion string, assignment ...string) (int, bool, error) {
	if strings.TrimSpace(targetVersion) == "" {
		return 0, false, nil
	}
	var n int
	err := u.d.db.QueryRow(
		`UPDATE users SET pending_attempts = pending_attempts + 1
		  WHERE id = ? AND pending_version = ? AND (? = '' OR pending_since = ?)
		  RETURNING pending_attempts`, id, targetVersion, deployAssignment(assignment), deployAssignment(assignment),
	).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("users.IncrementPendingAttempts: %w", err)
	}
	return n, true, nil
}

// RecordPendingDeployError запоминает, чем кончилась неудачная попытка, и
// возвращает текущий счёт попыток. Отметку НЕ снимает: решение сдаться
// принимает вызывающий по счёту.
func (u *UsersRepo) RecordPendingDeployError(id int64, targetVersion, errText string, assignment ...string) (int, bool, error) {
	if strings.TrimSpace(targetVersion) == "" {
		return 0, false, nil
	}
	errText = strings.TrimSpace(errText)
	if len(errText) > MaxPendingLastErrorBytes {
		errText = strings.ToValidUTF8(errText[:MaxPendingLastErrorBytes], "")
	}
	var n int
	err := u.d.db.QueryRow(
		`UPDATE users SET pending_last_error = ?
		  WHERE id = ? AND pending_version = ? AND (? = '' OR pending_since = ?)
		  RETURNING pending_attempts`, errText, id, targetVersion, deployAssignment(assignment), deployAssignment(assignment),
	).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("users.RecordPendingDeployError: %w", err)
	}
	return n, true, nil
}

// RecordPendingDeployBusy -- неудача, в которой роутер не виноват: прокси
// релизов бэкенда был занят. Причину запоминает, а засчитанную при выдаче
// попытку возвращает (не ниже нуля). Возвращает счёт после возврата.
func (u *UsersRepo) RecordPendingDeployBusy(id int64, targetVersion, errText string, assignment ...string) (int, bool, error) {
	if strings.TrimSpace(targetVersion) == "" {
		return 0, false, nil
	}
	errText = strings.TrimSpace(errText)
	if len(errText) > MaxPendingLastErrorBytes {
		errText = strings.ToValidUTF8(errText[:MaxPendingLastErrorBytes], "")
	}
	var n int
	err := u.d.db.QueryRow(
		`UPDATE users SET pending_last_error = ?,
		        pending_attempts = MAX(pending_attempts - 1, 0)
		  WHERE id = ? AND pending_version = ? AND (? = '' OR pending_since = ?)
		  RETURNING pending_attempts`, errText, id, targetVersion, deployAssignment(assignment), deployAssignment(assignment),
	).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("users.RecordPendingDeployBusy: %w", err)
	}
	return n, true, nil
}

// UpdateLastSeenAgentVersion advances users.last_deployed_version to the
// version reported by the running agent in its latest heartbeat. If the
// heartbeat matches a pending wizard deploy, it also clears the pending marker
// so a delayed post-update heartbeat does not leave the wizard stuck forever.
// The WHERE clause skips the write when no visible deploy state changes,
// important because /v1/report fires every 60s per agent and SQLite is
// single-writer.
func (u *UsersRepo) UpdateLastSeenAgentVersion(id int64, version string) error {
	_, err := u.UpdateLastSeenAgentVersionResult(id, version)
	return err
}

// AgentVersionUpdate describes the visible deploy-state change caused by an
// agent heartbeat. PendingCleared is true only for the first heartbeat that
// confirms a previously pending target version.
type AgentVersionUpdate struct {
	Version        string
	PendingCleared bool
	// PendingTarget -- версия, которую роутер всё ещё должен получить:
	// отметка стоит, а пришедшая версия с ней не совпала. Пустая, когда
	// отметки не было или она только что снята. По ней обработчик отчёта
	// понимает, что проснувшемуся роутеру пора заново положить команду.
	PendingTarget string
}

func (u *UsersRepo) UpdateLastSeenAgentVersionResult(id int64, version string) (AgentVersionUpdate, error) {
	if version == "" {
		return AgentVersionUpdate{}, nil
	}
	var pending, owner sql.NullString
	if err := u.d.db.QueryRow(`SELECT pending_version,pending_rollout_id FROM users WHERE id = ?`, id).Scan(&pending, &owner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AgentVersionUpdate{}, ErrUserNotFound
		}
		return AgentVersionUpdate{}, fmt.Errorf("users.UpdateLastSeenAgentVersionResult select: %w", err)
	}
	// pending_attempts/pending_last_error сбрасываются и когда pending_version
	// уже NULL: так бывает после сдачи (giveUpPendingDeploy снимает только
	// саму отметку, счёт и причину оставляет для экрана «Парк»). Если агент
	// позже всё-таки доехал до какой-то версии -- прошлый раунд неудач уже не
	// про текущее состояние, и держать его вечно значит врать про роутер,
	// который на самом деле обновился.
	res, err := u.d.db.Exec(
		`UPDATE users
		    SET last_deployed_version = ?,
		        pending_attempts = CASE WHEN pending_version = ? OR pending_version IS NULL THEN 0 ELSE pending_attempts END,
		        pending_last_error = CASE WHEN pending_version = ? OR pending_version IS NULL THEN NULL ELSE pending_last_error END,
		        pending_since = CASE WHEN pending_version = ? THEN NULL ELSE pending_since END,
		        pending_rollout_id = CASE WHEN pending_version = ? THEN NULL ELSE pending_rollout_id END,
		        pending_allow_downgrade = CASE WHEN pending_version = ? THEN 0 ELSE pending_allow_downgrade END,
		        pending_version = CASE WHEN pending_version = ? THEN NULL ELSE pending_version END
		  WHERE id = ?
		    AND (COALESCE(last_deployed_version, '') != ? OR pending_version = ?)`,
		version, version, version, version, version, version, version, id, version, version,
	)
	if err != nil {
		return AgentVersionUpdate{}, fmt.Errorf("users.UpdateLastSeenAgentVersion: %w", err)
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return AgentVersionUpdate{}, fmt.Errorf("users.UpdateLastSeenAgentVersion rows: %w", err)
	}
	if changed > 0 && pending.String == version && owner.Valid {
		// The worker observes active targets. A sleeper may report the new
		// version long after its campaign released the active slot.
		_, err = u.d.db.Exec(`UPDATE rollout_targets SET status='observed',observed_at=?,deferred=0
			WHERE job_id=? AND router_id=? AND revoked_at IS NULL AND status='queued'
			AND EXISTS(SELECT 1 FROM rollout_jobs WHERE id=? AND state='complete')`,
			time.Now().UTC(), owner.String, id, owner.String)
		if err != nil {
			return AgentVersionUpdate{}, fmt.Errorf("confirm deferred rollout: %w", err)
		}
	}
	stillPending := ""
	if pending.Valid && pending.String != "" && pending.String != version {
		stillPending = pending.String
	}
	return AgentVersionUpdate{
		Version:        version,
		PendingCleared: changed > 0 && pending.Valid && pending.String == version,
		PendingTarget:  stillPending,
	}, nil
}

// HasAnyOperatorOrOwnerBinding reports whether the given Telegram
// user id is bound to any router as owner (users.telegram_user_id)
// or listed in any router_operators row. Used by /help to pick
// admin vs operator vs none content.
func (u *UsersRepo) HasAnyOperatorOrOwnerBinding(tgUserID int64) (bool, error) {
	var one int
	err := u.d.db.QueryRow(
		`SELECT 1 WHERE EXISTS (SELECT 1 FROM users WHERE telegram_user_id = ?)
		            OR EXISTS (SELECT 1 FROM router_operators WHERE telegram_user_id = ?)`,
		tgUserID, tgUserID,
	).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("HasAnyOperatorOrOwnerBinding: %w", err)
	}
	return true, nil
}

// SetAWGMURLIfEmpty записывает адрес панели роутеру, у которого его нет.
// Условие в самом UPDATE: адрес, появившийся между проверкой и записью, не
// перезаписывается. false -- адрес уже был.
func (u *UsersRepo) SetAWGMURLIfEmpty(id int64, awgmURL string) (bool, error) {
	res, err := u.d.db.Exec(
		`UPDATE users SET awgm_url = ? WHERE id = ? AND (awgm_url IS NULL OR TRIM(awgm_url) = '')`,
		awgmURL, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// UpdateArch records the agent architecture reported in heartbeat (`arm64` or `mipsle`),
// skipping unsupported values and no-op writes when already up to date.
func (u *UsersRepo) UpdateArch(id int64, arch string) error {
	if arch != "arm64" && arch != "mipsle" {
		return nil
	}
	_, err := u.d.db.Exec(
		`UPDATE users SET arch = ? WHERE id = ? AND COALESCE(arch, '') != ?`,
		arch, id, arch,
	)
	return err
}
