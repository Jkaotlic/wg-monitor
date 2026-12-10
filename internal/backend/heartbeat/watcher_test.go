// internal/backend/heartbeat/watcher_test.go
package heartbeat

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/internal/backend/notify"
)

// failingOffline -- отправка, которая всегда падает с заданной ошибкой.
type failingOffline struct{ err error }

func (f failingOffline) SendBackOnline(context.Context, int64, string, time.Time) error {
	return f.err
}

func (f failingOffline) SendOffline(context.Context, int64, string, time.Duration) error {
	return f.err
}

// В проде offline_errors_total рос на каждом обходе, а причина лежала только
// в docker-логе Pi, куда оператор удалённо не дотягивается. Сторож обязан
// помнить последнюю ошибку сам -- с именем роутера и без токена бота.
func TestWatcherRemembersLastOfflineError(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	tok := "5555555555555555555555555555555555555555555555555555555555555555"
	uid, err := d.Users().Insert("router-a", tok, "198.51.100.10", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := d.Events().Insert(uid, "agent_heartbeat", "ok", "", now.Add(-10*time.Minute)); err != nil {
		t.Fatal(err)
	}

	sendErr := errors.New(`telegram sendMessage: Post "https://api.telegram.org/bot123:ABC/sendMessage?token=s3cr3t-value": dial tcp: i/o timeout`)
	w := NewWatcher(d, failingOffline{err: sendErr}, Config{StaleAfter: 5 * time.Minute, ScanEvery: time.Hour})

	if nick, text, at := w.LastOfflineError(); nick != "" || text != "" || !at.IsZero() {
		t.Fatalf("до первой ошибки помнить нечего: %q %q %v", nick, text, at)
	}

	driveScan(w, now)

	nick, text, at := w.LastOfflineError()
	if nick != "router-a" {
		t.Fatalf("роутер: %q, ждали router-a", nick)
	}
	if text == "" {
		t.Fatal("причина потерялась")
	}
	for _, secret := range []string{"bot123:ABC", "ABC", "s3cr3t-value"} {
		if strings.Contains(text, secret) {
			t.Fatalf("в тексте ошибки утёк секрет %q: %s", secret, text)
		}
	}
	if !strings.Contains(text, "i/o timeout") {
		t.Fatalf("маскировка съела саму причину: %s", text)
	}
	if !at.Equal(now) {
		t.Fatalf("время ошибки: %v, ждали %v", at, now)
	}
}

// Ответ Telegram может быть длинным; в сводку идёт не больше 300 символов, и
// обрезка не должна рвать многобайтные буквы.
func TestWatcherLastOfflineErrorIsTruncated(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	tok := "6666666666666666666666666666666666666666666666666666666666666666"
	uid, err := d.Users().Insert("router-b", tok, "198.51.100.11", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := d.Events().Insert(uid, "agent_heartbeat", "ok", "", now.Add(-10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	long := errors.New(strings.Repeat("ошибка ", 200))
	w := NewWatcher(d, failingOffline{err: long}, Config{StaleAfter: 5 * time.Minute, ScanEvery: time.Hour})

	driveScan(w, now)

	_, text, _ := w.LastOfflineError()
	if n := len([]rune(text)); n == 0 || n > 300 {
		t.Fatalf("длина текста %d символов, ждали 1..300", n)
	}
	if !strings.HasPrefix(text, "ошибка") || strings.ContainsRune(text, '�') {
		t.Fatalf("обрезка испортила текст: %q", text)
	}
}

type fakeOffline struct {
	mu    sync.Mutex
	calls []callRec
	back  []int64 // кому ушло «снова на связи»
}

type callRec struct {
	userID int64
	nick   string
	since  time.Duration
}

func (f *fakeOffline) SendOffline(_ context.Context, uid int64, nick string, since time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, callRec{uid, nick, since})
	return nil
}

func (f *fakeOffline) SendBackOnline(_ context.Context, uid int64, nick string, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.back = append(f.back, uid)
	return nil
}

func (f *fakeOffline) snapshot() []callRec {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]callRec, len(f.calls))
	copy(out, f.calls)
	return out
}

// driveScan invokes scan synchronously with a fixed wall-clock. Avoids the
// flaky time.Sleep dance against Run's goroutine ticker.
func driveScan(w *Watcher, fixed time.Time) {
	w.SetNow(func() time.Time { return fixed })
	w.scan(context.Background())
}

func TestWatcherFiresOnceAfterStaleness(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "t.db"))
	defer d.Close()
	tok := "0000000000000000000000000000000000000000000000000000000000000000"
	uid, _ := d.Users().Insert("vasya", tok, "1.1.1.1", "awg0")
	now := time.Now().UTC()
	old := now.Add(-10 * time.Minute)
	d.Events().Insert(uid, "agent_heartbeat", "ok", "", old)

	off := &fakeOffline{}
	w := NewWatcher(d, off, Config{StaleAfter: 5 * time.Minute, ScanEvery: time.Hour})

	driveScan(w, now)

	calls := off.snapshot()
	if len(calls) != 1 {
		t.Fatalf("expected exactly 1 offline notice, got %d", len(calls))
	}
	if calls[0].nick != "vasya" {
		t.Fatalf("nick: %s", calls[0].nick)
	}

	// Second scan at the same instant must not refire (cooldown / dedup logic).
	driveScan(w, now)
	if got := len(off.snapshot()); got != 1 {
		t.Fatalf("expected dedup to keep 1 call, got %d", got)
	}
}

func TestWatcherDoesNotFireWhenFresh(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "t.db"))
	defer d.Close()
	tok := "1111111111111111111111111111111111111111111111111111111111111111"
	uid, _ := d.Users().Insert("vasya", tok, "1.1.1.1", "awg0")
	now := time.Now().UTC()
	d.Events().Insert(uid, "agent_heartbeat", "ok", "", now)

	off := &fakeOffline{}
	w := NewWatcher(d, off, Config{StaleAfter: 5 * time.Minute, ScanEvery: time.Hour})

	driveScan(w, now)

	if got := len(off.snapshot()); got != 0 {
		t.Fatalf("got %d calls for fresh user", got)
	}
}

func TestWatcherMobileUsesLongerGrace(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "t.db"))
	defer d.Close()
	tok := "ee44ee44ee44ee44ee44ee44ee44ee44ee44ee44ee44ee44ee44ee44ee44ee44"
	uid, err := d.Users().InsertWithKind("client-h", tok, "1.1.1.1", "nwg0", db.KindMobile)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	// Last event 30 minutes ago — over the static 5min threshold but well
	// inside the mobile 60min threshold. Watcher must NOT alert.
	d.Events().Insert(uid, "agent_heartbeat", "ok", "", now.Add(-30*time.Minute))

	off := &fakeOffline{}
	w := NewWatcher(d, off, Config{
		StaleAfterStatic: 5 * time.Minute,
		StaleAfterMobile: 60 * time.Minute,
		MobileLifecycle:  false, // explicitly legacy: this test asserts the StaleAfterMobile path
		ScanEvery:        time.Hour,
	})

	driveScan(w, now)

	if got := len(off.snapshot()); got != 0 {
		t.Fatalf("got %d offline calls for mobile user inside grace window", got)
	}
}

func TestWatcherMobileFiresAfterMobileThreshold(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "t.db"))
	defer d.Close()
	tok := "ff55ff55ff55ff55ff55ff55ff55ff55ff55ff55ff55ff55ff55ff55ff55ff55"
	uid, _ := d.Users().InsertWithKind("carvan2", tok, "1.1.1.1", "nwg0", db.KindMobile)
	now := time.Now().UTC()
	// 90min ago — past the mobile threshold. Watcher should fire.
	d.Events().Insert(uid, "agent_heartbeat", "ok", "", now.Add(-90*time.Minute))

	off := &fakeOffline{}
	w := NewWatcher(d, off, Config{
		StaleAfterStatic: 5 * time.Minute,
		StaleAfterMobile: 60 * time.Minute,
		MobileLifecycle:  false, // explicitly legacy: this test asserts the StaleAfterMobile path
		ScanEvery:        time.Hour,
	})

	driveScan(w, now)

	if got := len(off.snapshot()); got == 0 {
		t.Fatal("expected mobile router to alert past its threshold")
	}
}

func TestWatcherSuppressesOfflineAfterResume(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "t.db"))
	defer d.Close()
	tok := "1010101010101010101010101010101010101010101010101010101010101010"
	uid, _ := d.Users().Insert("vasya", tok, "1.1.1.1", "awg0")
	t0 := time.Now().UTC()
	d.Events().Insert(uid, "agent_heartbeat", "ok", "", t0.Add(-10*time.Minute))

	off := &fakeOffline{}
	w := NewWatcher(d, off, Config{
		StaleAfterStatic: 5 * time.Minute,
		ResumeGrace:      200 * time.Millisecond,
		ScanEvery:        time.Hour,
	})

	// Pin clock to t0 for MarkResumed and the in-grace scan.
	w.SetNow(func() time.Time { return t0 })
	w.MarkResumed(uid)
	w.scan(context.Background())

	if got := len(off.snapshot()); got != 0 {
		t.Fatalf("OFFLINE fired during resume grace: %d calls", got)
	}

	// Advance past grace — watcher must alert.
	t1 := t0.Add(500 * time.Millisecond)
	w.SetNow(func() time.Time { return t1 })
	w.scan(context.Background())

	if got := len(off.snapshot()); got == 0 {
		t.Fatal("expected OFFLINE after resume grace expired")
	}
}

// Regression: full lifecycle — never-reported user → events arrive → events
// stop again → second OFFLINE must fire. Earlier the cooldown/dedup logic
// was hand-traced for each branch in isolation; this exercises the full
// state-machine across the IsZero fallback path.
func TestWatcherLifecycle_NeverReported_ThenReports_ThenSilent(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "t.db"))
	defer d.Close()
	tok := "5050505050505050505050505050505050505050505050505050505050505050"
	uid, _ := d.Users().Insert("loop", tok, "1.1.1.1", "awg0")
	off := &fakeOffline{}
	w := NewWatcher(d, off, Config{
		StaleAfterStatic: 5 * time.Minute,
		ScanEvery:        time.Hour,
	})
	t0 := time.Now().UTC()

	// Phase 1: 30 min past CreatedAt, no events → first OFFLINE fires.
	driveScan(w, t0.Add(30*time.Minute))
	if got := len(off.snapshot()); got != 1 {
		t.Fatalf("phase 1 expected 1 OFFLINE (never reported), got %d", got)
	}

	// Phase 2: agent finally reports. notified[] cleared, no further alerts.
	d.Events().Insert(uid, "agent_heartbeat", "ok", "", t0.Add(35*time.Minute))
	driveScan(w, t0.Add(36*time.Minute))
	if got := len(off.snapshot()); got != 1 {
		t.Fatalf("phase 2 events arrived, expected no new alerts, got %d", got)
	}

	// Phase 3: agent goes silent for >threshold; second OFFLINE must fire.
	driveScan(w, t0.Add(45*time.Minute))
	if got := len(off.snapshot()); got != 2 {
		t.Fatalf("phase 3 expected 2nd OFFLINE after silence, got %d", got)
	}
	if got := len(off.back); got != 1 {
		t.Fatalf("phase 2: «снова на связи» ушло %d раз, ждали одно", got)
	}
}

// Regression: a user added but whose agent never sends a heartbeat must not
// stay invisible forever. The watcher should treat User.CreatedAt as the
// "earliest possible heartbeat" so the same stale threshold gives a grace
// window for fresh deploys, then surface OFFLINE if still nothing arrives.
func TestWatcherFires_NeverReported_PastGrace(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "t.db"))
	defer d.Close()
	tok := "3030303030303030303030303030303030303030303030303030303030303030"
	_, _ = d.Users().Insert("ghost", tok, "1.1.1.1", "awg0")
	// No events inserted — agent never started.
	now := time.Now().UTC()
	off := &fakeOffline{}
	w := NewWatcher(d, off, Config{StaleAfterStatic: 5 * time.Minute, ScanEvery: time.Hour})
	// Pin the clock 30 minutes after Insert — past the 5-min static threshold.
	driveScan(w, now.Add(30*time.Minute))
	if got := len(off.snapshot()); got != 1 {
		t.Fatalf("expected OFFLINE for never-reported user past grace, got %d calls", got)
	}
}

func TestWatcherSilent_NeverReported_InsideGrace(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "t.db"))
	defer d.Close()
	tok := "4040404040404040404040404040404040404040404040404040404040404040"
	_, _ = d.Users().Insert("fresh", tok, "1.1.1.1", "awg0")
	now := time.Now().UTC()
	off := &fakeOffline{}
	w := NewWatcher(d, off, Config{StaleAfterStatic: 5 * time.Minute, ScanEvery: time.Hour})
	// Scan at +2 min — still inside onboarding grace window.
	driveScan(w, now.Add(2*time.Minute))
	if got := len(off.snapshot()); got != 0 {
		t.Fatalf("freshly-added user inside grace must not alert, got %d", got)
	}
}

// BOT-05: сторож больше не повторяет полную тревогу сам -- ни через час,
// ни через 7 часов: повтор -- короткое напоминание realert с затуханием.
func TestWatcherDoesNotRefireItself(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "t.db"))
	defer d.Close()
	tok := "2020202020202020202020202020202020202020202020202020202020202020"
	uid, _ := d.Users().Insert("vasya", tok, "1.1.1.1", "awg0")
	t0 := time.Now().UTC()
	d.Events().Insert(uid, "agent_heartbeat", "ok", "", t0.Add(-10*time.Minute))

	off := &fakeOffline{}
	w := NewWatcher(d, off, Config{StaleAfter: 5 * time.Minute, ScanEvery: time.Hour})

	driveScan(w, t0)
	if got := len(off.snapshot()); got != 1 {
		t.Fatalf("first scan: expected 1 call, got %d", got)
	}
	driveScan(w, t0.Add(time.Hour))
	driveScan(w, t0.Add(7*time.Hour))
	if got := len(off.snapshot()); got != 1 {
		t.Fatalf("сторож повторил тревогу сам: %d вызовов", got)
	}
}

// Тишина на agent_heartbeat без тревоги (строка ok, «Тише на час» от
// прошлого молчания) не глушит новую тревогу: сторож её шлёт (диспетчер --
// без звука) и записывает hard, а тишину не трогает.
func TestWatcherSendsOfflineWhenAgentHeartbeatSilenced(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "t.db"))
	defer d.Close()
	tok := "2121212121212121212121212121212121212121212121212121212121212121"
	uid, _ := d.Users().Insert("quiet", tok, "1.1.1.1", "awg0")
	t0 := time.Now().UTC()
	d.Events().Insert(uid, "agent_heartbeat", "ok", "", t0.Add(-10*time.Minute))
	silencedUntil := t0.Add(24 * time.Hour)
	if err := d.State().Save(uid, "agent_heartbeat", db.IncidentState{
		UserID:        uid,
		CheckName:     "agent_heartbeat",
		CurrentStatus: "ok",
		SilencedUntil: &silencedUntil,
	}); err != nil {
		t.Fatal(err)
	}

	off := &fakeOffline{}
	w := NewWatcher(d, off, Config{StaleAfter: 5 * time.Minute, ScanEvery: time.Hour})
	driveScan(w, t0)

	if got := len(off.snapshot()); got != 1 {
		t.Fatalf("под тишиной тревога должна уйти (тихо), вызовов %d", got)
	}
	if got := metricSuppressed.Value(); got != 0 {
		t.Fatalf("тишина посчитана как заглушка: %d", got)
	}
	st, _ := d.State().Get(uid, "agent_heartbeat")
	if st.CurrentStatus != "hard" || st.SilencedUntil == nil || !st.SilencedUntil.Equal(silencedUntil) {
		t.Fatalf("строка после тревоги: %+v", st)
	}
}

func TestWatcherClearsOfflineHardWhenHeartbeatFresh(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "t.db"))
	defer d.Close()
	tok := "2222222222222222222222222222222222222222222222222222222222222222"
	uid, _ := d.Users().Insert("back", tok, "1.1.1.1", "awg0")
	t0 := time.Now().UTC()
	hardSince := t0.Add(-10 * time.Minute)
	d.Events().Insert(uid, "agent_heartbeat", "ok", "", t0)
	if err := d.State().Save(uid, "agent_heartbeat", db.IncidentState{
		UserID:           uid,
		CheckName:        "agent_heartbeat",
		CurrentStatus:    "hard",
		ConsecutiveFails: 1,
		HardSince:        &hardSince,
		LastAlertAt:      &hardSince,
		Acked:            true,
	}); err != nil {
		t.Fatal(err)
	}

	w := NewWatcher(d, &fakeOffline{}, Config{StaleAfter: 5 * time.Minute, ScanEvery: time.Hour})

	driveScan(w, t0.Add(time.Minute))

	st, err := d.State().Get(uid, "agent_heartbeat")
	if err != nil {
		t.Fatal(err)
	}
	if st.CurrentStatus != "ok" || st.HardSince != nil || st.LastAlertAt != nil || st.Acked {
		t.Fatalf("fresh heartbeat must clear offline hard state, got %+v", st)
	}
}

type fakeSleep struct {
	mu    sync.Mutex
	calls []sleepRec
	err   error
}

type sleepRec struct {
	userID   int64
	nick     string
	lastSeen time.Time
}

func (f *fakeSleep) SendSleeping(_ context.Context, uid int64, nick string, ls time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, sleepRec{uid, nick, ls})
	return f.err
}

func (f *fakeSleep) snapshot() []sleepRec {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]sleepRec, len(f.calls))
	copy(out, f.calls)
	return out
}

func TestWatcherMobileLifecycle_SleepInfoAfter5Min(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "t.db"))
	defer d.Close()
	tok := "aa00aa00aa00aa00aa00aa00aa00aa00aa00aa00aa00aa00aa00aa00aa00aa00"
	uid, _ := d.Users().InsertWithKind("client-h", tok, "1.1.1.1", "nwg0", db.KindMobile)
	now := time.Now().UTC()
	d.Events().Insert(uid, "agent_heartbeat", "ok", "", now.Add(-6*time.Minute))

	off := &fakeOffline{}
	sleep := &fakeSleep{}
	w := NewWatcher(d, off, Config{
		MobileLifecycle:  true,
		MobileSleepAfter: 5 * time.Minute,
		ScanEvery:        time.Hour,
	})
	w.SetSleepNotifier(sleep)

	driveScan(w, now)

	if got := len(sleep.snapshot()); got != 1 {
		t.Fatalf("sleep notifier: want 1 call, got %d", got)
	}
	if got := len(off.snapshot()); got != 0 {
		t.Fatalf("offline notifier: want 0 calls, got %d", got)
	}
}

func TestWatcherMobileLifecycle_NoRenotifyOnRepeatScan(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "t.db"))
	defer d.Close()
	tok := "bb00bb00bb00bb00bb00bb00bb00bb00bb00bb00bb00bb00bb00bb00bb00bb00"
	uid, _ := d.Users().InsertWithKind("client-h", tok, "1.1.1.1", "nwg0", db.KindMobile)
	now := time.Now().UTC()
	d.Events().Insert(uid, "agent_heartbeat", "ok", "", now.Add(-6*time.Minute))

	sleep := &fakeSleep{}
	w := NewWatcher(d, &fakeOffline{}, Config{
		MobileLifecycle:  true,
		MobileSleepAfter: 5 * time.Minute,
		ScanEvery:        time.Hour,
	})
	w.SetSleepNotifier(sleep)

	driveScan(w, now)
	driveScan(w, now.Add(30*time.Second))
	driveScan(w, now.Add(2*time.Minute))

	if got := len(sleep.snapshot()); got != 1 {
		t.Fatalf("repeat scans must not refire sleep notification; got %d", got)
	}
}

func TestWatcherMobileLifecycle_NoRenotifyAfterWatcherRestart(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "t.db"))
	defer d.Close()
	tok := "ee00ee00ee00ee00ee00ee00ee00ee00ee00ee00ee00ee00ee00ee00ee00ee00"
	uid, _ := d.Users().InsertWithKind("client-h", tok, "1.1.1.1", "nwg0", db.KindMobile)
	now := time.Now().UTC()
	d.Events().Insert(uid, "agent_heartbeat", "ok", "", now.Add(-6*time.Minute))

	sleep := &fakeSleep{}
	w1 := NewWatcher(d, &fakeOffline{}, Config{
		MobileLifecycle:  true,
		MobileSleepAfter: 5 * time.Minute,
		ScanEvery:        time.Hour,
	})
	w1.SetSleepNotifier(sleep)
	driveScan(w1, now)

	w2 := NewWatcher(d, &fakeOffline{}, Config{
		MobileLifecycle:  true,
		MobileSleepAfter: 5 * time.Minute,
		ScanEvery:        time.Hour,
	})
	w2.SetSleepNotifier(sleep)
	driveScan(w2, now.Add(30*time.Second))

	if got := len(sleep.snapshot()); got != 1 {
		t.Fatalf("restart must not refire sleep notification for the same stale heartbeat; got %d", got)
	}
}

func TestWatcherMobileLifecycle_ResumeClearsSleepFlag(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "t.db"))
	defer d.Close()
	tok := "cc00cc00cc00cc00cc00cc00cc00cc00cc00cc00cc00cc00cc00cc00cc00cc00"
	uid, _ := d.Users().InsertWithKind("client-h", tok, "1.1.1.1", "nwg0", db.KindMobile)
	now := time.Now().UTC()
	d.Events().Insert(uid, "agent_heartbeat", "ok", "", now.Add(-6*time.Minute))

	sleep := &fakeSleep{}
	w := NewWatcher(d, &fakeOffline{}, Config{
		MobileLifecycle:  true,
		MobileSleepAfter: 5 * time.Minute,
		ScanEvery:        time.Hour,
	})
	w.SetSleepNotifier(sleep)

	driveScan(w, now) // fires sleep #1
	// agent comes back: fresh heartbeat
	d.Events().Insert(uid, "agent_heartbeat", "ok", "", now.Add(time.Minute))
	driveScan(w, now.Add(time.Minute+1*time.Second)) // fresh, clears sleepNotified
	// goes silent again
	driveScan(w, now.Add(7*time.Minute)) // should fire sleep #2

	if got := len(sleep.snapshot()); got != 2 {
		t.Fatalf("expected sleep to refire after a fresh report round; got %d", got)
	}
}

func TestWatcherMobileLifecycle_FreshUserNoSleepInfo(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "t.db"))
	defer d.Close()
	tok := "dd00dd00dd00dd00dd00dd00dd00dd00dd00dd00dd00dd00dd00dd00dd00dd00"
	uid, _ := d.Users().InsertWithKind("client-h", tok, "1.1.1.1", "nwg0", db.KindMobile)
	now := time.Now().UTC()
	// Fresh user inserted 2min ago, no events: latest will fall back to CreatedAt.
	d.Events().Insert(uid, "agent_heartbeat", "ok", "", now.Add(-2*time.Minute))

	sleep := &fakeSleep{}
	w := NewWatcher(d, &fakeOffline{}, Config{
		MobileLifecycle:  true,
		MobileSleepAfter: 5 * time.Minute,
		ScanEvery:        time.Hour,
	})
	w.SetSleepNotifier(sleep)

	driveScan(w, now)

	if got := len(sleep.snapshot()); got != 0 {
		t.Fatalf("fresh mobile user must not fire sleep info; got %d", got)
	}
}

func TestWatcherStaticUnaffectedByMobileLifecycle(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "t.db"))
	defer d.Close()
	tok := "ee00ee00ee00ee00ee00ee00ee00ee00ee00ee00ee00ee00ee00ee00ee00ee00"
	uid, _ := d.Users().Insert("homerouter", tok, "1.1.1.1", "awg0")
	now := time.Now().UTC()
	d.Events().Insert(uid, "agent_heartbeat", "ok", "", now.Add(-10*time.Minute))

	off := &fakeOffline{}
	sleep := &fakeSleep{}
	w := NewWatcher(d, off, Config{
		MobileLifecycle:  true,
		MobileSleepAfter: 5 * time.Minute,
		StaleAfterStatic: 5 * time.Minute,
		ScanEvery:        time.Hour,
	})
	w.SetSleepNotifier(sleep)

	driveScan(w, now)

	if got := len(off.snapshot()); got != 1 {
		t.Fatalf("static must hit SendOffline once; got %d", got)
	}
	if got := len(sleep.snapshot()); got != 0 {
		t.Fatalf("static must NOT hit SendSleeping; got %d", got)
	}
}

// BOT-05: «уже предупредил» живёт в базе, а не в памяти сторожа. После
// рестарта бэкенда (watchtower, выпуск) карта сторожа пуста, но строка
// agent_heartbeat = hard с отметкой отправки час назад говорит: тревога
// ушла. Новой «Роутер не на связи» быть не должно -- ни сейчас, ни после
// срока напоминания: повтор -- дело realert с его затуханием.
func TestWatcherRestartDoesNotRealertAlreadyWarnedRouter(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "t.db"))
	defer d.Close()
	tok := "2323232323232323232323232323232323232323232323232323232323232323"
	uid, _ := d.Users().Insert("restart", tok, "198.51.100.30", "awg0")
	now := time.Now().UTC()
	d.Events().Insert(uid, "agent_heartbeat", "ok", "", now.Add(-2*time.Hour))
	hardSince := now.Add(-2 * time.Hour)
	alertAt := now.Add(-time.Hour)
	if err := d.State().Save(uid, "agent_heartbeat", db.IncidentState{
		UserID: uid, CheckName: "agent_heartbeat", CurrentStatus: "hard",
		ConsecutiveFails: 1, HardSince: &hardSince, LastAlertAt: &alertAt,
	}); err != nil {
		t.Fatal(err)
	}

	off := &fakeOffline{}
	w := NewWatcher(d, off, Config{StaleAfter: 5 * time.Minute, ScanEvery: time.Hour})
	driveScan(w, now)
	if got := len(off.snapshot()); got != 0 {
		t.Fatalf("после рестарта ушло %d тревог «не на связи» по уже предупреждённому роутеру", got)
	}
	driveScan(w, now.Add(7*time.Hour))
	if got := len(off.snapshot()); got != 0 {
		t.Fatalf("сторож сам повторил тревогу (%d) -- повтор принадлежит realert", got)
	}
}

// Отметку «уже предупредил» сторож пишет в базу сам после удачной отправки:
// без неё следующий сторож (после рестарта) не узнал бы о тревоге. Тишина,
// поставленная до тревоги, не затирается.
func TestWatcherPersistsOfflineAlertAsHard(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "t.db"))
	defer d.Close()
	tok := "2424242424242424242424242424242424242424242424242424242424242424"
	uid, _ := d.Users().Insert("persist", tok, "198.51.100.31", "awg0")
	now := time.Now().UTC()
	latest := now.Add(-10 * time.Minute)
	d.Events().Insert(uid, "agent_heartbeat", "ok", "", latest)
	until := now.Add(time.Hour)
	if err := d.State().Save(uid, "agent_heartbeat", db.IncidentState{
		UserID: uid, CheckName: "agent_heartbeat", CurrentStatus: "ok", SilencedUntil: &until,
	}); err != nil {
		t.Fatal(err)
	}

	off := &fakeOffline{}
	w := NewWatcher(d, off, Config{StaleAfter: 5 * time.Minute, ScanEvery: time.Hour})
	driveScan(w, now)
	if got := len(off.snapshot()); got != 1 {
		t.Fatalf("тревог: %d, ждали одну (под тишиной -- тихую, но одну)", got)
	}
	st, err := d.State().Get(uid, "agent_heartbeat")
	if err != nil {
		t.Fatal(err)
	}
	if st.CurrentStatus != "hard" || st.LastAlertAt == nil || !st.LastAlertAt.Equal(now) {
		t.Fatalf("отметка тревоги не записана: %+v", st)
	}
	if st.HardSince == nil || !st.HardSince.Equal(latest) {
		t.Fatalf("hard_since=%v, ждали время последнего отчёта %v", st.HardSince, latest)
	}
	if st.SilencedUntil == nil || !st.SilencedUntil.Equal(until) {
		t.Fatalf("тишина затёрта: %v", st.SilencedUntil)
	}

	w2 := NewWatcher(d, off, Config{StaleAfter: 5 * time.Minute, ScanEvery: time.Hour})
	driveScan(w2, now.Add(time.Minute))
	if got := len(off.snapshot()); got != 1 {
		t.Fatalf("новый сторож повторил тревогу: %d", got)
	}
}

// countingFailOffline -- отправка, которая всегда падает, и счётчик попыток.
type countingFailOffline struct{ n int }

func (c *countingFailOffline) SendOffline(context.Context, int64, string, time.Duration) error {
	c.n++
	return errors.New("telegram: timeout awaiting response")
}

func (c *countingFailOffline) SendBackOnline(context.Context, int64, string, time.Time) error {
	return nil
}

// Тревога «не на связи», упавшая целиком, повторяется не на каждом обходе
// (30 с): таймаут ответа бывает и тогда, когда Telegram сообщение принял, и
// частый повтор дал бы по дублю карточки каждые 30 с. Паузы: 1 мин, 5 мин,
// дальше раз в 30 мин.
func TestWatcherBacksOffFailedOfflineAlert(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "t.db"))
	defer d.Close()
	tok := "2525252525252525252525252525252525252525252525252525252525252525"
	uid, _ := d.Users().Insert("flaky", tok, "198.51.100.32", "awg0")
	t0 := time.Now().UTC()
	d.Events().Insert(uid, "agent_heartbeat", "ok", "", t0.Add(-10*time.Minute))

	off := &countingFailOffline{}
	w := NewWatcher(d, off, Config{StaleAfter: 5 * time.Minute, ScanEvery: 30 * time.Second})
	steps := []struct {
		at   time.Duration
		want int
	}{
		{0, 1},
		{30 * time.Second, 1},
		{time.Minute, 2},
		{90 * time.Second, 2},
		{5 * time.Minute, 2},
		{6 * time.Minute, 3},
		{20 * time.Minute, 3},
		{36 * time.Minute, 4},
		{50 * time.Minute, 4},
		{66 * time.Minute, 5},
	}
	for _, s := range steps {
		driveScan(w, t0.Add(s.at))
		if off.n != s.want {
			t.Fatalf("в %s попыток %d, ждали %d", s.at, off.n, s.want)
		}
	}

	// Роутер вернулся -- пауза сброшена: следующее молчание шлёт сразу.
	back := t0.Add(70 * time.Minute)
	d.Events().Insert(uid, "agent_heartbeat", "ok", "", back)
	driveScan(w, back.Add(time.Second))
	driveScan(w, back.Add(10*time.Minute))
	if off.n != 6 {
		t.Fatalf("после возвращения пауза не сброшена: попыток %d, ждали 6", off.n)
	}
}

func TestWatcherLogsNormalShutdown(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "watcher.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var logs strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := NewWatcher(d, &fakeOffline{}, Config{ScanEvery: time.Hour})
	// Cancel during the first scan, after the watcher has entered Run.
	w.SetNow(func() time.Time { cancel(); return time.Now() })
	w.Run(ctx)
	if !strings.Contains(logs.String(), `level=INFO msg="heartbeat: watcher loop exited" err="context canceled"`) {
		t.Fatalf("missing shutdown reason: %s", logs.String())
	}
}

func TestWatcherRechecksSilenceAgainstReportsDuringScan(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "heartbeat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	uid, err := d.Users().Insert("home", strings.Repeat("ca", 32), "198.51.100.1", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(time.Hour)
	off := &fakeOffline{}
	w := NewWatcher(d, off, Config{StaleAfter: 5 * time.Minute})
	// Simulate an incoming report after GetAll and the bulk event snapshot.
	var once sync.Once
	w.SetNow(func() time.Time {
		once.Do(func() {
			if _, err := d.SQL().Exec("UPDATE users SET last_seen_at = ? WHERE id = ?", now, uid); err != nil {
				t.Fatal(err)
			}
		})
		return now
	})
	w.scan(context.Background())
	if got := len(off.snapshot()); got != 0 {
		t.Fatalf("freshly reported router got %d offline alerts", got)
	}
}

func TestWatcherMobileLifecycle_MaybeDeliveredPersistedAndNotRetried(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "sleep-maybe.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	tok := "dd00dd00dd00dd00dd00dd00dd00dd00dd00dd00dd00dd00dd00dd00dd00dd00"
	uid, _ := d.Users().InsertWithKind("client-m", tok, "1.1.1.1", "nwg0", db.KindMobile)
	now := time.Now().UTC()
	lastSeen := now.Add(-6 * time.Minute)
	if err := d.Events().Insert(uid, "agent_heartbeat", "ok", "", lastSeen); err != nil {
		t.Fatal(err)
	}
	sleep := &fakeSleep{err: errors.Join(notify.ErrNoneDelivered, context.DeadlineExceeded)}
	w := NewWatcher(d, &fakeOffline{}, Config{
		MobileLifecycle:  true,
		MobileSleepAfter: 5 * time.Minute,
		ScanEvery:        time.Hour,
	})
	w.SetSleepNotifier(sleep)
	driveScan(w, now)
	if got := len(sleep.snapshot()); got != 1 {
		t.Fatalf("sleep calls=%d, want 1", got)
	}
	notifiedAt, ok, err := d.KV().GetMobileSleepNotifiedAt(uid)
	if err != nil || !ok || !notifiedAt.Equal(lastSeen.UTC()) {
		t.Fatalf("GetMobileSleepNotifiedAt = (%v, %v, %v), want %v", notifiedAt, ok, err, lastSeen)
	}
	// Repeat scan (including restarted watcher) must not retry SendSleeping after MaybeDelivered.
	w2 := NewWatcher(d, &fakeOffline{}, Config{
		MobileLifecycle:  true,
		MobileSleepAfter: 5 * time.Minute,
		ScanEvery:        time.Hour,
	})
	w2.SetSleepNotifier(sleep)
	driveScan(w2, now.Add(time.Minute))
	if got := len(sleep.snapshot()); got != 1 {
		t.Fatalf("sleep retried after MaybeDelivered: calls=%d", got)
	}
}
