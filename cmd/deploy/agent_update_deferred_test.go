package main

import (
	"strings"
	"testing"
	"time"
)

func TestBuildDeferredAgentUpdateConfigKeepsOnlyWizardAuth(t *testing.T) {
	cfg, err := buildDeferredAgentUpdateConfig(deferredAgentUpdateConfigParams{
		Agent: AgentState{
			Nickname: "testkeen",
			Kind:     "static",
		},
		BackendURL:    "https://wg.example.test/",
		WizardToken:   "wizard-token",
		TargetVersion: "v0.13.0-rc27",
		ExpiresAt:     time.Unix(2000, 0).UTC(),
	})
	if err != nil {
		t.Fatalf("buildDeferredAgentUpdateConfig: %v", err)
	}
	if cfg.Nickname != "testkeen" || cfg.TargetVersion != "v0.13.0-rc27" {
		t.Fatalf("agent identity/version lost: %+v", cfg)
	}
	if cfg.BackendURL != "https://wg.example.test" {
		t.Fatalf("BackendURL=%q", cfg.BackendURL)
	}
	if cfg.WizardToken != "wizard-token" {
		t.Fatalf("wizard token not carried")
	}
	if cfg.ExpiresAtUnix != 2000 {
		t.Fatalf("ExpiresAtUnix=%d", cfg.ExpiresAtUnix)
	}
}

func TestRenderDeferredAgentUpdateRunnerScriptWaitsForHeartbeatAndVersionFlip(t *testing.T) {
	got := renderDeferredAgentUpdateRunnerScript()
	for _, want := range []string{
		"/var/lib/wg-monitor-ops/deferred-agent-update",
		"/v1/wizard/agents",
		"/deploy",
		"last_deployed_version",
		"last_seen_at",
		"enqueued_at_unix",
		"json.dump",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("runner script missing %q:\n%s", want, got)
		}
	}
}

func TestDeferredAgentUpdateServiceUsesPrivateOpsDirectory(t *testing.T) {
	got := renderDeferredAgentUpdateService()
	for _, line := range []string{
		"ExecStart=/var/lib/wg-monitor-ops/deferred-agent-update/runner",
		"ReadWritePaths=/var/lib/wg-monitor-ops/deferred-agent-update\n",
		"ProtectSystem=strict",
		"CapabilityBoundingSet=~CAP_SYS_ADMIN",
		"UMask=0077",
	} {
		if !strings.Contains(got, line) {
			t.Errorf("missing systemd setting %q in %s", line, got)
		}
	}
}

func TestDeferredAgentUpdateRunnerPythonCompiles(t *testing.T) {
	got := renderDeferredAgentUpdateRunnerScript()
	for _, want := range []string{"pending_version", "deploy_pending", "409", "record_enqueued"} {
		if !strings.Contains(got, want) {
			t.Fatalf("runner script missing %q", want)
		}
	}
	compileDeferredPython(t, got)
}
