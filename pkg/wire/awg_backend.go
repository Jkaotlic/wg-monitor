package wire

import (
	"bufio"
	"bytes"
	"strings"
)

// ConfHasAWG3Params reports whether an INI WireGuard/AmneziaWG config sets
// AWG 3.x parameters (HeaderProtectionKey, RandomTrailers, ContentPaddingAddition)
// that require the kernel amneziawg backend on awg-manager rather than nativewg.
func ConfHasAWG3Params(conf []byte) bool {
	sc := bufio.NewScanner(bytes.NewReader(conf))
	section := ""
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		if section != "" && section != "interface" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(v) == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "headerprotectionkey", "randomtrailers", "contentpaddingaddition", "disablecookies":
			return true
		}
	}
	return false
}

// IsAWG3Version reports whether /api/awg/analyze reported an AmneziaWG 3.x config version.
func IsAWG3Version(version string) bool {
	v := strings.ToLower(strings.TrimSpace(version))
	return v == "3" || strings.HasPrefix(v, "3.") || strings.HasPrefix(v, "awg3")
}

// SelectAWGImportBackend chooses the awg-manager tunnel backend for a config import:
// "kernel" when AWG 3.x features or analyze version are present, otherwise "nativewg".
func SelectAWGImportBackend(conf []byte, analyzedVersion string) string {
	if IsAWG3Version(analyzedVersion) || ConfHasAWG3Params(conf) {
		return "kernel"
	}
	return "nativewg"
}
