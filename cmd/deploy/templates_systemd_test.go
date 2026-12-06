package main

import (
	"strings"
	"testing"
)

func TestBackupUnitsValidateRenderedSettings(t *testing.T) {
	tests := []struct {
		field  string
		params BackupServiceParams
	}{
		{"User", BackupServiceParams{User: "backup user"}},
		{"Group", BackupServiceParams{Group: "backup group"}},
		{"BinaryPath", BackupServiceParams{BinaryPath: "wg-monitor-backend"}},
		{"ConfigPath", BackupServiceParams{ConfigPath: "/var/lib/work files/backend.yaml"}},
		{"PassphrasePath", BackupServiceParams{PassphrasePath: "/etc/wg-monitor/backup\tpassphrase.txt"}},
		{"OutDir", BackupServiceParams{OutDir: "/var/lib/wg-monitor/100%-complete"}},
		{"LayoutRoot", BackupServiceParams{LayoutRoot: "wg-monitor/data"}},
		{"ReadWritePath", BackupServiceParams{ReadWritePath: "/data/backups /data/archives"}},
		{"ProtectHomeMode", BackupServiceParams{ProtectHomeMode: "default-mode"}},
	}
	renderers := []struct {
		name   string
		render func(BackupServiceParams) ([]byte, error)
	}{
		{"backup", RenderBackupService},
		{"verify", RenderBackupVerifyService},
	}
	for _, unit := range renderers {
		t.Run(unit.name, func(t *testing.T) {
			for _, tt := range tests {
				t.Run(tt.field, func(t *testing.T) {
					got, err := unit.render(tt.params)
					if len(got) != 0 || err == nil || !strings.Contains(err.Error(), tt.field) {
						t.Fatalf("want empty unit and error for %s, got %d bytes, error %v", tt.field, len(got), err)
					}
				})
			}
		})
	}
}

func TestBackupUnitValidatesArchiveOnlySettings(t *testing.T) {
	for _, tt := range []struct {
		name   string
		params BackupServiceParams
	}{
		{"relative vault", BackupServiceParams{OperatorVault: "relative-vault.tgz.enc"}},
		{"offsite account starts with a dash", BackupServiceParams{OffsiteSCP: "-archive@example.test:/srv/backups", OffsiteKey: "/etc/backup/key"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got, err := RenderBackupService(tt.params); len(got) != 0 || err == nil {
				t.Fatalf("want empty unit and validation error, got %d bytes, error %v", len(got), err)
			}
			if _, err := RenderBackupVerifyService(tt.params); err != nil {
				t.Fatalf("verify unit does not render these settings: %v", err)
			}
		})
	}
}

func TestBackupInstallValidatesLayoutBeforeRemoteWrites(t *testing.T) {
	t.Setenv(backupPassphraseEnv, "")
	layout := backupLayoutForState(nil)
	layout.ConfigPath = "config/backend.yaml"
	// No connected client is needed to validate the input and credentials.
	if err := installBackupOnBackend(nil, &SecretStore{}, nil, layout); err == nil || !strings.Contains(err.Error(), "ConfigPath") {
		t.Fatalf("want ConfigPath validation error, got %v", err)
	}
	if err := installBackupOnBackend(nil, &SecretStore{}, nil, backupLayoutForState(nil)); err == nil || !strings.Contains(err.Error(), backupPassphraseEnv+" missing") {
		t.Fatalf("valid default layout should reach passphrase check, got %v", err)
	}
}
