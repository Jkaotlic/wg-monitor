package main

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"net/mail"
	"regexp"
	"strings"
	"text/template"
	"unicode"
)

//go:embed templates
var templatesFS embed.FS

// BackendParams drives backend.yaml.tmpl. The bot token is uploaded as a
// separate /etc/wg-monitor/bot-token.txt file (referenced by bot_token_file
// in the rendered yaml) — it is NOT a template variable. Agents/users live
// in the SQLite DB and are added via `wg-monitor-cli add-user` on the VPS,
// not via this template.
type BackendParams struct {
	PublicBaseURL string
	AdminUserID   int64
}

type AgentParams struct {
	BackendURL string
	Token      string
	Nickname   string
}

type CaddyParams struct {
	Domain string
	Email  string
}

type BackupServiceParams struct {
	User           string
	Group          string
	BinaryPath     string
	ConfigPath     string
	PassphrasePath string
	OperatorVault  string
	OutDir         string
	LayoutRoot     string
	ReadWritePath  string
	SendTelegram   bool
	// OffsiteSCP -- куда копировать полный архив (user@host:path); пусто --
	// внешняя цель не настроена. OffsiteKey -- файл ключа SSH на бэкенде.
	OffsiteSCP      string
	OffsiteKey      string
	ProtectHomeMode string
	OmitUserGroup   bool
	OmitHardening   bool
}

func renderTemplate(name string, data any) ([]byte, error) {
	raw, err := templatesFS.ReadFile("templates/" + name)
	if err != nil {
		return nil, fmt.Errorf("read embedded template %s: %w", name, err)
	}
	t, err := template.New(name).Funcs(template.FuncMap{"yamlScalar": yamlScalar}).Parse(string(raw))
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", name, err)
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return nil, fmt.Errorf("execute %s: %w", name, err)
	}
	return buf.Bytes(), nil
}

func yamlScalar(value string) string {
	// A JSON string is a YAML double-quoted scalar. Keep punctuation in URLs
	// literal so line-oriented maintenance on Entware can read it as well.
	var quoted bytes.Buffer
	enc := json.NewEncoder(&quoted)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(value)
	return strings.TrimSuffix(quoted.String(), "\n")
}

func RenderBackendYAML(p BackendParams) ([]byte, error) {
	return renderTemplate("backend.yaml.tmpl", p)
}

func RenderAgentYAML(p AgentParams) ([]byte, error) {
	return renderTemplate("agent.yaml.tmpl", p)
}

func RenderCaddyfile(p CaddyParams) ([]byte, error) {
	host := strings.TrimSuffix(p.Domain, ".")
	if len(host) > 253 {
		return nil, fmt.Errorf("expected a DNS hostname for the Caddy domain")
	}
	for _, label := range strings.Split(host, ".") {
		if !caddyHostLabel.MatchString(label) {
			return nil, fmt.Errorf("expected a DNS hostname for the Caddy domain")
		}
	}
	// This directive takes one literal mailbox. Exclude Caddyfile delimiters
	// and substitutions before parsing the address.
	addr, err := mail.ParseAddress(p.Email)
	if err != nil || addr.Address != p.Email || addr.Name != "" ||
		strings.ContainsAny(p.Email, "{}\\\"`#") ||
		strings.ContainsFunc(p.Email, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return nil, fmt.Errorf("expected a single plain mailbox address for Caddy email")
	}
	return renderTemplate("Caddyfile.tmpl", p)
}

var caddyHostLabel = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// Backup units interpolate paths without quoting in ExecStart and
// ReadWritePaths. Accept only one literal absolute path per field.
var (
	backupOffsiteTargetRe = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9._\[\]:-]+:[A-Za-z0-9._~/+-]+$`)
	backupUnitPathRe      = regexp.MustCompile(`^/[A-Za-z0-9._/+-]+$`)
	systemdAccountRe      = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
)

func RenderBackupService(p BackupServiceParams) ([]byte, error) {
	p = backupServiceDefaults(p)
	if err := validateBackupUnitSettings(p); err != nil {
		return nil, err
	}
	if !backupUnitPathRe.MatchString(p.OperatorVault) {
		return nil, fmt.Errorf("backup unit OperatorVault must be a single absolute path")
	}
	p.OffsiteSCP, p.OffsiteKey = strings.TrimSpace(p.OffsiteSCP), strings.TrimSpace(p.OffsiteKey)
	if p.OffsiteSCP != "" || p.OffsiteKey != "" {
		if strings.HasPrefix(p.OffsiteSCP, "-") || !backupOffsiteTargetRe.MatchString(p.OffsiteSCP) {
			return nil, fmt.Errorf("backup offsite target must look like user@host:/path without spaces")
		}
		if !backupUnitPathRe.MatchString(p.OffsiteKey) {
			return nil, fmt.Errorf("backup offsite key must be a single absolute path")
		}
	}
	return renderTemplate("wg-monitor-backup.service.tmpl", p)
}

// RenderBackupVerifyService -- служба еженедельной проверки восстановления.
func RenderBackupVerifyService(p BackupServiceParams) ([]byte, error) {
	p = backupServiceDefaults(p)
	if err := validateBackupUnitSettings(p); err != nil {
		return nil, err
	}
	return renderTemplate("wg-monitor-backup-verify.service.tmpl", p)
}

func validateBackupUnitSettings(p BackupServiceParams) error {
	type field struct{ name, value string }
	if !p.OmitUserGroup {
		for _, field := range []field{{"User", p.User}, {"Group", p.Group}} {
			if !systemdAccountRe.MatchString(field.value) {
				return fmt.Errorf("backup unit %s must be a valid service account name or ID", field.name)
			}
		}
	}
	paths := []field{
		{"BinaryPath", p.BinaryPath}, {"ConfigPath", p.ConfigPath},
		{"PassphrasePath", p.PassphrasePath}, {"OutDir", p.OutDir},
	}
	if p.LayoutRoot != "" {
		paths = append(paths, field{"LayoutRoot", p.LayoutRoot})
	}
	if !p.OmitHardening {
		paths = append(paths, field{"ReadWritePath", p.ReadWritePath})
		switch p.ProtectHomeMode {
		case "0", "1", "yes", "y", "no", "n", "true", "t", "false", "f", "on", "off", "read-only", "tmpfs":
		default:
			return fmt.Errorf("backup unit ProtectHomeMode must be a systemd boolean, read-only, or tmpfs")
		}
	}
	for _, field := range paths {
		if !backupUnitPathRe.MatchString(field.value) {
			return fmt.Errorf("backup unit %s must be a single absolute path", field.name)
		}
	}
	return nil
}

func backupServiceDefaults(p BackupServiceParams) BackupServiceParams {
	if p.User == "" {
		p.User = "wgmonitor"
	}
	if p.Group == "" {
		p.Group = p.User
	}
	if p.BinaryPath == "" {
		p.BinaryPath = "/usr/local/bin/wg-monitor-backend"
	}
	if p.ConfigPath == "" {
		p.ConfigPath = "/etc/wg-monitor/backend.yaml"
	}
	if p.PassphrasePath == "" {
		p.PassphrasePath = "/etc/wg-monitor/backup-passphrase.txt"
	}
	if p.OperatorVault == "" {
		p.OperatorVault = "/var/lib/wg-monitor/operator-secrets.tgz.enc"
	}
	if p.OutDir == "" {
		p.OutDir = "/var/lib/wg-monitor/backups"
	}
	if p.ReadWritePath == "" {
		p.ReadWritePath = "/var/lib/wg-monitor"
	}
	if p.ProtectHomeMode == "" {
		p.ProtectHomeMode = "true"
	}
	return p
}

// ReadStaticTemplate returns an embedded file verbatim (no template processing).
// Use for files like S99wg-monitor and wg-monitor-backend.service.
func ReadStaticTemplate(name string) ([]byte, error) {
	return templatesFS.ReadFile("templates/" + name)
}
