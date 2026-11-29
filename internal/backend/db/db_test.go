package db

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOpenAppliesMigrations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer d.Close()

	for _, table := range []string{"users", "events", "incident_state", "daily_soft_flaps"} {
		var name string
		err := d.SQL().QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&name)
		if err != nil {
			t.Fatalf("table %s missing: %v", table, err)
		}
	}
}

func TestOpenIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	d, err = Open(path)
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	d.Close()
}

// SEC-01: state.db хранит токены и зашифрованные секреты, а
// docs/security-secrets-at-rest.md обещает 0600. Под umask 022 SQLite создаёт
// файл (и WAL/SHM) с 0644 — Open обязан ужать права сам, и для свежей базы,
// и для уже существующей с широкими правами.
func TestOpenRestrictsFilePermissions(t *testing.T) {
	assertPrivate := func(t *testing.T, files ...string) {
		t.Helper()
		for _, f := range files {
			info, err := os.Stat(f)
			if err != nil {
				if os.IsNotExist(err) {
					continue // sidecar-файлы WAL/SHM могут ещё не появиться
				}
				t.Fatalf("stat %s: %v", f, err)
			}
			if got := info.Mode().Perm(); got != 0o600 {
				t.Errorf("%s: mode %04o, want 0600", f, got)
			}
		}
	}

	path := filepath.Join(t.TempDir(), "test.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// Запись гарантирует появление -wal/-shm до проверки.
	if _, err := d.SQL().Exec(`INSERT INTO users (nickname, token_hash, expected_exit_ip, awg_iface) VALUES ('perm', 'h', '198.51.100.1', 'awg0')`); err != nil {
		t.Fatal(err)
	}
	assertPrivate(t, path, path+"-wal", path+"-shm")
	d.Close()

	// Существующая база с широкими правами ужимается при повторном Open.
	for _, f := range []string{path, path + "-wal", path + "-shm"} {
		if _, err := os.Stat(f); err == nil {
			if err := os.Chmod(f, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	d, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer d.Close()
	assertPrivate(t, path, path+"-wal", path+"-shm")
}

func TestOpenRestrictsPermissionsBeforeReadingInvalidDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "invalid.db")
	if err := os.WriteFile(path, []byte("invalid SQLite database"), 0o644); err != nil {
		t.Fatal(err)
	}
	if d, err := Open(path); err == nil {
		_ = d.Close()
		t.Fatal("opened invalid database")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("mode = %04o, want 0600 even when opening fails", got)
	}
}

func TestMigrateAckedAddsColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	var n int
	err = d.SQL().QueryRow(`SELECT count(*) FROM pragma_table_info('incident_state') WHERE name='acked'`).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("expected acked column, got count=%d", n)
	}
}

func TestMigrateTGStateTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	var name string
	err = d.SQL().QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='tg_state'`).Scan(&name)
	if err != nil {
		t.Fatalf("tg_state table missing: %v", err)
	}
}

// Fix round 2 (мандатное ревью): фехтование записей revive_intents по
// поколению нуждается в колонке generation. Фреш-база получает её через
// CREATE TABLE; эта проверка -- что addColumnIfMissing тоже отработал.
func TestMigrateReviveGenerationAddsColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	var notNull int
	var dflt string
	if err := d.SQL().QueryRow(
		`SELECT "notnull", dflt_value FROM pragma_table_info('revive_intents') WHERE name='generation'`,
	).Scan(&notNull, &dflt); err != nil {
		t.Fatalf("нет колонки generation: %v", err)
	}
	if notNull != 1 || dflt != "0" {
		t.Fatalf("generation: notnull=%d default=%q, ждали NOT NULL DEFAULT 0", notNull, dflt)
	}
}

// (d) Fix round 2, мандатное ревью: миграция обязана добавить колонку к УЖЕ
// СУЩЕСТВУЮЩИМ строкам старой базы (revive_intents была создана в Task 3, до
// этой колонки) -- собираем такую базу руками, минуя embed-схему, и
// проверяем, что Open() не теряет данные и проставляет generation=0.
func TestMigrateReviveGenerationPreservesExistingRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`
CREATE TABLE users (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    nickname TEXT UNIQUE NOT NULL,
    token_hash TEXT NOT NULL,
    expected_exit_ip TEXT NOT NULL,
    awg_iface TEXT NOT NULL,
    telegram_thread_id INTEGER,
    telegram_chat_id INTEGER,
    telegram_user_id INTEGER,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_seen_at TIMESTAMP
);
CREATE TABLE revive_intents (
    user_id          INTEGER   PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    target_version   TEXT      NOT NULL DEFAULT '',
    status           TEXT      NOT NULL CHECK (status IN ('waiting','running','done','failed','cancelled','expired')),
    created_at       TIMESTAMP NOT NULL,
    updated_at       TIMESTAMP NOT NULL,
    expires_at       TIMESTAMP NOT NULL,
    attempts         INTEGER   NOT NULL DEFAULT 0,
    last_error       TEXT      NOT NULL DEFAULT '',
    last_probe_at    TIMESTAMP,
    last_probe_state TEXT      NOT NULL DEFAULT '',
    reachable_since  TIMESTAMP,
    reachable_probes INTEGER   NOT NULL DEFAULT 0,
    requested_by     INTEGER   NOT NULL DEFAULT 0
);
INSERT INTO users (id, nickname, token_hash, expected_exit_ip, awg_iface) VALUES (1, 'bronya', 'hash', '198.51.100.1', 'awg0');
INSERT INTO revive_intents (user_id, status, created_at, updated_at, expires_at, attempts, requested_by)
VALUES (1, 'waiting', '2026-09-01T00:00:00Z', '2026-09-01T00:00:00Z', '2026-10-01T00:00:00Z', 2, 42);
`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	d, err := Open(path)
	if err != nil {
		t.Fatalf("open старой базы: %v", err)
	}
	defer d.Close()

	in, err := d.Revive().Get(1)
	if err != nil || in == nil {
		t.Fatalf("строка не пережила миграцию: %+v %v", in, err)
	}
	if in.Status != ReviveWaiting || in.Attempts != 2 || in.RequestedBy != 42 {
		t.Fatalf("данные старой строки обязаны сохраниться: %+v", in)
	}
	if in.Generation != 0 {
		t.Fatalf("у старой строки generation обязан стать 0 по умолчанию: %+v", in)
	}
}

// v0.57: старая база без notified_at получает колонку, строки на месте, и
// каждая уже висящая новость -- к рассылке (один раз).
func TestMigrateUpdateRemindersNotifiedAt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`
CREATE TABLE users (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    nickname TEXT UNIQUE NOT NULL,
    token_hash TEXT NOT NULL,
    expected_exit_ip TEXT NOT NULL,
    awg_iface TEXT NOT NULL,
    telegram_thread_id INTEGER,
    telegram_chat_id INTEGER,
    telegram_user_id INTEGER,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_seen_at TIMESTAMP
);
CREATE TABLE router_update_reminders (
    user_id       INTEGER   NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    component     TEXT      NOT NULL,
    version       TEXT      NOT NULL,
    first_seen_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    shown_at      TIMESTAMP,
    snoozed_until TIMESTAMP,
    dismissed_at  TIMESTAMP,
    PRIMARY KEY (user_id, component, version)
);
INSERT INTO users (id, nickname, token_hash, expected_exit_ip, awg_iface) VALUES (1, 'bronya', 'hash', '198.51.100.1', 'awg0');
INSERT INTO router_update_reminders (user_id, component, version, first_seen_at) VALUES (1, 'awgmgr', '2.20.0', '2026-10-01T00:00:00Z');
`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	d, err := Open(path)
	if err != nil {
		t.Fatalf("open старой базы: %v", err)
	}
	defer d.Close()
	got, err := d.UpdateReminders().PendingNotify(1, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Version != "2.20.0" || got[0].NotifiedAt != nil {
		t.Fatalf("после миграции к рассылке %+v", got)
	}
}

func TestOpenSetsIncrementalAutoVacuumAndDropsRedundantIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fresh.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("open fresh db: %v", err)
	}
	var autoVacuum int
	if err := d.SQL().QueryRow(`PRAGMA auto_vacuum`).Scan(&autoVacuum); err != nil {
		d.Close()
		t.Fatalf("pragma auto_vacuum: %v", err)
	}
	if autoVacuum != 2 {
		d.Close()
		t.Fatalf("auto_vacuum = %d, want 2 (INCREMENTAL)", autoVacuum)
	}
	if _, err := d.SQL().Exec(`CREATE INDEX idx_events_user_check_ts ON events(user_id, check_name, ts DESC)`); err != nil {
		d.Close()
		t.Fatalf("seed legacy index: %v", err)
	}
	d.Close()

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer reopened.Close()
	var idxCount int
	if err := reopened.SQL().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_events_user_check_ts'`).Scan(&idxCount); err != nil {
		t.Fatalf("query index: %v", err)
	}
	if idxCount != 0 {
		t.Fatalf("idx_events_user_check_ts still present (%d)", idxCount)
	}
}

func TestReaderPoolAndDBStats(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ro.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer d.Close()

	if d.Reader() == d.SQL() {
		t.Fatal("expected distinct read-only pool for file-backed DB")
	}
	// Verify read-only pool rejects writes (query_only / mode=ro) while allowing concurrent reads.
	if _, err := d.Reader().Exec(`INSERT INTO users (nickname, token_hash, expected_exit_ip, awg_iface) VALUES ('ro-fail', 'h', '198.51.100.1', 'awg0')`); err == nil {
		t.Fatal("expected read-only pool to reject write")
	}
	uid, err := d.Users().Insert("r1", "tok", "198.51.100.2", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := d.Events().Insert(uid, "dns", "ok", "{}", now); err != nil {
		t.Fatal(err)
	}
	ev, ok, err := d.Events().LatestEvent(uid, "dns")
	if err != nil || !ok || ev.Status != "ok" {
		t.Fatalf("LatestEvent via Reader(): ok=%v ev=%+v err=%v", ok, ev, err)
	}

	st, err := d.Stats(context.Background())
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if st.SizeBytes <= 0 || st.PageCount <= 0 || st.AutoVacuum != 2 {
		t.Fatalf("unexpected DBStats: %+v", st)
	}
}
