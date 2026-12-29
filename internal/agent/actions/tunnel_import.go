package actions

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

var validNameRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,31}$`)

const defaultImportBackend = "nativewg"

// ErrImportPartial: VPN-туннель заведён, но в политику HydraRoute не встал.
// Раннер отвечает partial: туннель есть, маршрутизация -- нет.
var ErrImportPartial = errors.New("tunnel import: not in HydraRoute policy")

// importCommandStatus -- статус команды tunnel_import по итогу ImportTunnel.
func importCommandStatus(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, ErrImportPartial):
		return "partial"
	default:
		return "err"
	}
}

var importVerifyDelays = []time.Duration{
	1 * time.Second,
	3 * time.Second,
	6 * time.Second,
}

func isValidTunnelName(s string) bool { return validNameRe.MatchString(s) }

func sanitizeTunnelName(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

// ParseWGConf parses a WireGuard / AmneziaWG .conf into a CreateTunnelRequest.
// Name and DefaultRoute must be set by the caller after parsing.
func ParseWGConf(data string) (awgmgr.CreateTunnelRequest, error) {
	var req awgmgr.CreateTunnelRequest
	req.Type = "amnezia_wg"
	req.Enabled = true

	section := ""
	scanner := bufio.NewScanner(strings.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(line[1 : len(line)-1])
			continue
		}
		kv := strings.SplitN(line, "=", 2)
		if len(kv) != 2 {
			continue
		}
		key := strings.TrimSpace(kv[0])
		val := strings.TrimSpace(kv[1])
		switch section {
		case "interface":
			if err := parseInterfaceField(&req.Interface, key, val); err != nil {
				return req, fmt.Errorf("parse [Interface] %s: %w", key, err)
			}
		case "peer":
			if err := parsePeerField(&req.Peer, key, val); err != nil {
				return req, fmt.Errorf("parse [Peer] %s: %w", key, err)
			}
		}
	}
	if req.Interface.PrivateKey == "" {
		return req, fmt.Errorf("missing PrivateKey in [Interface]")
	}
	if req.Peer.PublicKey == "" {
		return req, fmt.Errorf("missing PublicKey in [Peer]")
	}
	if req.Peer.Endpoint == "" {
		return req, fmt.Errorf("missing Endpoint in [Peer]")
	}
	return req, nil
}

func parseInterfaceField(iface *awgmgr.InterfaceConfig, key, val string) error {
	parseInt := func(dst *int) error {
		n, err := strconv.Atoi(val)
		if err != nil {
			return err
		}
		*dst = n
		return nil
	}
	switch key {
	case "PrivateKey":
		iface.PrivateKey = val
	case "Jc":
		return parseInt(&iface.Jc)
	case "Jmin":
		return parseInt(&iface.Jmin)
	case "Jmax":
		return parseInt(&iface.Jmax)
	case "S1":
		return parseInt(&iface.S1)
	case "S2":
		return parseInt(&iface.S2)
	case "S3":
		return parseInt(&iface.S3)
	case "S4":
		return parseInt(&iface.S4)
	// H1-H4 are passed as-is (single value "1234567890" or range "lo-hi").
	case "H1":
		iface.H1 = val
	case "H2":
		iface.H2 = val
	case "H3":
		iface.H3 = val
	case "H4":
		iface.H4 = val
	}
	return nil
}

func parseWGConfAddress(data string) string {
	section := ""
	scanner := bufio.NewScanner(strings.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(line[1 : len(line)-1])
			continue
		}
		if section != "interface" {
			continue
		}
		kv := strings.SplitN(line, "=", 2)
		if len(kv) != 2 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(kv[0]), "Address") {
			return normalizeWGAddress(strings.TrimSpace(kv[1]))
		}
	}
	return ""
}

func normalizeWGAddress(s string) string {
	if i := strings.IndexByte(s, ','); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

func parsePeerField(peer *awgmgr.PeerConfig, key, val string) error {
	switch key {
	case "PublicKey":
		peer.PublicKey = val
	case "PresharedKey":
		peer.PresharedKey = val
	case "Endpoint":
		peer.Endpoint = val
	case "AllowedIPs":
		for _, p := range strings.Split(val, ",") {
			if p = strings.TrimSpace(p); p != "" {
				peer.AllowedIPs = append(peer.AllowedIPs, p)
			}
		}
	}
	return nil
}

// preferredBackend returns the backend for newly imported provider configs.
// Amnezia/HideMy configs default to NativeWG unless AWG 3.x parameters require
// kernel; on KeeneticOS 5.x routers without amneziawg.ko (e.g. 4.9-ndm-6),
// fall back to nativewg because nativewg runs AWG 3.1 natively there.
func preferredBackend(ctx context.Context, client *awgmgr.Client, requested string, conf []byte) string {
	backend := normalizeImportBackend(requested)
	if backend == "" {
		backend = wire.SelectAWGImportBackend(conf, "")
	}
	if backend == "kernel" && client != nil {
		if sys, err := client.SystemInfo(ctx); err == nil && sys != nil {
			if strings.EqualFold(strings.TrimSpace(sys.ActiveBackend), defaultImportBackend) ||
				(sys.IsOS5 && !sys.KernelModuleLoaded && !sys.KernelModuleExists) {
				return defaultImportBackend
			}
		}
	}
	return backend
}

func normalizeImportBackend(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return ""
	case "nativewg", "native_wg", "native-wg":
		return defaultImportBackend
	default:
		return strings.TrimSpace(s)
	}
}

// tunnelByConfAddress -- запасной поиск заменяемого туннеля по адресу из
// конфига (провайдер перевыпустил конфиг под другим именем). AGENT-09:
// адрес вроде 10.8.0.2 выдают многие провайдеры, поэтому совпадение
// засчитывается, только если оно единственное и сервер тот же (или сервер
// туннеля неизвестен). Иначе nil -- будет создан новый туннель, чужой не
// тронут.
func tunnelByConfAddress(tunnels []awgmgr.Tunnel, confAddress, confEndpoint string) *awgmgr.Tunnel {
	if confAddress == "" {
		return nil
	}
	var match *awgmgr.Tunnel
	for i := range tunnels {
		if normalizeWGAddress(tunnels[i].Address) != confAddress {
			continue
		}
		if match != nil {
			return nil // неоднозначно
		}
		match = &tunnels[i]
	}
	if match == nil {
		return nil
	}
	have, want := endpointHost(match.Endpoint), endpointHost(confEndpoint)
	if have != "" && want != "" && !strings.EqualFold(have, want) {
		return nil
	}
	t := *match
	return &t
}

func endpointHost(ep string) string {
	ep = strings.TrimSpace(ep)
	if ep == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(ep); err == nil {
		return strings.Trim(host, "[]")
	}
	return strings.Trim(ep, "[]")
}

func shouldRecreateTunnelForBackend(t awgmgr.Tunnel, requestedBackend string) bool {
	wantBackend := normalizeImportBackend(requestedBackend)
	if wantBackend != defaultImportBackend && wantBackend != "kernel" {
		return false
	}
	oldBackend := normalizeImportBackend(tunnelBackend(t))
	if oldBackend != defaultImportBackend && oldBackend != "kernel" {
		return false
	}
	return oldBackend != wantBackend
}

func tunnelBackend(t awgmgr.Tunnel) string {
	if strings.TrimSpace(t.Backend) != "" {
		return t.Backend
	}
	return t.BackendType
}

// ImportTunnel is the agent-side handler for the tunnel_import wire.Command.
// confB64 is base64-encoded .conf content.
// replace=true  → find existing tunnel by name and use ReplaceConf API (atomic).
// replace=false → ImportConf (creates new tunnel, enabled=false).
// targetID != "" → конфиг заменяется ровно в туннеле с этим id (имя и бэкенд
// берутся у самого туннеля); не найден -- ошибка, ничего не создаётся и не
// удаляется. Этим пользуется автопочинка: поиск по имени ей не годится.
// Restarts HydraRoute daemon if installed.
func ImportTunnel(ctx context.Context, client *awgmgr.Client, exec ExecFunc, sleep func(context.Context, time.Duration) error, confB64, name string, replace bool, requestedBackend, targetID string) (string, error) {
	slog.Info("tunnel import", "name", name, "replace", replace, "target_id", targetID)
	confData, err := base64.StdEncoding.DecodeString(confB64)
	if err != nil {
		slog.Warn("tunnel import failed", "name", name, "stage", "decode", "err", err)
		return "", fmt.Errorf("decode conf: %w", err)
	}
	rawConf := string(confData)

	// Validate required fields before hitting awg-manager.
	parsedConf, err := ParseWGConf(rawConf)
	if err != nil {
		slog.Warn("tunnel import failed", "name", name, "stage", "parse", "err", err)
		return "", fmt.Errorf("parse conf: %w", err)
	}

	// Determine preferred backend from existing tunnels so the new tunnel
	// uses the same backend (e.g. nativewg) rather than the system default.
	// Замене по target_id бэкенд не нужен: он берётся у самого туннеля.
	backend := ""
	if targetID == "" {
		backend = preferredBackend(ctx, client, requestedBackend, confData)
	}

	var result strings.Builder
	var newID string
	verb := "создан" // для фразы владельцу: что стало с туннелем
	if targetID != "" {
		all, err := client.TunnelsAll(ctx)
		if err != nil {
			slog.Warn("tunnel import failed", "target_id", targetID, "stage", "list", "err", err)
			return "", fmt.Errorf("list tunnels: %w", err)
		}
		var target *awgmgr.Tunnel
		for _, t := range all.Tunnels {
			if t.ID == targetID {
				t := t
				target = &t
				break
			}
		}
		if target == nil {
			slog.Warn("tunnel import failed", "target_id", targetID, "stage", "target")
			return "", fmt.Errorf("tunnel_import: target tunnel %s not found", targetID)
		}
		// Имя и бэкенд -- у самого туннеля: пересоздания под другой бэкенд нет.
		newTun, err := client.ReplaceConf(ctx, target.ID, rawConf, target.Name, tunnelBackend(*target))
		if err != nil {
			slog.Warn("tunnel import failed", "target_id", targetID, "stage", "replace", "err", err)
			return "", fmt.Errorf("replace tunnel: %w", err)
		}
		// Замена обязана остаться в том же туннеле: на его id держатся наборы
		// правил и настройка автопочинки. Другой id -- это уже не «на месте».
		// Пустой id -- awg-manager его не назвал; замена шла по id в адресе.
		switch newTun.ID {
		case "", target.ID:
			newID = target.ID
		default:
			slog.Warn("tunnel import failed", "target_id", targetID, "stage", "replace-id", "got_id", newTun.ID)
			return "", fmt.Errorf("tunnel_import: replace of %s returned another tunnel id %s", target.ID, newTun.ID)
		}
		fmt.Fprintf(&result, "✅ Туннель %q заменён (id=%s)", target.Name, newID)
		verb = "заменён"
	} else if replace {
		all, err := client.TunnelsAll(ctx)
		if err != nil {
			slog.Warn("tunnel import failed", "name", name, "stage", "list", "err", err)
			return "", fmt.Errorf("list tunnels: %w", err)
		}
		var oldTunnel *awgmgr.Tunnel
		for _, t := range all.Tunnels {
			if t.Name == name {
				t := t
				oldTunnel = &t
				break
			}
		}
		if oldTunnel == nil {
			oldTunnel = tunnelByConfAddress(all.Tunnels, parseWGConfAddress(rawConf), parsedConf.Peer.Endpoint)
		}
		if oldTunnel != nil && shouldRecreateTunnelForBackend(*oldTunnel, backend) {
			// AGENT-09: сначала новый, потом удаление старого. Прежде старый
			// удалялся первым, и провал импорта оставлял роутер без туннеля.
			newTun, err := client.ImportConf(ctx, rawConf, name, backend)
			if err != nil {
				slog.Warn("tunnel import failed", "name", name, "stage", "recreate-nativewg", "old_id", oldTunnel.ID, "old_backend", tunnelBackend(*oldTunnel), "err", err)
				return "", fmt.Errorf("recreate tunnel as nativeWG (old tunnel %s kept): %w", oldTunnel.ID, err)
			}
			newID = newTun.ID
			verb = "пересоздан"
			fmt.Fprintf(&result, "✅ Туннель %q пересоздан в nativeWG (id=%s)", name, newTun.ID)
			if err := client.DeleteTunnel(ctx, oldTunnel.ID); err != nil {
				slog.Warn("tunnel import: old tunnel not deleted", "name", name, "old_id", oldTunnel.ID, "old_backend", tunnelBackend(*oldTunnel), "err", err)
				fmt.Fprintf(&result, "\n⚠️ Старый туннель (id=%s) удалить не удалось: %v", oldTunnel.ID, err)
			}
		} else if oldTunnel != nil {
			newTun, err := client.ReplaceConf(ctx, oldTunnel.ID, rawConf, name, backend)
			if err != nil {
				slog.Warn("tunnel import failed", "name", name, "stage", "replace", "old_id", oldTunnel.ID, "err", err)
				return "", fmt.Errorf("replace tunnel: %w", err)
			}
			newID = newTun.ID
			verb = "заменён"
			fmt.Fprintf(&result, "✅ Туннель %q заменён (id=%s)", name, newTun.ID)
		} else {
			newTun, err := client.ImportConf(ctx, rawConf, name, backend)
			if err != nil {
				slog.Warn("tunnel import failed", "name", name, "stage", "create", "err", err)
				return "", fmt.Errorf("create tunnel: %w", err)
			}
			newID = newTun.ID
			fmt.Fprintf(&result, "✅ Туннель %q создан (id=%s)", name, newTun.ID)
		}
	} else {
		newTun, err := client.ImportConf(ctx, rawConf, name, backend)
		if err != nil {
			slog.Warn("tunnel import failed", "name", name, "stage", "create", "err", err)
			return "", fmt.Errorf("create tunnel: %w", err)
		}
		newID = newTun.ID
		fmt.Fprintf(&result, "✅ Туннель %q создан (id=%s)", name, newTun.ID)
	}

	if err := client.StartTunnel(ctx, newID); err != nil {
		slog.Warn("tunnel import: start failed", "name", name, "id", newID, "err", err)
		fmt.Fprintf(&result, "\n⚠️ Запустить туннель не удалось: %v", err)
	}

	if warnings := awg3EtalonWarnings(rawConf); len(warnings) > 0 {
		for _, w := range warnings {
			fmt.Fprintf(&result, "\n⚠️ AWG 3.1: %s", w)
		}
	}

	if line := verifyImportedTunnel(ctx, client, sleep, newID); line != "" {
		fmt.Fprintf(&result, "\n%s", line)
	}

	// Свежий туннель, не вставший в политику HydraRoute, -- не «всё встало»
	// (жалоба оператора 15.10, puzirek): каждый пропуск ниже раньше был молчаливым
	// и заканчивался ok. Первой строкой ответа идёт фраза владельцу.
	var notInPolicy string
	hs, hsErr := client.HydraRouteStatus(ctx)
	// Нет адреса статуса -- сборка без HydraRoute: политики нет, и это не
	// partial. Не прочитался существующий адрес -- статус неизвестен.
	if hsErr != nil && targetID == "" && !awgmgr.IsEndpointMissing(hsErr) {
		slog.Warn("tunnel import: hydraroute status unknown", "name", name, "id", newID, "err", hsErr)
		notInPolicy = fmt.Sprintf("⚠️ VPN-туннель «%s» %s, но проверить HydraRoute не вышло — убедитесь, что туннель есть в политике HydraRoute.", name, verb)
	}
	if hsErr == nil && hs.Installed {
		if hs.LocalOnly && targetID == "" {
			fmt.Fprintf(&result, "\nHydraRoute Neo: привязки правил настраиваются в HRWeb.")
		}
		// Замена по target_id наборов правил не трогает: членство в них -- по
		// id туннеля, а он тот же. Дописать туннель во все политики HydraRoute
		// Neo значило бы вернуть его туда, откуда человек его убрал. Перезапуск
		// ниже подхватит новый конфиг. On awg-manager 2.21+ (hs.LocalOnly), NDMS
		// /api/access-policies/permit still works and S99hrneo still runs locally.
		if targetID == "" {
			imported, ferr := waitImportedStarted(ctx, client, sleep, newID)
			switch {
			case ferr != nil:
				slog.Warn("tunnel import: tunnel not re-read for hydraroute policy", "name", name, "id", newID, "err", ferr)
				notInPolicy = fmt.Sprintf("⚠️ VPN-туннель «%s» %s, но перечитать его не вышло — проверьте, что он есть в политике HydraRoute.", name, verb)
			case !tunnelLooksStarted(*imported):
				// Замена по имени оставляет туннель в политике, где он уже был:
				// «не добавлен» тогда неправда.
				if !tunnelInHydraRoutePolicy(ctx, client, *imported) {
					notInPolicy = fmt.Sprintf("⚠️ VPN-туннель «%s» %s, но за %d секунд не поднялся, поэтому в политику HydraRoute он не добавлен. Когда он заработает, добавьте его в политику HydraRoute вручную.", name, verb, int(importStartBudget().Seconds()))
				}
			default:
				if changed, perr := addTunnelToHydraRoutePolicies(ctx, client, *imported); perr != nil {
					slog.Warn("tunnel import: hydraroute policy update failed", "name", name, "id", newID, "err", perr)
					fmt.Fprintf(&result, "\n⚠️ HydraRoute policy update failed: %v", perr)
					notInPolicy = fmt.Sprintf("⚠️ VPN-туннель «%s» %s, но добавить его в политику HydraRoute не вышло — добавьте его туда вручную.", name, verb)
				} else if changed > 0 {
					fmt.Fprintf(&result, "\n🔁 HydraRoute policy updated: iface=%s targets=%d", imported.InterfaceName, changed)
				}
			}
		}
		out, execErr := exec(ctx, "/opt/etc/init.d/S99hrneo", "restart")
		if execErr != nil {
			slog.Warn("tunnel import: hydraroute restart failed", "name", name, "err", execErr)
			fmt.Fprintf(&result, "\n⚠️ HydraRoute restart failed: %v\n%s", execErr, string(out))
		} else {
			fmt.Fprintf(&result, "\n🔁 HydraRoute перезапущен")
		}
	}

	if notInPolicy != "" {
		slog.Warn("tunnel import partial", "name", name, "id", newID, "reason", notInPolicy)
		return notInPolicy + "\n" + result.String(), ErrImportPartial
	}
	slog.Info("tunnel import ok", "name", name, "id", newID, "replace", replace)
	return result.String(), nil
}

// importPolicyWaitDelays -- дополнительное ожидание подъёма перед политикой
// HydraRoute. Короткая проверка запуска (importVerifyDelays, 10 с) не
// дожидается nativeWG: на puzirek 15.10 интерфейс поднялся за 26 с. Мини-апп
// ждёт ответ 90 с, бюджет действия -- 300 с.
var importPolicyWaitDelays = []time.Duration{5 * time.Second, 5 * time.Second, 10 * time.Second, 10 * time.Second}

func importStartBudget() time.Duration {
	var total time.Duration
	for _, d := range append(append([]time.Duration{}, importVerifyDelays...), importPolicyWaitDelays...) {
		total += d
	}
	return total
}

// waitImportedStarted перечитывает туннель, пока он не поднимется или не
// кончится importPolicyWaitDelays. Последнее прочитанное состояние -- итог.
func waitImportedStarted(ctx context.Context, client *awgmgr.Client, sleep func(context.Context, time.Duration) error, tunnelID string) (*awgmgr.Tunnel, error) {
	tu, err := findTunnelByID(ctx, client, tunnelID)
	for _, d := range importPolicyWaitDelays {
		if err == nil && tunnelLooksStarted(*tu) {
			return tu, nil
		}
		if serr := sleepForImportVerify(ctx, sleep, d); serr != nil {
			break
		}
		if next, nerr := findTunnelByID(ctx, client, tunnelID); nerr == nil {
			tu, err = next, nil
		} else if tu == nil {
			err = nerr
		}
	}
	return tu, err
}

func verifyImportedTunnel(ctx context.Context, client *awgmgr.Client, sleep func(context.Context, time.Duration) error, tunnelID string) string {
	if tunnelID == "" {
		return "⚠️ Проверка запуска: awg-manager не вернул id туннеля"
	}
	var last *awgmgr.Tunnel
	var lastErr error
	for i, delay := range importVerifyDelays {
		if err := sleepForImportVerify(ctx, sleep, delay); err != nil {
			return fmt.Sprintf("⚠️ Проверка запуска прервана: %v", err)
		}
		tu, err := findTunnelByID(ctx, client, tunnelID)
		if err != nil {
			lastErr = err
			continue
		}
		last = tu
		if tunnelLooksStarted(*tu) {
			return fmt.Sprintf("✅ Проверка запуска: status=running, handshake=%s, iface=%s", handshakeLabel(*tu), tu.InterfaceName)
		}
		if i == 1 && tu.Enabled && tu.Status != "running" {
			_ = client.StartTunnel(ctx, tunnelID)
		}
	}
	if last != nil {
		return fmt.Sprintf("⚠️ Проверка запуска: туннель импортирован, но пока не ожил (%s)", tunnelStartSummary(*last))
	}
	if lastErr != nil {
		return fmt.Sprintf("⚠️ Проверка запуска: не удалось перечитать туннель после импорта: %v", lastErr)
	}
	return "⚠️ Проверка запуска: туннель не найден после импорта"
}

func sleepForImportVerify(ctx context.Context, sleep func(context.Context, time.Duration) error, d time.Duration) error {
	if sleep != nil {
		return sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func findTunnelByID(ctx context.Context, client *awgmgr.Client, tunnelID string) (*awgmgr.Tunnel, error) {
	all, err := client.TunnelsAll(ctx)
	if err != nil {
		return nil, err
	}
	for _, tu := range all.Tunnels {
		if tu.ID == tunnelID {
			tu := tu
			return &tu, nil
		}
	}
	return nil, fmt.Errorf("tunnel %s not found", tunnelID)
}

func tunnelLooksStarted(tu awgmgr.Tunnel) bool {
	return tu.Enabled && tu.Status == "running"
}

func handshakeLabel(tu awgmgr.Tunnel) string {
	if t := tu.LastHandshake.Time(); t != nil {
		return t.UTC().Format(time.RFC3339)
	}
	return "none"
}

func tunnelStartSummary(tu awgmgr.Tunnel) string {
	parts := []string{
		"id=" + tu.ID,
		"status=" + strings.TrimSpace(tu.Status),
		fmt.Sprintf("enabled=%t", tu.Enabled),
		"handshake=" + handshakeLabel(tu),
	}
	if tu.InterfaceName != "" {
		parts = append(parts, "iface="+tu.InterfaceName)
	}
	if tu.Backend != "" {
		parts = append(parts, "backend="+tu.Backend)
	}
	if tu.HasAddressConflict {
		parts = append(parts, "address_conflict=true")
	}
	if tu.RxBytes > 0 || tu.TxBytes > 0 {
		parts = append(parts, fmt.Sprintf("rx=%d tx=%d", tu.RxBytes, tu.TxBytes))
	}
	return strings.Join(parts, ", ")
}

// awg3EtalonWarnings returns non-blocking sanity warnings for AWG 3.1 configs
// (e.g. RandomTrailers without ContentPaddingAddition, S4 > 32, or S < 12 with HPK).
func awg3EtalonWarnings(rawConf string) []string {
	fields := map[string]string{}
	section := ""
	scanner := bufio.NewScanner(strings.NewReader(rawConf))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		if section != "interface" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		fields[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	var out []string
	rt := strings.ToLower(fields["randomtrailers"])
	rtOn := rt == "on" || rt == "1" || rt == "true" || rt == "yes"
	cpa := strings.TrimSpace(fields["contentpaddingaddition"])
	if rtOn && (cpa == "" || cpa == "0" || cpa == "0-0") {
		out = append(out, "RandomTrailers включён без ContentPaddingAddition — это вызывает деградацию скорости в десятки раз")
	}
	if fields["headerprotectionkey"] != "" {
		for _, k := range []string{"s1", "s2", "s3", "s4"} {
			if raw := fields[k]; raw != "" {
				if n, err := strconv.Atoi(raw); err == nil && n < 12 {
					out = append(out, fmt.Sprintf("%s=%d < 12 при заданном HeaderProtectionKey", strings.ToUpper(k), n))
				}
			}
		}
	}
	if raw := fields["s4"]; raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 32 {
			out = append(out, fmt.Sprintf("S4=%d > 32 (предел amneziawg-tools)", n))
		}
	}
	return out
}
