package linkrepair

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/provision"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func TestAutomaticRepairCooldownSurvivesRestart(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	kv := fakeKV{}
	a := Attempts{KV: kv, Now: func() time.Time { return now }}
	if err := a.Started("r", "tunnel_a"); err != nil {
		t.Fatal(err)
	}
	a = Attempts{KV: kv, Now: func() time.Time { return now }}
	_ = a.Clear("r", "tunnel_a")
	now = now.Add(9 * time.Minute)
	if ok, _ := a.Allow("r", "tunnel_a"); ok {
		t.Fatal("automatic repair allowed inside ten minute cooldown")
	}
	now = now.Add(time.Minute)
	if ok, why := a.Allow("r", "tunnel_a"); !ok {
		t.Fatal(why)
	}
}

func TestWorkingTunnelAvoidsMutationAndAttemptCharge(t *testing.T) {
	e := newLadder(t, &Setting{Enabled: true})
	e.cmd.hs = true
	e.cmd.via = exitTunnel
	job, call := e.run(t, ladderReq())
	if e.cmd.countOf("tunnel_restart") != 0 || len(e.cmd.promotedTo()) != 0 {
		t.Fatal("working tunnel was mutated")
	}
	if !strings.Contains(call.Text, "провер") {
		t.Fatalf("missing explanation: %s (%v)", call.Text, job.State)
	}
	log, err := e.d.Attempts.load("роутер", "tunnel_awg12")
	if err != nil || len(log.At) != 0 {
		t.Fatalf("confirmation charged: %+v %v", log, err)
	}
}

func TestRecurrentFaultKeepsVerifiedBackup(t *testing.T) {
	e := newLadder(t, &Setting{Enabled: true})
	_ = e.d.Attempts.Record("роутер", "tunnel_awg12", true)
	e.cmd.on = map[string]func(*scriptCommander, int){"tunnel_restart": func(c *scriptCommander, _ int) { c.hs = true; c.via = exitTunnel }}
	_, call := e.run(t, ladderReq())
	if got := e.cmd.promotedTo(); len(got) != 1 || got[0] != "awg10" {
		t.Fatalf("recurrent fault failed back: %v", got)
	}
	if !strings.Contains(call.Text, "запас") {
		t.Fatalf("missing backup outcome: %s", call.Text)
	}
}

func TestLadderCancellationLeavesRecoverableMove(t *testing.T) {
	e := newLadder(t, &Setting{Enabled: true})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.d.BaseCtx = ctx
	e.cmd.on = map[string]func(*scriptCommander, int){
		"route_policy_promote": func(c *scriptCommander, _ int) {
			c.silent = map[string]bool{"route_policy_promote": true}
			cancel()
		},
	}
	_, _ = e.run(t, ladderReq())
	if !e.d.HasMove("роутер", "tunnel_awg12") {
		t.Fatal("ошибка связи после выдачи команды потеряла исходную цепочку для возврата")
	}
}

func TestAutomaticPolicyCanDisallowTrafficMoveWithoutDisablingRestart(t *testing.T) {
	e := newLadder(t, &Setting{Enabled: true, Policy: &wire.AutoRepairPolicy{Restart: true}})
	fixOn(e.cmd, "tunnel_restart", 1, true)
	e.run(t, ladderReq())
	if e.cmd.countOf("tunnel_restart") != 1 || len(e.cmd.promotedTo()) != 0 {
		t.Fatalf("в политике разрешён только перезапуск, перестановки=%v", e.cmd.promotedTo())
	}
}

func TestAutomaticPolicyDisablesImplicitFailover(t *testing.T) {
	e := newLadder(t, &Setting{Policy: &wire.AutoRepairPolicy{}})
	_, _ = e.d.Start(ladderReq())
	e.waitUnlocked(t)
	if len(e.cmd.promotedTo()) != 0 {
		t.Fatalf("явно отключённый увод всё равно изменил маршрут: %v", e.cmd.promotedTo())
	}
}

func TestSuccessfulPromotionWithoutDataPathDoesNotClaimWorkingBackup(t *testing.T) {
	e := newLadder(t, &Setting{Enabled: true})
	e.cmd.on = map[string]func(*scriptCommander, int){
		"route_policy_promote": func(c *scriptCommander, _ int) { c.backupVia = map[string]string{"awg10": exitDirect} },
	}
	job, final := e.run(t, ladderReq())
	if strings.Contains(final.Text, "Обход блокировок работает") || !strings.Contains(stepOf(job, StepFailover).Detail, "не подтверждён") {
		t.Fatalf("нет пробы после увода, результат обещает работающий резерв: %+v %s", stepOf(job, StepFailover), final.Text)
	}
	if !e.d.HasMove("роутер", "tunnel_awg12") {
		t.Fatal("назначение резерва состоялось, потеряна запись для возврата")
	}
}

func TestIncidentEvidenceBoundedAndSanitized(t *testing.T) {
	kv := fakeKV{}
	e := Evidence{KV: kv}
	check := wire.Check{Name: "tunnel_a", Status: "fail", Details: map[string]any{"failure_kind": "probe", "private_key": "SECRET", "tunnel_confirmation": map[string]any{"status": "failed", "token": "SECRET"}}}
	snap := wire.RouteSnapshot{Tunnels: []wire.TunnelMeta{{ID: "a", HasHandshake: true, HandshakeAge: 4}}, Rules: []wire.RouteRuleSummary{{}}}
	for i := 0; i < 20; i++ {
		if err := e.Record("r", "tunnel_a", check, snap); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := kv.Get(evidenceKey("r", "tunnel_a"))
	if strings.Contains(raw, "SECRET") || strings.Contains(raw, "rules") {
		t.Fatalf("unsafe evidence: %s", raw)
	}
	var rows []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &rows); err != nil || len(rows) != 8 {
		t.Fatalf("retention %d: %v", len(rows), err)
	}
	if !strings.Contains(raw, "handshake_age_sec") || !strings.Contains(raw, "failure_kind") {
		t.Fatalf("missing useful evidence: %s", raw)
	}
}

func TestIncidentSavedBeforeMutation(t *testing.T) {
	e := newLadder(t, &Setting{Enabled: true})
	e.d.LatestCheck = func(int64, string) (wire.Check, error) {
		return wire.Check{Status: "fail", Details: map[string]any{"failure_kind": "data_path", "tunnel_confirmation": "unreachable", "confirmation_at": "2026-11-08T12:00:00Z", "confirmation_results": []any{map[string]any{"target": "google", "state": "unreachable", "reason": "request_failed", "latency_ms": 12, "token": "SECRET"}}}}, nil
	}
	captured := false
	e.cmd.on = map[string]func(*scriptCommander, int){"route_policy_promote": func(_ *scriptCommander, _ int) {
		raw, _ := e.d.Attempts.KV.Get(evidenceKey("роутер", "tunnel_awg12"))
		if raw != "" {
			captured = true
		}
	}}
	e.run(t, ladderReq())
	raw, _ := e.d.Attempts.KV.Get(evidenceKey("роутер", "tunnel_awg12"))
	if !captured || !strings.Contains(raw, `"target":"google"`) || !strings.Contains(raw, `"state":"unreachable"`) || !strings.Contains(raw, `"reason":"request_failed"`) || strings.Contains(raw, "SECRET") {
		t.Fatalf("missing safe pre-mutation evidence: %s", raw)
	}
}

func TestRecurrentFaultDoesNotHoldUnprovenBackup(t *testing.T) {
	e := newLadder(t, &Setting{Enabled: true})
	_ = e.d.Attempts.Record("роутер", "tunnel_awg12", true)
	e.cmd.on = map[string]func(*scriptCommander, int){
		"tunnel_restart": func(c *scriptCommander, _ int) {
			c.hs, c.via = true, exitTunnel
			c.backupVia = map[string]string{"awg10": exitDirect}
		},
	}
	_, call := e.run(t, ladderReq())
	if got := e.cmd.promotedTo(); len(got) != 2 || got[1] != "awg12" {
		t.Fatalf("left traffic on unproven backup: %v %s", got, call.Text)
	}
}

func TestStructuralFailureIsNotClearedByExitProbe(t *testing.T) {
	e := newLadder(t, &Setting{Enabled: true})
	e.cmd.hs = true
	e.cmd.via = exitTunnel
	e.d.LatestCheck = func(int64, string) (wire.Check, error) {
		return wire.Check{Status: "fail", Details: map[string]any{"failure_kind": "address_conflict"}}, nil
	}
	e.run(t, ladderReq())
	if e.cmd.countOf("tunnel_restart") == 0 {
		t.Fatal("structural conflict hidden by exit probe")
	}
}
func TestMoveOnlySavesEvidenceBeforeMutation(t *testing.T) {
	e := newLadder(t, nil)
	e.d.LatestCheck = func(int64, string) (wire.Check, error) {
		return wire.Check{Status: "fail", Details: map[string]any{"failure_kind": "data_path"}}, nil
	}
	captured := false
	e.cmd.on = map[string]func(*scriptCommander, int){"route_policy_promote": func(_ *scriptCommander, _ int) {
		raw, _ := e.d.Attempts.KV.Get(evidenceKey("роутер", "tunnel_awg12"))
		captured = raw != ""
	}}
	sc, _ := ScenarioFor("tunnel_awg12")
	e.d.moveOnly(ladderReq(), sc)
	if !captured {
		t.Fatal("move-only mutation has no saved incident evidence")
	}
}
func TestIncidentFreeFormReasonCannotPersistSecrets(t *testing.T) {
	kv := fakeKV{}
	err := (Evidence{KV: kv}).Record("r", "tunnel_a", wire.Check{Details: map[string]any{"reason": "SECRET", "confirmation_results": []any{map[string]any{"reason": "SECRET", "target": "google", "state": "unknown"}}}}, wire.RouteSnapshot{})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := kv.Get(evidenceKey("r", "tunnel_a"))
	if strings.Contains(raw, "SECRET") {
		t.Fatalf("free form credential persisted: %s", raw)
	}
}

func TestFailureInsideCooldownMovesToVerifiedBackupAndHoldsAcrossRestart(t *testing.T) {
	e := newLadder(t, &Setting{Enabled: true})
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	e.d.Attempts.Now = func() time.Time { return now }
	e.d.Now = func() time.Time { return now }
	fixOn(e.cmd, "tunnel_restart", 1, true)
	e.run(t, ladderReq())
	now = now.Add(5 * time.Minute)
	e.cmd.mu.Lock()
	e.cmd.hs = false
	e.cmd.via = exitDirect
	e.cmd.on = map[string]func(*scriptCommander, int){"exit_ip_probe": func(c *scriptCommander, _ int) {
		if c.sent[len(c.sent)-1].Args["tunnel_id"] == "awg10" {
			c.via = exitTunnel
		} else {
			c.via = exitDirect
		}
	}}
	e.cmd.mu.Unlock()
	if _, err := e.d.Start(ladderReq()); err == nil {
		t.Fatal("restart ladder accepted inside cooldown")
	}
	deadline := time.Now().Add(time.Second)
	for e.d.Moves.Busy() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if e.cmd.countOf("tunnel_restart") != 1 {
		t.Fatal("cooldown restarted tunnel")
	}
	got := e.cmd.promotedTo()
	if len(got) != 3 || got[2] != "awg10" {
		t.Fatalf("cooldown stranded traffic: %v", got)
	}
	// New process memory, same persistent KV: a recovery must not auto-failback.
	d := e.d
	d.Moves = NewMoveState()
	if !d.HasMove("роутер", "tunnel_awg12") || d.ReturnDue(ladderReq(), ReportChains{"hydraroute": {"awg10", "awg12"}}) {
		t.Fatal("recurrent backup hold did not survive restart")
	}
}

func TestConfiguredPingFailureIsNotClearedByExitProbe(t *testing.T) {
	e := newLadder(t, &Setting{Enabled: true})
	e.cmd.hs = true
	e.cmd.via = exitTunnel
	e.d.LatestCheck = func(int64, string) (wire.Check, error) {
		return wire.Check{Status: "fail", Details: map[string]any{"error": "pingCheck=dead (fails 3/3)"}}, nil
	}
	e.run(t, ladderReq())
	if e.cmd.countOf("tunnel_restart") == 0 {
		t.Fatal("configured ping failure hidden by exit probe")
	}
}

func TestCooldownBackupHoldSurvivesFailedFirstMoveAndReportRetries(t *testing.T) {
	e := newLadder(t, &Setting{Enabled: true})
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	e.d.Attempts.Now = func() time.Time { return now }
	e.d.Now = func() time.Time { return now }
	if err := e.d.Attempts.Started("роутер", "tunnel_awg12"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	// Exit probes fail, so the first cooldown move must decline the backup.
	e.cmd.backupVia = map[string]string{"awg10": exitDirect}
	if _, err := e.d.Start(ladderReq()); err == nil {
		t.Fatal("cooldown ladder accepted")
	}
	wait := func() {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for e.d.Moves.Busy() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if e.d.Moves.Busy() {
			t.Fatal("move did not finish")
		}
	}
	wait()
	if len(e.cmd.promotedTo()) != 0 {
		t.Fatal("first cooldown attempt used unproven backup")
	}
	// A report retry after restart must preserve both proof and hold requirements.
	now = now.Add(6 * time.Minute)
	e.d.Moves = NewMoveState()
	e.d.AfterFailedReport(ladderReq(), nil, true)
	wait()
	if len(e.cmd.promotedTo()) != 0 {
		t.Fatal("report retry used unproven backup")
	}
	// Even after repair cooldown expires, the same incident's pending hold applies.
	now = now.Add(6 * time.Minute)
	e.d.Moves = NewMoveState()
	e.cmd.mu.Lock()
	e.cmd.backupVia = nil
	e.cmd.mu.Unlock()
	e.d.AfterFailedReport(ladderReq(), nil, true)
	wait()
	if got := e.cmd.promotedTo(); len(got) != 1 || got[0] != "awg10" {
		t.Fatalf("verified retry did not move: %v", got)
	}
	rec, found, err := e.d.loadMoved("роутер", "tunnel_awg12")
	if err != nil || !found || !rec.HoldBackup {
		t.Fatalf("retry lost backup hold: %+v %v", rec, err)
	}
	e.d.Moves = NewMoveState()
	if e.d.ReturnDue(ladderReq(), ReportChains{"hydraroute": {"awg10", "awg12"}}) {
		t.Fatal("retry backup would auto-failback after recovery")
	}
}

func seedHeldMove(t *testing.T, d Deps, req StartReq) {
	t.Helper()
	if err := d.Attempts.retainBackup(req.Nickname, req.CheckName); err != nil {
		t.Fatal(err)
	}
	if err := d.saveMoved(req.Nickname, req.CheckName, movedRecord{
		At:         d.now(),
		HoldBackup: true,
		Moves: []movedEntry{{
			Policy: "HydraRoute", Backup: "awg10", BackupName: "Работа",
			Origin: []string{"awg12", "awg10"}, Expect: []string{"awg10", "awg12"},
		}},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestManualRepairReleasesBackupHold(t *testing.T) {
	for _, alreadyHealthy := range []bool{false, true} {
		name := "repaired"
		if alreadyHealthy {
			name = "verified healthy without mutation"
		}
		t.Run(name, func(t *testing.T) {
			e := newLadder(t, nil)
			req := ladderReq()
			req.Auto = false
			seedHeldMove(t, e.d, req)
			e.cmd.setReserve(true)
			if alreadyHealthy {
				e.cmd.hs = true
				e.cmd.via = exitTunnel
			} else {
				fixOn(e.cmd, "tunnel_restart", 1, true)
			}
			job, _ := e.run(t, req)
			if job.State != provision.StateSuccess {
				t.Fatalf("manual repair did not succeed: %v", job.State)
			}
			if !e.d.ReturnDue(req, ReportChains{"hydraroute": {"awg10", "awg12"}}) {
				t.Fatal("proved manual repair left the automatic return on hold")
			}
			history, err := e.d.Attempts.load(req.Nickname, req.CheckName)
			if err != nil || history.BackupHold {
				t.Fatalf("manual repair left pending backup hold: %+v %v", history, err)
			}
		})
	}
}

func TestRecurrentRepairPersistsHeldRoute(t *testing.T) {
	e := newLadder(t, &Setting{Enabled: true})
	req := ladderReq()
	if err := e.d.Attempts.Record(req.Nickname, req.CheckName, true); err != nil {
		t.Fatal(err)
	}
	fixOn(e.cmd, "tunnel_restart", 1, true)
	e.run(t, req)
	e.d.Moves = NewMoveState()
	if !e.d.HasMove(req.Nickname, req.CheckName) || e.d.ReturnDue(req, ReportChains{"hydraroute": {"awg10", "awg12"}}) {
		t.Fatal("recurrent repair did not persist the held route")
	}
}

func TestPendingBackupHoldArrivesDuringAutomaticRepair(t *testing.T) {
	e := newLadder(t, &Setting{Enabled: true})
	req := ladderReq()
	e.cmd.on = map[string]func(*scriptCommander, int){"tunnel_restart": func(c *scriptCommander, _ int) {
		c.hs, c.via = true, exitTunnel
		if err := e.d.Attempts.retainBackup(req.Nickname, req.CheckName); err != nil {
			t.Error(err)
		}
	}}
	e.run(t, req)
	if got := e.cmd.promotedTo(); len(got) != 1 || got[0] != "awg10" {
		t.Fatalf("repair returned to the original tunnel after hold arrived: %v", got)
	}
	if !e.d.HasMove(req.Nickname, req.CheckName) || e.d.ReturnDue(req, nil) {
		t.Fatal("repair did not preserve the later hold")
	}
}

func TestPendingBackupHoldBlocksAnOlderOrdinaryReturn(t *testing.T) {
	e := newLadder(t, nil)
	req := ladderReq()
	if err := e.d.saveMoved(req.Nickname, req.CheckName, movedRecord{
		Moves: []movedEntry{{
			Policy: "HydraRoute", Backup: "awg10", BackupName: "Работа",
			Origin: []string{"awg12", "awg10"}, Expect: []string{"awg10", "awg12"},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.d.Attempts.retainBackup(req.Nickname, req.CheckName); err != nil {
		t.Fatal(err)
	}
	e.d.Moves = NewMoveState()
	if e.d.ReturnDue(req, ReportChains{"hydraroute": {"awg10", "awg12"}}) {
		t.Error("an older move became eligible for return during the pending hold")
	}
	e.d.ReturnMoved(req) // A return may already have been scheduled before the hold.
	e.d.WaitMoves()
	if e.cmd.count() != 0 {
		t.Error("a queued return reached the router after the pending hold")
	}
}

func TestPendingBackupHoldArrivesWhileReadingReturnSnapshot(t *testing.T) {
	e := newLadder(t, nil)
	req := ladderReq()
	if err := e.d.saveMoved(req.Nickname, req.CheckName, movedRecord{
		Moves: []movedEntry{{
			Policy: "HydraRoute", Backup: "awg10", BackupName: "Работа",
			Origin: []string{"awg12", "awg10"}, Expect: []string{"awg10", "awg12"},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	e.cmd.snapshot = `{"policy_model":true,"policies":[{"name":"HydraRoute","interfaces":[{"tunnel_id":"awg10"},{"tunnel_id":"awg12"}]}]}`
	e.cmd.on = map[string]func(*scriptCommander, int){"route_status": func(*scriptCommander, int) {
		if err := e.d.Attempts.retainBackup(req.Nickname, req.CheckName); err != nil {
			t.Error(err)
		}
	}}
	e.d.ReturnMoved(req)
	e.d.WaitMoves()
	if len(e.cmd.promotedTo()) != 0 {
		t.Fatalf("promoted after a hold arrived during the snapshot: %v", e.cmd.promotedTo())
	}
}

type failedEvidenceKV struct{ KVStore }

func (k failedEvidenceKV) Set(key, value string) error {
	if strings.HasPrefix(key, "linkrepair:evidence:") {
		return errors.New("evidence store unavailable")
	}
	return k.KVStore.Set(key, value)
}

func TestMoveOnlyEvidenceFailureLeavesNoUnsentMove(t *testing.T) {
	for _, latestCheckFails := range []bool{true, false} {
		name := "evidence write"
		if latestCheckFails {
			name = "latest check read"
		}
		t.Run(name, func(t *testing.T) {
			e := newLadder(t, nil)
			req := ladderReq()
			if err := e.d.Attempts.retainBackup(req.Nickname, req.CheckName); err != nil {
				t.Fatal(err)
			}
			e.cmd.via = exitTunnel
			e.d.LatestCheck = func(int64, string) (wire.Check, error) {
				if latestCheckFails {
					return wire.Check{}, errors.New("check unavailable")
				}
				return wire.Check{Name: req.CheckName, Status: "fail"}, nil
			}
			e.d.Attempts.KV = failedEvidenceKV{e.d.Attempts.KV}
			sc, _ := ScenarioFor(req.CheckName)
			e.d.moveOnly(req, sc)
			if len(e.cmd.promotedTo()) != 0 {
				t.Fatal("promoted a route without preserving evidence")
			}
			if e.d.HasMove(req.Nickname, req.CheckName) {
				t.Fatal("failed before dispatch but left a moved route")
			}
			history, err := e.d.Attempts.load(req.Nickname, req.CheckName)
			if err != nil || !history.BackupHold {
				t.Fatalf("lost the repeat incident's requirement for a verified backup: %+v %v", history, err)
			}
		})
	}
}
