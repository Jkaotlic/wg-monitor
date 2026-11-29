package digest

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
)

type fakeTG struct {
	mu    sync.Mutex
	sent  []string
	chats []int64
}

func (f *fakeTG) SendMessage(_ context.Context, chatID int64, _ *int64, text, _ string, _ *int64) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, text)
	f.chats = append(f.chats, chatID)
	return 1, nil
}

func (f *fakeTG) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

func openDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(t.TempDir() + "/d.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// fixedNow is 09:00 MSK (06:00 UTC) on 2026-06-18.
var fixedNow = time.Date(2026, 6, 18, 6, 0, 0, 0, time.UTC)

func TestDigest_SendsOncePerDayWithOnlineCount(t *testing.T) {
	d := openDB(t)
	v, err := d.Users().Insert("vasya", "rawtoken-vasya", "1.1.1.1", "nwg0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Users().Insert("petya", "rawtoken-petya", "2.2.2.2", "nwg1"); err != nil {
		t.Fatal(err)
	}
	// vasya reported 1 min ago → online; petya never reported → offline.
	if err := d.Events().Insert(v, "dns", "ok", "{}", fixedNow.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	f := &fakeTG{}
	p := NewPoller(d, f, Config{AdminUserID: 500, HourMSK: 9, OnlineWindow: 10 * time.Minute})
	p.SetNow(func() time.Time { return fixedNow })

	p.TickForTest(context.Background())
	if f.count() != 1 {
		t.Fatalf("expected exactly 1 digest at the configured hour, got %d", f.count())
	}
	if len(f.chats) != 1 || f.chats[0] != 500 {
		t.Fatalf("сводка идёт в личку админа, получили чат %v", f.chats)
	}
	body := f.sent[0]
	for _, want := range []string{"Монитор жив", "1 из 2", "petya"} {
		if !strings.Contains(body, want) {
			t.Fatalf("digest body missing %q:\n%s", want, body)
		}
	}

	// Second tick same day → deduped, no extra send.
	p.TickForTest(context.Background())
	if f.count() != 1 {
		t.Fatalf("digest must be once-per-day; got %d sends", f.count())
	}
}

func TestDigest_SilentOutsideConfiguredHour(t *testing.T) {
	d := openDB(t)
	if _, err := d.Users().Insert("vasya", "rawtoken-vasya", "1.1.1.1", "nwg0"); err != nil {
		t.Fatal(err)
	}
	f := &fakeTG{}
	p := NewPoller(d, f, Config{AdminUserID: 500, HourMSK: 9, OnlineWindow: 10 * time.Minute})
	// 10:00 MSK ≠ configured 09:00 → no send.
	p.SetNow(func() time.Time { return fixedNow.Add(time.Hour) })

	p.TickForTest(context.Background())
	if f.count() != 0 {
		t.Fatalf("digest must stay silent outside the configured hour, got %d sends", f.count())
	}
}

// Сводка по парку -- админское чтиво: она уходит в личку админа, а не в
// общий чат.
func TestDigest_GoesToAdminDM(t *testing.T) {
	d := openDB(t)
	v, err := d.Users().Insert("vasya", "rawtoken-vasya", "1.1.1.1", "nwg0")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Events().Insert(v, "dns", "ok", "{}", fixedNow.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	f := &fakeTG{}
	p := NewPoller(d, f, Config{AdminUserID: 500, HourMSK: 9, OnlineWindow: 10 * time.Minute})
	p.SetNow(func() time.Time { return fixedNow })

	p.TickForTest(context.Background())

	if f.count() != 1 {
		t.Fatalf("сводок отправлено %d, ждали одну", f.count())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.chats) != 1 || f.chats[0] != 500 {
		t.Fatalf("адресаты=%v, ждали личку админа 500", f.chats)
	}
}

func TestDigestRetriesUnknownStateInsteadOfReportingOffline(t *testing.T) {
	d := openDB(t)
	uid, err := d.Users().Insert("home", "digest-secret", "198.51.100.1", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.SQL().Exec("UPDATE users SET last_seen_at = ? WHERE id = ?", fixedNow, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SQL().Exec("ALTER TABLE latest_events RENAME TO saved_latest_events"); err != nil {
		t.Fatal(err)
	}
	f := &fakeTG{}
	p := NewPoller(d, f, Config{AdminUserID: 500, HourMSK: 9})
	p.SetNow(func() time.Time { return fixedNow })
	p.TickForTest(context.Background())
	if f.count() != 0 {
		t.Fatal("sent a fleet verdict without a snapshot")
	}
	if _, err := d.SQL().Exec("ALTER TABLE saved_latest_events RENAME TO latest_events"); err != nil {
		t.Fatal(err)
	}
	p.TickForTest(context.Background())
	if f.count() != 1 || !strings.Contains(f.sent[0], "1 из 1") {
		t.Fatalf("missing fresh contact after retry: %#v", f.sent)
	}
}
