package notify

import (
	"context"
	"testing"

	"github.com/Jkaotlic/wg-monitor/internal/backend/tg"
)

func TestPhaseDoneWithoutMiniappURLPassesEmptyMarkupToStripSilenceButton(t *testing.T) {
	d, router := threadSetup(t)
	tgc := &threadTG{}
	// Keyboard without WebApp button (simulates missing MiniAppBaseURL): only silence callback.
	silenceOnly := tg.AlertKeyboard(router, threadCheck, "")
	texts := fakeTexts{text: threadAlert, kb: &silenceOnly, ok: true}
	r := newTestRepairs(d, tgc, texts, nil)

	th := r.Begin(context.Background(), router, threadCheck)
	th.Done(context.Background(), "Починил VPN-туннель.")

	if len(tgc.edits) != 2 {
		t.Fatalf("edits = %d, want 2", len(tgc.edits))
	}
	for _, ed := range tgc.edits {
		if ed.kb == nil {
			t.Fatalf("chat %d: EditMessageText got nil markup — Telegram would keep old silence button", ed.chatID)
		}
		if len(ed.kb.InlineKeyboard) != 0 {
			t.Fatalf("chat %d: expected empty InlineKeyboardMarkup, got %+v", ed.chatID, ed.kb.InlineKeyboard)
		}
	}
}
