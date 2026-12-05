package db

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOpenReadOnlySeesLiveWALAndRejectsWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	writer, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err := writer.SQL().Exec(`PRAGMA wal_autocheckpoint = 0`); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if _, err := writer.Users().Insert("example", "fixture", "203.0.113.1", "awg1"); err != nil {
		t.Fatal(err)
	}
	users, err := ro.Users().GetAll()
	if err != nil || len(users) != 1 || users[0].Nickname != "example" {
		t.Fatalf("read-only users = %v, %v", users, err)
	}
	if _, err := ro.SQL().Exec(`PRAGMA query_only = 0`); err != nil {
		t.Fatal(err)
	}
	if _, err := ro.SQL().Exec(`DELETE FROM users`); err == nil {
		t.Fatal("UPDATE succeeded on a read-only database")
	}
}

func TestOpenReadOnlyEscapesPathAndLeavesSchemaUntouched(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	writer, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_, dropErr := writer.SQL().Exec(`DROP TABLE latest_events`)
	closeErr := writer.Close()
	if dropErr != nil || closeErr != nil {
		t.Fatalf("prepare older schema: %v / %v", dropErr, closeErr)
	}
	newPath := filepath.Join(dir, "state # 100%.db")
	if err := os.Rename(path, newPath); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReadOnly(newPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	var rows int
	if err := ro.Reader().QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE name = 'latest_events'`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("diagnostic modified schema: rows=%d err=%v", rows, err)
	}
}
