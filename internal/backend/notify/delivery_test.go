package notify

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/internal/backend/tg"
)

func TestPartialAlertRetriesOnlyTheRejectedRecipient(t *testing.T) {
	d, router := threadSetup(t)
	now := time.Now().UTC()
	if err := d.State().Save(router, threadCheck, db.IncidentState{CurrentStatus: "hard", HardSince: &now}); err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{fail: map[int64]error{1002: &tg.APIError{Code: http.StatusTooManyRequests}}}
	fanout := NewFanout(d, sender, quietLogger(), 0)
	if delivered, err := fanout.SendTracked(context.Background(), router, threadCheck, threadAlert, "", nil, false); err != nil || delivered != 1 {
		t.Fatalf("partial delivery = %d, %v", delivered, err)
	}
	delete(sender.fail, 1002)
	restartedWorker := NewRepairs(fanout, nil, d, nil, func() time.Time { return now.Add(time.Minute) })
	restartedWorker.DeliverPending(context.Background())
	if len(sender.sent) != 2 || sender.sent[0] != 1001 || sender.sent[1] != 1002 {
		t.Fatalf("wanted only missed recipient retried, calls=%v", sender.sent)
	}
}

func TestUnverifiedDNSReportDefersAlertDelivery(t *testing.T) {
	ctx := context.Background()
	d, router := threadSetup(t)
	opened := time.Now().UTC().Add(-time.Minute)
	if err := d.State().Save(router, "dns", db.IncidentState{CurrentStatus: "hard", HardSince: &opened}); err != nil {
		t.Fatal(err)
	}
	// Report timestamps use the router clock, which may lag the backend
	// clock used for HardSince.
	reportedAt := opened.Add(-5 * time.Minute)
	if err := d.Events().Insert(router, "dns", "fail", `{"endpoints":1,"failed_count":1}`, reportedAt); err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{fail: map[int64]error{1002: &tg.APIError{Code: http.StatusTooManyRequests}}}
	fanout := NewFanout(d, sender, quietLogger(), 0)
	if sent, err := fanout.SendTrackedHard(ctx, router, "dns", threadAlert, "", nil, false, opened); err != nil || sent != 1 {
		t.Fatalf("partial delivery = %d, %v", sent, err)
	}
	if err := d.Events().Insert(router, "dns", "ok", `{"unverified":true}`, reportedAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	delete(sender.fail, 1002)
	now := time.Now().UTC().Add(time.Minute)
	worker := NewRepairs(fanout, nil, d, nil, func() time.Time { return now })
	sent, err := fanout.SendTrackedHard(ctx, router, "dns", threadAlert, "", nil, false, opened)
	if sent != 0 || !errors.Is(err, ErrAlertUnverified) {
		t.Errorf("undelivered initial alert was not deferred: %d, %v", sent, err)
	}
	worker.DeliverPending(ctx)
	if len(sender.sent) != 1 {
		t.Fatalf("unverified report must defer pending DNS alert, sends=%v", sender.sent)
	}
	if err := d.Events().Insert(router, "dns", "fail", `{"endpoints":1,"failed_count":1}`, reportedAt.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	worker.DeliverPending(ctx)
	if len(sender.sent) != 2 || sender.sent[1] != 1002 {
		t.Fatalf("confirmed failure should retry only missed recipient, sends=%v", sender.sent)
	}
}

func TestAmbiguousAlertKeepsRetryForDefinitelyRejectedRecipient(t *testing.T) {
	d, router := threadSetup(t)
	now := time.Now().UTC()
	if err := d.State().Save(router, threadCheck, db.IncidentState{CurrentStatus: "hard", HardSince: &now}); err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{fail: map[int64]error{1001: errors.New("response timed out"), 1002: &tg.APIError{Code: http.StatusTooManyRequests}}}
	fanout := NewFanout(d, sender, quietLogger(), 0)
	if delivered, err := fanout.SendTracked(context.Background(), router, threadCheck, threadAlert, "", nil, false); delivered != 0 || !MaybeDelivered(err) {
		t.Fatalf("ambiguous delivery = %d, %v", delivered, err)
	}
	clear(sender.fail)
	worker := NewRepairs(fanout, nil, d, nil, func() time.Time { return now.Add(time.Minute) })
	worker.DeliverPending(context.Background())
	if len(sender.sent) != 1 || sender.sent[0] != 1002 {
		t.Fatalf("wanted retry of only the known rejection, got %v", sender.sent)
	}
}

func TestHardAlertFromAnOlderIncidentIsNeverDispatched(t *testing.T) {
	d, router := threadSetup(t)
	now := time.Now().UTC()
	if err := d.State().Save(router, threadCheck, db.IncidentState{CurrentStatus: "hard", HardSince: &now}); err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{}
	fanout := NewFanout(d, sender, quietLogger(), 0)
	_, err := fanout.SendTrackedHard(context.Background(), router, threadCheck, threadAlert, "", nil, false, now.Add(-time.Minute))
	if !errors.Is(err, ErrAlertSuperseded) || len(sender.sent) != 0 {
		t.Fatalf("old alert dispatched: sends=%v error=%v", sender.sent, err)
	}
}

type delayedDelivery struct{ started, release chan struct{} }

func (d delayedDelivery) SendMessage(ctx context.Context, _ int64, _ *int64, _, _ string, _ *int64) (int64, error) {
	close(d.started)
	select {
	case <-d.release:
		return 777, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func TestLateDeliveryDoesNotReplaceNewIncidentCard(t *testing.T) {
	d, router := threadSetup(t)
	now := time.Now().UTC()
	if err := d.State().Save(router, threadCheck, db.IncidentState{CurrentStatus: "hard", HardSince: &now}); err != nil {
		t.Fatal(err)
	}
	initial := &fakeSender{fail: map[int64]error{1002: &tg.APIError{Code: 429}}}
	fanout := NewFanout(d, initial, quietLogger(), 0)
	if _, err := fanout.SendTrackedHard(context.Background(), router, threadCheck, threadAlert, "", nil, false, now); err != nil {
		t.Fatal(err)
	}
	late := delayedDelivery{started: make(chan struct{}), release: make(chan struct{})}
	fanout.s = late
	worker := NewRepairs(fanout, nil, d, nil, func() time.Time { return now.Add(time.Minute) })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); worker.DeliverPending(ctx) }()
	select {
	case <-late.started:
	case <-ctx.Done():
		t.Fatal("old retry was never dispatched")
	}
	second := now.Add(time.Minute)
	if err := d.State().Save(router, threadCheck, db.IncidentState{CurrentStatus: "hard", HardSince: &second}); err != nil {
		t.Fatal(err)
	}
	if err := d.AlertMessages().Put(router, threadCheck, 1002, 888); err != nil {
		t.Fatal(err)
	}
	close(late.release)
	<-done
	card, err := d.AlertMessages().List(router, threadCheck)
	if err != nil || card[1002] != 888 {
		t.Fatalf("old response replaced newer card: %v, %v", card, err)
	}
}

func TestDuplicateRepairNoticeCannotSupersedeRunningRepair(t *testing.T) {
	ctx := context.Background()
	d, router := threadSetup(t)
	sender := &threadTG{}
	r := newTestRepairs(d, sender, fakeTexts{threadAlert, alertKB(), true}, nil)
	r.EnableOutbox()
	active := r.Begin(ctx, router, threadCheck)
	r.Begin(ctx, router, threadCheck).NotStarted(ctx, "уже идёт починка")
	active.Done(ctx, "Автор починки подтвердил VPN")
	r.DeliverPending(ctx)
	if len(sender.edits) != 2 || !strings.Contains(sender.edits[0].text, "Автор починки подтвердил VPN") {
		t.Fatalf("expected the running repair outcome, edits=%v", sender.edits)
	}
}

func TestFinalRepairCardRetriesAfterReopeningDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "notices.db")
	d, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	router, err := d.Users().Insert("router", "fixture", "198.51.100.2", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Users().SetTelegramUserID(router, 1001); err != nil {
		t.Fatal(err)
	}
	if err := d.AlertMessages().Put(router, threadCheck, 1001, 11); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	sender := &threadTG{editErr: map[int64]error{1001: &tg.APIError{Code: 500}}}
	r := newTestRepairs(d, sender, fakeTexts{threadAlert, alertKB(), true}, func() time.Time { return now })
	r.EnableOutbox()
	th := r.Begin(ctx, router, threadCheck)
	th.Progress(ctx, "Временно на резерве")
	th.Done(ctx, "VPN восстановлен")
	if len(sender.editTries) > 0 || len(sender.sends) > 0 {
		t.Fatal("repair job waited for Telegram I/O")
	}
	r.DeliverPending(ctx)
	if sender.editTries[1001] != 1 {
		t.Fatalf("edit attempts before restart: %v", sender.editTries)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d, err = db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	delete(sender.editErr, 1001)
	restarted := newTestRepairs(d, sender, nil, func() time.Time { return now.Add(time.Minute) })
	restarted.DeliverPending(ctx)
	if len(sender.sends) != 0 || len(sender.edits) != 1 || sender.edits[0].messageID != 11 || !strings.Contains(sender.edits[0].text, "VPN восстановлен") {
		t.Fatalf("expected last repair state on original card after restart, sends=%v edits=%v", sender.sends, sender.edits)
	}
}

func TestOlderRepairRetryCannotOverwriteNewResult(t *testing.T) {
	ctx := context.Background()
	d, router := threadSetup(t)
	now := time.Now().UTC()
	sender := &threadTG{editErr: map[int64]error{1001: &tg.APIError{Code: 500}}}
	r := newTestRepairs(d, sender, fakeTexts{threadAlert, alertKB(), true}, func() time.Time { return now })
	r.EnableOutbox()
	r.Begin(ctx, router, threadCheck).NeedHuman(ctx, "Первая попытка не удалась", "")
	r.DeliverPending(ctx)
	delete(sender.editErr, 1001)
	r.Begin(ctx, router, threadCheck).Done(ctx, "VPN восстановлен")
	r.DeliverPending(ctx)
	now = now.Add(time.Minute)
	r.DeliverPending(ctx)
	for i := len(sender.edits) - 1; i >= 0; i-- {
		if sender.edits[i].chatID == 1001 {
			if !strings.Contains(sender.edits[i].text, "VPN восстановлен") {
				t.Fatalf("stale retry overwrote newer outcome: %s", sender.edits[i].text)
			}
			return
		}
	}
	t.Fatal("owner's repair card was never edited")
}

func TestEditNoticeWithEmptyBaseFallsBackToSendWithoutBlankingCard(t *testing.T) {
	ctx := context.Background()
	d, router := threadSetup(t)
	now := time.Now().UTC()
	sender := &threadTG{}
	r := newTestRepairs(d, sender, fakeTexts{"", alertKB(), false}, func() time.Time { return now })
	r.Begin(ctx, router, threadCheck).Done(ctx, "VPN восстановлен")
	if len(sender.edits) != 0 {
		t.Fatalf("editMessageText called with empty base: %+v", sender.edits)
	}
	if len(sender.sends) != 2 || !strings.Contains(sender.sends[0].text, "VPN восстановлен") || !strings.Contains(sender.sends[1].text, "VPN восстановлен") {
		t.Fatalf("expected fallback sends to both recipients with repair outcome, got sends=%+v", sender.sends)
	}
}
