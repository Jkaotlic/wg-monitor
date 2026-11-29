package main

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInspectRestoreBackupReadsManifestAndAgents(t *testing.T) {
	archive := writeRestoreBackupArchive(t, map[string]string{
		"state.db":     "sqlite bytes",
		"backend.yaml": validRestoreBackendYAML(),
		"manifest.txt": "name=wg-monitor-backup\ncreated_utc=20260522T055443Z\nbackend_version=v0.13.0-rc15\nhost=old-vps\n",
		"agents.csv":   "nickname,kind,last_seen_at,last_deployed_version\nclient-a,static,2026-05-22T05:00:00Z,v0.13.0-rc15\n",
	})

	backup, cleanup, err := InspectRestoreBackup(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	if got := backup.Manifest["created_utc"]; got != "20260522T055443Z" {
		t.Fatalf("created_utc=%q", got)
	}
	if len(backup.Agents) != 1 || backup.Agents[0].Nickname != "client-a" {
		t.Fatalf("agents not parsed: %#v", backup.Agents)
	}
	if _, err := os.Stat(backup.StateDBPath); err != nil {
		t.Fatalf("state.db not extracted: %v", err)
	}
	preview := RenderRestoreBackupPreview(backup)
	for _, want := range []string{"20260522T055443Z", "old-vps", "v0.13.0-rc15", "agents: 1"} {
		if !strings.Contains(preview, want) {
			t.Fatalf("preview missing %q:\n%s", want, preview)
		}
	}
}

// SEC-03: основные члены архива раньше распаковывались без лимита -- архив с
// раздутым state.db съедал диск во временном каталоге. У каждого члена свой
// потолок, плюс общий на всю распаковку. Лимиты -- переменные пакета (как
// releaseDownloadBase), чтобы тест мог их ужать, не записывая гигабайты.
func TestInspectRestoreBackupRejectsOversizedStateDB(t *testing.T) {
	old := restoreMemberLimits["state.db"]
	restoreMemberLimits["state.db"] = 4
	t.Cleanup(func() { restoreMemberLimits["state.db"] = old })

	archive := writeRestoreBackupArchive(t, map[string]string{
		"state.db":     "sqlite bytes",
		"backend.yaml": validRestoreBackendYAML(),
		"manifest.txt": "name=wg-monitor-backup\n",
	})

	_, cleanup, err := InspectRestoreBackup(archive)
	if cleanup != nil {
		defer cleanup()
	}
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("want oversized member error, got %v", err)
	}
}

func TestRestoreLimitsSupportMultigigabyteStateDB(t *testing.T) {
	if got := restoreMemberLimits["state.db"]; got < 32<<30 {
		t.Fatalf("restoreMemberLimits[state.db] = %d, want >= 32 GiB", got)
	}
	if maxRestoreTotalBytes < 34<<30 {
		t.Fatalf("maxRestoreTotalBytes = %d, want >= 34 GiB", maxRestoreTotalBytes)
	}
}

func TestStepUploadLocalFileStreamsWithoutLoadingFullBuffer(t *testing.T) {
	f := &fakeStreamingRemote{}
	local := filepath.Join(t.TempDir(), "state.db")
	want := "streamed-sqlite-bytes"
	if err := os.WriteFile(local, []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := stepUploadLocalFile(f, "/tmp/staging/state.db", local, "600"); err != nil {
		t.Fatalf("stepUploadLocalFile: %v", err)
	}
	if f.streamedPath != "/tmp/staging/state.db" || f.streamedBody != want || f.streamedSize != int64(len(want)) {
		t.Fatalf("streamed = (%q, %q, %d), want want-match", f.streamedPath, f.streamedBody, f.streamedSize)
	}
}

type fakeStreamingRemote struct {
	streamedPath string
	streamedBody string
	streamedSize int64
}

func (f *fakeStreamingRemote) Run(string) (string, string, int, error)   { return "", "", 1, nil }
func (f *fakeStreamingRemote) MustRun(string) (string, error)            { return "", nil }
func (f *fakeStreamingRemote) UploadSFTPMode(string, []byte, string) error {
	return errors.New("byte slice UploadSFTPMode must not be called when reader uploader is implemented")
}
func (f *fakeStreamingRemote) UploadSFTPReader(remotePath string, r io.Reader, totalBytes int64, mode string) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	f.streamedPath = remotePath
	f.streamedBody = string(b)
	f.streamedSize = totalBytes
	return nil
}

func TestInspectRestoreBackupRejectsOversizedBackendYAML(t *testing.T) {
	archive := writeRestoreBackupArchive(t, map[string]string{
		"state.db":     "sqlite bytes",
		"backend.yaml": strings.Repeat("#\n", (1<<20)/2+1),
		"manifest.txt": "name=wg-monitor-backup\n",
	})

	_, cleanup, err := InspectRestoreBackup(archive)
	if cleanup != nil {
		defer cleanup()
	}
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("want oversized backend.yaml error, got %v", err)
	}
}

func TestInspectRestoreBackupRejectsOversizedTotal(t *testing.T) {
	old := maxRestoreTotalBytes
	maxRestoreTotalBytes = 256
	t.Cleanup(func() { maxRestoreTotalBytes = old })

	archive := writeRestoreBackupArchive(t, map[string]string{
		"state.db":     strings.Repeat("s", 200),
		"backend.yaml": validRestoreBackendYAML(),
		"manifest.txt": "name=wg-monitor-backup\n",
	})

	_, cleanup, err := InspectRestoreBackup(archive)
	if cleanup != nil {
		defer cleanup()
	}
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("want total limit error, got %v", err)
	}
}

func TestInspectRestoreBackupRejectsTraversal(t *testing.T) {
	archive := writeRestoreBackupArchive(t, map[string]string{
		"state.db":      "sqlite bytes",
		"backend.yaml":  "telegram:\n",
		"manifest.txt":  "name=wg-monitor-backup\n",
		"../escape.txt": "nope",
	})

	_, cleanup, err := InspectRestoreBackup(archive)
	if cleanup != nil {
		defer cleanup()
	}
	if err == nil || !strings.Contains(err.Error(), "suspect path") {
		t.Fatalf("want traversal error, got %v", err)
	}
}

func TestInspectRestoreBackupRejectsNestedRestoreMembers(t *testing.T) {
	archive := writeRestoreBackupArchive(t, map[string]string{
		"nested/state.db": "sqlite bytes",
		"backend.yaml":    validRestoreBackendYAML(),
		"manifest.txt":    "name=wg-monitor-backup\n",
	})

	_, cleanup, err := InspectRestoreBackup(archive)
	if cleanup != nil {
		defer cleanup()
	}
	if err == nil || !strings.Contains(err.Error(), "unexpected restore member") {
		t.Fatalf("want nested member error, got %v", err)
	}
}

func TestInspectRestoreBackupRejectsDuplicateRestoreMembers(t *testing.T) {
	archive := writeRestoreBackupArchiveEntries(t, []restoreArchiveEntry{
		{name: "state.db", body: "sqlite bytes"},
		{name: "backend.yaml", body: validRestoreBackendYAML()},
		{name: "manifest.txt", body: "name=wg-monitor-backup\n"},
		{name: "state.db", body: "replacement bytes"},
	})

	_, cleanup, err := InspectRestoreBackup(archive)
	if cleanup != nil {
		defer cleanup()
	}
	if err == nil || !strings.Contains(err.Error(), "duplicate restore member") {
		t.Fatalf("want duplicate member error, got %v", err)
	}
}

func TestInspectRestoreBackupRejectsInvalidBackendYAML(t *testing.T) {
	archive := writeRestoreBackupArchive(t, map[string]string{
		"state.db":     "sqlite bytes",
		"backend.yaml": "telegram:\n  chat_id: [broken\n",
		"manifest.txt": "name=wg-monitor-backup\n",
	})

	_, cleanup, err := InspectRestoreBackup(archive)
	if cleanup != nil {
		defer cleanup()
	}
	if err == nil || !strings.Contains(err.Error(), "backend.yaml") {
		t.Fatalf("want backend.yaml validation error, got %v", err)
	}
}

func TestInspectRestoreBackupRejectsEmptyBackendYAML(t *testing.T) {
	archive := writeRestoreBackupArchive(t, map[string]string{
		"state.db":     "sqlite bytes",
		"backend.yaml": "\n# empty config\n",
		"manifest.txt": "name=wg-monitor-backup\n",
	})

	_, cleanup, err := InspectRestoreBackup(archive)
	if cleanup != nil {
		defer cleanup()
	}
	if err == nil || !strings.Contains(err.Error(), "backend.yaml") {
		t.Fatalf("want backend.yaml validation error, got %v", err)
	}
}

func TestInspectRestoreBackupRejectsIncompleteBackendYAML(t *testing.T) {
	archive := writeRestoreBackupArchive(t, map[string]string{
		"state.db":     "sqlite bytes",
		"backend.yaml": "telegram:\n  admin_user_id: 42\n",
		"manifest.txt": "name=wg-monitor-backup\n",
	})

	_, cleanup, err := InspectRestoreBackup(archive)
	if cleanup != nil {
		defer cleanup()
	}
	if err == nil || !strings.Contains(err.Error(), "db_path") {
		t.Fatalf("want backend.yaml required-field error, got %v", err)
	}
}

func TestInspectRestoreBackupRejectsUnsupportedDBPath(t *testing.T) {
	archive := writeRestoreBackupArchive(t, map[string]string{
		"state.db": "sqlite bytes",
		"backend.yaml": `db_path: /custom/state.db
telegram:
  bot_token_file: /etc/wg-monitor/bot-token.txt
  chat_id: -100123
  admin_user_id: 42
`,
		"manifest.txt": "name=wg-monitor-backup\n",
	})

	_, cleanup, err := InspectRestoreBackup(archive)
	if cleanup != nil {
		defer cleanup()
	}
	if err == nil || !strings.Contains(err.Error(), "db_path") {
		t.Fatalf("want db_path validation error, got %v", err)
	}
}

func TestInspectRestoreBackupRejectsUnsupportedBotTokenPath(t *testing.T) {
	archive := writeRestoreBackupArchive(t, map[string]string{
		"state.db": "sqlite bytes",
		"backend.yaml": `db_path: /var/lib/wg-monitor/state.db
telegram:
  bot_token_file: /custom/bot-token.txt
  chat_id: -100123
  admin_user_id: 42
wizard:
  token_file: /etc/wg-monitor/wizard-token.txt
`,
		"manifest.txt": "name=wg-monitor-backup\n",
	})

	_, cleanup, err := InspectRestoreBackup(archive)
	if cleanup != nil {
		defer cleanup()
	}
	if err == nil || !strings.Contains(err.Error(), "telegram.bot_token_file") {
		t.Fatalf("want bot token path validation error, got %v", err)
	}
}

func TestInspectRestoreBackupRejectsMissingWizardTokenPath(t *testing.T) {
	archive := writeRestoreBackupArchive(t, map[string]string{
		"state.db": "sqlite bytes",
		"backend.yaml": `db_path: /var/lib/wg-monitor/state.db
telegram:
  bot_token_file: /etc/wg-monitor/bot-token.txt
  chat_id: -100123
  admin_user_id: 42
`,
		"manifest.txt": "name=wg-monitor-backup\n",
	})

	_, cleanup, err := InspectRestoreBackup(archive)
	if cleanup != nil {
		defer cleanup()
	}
	if err == nil || !strings.Contains(err.Error(), "wizard.token_file") {
		t.Fatalf("want wizard token path validation error, got %v", err)
	}
}

func TestInspectRestoreBackupRejectsUnsupportedBackendUpdatePath(t *testing.T) {
	archive := writeRestoreBackupArchive(t, map[string]string{
		"state.db": "sqlite bytes",
		"backend.yaml": `db_path: /var/lib/wg-monitor/state.db
telegram:
  bot_token_file: /etc/wg-monitor/bot-token.txt
  chat_id: -100123
  admin_user_id: 42
wizard:
  token_file: /etc/wg-monitor/wizard-token.txt
  backend_update_file: /custom/backend-update.json
`,
		"manifest.txt": "name=wg-monitor-backup\n",
	})

	_, cleanup, err := InspectRestoreBackup(archive)
	if cleanup != nil {
		defer cleanup()
	}
	if err == nil || !strings.Contains(err.Error(), "wizard.backend_update_file") {
		t.Fatalf("want backend update path validation error, got %v", err)
	}
}

// Каталог выгрузки на сервере -- непредсказуемое имя от mktemp, не общий
// /tmp/wg-monitor-restore.
const testStaging = "/tmp/wg-monitor-restore.Ab12Cd34Ef"

// Очистка выгрузки взводится сразу после set -eu: любой ранний провал
// (integrity_check, проверки токенов, test -s хранилищ) не оставляет на
// сервере базу и хранилища в /tmp.
func TestBuildRestoreRemoteScriptArmsCleanupTrapBeforeFirstCheck(t *testing.T) {
	script := buildRestoreRemoteScript("20260522T055443Z", testStaging,
		RestoreExtraFile{Name: "awg3-panels.json", RemotePath: "/var/lib/wg-monitor/awg3-panels.json"})
	trap := strings.Index(script, "trap 'rm -rf "+testStaging+"' EXIT")
	setEU := strings.Index(script, "set -eu")
	if setEU != 0 || trap < 0 {
		t.Fatalf("нет ранней ловушки очистки:\n%s", script)
	}
	for _, check := range []string{"PRAGMA integrity_check", "test -s /etc/wg-monitor/bot-token.txt", "test -s /etc/wg-monitor/wizard-token.txt", "test -s '" + testStaging + "/awg3-panels.json'"} {
		at := strings.Index(script, check)
		if at < 0 {
			t.Fatalf("в скрипте нет проверки %q", check)
		}
		if trap > at {
			t.Errorf("ловушка очистки взведена после проверки %q:\n%s", check, script)
		}
	}
	if strings.Contains(script, "/tmp/wg-monitor-restore/") || strings.Contains(script, "/tmp/wg-monitor-restore ") {
		t.Errorf("в скрипте предсказуемый каталог:\n%s", script)
	}
}

func TestRestoreStagingNameValidation(t *testing.T) {
	for _, ok := range []string{"/tmp/wg-monitor-restore.Ab12Cd34Ef", "/tmp/wg-monitor-restore.XXXXXX"} {
		if !restoreStagingRe.MatchString(ok) {
			t.Errorf("%q отвергнут", ok)
		}
	}
	for _, bad := range []string{"/tmp/wg-monitor-restore", "/tmp/wg-monitor-restore.a b", "/tmp/wg-monitor-restore.a'b", "/tmp/x", "/tmp/wg-monitor-restore.a;rm", "", "/tmp/wg-monitor-restore./../etc"} {
		if restoreStagingRe.MatchString(bad) {
			t.Errorf("%q принят", bad)
		}
	}
}

// Перед записью восстановленной базы старые state.db-wal и state.db-shm
// убираются (иначе SQLite применил бы чужой журнал к новой базе); копии
// кладутся рядом, откат возвращает их на место.
func TestBuildRestoreRemoteScriptRemovesWalAndShmAfterStop(t *testing.T) {
	script := buildRestoreRemoteScript("20260522T055443Z", testStaging)
	stop := strings.Index(script, "systemctl stop wg-monitor-backend")
	install := strings.Index(script, "install -m 600 -o wgmonitor -g wgmonitor "+testStaging+"/state.db")
	for _, want := range []string{
		"if [ -f /var/lib/wg-monitor/state.db-wal ]; then cp -p /var/lib/wg-monitor/state.db-wal /var/lib/wg-monitor/state.db-wal.bak.20260522T055443Z; fi",
		"if [ -f /var/lib/wg-monitor/state.db-shm ]; then cp -p /var/lib/wg-monitor/state.db-shm /var/lib/wg-monitor/state.db-shm.bak.20260522T055443Z; fi",
		"rm -f /var/lib/wg-monitor/state.db-wal /var/lib/wg-monitor/state.db-shm",
		"cp -p /var/lib/wg-monitor/state.db-wal.bak.20260522T055443Z /var/lib/wg-monitor/state.db-wal",
		"cp -p /var/lib/wg-monitor/state.db-shm.bak.20260522T055443Z /var/lib/wg-monitor/state.db-shm",
	} {
		at := strings.Index(script, want)
		if strings.HasPrefix(want, "rm -f") {
			at = strings.LastIndex(script, want) // первый -- в откате, нужен рабочий
		}
		if at < 0 {
			t.Fatalf("в скрипте нет %q:\n%s", want, script)
		}
		if strings.HasPrefix(want, "rm -f") && (at < stop || at > install) {
			t.Errorf("rm -f wal/shm должен идти после остановки и до установки базы:\n%s", script)
		}
	}
	rm := strings.LastIndex(script, "rm -f /var/lib/wg-monitor/state.db-wal")
	bakWal := strings.Index(script, "cp -p /var/lib/wg-monitor/state.db-wal /var/lib/")
	if bakWal < 0 || bakWal > rm {
		t.Error("копия wal должна быть сделана до удаления")
	}
}

func TestBuildRestoreRemoteScriptSafetySteps(t *testing.T) {
	script := buildRestoreRemoteScript("20260522T055443Z", testStaging)
	for _, want := range []string{
		"systemctl stop wg-monitor-backend",
		"PRAGMA integrity_check",
		"cp -p /var/lib/wg-monitor/state.db /var/lib/wg-monitor/state.db.bak.20260522T055443Z",
		"install -m 640 -o root -g wgmonitor " + testStaging + "/backend.yaml /etc/wg-monitor/backend.yaml",
		"install -m 600 -o wgmonitor -g wgmonitor " + testStaging + "/state.db /var/lib/wg-monitor/state.db",
		"systemctl start wg-monitor-backend",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("restore script missing %q:\n%s", want, script)
		}
	}
}

func TestBuildRestoreRemoteScriptValidatesTokensBeforeStop(t *testing.T) {
	script := buildRestoreRemoteScript("20260522T055443Z", testStaging)
	stop := strings.Index(script, "systemctl stop wg-monitor-backend")
	bot := strings.Index(script, "test -s /etc/wg-monitor/bot-token.txt")
	wizard := strings.Index(script, "test -s /etc/wg-monitor/wizard-token.txt")
	if stop < 0 || bot < 0 || wizard < 0 {
		t.Fatalf("restore script missing expected steps:\n%s", script)
	}
	if bot > stop || wizard > stop {
		t.Fatalf("token preflight must run before systemctl stop:\n%s", script)
	}
}

func TestBuildRestoreRemoteScriptRollsBackAfterStopOnFailure(t *testing.T) {
	script := buildRestoreRemoteScript("20260522T055443Z", testStaging)
	// On any failure after the service is stopped, the script must restore the
	// pre-restore copies (bak -> live) and bring the old version back, so a
	// broken install never leaves prod down (DEP-01).
	for _, want := range []string{
		"trap '",
		"cp -p /var/lib/wg-monitor/state.db.bak.20260522T055443Z /var/lib/wg-monitor/state.db",
		"cp -p /etc/wg-monitor/backend.yaml.bak.20260522T055443Z /etc/wg-monitor/backend.yaml",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("restore script missing rollback step %q:\n%s", want, script)
		}
	}
	// The rollback trap must be armed only after the service is stopped — a
	// pre-stop validation failure leaves the running service untouched.
	stop := strings.Index(script, "systemctl stop wg-monitor-backend")
	trapIdx := strings.Index(script, "trap 'rc=$?")
	if stop < 0 || trapIdx < 0 || trapIdx < stop {
		t.Fatalf("rollback trap must be armed after systemctl stop:\n%s", script)
	}
}

func TestRestoredBackendVerificationFailsOnHealthError(t *testing.T) {
	err := restoredBackendVerificationResult("active\n", nil, "wg.example.test", errors.New("health failed"))
	if err == nil || !strings.Contains(err.Error(), "health failed") {
		t.Fatalf("want health failure, got %v", err)
	}
}

func TestRestoredBackendVerificationAllowsEmptyDomain(t *testing.T) {
	if err := restoredBackendVerificationResult("active\n", nil, "", errors.New("health skipped")); err != nil {
		t.Fatalf("empty domain should skip health check, got %v", err)
	}
}

func writeRestoreBackupArchive(t *testing.T, files map[string]string) string {
	t.Helper()
	entries := make([]restoreArchiveEntry, 0, len(files))
	for name, body := range files {
		entries = append(entries, restoreArchiveEntry{name: name, body: body})
	}
	return writeRestoreBackupArchiveEntries(t, entries)
}

type restoreArchiveEntry struct {
	name string
	body string
}

func writeRestoreBackupArchiveEntries(t *testing.T, entries []restoreArchiveEntry) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "backup.tgz")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, entry := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: entry.name, Mode: 0o600, Size: int64(len(entry.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(entry.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func validRestoreBackendYAML() string {
	return `db_path: /var/lib/wg-monitor/state.db
telegram:
  bot_token_file: /etc/wg-monitor/bot-token.txt
  chat_id: -100123
  admin_user_id: 42
wizard:
  token_file: /etc/wg-monitor/wizard-token.txt
  backend_update_file: /var/lib/wg-monitor/backend-update.json
`
}

// Группы больше нет (цикл 5): backend.yaml без chat_id -- нормальный конфиг,
// и восстановление на него обязано соглашаться. Админ по-прежнему обязателен:
// без него бэкенд не стартует.
func TestValidateRestoreBackendYAMLAcceptsMissingChatID(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.yaml")
	if err := os.WriteFile(good, []byte(`db_path: /var/lib/wg-monitor/state.db
telegram:
  bot_token_file: /etc/wg-monitor/bot-token.txt
  admin_user_id: 42
wizard:
  token_file: /etc/wg-monitor/wizard-token.txt
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateRestoreBackendYAML(good); err != nil {
		t.Fatalf("конфиг без chat_id отвергнут: %v", err)
	}

	noAdmin := filepath.Join(dir, "no-admin.yaml")
	if err := os.WriteFile(noAdmin, []byte(`db_path: /var/lib/wg-monitor/state.db
telegram:
  bot_token_file: /etc/wg-monitor/bot-token.txt
wizard:
  token_file: /etc/wg-monitor/wizard-token.txt
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateRestoreBackendYAML(noAdmin); err == nil {
		t.Fatal("конфиг без admin_user_id принят: бэкенд с ним не стартует")
	}
}

// Откат: сначала убрать журнал восстановленной базы, потом возвращать копии.
func TestBuildRestoreRemoteScriptRollbackRemovesWalFirst(t *testing.T) {
	script := buildRestoreRemoteScript("20260522T055443Z", testStaging)
	start := strings.Index(script, "rollback() {")
	end := strings.Index(script, "systemctl stop wg-monitor-backend")
	if start < 0 || end < start {
		t.Fatalf("нет функции отката:\n%s", script)
	}
	body := script[start:end]
	rm := strings.Index(body, "rm -f /var/lib/wg-monitor/state.db-wal /var/lib/wg-monitor/state.db-shm")
	restore := strings.Index(body, "cp -p /var/lib/wg-monitor/state.db.bak.20260522T055443Z")
	if rm < 0 || restore < 0 || rm > restore {
		t.Fatalf("в откате rm -f wal/shm должен идти раньше возврата state.db:\n%s", body)
	}
}
