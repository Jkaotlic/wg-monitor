package alerts

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Jkaotlic/wg-monitor/internal/backend/tg"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// UnstickSender -- notify.Fanout.
type UnstickSender interface {
	SendSilentKeyboard(ctx context.Context, routerUserID int64, text, parseMode string, kb *tg.InlineKeyboardMarkup) (int, error)
}

// UnstickNotifier шлёт владельцу беззвучное «VPN-туннель завис — вывел».
type UnstickNotifier struct{ s UnstickSender }

func NewUnstickNotifier(s UnstickSender) *UnstickNotifier { return &UnstickNotifier{s: s} }

func (n *UnstickNotifier) SendUnstick(ctx context.Context, userID int64, nickname string, events []wire.UnstickEvent) error {
	var errs []error
	for _, ev := range events {
		if ev.Result != wire.UnstickFixed {
			continue
		}
		if _, err := n.s.SendSilentKeyboard(ctx, userID, FormatUnstickFixed(nickname, ev), "", nil); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// FormatUnstickFixed -- текст владельцу. Без служебных слов awg-manager
// (alerts-speak-to-owner): только что было и что сделано.
func FormatUnstickFixed(nickname string, ev wire.UnstickEvent) string {
	name := strings.TrimSpace(ev.TunnelName)
	if name == "" {
		name = ev.TunnelID
	}
	// текст выбирается по ИТОГУ (To), а не по исходному статусу: выключенный
	// туннель в broken лечится остановкой, включённый в stopping -- перезапуском
	var what string
	switch ev.To {
	case "stopped", "disabled", "not_created":
		what = "был выключен, но не останавливался — остановил."
	case "running":
		if slices.Contains(ev.Steps, "start") {
			what = "был включён, но не запустился — запустил, работает."
		} else {
			what = "завис в awg-manager — перезапустил, работает."
		}
	default:
		what = "завис в awg-manager — вывел из зависания."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "🔧 %s\nVPN-туннель «%s» %s", nickname, name, what)
	if slices.Contains(ev.Steps, "service_restart") {
		b.WriteString("\nПришлось перезапустить awg-manager целиком.")
	}
	return b.String()
}
