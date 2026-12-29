// Package db wraps modernc.org/sqlite with our schema migrations and typed queries.
// modernc.org/sqlite is a pure-Go translation of SQLite — no cgo, cross-compiles cleanly.
package db

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strings"

	_ "modernc.org/sqlite"
)

//go:embed migrations.sql
var migrationsSQL string

type DB struct {
	db   *sql.DB
	ro   *sql.DB
	path string
}

// DBStats holds live SQLite footprint and fragmentation metrics for operator visibility.
type DBStats struct {
	SizeBytes     int64   `json:"size_bytes"`
	WALBytes      int64   `json:"wal_bytes"`
	PageCount     int64   `json:"page_count"`
	FreelistPages int64   `json:"freelist_pages"`
	FreelistPct   float64 `json:"freelist_pct"`
	AutoVacuum    int     `json:"auto_vacuum"`
	Warn          string  `json:"warn,omitempty"`
}

func Open(path string) (*DB, error) {
	// Pragmas:
	//   foreign_keys(1)  — enforce CASCADE rules.
	//   journal_mode(WAL) — concurrent reads with single writer; durability OK.
	//   synchronous(NORMAL) — WAL + NORMAL is the recommended pair: ~5–10×
	//                         faster small writes than FULL with no
	//                         meaningful corruption-risk increase under WAL.
	//   busy_timeout(5000) — block up to 5s for the writer lock instead of
	//                         returning SQLITE_BUSY immediately.
	existed, err := prepareDatabaseFile(path)
	if err != nil {
		return nil, err
	}
	dsn := "file:" + path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)"
	if !existed {
		// auto_vacuum must be set before page 1 is initialized (before WAL/migrations).
		dsn = "file:" + path + "?_pragma=auto_vacuum(2)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)"
	}
	d, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("sql.Open: %w", err)
	}
	// Single writer: SQLite serialises writes anyway, but the database/sql
	// pool can still hand out parallel connections that then collide on the
	// writer lock and produce SQLITE_BUSY errors under load. Pinning to one
	// connection makes ordering deterministic and matches SQLite's native
	// model. busy_timeout above absorbs the (now-rare) lock contention.
	d.SetMaxOpenConns(1)
	if err := d.Ping(); err != nil {
		d.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	if !existed {
		if _, err := d.Exec(`PRAGMA auto_vacuum = INCREMENTAL`); err != nil {
			d.Close()
			return nil, fmt.Errorf("enable auto_vacuum: %w", err)
		}
	}
	if _, err := d.Exec(migrationsSQL); err != nil {
		d.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if err := migrateAcked(d); err != nil {
		d.Close()
		return nil, fmt.Errorf("migrate acked: %w", err)
	}
	if err := migrateUserKind(d); err != nil {
		d.Close()
		return nil, fmt.Errorf("migrate users.kind: %w", err)
	}
	if err := migrateEventsUniqueIdx(d); err != nil {
		d.Close()
		return nil, fmt.Errorf("migrate events unique idx: %w", err)
	}
	if err := migrateTelegramUserID(d); err != nil {
		d.Close()
		return nil, fmt.Errorf("migrate users.telegram_user_id: %w", err)
	}
	if err := migrateTelegramChatID(d); err != nil {
		d.Close()
		return nil, fmt.Errorf("migrate users.telegram_chat_id: %w", err)
	}
	if err := migrateWizardSync(d); err != nil {
		d.Close()
		return nil, fmt.Errorf("migrate users wizard sync: %w", err)
	}
	if err := migrateMobileRollout(d); err != nil {
		d.Close()
		return nil, fmt.Errorf("migrate mobile rollout: %w", err)
	}
	if err := migrateWizardPortableMetadata(d); err != nil {
		d.Close()
		return nil, fmt.Errorf("migrate users wizard portable metadata: %w", err)
	}
	if err := migrateRouterVersionsKmodLoaded(d); err != nil {
		d.Close()
		return nil, fmt.Errorf("migrate router_versions.kmod_loaded_version: %w", err)
	}
	if err := migratePendingAttempts(d); err != nil {
		d.Close()
		return nil, fmt.Errorf("migrate users.pending_attempts: %w", err)
	}
	if err := migrateRolloutDelivery(d); err != nil {
		d.Close()
		return nil, fmt.Errorf("migrate rollout delivery: %w", err)
	}
	if err := migrateReviveGeneration(d); err != nil {
		d.Close()
		return nil, fmt.Errorf("migrate revive_intents.generation: %w", err)
	}
	if err := migrateTunnelsInventoryOKAt(d); err != nil {
		d.Close()
		return nil, fmt.Errorf("migrate users.tunnels_inventory_ok_at: %w", err)
	}
	if err := migrateReviveNotifiedAutoError(d); err != nil {
		d.Close()
		return nil, fmt.Errorf("migrate revive_intents.notified_auto_error: %w", err)
	}
	if err := migrateUpdateRemindersNotifiedAt(d); err != nil {
		d.Close()
		return nil, fmt.Errorf("migrate router_update_reminders.notified_at: %w", err)
	}
	if err := addColumnIfMissing(d, "tunnel_repair_settings", "policy_json", `ALTER TABLE tunnel_repair_settings ADD COLUMN policy_json TEXT NOT NULL DEFAULT ''`); err != nil {
		d.Close()
		return nil, fmt.Errorf("migrate tunnel_repair_settings.policy_json: %w", err)
	}
	if err := addColumnIfMissing(d, "awgm_unstick_events", "error", `ALTER TABLE awgm_unstick_events ADD COLUMN error TEXT NOT NULL DEFAULT ''`); err != nil {
		d.Close()
		return nil, fmt.Errorf("migrate awgm_unstick_events.error: %w", err)
	}
	if _, err := d.Exec(`DROP INDEX IF EXISTS idx_events_user_check_ts`); err != nil {
		d.Close()
		return nil, fmt.Errorf("drop legacy idx_events_user_check_ts: %w", err)
	}
	if err := migrateLatestEventsBackfill(d); err != nil {
		d.Close()
		return nil, fmt.Errorf("migrate latest_events backfill: %w", err)
	}
	if err := restrictFilePerms(path); err != nil {
		d.Close()
		return nil, err
	}
	ro := d
	if path != "" && path != ":memory:" && !strings.HasPrefix(path, "file::memory:") {
		roDSN := "file:" + path + "?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)"
		roConn, err := sql.Open("sqlite", roDSN)
		if err != nil {
			d.Close()
			return nil, fmt.Errorf("sql.Open ro: %w", err)
		}
		roConn.SetMaxOpenConns(4)
		if err := roConn.Ping(); err != nil {
			_ = roConn.Close()
			d.Close()
			return nil, fmt.Errorf("ping ro: %w", err)
		}
		ro = roConn
	}
	// Surface where the DB lives and whether this is a fresh init — useful for
	// distinguishing "file vanished" from "first deploy" in journalctl (OBS-23).
	slog.Info("db opened", "path", path, "preexisting", existed)
	return &DB{db: d, ro: ro, path: path}, nil
}

// Prepare the database before SQLite opens it and runs migrations.
func prepareDatabaseFile(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	switch {
	case err == nil:
		if err := f.Close(); err != nil {
			return false, fmt.Errorf("close new database: %w", err)
		}
	case !errors.Is(err, fs.ErrExist):
		return false, fmt.Errorf("create database: %w", err)
	default:
		return true, restrictFilePerms(path)
	}
	return false, restrictFilePerms(path)
}

// Sidecar files may be absent until the first write or after a checkpoint.
func restrictFilePerms(path string) error {
	for i, f := range []string{path, path + "-wal", path + "-shm"} {
		err := os.Chmod(f, 0o600)
		if err == nil {
			continue
		}
		if i > 0 && os.IsNotExist(err) {
			continue
		}
		return fmt.Errorf("chmod 0600 %s: %w", f, err)
	}
	return nil
}

// migrateEventsUniqueIdx is the API-01 idempotency migration. Without a UNIQUE
// index a TCP retry from the agent inserted a second copy of every event in
// the report, polluting daily_soft_flaps and skewing realert cadence.
//
// Dedup-then-create. The DELETE step keeps the lowest `id` per
// (user_id, check_name, ts) triple, which preserves the FSM-relevant ordering
// the dispatcher saw during the original ingest. If the index already exists
// (re-run on a clean DB) the function is a no-op.
func migrateEventsUniqueIdx(d *sql.DB) error {
	var exists int
	if err := d.QueryRow(
		`SELECT count(*) FROM sqlite_master WHERE type='index' AND name='uq_events_user_check_ts'`,
	).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		return nil
	}
	if _, err := d.Exec(
		`DELETE FROM events WHERE id NOT IN (
		    SELECT MIN(id) FROM events GROUP BY user_id, check_name, ts
		 )`); err != nil {
		return err
	}
	_, err := d.Exec(
		`CREATE UNIQUE INDEX uq_events_user_check_ts ON events(user_id, check_name, ts)`)
	return err
}

// migrateAcked is a one-shot ALTER TABLE for Stage 2.
// SQLite has no `ADD COLUMN IF NOT EXISTS`, so we probe pragma_table_info first.
func migrateAcked(d *sql.DB) error {
	return addColumnIfMissing(d, "incident_state", "acked",
		`ALTER TABLE incident_state ADD COLUMN acked INTEGER NOT NULL DEFAULT 0`)
}

// migrateUserKind adds users.kind ('static'|'mobile') for awg-manager pivot:
// mobile users (4G in-vehicle) get a longer heartbeat grace window and an
// online-resumed code path on rejoin.
func migrateUserKind(d *sql.DB) error {
	return addColumnIfMissing(d, "users", "kind",
		`ALTER TABLE users ADD COLUMN kind TEXT NOT NULL DEFAULT 'static'`)
}

// migrateTelegramUserID adds users.telegram_user_id (NULL by default) for
// callback ACL: the TG numeric user id of the router's owner. Used by
// HandleCallback to reject taps from members of the group chat who are
// not the owner of the targeted router (admin always passes).
func migrateTelegramUserID(d *sql.DB) error {
	return addColumnIfMissing(d, "users", "telegram_user_id",
		`ALTER TABLE users ADD COLUMN telegram_user_id INTEGER`)
}

// migrateTelegramChatID adds users.telegram_chat_id for multi-operator-group
// routing. NULL preserves the historic primary telegram.chat_id behaviour.
func migrateTelegramChatID(d *sql.DB) error {
	if err := addColumnIfMissing(d, "users", "telegram_chat_id",
		`ALTER TABLE users ADD COLUMN telegram_chat_id INTEGER`); err != nil {
		return err
	}
	_, err := d.Exec(`CREATE INDEX IF NOT EXISTS idx_users_chat_thread_id ON users(telegram_chat_id, telegram_thread_id) WHERE telegram_thread_id IS NOT NULL`)
	return err
}

// migrateWizardSync adds five nullable columns used by the wizard sync
// feature (v0.12.0). All NULL for pre-existing rows; wizard fills them on
// the first push after deploy. Reverse-compatible: older backend versions
// ignore unknown columns (SQLite never drops on schema reload).
func migrateWizardSync(d *sql.DB) error {
	if err := addColumnIfMissing(d, "users", "ssh_host",
		`ALTER TABLE users ADD COLUMN ssh_host TEXT`); err != nil {
		return err
	}
	if err := addColumnIfMissing(d, "users", "ssh_port",
		`ALTER TABLE users ADD COLUMN ssh_port INTEGER`); err != nil {
		return err
	}
	if err := addColumnIfMissing(d, "users", "ssh_user",
		`ALTER TABLE users ADD COLUMN ssh_user TEXT`); err != nil {
		return err
	}
	if err := addColumnIfMissing(d, "users", "arch",
		`ALTER TABLE users ADD COLUMN arch TEXT`); err != nil {
		return err
	}
	return addColumnIfMissing(d, "users", "last_deployed_version",
		`ALTER TABLE users ADD COLUMN last_deployed_version TEXT`)
}

func migrateMobileRollout(d *sql.DB) error {
	if err := addColumnIfMissing(d, "users", "deploy_ring",
		`ALTER TABLE users ADD COLUMN deploy_ring TEXT`); err != nil {
		return err
	}
	if err := addColumnIfMissing(d, "users", "pending_version",
		`ALTER TABLE users ADD COLUMN pending_version TEXT`); err != nil {
		return err
	}
	return addColumnIfMissing(d, "users", "pending_since",
		`ALTER TABLE users ADD COLUMN pending_since TEXT`)
}

func migrateWizardPortableMetadata(d *sql.DB) error {
	if err := addColumnIfMissing(d, "users", "last_deploy",
		`ALTER TABLE users ADD COLUMN last_deploy TEXT`); err != nil {
		return err
	}
	if err := addColumnIfMissing(d, "users", "deploy_mode",
		`ALTER TABLE users ADD COLUMN deploy_mode TEXT`); err != nil {
		return err
	}
	if err := addColumnIfMissing(d, "users", "awgm_url",
		`ALTER TABLE users ADD COLUMN awgm_url TEXT`); err != nil {
		return err
	}
	if err := addColumnIfMissing(d, "users", "awgm_auth",
		`ALTER TABLE users ADD COLUMN awgm_auth TEXT`); err != nil {
		return err
	}
	return addColumnIfMissing(d, "users", "expected_mac",
		`ALTER TABLE users ADD COLUMN expected_mac TEXT`)
}

// migrateRouterVersionsKmodLoaded добавляет загруженную версию модуля ядра в
// снимок старых баз: CREATE TABLE IF NOT EXISTS существующую таблицу не меняет.
func migrateRouterVersionsKmodLoaded(d *sql.DB) error {
	return addColumnIfMissing(d, "router_versions", "kmod_loaded_version",
		`ALTER TABLE router_versions ADD COLUMN kmod_loaded_version TEXT NOT NULL DEFAULT ''`)
}

// migratePendingAttempts добавляет счёт попыток назначенного обновления агента
// и последнюю ошибку. Намерение обновиться живёт в базе, а команда в очереди --
// одноразовый носитель, поэтому и счёт живёт здесь: очередь в памяти умирает
// с рестартом бэкенда.
func migratePendingAttempts(d *sql.DB) error {
	if err := addColumnIfMissing(d, "users", "pending_attempts",
		`ALTER TABLE users ADD COLUMN pending_attempts INTEGER NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	if err := addColumnIfMissing(d, "users", "pending_last_error",
		`ALTER TABLE users ADD COLUMN pending_last_error TEXT`); err != nil {
		return err
	}
	return addColumnIfMissing(d, "users", "pending_allow_downgrade",
		`ALTER TABLE users ADD COLUMN pending_allow_downgrade INTEGER NOT NULL DEFAULT 0`)
}

// migrateReviveGeneration добавляет revive_intents.generation (Fix round 2,
// мандатное ревью): базы, у которых таблица уже существует со времён Task 3
// (до этой колонки), получают её через ALTER, а не теряют содержимое.
func migrateReviveGeneration(d *sql.DB) error {
	return addColumnIfMissing(d, "revive_intents", "generation",
		`ALTER TABLE revive_intents ADD COLUMN generation INTEGER NOT NULL DEFAULT 0`)
}

// migrateTunnelsInventoryOKAt -- время последнего отчёта с tunnels=ok
// (GHOST-01): экран судит по нему о призраках удалённых туннелей, не
// проходя events назад по строкам tunnels=fail.
func migrateTunnelsInventoryOKAt(d *sql.DB) error {
	return addColumnIfMissing(d, "users", "tunnels_inventory_ok_at",
		`ALTER TABLE users ADD COLUMN tunnels_inventory_ok_at TIMESTAMP`)
}

// migrateReviveNotifiedAutoError -- причина последнего отказа авто-оживления,
// о котором уже сказали админу (REV-02: одна весть на серию одинаковых).
func migrateReviveNotifiedAutoError(d *sql.DB) error {
	return addColumnIfMissing(d, "revive_intents", "notified_auto_error",
		`ALTER TABLE revive_intents ADD COLUMN notified_auto_error TEXT NOT NULL DEFAULT ''`)
}

// migrateUpdateRemindersNotifiedAt -- отметка «мягкое напоминание разослано»
// (v0.57). NULL у всех прежних строк: каждая висящая новость уйдёт один раз.
func migrateUpdateRemindersNotifiedAt(d *sql.DB) error {
	return addColumnIfMissing(d, "router_update_reminders", "notified_at",
		`ALTER TABLE router_update_reminders ADD COLUMN notified_at TIMESTAMP`)
}

// migrateLatestEventsBackfill installs the insert trigger and fills the empty
// snapshot in one write transaction. Acquire the writer lock before checking
// for existing rows so another connection cannot seed a partial snapshot.
func migrateLatestEventsBackfill(d *sql.DB) error {
	ctx := context.Background()
	conn, err := d.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	defer conn.ExecContext(ctx, `ROLLBACK`)

	var needsBackfill bool
	if err := conn.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM latest_events)
		AND EXISTS(SELECT 1 FROM events)`).Scan(&needsBackfill); err != nil {
		return err
	}
	if needsBackfill {
		if _, err := conn.ExecContext(ctx, latestEventsBackfillSQL); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, latestEventsTriggerSQL); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `COMMIT`)
	return err
}

const latestEventsTriggerSQL = `
	CREATE TRIGGER IF NOT EXISTS trg_events_latest_ai
	AFTER INSERT ON events
	BEGIN
		INSERT INTO latest_events(user_id, check_name, event_id, status, details_json, ts)
		VALUES (NEW.user_id, NEW.check_name, NEW.id, NEW.status, COALESCE(NEW.details_json, ''), NEW.ts)
		ON CONFLICT(user_id, check_name) DO UPDATE SET
			event_id = excluded.event_id,
			status = excluded.status,
			details_json = excluded.details_json,
			ts = excluded.ts
		WHERE excluded.ts > latest_events.ts
		   OR (excluded.ts = latest_events.ts AND excluded.event_id >= latest_events.event_id);
	END`

// Seek to each user and check through the event indexes, then read the last
// entry in that range. The ascending uq_events_user_check_ts also stores rowid
// (events.id), so a reverse seek resolves both timestamp and ID ties.
const latestEventsBackfillSQL = `
	WITH RECURSIVE event_users(user_id) AS (
		SELECT MIN(user_id) FROM events
		UNION ALL
		SELECT (SELECT user_id FROM events WHERE user_id > u.user_id ORDER BY user_id LIMIT 1)
		FROM event_users AS u WHERE u.user_id IS NOT NULL
	), event_checks(user_id, check_name) AS (
		SELECT u.user_id, (SELECT check_name FROM events WHERE user_id = u.user_id ORDER BY check_name LIMIT 1)
		FROM event_users AS u WHERE u.user_id IS NOT NULL
		UNION ALL
		SELECT c.user_id, (SELECT check_name FROM events
			WHERE user_id = c.user_id AND check_name > c.check_name ORDER BY check_name LIMIT 1)
		FROM event_checks AS c WHERE c.check_name IS NOT NULL
	)
	INSERT OR IGNORE INTO latest_events(user_id, check_name, event_id, status, details_json, ts)
	SELECT e.user_id, e.check_name, e.id, e.status, COALESCE(e.details_json, ''), e.ts
	FROM event_checks AS c JOIN events AS e ON e.id = (
		SELECT id FROM events WHERE user_id = c.user_id AND check_name = c.check_name
		ORDER BY ts DESC, id DESC LIMIT 1
	)
	WHERE c.check_name IS NOT NULL`

func addColumnIfMissing(d *sql.DB, table, column, alter string) error {
	var n int
	if err := d.QueryRow(
		`SELECT count(*) FROM pragma_table_info(?) WHERE name=?`, table, column).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		_, err := d.Exec(alter)
		return err
	}
	return nil
}

func (d *DB) Close() error {
	var errs []error
	if d.ro != nil && d.ro != d.db {
		if err := d.ro.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if d.db != nil {
		if err := d.db.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// SQL exposes the underlying *sql.DB for tests and ad-hoc queries.
// Production code should use the typed methods (Users(), Events(), etc.).
func (d *DB) SQL() *sql.DB { return d.db }

// Reader exposes the read-only SQLite pool (WAL concurrent readers),
// falling back to the writer connection when running in-memory.
func (d *DB) Reader() *sql.DB {
	if d.ro != nil {
		return d.ro
	}
	return d.db
}

func (d *DB) Path() string { return d.path }

// Stats reports SQLite file/WAL sizes and freelist fragmentation on the read-only pool.
func (d *DB) Stats(ctx context.Context) (DBStats, error) {
	var st DBStats
	r := d.Reader()
	if err := r.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&st.PageCount); err != nil {
		return st, fmt.Errorf("pragma page_count: %w", err)
	}
	if err := r.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&st.FreelistPages); err != nil {
		return st, fmt.Errorf("pragma freelist_count: %w", err)
	}
	if err := r.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&st.AutoVacuum); err != nil {
		return st, fmt.Errorf("pragma auto_vacuum: %w", err)
	}
	if st.PageCount > 0 {
		st.FreelistPct = float64(st.FreelistPages) * 100 / float64(st.PageCount)
	}
	if d.path != "" && d.path != ":memory:" && !strings.HasPrefix(d.path, "file::memory:") {
		if info, err := os.Stat(d.path); err == nil {
			st.SizeBytes = info.Size()
		}
		if info, err := os.Stat(d.path + "-wal"); err == nil {
			st.WALBytes = info.Size()
		}
	}
	const sizeWarnBytes = 500 << 20
	switch {
	case st.SizeBytes > sizeWarnBytes && st.FreelistPct > 30:
		st.Warn = "state.db exceeds 500 MiB and freelist exceeds 30%"
	case st.SizeBytes > sizeWarnBytes:
		st.Warn = "state.db exceeds 500 MiB"
	case st.FreelistPct > 30:
		st.Warn = "freelist exceeds 30%"
	}
	return st, nil
}

// HealthCheck verifies the database is actually readable, not merely
// connectable. PingContext only proves the connection is open; a SELECT against
// a real table also catches SQLite-corruption / disk-error classes where the
// connection is alive but every read silently fails — exactly the "listener up,
// alerts dropped" mode an external uptime probe must be able to detect. The
// users table is tiny, so this stays cheap to run on every /readyz poll.
func (d *DB) HealthCheck(ctx context.Context) error {
	var n int
	return d.Reader().QueryRowContext(ctx, "SELECT count(*) FROM users").Scan(&n)
}
