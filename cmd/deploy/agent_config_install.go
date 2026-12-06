package main

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/Jkaotlic/wg-monitor/internal/installtmpl"
)

const agentConfigPath = "/opt/etc/wg-monitor/config.yaml"

// writeAgentConfig works with Dropbear via stdin and never puts the YAML in
// the SSH command string. The router checks the byte count before publishing.
func writeAgentConfig(s *SSH, data []byte, backup string) error {
	command := fmt.Sprintf("CONFIG=%s\nCONFIG_BYTES=%d\nCONFIG_BACKUP=%s\n%s",
		shellQuote(agentConfigPath), len(data), shellQuote(backup), installtmpl.AgentConfigWriteScript)
	_, stderr, rc, err := s.RunWithStdin(command, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("write agent config: %w", err)
	}
	if rc != 0 {
		return fmt.Errorf("write agent config (exit %d): %s", rc, strings.TrimSpace(stderr))
	}
	return nil
}
