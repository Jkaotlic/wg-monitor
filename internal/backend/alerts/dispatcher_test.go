package alerts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/internal/backend/notify"
	"github.com/Jkaotlic/wg-monitor/internal/backend/state"
	"github.com/Jkaotlic/wg-monitor/internal/backend/tg"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

func chk(name, status string, details map[string]any) wire.Check {
	return wire.Check{Name: name, Status: status, Details: details}
}

type fakeTG struct {
	mu               sync.Mutex
	sent             []sentMsg
	sentWithKeyboard []sentKBMsg
	welcomeSends     []welcomeSend
	// sendErrOnce, when non-nil, is returned by the next Send*; it is then
	// cleared so the subsequent call succeeds. Lets tests simulate a
	// transient TG failure (e.g. "thread not found") with retry.
	sendErrOnce error
}

type sentMsg struct {
	chat    int64
	thread  *int64
	text    string
	replyTo *int64
}

type sentKBMsg struct {
	chatID   int64
	threadID *int64
	text     string
	replyTo  *int64
	keyboard *tg.InlineKeyboardMarkup
}

type welcomeSend struct {
	chatID   int64
	threadID *int64
	text     string
	markup   any
}

func (f *fakeTG) SendMessage(_ context.Context, chatID int64, threadID *int64, text, _ string, replyTo *int64) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, sentMsg{chatID, threadID, text, replyTo})
	if f.sendErrOnce != nil {
		err := f.sendErrOnce
		f.sendErrOnce = nil
		return 0, err
	}
	return int64(len(f.sent)) * 100, nil
}

func (f *fakeTG) SendMessageWithKeyboard(_ context.Context, chatID int64, threadID *int64, text, _ string, replyTo *int64, kb *tg.InlineKeyboardMarkup) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sentWithKeyboard = append(f.sentWithKeyboard, sentKBMsg{chatID, threadID, text, replyTo, kb})
	if f.sendErrOnce != nil {
		err := f.sendErrOnce
		f.sendErrOnce = nil
		return 0, err
	}
	return int64(len(f.sentWithKeyboard) + 1000), nil
}

func (f *fakeTG) SendMessageWithReplyKeyboard(_ context.Context, chatID int64, threadID *int64, text, _ string, _ *int64, markup any) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.welcomeSends = append(f.welcomeSends, welcomeSend{chatID, threadID, text, markup})
	if f.sendErrOnce != nil {
		err := f.sendErrOnce
		f.sendErrOnce = nil
		return 0, err
	}
	return int64(len(f.welcomeSends) + 2000), nil
}

func newDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func TestDispatcherHardPersistsStateWhenSendFails(t *testing.T) {
	d := newDB(t)
	tok := "9999000000000000000000000000000000000000000000000000000000000000"
	uid, _ := d.Users().Insert("sendfail", tok, "1.1.1.1", "awg0")
	if err := d.Users().SetTelegramUserID(uid, 1105); err != nil {
		t.Fatal(err)
	}
	// Единственному получателю доставить не удалось -- значит тревога не
	// ушла никому и обязана быть повторена. Состояние при этом сохраняется:
	// иначе следующий fail-репорт снова пересёк бы порог и выдал дубль.
	tgc := &fakeTG{sendErrOnce: &tg.APIError{Method: "sendMessage", Code: 429, Description: "Too Many Requests"}}
	disp := NewDispatcher(d, tgc, Config{FailThreshold: 3, RecoveryThreshold: 2})

	hardSince := time.Now().Add(-2 * time.Minute).UTC()
	tr := state.Transition{
		Kind: state.Hard,
		Next: db.IncidentState{CurrentStatus: "hard", ConsecutiveFails: 3, HardSince: &hardSince},
	}
	err := disp.Handle(context.Background(), uid, "sendfail", "awg_handshake", tr,
		chk("awg_handshake", "fail", map[string]any{"error": "details"}))
	if err == nil {
		t.Fatal("недоставленная никому тревога обязана вернуть ошибку")
	}
	saved, getErr := d.State().Get(uid, "awg_handshake")
	if getErr != nil {
		t.Fatalf("состояние обязано сохраниться даже при сбое Telegram: %v", getErr)
	}
	if saved.CurrentStatus != "hard" || saved.ConsecutiveFails != 3 {
		t.Fatalf("состояние не сохранено: %+v", saved)
	}
	if saved.LastAlertAt != nil {
		t.Fatalf("несостоявшаяся отправка не имеет права помечать тревогу отправленной: %+v", saved)
	}
}

func TestDispatcherSoftFlapNoTGButCounted(t *testing.T) {
	d := newDB(t)
	tok := "2222222222222222222222222222222222222222222222222222222222222222"
	uid, _ := d.Users().Insert("vasya", tok, "1.1.1.1", "awg0")
	tg := &fakeTG{}
	disp := NewDispatcher(d, tg, Config{FailThreshold: 3, RecoveryThreshold: 2})

	tr := state.Transition{Kind: state.SoftFlap, Next: db.IncidentState{CurrentStatus: "ok"}}
	if err := disp.Handle(context.Background(), uid, "vasya", "awg_handshake", tr, chk("awg_handshake", "fail", nil)); err != nil {
		t.Fatalf("handle: %v", err)
	}
	if len(tg.sent) != 0 {
		t.Fatalf("soft flap must not send tg")
	}
	today := time.Now().UTC().Format("2006-01-02")
	n, _ := d.State().GetSoftFlap(uid, "awg_handshake", today)
	if n != 1 {
		t.Fatalf("flap count: %d", n)
	}
}

// TestDispatcherHARDIncludesKeyboard: под тревогой tunnel_awg11 ровно две
// кнопки -- «Открыть в приложении» и «Тише на час». Все командные кнопки
// (restart/diag/pingcheck/ack/mute/history) переехали в приложение.
func TestDispatcherHARDIncludesKeyboard(t *testing.T) {
	d := newDB(t)
	tok := "3333333333333333333333333333333333333333333333333333333333333333"
	uid, _ := d.Users().Insert("bob", tok, "198.51.100.2", "awg0")
	if err := d.Users().SetTelegramUserID(uid, 1101); err != nil {
		t.Fatal(err)
	}
	ftg := &fakeTG{}
	disp := NewDispatcher(d, ftg, Config{FailThreshold: 3, RecoveryThreshold: 2, MiniAppBaseURL: "https://example.com"})

	tr := state.Transition{
		Kind: state.Hard,
		Next: db.IncidentState{CurrentStatus: "hard", ConsecutiveFails: 3, HardSince: ptrT(time.Now())},
	}
	if err := disp.Handle(context.Background(), uid, "bob", "tunnel_awg11", tr, chk("tunnel_awg11", "fail", map[string]any{"error": "timeout"})); err != nil {
		t.Fatalf("handle: %v", err)
	}

	// Must use SendMessageWithKeyboard, not SendMessage
	if len(ftg.sentWithKeyboard) != 1 {
		t.Fatalf("expected 1 keyboard message, got %d", len(ftg.sentWithKeyboard))
	}
	if len(ftg.sent) != 0 {
		t.Fatalf("plain SendMessage should not be called for HARD, got %d", len(ftg.sent))
	}

	kb := ftg.sentWithKeyboard[0].keyboard
	if kb == nil {
		t.Fatal("keyboard is nil")
	}
	// Ровно приложение + тишина: 2 ряда по 1 кнопке = 2 всего.
	if len(kb.InlineKeyboard) != 2 {
		t.Fatalf("expected 2 keyboard rows (app + silence), got %d: %+v", len(kb.InlineKeyboard), kb.InlineKeyboard)
	}
	totalButtons := 0
	for _, row := range kb.InlineKeyboard {
		totalButtons += len(row)
	}
	if totalButtons != 2 {
		t.Fatalf("expected 2 buttons total, got %d", totalButtons)
	}

	// Кнопка с callback_data (тишина) обязана нести userID и checkName;
	// кнопка приложения (web_app) callback_data не несёт вовсе.
	for _, row := range kb.InlineKeyboard {
		for _, btn := range row {
			if btn.WebApp != nil {
				continue
			}
			if !strings.Contains(btn.CallbackData, "tunnel_awg11") {
				t.Errorf("button %q callback_data missing checkName: %s", btn.Text, btn.CallbackData)
			}
		}
	}
}

// TestDispatcherHardTunnelAlertHasNoCommandButtons: ни одна кнопка под
// тревогой туннеля не несёт callback_data команды панели -- всё это переехало
// в приложение. Обработчики этих команд в callbacks/ остаются нетронутыми:
// старые сообщения в чатах ещё их используют.
func TestDispatcherHardTunnelAlertHasNoCommandButtons(t *testing.T) {
	d := newDB(t)
	tok := "3333222222222222222222222222222222222222222222222222222222222222"
	uid, _ := d.Users().Insert("commandless", tok, "198.51.100.2", "awg0")
	if err := d.Users().SetTelegramUserID(uid, 1110); err != nil {
		t.Fatal(err)
	}
	ftg := &fakeTG{}
	disp := NewDispatcher(d, ftg, Config{FailThreshold: 3, RecoveryThreshold: 2, MiniAppBaseURL: "https://example.com"})

	tr := state.Transition{
		Kind: state.Hard,
		Next: db.IncidentState{CurrentStatus: "hard", ConsecutiveFails: 3, HardSince: ptrT(time.Now())},
	}
	if err := disp.Handle(context.Background(), uid, "commandless", "tunnel_awg11", tr, chk("tunnel_awg11", "fail", map[string]any{"error": "timeout"})); err != nil {
		t.Fatalf("handle: %v", err)
	}
	kb := ftg.sentWithKeyboard[0].keyboard
	if kb == nil {
		t.Fatal("keyboard is nil")
	}
	forbidden := []string{"restart_tunnel", "diag_now", "pingcheck_now", "force_recheck", "maint_restart", "ack", "mute", "history"}
	for _, row := range kb.InlineKeyboard {
		for _, btn := range row {
			for _, prefix := range forbidden {
				if strings.HasPrefix(btn.CallbackData, prefix) {
					t.Errorf("нашлась командная кнопка %q под тревогой туннеля: callback_data=%q", btn.Text, btn.CallbackData)
				}
			}
		}
	}
}

func TestDispatcherRecoveryZeroesAcked(t *testing.T) {
	d := newDB(t)
	tok := "4444444444444444444444444444444444444444444444444444444444444444"
	uid, _ := d.Users().Insert("carol", tok, "3.3.3.3", "awg0")
	d.Users().UpdateThreadID(uid, 4242)

	hardMsgID := int64(123)
	hardSince := time.Now().Add(-5 * time.Minute)
	d.State().Save(uid, "awg_handshake", db.IncidentState{
		CurrentStatus:  "hard",
		Acked:          true,
		HardSince:      &hardSince,
		LastAlertMsgID: &hardMsgID,
	})

	ftg := &fakeTG{}
	disp := NewDispatcher(d, ftg, Config{FailThreshold: 3, RecoveryThreshold: 2})

	tr := state.Transition{
		Kind: state.Recovery,
		Next: db.IncidentState{CurrentStatus: "ok"},
	}
	if err := disp.Handle(context.Background(), uid, "carol", "awg_handshake", tr, chk("awg_handshake", "ok", nil)); err != nil {
		t.Fatalf("handle: %v", err)
	}

	saved, err := d.State().Get(uid, "awg_handshake")
	if err != nil {
		t.Fatalf("get state: %v", err)
	}
	if saved.Acked {
		t.Fatal("Acked should be false after Recovery, but got true")
	}
	if saved.LastAlertMsgID != nil {
		t.Fatalf("LastAlertMsgID should be nil after Recovery, got %d", *saved.LastAlertMsgID)
	}
}

func ptrT(t time.Time) *time.Time { return &t }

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

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// TestSendOffline_HappyPath: heartbeat watcher invokes SendOffline; topic
// must resolve via ensureTopic and a keyboard message fires with the OFFLINE
// text shape plus silence controls.
func TestSendOffline_HappyPath(t *testing.T) {
	d := newDB(t)
	tok := "5555555555555555555555555555555555555555555555555555555555555555"
	uid, _ := d.Users().Insert("dora", tok, "1.1.1.1", "awg0")
	if err := d.Users().SetTelegramUserID(uid, 1106); err != nil {
		t.Fatal(err)
	}
	d.Users().UpdateThreadID(uid, 8888)
	ftg := &fakeTG{}
	disp := NewDispatcher(d, ftg, Config{FailThreshold: 3, RecoveryThreshold: 2})
	if err := disp.SendOffline(context.Background(), uid, "dora", 12*time.Minute); err != nil {
		t.Fatalf("SendOffline: %v", err)
	}
	if len(ftg.sentWithKeyboard) != 1 {
		t.Fatalf("expected 1 keyboard message, got %d", len(ftg.sentWithKeyboard))
	}
	if len(ftg.sent) != 0 {
		t.Fatalf("plain SendMessage should not be called for offline, got %d", len(ftg.sent))
	}
	if !strings.Contains(ftg.sentWithKeyboard[0].text, "Роутер не на связи") {
		t.Fatalf("text missing offline headline: %q", ftg.sentWithKeyboard[0].text)
	}
	// В личку пишут без темы, и адресат -- владелец, а не чат группы.
	if ftg.sentWithKeyboard[0].threadID != nil {
		t.Fatalf("в личку пишут без темы, получили %v", *ftg.sentWithKeyboard[0].threadID)
	}
	if ftg.sentWithKeyboard[0].chatID != 1106 {
		t.Fatalf("адресат=%d, ждали личку владельца 1106", ftg.sentWithKeyboard[0].chatID)
	}
	kb := ftg.sentWithKeyboard[0].keyboard
	if kb == nil {
		t.Fatal("offline keyboard is nil")
	}
	if !keyboardHasCallback(kb, "silence:"+itoa(uid)+":agent_heartbeat:1h") {
		t.Fatalf("offline keyboard missing silence control: %#v", kb)
	}
}

// TestSendOfflineCarriesAppButton: ROUTER OFFLINE тоже ведёт в приложение,
// когда база настроена -- владелец идёт разбираться туда же, откуда бы ни
// пришла тревога.
func TestSendOfflineCarriesAppButton(t *testing.T) {
	d := newDB(t)
	tok := "5555111111111111111111111111111111111111111111111111111111111111"
	uid, _ := d.Users().Insert("dora2", tok, "1.1.1.1", "awg0")
	if err := d.Users().SetTelegramUserID(uid, 1108); err != nil {
		t.Fatal(err)
	}
	ftg := &fakeTG{}
	disp := NewDispatcher(d, ftg, Config{FailThreshold: 3, RecoveryThreshold: 2, MiniAppBaseURL: "https://example.com"})
	if err := disp.SendOffline(context.Background(), uid, "dora2", 12*time.Minute); err != nil {
		t.Fatalf("SendOffline: %v", err)
	}
	if len(ftg.sentWithKeyboard) != 1 {
		t.Fatalf("expected 1 keyboard message, got %d", len(ftg.sentWithKeyboard))
	}
	kb := ftg.sentWithKeyboard[0].keyboard
	wantURL := fmt.Sprintf("https://example.com/miniapp/?router=%d", uid)
	var got string
	for _, row := range kb.InlineKeyboard {
		for _, btn := range row {
			if btn.WebApp != nil {
				got = btn.WebApp.URL
			}
		}
	}
	if got != wantURL {
		t.Fatalf("offline web_app button URL = %q, want %q", got, wantURL)
	}
}

// TestDispatcherSurfacesNonHealableTGError: a TG error that is NOT a
// stale-topic signal (e.g. 403 forbidden, 429 rate-limit, malformed) must
// propagate untouched — no retry, no thread_id reset.
func TestDispatcherSurfacesNonHealableTGError(t *testing.T) {
	d := newDB(t)
	tok := "8888888888888888888888888888888888888888888888888888888888888888"
	uid, _ := d.Users().Insert("grace", tok, "1.1.1.1", "awg0")
	if err := d.Users().SetTelegramUserID(uid, 1104); err != nil {
		t.Fatal(err)
	}
	const stableID = int64(5555)
	_ = d.Users().UpdateThreadID(uid, stableID)
	ftg := &fakeTG{
		sendErrOnce: &tg.APIError{Method: "sendMessage", Description: "Forbidden: bot was kicked", Code: 403},
	}
	disp := NewDispatcher(d, ftg, Config{FailThreshold: 3, RecoveryThreshold: 2})
	tr := state.Transition{
		Kind: state.Hard,
		Next: db.IncidentState{CurrentStatus: "hard", ConsecutiveFails: 3, HardSince: ptrT(time.Now())},
	}
	err := disp.Handle(context.Background(), uid, "grace", "awg_handshake", tr, chk("awg_handshake", "fail", nil))
	if err == nil {
		t.Fatal("expected error to surface, got nil")
	}
	if len(ftg.sentWithKeyboard) != 1 {
		t.Fatalf("expected 1 send attempt (no retry on non-stale err), got %d", len(ftg.sentWithKeyboard))
	}
	u, _ := d.Users().GetByNickname("grace")
	if u.TelegramThreadID == nil || *u.TelegramThreadID != stableID {
		t.Fatalf("thread_id must be untouched on non-stale err: got %v", u.TelegramThreadID)
	}
}

// TestBuildNeighborSummaries: shared helper used by both dispatcher and
// realert; covers the four interesting paths — empty, exclusion of self,
// status stays the check verdict, malformed JSON tolerated (LOGIC-08, TEST-04).
func TestBuildNeighborSummaries(t *testing.T) {
	rows := []db.EventRow{
		{CheckName: "tunnel_self", Status: "fail", DetailsJSON: `{"tunnel_name":"self"}`},
		{CheckName: "tunnel_a", Status: "ok", DetailsJSON: `{"tunnel_name":"alpha","interface":"nwg0","handshake_age_sec":42}`},
		{CheckName: "tunnel_b", Status: "fail", DetailsJSON: `{"tunnel_name":"beta","ping_check_status":"dead"}`},
		{CheckName: "tunnel_c", Status: "ok", DetailsJSON: `not-json`},
	}
	out := BuildNeighborSummaries(rows, "tunnel_self")
	if len(out) != 3 {
		t.Fatalf("expected 3 entries (self excluded), got %d", len(out))
	}
	got := map[string]NeighborSummary{}
	for _, ns := range out {
		got[ns.CheckName] = ns
	}
	if got["tunnel_a"].TunnelName != "alpha" || got["tunnel_a"].HandshakeAge != 42 {
		t.Errorf("alpha row: %+v", got["tunnel_a"])
	}
	// Статус -- вердикт проверки, ping-check его не затирает (контур S1, B7).
	if got["tunnel_b"].Status != "fail" {
		t.Errorf("beta status: %+v", got["tunnel_b"])
	}
	// malformed JSON tolerated: stored Status preserved.
	if got["tunnel_c"].Status != "ok" {
		t.Errorf("tunnel_c with bad JSON should keep stored Status: %+v", got["tunnel_c"])
	}
}

// На боевой форме ping-check выключен у всех: живой резерв обязан остаться живым.
func TestBuildNeighborSummaries_PingCheckDisabledKeepsVerdict(t *testing.T) {
	out := BuildNeighborSummaries([]db.EventRow{
		{CheckName: "tunnel_a", Status: "ok", DetailsJSON: `{"tunnel_name":"alpha","ping_check_status":"disabled"}`},
	}, "tunnel_self")
	if len(out) != 1 || !isLiveStatus(out[0].Status) {
		t.Fatalf("живой резерв потерял статус: %+v", out)
	}
}

// TestBuildNeighborSummaries_Empty: nil input → nil output (no allocation).
func TestBuildNeighborSummaries_Empty(t *testing.T) {
	if got := BuildNeighborSummaries(nil, ""); got != nil {
		t.Fatalf("expected nil for nil input, got %v", got)
	}
}

func TestCollectNeighbors_OmitsStaleTunnelRows(t *testing.T) {
	d := newDB(t)
	uid, err := d.Users().Insert("vasya", "tok", "1.1.1.1", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := d.Events().Insert(uid, "tunnel_fresh", "ok", `{"tunnel_name":"fresh","interface":"nwg0"}`, now); err != nil {
		t.Fatal(err)
	}
	if err := d.Events().Insert(uid, "tunnel_old", "ok", `{"tunnel_name":"old","interface":"nwg1"}`, now.Add(-30*time.Minute)); err != nil {
		t.Fatal(err)
	}

	disp := NewDispatcher(d, &fakeTG{}, Config{})
	got := disp.collectNeighbors(uid, "tunnel_failed")
	if len(got) != 1 {
		t.Fatalf("want only fresh neighbor, got %+v", got)
	}
	if got[0].CheckName != "tunnel_fresh" {
		t.Fatalf("stale neighbor leaked into alert context: %+v", got)
	}
}

// TestDispatcherSetNow_OverridesLastAlertClock pins C14: Dispatcher exposes an
// injectable Now seam (mirroring heartbeat.Watcher / realert.Poller /
// digest.Poller) instead of calling time.Now() directly, so HARD/offline
// timestamps are deterministic under test.
func TestDispatcherSetNow_OverridesLastAlertClock(t *testing.T) {
	d := newDB(t)
	tok := "3333333333333333333333333333333333333333333333333333333333333333"
	uid, _ := d.Users().Insert("clockuser", tok, "1.1.1.1", "awg0")
	if err := d.Users().SetTelegramUserID(uid, 1001); err != nil {
		t.Fatal(err)
	}
	tg := &fakeTG{}
	disp := NewDispatcher(d, tg, Config{FailThreshold: 3, RecoveryThreshold: 2})
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	disp.SetNow(func() time.Time { return fixed })

	tr := state.Transition{
		Kind: state.Hard,
		Next: db.IncidentState{CurrentStatus: "hard", ConsecutiveFails: 3, HardSince: ptrT(fixed)},
	}
	if err := disp.Handle(context.Background(), uid, "clockuser", "awg_handshake", tr, chk("awg_handshake", "fail", nil)); err != nil {
		t.Fatalf("handle: %v", err)
	}
	saved, err := d.State().Get(uid, "awg_handshake")
	if err != nil {
		t.Fatal(err)
	}
	if saved.LastAlertAt == nil {
		t.Fatal("LastAlertAt nil")
	}
	if saved.LastAlertAt.Sub(fixed).Abs() > time.Second {
		t.Errorf("LastAlertAt = %v, want ~%v (injected clock)", saved.LastAlertAt, fixed)
	}

	// SetNow(nil) restores the real wall clock (mirrors Watcher/Poller.SetNow).
	disp.SetNow(nil)
	before := time.Now()
	tr2 := state.Transition{
		Kind: state.Hard,
		Next: db.IncidentState{CurrentStatus: "hard", ConsecutiveFails: 3, HardSince: ptrT(before), LastAlertAt: ptrT(before.Add(-time.Hour))},
	}
	if err := disp.Handle(context.Background(), uid, "clockuser", "dns", tr2, chk("dns", "fail", nil)); err != nil {
		t.Fatalf("handle: %v", err)
	}
	afterState, err := d.State().Get(uid, "dns")
	if err != nil {
		t.Fatal(err)
	}
	if afterState.LastAlertAt == nil || afterState.LastAlertAt.Before(before.Add(-time.Second)) {
		t.Errorf("SetNow(nil) should restore real clock; LastAlertAt=%v, want ~now", afterState.LastAlertAt)
	}
}

func TestDispatcherHardIncludesMiniAppButtonWhenConfigured(t *testing.T) {
	d := newDB(t)
	tok := "1111000000000000000000000000000000000000000000000000000000000000"
	uid, _ := d.Users().Insert("miniapp-router", tok, "1.1.1.1", "awg0")
	if err := d.Users().SetTelegramUserID(uid, 1102); err != nil {
		t.Fatal(err)
	}
	tgc := &fakeTG{}
	disp := NewDispatcher(d, tgc, Config{FailThreshold: 3, RecoveryThreshold: 2, MiniAppBaseURL: "https://wg.example.test"})

	tr := state.Transition{
		Kind: state.Hard,
		Next: db.IncidentState{CurrentStatus: "hard", ConsecutiveFails: 3, HardSince: ptrT(time.Now())},
	}
	if err := disp.Handle(context.Background(), uid, "miniapp-router", "awg_handshake", tr, chk("awg_handshake", "fail", map[string]any{"error": "details"})); err != nil {
		t.Fatalf("handle: %v", err)
	}
	if len(tgc.sentWithKeyboard) != 1 {
		t.Fatalf("sentWithKeyboard %d messages", len(tgc.sentWithKeyboard))
	}
	kb := tgc.sentWithKeyboard[0].keyboard
	wantURL := fmt.Sprintf("https://wg.example.test/miniapp/?router=%d", uid)
	var got string
	for _, row := range kb.InlineKeyboard {
		for _, btn := range row {
			if btn.WebApp != nil {
				got = btn.WebApp.URL
			}
		}
	}
	if got != wantURL {
		t.Fatalf("web_app button URL = %q, want %q", got, wantURL)
	}
}

func TestDispatcherHardOmitsMiniAppButtonWhenNotConfigured(t *testing.T) {
	cases := []struct {
		name string
		base string
	}{
		{"empty base", ""},
		{"http base rejected", "http://example.com"},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := newDB(t)
			tok := fmt.Sprintf("2222%060d", i)
			uid, _ := d.Users().Insert("no-miniapp-router", tok, "1.1.1.1", "awg0")
			if err := d.Users().SetTelegramUserID(uid, int64(1103+i)); err != nil {
				t.Fatal(err)
			}
			tgc := &fakeTG{}
			disp := NewDispatcher(d, tgc, Config{FailThreshold: 3, RecoveryThreshold: 2, MiniAppBaseURL: c.base})

			tr := state.Transition{
				Kind: state.Hard,
				Next: db.IncidentState{CurrentStatus: "hard", ConsecutiveFails: 3, HardSince: ptrT(time.Now())},
			}
			if err := disp.Handle(context.Background(), uid, "no-miniapp-router", "awg_handshake", tr, chk("awg_handshake", "fail", map[string]any{"error": "details"})); err != nil {
				t.Fatalf("handle: %v", err)
			}
			kb := tgc.sentWithKeyboard[0].keyboard
			hasSilence := false
			for _, row := range kb.InlineKeyboard {
				for _, btn := range row {
					if btn.WebApp != nil {
						t.Fatalf("unexpected web_app button: %+v", btn)
					}
					if strings.HasPrefix(btn.CallbackData, "silence:") {
						hasSilence = true
					}
				}
			}
			if !hasSilence {
				t.Fatalf("silence button must remain even without app URL: %+v", kb)
			}
		})
	}
}

// recordingSink -- счётчик рассылки: тесту важно, кому ушло, а не как.
type recordingSink struct {
	tracked  []int64 // routerUserID для каждой отправки тревоги
	plain    []int64 // routerUserID для отправок без кнопок
	replies  []int64 // routerUserID для каждого «починилось»
	checks   []string
	delivers int
	// trackedSilent / repliesSilent -- шла ли каждая отправка без звука.
	trackedSilent []bool
	repliesSilent []bool
	replyErr      error
}

func (r *recordingSink) Send(_ context.Context, routerUserID int64, _, _ string) (int, error) {
	r.plain = append(r.plain, routerUserID)
	return r.delivers, nil
}

func (r *recordingSink) SendTracked(_ context.Context, routerUserID int64, checkName, _, _ string, _ *tg.InlineKeyboardMarkup, silent bool) (int, error) {
	r.tracked = append(r.tracked, routerUserID)
	r.trackedSilent = append(r.trackedSilent, silent)
	r.checks = append(r.checks, checkName)
	return r.delivers, nil
}

func (r *recordingSink) ReplyToEach(_ context.Context, routerUserID int64, checkName, _, _ string, silent bool) error {
	r.replies = append(r.replies, routerUserID)
	r.repliesSilent = append(r.repliesSilent, silent)
	r.checks = append(r.checks, checkName)
	return r.replyErr
}

// Тревога уходит рассылкой по личкам, а не в тему группы.
func TestDispatcherHardFansOutToDMs(t *testing.T) {
	d := newDB(t)
	tok := "8888000000000000000000000000000000000000000000000000000000000000"
	uid, _ := d.Users().Insert("router-a", tok, "1.1.1.1", "awg0")
	tgc := &fakeTG{}
	disp := NewDispatcher(d, tgc, Config{FailThreshold: 3, RecoveryThreshold: 2})
	sink := &recordingSink{delivers: 2}
	disp.SetNotifySink(sink)

	hardSince := time.Now().Add(-2 * time.Minute).UTC()
	tr := state.Transition{
		Kind: state.Hard,
		Next: db.IncidentState{CurrentStatus: "hard", ConsecutiveFails: 3, HardSince: &hardSince},
	}
	if err := disp.Handle(context.Background(), uid, "router-a", "awg_handshake", tr,
		chk("awg_handshake", "fail", map[string]any{"error": "details"})); err != nil {
		t.Fatal(err)
	}

	if len(sink.tracked) != 1 || sink.tracked[0] != uid {
		t.Fatalf("рассылка=%v, ждали одну по роутеру %d", sink.tracked, uid)
	}
	// Тревога с кнопками уходит через SendMessageWithKeyboard, поэтому
	// проверяем оба канала: пустой `sent` сам по себе ничего не доказывает.
	if len(tgc.sent) != 0 || len(tgc.sentWithKeyboard) != 0 {
		t.Fatalf("в тему группы ушло %d+%d сообщений, ждали ноль",
			len(tgc.sent), len(tgc.sentWithKeyboard))
	}
}

// «Починилось» приходит ответом каждому, и переписка по проверке забывается.
func TestDispatcherRecoveryRepliesToEach(t *testing.T) {
	d := newDB(t)
	tok := "7777000000000000000000000000000000000000000000000000000000000000"
	uid, _ := d.Users().Insert("router-b", tok, "1.1.1.1", "awg0")
	if err := d.AlertMessages().Put(uid, "awg_handshake", 1001, 555); err != nil {
		t.Fatal(err)
	}
	tgc := &fakeTG{}
	disp := NewDispatcher(d, tgc, Config{FailThreshold: 3, RecoveryThreshold: 2})
	sink := &recordingSink{}
	disp.SetNotifySink(sink)

	tr := state.Transition{Kind: state.Recovery, Next: db.IncidentState{CurrentStatus: "ok"}}
	if err := disp.Handle(context.Background(), uid, "router-b", "awg_handshake", tr,
		chk("awg_handshake", "ok", nil)); err != nil {
		t.Fatal(err)
	}

	if len(sink.replies) != 1 || sink.replies[0] != uid {
		t.Fatalf("ответов=%v, ждали один по роутеру %d", sink.replies, uid)
	}
	left, err := d.AlertMessages().List(uid, "awg_handshake")
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("переписка=%v, после «починилось» её надо забыть", left)
	}
}

func hardTr() state.Transition {
	hardSince := time.Now().Add(-2 * time.Minute).UTC()
	return state.Transition{
		Kind: state.Hard,
		Next: db.IncidentState{CurrentStatus: "hard", ConsecutiveFails: 3, HardSince: &hardSince},
	}
}

// Включённая автопочинка -- строка в тревоге; текст и кнопки тревоги
// диспетчер помнит, чтобы починка дописывала ход прямо в неё.
func TestDispatcher_HardRemembersTextAndAutoRepairHint(t *testing.T) {
	d := newDB(t)
	uid, _ := d.Users().Insert("router-a", "6666000000000000000000000000000000000000000000000000000000000000", "1.1.1.1", "awg0")
	disp := NewDispatcher(d, &fakeTG{}, Config{FailThreshold: 3, RecoveryThreshold: 2, MiniAppBaseURL: "https://example.com"})
	disp.SetNotifySink(&recordingSink{delivers: 1})
	var asked []string
	disp.SetAutoRepairHint(func(userID int64, check string) bool {
		asked = append(asked, check)
		return userID == uid && check == "tunnel_awg11"
	})

	if _, _, ok := disp.Last(uid, "tunnel_awg11"); ok {
		t.Fatal("до тревоги помнить нечего")
	}
	if err := disp.Handle(context.Background(), uid, "router-a", "tunnel_awg11", hardTr(),
		chk("tunnel_awg11", "fail", map[string]any{"tunnel_name": "Франкфурт"})); err != nil {
		t.Fatal(err)
	}
	text, kb, ok := disp.Last(uid, "tunnel_awg11")
	if !ok || !strings.Contains(text, "Автопочинка включена — начинаю чинить, допишу сюда.") {
		t.Fatalf("тревога не запомнена или без строки автопочинки (ok=%v):\n%s", ok, text)
	}
	if kb == nil || len(kb.InlineKeyboard) != 2 {
		t.Fatalf("кнопки тревоги не запомнены: %+v", kb)
	}

	if err := disp.Handle(context.Background(), uid, "router-a", "awg_handshake", hardTr(),
		chk("awg_handshake", "fail", nil)); err != nil {
		t.Fatal(err)
	}
	if text, _, _ := disp.Last(uid, "awg_handshake"); strings.Contains(text, "Автопочинка") {
		t.Fatalf("строка автопочинки в чужой тревоге:\n%s", text)
	}
	if len(asked) != 2 {
		t.Fatalf("подсказку спросили %v раз", asked)
	}

	// «Восстановилось» -- случай закрыт, помнить тревогу незачем.
	tr := state.Transition{Kind: state.Recovery, Next: db.IncidentState{CurrentStatus: "ok"}}
	if err := disp.Handle(context.Background(), uid, "router-a", "tunnel_awg11", tr, chk("tunnel_awg11", "ok", nil)); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := disp.Last(uid, "tunnel_awg11"); ok {
		t.Fatal("после восстановления тревога всё ещё в памяти")
	}
}

// Починка уже дописала «Починил» в тревогу -- второе «восстановилось»
// ответом не шлётся; состояние и переписка закрываются как обычно.
func TestDispatcher_RecoverySkippedWhenCovered(t *testing.T) {
	d := newDB(t)
	uid, _ := d.Users().Insert("router-c", "5555000000000000000000000000000000000000000000000000000000000000", "1.1.1.1", "awg0")
	if err := d.AlertMessages().Put(uid, "tunnel_awg11", 1001, 555); err != nil {
		t.Fatal(err)
	}
	disp := NewDispatcher(d, &fakeTG{}, Config{FailThreshold: 3, RecoveryThreshold: 2})
	sink := &recordingSink{}
	disp.SetNotifySink(sink)
	disp.SetCovered(func(userID int64, check string) bool { return userID == uid && check == "tunnel_awg11" })

	tr := state.Transition{Kind: state.Recovery, Next: db.IncidentState{CurrentStatus: "ok"}}
	if err := disp.Handle(context.Background(), uid, "router-c", "tunnel_awg11", tr, chk("tunnel_awg11", "ok", nil)); err != nil {
		t.Fatal(err)
	}
	if len(sink.replies) != 0 {
		t.Fatalf("ответов=%v, закрытая починкой проверка не получает второго «восстановилось»", sink.replies)
	}
	saved, err := d.State().Get(uid, "tunnel_awg11")
	if err != nil || saved.CurrentStatus != "ok" {
		t.Fatalf("состояние не сохранено: %+v err=%v", saved, err)
	}
	left, err := d.AlertMessages().List(uid, "tunnel_awg11")
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("переписка=%v, её надо забыть и здесь", left)
	}

	// Не закрытая проверка -- ответ как раньше.
	if err := disp.Handle(context.Background(), uid, "router-c", "awg_handshake", tr, chk("awg_handshake", "ok", nil)); err != nil {
		t.Fatal(err)
	}
	if len(sink.replies) != 1 {
		t.Fatalf("ответов=%v, ждали один -- по незакрытой проверке", sink.replies)
	}
}

// editTG -- fakeTG с правками: нить починки правит тревогу.
type editTG struct {
	fakeTG
	edits int
}

func (e *editTG) EditMessageText(context.Context, int64, int64, string, string, *tg.InlineKeyboardMarkup) error {
	e.mu.Lock()
	e.edits++
	e.mu.Unlock()
	return nil
}

// Диспетчер вместе с настоящей нитью починки: закрытие одноразовое,
// снимается новой тревогой и итогом «сам не смог».
func TestDispatcher_CoveredWithRealRepairs(t *testing.T) {
	d := newDB(t)
	uid, _ := d.Users().Insert("router-d", "4444000000000000000000000000000000000000000000000000000000000000", "1.1.1.1", "awg0")
	if err := d.Users().SetTelegramUserID(uid, 1001); err != nil {
		t.Fatal(err)
	}
	etg := &editTG{}
	disp := NewDispatcher(d, etg, Config{FailThreshold: 3, RecoveryThreshold: 2})
	sink := &recordingSink{delivers: 1}
	disp.SetNotifySink(sink)
	repairs := notify.NewRepairs(notify.NewFanout(d, etg, slog.Default(), 0), etg, d, disp, time.Now)
	disp.SetCovered(repairs.TakeCovered)
	disp.SetHardHook(repairs.Uncover)
	ctx := context.Background()
	const check = "tunnel_awg11"
	recovery := state.Transition{Kind: state.Recovery, Next: db.IncidentState{CurrentStatus: "ok"}}
	hard := func() {
		t.Helper()
		if err := disp.Handle(ctx, uid, "router-d", check, hardTr(), chk(check, "fail", nil)); err != nil {
			t.Fatal(err)
		}
		if err := d.AlertMessages().Put(uid, check, 1001, 77); err != nil {
			t.Fatal(err)
		}
	}
	recoverNow := func() {
		t.Helper()
		if err := disp.Handle(ctx, uid, "router-d", check, recovery, chk(check, "ok", nil)); err != nil {
			t.Fatal(err)
		}
	}

	// 1. «Восстановилось» раньше Done: ответа нет, правка «Починил» есть.
	hard()
	th := repairs.Begin(ctx, uid, check)
	recoverNow()
	if len(sink.replies) != 0 {
		t.Fatalf("ответов=%v, пока идёт починка, «восстановилось» гасится", sink.replies)
	}
	th.Done(ctx, "Починил.")
	if etg.edits == 0 {
		t.Fatal("итог «Починил» не дописан в тревогу")
	}

	// 2. Новый случай без починки -- обычный ответ (одноразовость).
	hard()
	recoverNow()
	if len(sink.replies) != 1 {
		t.Fatalf("ответов=%v, новый случай обязан получить «восстановилось»", sink.replies)
	}

	// 3. «Сам не смог» -- позже поднялся сам: обычный ответ.
	hard()
	repairs.Begin(ctx, uid, check).NeedHuman(ctx, "Починить VPN-туннель «Франкфурт» сам не смог.", "")
	recoverNow()
	if len(sink.replies) != 2 {
		t.Fatalf("ответов=%v, после «сам не смог» ответ обязан уйти", sink.replies)
	}

	// 4. Done, затем новая тревога до «восстановилось»: метка снята.
	hard()
	repairs.Begin(ctx, uid, check).Done(ctx, "Починил.")
	hard()
	recoverNow()
	if len(sink.replies) != 3 {
		t.Fatalf("ответов=%v, новая тревога не снимает закрытие прежней починки", sink.replies)
	}
}

// «Тише на час» нажали под карточкой, а проверка уже восстановилась
// (автомат в ok, «восстановилось» ещё в очереди доставки): память карточки
// не дополняется -- нить починки иначе вписала бы строку тишины в тревогу,
// которой уже нет. Пока тревога в hard -- как раньше.
func TestDispatcher_NoteAlertActionSkipsRecoveredCheck(t *testing.T) {
	d := newDB(t)
	uid, _ := d.Users().Insert("router-r", "6666000000000000000000000000000000000000000000000000000000000001", "198.51.100.7", "awg0")
	disp := NewDispatcher(d, &fakeTG{}, Config{FailThreshold: 3, RecoveryThreshold: 2})
	disp.SetNotifySink(&recordingSink{delivers: 1})
	if err := disp.Handle(context.Background(), uid, "router-r", "dns", hardTr(), chk("dns", "fail", nil)); err != nil {
		t.Fatal(err)
	}
	disp.NoteAlertAction(uid, "dns", "скрыты до 12:00")
	if text, kb, _ := disp.Last(uid, "dns"); !strings.Contains(text, "скрыты до 12:00") || len(kb.InlineKeyboard) != 0 {
		t.Fatalf("в hard карточка дополняется и теряет кнопки: %q %+v", text, kb)
	}

	if err := disp.Handle(context.Background(), uid, "router-r", "dns", hardTr(), chk("dns", "fail", nil)); err != nil {
		t.Fatal(err)
	}
	before, beforeKB, _ := disp.Last(uid, "dns")
	deliver, err := disp.Apply(uid, "router-r", "dns", state.Transition{Kind: state.Recovery, Next: db.IncidentState{CurrentStatus: "ok", ConsecutiveOKs: 2}}, chk("dns", "ok", nil))
	if err != nil || deliver == nil {
		t.Fatalf("Apply recovery: %v", err)
	}
	disp.NoteAlertAction(uid, "dns", "скрыты до 13:00")
	text, kb, ok := disp.Last(uid, "dns")
	if !ok {
		t.Fatal("память карточки забыта до доставки «восстановилось»")
	}
	if text != before || strings.Contains(text, "13:00") || len(kb.InlineKeyboard) != len(beforeKB.InlineKeyboard) {
		t.Fatalf("восстановившаяся карточка дополнена: %q %+v", text, kb)
	}
}

func TestMutedHardAndRecoveryKeepIncidentWithoutDelivery(t *testing.T) {
	d := newDB(t)
	uid, err := d.Users().Insert("muted-router", strings.Repeat("4", 64), "198.51.100.15", "awg0")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Users().SetTelegramUserID(uid, 1001); err != nil {
		t.Fatal(err)
	}
	if err := d.NotifyMutes().SetMuted(1001, uid, true); err != nil {
		t.Fatal(err)
	}
	f := &fakeTG{}
	di := NewDispatcher(d, f, Config{})
	now := time.Now()
	tr := state.Transition{Kind: state.Hard, Next: db.IncidentState{CurrentStatus: "hard", HardSince: &now, LastAlertAt: &now}}
	if err := di.Handle(context.Background(), uid, "muted-router", "dns", tr, chk("dns", "fail", nil)); err != nil {
		t.Fatal(err)
	}
	st, err := d.State().Get(uid, "dns")
	if err != nil || st.CurrentStatus != "hard" || st.LastAlertAt != nil {
		t.Fatalf("unexpected delivery record: %+v (%v)", st, err)
	}
	if err := d.NotifyMutes().SetMuted(1001, uid, false); err != nil {
		t.Fatal(err)
	}
	tr = state.Transition{Kind: state.Recovery, Next: db.IncidentState{CurrentStatus: "ok"}}
	if err := di.Handle(context.Background(), uid, "muted-router", "dns", tr, chk("dns", "ok", nil)); err != nil {
		t.Fatal(err)
	}
	if len(f.sent)+len(f.sentWithKeyboard) != 0 {
		t.Fatal("delivered recovery for a muted, undelivered alert")
	}
}

func TestDispatcher_RecoveryMaybeDeliveredDoesNotQueueOwedReply(t *testing.T) {
	d := newDB(t)
	uid, _ := d.Users().Insert("maybe-rec", strings.Repeat("5", 64), "198.51.100.16", "awg0")
	disp := NewDispatcher(d, &fakeTG{}, Config{})
	sink := &recordingSink{
		delivers: 1,
		replyErr: errors.Join(notify.ErrNoneDelivered, context.DeadlineExceeded),
	}
	disp.SetNotifySink(sink)

	now := time.Now().UTC()
	if err := disp.Handle(context.Background(), uid, "maybe-rec", "dns", state.Transition{
		Kind: state.Hard,
		Next: db.IncidentState{CurrentStatus: "hard", HardSince: &now, LastAlertAt: &now},
	}, chk("dns", "fail", nil)); err != nil {
		t.Fatal(err)
	}
	if err := d.AlertMessages().Put(uid, "dns", 1001, 55); err != nil {
		t.Fatal(err)
	}

	err := disp.Handle(context.Background(), uid, "maybe-rec", "dns", state.Transition{
		Kind: state.Recovery,
		Next: db.IncidentState{CurrentStatus: "ok"},
	}, chk("dns", "ok", nil))
	if err != nil {
		t.Fatalf("ambiguous recovery (MaybeDelivered) must not error/retry, got %v", err)
	}
	due, dueErr := d.OwedReplies().List()
	if dueErr != nil {
		t.Fatal(dueErr)
	}
	if len(due) != 0 {
		t.Fatalf("expected 0 owed replies on MaybeDelivered recovery, got %+v", due)
	}
	msgs, msgErr := d.AlertMessages().List(uid, "dns")
	if msgErr != nil {
		t.Fatal(msgErr)
	}
	if len(msgs) != 0 {
		t.Fatalf("expected alert_messages cleared on MaybeDelivered recovery, got %+v", msgs)
	}
}
