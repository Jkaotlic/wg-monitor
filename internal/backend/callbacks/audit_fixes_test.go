package callbacks

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/internal/backend/notify"
	"github.com/Jkaotlic/wg-monitor/internal/backend/tg"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

type failingQueue struct{}

func (failingQueue) Enqueue(int64, wire.Command) error              { return errors.New("queue down") }
func (failingQueue) CommandByID(int64, string) (wire.Command, bool) { return wire.Command{}, false }
func (failingQueue) AwaitResult(context.Context, int64, string, time.Duration) (*wire.CommandResult, bool) {
	return nil, false
}

func TestAppendWithinLimit(t *testing.T) {
	base := strings.Repeat("а", 4090)
	got := appendWithinLimit(base, "\n\nтишина 1ч", 4096)
	if utf8.RuneCountInString(got) > 4096 {
		t.Fatalf("len = %d > 4096", utf8.RuneCountInString(got))
	}
	if !strings.HasSuffix(got, "\n\nтишина 1ч") {
		t.Fatalf("suffix lost: %q", got[len(got)-30:])
	}
	if edge := appendWithinLimit("abc", "1234", 5); edge != "1234" {
		t.Fatalf("edge len(sr)==limit-1 got %q, want 1234", edge)
	}
	if trunc := appendWithinLimit("abc", "123456", 5); trunc != "12345" {
		t.Fatalf("trunc got %q, want 12345", trunc)
	}
	if zero := appendWithinLimit("abc", "def", 0); zero != "" {
		t.Fatalf("limit=0 got %q, want empty", zero)
	}
}

func TestSilenceKeepsAdminMuteRow(t *testing.T) {
	d, uid := newTestDB(t)
	hardSince := time.Now().Add(-time.Minute)
	if err := d.State().Save(uid, "dns", db.IncidentState{
		CurrentStatus: "hard",
		HardSince:     &hardSince,
	}); err != nil {
		t.Fatal(err)
	}
	f := &fakeRouterTG{}
	r := NewRouter(d, f, Config{AdminUserID: 42})
	q := &tg.CallbackQuery{
		ID:      "cb1",
		From:    tg.User{ID: 42},
		Data:    "silence:1:dns:1h",
		Message: tg.Message{MessageID: 55, Chat: tg.Chat{ID: 42}, Text: "Тревога"},
	}
	r.HandleCallback(context.Background(), q)
	if len(f.edits) != 1 {
		t.Fatalf("edits = %d, want 1", len(f.edits))
	}
	kb := f.editMarkups[0]
	if kb == nil || len(kb.InlineKeyboard) != 1 || kb.InlineKeyboard[0][0].CallbackData != notify.AdminMuteCallbackData(uid) {
		t.Fatalf("expected admin nmute row preserved, got %+v", kb)
	}
}

func TestEntwareRecoverNonAdminGetsAnswerAndStripsMarkup(t *testing.T) {
	d, _ := newTestDB(t)
	f := &fakeRouterTG{}
	ops := &recoveryFake{}
	r := NewRouter(d, f, Config{AdminUserID: 42})
	r.SetEntwareRecovery(ops)

	// Non-admin must receive AnswerCallbackQuery so spinner stops.
	r.HandleCallback(context.Background(), &tg.CallbackQuery{
		ID:      "nonadmin-cb",
		Data:    "ewrec:tok123",
		From:    tg.User{ID: 999},
		Message: tg.Message{MessageID: 7, Chat: tg.Chat{ID: 999}, Text: "confirm"},
	})
	if len(f.answers) != 1 || f.answers[0] == "" {
		t.Fatalf("expected non-empty AnswerCallbackQuery for denied ewrec, got %+v", f.answers)
	}

	// Admin confirmation strips markup from confirmation message.
	r.HandleMessage(context.Background(), dm(42, "/entware_recover vasya"))
	kb := f.rkSends[0].markup.(*tg.InlineKeyboardMarkup)
	data := kb.InlineKeyboard[0][0].CallbackData
	r.HandleCallback(context.Background(), &tg.CallbackQuery{
		ID:      "admin-cb",
		Data:    data,
		From:    tg.User{ID: 42},
		Message: tg.Message{MessageID: 88, Chat: tg.Chat{ID: 42}, Text: "Восстановить?"},
	})
	if len(f.editMarkups) != 1 || f.editMarkups[0] == nil || len(f.editMarkups[0].InlineKeyboard) != 0 {
		t.Fatalf("expected confirmation keyboard stripped, got %+v", f.editMarkups)
	}
}

func TestBusyboxHoldEnqueueFailurePreservesKV(t *testing.T) {
	d, uid := newTestDB(t)
	if err := d.Users().UpdateDeployInfo("vasya", db.DeployInfo{LastDeployedVersion: "v0.66.3"}); err != nil {
		t.Fatal(err)
	}
	key := "busybox_hold:1"
	prevVal := `{"id":"prev-id","expires_at":"2026-12-23T12:00:00Z"}`
	if err := d.KV().Set(key, prevVal); err != nil {
		t.Fatal(err)
	}
	_ = uid
	f := &fakeRouterTG{}
	r := NewRouter(d, f, Config{AdminUserID: 42})
	r.SetBusyboxHoldQueue(failingQueue{})
	r.HandleMessage(context.Background(), dm(42, "/busybox_hold vasya"))
	got, err := d.KV().Get(key)
	if err != nil {
		t.Fatal(err)
	}
	if got != prevVal {
		t.Fatalf("KV overwritten on enqueue failure: got %q, want %q", got, prevVal)
	}
}
