package backend

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	cmdpkg "github.com/Jkaotlic/wg-monitor/internal/backend/cmd"
	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
)

// Мобильный роутер спал дольше TTL команды: отметка «ждёт v0.22.0» осталась,
// а команды в очереди давно нет. Первый же отчёт после пробуждения обязан
// положить её заново -- иначе обновление не доедет никогда.
func TestReportOnWakeRequeuesPendingDeploy(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	tok := "efef00efef00efef00efef00efef00efef00efef00efef00efef00efef00efef"
	if _, err := d.Users().InsertWithKind("mobile-router", tok, "1.1.1.1", "awg0", db.KindMobile); err != nil {
		t.Fatal(err)
	}
	if err := d.Users().UpdateDeployInfo("mobile-router", db.DeployInfo{
		Arch:                "arm64",
		LastDeployedVersion: "v0.14.1",
		Ring:                "stable",
		PendingVersion:      "v0.22.0",
		PendingSince:        time.Now().UTC().Add(-time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	sink := &fakeCmdSink{}
	h := NewMux(Deps{
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		DB:            d,
		Dispatcher:    &fakeDisp{},
		CommandSink:   sink,
		PublicBaseURL: "https://backend.example.com",
	})

	body := []byte(`{"ts":"2026-09-09T12:30:00Z","agent_version":"v0.14.1","checks":[{"name":"agent_heartbeat","status":"ok"}]}`)
	req := httptest.NewRequest("POST", "/v1/report", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}

	queued := sink.snapshotEnqueued()
	if len(queued) != 1 {
		t.Fatalf("ждали одну команду при пробуждении, получили %d", len(queued))
	}
	if queued[0].Action != "self_update" {
		t.Fatalf("action=%q", queued[0].Action)
	}
	if got := queued[0].Args["version"]; got != "v0.22.0" {
		t.Fatalf("version=%v, ждали v0.22.0", got)
	}
	if got := queued[0].Args["repo_base"]; got != "https://backend.example.com/v1/releases/download" {
		t.Fatalf("repo_base=%v", got)
	}

	// Отметка остаётся: обновление ещё не доехало.
	u, err := d.Users().GetByNickname("mobile-router")
	if err != nil {
		t.Fatal(err)
	}
	if u.PendingVersion == nil || *u.PendingVersion != "v0.22.0" {
		t.Fatalf("pending_version=%v, отметка должна остаться", u.PendingVersion)
	}
}

func TestAgentPollDiscardsStoppedCampaignCommandAndKeepsManualTarget(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	token := "rollout-agent-poll"
	id, err := d.Users().Insert("router", token, "198.51.100.10", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	q := cmdpkg.New()
	deps := Deps{
		DB: d, CommandSink: q, PublicBaseURL: "https://backend.example.com",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	e, ok := miniappRolloutEngine(deps, t.Context(), 1)
	if !ok {
		t.Fatal("rollout disabled")
	}
	job, err := e.Create("v1.2.3", 1, []int64{id}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Tick(job.ID); err != nil {
		t.Fatal(err)
	}
	// Stop via the durable boundary only: leave the old in-memory item in
	// the queue to simulate a stop racing the agent's already-waiting poll.
	if err := e.Cancel(job.ID); err != nil {
		t.Fatal(err)
	}
	h := NewMux(deps)
	poll := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/cmd?wait=0", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := poll(); rec.Code != http.StatusNoContent {
		t.Fatalf("old command crossed stop boundary: status=%d body=%s", rec.Code, rec.Body)
	}
	if err := d.Users().MarkPendingDeploy(id, "v1.2.3", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if rec := poll(); rec.Code != http.StatusOK {
		t.Fatalf("manual assignment blocked: status=%d body=%s", rec.Code, rec.Body)
	}
}

// Отчёты идут раз в минуту. Пока команда в работе, второй отчёт не имеет
// права положить ещё одну -- иначе роутер полезет за бинарём столько раз,
// сколько успел отчитаться.
func TestReportOnWakeDoesNotStackCommands(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	tok := "abab00abab00abab00abab00abab00abab00abab00abab00abab00abab00abab"
	if _, err := d.Users().InsertWithKind("mobile-router", tok, "1.1.1.1", "awg0", db.KindMobile); err != nil {
		t.Fatal(err)
	}
	if err := d.Users().UpdateDeployInfo("mobile-router", db.DeployInfo{
		Arch:                "arm64",
		LastDeployedVersion: "v0.14.1",
		PendingVersion:      "v0.22.0",
		PendingSince:        time.Now().UTC().Add(-time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	sink := &fakeCmdSink{active: map[string]bool{"self_update": true}}
	h := NewMux(Deps{
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		DB:            d,
		Dispatcher:    &fakeDisp{},
		CommandSink:   sink,
		PublicBaseURL: "https://backend.example.com",
	})

	body := []byte(`{"ts":"2026-09-09T12:31:00Z","agent_version":"v0.14.1","checks":[{"name":"agent_heartbeat","status":"ok"}]}`)
	req := httptest.NewRequest("POST", "/v1/report", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if got := len(sink.snapshotEnqueued()); got != 0 {
		t.Fatalf("команда уже в работе, ждали 0 новых, получили %d", got)
	}
}

// B1: опрос и отчёт одного роутера почти одновременно оба зовут
// ensurePendingDeployQueued. На НАСТОЯЩЕЙ очереди (cmd.Queue, не дублёре) без
// атомарной постановки оба вызова успевали увидеть «не занято» и оба ставили
// self_update: одна команда уже уходила агенту (issued), вторая оставалась в
// pending -- вытеснить первую supersede не мог, её там уже не было. Итог --
// две активные команды на одно намерение вместо одной.
func TestEnsurePendingDeployQueued_ConcurrentContactsEnqueueOnce(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	uid, err := d.Users().InsertWithKind("mobile-router",
		"cdcd00cdcd00cdcd00cdcd00cdcd00cdcd00cdcd00cdcd00cdcd00cdcd00cdcd", "1.1.1.1", "awg0", db.KindMobile)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Users().MarkPendingDeploy(uid, "v0.22.0", time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	q := cmdpkg.New()
	dep := Deps{
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		DB:            d,
		CommandSink:   q,
		PublicBaseURL: "https://backend.example.com",
	}

	const N = 20
	var wg sync.WaitGroup
	now := time.Now().UTC()
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ensurePendingDeployQueued(dep, uid, "mobile-router", now)
		}()
	}
	wg.Wait()

	if !q.HasActiveCommand(uid, "self_update") {
		t.Fatal("после параллельной досылки должна остаться ровно одна активная команда")
	}
	n := 0
	for {
		if _, ok := q.Dequeue(t.Context(), uid, 5*time.Millisecond); !ok {
			break
		}
		n++
	}
	if n != 1 {
		t.Fatalf("параллельные контакты поставили %d команд self_update, ждали 1", n)
	}
}
