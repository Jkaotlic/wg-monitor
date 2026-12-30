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

	wasRunning := tunnelLooksStarted(*target)
	wasDefault := target.DefaultRoute
	wasActiveDefault := false
	activeRouteKind := "awg"
	if s, serr := client.Settings(ctx); serr == nil && s != nil && strings.EqualFold(s.ActiveDefaultTunnelID(), target.ID) {
		wasActiveDefault = true
		wasDefault = true
		if k := strings.TrimSpace(s.Download.RouteKind); k != "" {
			activeRouteKind = k
		}
	}

	// Create the new nativewg tunnel first; keep the old tunnel untouched on failure.
	newTun, err := client.ImportConf(ctx, rawConf, target.Name, defaultImportBackend)
	if err != nil {
		slog.Warn("tunnel migrate failed", "old_id", target.ID, "stage", "import", "err", err)
		return "err", fmt.Sprintf("Не удалось создать копию «%s» в режиме NativeWG (старый туннель %s сохранён): %v", target.Name, target.ID, err)
	}

	var b strings.Builder
	partial := false
	stoppedOld := false
	fmt.Fprintf(&b, "✅ Создан новый VPN-туннель «%s» в режиме NativeWG (id=%s, старый id=%s).", target.Name, newTun.ID, target.ID)

	if wasRunning {
		if err := client.StopTunnel(ctx, target.ID); err != nil {
			_ = client.DeleteTunnel(ctx, newTun.ID)
			slog.Warn("tunnel migrate: stop old failed", "old_id", target.ID, "new_id", newTun.ID, "err", err)
			return "err", fmt.Sprintf("Не удалось остановить старый туннель %s перед запуском NativeWG-копии (копия %s удалена): %v", target.ID, newTun.ID, err)
		}
		stoppedOld = true
		if sleep != nil {
			if err := sleep(ctx, time.Second); err != nil {
				rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				defer cancel()
				delErr := client.DeleteTunnel(rbCtx, newTun.ID)
				restoreErr := client.StartTunnel(rbCtx, target.ID)
				var rb strings.Builder
				fmt.Fprintf(&rb, "Миграция прервана после остановки %s: %v.", target.ID, err)
				if delErr != nil {
					fmt.Fprintf(&rb, " Удалить копию %s не удалось: %v.", newTun.ID, delErr)
				} else {
					fmt.Fprintf(&rb, " Копия %s удалена.", newTun.ID)
				}
				if restoreErr != nil {
					fmt.Fprintf(&rb, " ⚠️ Запустить старый туннель %s обратно не удалось: %v.", target.ID, restoreErr)
				} else {
					fmt.Fprintf(&rb, " Старый туннель %s запущен обратно.", target.ID)
				}
				return "err", rb.String()
			}
		}
	}

	startErr := client.StartTunnel(ctx, newTun.ID)
	if startErr != nil {
		slog.Warn("tunnel migrate: start failed", "old_id", target.ID, "new_id", newTun.ID, "err", startErr)
	}
	imported, ferr := waitImportedStarted(ctx, client, sleep, newTun.ID)
	if startErr != nil || ferr != nil || imported == nil || !tunnelLooksStarted(*imported) {
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_ = client.StopTunnel(rbCtx, newTun.ID)
		delErr := client.DeleteTunnel(rbCtx, newTun.ID)
		var rb strings.Builder
		fmt.Fprintf(&rb, "Не удалось запустить копию «%s» (%s) в режиме NativeWG", target.Name, newTun.ID)
		switch {
		case startErr != nil:
			fmt.Fprintf(&rb, ": %v.", startErr)
		case ferr != nil:
			fmt.Fprintf(&rb, ": не удалось перечитать состояние: %v.", ferr)
		case imported != nil:
			reason := fmt.Sprintf("status=%s, enabled=%t", imported.Status, imported.Enabled)
			if imported.HasAddressConflict {
				reason += ", address_conflict=true"
			}
			fmt.Fprintf(&rb, " (%s).", reason)
		default:
			rb.WriteString(".")
		}
		if delErr != nil {
			fmt.Fprintf(&rb, " Удалить копию %s не удалось: %v.", newTun.ID, delErr)
		} else {
			fmt.Fprintf(&rb, " Копия %s удалена.", newTun.ID)
		}
		if stoppedOld {
			if restoreErr := client.StartTunnel(rbCtx, target.ID); restoreErr != nil {
				fmt.Fprintf(&rb, " ⚠️ Запустить старый туннель %s обратно не удалось: %v.", target.ID, restoreErr)
			} else {
				fmt.Fprintf(&rb, " Старый туннель %s запущен обратно.", target.ID)
			}
		} else {
			fmt.Fprintf(&rb, " Старый туннель %s сохранён без изменений.", target.ID)
		}
		return "err", rb.String()
	}

	if line := verifyImportedTunnel(ctx, client, sleep, newTun.ID); line != "" {
		fmt.Fprintf(&b, "\n%s", line)
		if strings.Contains(line, "⚠️") {
			partial = true
		}
	}

	// Register in HydraRoute policies when HR Neo is installed.
	if hs, hsErr := client.HydraRouteStatus(ctx); hsErr == nil && hs.Installed {
		if changed, perr := addTunnelToHydraRoutePolicies(ctx, client, *imported); perr != nil {
			slog.Warn("tunnel migrate: hydraroute policy update failed", "new_id", newTun.ID, "err", perr)
			fmt.Fprintf(&b, "\n⚠️ Добавить новый туннель в политику HydraRoute не удалось: %v", perr)
			partial = true
		} else if changed > 0 {
			fmt.Fprintf(&b, "\n🔁 Политика HydraRoute обновлена (целей: %d).", changed)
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

	if wasDefault && !imported.DefaultRoute {
		if err := client.ToggleDefaultRoute(ctx, newTun.ID); err != nil {
			slog.Warn("tunnel migrate: toggle default route failed", "old_id", target.ID, "new_id", newTun.ID, "err", err)
			fmt.Fprintf(&b, "\n⚠️ Не удалось включить defaultRoute на %s (старый туннель %s НЕ удалён): %v", newTun.ID, target.ID, err)
			return "partial", b.String()
		}
	}
	if wasActiveDefault {
		downloadTarget := newTun.ID
		if err := client.UpdateDownloadRoute(ctx, activeRouteKind, newTun.ID); err != nil {
			if strings.Contains(err.Error(), "INVALID_DOWNLOAD_ROUTE") && strings.TrimSpace(imported.InterfaceName) != "" {
				if fbErr := client.UpdateDownloadRoute(ctx, "iface", imported.InterfaceName); fbErr != nil {
					slog.Warn("tunnel migrate: update download route iface fallback failed", "old_id", target.ID, "new_id", newTun.ID, "iface", imported.InterfaceName, "err", fbErr)
					fmt.Fprintf(&b, "\n⚠️ Не удалось переключить главный выход (download.routeTag) на %s/%s (старый туннель %s НЕ удалён): %v", newTun.ID, imported.InterfaceName, target.ID, fbErr)
					return "partial", b.String()
				}
				downloadTarget = imported.InterfaceName + " (iface)"
			} else {
				slog.Warn("tunnel migrate: update download route failed", "old_id", target.ID, "new_id", newTun.ID, "err", err)
				fmt.Fprintf(&b, "\n⚠️ Не удалось переключить главный выход (download.routeTag) на %s (старый туннель %s НЕ удалён): %v", newTun.ID, target.ID, err)
				return "partial", b.String()
			}
		}
		fmt.Fprintf(&b, "\n🔁 Главный выход переключён на %s.", downloadTarget)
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
		if strings.Contains(err.Error(), "tunnel_referenced") && strings.Contains(err.Error(), "15-awg.json") {
			if removedTags, retryErr := cleanupOrphanSingboxOutboundsAndRetryDelete(ctx, client, *target); retryErr == nil {
				if len(removedTags) > 0 {
					fmt.Fprintf(&b, "\n🗑 Удалена сиротская ссылка в 15-awg.json (%s) и старый туннель %s удалён.", strings.Join(removedTags, ", "), target.ID)
				} else {
					fmt.Fprintf(&b, "\n🗑 Старый туннель %s (%s) удалён.", target.ID, oldBackend)
				}
				return "ok", b.String()
			} else if retryErr != err {
				err = retryErr
			}
		}
		slog.Warn("tunnel migrate: delete old failed", "old_id", target.ID, "new_id", newTun.ID, "err", err)
		if strings.Contains(err.Error(), "tunnel_referenced") {
			fmt.Fprintf(&b, "\n⚠️ Новый туннель работает, но старый %s держит внешняя ссылка в awg-manager (например, 15-awg.json) — уберите ссылку и удалите %s вручную: %v", target.ID, target.ID, err)
		} else {
			fmt.Fprintf(&b, "\n⚠️ Новый туннель работает, но удалить старый %s не удалось: %v", target.ID, err)
		}
		return "partial", b.String()
	}
	fmt.Fprintf(&b, "\n🗑 Старый туннель %s (%s) удалён.", target.ID, oldBackend)
	return "ok", b.String()
}

func matchingSingboxAWGOutboundTags(tags []awgmgr.AWGOutboundTag, tunnelID, iface string) []string {
	wantTag := "awg-" + strings.TrimSpace(tunnelID)
	wantIface := strings.TrimSpace(iface)
	var out []string
	seen := map[string]bool{}
	for _, t := range tags {
		tag := strings.TrimSpace(t.Tag)
		if tag == "" || seen[strings.ToLower(tag)] {
			continue
		}
		if strings.EqualFold(tag, wantTag) || (wantIface != "" && strings.EqualFold(strings.TrimSpace(t.Iface), wantIface)) {
			seen[strings.ToLower(tag)] = true
			out = append(out, tag)
		}
	}
	return out
}

func cleanupOrphanSingboxOutboundsAndRetryDelete(ctx context.Context, client *awgmgr.Client, target awgmgr.Tunnel) ([]string, error) {
	sb, sbErr := client.EffectiveSingboxRouter(ctx)
	if sbErr != nil || (sb != nil && sb.Active) {
		return nil, fmt.Errorf("tunnel_referenced (sing-box router active or unreadable)")
	}
	tags, err := client.SingboxAWGOutboundTags(ctx)
	if err != nil {
		return nil, err
	}
	matched := matchingSingboxAWGOutboundTags(tags, target.ID, target.InterfaceName)
	if len(matched) == 0 {
		return nil, fmt.Errorf("tunnel_referenced (15-awg.json: matching outbound tag not found)")
	}
	var removed []string
	for _, tag := range matched {
		if err := client.DeleteSingboxAWGOutbound(ctx, tag); err != nil {
			return removed, fmt.Errorf("delete 15-awg.json outbound %q: %w", tag, err)
		}
		removed = append(removed, tag)
	}
	if err := client.DeleteTunnel(ctx, target.ID); err != nil {
		return removed, err
	}
	return removed, nil
}
