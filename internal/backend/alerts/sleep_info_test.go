package alerts

import (
	"strings"
	"testing"
	"time"
)

func TestRenderSleepInfo(t *testing.T) {
	last := time.Date(2026, 5, 15, 11, 32, 7, 0, time.UTC)
	card := RenderSleepInfo("client-h", last)
	if card.Badge != "🌙" {
		t.Errorf("badge: want 🌙, got %q", card.Badge)
	}
	if !strings.Contains(card.Summary, "client-h") {
		t.Errorf("summary missing nick: %q", card.Summary)
	}
	if !strings.Contains(card.Summary, "14:32 МСК") {
		t.Errorf("summary must include MSK HH:MM of lastSeen, got %q", card.Summary)
	}
	if card.Details != "" || card.Hint != "" {
		t.Errorf("sleep info must be one-liner; details=%q hint=%q", card.Details, card.Hint)
	}
}
