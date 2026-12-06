package main

import (
	"strings"
	"testing"
)

const reviveSampleConfig = `backend:
  url: https://wgmonitor.example.com
  token: "secret-token-123"

agent:
  nickname: client-c
  interval_sec: 60

awg_manager:
  base_url: http://127.0.0.1:2222
`

func TestReplaceAgentConfigBackendURLRewritesAndPreservesRest(t *testing.T) {
	out, changed, err := replaceAgentConfigBackendURL(reviveSampleConfig, "https://wg.client-c.example")
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected changed=true")
	}
	if !strings.Contains(out, `url: "https://wg.client-c.example"`) {
		t.Fatalf("new url not written:\n%s", out)
	}
	// Token + other sections preserved; old URL gone.
	if strings.Contains(out, "example.com") {
		t.Fatalf("old url still present:\n%s", out)
	}
	if !strings.Contains(out, `token: "secret-token-123"`) || !strings.Contains(out, "nickname: client-c") ||
		!strings.Contains(out, "base_url: http://127.0.0.1:2222") {
		t.Fatalf("preserved keys lost:\n%s", out)
	}
}

func TestReplaceAgentConfigBackendURLNoChangeWhenAlreadyCorrect(t *testing.T) {
	const endpoint = "https://wgmonitor.example.com"
	for _, cfg := range []string{reviveSampleConfig, strings.Replace(reviveSampleConfig, "url: "+endpoint, `url: "`+endpoint+`"`, 1)} {
		out, changed, err := replaceAgentConfigBackendURL(cfg, endpoint)
		if err != nil || changed || out != cfg {
			t.Fatalf("already matched URL changed: changed=%v err=%v", changed, err)
		}
	}
}

func TestReplaceAgentConfigBackendURLOnlyTouchesBackendSection(t *testing.T) {
	// A `url:` key in another section (awg_manager) must NOT be rewritten.
	cfg := "backend:\n  url: https://old.example\n  token: t\n\nawg_manager:\n  url: http://127.0.0.1:2222\n"
	out, changed, err := replaceAgentConfigBackendURL(cfg, "https://new.example")
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if !strings.Contains(out, `url: "https://new.example"`) {
		t.Fatalf("backend url not updated:\n%s", out)
	}
	if !strings.Contains(out, "url: http://127.0.0.1:2222") {
		t.Fatalf("awg_manager url must be untouched:\n%s", out)
	}
}

func TestReplaceAgentConfigBackendURLErrorsWhenNoBackendURL(t *testing.T) {
	if _, _, err := replaceAgentConfigBackendURL("agent:\n  nickname: x\n", "https://new.example"); err == nil {
		t.Fatal("expected error when backend.url is absent")
	}
}
