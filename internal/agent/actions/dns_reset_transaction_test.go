package actions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func TestDNSResetRefusesToRemoveDefaultWhenOnlyScopedServersFit(t *testing.T) {
	var kept strings.Builder
	kept.WriteString("dns-proxy\n")
	for i := range 8 {
		fmt.Fprintf(&kept, "    tls upstream scoped.example.com domain zone%d.example.com\n", i)
	}
	before := kept.String() + "    https upstream https://default.example.com/dns-query\n!\n"
	after := kept.String() + "!\n"
	fake := &replayDNSExec{configs: []string{before, after}}
	status, output, _ := DNSResetProbed(t.Context(), fake.exec, DNSResetOpts{
		KeepHosts: []string{"scoped.example.com"}, SnapshotDir: t.TempDir(), Probe: healthyDNSProbe,
	})
	if status != "err" || len(fake.calls) != 0 {
		t.Fatalf("status %q, writes %v, output %s", status, fake.calls, output)
	}
}

func TestDNSResetSnapshotFailureStopsBeforeMutating(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	fake := &replayDNSExec{configs: []string{sampleRunningConfig, configAfterApplyWithPorts()}}
	status, _ := DNSReset(t.Context(), fake.exec, DNSResetOpts{SnapshotDir: blocked})
	if status != "err" || len(fake.calls) != 0 {
		t.Fatalf("status %q, writes %v", status, fake.calls)
	}
}

func TestDNSResetRestoresLiveUpstreamsAfterPartialApply(t *testing.T) {
	const original = "tls upstream default.example.com"
	const rejected = "dns-proxy tls upstream 1.0.0.1 sni cloudflare-dns.com"
	live := []string{original}
	var saved []string
	exec := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		switch cmd := args[1]; cmd {
		case "show running-config":
			return []byte("dns-proxy\n    " + strings.Join(live, "\n    ") + "\n!\n"), nil
		case "system configuration save":
			saved = slices.Clone(live)
		case rejected:
			return nil, errors.New("upstream rejected")
		default:
			if fields := strings.Fields(cmd); fields[1] == "no" {
				live = slices.DeleteFunc(live, func(line string) bool { return strings.Fields(line)[2] == fields[4] })
			} else {
				line := strings.TrimPrefix(cmd, "dns-proxy ")
				if !slices.Contains(live, line) {
					live = append(live, line)
				}
			}
		}
		return nil, nil
	}
	status, output := DNSReset(t.Context(), exec, DNSResetOpts{SnapshotDir: t.TempDir()})
	if status != "partial" || !slices.Equal(live, []string{original}) || saved != nil {
		t.Fatalf("status %q, live %v, saved %v:\n%s", status, live, saved, output)
	}
}

func TestDNSResetPlanRejectsChangedConfig(t *testing.T) {
	const first = "dns-proxy\n    tls upstream default.example.com\n!\n"
	const changed = "dns-proxy\n    tls upstream other.example.com\n!\n"
	fake := &replayDNSExec{configs: []string{first, changed}}
	runner := &Runner{Exec: fake.exec, ConfigPath: filepath.Join(t.TempDir(), "agent.yaml"), DNSProbe: healthyDNSProbe}
	preview := runner.Execute(t.Context(), wire.Command{ID: "preview", Action: "dns_reset", Args: map[string]any{"mode": "replace_reference_plan", "dry_run": true}})
	var payload struct {
		Plan struct {
			ID string `json:"id"`
		} `json:"plan"`
	}
	if err := json.Unmarshal(preview.Payload, &payload); err != nil || preview.Status != "ok" || payload.Plan.ID == "" {
		t.Fatalf("preview did not provide a plan: %+v, %v", preview, err)
	}
	applied := runner.Execute(t.Context(), wire.Command{ID: "apply", Action: "dns_reset", Args: map[string]any{"mode": "replace_reference_plan", "plan_id": payload.Plan.ID}})
	if applied.Status != "err" || len(fake.calls) != 0 {
		t.Fatalf("stale plan was applied: %+v, writes %v", applied, fake.calls)
	}
}

func TestDNSResetPlanAppliesOnlyWhileCurrent(t *testing.T) {
	const before = "dns-proxy\n    tls upstream default.example.com\n!\n"
	for _, tc := range []struct {
		name  string
		delay time.Duration
		want  string
	}{
		{name: "current", delay: 10 * time.Second, want: "ok"},
		{name: "expired", delay: 5 * time.Minute, want: "err"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := time.Date(2026, 11, 26, 7, 0, 0, 0, time.UTC)
			fake := &replayDNSExec{configs: []string{before, before, configAfterApplyWithPorts()}}
			var names []string
			runner := &Runner{
				Exec: fake.exec, ConfigPath: filepath.Join(t.TempDir(), "agent.yaml"),
				Now: func() time.Time { return clock }, DNSProbe: healthyDNSProbe,
				DNSPostcheck: func(_ context.Context, name string) error { names = append(names, name); return nil },
			}
			preview := runner.Execute(t.Context(), wire.Command{ID: "preview", Action: "dns_reset", Args: map[string]any{"mode": "replace_reference_plan", "dry_run": true}})
			var payload wire.DNSResetResult
			if err := json.Unmarshal(preview.Payload, &payload); err != nil || preview.Status != "ok" || payload.Plan == nil {
				t.Fatalf("invalid preview: %+v, %v", preview, err)
			}
			clock = clock.Add(tc.delay)
			applied := runner.Execute(t.Context(), wire.Command{ID: "apply", Action: "dns_reset", Args: map[string]any{"mode": "replace_reference_plan", "plan_id": payload.Plan.ID}})
			if applied.Status != tc.want {
				t.Fatalf("apply %q, want %q: %s", applied.Status, tc.want, applied.Output)
			}
			if tc.want == "err" && (len(fake.calls) != 0 || len(names) != 0) {
				t.Fatalf("expired plan wrote commands %v or ran postchecks %v", fake.calls, names)
			}
			if tc.want == "ok" && (!slices.Contains(fake.calls, "system configuration save") || !slices.Equal(names, []string{"example.com", "ya.ru"})) {
				t.Fatalf("current plan writes %v and postchecks %v", fake.calls, names)
			}
		})
	}
}

func TestDNSResetPlanHidesProtectedDoHCredentials(t *testing.T) {
	const before = "dns-proxy\n    https upstream HTTPS://name:sensitive-user@example.com/dns-query?key=sensitive-query\n!\n"
	fake := &replayDNSExec{configs: []string{before}}
	status, out, result := DNSResetProbed(t.Context(), fake.exec, DNSResetOpts{
		Mode: wire.DNSReplaceReferencePlan, DryRun: true, Probe: healthyDNSProbe,
	})
	if status != "ok" || result.Plan == nil {
		t.Fatalf("invalid preview %q %s", status, out)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out+string(encoded), "sensitive-") || result.Plan.Commands != "" {
		t.Fatal("plan publishes private DoH credentials or uncopyable commands")
	}
}

func TestDNSResetPlanKeepsProtectedUpstreamWithDifferentSNI(t *testing.T) {
	const before = "dns-proxy\n    tls upstream 1.1.1.1:853 sni custom.example.com\n!\n"
	fake := &replayDNSExec{configs: []string{before}}
	status, _, res := DNSResetProbed(t.Context(), fake.exec, DNSResetOpts{
		Mode: wire.DNSReplaceReferencePlan, DryRun: true, Probe: healthyDNSProbe, KeepHosts: []string{"1.1.1.1"},
	})
	if status != "ok" || res.Plan == nil || len(res.Plan.Keep) != 1 || len(res.Plan.Remove) != 0 {
		t.Fatalf("invalid plan: %q %+v", status, res.Plan)
	}
	if slices.Contains(res.Plan.Add, "tls upstream 1.1.1.1 sni cloudflare-dns.com") {
		t.Fatal("plan attempts to overwrite its protected upstream")
	}
}

func TestDNSResetReplaceReferenceAcceptsKeeneticDNSMEcho(t *testing.T) {
	live := []string{"tls upstream default.example.com"}
	var saved bool
	exec := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		switch cmd := args[1]; cmd {
		case "show running-config":
			return []byte("dns-proxy\n    " + strings.Join(live, "\n    ") + "\n!\n"), nil
		case "system configuration save":
			saved = true
		default:
			fields := strings.Fields(cmd)
			if fields[1] == "no" {
				id := fields[4]
				live = slices.DeleteFunc(live, func(line string) bool { return strings.Fields(line)[2] == id })
			} else {
				line := strings.TrimPrefix(cmd, "dns-proxy ")
				if strings.HasPrefix(line, "https upstream ") {
					f := strings.Fields(line)
					if len(f) >= 4 && f[3] == "domain" {
						line = strings.Join(append(append(slices.Clone(f[:3]), "dnsm"), f[3:]...), " ")
					}
				}
				if !slices.Contains(live, line) {
					live = append(live, line)
				}
			}
		}
		return nil, nil
	}
	clock := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	runner := &Runner{
		Exec: exec, ConfigPath: filepath.Join(t.TempDir(), "agent.yaml"),
		Now: func() time.Time { return clock }, DNSProbe: healthyDNSProbe,
		DNSPostcheck: func(context.Context, string) error { return nil },
	}
	preview := runner.Execute(t.Context(), wire.Command{ID: "preview", Action: "dns_reset", Args: map[string]any{"mode": "replace_reference_plan", "dry_run": true}})
	var payload wire.DNSResetResult
	if err := json.Unmarshal(preview.Payload, &payload); err != nil || preview.Status != "ok" || payload.Plan == nil {
		t.Fatalf("invalid preview: %+v, %v", preview, err)
	}
	applied := runner.Execute(t.Context(), wire.Command{ID: "apply", Action: "dns_reset", Args: map[string]any{"mode": "replace_reference_plan", "plan_id": payload.Plan.ID}})
	var res wire.DNSResetResult
	_ = json.Unmarshal(applied.Payload, &res)
	if applied.Status != "ok" || res.Rollback != "" || !saved {
		t.Fatalf("status=%q rollback=%q saved=%v out=%s", applied.Status, res.Rollback, saved, applied.Output)
	}
}

func healthyDNSProbe(context.Context, string, string) error { return nil }
