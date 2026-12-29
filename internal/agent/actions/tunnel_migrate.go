package actions

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// MigrateTunnelToNativeWG exports a tunnel's config from awg-manager, creates
// a replacement tunnel on the nativewg backend, starts it, registers it in
// HydraRoute policies (when installed), switches default route / rebinds
// rules, and only then removes the old tunnel. Private keys and raw config
// contents are never logged or returned in the output.
func MigrateTunnelToNativeWG(ctx context.Context, client *awgmgr.Client, exec ExecFunc, sleep func(context.Context, time.Duration) error, tunnelID string) (status, output string) {
	tunnelID = strings.TrimSpace(tunnelID)
	if tunnelID == "" {
		return "err", "tunnel_migrate_backend: не указан идентификатор туннеля"
	}
	if client == nil {
		return "err", "awgmgr client not configured"
	}

	all, err := client.TunnelsAll(ctx)
	if err != nil {
		return "err", fmt.Sprintf("Не удалось прочитать список VPN-туннелей: %v", err)
	}
	var target *awgmgr.Tunnel
	for i := range all.Tunnels {
		if all.Tunnels[i].ID == tunnelID {
			t := all.Tunnels[i]
			target = &t
			break
		}
	}
	if target == nil {
		return "err", fmt.Sprintf("VPN-туннель %q не найден на роутере.", tunnelID)
	}
	oldBackend := normalizeImportBackend(tunnelBackend(*target))
	if oldBackend == defaultImportBackend {
		return "ok", fmt.Sprintf("VPN-туннель «%s» (%s) уже работает в режиме NativeWG.", target.Name, target.ID)
	}

	rawConf, err := client.ExportConf(ctx, target.ID)
	if err != nil {
		return "err", fmt.Sprintf("Не удалось выгрузить конфиг «%s»: %v", target.Name, err)
	}
	if _, err := ParseWGConf(rawConf); err != nil {
		return "err", fmt.Sprintf("Выгруженный конфиг «%s» не прошёл проверку: %v", target.Name, err)
	}

	wasDefault := target.DefaultRoute
	if s, serr := client.Settings(ctx); serr == nil && s != nil && strings.EqualFold(s.ActiveDefaultTunnelID(), target.ID) {
		wasDefault = true
	}

	// Create the new nativewg tunnel first; keep the old tunnel untouched on failure.
	newTun, err := client.ImportConf(ctx, rawConf, target.Name, defaultImportBackend)
	if err != nil {
		slog.Warn("tunnel migrate failed", "old_id", target.ID, "stage", "import", "err", err)
		return "err", fmt.Sprintf("Не удалось создать копию «%s» в режиме NativeWG (старый туннель %s сохранён): %v", target.Name, target.ID, err)
	}

	var b strings.Builder
	partial := false
	fmt.Fprintf(&b, "✅ Создан новый VPN-туннель «%s» в режиме NativeWG (id=%s, старый id=%s).", target.Name, newTun.ID, target.ID)

	if err := client.StartTunnel(ctx, newTun.ID); err != nil {
		slog.Warn("tunnel migrate: start failed", "old_id", target.ID, "new_id", newTun.ID, "err", err)
		fmt.Fprintf(&b, "\n⚠️ Запустить новый туннель не удалось: %v", err)
		partial = true
	}
	if line := verifyImportedTunnel(ctx, client, sleep, newTun.ID); line != "" {
		fmt.Fprintf(&b, "\n%s", line)
		if strings.Contains(line, "⚠️") {
			partial = true
		}
	}

	// Register in HydraRoute policies when HR Neo is installed.
	if hs, hsErr := client.HydraRouteStatus(ctx); hsErr == nil && hs.Installed {
		imported, ferr := waitImportedStarted(ctx, client, sleep, newTun.ID)
		switch {
		case ferr != nil:
			slog.Warn("tunnel migrate: tunnel not re-read for hydraroute", "new_id", newTun.ID, "err", ferr)
			fmt.Fprintf(&b, "\n⚠️ Перечитать новый туннель для политики HydraRoute не вышло — проверьте политику вручную.")
			partial = true
		case !tunnelLooksStarted(*imported):
			fmt.Fprintf(&b, "\n⚠️ Новый туннель не успел подняться для автоматического добавления в политику HydraRoute.")
			partial = true
		default:
			if changed, perr := addTunnelToHydraRoutePolicies(ctx, client, *imported); perr != nil {
				slog.Warn("tunnel migrate: hydraroute policy update failed", "new_id", newTun.ID, "err", perr)
				fmt.Fprintf(&b, "\n⚠️ Добавить новый туннель в политику HydraRoute не удалось: %v", perr)
				partial = true
			} else if changed > 0 {
				fmt.Fprintf(&b, "\n🔁 Политика HydraRoute обновлена (целей: %d).", changed)
			}
		}
		if exec != nil {
			if _, execErr := exec(ctx, "/opt/etc/init.d/S99hrneo", "restart"); execErr != nil {
				slog.Warn("tunnel migrate: hydraroute restart failed", "new_id", newTun.ID, "err", execErr)
				fmt.Fprintf(&b, "\n⚠️ Перезапустить HydraRoute не удалось: %v", execErr)
				partial = true
			} else {
				fmt.Fprintf(&b, "\n🔁 HydraRoute перезапущен.")
			}
		}
	}

	if wasDefault {
		if err := client.ToggleDefaultRoute(ctx, newTun.ID); err != nil {
			slog.Warn("tunnel migrate: toggle default route failed", "old_id", target.ID, "new_id", newTun.ID, "err", err)
			fmt.Fprintf(&b, "\n⚠️ Не удалось переключить главный выход на %s (старый туннель %s НЕ удалён): %v", newTun.ID, target.ID, err)
			return "partial", b.String()
		}
		fmt.Fprintf(&b, "\n🔁 Главный выход переключён на %s.", newTun.ID)
	}

	rebindJSON, rebindErr := RouteRebind(ctx, client, target.ID, newTun.ID)
	if rebindErr != nil {
		slog.Warn("tunnel migrate: rebind failed", "old_id", target.ID, "new_id", newTun.ID, "err", rebindErr)
		fmt.Fprintf(&b, "\n⚠️ Не удалось перенести маршруты со старого туннеля (старый туннель %s НЕ удалён): %v", target.ID, rebindErr)
		return "partial", b.String()
	}
	var rr wire.RouteRebindResult
	if err := json.Unmarshal([]byte(rebindJSON), &rr); err == nil {
		failed := rr.DNS.Failed + rr.HRNeo.Failed + rr.Static.Failed
		moved := rr.DNS.OK + rr.HRNeo.OK + rr.Static.OK
		if moved > 0 {
			fmt.Fprintf(&b, "\n🔁 Перенесено маршрутов: %d.", moved)
		}
		if failed > 0 {
			fmt.Fprintf(&b, "\n⚠️ Часть маршрутов не перенеслась (%d) — старый туннель %s НЕ удалён.", failed, target.ID)
			return "partial", b.String()
		}
	}

	if partial {
		fmt.Fprintf(&b, "\n⚠️ Из-за предупреждений выше старый туннель %s оставлен на месте.", target.ID)
		return "partial", b.String()
	}

	if err := client.DeleteTunnel(ctx, target.ID); err != nil {
		slog.Warn("tunnel migrate: delete old failed", "old_id", target.ID, "new_id", newTun.ID, "err", err)
		fmt.Fprintf(&b, "\n⚠️ Новый туннель работает, но удалить старый %s не удалось: %v", target.ID, err)
		return "partial", b.String()
	}
	fmt.Fprintf(&b, "\n🗑 Старый туннель %s (%s) удалён.", target.ID, oldBackend)
	return "ok", b.String()
}
