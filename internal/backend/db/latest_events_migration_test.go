package db

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLatestEventsBackfillSeeksEventGroups(t *testing.T) {
	d := newTestDB(t)
	rows, err := d.SQL().Query(`EXPLAIN QUERY PLAN ` + latestEventsBackfillSQL)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(details, "\n")
	if strings.Contains(plan, "USE TEMP B-TREE") || strings.Contains(plan, "SCAN events") {
		t.Fatalf("backfill sorts or scans event history:\n%s", plan)
	}
	for _, seek := range []string{
		"USING COVERING INDEX idx_events_user_ts (user_id>?)",
		"USING COVERING INDEX uq_events_user_check_ts (user_id=? AND check_name>?)",
		"USING COVERING INDEX uq_events_user_check_ts (user_id=? AND check_name=?)",
	} {
		if !strings.Contains(plan, seek) {
			t.Errorf("backfill is missing %q:\n%s", seek, plan)
		}
	}
	t.Logf("SQLite query plan:\n%s", plan)
}

func TestOpenBackfillsLegacyEventsAndPreservesRetainedSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.SQL().Exec(`
		DROP TRIGGER trg_events_latest_ai;
		DROP TABLE latest_events;
		INSERT INTO users (id, nickname, token_hash, expected_exit_ip, awg_iface) VALUES
			(1, 'first', 'token1', '198.51.100.1', 'awg0'),
			(4, 'second', 'token4', '198.51.100.4', 'awg0'),
			(5, 'no-events', 'token5', '198.51.100.5', 'awg0');
		INSERT INTO events (id, user_id, check_name, status, details_json, ts) VALUES
			(1, 1, 'dns', 'fail', '{}', '2026-03-05T05:30:00Z'),
			(2, 1, 'dns', 'ok', '{"age":"old"}', '2026-03-05T05:00:00Z'),
			(3, 1, '', 'empty-check', NULL, '2026-03-05T05:00:00Z'),
			(4, 4, 'dns', 'ok', '{"value":4}', '2026-03-05T05:00:00Z'),
			(5, 4, 'проверка', 'ok', NULL, '2026-03-05T05:00:00Z')`)
	closeErr := d.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("seed legacy database: exec=%v, close=%v", err, closeErr)
	}

	d, err = Open(path)
	if err != nil {
		t.Fatalf("upgrade legacy database: %v", err)
	}
	pruneErr := func() error {
		defer d.Close()
		assertLatestEventsSnapshot(t, d, []latestEventSnapshot{
			{1, "", 3, "empty-check", "", "2026-03-05T05:00:00Z"},
			{1, "dns", 1, "fail", "{}", "2026-03-05T05:30:00Z"},
			{4, "dns", 4, "ok", `{"value":4}`, "2026-03-05T05:00:00Z"},
			{4, "проверка", 5, "ok", "", "2026-03-05T05:00:00Z"},
		})
		_, err := d.SQL().Exec(`
			INSERT INTO events (id, user_id, check_name, status, details_json, ts)
			VALUES (6, 1, 'dns', 'recovered', '{}', '2026-03-05T06:00:00Z');
			DELETE FROM events WHERE id <> 2`)
		return err
	}()
	if pruneErr != nil {
		t.Fatal(pruneErr)
	}
	d, err = Open(path)
	if err != nil {
		t.Fatalf("reopen upgraded database: %v", err)
	}
	defer d.Close()
	assertLatestEventsSnapshot(t, d, []latestEventSnapshot{
		{1, "", 3, "empty-check", "", "2026-03-05T05:00:00Z"},
		{1, "dns", 6, "recovered", "{}", "2026-03-05T06:00:00Z"},
		{4, "dns", 4, "ok", `{"value":4}`, "2026-03-05T05:00:00Z"},
		{4, "проверка", 5, "ok", "", "2026-03-05T05:00:00Z"},
	})
}

func TestLatestEventsBackfillBreaksTimestampTiesByDescendingID(t *testing.T) {
	d := newTestDB(t)
	// Current schemas reject duplicate timestamps. A non-unique historical
	// fixture exercises the SQL tie-breaker independently of deduplication.
	if _, err := d.SQL().Exec(`
		DROP TRIGGER trg_events_latest_ai;
		DROP INDEX uq_events_user_check_ts;
		CREATE INDEX idx_events_user_check_history ON events(user_id, check_name, ts);
		INSERT INTO users (id, nickname, token_hash, expected_exit_ip, awg_iface)
		VALUES (1, 'first', 'token', '198.51.100.1', 'awg0');
		INSERT INTO events (id, user_id, check_name, status, details_json, ts) VALUES
			(1, 1, 'dns', 'older-id', NULL, '2026-03-05T05:00:00Z'),
			(7, 1, 'dns', 'newer-id', NULL, '2026-03-05T05:00:00Z'),
			(9, 1, 'dns', 'older-ts', NULL, '2026-03-05T04:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if err := migrateLatestEventsBackfill(d.SQL()); err != nil {
		t.Fatal(err)
	}
	assertLatestEventsSnapshot(t, d, []latestEventSnapshot{
		{1, "dns", 7, "newer-id", "", "2026-03-05T05:00:00Z"},
	})
}

func TestOpenBackfillRollsBackTriggerOnFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.SQL().Exec(`
		DROP TRIGGER trg_events_latest_ai;
		PRAGMA foreign_keys = OFF;
		INSERT INTO users (id, nickname, token_hash, expected_exit_ip, awg_iface)
		VALUES (1, 'first', 'token', '198.51.100.1', 'awg0');
		INSERT INTO events (id, user_id, check_name, status, ts) VALUES
			(1, 1, 'dns', 'ok', '2026-03-05T05:00:00Z'),
			(2, 2, 'dns', 'orphan', '2026-03-05T05:00:00Z')`)
	closeErr := d.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("seed legacy database: exec=%v, close=%v", err, closeErr)
	}

	failed, err := Open(path)
	if err == nil {
		failed.Close()
		t.Fatal("backfill accepted an orphan event")
	}
	if !strings.Contains(err.Error(), "FOREIGN KEY constraint failed") {
		t.Fatalf("upgrade failed for an unexpected reason: %v", err)
	}
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var triggers, snapshotRows int
	if err := raw.QueryRow(`SELECT
		(SELECT count(*) FROM sqlite_schema WHERE name = 'trg_events_latest_ai'),
		(SELECT count(*) FROM latest_events)`).Scan(&triggers, &snapshotRows); err != nil {
		t.Fatal(err)
	}
	if triggers != 0 || snapshotRows != 0 {
		t.Fatalf("failed backfill left trigger count %d and snapshot row count %d", triggers, snapshotRows)
	}
	if _, err := raw.Exec(`DELETE FROM events WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	d, err = Open(path)
	if err != nil {
		t.Fatalf("retry after repairing legacy database: %v", err)
	}
	defer d.Close()
	assertLatestEventsSnapshot(t, d, []latestEventSnapshot{
		{1, "dns", 1, "ok", "", "2026-03-05T05:00:00Z"},
	})
}

type latestEventSnapshot struct {
	userID      int64
	checkName   string
	eventID     int64
	status      string
	detailsJSON string
	ts          string
}

func assertLatestEventsSnapshot(t *testing.T, d *DB, want []latestEventSnapshot) {
	t.Helper()
	rows, err := d.SQL().Query(`SELECT user_id, check_name, event_id, status, details_json, ts FROM latest_events ORDER BY user_id, check_name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []latestEventSnapshot
	for rows.Next() {
		var row latestEventSnapshot
		if err := rows.Scan(&row.userID, &row.checkName, &row.eventID, &row.status, &row.detailsJSON, &row.ts); err != nil {
			t.Fatal(err)
		}
		got = append(got, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("latest events = %+v, want %+v", got, want)
	}
}

func BenchmarkLatestEventsBackfill(b *testing.B) {
	d, err := Open(filepath.Join(b.TempDir(), "history.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer d.Close()
	const oldBackfillSQL = `
		INSERT OR IGNORE INTO latest_events(user_id, check_name, event_id, status, details_json, ts)
		SELECT user_id, check_name, id, status, COALESCE(details_json, ''), ts FROM (
			SELECT id, user_id, check_name, status, details_json, ts,
			       ROW_NUMBER() OVER (PARTITION BY user_id, check_name ORDER BY ts DESC, id DESC) AS rn
			FROM events
		) WHERE rn = 1`
	const eventCount = 1 << 20 // 32 routers, 16 checks, 2,048 events per check
	if _, err := d.SQL().Exec(`
		DROP TRIGGER trg_events_latest_ai;
		WITH RECURSIVE seq(n) AS (VALUES(0) UNION ALL SELECT n+1 FROM seq WHERE n<31)
		INSERT INTO users (id, nickname, token_hash, expected_exit_ip, awg_iface)
		SELECT n+1, 'user'||n, 'token'||n, '198.51.100.1', 'awg0' FROM seq;
		WITH RECURSIVE seq(n) AS (VALUES(0) UNION ALL SELECT n+1 FROM seq WHERE n+1<?)
		INSERT INTO events (user_id, check_name, status, details_json, ts)
		SELECT 1+n%32, printf('check_%02d', (n/32)%16), CASE WHEN n%7=0 THEN 'fail' ELSE 'ok' END,
		       CASE WHEN n%11<>0 THEN json_object('value', n, 'details', printf('%080d', n)) END,
		       datetime('2026-03-05', (n/512)||' seconds')
		FROM seq`, eventCount); err != nil {
		b.Fatal(err)
	}
	if _, err := d.SQL().Exec(oldBackfillSQL + `;
		CREATE TEMP TABLE expected_latest AS SELECT * FROM latest_events;
		DELETE FROM latest_events;` + latestEventsBackfillSQL); err != nil {
		b.Fatal(err)
	}
	var expectedRows, differences int
	if err := d.SQL().QueryRow(`SELECT (SELECT count(*) FROM expected_latest),
		(SELECT count(*) FROM (SELECT * FROM expected_latest EXCEPT SELECT * FROM latest_events)) +
		(SELECT count(*) FROM (SELECT * FROM latest_events EXCEPT SELECT * FROM expected_latest))`).Scan(&expectedRows, &differences); err != nil {
		b.Fatal(err)
	}
	if expectedRows != 32*16 || differences != 0 {
		b.Fatalf("benchmark expected rows=%d, differences between statements=%d", expectedRows, differences)
	}
	b.Logf("verified all %d snapshot rows against ROW_NUMBER() across %d events", expectedRows, eventCount)

	for _, variant := range []struct{ name, query string }{
		{"window_sort", oldBackfillSQL},
		{"index_seeks", latestEventsBackfillSQL},
	} {
		b.Run(variant.name, func(b *testing.B) {
			for b.Loop() {
				b.StopTimer()
				if _, err := d.SQL().Exec(`DELETE FROM latest_events`); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				if _, err := d.SQL().Exec(variant.query); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
