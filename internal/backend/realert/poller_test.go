package realert

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/alerts"
	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/internal/backend/notify"
	"github.com/Jkaotlic/wg-monitor/internal/backend/tg"
)

type fakeTG struct {
	mu        sync.Mutex
	sent      []string
	chats     []int64
	threads   []*int64
	keyboards []*tg.InlineKeyboardMarkup
	replyTos  []*int64
	sendErr   error
	// onSend -- зовётся под mu на каждой отправке (тест очереди доставки).
	onSend              func()
	queueFreeDuringSend bool
}

func (f *fakeTG) SendMessage(ctx context.Context, chatID int64, threadID *int64, text, parseMode string, replyTo *int64) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, text)
	f.chats = append(f.chats, chatID)
	f.threads = append(f.threads, threadID)
	f.replyTos = append(f.replyTos, replyTo)
	return 99, f.sendErr
}

func (f *fakeTG) SendMessageWithKeyboard(ctx context.Context, chatID int64, threadID *int64, text, parseMode string, replyTo *int64, kb *tg.InlineKeyboardMarkup) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, text)
	f.chats = append(f.chats, chatID)
	f.threads = append(f.threads, threadID)
	f.keyboards = append(f.keyboards, kb)
	f.replyTos = append(f.replyTos, replyTo)
	if f.onSend != nil {
		f.onSend()
	}
	return 99, f.sendErr
}

func (f *fakeTG) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

func newTestDB(t *testing.T) (*db.DB, int64) {
	t.Helper()
	tmp := t.TempDir() + "/test.db"
	d, err := db.Open(tmp)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	uid, err := d.Users().Insert("vasya", "rawtoken", "1.1.1.1", "nwg0")
	if err != nil {
		t.Fatal(err)
	}
	// Напоминания идут в личку получателей: без привязанного владельца слать
	// некому, и ни одно из них никуда не уйдёт.
	if err := d.Users().SetTelegramUserID(uid, 6001); err != nil {
		t.Fatal(err)
	}
	return d, uid
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }

func keyboardHasCallback(kb *tg.InlineKeyboardMarkup, callback string) bool {
	if kb == nil {
		return false
	}
	for _, row := range kb.InlineKeyboard {
		for _, btn := range row {
			if btn.CallbackData == callback {
				return true
			}
		}
	}
	return false
}

func TestTickEmptyNoCalls(t *testing.T) {
	d, _ := newTestDB(t)
	f := &fakeTG{}
	p := NewPoller(d, f, Config{RealertEvery: 6 * time.Hour, TickEvery: time.Second})
	p.tick(context.Background())
	if len(f.sent) != 0 {
		t.Errorf("expected 0 sends, got %d", len(f.sent))
	}
}

func TestTickDefersDNSRealertWhileLatestCheckIsUnverified(t *testing.T) {
	d, uid := newTestDB(t)
	f := &fakeTG{}
	p := NewPoller(d, f, Config{RealertEvery: time.Hour})
	now := time.Date(2026, 5, 26, 10, 0, 0, 0, time.UTC)
	p.SetNow(func() time.Time { return now })
	hardSince := now.Add(-2 * time.Hour)
	if err := d.State().Save(uid, "dns", db.IncidentState{
		CurrentStatus: "hard", ConsecutiveFails: 3, HardSince: &hardSince, LastAlertAt: &hardSince,
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.Events().Insert(uid, "dns", "ok", `{"unverified":true,"rkn_suspect":1}`, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	p.tick(context.Background())
	if f.count() != 0 {
		t.Fatal("unverified report must not produce a still-down DNS reminder")
	}
	if err := d.Events().Insert(uid, "dns", "fail", `{"endpoints":1,"failed_count":1}`, now); err != nil {
		t.Fatal(err)
	}
	p.tick(context.Background())
	if f.count() != 1 {
		t.Fatal("confirmed DNS failure should resume reminders")
	}
}

func TestTickDefersAnyCheckRealertWhileLatestCheckIsUnverified(t *testing.T) {
	d, uid := newTestDB(t)
	f := &fakeTG{}
	p := NewPoller(d, f, Config{RealertEvery: time.Hour})
	now := time.Date(2026, 5, 26, 10, 0, 0, 0, time.UTC)
	p.SetNow(func() time.Time { return now })
	hardSince := now.Add(-2 * time.Hour)
	for _, check := range []string{"dns_ru", "hydraroute"} {
		if err := d.State().Save(uid, check, db.IncidentState{
			CurrentStatus: "hard", ConsecutiveFails: 3, HardSince: &hardSince, LastAlertAt: &hardSince,
		}); err != nil {
			t.Fatal(err)
		}
		if err := d.Events().Insert(uid, check, "ok", `{"unverified":true}`, now.Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	p.tick(context.Background())
	if f.count() != 0 {
		t.Fatalf("unverified check must not produce reminder, got %d", f.count())
	}
}

func TestTickStaleHardSendsRealert(t *testing.T) {
	d, uid := newTestDB(t)
	f := &fakeTG{}
	p := NewPoller(d, f, Config{RealertEvery: 6 * time.Hour, TickEvery: time.Second})

	hardSince := time.Now().Add(-7 * time.Hour)
	lastAlert := time.Now().Add(-7 * time.Hour)
	err := d.State().Save(uid, "awg_handshake", db.IncidentState{
		UserID: uid, CheckName: "awg_handshake", CurrentStatus: "hard",
		ConsecutiveFails: 3, HardSince: &hardSince, LastAlertAt: &lastAlert,
	})
	if err != nil {
		t.Fatal(err)
	}

	p.tick(context.Background())

	if len(f.sent) != 1 {
		t.Fatalf("expected 1 realert, got %d", len(f.sent))
	}
	if !strings.Contains(f.sent[0], "Всё ещё:") {
		t.Errorf("missing realert marker in: %q", f.sent[0])
	}
	if !strings.Contains(f.sent[0], "#1") {
		t.Errorf("expected re-alert counter '#1' (7h since), got: %q", f.sent[0])
	}

	st, _ := d.State().Get(uid, "awg_handshake")
	if st.LastAlertAt == nil || time.Since(*st.LastAlertAt) > time.Minute {
		t.Errorf("LastAlertAt should be updated to recent, got %v", st.LastAlertAt)
	}
}

func TestTickDNSRealertCarriesSilenceKeyboard(t *testing.T) {
	d, uid := newTestDB(t)
	f := &fakeTG{}
	p := NewPoller(d, f, Config{RealertEvery: time.Hour, TickEvery: time.Second})

	now := time.Date(2026, 5, 26, 10, 0, 0, 0, time.UTC)
	p.SetNow(func() time.Time { return now })
	hardSince := now.Add(-3 * time.Hour)
	lastAlert := now.Add(-2 * time.Hour)
	if err := d.State().Save(uid, "dns", db.IncidentState{
		UserID: uid, CheckName: "dns", CurrentStatus: "hard",
		ConsecutiveFails: 20, HardSince: &hardSince, LastAlertAt: &lastAlert,
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.Events().Insert(uid, "dns", "fail", `{"endpoints":4,"failed_count":2}`, now.Add(-30*time.Second)); err != nil {
		t.Fatal(err)
	}

	p.tick(context.Background())

	if len(f.keyboards) != 1 || f.keyboards[0] == nil {
		t.Fatalf("expected realert inline keyboard, got %+v", f.keyboards)
	}
	// STILL-DOWN reminder speaks the same dictionary as the original HARD
	// alert now: только «Тише на час», без ack/mute/history.
	want := map[string]bool{
		"silence:" + itoa(uid) + ":dns:1h": true,
	}
	for _, row := range f.keyboards[0].InlineKeyboard {
		for _, b := range row {
			delete(want, b.CallbackData)
		}
	}
	for cb := range want {
		t.Errorf("missing realert button %s in %+v", cb, f.keyboards[0])
	}
	for _, row := range f.keyboards[0].InlineKeyboard {
		for _, b := range row {
			if b.CallbackData == "silence:"+itoa(uid)+":dns:4h" || b.CallbackData == "silence:"+itoa(uid)+":dns:24h" || b.CallbackData == "ack:"+itoa(uid)+":dns" {
				t.Errorf("stale realert button survived simplification: %+v", b)
			}
		}
	}
}

// TestTickRealertCarriesOnlyAppAndSilence proves a STILL-DOWN reminder for a
// tunnel_* check carries the same two-button keyboard as the original HARD
// alert -- «Открыть в приложении» + «Тише на час». Previously the reminder
// shipped extra per-tunnel action buttons (restart/diag/pingcheck); those
// moved into the app along with everything else under alerts.
func TestTickRealertCarriesOnlyAppAndSilence(t *testing.T) {
	d, uid := newTestDB(t)
	f := &fakeTG{}
	p := NewPoller(d, f, Config{RealertEvery: time.Hour, TickEvery: time.Second, MiniAppBaseURL: "https://example.com"})

	now := time.Date(2026, 5, 26, 10, 0, 0, 0, time.UTC)
	p.SetNow(func() time.Time { return now })
	hardSince := now.Add(-3 * time.Hour)
	lastAlert := now.Add(-2 * time.Hour)
	if err := d.State().Save(uid, "tunnel_awg11", db.IncidentState{
		UserID: uid, CheckName: "tunnel_awg11", CurrentStatus: "hard",
		ConsecutiveFails: 8, HardSince: &hardSince, LastAlertAt: &lastAlert,
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.Events().Insert(uid, "tunnel_awg11", "fail", `{"tunnel_name":"amnezia","interface":"nwg1","handshake_age_sec":900}`, now.Add(-30*time.Second)); err != nil {
		t.Fatal(err)
	}

	p.tick(context.Background())

	if len(f.keyboards) != 1 || f.keyboards[0] == nil {
		t.Fatalf("expected realert inline keyboard, got %+v", f.keyboards)
	}
	kb := f.keyboards[0]
	totalButtons := 0
	var webAppURL string
	forbidden := []string{"restart_tunnel", "diag_now", "pingcheck_now", "force_recheck", "maint_restart", "ack", "mute", "history"}
	for _, row := range kb.InlineKeyboard {
		for _, b := range row {
			totalButtons++
			if b.WebApp != nil {
				webAppURL = b.WebApp.URL
			}
			for _, prefix := range forbidden {
				if strings.HasPrefix(b.CallbackData, prefix) {
					t.Errorf("tunnel realert carries removed command button: %+v", b)
				}
			}
		}
	}
	if totalButtons != 2 {
		t.Fatalf("expected exactly 2 buttons (app + silence), got %d: %+v", totalButtons, kb)
	}
	wantURL := "https://example.com/miniapp/?router=" + itoa(uid)
	if webAppURL != wantURL {
		t.Errorf("web_app URL = %q, want %q", webAppURL, wantURL)
	}
	if !keyboardHasCallback(kb, "silence:"+itoa(uid)+":tunnel_awg11:1h") {
		t.Errorf("missing silence button in %+v", kb)
	}
}

func TestTickRealertSkipsMutedRecipient(t *testing.T) {
	d, uid := newTestDB(t)
	// Владелец выключил уведомления по этому роутеру -- напоминания тоже
	// перестают приходить: тумблер один на все уведомления о роутере.
	if err := d.NotifyMutes().SetMuted(6001, uid, true); err != nil {
		t.Fatal(err)
	}
	f := &fakeTG{}
	now := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	stageIncident(t, d, uid, now, 5*time.Hour, 70*time.Minute)

	pollerAt(d, f, now).tick(context.Background())

	if f.count() != 0 {
		t.Fatalf("заглушившему ушло %d напоминаний", f.count())
	}
}

func TestLastKnownCheckLogsMalformedDetailsJSON(t *testing.T) {
	d, uid := newTestDB(t)
	now := time.Date(2026, 5, 26, 10, 0, 0, 0, time.UTC)
	if err := d.Events().Insert(uid, "dns", "fail", `{"broken":`, now); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	p := NewPoller(d, &fakeTG{}, Config{})
	got := p.lastKnownCheck(uid, "dns")

	if got.Name != "dns" || got.Status != "fail" {
		t.Fatalf("lastKnownCheck returned wrong check: %+v", got)
	}
	if !strings.Contains(logs.String(), "details_json unmarshal failed") {
		t.Fatalf("malformed details_json should be logged, got logs: %s", logs.String())
	}
}

func TestTickMobileHardUsesMobileRealertCadence(t *testing.T) {
	d, _ := newTestDB(t)
	uid, err := d.Users().InsertWithKind("car4", "mobiletoken", "1.1.1.1", "nwg0", db.KindMobile)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Users().SetTelegramUserID(uid, 6002); err != nil {
		t.Fatal(err)
	}
	f := &fakeTG{}
	p := NewPoller(d, f, Config{
		RealertEvery:       time.Hour,
		MobileRealertEvery: 6 * time.Hour,
		TickEvery:          time.Second,
	})
	now := time.Date(2026, 5, 22, 12, 0, 0, 0, time.UTC)
	p.SetNow(func() time.Time { return now })

	hardSince := now.Add(-8 * time.Hour)
	lastAlert := now.Add(-2 * time.Hour)
	if err := d.State().Save(uid, "awg_handshake", db.IncidentState{
		UserID: uid, CheckName: "awg_handshake", CurrentStatus: "hard",
		ConsecutiveFails: 6, HardSince: &hardSince, LastAlertAt: &lastAlert,
	}); err != nil {
		t.Fatal(err)
	}

	p.tick(context.Background())
	if got := f.count(); got != 0 {
		t.Fatalf("mobile HARD should wait for mobile cadence, sent %d reminders", got)
	}

	lastAlert = now.Add(-7 * time.Hour)
	if err := d.State().Save(uid, "awg_handshake", db.IncidentState{
		UserID: uid, CheckName: "awg_handshake", CurrentStatus: "hard",
		ConsecutiveFails: 6, HardSince: &hardSince, LastAlertAt: &lastAlert,
	}); err != nil {
		t.Fatal(err)
	}
	p.tick(context.Background())
	if got := f.count(); got != 1 {
		t.Fatalf("mobile HARD past mobile cadence should send one reminder, got %d", got)
	}
}

func TestTickSilencedSkipped(t *testing.T) {
	d, uid := newTestDB(t)
	f := &fakeTG{}
	p := NewPoller(d, f, Config{RealertEvery: 6 * time.Hour, TickEvery: time.Second})

	hardSince := time.Now().Add(-7 * time.Hour)
	lastAlert := time.Now().Add(-7 * time.Hour)
	silenced := time.Now().Add(2 * time.Hour)
	err := d.State().Save(uid, "awg_handshake", db.IncidentState{
		UserID: uid, CheckName: "awg_handshake", CurrentStatus: "hard",
		HardSince: &hardSince, LastAlertAt: &lastAlert, SilencedUntil: &silenced,
	})
	if err != nil {
		t.Fatal(err)
	}

	p.tick(context.Background())
	if len(f.sent) != 0 {
		t.Errorf("silenced HARD should not realert, got %d sends", len(f.sent))
	}
}

func TestTickAckedSkipped(t *testing.T) {
	d, uid := newTestDB(t)
	f := &fakeTG{}
	p := NewPoller(d, f, Config{RealertEvery: 6 * time.Hour, TickEvery: time.Second})

	hardSince := time.Now().Add(-7 * time.Hour)
	lastAlert := time.Now().Add(-7 * time.Hour)
	err := d.State().Save(uid, "awg_handshake", db.IncidentState{
		UserID: uid, CheckName: "awg_handshake", CurrentStatus: "hard",
		HardSince: &hardSince, LastAlertAt: &lastAlert, Acked: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	p.tick(context.Background())
	if len(f.sent) != 0 {
		t.Errorf("acked HARD should not realert, got %d sends", len(f.sent))
	}
}

func TestTickSendErrorPreservesLastAlertAt(t *testing.T) {
	d, uid := newTestDB(t)
	f := &fakeTG{sendErr: tg.NotSent(errors.New("tg flap"))}
	p := NewPoller(d, f, Config{RealertEvery: 6 * time.Hour, TickEvery: time.Second})

	hardSince := time.Now().Add(-7 * time.Hour)
	origLastAlert := time.Now().Add(-7 * time.Hour)
	err := d.State().Save(uid, "awg_handshake", db.IncidentState{
		UserID: uid, CheckName: "awg_handshake", CurrentStatus: "hard",
		HardSince: &hardSince, LastAlertAt: &origLastAlert,
	})
	if err != nil {
		t.Fatal(err)
	}

	p.tick(context.Background())

	st, _ := d.State().Get(uid, "awg_handshake")
	if st.LastAlertAt == nil {
		t.Fatal("LastAlertAt nil")
	}
	if time.Since(*st.LastAlertAt) < 6*time.Hour {
		t.Errorf("LastAlertAt should NOT have advanced after send error, but it did: %v", st.LastAlertAt)
	}
}

func TestTickAmbiguousSendAdvancesLastAlertAt(t *testing.T) {
	d, uid := newTestDB(t)
	f := &fakeTG{sendErr: context.DeadlineExceeded}
	now := time.Now().UTC().Truncate(time.Second)
	p := NewPoller(d, f, Config{RealertEvery: 6 * time.Hour, TickEvery: time.Second})
	p.SetNow(func() time.Time { return now })
	hardSince := now.Add(-7 * time.Hour)
	lastAlert := now.Add(-7 * time.Hour)
	if err := d.State().Save(uid, "awg_handshake", db.IncidentState{
		UserID: uid, CheckName: "awg_handshake", CurrentStatus: "hard",
		ConsecutiveFails: 3, HardSince: &hardSince, LastAlertAt: &lastAlert,
	}); err != nil {
		t.Fatal(err)
	}

	p.tick(context.Background())
	st, err := d.State().Get(uid, "awg_handshake")
	if err != nil {
		t.Fatal(err)
	}
	if st.LastAlertAt == nil || !st.LastAlertAt.Equal(now) {
		t.Fatalf("ambiguous send did not consume alert slot: %v", st.LastAlertAt)
	}
}

func TestTickAmbiguousRateLimitStillPausesBatch(t *testing.T) {
	d, uid := newTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	hardSince := now.Add(-7 * time.Hour)
	lastAlert := now.Add(-7 * time.Hour)
	if err := d.State().Save(uid, "dns", db.IncidentState{
		UserID: uid, CheckName: "dns", CurrentStatus: "hard",
		HardSince: &hardSince, LastAlertAt: &lastAlert,
	}); err != nil {
		t.Fatal(err)
	}
	rateErr := &tg.APIError{Method: "sendMessage", Code: 429, RetryAfter: 30 * time.Second}
	ambiguousRateErr := fmt.Errorf("%w: %w", notify.ErrNoneDelivered,
		errors.Join(context.DeadlineExceeded, fmt.Errorf("%w: %w", tg.ErrMaybeDelivered, rateErr)))
	p := NewPoller(d, &fakeTG{}, Config{RealertEvery: 6 * time.Hour})
	p.SetNotifySink(&spySink{sendErr: ambiguousRateErr})
	p.SetNow(func() time.Time { return now })
	p.tick(context.Background())
	st, err := d.State().Get(uid, "dns")
	if err != nil {
		t.Fatal(err)
	}
	if st.LastAlertAt == nil || !st.LastAlertAt.Equal(now) {
		t.Fatalf("ambiguous delivery was not consumed: %v", st.LastAlertAt)
	}
	if !p.rateLimitActive(now.Add(10 * time.Second)) {
		t.Fatal("mixed ambiguous+429 result did not activate rate-limit pause")
	}
}

func TestTickMobileUsesShorterCadenceForSQLCutoff(t *testing.T) {
	d, err := db.Open(t.TempDir() + "/mobile.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	uid, err := d.Users().InsertWithKind("mobile", "rawtoken", "1.1.1.1", "nwg0", db.KindMobile)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Users().SetTelegramUserID(uid, 6001); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	hardSince := now.Add(-2 * time.Hour)
	lastAlert := now.Add(-40 * time.Minute)
	if err := d.State().Save(uid, "dns", db.IncidentState{
		UserID: uid, CheckName: "dns", CurrentStatus: "hard",
		HardSince: &hardSince, LastAlertAt: &lastAlert,
	}); err != nil {
		t.Fatal(err)
	}
	f := &fakeTG{}
	p := NewPoller(d, f, Config{RealertEvery: 6 * time.Hour, MobileRealertEvery: 30 * time.Minute})
	p.SetNow(func() time.Time { return now })
	p.tick(context.Background())
	if f.count() != 1 {
		t.Fatalf("mobile reminder count=%d, want 1", f.count())
	}
}

func TestTickStopsBatchOnTelegramRateLimit(t *testing.T) {
	d, uid := newTestDB(t)
	secondUID, err := d.Users().Insert("petya", "rawtoken2", "1.1.1.2", "nwg1")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeTG{sendErr: &tg.APIError{
		Method:      "sendMessage",
		Code:        429,
		Description: "Too Many Requests",
		RetryAfter:  30 * time.Second,
	}}
	p := NewPoller(d, f, Config{RealertEvery: time.Hour, TickEvery: time.Second})

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	p.SetNow(func() time.Time { return now })
	hardSince := now.Add(-3 * time.Hour)
	lastAlert := now.Add(-2 * time.Hour)
	for _, tc := range []struct {
		userID int64
		check  string
	}{
		{uid, "awg_handshake"},
		{secondUID, "dns"},
	} {
		if err := d.State().Save(tc.userID, tc.check, db.IncidentState{
			UserID: tc.userID, CheckName: tc.check, CurrentStatus: "hard",
			HardSince: &hardSince, LastAlertAt: &lastAlert,
		}); err != nil {
			t.Fatal(err)
		}
	}

	p.tick(context.Background())

	if got := f.count(); got != 1 {
		t.Fatalf("429 should stop the current reminder batch after one attempt, got %d sends", got)
	}
	f.sendErr = nil
	now = now.Add(10 * time.Second)
	p.tick(context.Background())
	if got := f.count(); got != 1 {
		t.Fatalf("retry_after pause should suppress sends inside the window, got %d sends", got)
	}
	for _, tc := range []struct {
		userID int64
		check  string
	}{
		{uid, "awg_handshake"},
		{secondUID, "dns"},
	} {
		st, err := d.State().Get(tc.userID, tc.check)
		if err != nil {
			t.Fatal(err)
		}
		if st.LastAlertAt == nil || !st.LastAlertAt.Equal(lastAlert) {
			t.Fatalf("%s LastAlertAt advanced despite rate limit: got %v want %v", tc.check, st.LastAlertAt, lastAlert)
		}
	}
}

// TEST-03: cover Run() and WaitForExit() - previously 0%.
// Run for ~100ms with TickEvery=25ms and verify the goroutine actually fired
// at least once through the fake TG sender.
func TestPoller_Run_FiresOncePerInterval(t *testing.T) {
	d, uid := newTestDB(t)
	f := &fakeTG{}
	p := NewPoller(d, f, Config{RealertEvery: 6 * time.Hour, TickEvery: 25 * time.Millisecond})

	hardSince := time.Now().Add(-7 * time.Hour)
	lastAlert := time.Now().Add(-7 * time.Hour)
	if err := d.State().Save(uid, "awg_handshake", db.IncidentState{
		UserID: uid, CheckName: "awg_handshake", CurrentStatus: "hard",
		ConsecutiveFails: 3, HardSince: &hardSince, LastAlertAt: &lastAlert,
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	// Give the ticker enough wall-time for >= 2 fires (~3-4 expected at 25ms cadence).
	time.Sleep(110 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned err: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not return after cancel")
	}
	p.WaitForExit() // must be idempotent / non-blocking after Run returned

	// After the very first send LastAlertAt is bumped to "now", so subsequent
	// ticks within the same RealertEvery window won't pick it up via StaleHards.
	// The contract here is that Run() actually invoked tick() at least once,
	// proving the goroutine plumbing works (this is what TEST-03 cares about).
	if got := f.count(); got < 1 {
		t.Fatalf("Run produced no sends — ticker did not fire at all (got %d)", got)
	}
}

func TestPoller_Run_ExitsImmediatelyOnCancelledContext(t *testing.T) {
	d, _ := newTestDB(t)
	p := NewPoller(d, &fakeTG{}, Config{RealertEvery: 6 * time.Hour, TickEvery: time.Hour})

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before Run starts the loop

	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned err: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not honor pre-cancelled context")
	}
	p.WaitForExit()
}

// TEST-03: neighborSummaries was 9.5%. Cover all three branches.
func TestNeighborSummaries_NonTunnelReturnsNil(t *testing.T) {
	d, uid := newTestDB(t)
	p := NewPoller(d, &fakeTG{}, Config{RealertEvery: 6 * time.Hour, TickEvery: time.Hour})

	if got := p.neighborSummaries(uid, "awg_handshake"); got != nil {
		t.Fatalf("non-tunnel check should return nil, got %v", got)
	}
	if got := p.neighborSummaries(uid, "agent_heartbeat"); got != nil {
		t.Fatalf("non-tunnel check should return nil, got %v", got)
	}
}

func TestNeighborSummaries_DNSGetsTunnelContext(t *testing.T) {
	d, uid := newTestDB(t)
	p := NewPoller(d, &fakeTG{}, Config{RealertEvery: 6 * time.Hour, TickEvery: time.Hour})
	now := time.Now().UTC()
	if err := d.Events().Insert(uid, "tunnel_awg13", "ok", `{"tunnel_name":"Germany backup","ndms_name":"Wireguard3","interface":"nwg3","handshake_age_sec":12}`, now); err != nil {
		t.Fatal(err)
	}

	got := p.neighborSummaries(uid, "dns")
	if len(got) != 1 {
		t.Fatalf("dns should receive tunnel context, got %+v", got)
	}
	if got[0].TunnelName != "Germany backup" || got[0].NDMSName != "Wireguard3" || got[0].Interface != "nwg3" {
		t.Fatalf("bad dns tunnel context: %+v", got[0])
	}
}

func TestNeighborSummaries_NoNeighborsReturnsEmpty(t *testing.T) {
	d, uid := newTestDB(t)
	p := NewPoller(d, &fakeTG{}, Config{RealertEvery: 6 * time.Hour, TickEvery: time.Hour})

	// No tunnel_* events at all → LatestEventsByPrefix returns empty slice.
	got := p.neighborSummaries(uid, "tunnel_awg11")
	if len(got) != 0 {
		t.Fatalf("expected no neighbors, got %d: %v", len(got), got)
	}
}

func TestNeighborSummaries_ReturnsSiblingsWithDetails(t *testing.T) {
	d, uid := newTestDB(t)
	p := NewPoller(d, &fakeTG{}, Config{RealertEvery: 6 * time.Hour, TickEvery: time.Hour})

	// Three tunnel_* events; one is the queried check (must be excluded), two
	// are siblings — one with full details JSON, one with empty details.
	d.Events().Insert(uid, "tunnel_awg11", "fail",
		`{"tunnel_name":"AmericaSrv","interface":"awg11","handshake_age_sec":120}`,
		time.Now().UTC())
	d.Events().Insert(uid, "tunnel_awg12", "ok",
		`{"tunnel_name":"GermanySrv","interface":"awg12","handshake_age_sec":5}`,
		time.Now().UTC())
	d.Events().Insert(uid, "tunnel_awg13", "ok", "", time.Now().UTC())

	got := p.neighborSummaries(uid, "tunnel_awg11")
	if len(got) != 2 {
		t.Fatalf("expected 2 neighbors (excluding queried), got %d: %v", len(got), got)
	}
	// Siblings come back without a guaranteed order — index by check name.
	byName := map[string]int{}
	for i, ns := range got {
		byName[ns.CheckName] = i
	}
	g12, ok := byName["tunnel_awg12"]
	if !ok {
		t.Fatalf("missing tunnel_awg12 sibling: %v", got)
	}
	if got[g12].TunnelName != "GermanySrv" || got[g12].Interface != "awg12" || got[g12].HandshakeAge != 5 {
		t.Errorf("sibling tunnel_awg12 details parsed wrong: %+v", got[g12])
	}
	if got[g12].Status != "ok" {
		t.Errorf("sibling tunnel_awg12 status: want ok, got %q", got[g12].Status)
	}
	g13, ok := byName["tunnel_awg13"]
	if !ok {
		t.Fatalf("missing tunnel_awg13 sibling: %v", got)
	}
	// Empty details JSON branch — name/interface/age stay zero, status is set.
	if got[g13].TunnelName != "" || got[g13].Interface != "" || got[g13].HandshakeAge != 0 {
		t.Errorf("sibling with empty details_json should have zero metadata: %+v", got[g13])
	}
	if got[g13].Status != "ok" {
		t.Errorf("sibling tunnel_awg13 status: want ok, got %q", got[g13].Status)
	}
	if _, queriedLeaked := byName["tunnel_awg11"]; queriedLeaked {
		t.Error("queried tunnel must be excluded from neighbor list")
	}
}

// Напоминания -- тоже «всё подряд» для админа: роутер чужой, админ получает
// напоминание с кнопкой выключения, владелец -- без неё.
func TestTickRealertReachesAdmin(t *testing.T) {
	d, uid := newTestDB(t) // владелец 6001
	f := &fakeTG{}
	now := time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)
	stageIncident(t, d, uid, now, 5*time.Hour, 70*time.Minute)
	p := NewPoller(d, f, Config{RealertEvery: time.Hour, TickEvery: time.Second, AdminUserID: 9000})
	p.SetNow(func() time.Time { return now })

	p.tick(context.Background())

	f.mu.Lock()
	defer f.mu.Unlock()
	byChat := map[int64]*tg.InlineKeyboardMarkup{}
	for i, c := range f.chats {
		byChat[c] = f.keyboards[i]
	}
	if len(f.chats) != 2 {
		t.Fatalf("напоминаний %d в чаты %v, ждали владельцу и админу", len(f.chats), f.chats)
	}
	if !keyboardHasCallback(byChat[9000], "nmute:"+itoa(uid)) {
		t.Fatalf("у админа нет кнопки выключения: %+v", byChat[9000])
	}
	if keyboardHasCallback(byChat[6001], "nmute:"+itoa(uid)) {
		t.Fatal("у владельца кнопка выключения админа")
	}
}

// Агент после перезапуска шлёт строки resolver_guard с ready:false («ещё не
// прочитал настройки»): это не ответ о DNS, и автомат тревог их пропускает.
// Напоминание обязано строиться из последней строки с настоящей аварией, а не
// из такой пустышки со статусом ok.
func TestLastKnownCheckSkipsResolverGuardNotReadyRows(t *testing.T) {
	d, uid := newTestDB(t)
	now := time.Date(2026, 5, 26, 10, 0, 0, 0, time.UTC)
	if err := d.Events().Insert(uid, "resolver_guard", "fail", `{"mode":"fallback","ready":true}`, now.Add(-10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := d.Events().Insert(uid, "resolver_guard", "ok", `{"ready":false}`, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	p := NewPoller(d, &fakeTG{}, Config{})
	got := p.lastKnownCheck(uid, "resolver_guard")

	if got.Status != "fail" || got.Details["mode"] != "fallback" {
		t.Fatalf("напоминание построено не из настоящей аварии: %+v", got)
	}
}

// Остальные проверки берут просто последнюю строку, как и раньше.
func TestLastKnownCheckOtherChecksTakeLatestRow(t *testing.T) {
	d, uid := newTestDB(t)
	now := time.Date(2026, 5, 26, 10, 0, 0, 0, time.UTC)
	_ = d.Events().Insert(uid, "dns", "fail", `{"a":1}`, now.Add(-10*time.Minute))
	_ = d.Events().Insert(uid, "dns", "ok", `{"ready":false}`, now.Add(-time.Minute))
	p := NewPoller(d, &fakeTG{}, Config{})
	if got := p.lastKnownCheck(uid, "dns"); got.Status != "ok" {
		t.Fatalf("got %+v", got)
	}
}

// Напоминание bypass_leak называет запасной VPN-туннель так же, как первая
// тревога: соседи -- VPN-туннели роутера, кроме несущего.
func TestNeighborsFor_BypassLeakExcludesCarrier(t *testing.T) {
	d, uid := newTestDB(t)
	p := NewPoller(d, &fakeTG{}, Config{RealertEvery: 6 * time.Hour, TickEvery: time.Hour})
	now := time.Now().UTC()
	if err := d.Events().Insert(uid, "tunnel_awg12", "ok", `{"tunnel_name":"Франкфурт"}`, now); err != nil {
		t.Fatal(err)
	}
	if err := d.Events().Insert(uid, "tunnel_awg10", "ok", `{"tunnel_name":"Амстердам"}`, now); err != nil {
		t.Fatal(err)
	}
	got := p.neighborsFor(uid, "bypass_leak", map[string]any{"tunnel_id": "awg12"})
	if len(got) != 1 || got[0].CheckName != "tunnel_awg10" {
		t.Fatalf("want только tunnel_awg10, got %+v", got)
	}
}

// Ревью v0.56, M4: пока alerts.bypass_leak.enabled=false (тихий режим),
// напоминаний по bypass_leak нет -- как нет и первой тревоги (handler.go).
// Открытая HARD-строка могла остаться с тех пор, как флаг был включён.
func TestTickBypassLeakRealertOnlyWhenEnabled(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		d, uid := newTestDB(t)
		f := &fakeTG{}
		p := NewPoller(d, f, Config{RealertEvery: 6 * time.Hour, TickEvery: time.Second, BypassLeakEnabled: enabled})
		hardSince := time.Now().Add(-7 * time.Hour)
		lastAlert := time.Now().Add(-7 * time.Hour)
		for _, name := range []string{alerts.BypassLeakCheck, "awg_handshake"} {
			if err := d.State().Save(uid, name, db.IncidentState{
				UserID: uid, CheckName: name, CurrentStatus: "hard",
				ConsecutiveFails: 3, HardSince: &hardSince, LastAlertAt: &lastAlert,
			}); err != nil {
				t.Fatal(err)
			}
		}
		p.tick(context.Background())
		want := 1
		if enabled {
			want = 2
		}
		if len(f.sent) != want {
			t.Fatalf("enabled=%v: напоминаний %d, ждали %d: %q", enabled, len(f.sent), want, f.sent)
		}
		st, _ := d.State().Get(uid, alerts.BypassLeakCheck)
		if !enabled && st.LastAlertAt != nil && time.Since(*st.LastAlertAt) < time.Minute {
			t.Fatal("тихий режим: LastAlertAt по bypass_leak сдвинут, будто напоминание ушло")
		}
	}
}
