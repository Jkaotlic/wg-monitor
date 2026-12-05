package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/internal/backup"
)

type doctorOpts struct {
	DBPath    string
	BackupDir string
	Now       func() time.Time
}

func cmdDoctor(args []string) {
	if err := runDoctorCommand(args, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "doctor:", err)
		os.Exit(1)
	}
}

func runDoctorCommand(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts doctorOpts
	fs.StringVar(&opts.DBPath, "db", "/var/lib/wg-monitor/state.db", "path to SQLite DB")
	fs.StringVar(&opts.BackupDir, "backup-dir", "", "optional directory containing backup-status.json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return runDoctor(opts, out)
}

func runDoctor(opts doctorOpts, out io.Writer) error {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	ctx := context.Background()
	fails := 0
	line := func(level, label, detail string) {
		if level == "FAIL" {
			fails++
		}
		fmt.Fprintf(out, "[%s] %s: %s\n", level, label, detail)
	}

	info, err := os.Stat(opts.DBPath)
	if err != nil {
		line("FAIL", "db_file", err.Error())
		return fmt.Errorf("%d check(s) failed", fails)
	}
	if !info.Mode().IsRegular() {
		line("FAIL", "db_file", "not a regular file")
		return fmt.Errorf("%d check(s) failed", fails)
	}
	if runtime.GOOS != "windows" {
		perm := info.Mode().Perm()
		if perm == 0o600 {
			line("OK", "db_perms", "0600")
		} else {
			line("WARN", "db_perms", fmt.Sprintf("mode %04o (want 0600)", perm))
		}
	} else {
		line("OK", "db_perms", fmt.Sprintf("skipped on %s", runtime.GOOS))
	}

	d, err := db.OpenReadOnly(opts.DBPath)
	if err != nil {
		line("FAIL", "db_open", err.Error())
		return fmt.Errorf("%d check(s) failed", fails)
	}
	defer d.Close()

	var qc string
	if err := d.Reader().QueryRowContext(ctx, `PRAGMA quick_check`).Scan(&qc); err != nil {
		line("FAIL", "sqlite_quick_check", err.Error())
	} else if qc != "ok" {
		line("FAIL", "sqlite_quick_check", qc)
	} else {
		line("OK", "sqlite_quick_check", "ok")
	}

	st, err := d.Stats(ctx)
	if err != nil {
		line("FAIL", "db_stats", err.Error())
	} else {
		detail := fmt.Sprintf("size=%dB wal=%dB pages=%d freelist=%.1f%% auto_vacuum=%d",
			st.SizeBytes, st.WALBytes, st.PageCount, st.FreelistPct, st.AutoVacuum)
		if st.Warn != "" {
			line("WARN", "db_stats", detail+" ("+st.Warn+")")
		} else {
			line("OK", "db_stats", detail)
		}
	}

	var usersCount, eventsCount, latestCount int64
	if err := d.Reader().QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&usersCount); err != nil {
		line("FAIL", "db_counts", fmt.Sprintf("users: %v", err))
	} else if err := d.Reader().QueryRowContext(ctx, `SELECT count(*) FROM events`).Scan(&eventsCount); err != nil {
		line("FAIL", "db_counts", fmt.Sprintf("events: %v", err))
	} else if err := d.Reader().QueryRowContext(ctx, `SELECT count(*) FROM latest_events`).Scan(&latestCount); err != nil {
		line("FAIL", "db_counts", fmt.Sprintf("latest_events: %v", err))
	} else {
		line("OK", "db_counts", fmt.Sprintf("users=%d events=%d latest_events=%d", usersCount, eventsCount, latestCount))
	}

	statusPath := ""
	explicitBackup := opts.BackupDir != ""
	if explicitBackup {
		statusPath = filepath.Join(opts.BackupDir, backup.StatusFileName)
	} else {
		candidate := backup.StatusPath(opts.DBPath)
		if _, err := os.Stat(candidate); err == nil {
			statusPath = candidate
		}
	}
	if statusPath != "" {
		checkBackupStatus(opts.Now(), statusPath, line)
	}

	if fails > 0 {
		return fmt.Errorf("%d check(s) failed", fails)
	}
	return nil
}

func checkBackupStatus(now time.Time, statusPath string, line func(level, label, detail string)) {
	bs, err := backup.LoadStatus(statusPath)
	if err != nil {
		line("WARN", "backup_status", err.Error())
		return
	}
	if bs.Verify.LastRunAt == "" {
		line("WARN", "backup_verify", "verify has never run")
	} else if !bs.Verify.OK {
		line("FAIL", "backup_verify", fmt.Sprintf("last_run=%s err=%s", bs.Verify.LastRunAt, bs.Verify.Error))
	} else if at, err := time.Parse(time.RFC3339, bs.Verify.LastRunAt); err == nil && now.Sub(at) > 48*time.Hour {
		line("WARN", "backup_verify", fmt.Sprintf("stale last_run=%s routers=%d", bs.Verify.LastRunAt, bs.Verify.Routers))
	} else {
		line("OK", "backup_verify", fmt.Sprintf("last_run=%s routers=%d", bs.Verify.LastRunAt, bs.Verify.Routers))
	}
	if bs.Small.LastRunAt == "" {
		line("WARN", "backup_small", "small backup has never run")
	} else if !bs.Small.OK {
		line("FAIL", "backup_small", fmt.Sprintf("last_run=%s err=%s", bs.Small.LastRunAt, bs.Small.Error))
	} else {
		line("OK", "backup_small", fmt.Sprintf("last_ok=%s size=%dB", bs.Small.LastOKAt, bs.Small.SizeBytes))
	}
}
