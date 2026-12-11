package backend

import (
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
)

func coreTestRouter(t *testing.T, installed string) (*db.DB, *db.User) {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	uid, err := d.Users().Insert("bronya", strings.Repeat("9", 64), "198.51.100.7", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	if installed != "" {
		if err := d.Users().UpdateLastSeenAgentVersion(uid, installed); err != nil {
			t.Fatal(err)
		}
	}
	u, err := d.Users().GetByID(uid)
	if err != nil {
		t.Fatal(err)
	}
	return d, u
}

func TestAgentDeployCoreQueuesAndMarks(t *testing.T) {
	d, u := coreTestRouter(t, "v0.31.0")
	sink := &fakeCmdSink{}
	now := time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)
	res, derr := agentDeployCore(Deps{DB: d, CommandSink: sink}, u, "v0.32.0", agentDeployOpts{
		RepoBaseURL: "https://backend.example.com",
		ResolveIP:   func() string { return "203.0.113.5" },
		Now:         now,
		Source:      "miniapp",
	})
	if derr != nil {
		t.Fatalf("ошибка ядра: %+v", derr)
	}
	if res.TargetVersion != "v0.32.0" || res.CmdID == "" {
		t.Fatalf("результат: %+v", res)
	}
	q := sink.snapshotEnqueued()
	if len(q) != 1 || q[0].Action != "self_update" || q[0].ID != res.CmdID {
		t.Fatalf("очередь: %+v", q)
	}
	if q[0].Args["version"] != "v0.32.0" ||
		q[0].Args["repo_base"] != "https://backend.example.com/v1/releases/download" ||
		q[0].Args["repo_resolve_ip"] != "203.0.113.5" {
		t.Fatalf("аргументы: %+v", q[0].Args)
	}
	st, _ := d.Users().PendingDeploy(u.ID)
	if st.Version != "v0.32.0" || st.Since != now.Format(time.RFC3339) || st.Attempts != 0 {
		t.Fatalf("отметка: %+v", st)
	}
	ops, err := d.Operations().List(u.ID, 10, 0)
	if err != nil || len(ops) != 1 || ops[0].Action != "agent_update" || ops[0].CommandID != res.CmdID || ops[0].FinishedAt != nil {
		t.Fatalf("журнал: %+v err=%v", ops, err)
	}
}

func TestAgentDeployCoreRefusals(t *testing.T) {
	resolveCalls := 0
	opts := agentDeployOpts{
		RepoBaseURL: "https://backend.example.com",
		ResolveIP:   func() string { resolveCalls++; return "" },
	}

	d, u := coreTestRouter(t, "v0.31.0")
	sink := &fakeCmdSink{}
	if _, derr := agentDeployCore(Deps{DB: d, CommandSink: sink}, u, "unknown", opts); derr == nil ||
		derr.Code != deployErrNoRelease || derr.Status != http.StatusConflict {
		t.Fatalf("тег: %+v", derr)
	}
	if _, derr := agentDeployCore(Deps{DB: d, CommandSink: sink}, u, "v0.30.0", opts); derr == nil ||
		derr.Code != deployErrDowngrade || derr.Status != http.StatusBadRequest {
		t.Fatalf("даунгрейд: %+v", derr)
	}
	if err := d.Users().MarkPendingDeploy(u.ID, "v0.32.0", "2026-09-15T10:00:00Z"); err != nil {
		t.Fatal(err)
	}
	u, _ = d.Users().GetByID(u.ID)
	if _, derr := agentDeployCore(Deps{DB: d, CommandSink: sink}, u, "v0.32.0", opts); derr == nil ||
		derr.Code != deployErrPending || derr.Status != http.StatusConflict {
		t.Fatalf("уже назначено: %+v", derr)
	}
	if len(sink.snapshotEnqueued()) != 0 {
		t.Fatal("отказ поставил команду")
	}
	if resolveCalls != 0 {
		t.Fatalf("адрес загрузки разрешался %d раз при отказах", resolveCalls)
	}
}

func TestAgentDeployCoreAllowsDowngradeWhenAsked(t *testing.T) {
	d, u := coreTestRouter(t, "v0.31.0")
	sink := &fakeCmdSink{}
	if _, derr := agentDeployCore(Deps{DB: d, CommandSink: sink}, u, "v0.30.0", agentDeployOpts{
		RepoBaseURL: "https://backend.example.com", AllowDowngrade: true,
	}); derr != nil {
		t.Fatalf("разрешённый даунгрейд: %+v", derr)
	}
}

func TestAgentDeployCoreRollsBackMarkWhenEnqueueFails(t *testing.T) {
	d, u := coreTestRouter(t, "v0.31.0")
	_, derr := agentDeployCore(Deps{DB: d, CommandSink: failingEnqueueSink{err: errors.New("queue closed")}}, u, "v0.32.0",
		agentDeployOpts{RepoBaseURL: "https://backend.example.com"})
	if derr == nil || derr.Status != http.StatusInternalServerError || derr.Code != errCodeInternal {
		t.Fatalf("ошибка постановки: %+v", derr)
	}
	if st, _ := d.Users().PendingDeploy(u.ID); st.Version != "" {
		t.Fatalf("отметка осталась после сорванной постановки: %+v", st)
	}
	ops, err := d.Operations().List(u.ID, 10, 0)
	if err != nil || len(ops) != 1 || ops[0].Outcome != "failed" || ops[0].ReasonCode != errCodeInternal {
		t.Fatalf("сорванная постановка в журнале: %+v err=%v", ops, err)
	}
}

func TestCancelAgentDeployDropsQueueAndMark(t *testing.T) {
	d, u := coreTestRouter(t, "v0.31.0")
	if err := d.Users().MarkPendingDeploy(u.ID, "v0.32.0", "2026-09-15T10:00:00Z"); err != nil {
		t.Fatal(err)
	}
	// Отмена -- не первый контакт: до неё уже была неудачная попытка,
	// счётчик и причина в базе непустые (B3: cancel обязана обнулить их
	// вместе с отметкой, а не только снять pending_version).
	if _, _, err := d.Users().IncrementPendingAttempts(u.ID, "v0.32.0"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.Users().RecordPendingDeployError(u.ID, "v0.32.0", "download: HTTP 502"); err != nil {
		t.Fatal(err)
	}
	if st, _ := d.Users().PendingDeploy(u.ID); st.Attempts == 0 || st.LastError == "" {
		t.Fatalf("подготовка теста: попытка и причина должны быть записаны, got %+v", st)
	}
	sink := &dashboardActionSink{}
	cleared, _, err := cancelAgentDeploy(Deps{DB: d, CommandSink: sink}, u)
	if err != nil || !cleared {
		t.Fatalf("отмена: cleared=%v err=%v", cleared, err)
	}
	if len(sink.droppedActions) != 1 || sink.droppedActions[0] != "self_update" {
		t.Fatalf("очередь не почищена: %v", sink.droppedActions)
	}
	if st, _ := d.Users().PendingDeploy(u.ID); st.Attempts != 0 || st.LastError != "" {
		t.Fatalf("отмена обязана обнулить счётчик попыток и причину: %+v", st)
	}
	cleared, _, err = cancelAgentDeploy(Deps{DB: d, CommandSink: sink}, u)
	if err != nil || cleared {
		t.Fatalf("повторная отмена: cleared=%v err=%v", cleared, err)
	}
}

// B3: MarkPendingDeploy защищает атомарным WHERE, а не read-then-write --
// поэтому гонку двух одновременных назначений одному роутеру можно
// воспроизвести без горутин, просто держа второй вызов на СТАРОМ снимке u
// (PendingVersion ещё nil), пока первый уже отметился в базе.
func TestAgentDeployCoreConcurrentAssignHitsErrDeployPending(t *testing.T) {
	d, u := coreTestRouter(t, "v0.31.0")
	sink := &fakeCmdSink{}
	opts := agentDeployOpts{RepoBaseURL: "https://backend.example.com"}

	if _, derr := agentDeployCore(Deps{DB: d, CommandSink: sink}, u, "v0.32.0", opts); derr != nil {
		t.Fatalf("первое назначение: %+v", derr)
	}
	// u -- всё ещё старый снимок без PendingVersion: ранняя проверка в
	// agentDeployCore его пропустит, и гонку обязан поймать MarkPendingDeploy.
	_, derr := agentDeployCore(Deps{DB: d, CommandSink: sink}, u, "v0.33.0", opts)
	if derr == nil || derr.Code != deployErrPending || derr.Status != http.StatusConflict {
		t.Fatalf("вторая (проигравшая гонку) постановка: %+v", derr)
	}
	if q := sink.snapshotEnqueued(); len(q) != 1 {
		t.Fatalf("проигравшая гонку постановка не должна класть команду: %+v", q)
	}
}

// 18.09: выключенным роутерам однажды назначили v0.37, и следующие раскатки
// (v0.40, v0.42) отскакивали от «уже назначено» -- проснувшись, роутер ставил
// бы v0.37. Более свежая версия вытесняет назначенную: старая команда
// выбрасывается из очереди, отметка переписывается.
func TestAgentDeployCoreNewerTargetSupersedesPending(t *testing.T) {
	d, u := coreTestRouter(t, "v0.31.0")
	if err := d.Users().MarkPendingDeploy(u.ID, "v0.37.0", "2026-09-17T08:40:44Z"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.Users().RecordPendingDeployError(u.ID, "v0.37.0", "download: HTTP 503"); err != nil {
		t.Fatal(err)
	}
	u, _ = d.Users().GetByID(u.ID)
	sink := &dashboardActionSink{}
	now := time.Date(2026, 9, 18, 12, 0, 0, 0, time.UTC)
	res, derr := agentDeployCore(Deps{DB: d, CommandSink: sink}, u, "v0.42.0", agentDeployOpts{RepoBaseURL: "https://backend.example.com", Now: now})
	if derr != nil {
		t.Fatalf("свежая версия должна вытеснить назначенную: %+v", derr)
	}
	if res.TargetVersion != "v0.42.0" {
		t.Fatalf("результат: %+v", res)
	}
	if len(sink.droppedActions) != 1 || sink.droppedActions[0] != "self_update" {
		t.Fatalf("старая команда осталась в очереди: %v", sink.droppedActions)
	}
	st, _ := d.Users().PendingDeploy(u.ID)
	if st.Version != "v0.42.0" || st.Since != now.Format(time.RFC3339) || st.Attempts != 0 || st.LastError != "" {
		t.Fatalf("отметка не переписана начисто: %+v", st)
	}
}

func TestAgentDeployCoreSameOrOlderTargetStillRefusedWhilePending(t *testing.T) {
	d, u := coreTestRouter(t, "v0.31.0")
	if err := d.Users().MarkPendingDeploy(u.ID, "v0.42.0", "2026-09-18T10:00:00Z"); err != nil {
		t.Fatal(err)
	}
	u, _ = d.Users().GetByID(u.ID)
	sink := &dashboardActionSink{}
	for _, v := range []string{"v0.42.0", "v0.41.0"} {
		if _, derr := agentDeployCore(Deps{DB: d, CommandSink: sink}, u, v, agentDeployOpts{RepoBaseURL: "https://backend.example.com"}); derr == nil || derr.Code != deployErrPending {
			t.Fatalf("%s поверх назначенной v0.42.0 -- отказ: %+v", v, derr)
		}
	}
	if len(sink.droppedActions) != 0 {
		t.Fatalf("отказ не трогает очередь: %v", sink.droppedActions)
	}
}

func TestAgentDeployCoreNewerRolloutSupersedesOlderRolloutPending(t *testing.T) {
	d, u := coreTestRouter(t, "v0.31.0")
	now := time.Date(2026, 9, 18, 12, 0, 0, 0, time.UTC)
	if err := d.Rollouts().Create(db.RolloutJob{
		ID: "rollout-old", TargetVersion: "v0.37.0", State: "rolling", CreatedAt: now, UpdatedAt: now,
	}, []int64{u.ID}, ""); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.Rollouts().MarkTargetQueued("rollout-old", u.ID, "cmd-old", now); err != nil || !ok {
		t.Fatalf("MarkTargetQueued old: ok=%v err=%v", ok, err)
	}
	if err := d.Users().MarkPendingDeployAssignment(u.ID, db.PendingDeployState{
		Version:   "v0.37.0",
		Since:     "2026-09-17T08:40:44Z",
		RolloutID: "rollout-old",
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.Rollouts().Transition("rollout-old", "rolling", "complete", "", now); err != nil {
		t.Fatal(err)
	}
	if err := d.Rollouts().Create(db.RolloutJob{
		ID: "rollout-new", TargetVersion: "v0.42.0", State: "rolling", CreatedAt: now, UpdatedAt: now,
	}, []int64{u.ID}, ""); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.Rollouts().MarkTargetQueued("rollout-new", u.ID, "dispatching", now); err != nil || !ok {
		t.Fatalf("MarkTargetQueued new: ok=%v err=%v", ok, err)
	}
	u, _ = d.Users().GetByID(u.ID)
	sink := &dashboardActionSink{}
	res, derr := agentDeployCore(Deps{DB: d, CommandSink: sink}, u, "v0.42.0", agentDeployOpts{
		RepoBaseURL: "https://backend.example.com",
		Now:         now,
		RolloutID:   "rollout-new",
	})
	if derr != nil {
		t.Fatalf("новая раскатка должна вытеснять старую отметку раскатки: %+v", derr)
	}
	if res.TargetVersion != "v0.42.0" {
		t.Fatalf("результат: %+v", res)
	}
	if len(sink.droppedActions) != 1 || sink.droppedActions[0] != "self_update" {
		t.Fatalf("старая команда не отозвана: %v", sink.droppedActions)
	}
	st, _ := d.Users().PendingDeploy(u.ID)
	if st.Version != "v0.42.0" || st.RolloutID != "rollout-new" {
		t.Fatalf("отметка раскатки не обновилась: %+v", st)
	}
}

func TestAgentDeployCoreRolloutSupersedesStaleIndependentPending(t *testing.T) {
	d, u := coreTestRouter(t, "v0.31.0")
	now := time.Now().UTC()
	if err := d.Rollouts().Create(db.RolloutJob{
		ID: "rollout-new", TargetVersion: "v0.42.0", State: "rolling", CreatedAt: now, UpdatedAt: now,
	}, []int64{u.ID}, ""); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.Rollouts().MarkTargetQueued("rollout-new", u.ID, "dispatching", now); err != nil || !ok {
		t.Fatalf("MarkTargetQueued new: ok=%v err=%v", ok, err)
	}
	if err := d.Users().MarkPendingDeploy(u.ID, "v0.37.0", "2026-09-17T08:40:44Z"); err != nil {
		t.Fatal(err)
	}
	u, _ = d.Users().GetByID(u.ID)
	sink := &dashboardActionSink{}
	res, derr := agentDeployCore(Deps{DB: d, CommandSink: sink}, u, "v0.42.0", agentDeployOpts{
		RepoBaseURL: "https://backend.example.com",
		Now:         now,
		RolloutID:   "rollout-new",
	})
	if derr != nil {
		t.Fatalf("устаревшее pending без AllowDowngrade должно вытесняться раскаткой: %+v", derr)
	}
	if res.TargetVersion != "v0.42.0" {
		t.Fatalf("результат: %+v", res)
	}
	if len(sink.droppedActions) != 1 || sink.droppedActions[0] != "self_update" {
		t.Fatalf("старая команда не отозвана: %v", sink.droppedActions)
	}
	st, _ := d.Users().PendingDeploy(u.ID)
	if st.Version != "v0.42.0" || st.RolloutID != "rollout-new" {
		t.Fatalf("отметка раскатки не обновилась: %+v", st)
	}
}

func TestAgentDeployCoreRolloutPreservesManualDowngrade(t *testing.T) {
	d, u := coreTestRouter(t, "v0.35.0")
	if err := d.Users().MarkPendingDeployAssignment(u.ID, db.PendingDeployState{
		Version:        "v0.31.0",
		Since:          "2026-09-17T08:40:44Z",
		AllowDowngrade: true,
	}); err != nil {
		t.Fatal(err)
	}
	u, _ = d.Users().GetByID(u.ID)
	sink := &dashboardActionSink{}
	_, derr := agentDeployCore(Deps{DB: d, CommandSink: sink}, u, "v0.42.0", agentDeployOpts{
		RepoBaseURL: "https://backend.example.com",
		RolloutID:   "rollout-new",
	})
	if derr == nil || derr.Code != deployErrPending {
		t.Fatalf("ожидали отказ %s для ручного отката (AllowDowngrade): %+v", deployErrPending, derr)
	}
	if len(sink.droppedActions) != 0 {
		t.Fatalf("очередь не должна меняться: %v", sink.droppedActions)
	}
}
