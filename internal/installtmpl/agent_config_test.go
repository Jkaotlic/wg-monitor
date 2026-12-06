package installtmpl

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestAgentConfigWritePublishesPrivateConfigAndBackup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX file modes")
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("old config\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const data = "new config\n"
	if err := runConfigWriter(t, path, data, len(data)); err != nil {
		t.Fatal(err)
	}
	assertPrivateConfig(t, path, data)
	backups, err := filepath.Glob(path + ".bak-fixture-*")
	if err != nil || len(backups) != 1 {
		t.Fatalf("expected one backup, got %d: %v", len(backups), err)
	}
	assertPrivateConfig(t, backups[0], "old config\n")
}

func TestAgentConfigWritePreservesOriginalOnShortInput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX file modes")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("old config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runConfigWriter(t, path, "partial", 100); err == nil {
		t.Fatal("short upload reported success")
	}
	assertPrivateConfig(t, path, "old config\n")
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("short upload left stage files: %v, %v", files, err)
	}
}

func runConfigWriter(t *testing.T, path, data string, size int) error {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", "umask 022\n"+AgentConfigWriteScript)
	cmd.Env = append(os.Environ(), "CONFIG="+path, "CONFIG_BYTES="+strconv.Itoa(size), "CONFIG_BACKUP=fixture")
	cmd.Stdin = strings.NewReader(data)
	return cmd.Run()
}

func assertPrivateConfig(t *testing.T, path, expected string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("config mode is %04o", info.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != expected {
		t.Fatalf("config content did not match: %v", err)
	}
}
