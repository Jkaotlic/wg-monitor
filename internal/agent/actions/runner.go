// Package actions executes wire.Commands fetched by cmdloop.
//
// Execution maps:
//   - restart_tunnel  → awgmgr.RestartAll
//   - diag_now        → awgmgr GET /api/diagnostics/stream?restart=false
//     (fresh run, no VPN tunnel restarted) then GET /api/diagnostics/result
//     (raw body); older panels without the stream endpoint fall back to
//     whatever /api/diagnostics/result already has on record
//   - pingcheck_now   → awgmgr.PingCheckNow
//   - force_recheck   → caller-provided callback (reporter.ForceReport):
//     внеплановый отчёт без Resumed; ok только если отчёт дошёл до сервера
//   - opkg_upgrade    → OpkgRunner.SmartUpgrade (opkg update + space check +
//     live upgrade; partial-update failures continue and surface failed feeds)
//   - opkg_feed_disable → OpkgRunner.DisableFeed (comment matching feed in
//     opkg config + auto-retry SmartUpgrade)
//   - opkg_cron_*     → install/status/log/remove managed scheduled opkg script
//   - entware_clean_* → install/status/run/log/remove managed Entware cleanup
//     (run without an installed script writes it, no cron, and runs it)
//   - porthop_*       → status/install/remove/logs сторожа смены порта при
//     блокировке (routerscripts/awg-porthop.sh под своим init; ручная копия
//     оператора заменяется только с replace_legacy)
//   - space_report    → df /opt + крупнейшие каталоги (du), только чтение
//   - pingcheck_status → awgmgr.PingCheckStatus → JSON passthrough
//   - pingcheck_toggle → awg-mgr POST /api/tunnels/pingcheck (primary)
//     with ndmc CLI fallback (interface <ndms_name> ping-check)
//   - tunnel_enable/disable → ndmc -c "interface <ndms_name> up|down"
//   - tunnel_restart → /api/control/restart?id= (ndmc down/up only on builds
//     without the endpoint)
//   - route_policy_promote → permit с order 0 для интерфейса, уже стоящего в
//     цепочке политики (отдельного эндпоинта переупорядочивания у роутера нет)
//   - tunnel_delete → awg-manager POST /api/tunnels/delete?id=<tunnel_id>
//   - service_restart  → init.d for hrneo/awg-mgr; ndmc system reboot for router
//     (router gated on AllowRouterReboot config flag)
//   - firmware_status  → ndmc components list parsed into wire.FirmwareStatus
//   - firmware_install → ndmc components commit (gated on AllowFirmwareInstall)
//   - version_audit    → composite of awgmgr SystemInfo + opkg + components list
//   - awgm_update      → awg-manager self-update API, poll /api/system/info
//     until the version changes (5 min)
//   - hrneo_update     → opkg update/upgrade hrneo under the opkg lock, restart,
//     postcondition: version changed and hrneo is running
//   - router_doctor    → read-only router health snapshot for Telegram
//   - dns_reset        → wipe dns-proxy DoT/DoH upstreams, apply reference DoT
//     set, then `system configuration save` (ndmc, local exec)
//
// Every action returns a wire.CommandResult with the original Command.ID
// preserved so the backend can correlate outcome with the TG callback.
package actions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
	"github.com/Jkaotlic/wg-monitor/internal/agent/dnswatchcfg"
	"github.com/Jkaotlic/wg-monitor/internal/agent/keenetic"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// OpkgExecutor is the surface a real Opkg implementation exposes to Runner.
// SmartUpgrade does the full live workflow (update + space-check + upgrade).
type OpkgExecutor interface {
	SmartUpgrade(ctx context.Context) (status, output string, payload wire.OpkgUpgradeResult)
	DisableFeed(ctx context.Context, url string) (status, output string, payload wire.OpkgUpgradeResult)
	HrneoUpdate(ctx context.Context) (status, output string)
}

// Runner is built once at agent startup and re-used per-command.
type Runner struct {
	// OnCommand -- наблюдатель команд (сторож зависаний, v0.59): зовётся
	// до и после действия, чтобы окно тишины считалось от конца долгой
	// команды. nil -- никто не слушает.
	OnCommand func(cmd wire.Command)
	// OnMutationDone fires after a mutating command completes with status ok or partial
	// so the agent can invalidate caches and wake the reporter for fresh telemetry.
	OnMutationDone func(action string)
	// MaintenanceChanged keeps the watchdog passive until the operation and
	// its fresh report have both finished.
	MaintenanceChanged func(bool)
	VerifyMaintenance  func(context.Context) wire.MaintenanceVerification
	AwgClient          *awgmgr.Client
	// ForceRecheck -- внеплановый отчёт для force_recheck («Проверить ещё
	// раз», reporter.ForceReport): без Resumed (AG-05), со свежим пингчеком.
	// Ошибка -- отчёт не дошёл до сервера, проверка на бэкенде не обновилась.
	ForceRecheck func(ctx context.Context) error
	// ReportNow -- внеплановый отчёт без Resumed (reporter.SendNow, AG-05):
	// после действий с туннелем, чтобы экран и тревоги увидели свежее
	// состояние. Resumed=true здесь соврал бы бэкенду, и у мобильного
	// роутера упавшие проверки туннелей выпали бы из тревог. nil -- не шлём.
	ReportNow func(ctx context.Context)
	Opkg      OpkgExecutor
	Exec      ExecFunc // for tunnel_enable/disable via ndmc
	// RCI -- локальный REST-интерфейс KeenOS для команд прошивки: `ndmc -c`
	// обрывает «продолжаемые» команды (components commit/list). nil --
	// команды прошивки идут старым путём через Exec.
	RCI                  RCIFunc
	Now                  func() time.Time
	Sleep                func(ctx context.Context, d time.Duration) error
	AllowRouterReboot    bool // gates `service_restart router`
	AllowFirmwareInstall bool // gates `firmware_install`
	// ExitProbeNow -- замер адреса выхода одного VPN-туннеля (v0.47,
	// exitprobe.Prober.ProbeNow). nil -- команда отвечает «не умеет».
	ExitProbeNow func(ctx context.Context, tunnelID string) (wire.ExitProbe, error)
	// ConfigPath is the path to the agent's config.yaml. Required for
	// update_backend_url to rewrite the URL in-place.
	ConfigPath string
	// DNSWatchdogStatePath is dns-watchdog-state.json. update_agent_config
	// reads it to refuse switching off a watchdog that holds the router.
	DNSWatchdogStatePath string
	// BackendURL is the trusted command-plane origin from the agent config.
	// self_update may use its same-origin /v1/releases/download mirror.
	BackendURL string
	// OwnResolverEndpoint -- адрес своего резолвера оператора
	// (cfg.DNSWatchdog.Endpoint). Сюда приходит сырой URL: знание о том, что
	// это URL, живёт в пакете actions, а не в сборке агента.
	//
	// Нужен сбросу DNS: снести свой резолвер значило бы увести сторожа в idle
	// ровно тем действием, которым человек чинит DNS. Пусто -- защищать нечего.
	OwnResolverEndpoint string
	// DNSChanged зовётся после настоящего сброса DNS (не предпросмотра), когда
	// настройки роутера могли измениться. Сборка агента отпускает здесь кеш
	// проверки раздельного DNS. nil -- звать некого.
	DNSChanged func()
	// FirmwareSiteGroups -- сколько собственных списков сайтов прошивки
	// (object-group fqdn) видно в running-config, который агент и так читает
	// для проверок DNS; значение от последнего такого чтения. Отрицательное значение или nil означает, что данных нет.
	FirmwareSiteGroups func() int
	// FirmwareSiteRules -- разобранные из running-config правила прошивки KeeneticOS 5.x (object-group fqdn + dns-proxy route).
	FirmwareSiteRules func() []keenetic.FirmwareSiteRule
	// Version is the agent's own currently-running version (main.Version at
	// process start — the same value reported as AgentVersion in
	// heartbeats). self_update's downgrade guard refuses an older target
	// unless the command's allow_downgrade arg is set. Empty skips that
	// guard (should not happen in practice: main.Version always has a
	// value).
	Version string
	// ActionTimeout, if set, overrides the per-action execution budget
	// (see actionTimeoutFor) that Execute binds ctx to via withActionTimeout.
	// Nil uses the production table (45s default; opkg_upgrade/tunnel_import
	// 300s; firmware_install 600s). Tests inject a tiny constant budget here
	// so a hung-subprocess test asserts within milliseconds instead of
	// blocking for the real 45s.
	ActionTimeout func(action string) time.Duration
	// Porthop -- сторож смены порта (porthop_*); nil -- с путями по
	// умолчанию и Exec раннера. Тесты подставляют пути во временном каталоге.
	Porthop *PorthopManager
	// DNSProbe -- проба сервера эталона перед сбросом DNS (v0.57; сборка
	// агента ставит dnswatch.ProbeLine). nil -- сброс без проб, как раньше.
	DNSProbe      DNSLineProbe
	DNSPostcheck  func(context.Context, string) error
	DNSConfigLock *sync.Mutex
	routeMu       sync.Mutex // serialises concurrent route_rebind calls
	// entwareClean -- для тестов: свои пути очистки. nil -- пути по умолчанию.
	entwareClean *EntwareCleanManager
}

// defaultActionTimeout bounds any dispatched action with no entry in
// actionTimeoutOverrides. It exists so one wedged subprocess (ndmc stuck
// during a firmware install or a CPU spike) can't block Execute forever:
// cmdloop.Run is single-goroutine, so an Execute call that never returns
// means every command after it silently dies while heartbeats keep flowing.
const defaultActionTimeout = 45 * time.Second

// forceRecheckNotDelivered -- ответ force_recheck, когда отчёт не дошёл:
// мини-апп показывает фразу агента владельцу как есть.
const forceRecheckNotDelivered = "Отчёт не дошёл до сервера — проверка не обновлена."

// actionTimeoutOverrides lists actions whose legitimate runtime exceeds
// defaultActionTimeout, so binding them to the 45s default would wrongly
// abort real work. Two families qualify:
//
//   - opkg update/install/SmartUpgrade pipelines, which fetch package lists
//     and install over the network and routinely take minutes on a slow
//     router: opkg_upgrade and opkg_feed_disable (re-runs SmartUpgrade),
//     plus opkg_cron_install and entware_clean_install (both call
//     ensureCronInstalled → `opkg install cron` [+ `opkg update` + retry]).
//   - multi-step network pipelines: tunnel_import; and self_update, which
//     streams an agent binary of up to 64MB behind a 60s-per-request HTTP
//     client across up to three sequential requests (checksums, sig, binary).
//     С v0.45 self_update ещё и ждёт занятый прокси релизов (до 5 минут) и
//     уходит на GitHub, поэтому 10 минут: бэкенд держит место в раздаче
//     чуть дольше (selfUpdateDispatchWindow, 12 минут).
//
// firmware_install additionally kicks off a router reboot. Sibling actions
// in the same families that only read state or touch local files
// (opkg_cron_status/logs/remove, entware_clean_status/logs/remove) are
// deliberately left at the 45s default — they do not run opkg or the network.
// diag_now additionally gets 75s: DiagFresh runs a full IncludeRestart=false
// diagnostic pass over SSE (a live run measured 34 checks) plus a possible
// /api/diagnostics/status poll fallback if the stream connection drops —
// comfortably inside 75s, well outside the 45s default.
var actionTimeoutOverrides = map[string]time.Duration{
	"opkg_upgrade":           300 * time.Second,
	"opkg_upgrade_selected":  300 * time.Second,
	"opkg_feed_disable":      300 * time.Second,
	"hrneo_update":           300 * time.Second,
	"opkg_cron_install":      300 * time.Second,
	"opkg_inventory_install": 300 * time.Second,
	"entware_clean_install":  300 * time.Second,
	// entware_clean_run: find+rm -rf в /opt/tmp и sync на медленной или
	// почти полной флешке (AG-01). 330 с -- раньше, чем мини-апп перестаёт
	// ждать (6 минут, miniapp/src/space.js spaceDeadlineMs).
	"entware_clean_run": 330 * time.Second,
	"tunnel_import":          300 * time.Second,
	"tunnel_migrate_backend": 180 * time.Second,
	"dns_engine_setup":       300 * time.Second,
	"self_update":            600 * time.Second,
	"firmware_install":  600 * time.Second,
	"diag_now":          75 * time.Second,
	// force_recheck: отчёт может ждать планового за замком отправки, потом
	// пинок пингчека, все проверки и POST -- на медленном роутере за 45 с
	// не укладывается, и команда врала бы «не дошёл» (ревью задачи 13 v0.62).
	"force_recheck": 75 * time.Second,
	// dns_reset: до восьми снятий и восьми постановок через ndmc, сохранение
	// и два чтения running-config -- на медленном роутере дольше 45 с
	// (AGENT-03), а обрыв посередине оставил бы DNS наполовину.
	"dns_reset": 120 * time.Second,
	// awgm_update: до 30с цикла "checking" + до 5 минут опроса после apply --
	// бюджет с запасом шире (fix round 1, п.3), чтобы actionTimeout не срубил
	// действие раньше, чем оно успеет сказать своё «не вернулся за 5 минут»
	// или «ещё проверяет обновления» дословным текстом.
	"awgm_update": 420 * time.Second,
	// porthop_install: остановка ручной копии (её init ждёт до 30 с) и
	// перезапуск своей (тоже до 30 с: смена порта посреди сигнала
	// доводится до конца). porthop_remove -- одна остановка.
	"porthop_install": 120 * time.Second,
	"porthop_remove":  60 * time.Second,
	// space_report: du по всему /opt на медленной флешке.
	"space_report": 60 * time.Second,
}

// actionTimeoutFor returns the production execution budget for action.
func actionTimeoutFor(action string) time.Duration {
	if d, ok := actionTimeoutOverrides[action]; ok {
		return d
	}
	return defaultActionTimeout
}

// actionTimeout resolves the budget for action, preferring r.ActionTimeout
// (test injection) over the production table.
func (r *Runner) actionTimeout(action string) time.Duration {
	if r.ActionTimeout != nil {
		return r.ActionTimeout(action)
	}
	return actionTimeoutFor(action)
}

// withActionTimeout binds ctx to action's execution budget. Applied once,
// centrally, in Execute so every action gets a deadline without each
// dispatch case needing to remember to add one — mirrors the existing
// per-site context.WithTimeout wraps in router_doctor.go / hrneo_doctor.go.
// Nesting is safe: an action that already wraps its own shorter timeout
// keeps working exactly as before, since whichever deadline is sooner wins.
func (r *Runner) withActionTimeout(ctx context.Context, action string) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, r.actionTimeout(action))
}

// DiagNow always runs a fresh awg-manager diagnostic pass and returns its
// report. DiagFresh drives that pass over SSE with IncludeRestart=false — no
// VPN tunnel is stopped or started anywhere in it — then DiagNow reads the
// finished report via DiagResult.
//
// On a build too old to serve the stream endpoint (ErrDiagStreamUnsupported,
// awg-manager < 2.12), DiagNow falls back to whatever DiagResult already has
// on record: the last report that build ever produced, or an honest
// NO_REPORT error if there never was one. It never falls back to
// POST /api/diagnostics/run — that call always sets IncludeRestart=true and
// must not be reachable from here.
//
// Any other DiagFresh error (the run itself failed, or ctx expired while
// DiagFresh waited for it) is returned as-is without touching DiagResult.
func (r *Runner) DiagNow(ctx context.Context) (string, error) {
	err := r.AwgClient.DiagFresh(ctx)
	if err != nil && !errors.Is(err, awgmgr.ErrDiagStreamUnsupported) {
		return "", err
	}
	return r.AwgClient.DiagResult(ctx)
}

func tunnelNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "http 404") ||
		strings.Contains(msg, "not_found") ||
		strings.Contains(msg, "not found")
}

func legacyAWGTunnelID(id string) bool {
	if !strings.HasPrefix(id, "awg") || len(id) == len("awg") {
		return false
	}
	for _, r := range strings.TrimPrefix(id, "awg") {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func legacyAWGDeleteFallbackAllowed(t *awgmgr.Tunnel) bool {
	if t == nil {
		return false
	}
	status := tunnelRuntimeState(t)
	iface := strings.ToLower(strings.TrimSpace(t.InterfaceName))
	backend := strings.ToLower(strings.TrimSpace(t.Backend))
	return legacyAWGTunnelID(t.ID) &&
		!t.Enabled &&
		(status == "disabled" || status == "stopped") &&
		strings.HasPrefix(iface, "opkgtun") &&
		backend != "nativewg"
}

func tunnelRuntimeState(t *awgmgr.Tunnel) string {
	if t == nil {
		return ""
	}
	if status := strings.ToLower(strings.TrimSpace(t.Status)); status != "" {
		return status
	}
	return strings.ToLower(strings.TrimSpace(t.State))
}

func forgetLegacyAWGTunnel(ctx context.Context, exec ExecFunc, tunnelID string) error {
	if exec == nil {
		return fmt.Errorf("exec not configured")
	}
	if !legacyAWGTunnelID(tunnelID) {
		return fmt.Errorf("unsafe legacy tunnel id %q", tunnelID)
	}
	paths := []string{
		"/opt/etc/awg-manager/tunnels/" + tunnelID + ".json",
		"/opt/etc/awg-manager/" + tunnelID + ".conf",
	}
	for _, path := range paths {
		if out, err := exec(ctx, "rm", "-f", path); err != nil {
			return fmt.Errorf("rm %s: %v\n%s", path, err, string(out))
		}
	}
	if out, err := exec(ctx, "/opt/etc/init.d/S99awg-manager", "restart"); err != nil {
		return fmt.Errorf("S99awg-manager restart: %v\n%s", err, string(out))
	}
	return nil
}

func (r *Runner) forceForgetLegacyAWGTunnel(ctx context.Context, tunnelID string) error {
	if err := forgetLegacyAWGTunnel(ctx, r.Exec, tunnelID); err != nil {
		return err
	}
	if err := r.sleep(ctx, 2*time.Second); err != nil {
		return fmt.Errorf("legacy cleanup wait %s: %v", tunnelID, err)
	}
	if _, err := getTunnel(ctx, r.AwgClient, tunnelID); err == nil {
		return fmt.Errorf("tunnel_delete: %s still exists after legacy cleanup", tunnelID)
	} else if !tunnelNotFoundError(err) {
		return fmt.Errorf("verify legacy cleanup %s: %v", tunnelID, err)
	}
	return nil
}

// reportNowTimeout -- срок внепланового отчёта после действия. Свой, а не
// остаток срока действия: почти истёкший ctx обрезал бы проверки, и отчёт
// без Resumed принёс бы бэкенду ложные провалы.
const reportNowTimeout = 30 * time.Second

// reportsAfter -- действия, после которых reportNow шлёт внеплановый отчёт
// синхронно, до ответа на команду: ответ приходит позже на срок отчёта.
var reportsAfter = map[string]bool{
	"tunnel_enable":          true,
	"tunnel_disable":         true,
	"tunnel_restart":         true,
	"tunnel_delete":          true,
	"tunnel_power":           true,
	"tunnel_migrate_backend": true,
	"tunnel_detach_refs":     true,
	"route_policy_edit":      true,
	"dns_engine_setup":       true,
}

// AnswerBudget -- самое долгое время от начала действия до ответа на
// команду: срок действия плюс, для действий с туннелем, срок внепланового
// отчёта (M-1). Бэкенд держит копию для лесенки починки
// (internal/backend/linkrepair agentBudget), тест там сверяет её с этой.
func AnswerBudget(action string) time.Duration {
	d := actionTimeoutFor(action)
	if reportsAfter[action] || verifiesMaintenance(action) {
		d += reportNowTimeout
	}
	return d
}

func verifiesMaintenance(action string) bool {
	switch action {
	case "opkg_upgrade", "opkg_upgrade_selected", "opkg_feed_disable", "awgm_update", "hrneo_update":
		return true
	default:
		return false
	}
}

func changesMaintenance(action string) bool {
	return verifiesMaintenance(action) || action == "self_update" || action == "firmware_install" || action == "service_restart"
}

// reportNow -- внеплановый отчёт после действия с туннелем (AG-05).
func (r *Runner) reportNow(ctx context.Context) {
	if r.ReportNow == nil {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reportNowTimeout)
	defer cancel()
	r.ReportNow(rctx)
}

func (r *Runner) now() time.Time {
	if r.Now == nil {
		return time.Now()
	}
	return r.Now()
}

func (r *Runner) sleep(ctx context.Context, d time.Duration) error {
	if r.Sleep != nil {
		return r.Sleep(ctx, d)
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

func (r *Runner) Execute(ctx context.Context, cmd wire.Command) wire.CommandResult {
	start := r.now()
	if r.MaintenanceChanged != nil && changesMaintenance(cmd.Action) {
		r.MaintenanceChanged(true)
		defer r.MaintenanceChanged(false)
	}
	if r.OnCommand != nil {
		r.OnCommand(cmd)
		defer r.OnCommand(cmd)
	}
	actionCtx, cancel := r.withActionTimeout(ctx, cmd.Action)
	defer cancel()
	status, output, payload := r.dispatchWithPayload(actionCtx, cmd)
	if status == "err" && actionCtx.Err() == context.DeadlineExceeded {
		// The action's own error (e.g. "signal: killed" from a subprocess
		// exec.CommandContext just terminated) is real but not the useful
		// signal here — surface the reserved wire.CommandResult "timeout"
		// status instead so the backend renders the dedicated "агент не
		// уложился в лимит" hint (internal/backend/alerts/error_hints.go)
		// rather than a generic error card.
		status = "timeout"
		output = fmt.Sprintf("%s exceeded its execution timeout: %s", cmd.Action, output)
	}
	res := wire.CommandResult{
		ID:         cmd.ID,
		Status:     status,
		Output:     output,
		DurationMs: r.now().Sub(start).Milliseconds(),
	}
	if payload != nil && !payload.IsZero() {
		if b, err := json.Marshal(payload); err == nil {
			res.Payload = b
		}
	}
	if r.OnMutationDone != nil && (status == "ok" || status == "partial") && isMutatingAction(cmd.Action) {
		r.OnMutationDone(cmd.Action)
	}
	if r.VerifyMaintenance != nil && verifiesMaintenance(cmd.Action) && (status == "ok" || status == "partial") {
		verifyCtx, stop := context.WithTimeout(ctx, reportNowTimeout)
		defer stop()
		result := r.VerifyMaintenance(verifyCtx)
		res.Verification = &result
		res.DurationMs = r.now().Sub(start).Milliseconds()
	}
	return res
}

func isMutatingAction(action string) bool {
	switch action {
	case "tunnel_power", "tunnel_restart", "tunnel_import", "tunnel_delete", "tunnel_migrate_backend", "tunnel_detach_refs",
		"route_rebind", "route_policy_promote", "route_policy_edit", "route_add", "route_delete", "route_migrate",
		"dns_reset", "dns_engine_setup", "service_restart", "entware_clean_run",
		"opkg_upgrade", "opkg_upgrade_selected", "hrneo_update", "opkg_feed_disable",
		"restart_tunnel":
		return true
	default:
		return false
	}
}

// commandPayload -- структурный ответ действия в CommandResult.Payload
// (wire.OpkgUpgradeResult у opkg, wire.DNSResetResult у dns_reset). nil или
// IsZero -- Payload не прикладывается.
type commandPayload interface{ IsZero() bool }

func (r *Runner) dispatchWithPayload(ctx context.Context, cmd wire.Command) (status, output string, payload commandPayload) {
	switch cmd.Action {
	case "restart_tunnel":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		if err := r.AwgClient.RestartAll(ctx); err != nil {
			return "err", err.Error(), payload
		}
		return "ok", "все туннели перезапущены", payload
	case "pingcheck_now":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		if err := r.AwgClient.PingCheckNow(ctx); err != nil {
			return "err", err.Error(), payload
		}
		return "ok", "pingcheck-now triggered", payload
	case "diag_now":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		body, err := r.DiagNow(ctx)
		if err != nil {
			return "err", err.Error(), payload
		}
		return "ok", body, payload
	case "force_recheck":
		if r.ForceRecheck == nil {
			return "err", "force_recheck callback not wired", payload
		}
		// Причину отказа репортёр уже записал в журнал агента.
		if err := r.ForceRecheck(ctx); err != nil {
			return "err", forceRecheckNotDelivered, payload
		}
		return "ok", "agent report kicked", payload
	case "awgm_update":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		out, err := AwgmUpdate(ctx, r.AwgClient, r.sleep, r.now)
		if err != nil {
			return "err", err.Error(), payload
		}
		return "ok", out, payload
	case "opkg_busybox_hold":
		holder, ok := r.Opkg.(interface {
			HoldBusybox(context.Context) (string, string)
		})
		if !ok {
			return "err", "busybox hold not configured", payload
		}
		s, o := holder.HoldBusybox(ctx)
		return s, o, payload
	case "opkg_busybox_unhold":
		unholder, ok := r.Opkg.(interface {
			UnholdBusybox(context.Context) (string, string)
		})
		if !ok {
			return "err", "busybox unhold not configured", payload
		}
		s, o := unholder.UnholdBusybox(ctx)
		return s, o, payload
	case "opkg_upgrade":
		if r.Opkg == nil {
			return "err", "opkg runner not configured", payload
		}
		s, o, p := r.Opkg.SmartUpgrade(ctx)
		return s, o, p
	case "opkg_upgrade_selected":
		updater, ok := r.Opkg.(interface {
			UpgradeSelected(context.Context, []string) (string, string, wire.OpkgUpgradeResult)
		})
		if !ok {
			return "err", "opkg runner not configured", payload
		}
		packages, valid := wire.OpkgPackageSelection(cmd.Args["packages"])
		if !valid {
			return "err", "Укажите имена пакетов Entware.", payload
		}
		s, o, p := updater.UpgradeSelected(ctx, packages)
		return s, o, p
	case "opkg_feed_disable":
		if r.Opkg == nil {
			return "err", "opkg runner not configured", payload
		}
		url, _ := cmd.Args["url"].(string)
		if url == "" {
			return "err", "opkg_feed_disable: url is required", payload
		}
		s, o, p := r.Opkg.DisableFeed(ctx, url)
		return s, o, p
	case "hrneo_update":
		if r.Opkg == nil {
			return "err", "opkg runner not configured", payload
		}
		s, o := r.Opkg.HrneoUpdate(ctx)
		return s, o, payload
	case "opkg_cron_status", "opkg_cron_install", "opkg_inventory_install", "opkg_cron_logs", "opkg_cron_remove":
		if r.Exec == nil {
			return "err", "exec not configured", payload
		}
		manager := &OpkgCronManager{Exec: r.Exec, Now: r.Now}
		lines := logLinesArg(cmd.Args)
		var (
			status wire.OpkgCronStatus
			err    error
		)
		switch cmd.Action {
		case "opkg_cron_status":
			status, err = manager.Status(ctx, lines)
		case "opkg_cron_install", "opkg_inventory_install":
			schedule, _ := cmd.Args["schedule"].(string)
			status, err = manager.Install(ctx, schedule)
		case "opkg_cron_logs":
			status, err = manager.Logs(ctx, lines)
		case "opkg_cron_remove":
			status, err = manager.Remove(ctx)
		}
		if err != nil {
			return "err", err.Error(), payload
		}
		b, err := json.Marshal(status)
		if err != nil {
			return "err", "encode opkg cron status: " + err.Error(), payload
		}
		return "ok", string(b), payload
	case "entware_clean_status", "entware_clean_install", "entware_clean_run", "entware_clean_logs", "entware_clean_remove":
		if r.Exec == nil {
			return "err", "exec not configured", payload
		}
		manager := r.entwareClean
		if manager == nil {
			manager = &EntwareCleanManager{Exec: r.Exec, Now: r.Now}
		}
		lines := logLinesArg(cmd.Args)
		var (
			status wire.EntwareCleanStatus
			err    error
		)
		switch cmd.Action {
		case "entware_clean_status":
			status, err = manager.Status(ctx, lines)
		case "entware_clean_install":
			schedule, _ := cmd.Args["schedule"].(string)
			status, err = manager.Install(ctx, schedule)
		case "entware_clean_run":
			status, err = manager.Run(ctx)
		case "entware_clean_logs":
			status, err = manager.Logs(ctx, lines)
		case "entware_clean_remove":
			status, err = manager.Remove(ctx)
		}
		if errors.Is(err, ErrEntwareCleanBusy) {
			return "locked", err.Error(), payload
		}
		if err != nil {
			return "err", err.Error(), payload
		}
		b, err := json.Marshal(status)
		if err != nil {
			return "err", "encode entware cleanup status: " + err.Error(), payload
		}
		return "ok", string(b), payload
	case "porthop_status", "porthop_install", "porthop_remove", "porthop_logs":
		if r.Exec == nil {
			return "err", "exec not configured", payload
		}
		manager := r.Porthop
		if manager == nil {
			manager = &PorthopManager{Exec: r.Exec, Now: r.Now}
		}
		var (
			status wire.PorthopStatus
			err    error
		)
		switch cmd.Action {
		case "porthop_status":
			status, err = manager.Status(ctx, 0)
		case "porthop_install":
			replace, _ := cmd.Args["replace_legacy"].(bool)
			status, err = manager.Install(ctx, stringSliceArg(cmd.Args["ifaces"]), replace)
		case "porthop_remove":
			status, err = manager.Remove(ctx)
		case "porthop_logs":
			status, err = manager.Logs(ctx, logLinesArg(cmd.Args))
		}
		if err != nil {
			return "err", err.Error(), payload
		}
		b, err := json.Marshal(status)
		if err != nil {
			return "err", "encode porthop status: " + err.Error(), payload
		}
		return "ok", string(b), payload
	case "space_report":
		if r.Exec == nil {
			return "err", "exec not configured", payload
		}
		rep, err := SpaceReport(ctx, r.Exec)
		if err != nil {
			return "err", err.Error(), payload
		}
		b, err := json.Marshal(rep)
		if err != nil {
			return "err", "encode space report: " + err.Error(), payload
		}
		return "ok", string(b), payload
	case "check_via_tunnel":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		s, o := CheckViaTunnel(ctx, r.AwgClient)
		return s, o, payload
	case "check_direct":
		s, o := CheckDirect(ctx)
		return s, o, payload
	case "pingcheck_status":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		body, err := PingCheckStatusJSON(ctx, r.AwgClient)
		if err != nil {
			return "err", err.Error(), payload
		}
		return "ok", body, payload
	case "pingcheck_toggle":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		if r.Exec == nil {
			return "err", "exec not configured", payload
		}
		tid, _ := cmd.Args["tunnel_id"].(string)
		ndms, _ := cmd.Args["ndms_name"].(string)
		enable, _ := cmd.Args["enable"].(bool)
		if tid == "" {
			return "err", "pingcheck_toggle: tunnel_id is required", payload
		}
		if ndms != "" && !safeNDMSName(ndms) {
			return "err", "pingcheck_toggle: ndms_name must match ^[A-Za-z0-9_-]{1,32}$", payload
		}
		if err := PingCheckToggle(ctx, r.AwgClient, r.Exec, tid, ndms, enable); err != nil {
			return "err", err.Error(), payload
		}
		return "ok", fmt.Sprintf("pingcheck %s for %s", boolEnableLabel(enable), tid), payload
	case "tunnel_enable", "tunnel_disable":
		if r.Exec == nil {
			return "err", "exec not configured", payload
		}
		ndms, _ := cmd.Args["ndms_name"].(string)
		if ndms == "" {
			return "err", "tunnel_enable/disable: ndms_name missing in args", payload
		}
		if !safeNDMSName(ndms) {
			return "err", "tunnel_enable/disable: ndms_name must match ^[A-Za-z0-9_-]{1,32}$", payload
		}
		state := "up"
		if cmd.Action == "tunnel_disable" {
			state = "down"
		}
		out, err := r.Exec(ctx, "ndmc", "-c", fmt.Sprintf("interface %s %s", ndms, state))
		if err != nil {
			return "err", fmt.Sprintf("ndmc interface %s %s: %v\n%s", ndms, state, err, string(out)), payload
		}
		r.reportNow(ctx)
		return "ok", fmt.Sprintf("interface %s -> %s\n%s", ndms, state, string(out)), payload
	case "tunnel_restart":
		tunnelID, _ := cmd.Args["tunnel_id"].(string)
		ndms, _ := cmd.Args["ndms_name"].(string)
		tunnelID = strings.TrimSpace(tunnelID)
		ndms = strings.TrimSpace(ndms)
		if tunnelID == "" && ndms == "" {
			return "err", "tunnel_restart: tunnel_id or ndms_name missing in args", payload
		}
		if tunnelID != "" && !safeTunnelID(tunnelID) {
			return "err", "tunnel_restart: tunnel_id must match ^[A-Za-z0-9_-]{1,64}$", payload
		}
		// awg-manager restarts any tunnel by id, whatever its backend. This is
		// the ONLY path that works for opkg tunnels: they carry no ndmsName, so
		// ndmc has no interface to address.
		if tunnelID != "" && r.AwgClient != nil {
			err := r.AwgClient.RestartTunnel(ctx, tunnelID)
			if err == nil {
				r.reportNow(ctx)
				return "ok", fmt.Sprintf("restarted %s via awg-manager", tunnelID), payload
			}
			if !awgmgr.IsEndpointMissing(err) {
				return "err", fmt.Sprintf("restart %s: %v", tunnelID, err), payload
			}
			// 404 — build predates /api/control/restart; ndmc below is the
			// only remaining option, and only for tunnels that have an NDMS name.
		}
		if r.Exec == nil {
			return "err", "exec not configured", payload
		}
		if ndms == "" {
			return "err", "tunnel_restart: this awg-manager build needs ndms_name, and the tunnel has none", payload
		}
		if !safeNDMSName(ndms) {
			return "err", "tunnel_restart: ndms_name must match ^[A-Za-z0-9_-]{1,32}$", payload
		}
		outDown, err := r.Exec(ctx, "ndmc", "-c", fmt.Sprintf("interface %s down", ndms))
		if err != nil {
			return "err", fmt.Sprintf("ndmc interface %s down: %v\n%s", ndms, err, string(outDown)), payload
		}
		if err := r.sleep(ctx, time.Second); err != nil {
			return "err", fmt.Sprintf("wait after interface %s down: %v", ndms, err), payload
		}
		outUp, err := r.Exec(ctx, "ndmc", "-c", fmt.Sprintf("interface %s up", ndms))
		if err != nil {
			return "err", fmt.Sprintf("ndmc interface %s up: %v\n%s", ndms, err, string(outUp)), payload
		}
		r.reportNow(ctx)
		return "ok", fmt.Sprintf("restarted %s\n-- down --\n%s\n-- up --\n%s", ndms, string(outDown), string(outUp)), payload
	case "tunnel_migrate_backend":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		tunnelID, _ := cmd.Args["tunnel_id"].(string)
		tunnelID = strings.TrimSpace(tunnelID)
		if !safeTunnelID(tunnelID) {
			return "err", "tunnel_migrate_backend: tunnel_id must match ^[A-Za-z0-9_-]{1,64}$", payload
		}
		r.routeMu.Lock()
		status, out := MigrateTunnelToNativeWG(ctx, r.AwgClient, r.Exec, r.sleep, tunnelID)
		r.routeMu.Unlock()
		if status == "ok" || status == "partial" {
			r.reportNow(ctx)
		}
		return status, out, payload
	case "route_policy_edit":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		raw, _ := json.Marshal(cmd.Args)
		var req RoutePolicyEditRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return "err", fmt.Sprintf("route_policy_edit: bad args: %v", err), payload
		}
		r.routeMu.Lock()
		out, err := RoutePolicyEditJSON(ctx, r.AwgClient, req)
		r.routeMu.Unlock()
		if err != nil {
			return "err", err.Error(), payload
		}
		r.reportNow(ctx)
		return "ok", out, payload
	case "tunnel_detach_refs":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		raw, _ := json.Marshal(cmd.Args)
		var req TunnelDetachRefsRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return "err", fmt.Sprintf("tunnel_detach_refs: bad args: %v", err), payload
		}
		r.routeMu.Lock()
		out, err := TunnelDetachRefsJSON(ctx, r.AwgClient, req)
		r.routeMu.Unlock()
		if err != nil {
			return "err", err.Error(), payload
		}
		r.reportNow(ctx)
		return "ok", out, payload
	case "tunnel_delete":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		tunnelID, _ := cmd.Args["tunnel_id"].(string)
		if tunnelID == "" {
			checkName, _ := cmd.Args["check_name"].(string)
			tunnelID = tunnelIDFromCheckName(checkName)
		}
		forceLegacyCleanup, _ := cmd.Args["force_legacy_cleanup"].(bool)
		if tunnelID == "" {
			return "err", "tunnel_delete: tunnel_id missing in args", payload
		}
		if existing, err := getTunnel(ctx, r.AwgClient, tunnelID); err == nil {
			if tunnelRuntimeState(existing) == "running" || tunnelRuntimeState(existing) == "connected" {
				if err := r.AwgClient.StopTunnel(ctx, tunnelID); err != nil {
					return "err", fmt.Sprintf("stop tunnel %s before delete: %v", tunnelID, err), payload
				}
				// AG-08: остановка в awg-manager сама ставит enabled=false.
				// Переключатели ниже -- toggle, поэтому решаются по свежему
				// чтению: по снимку до остановки toggle-enabled включил бы
				// туннель обратно. Чтение не вышло -- не переключаем вслепую.
				fresh, err := getTunnel(ctx, r.AwgClient, tunnelID)
				if err != nil {
					return "err", fmt.Sprintf("re-read tunnel %s after stop: %v", tunnelID, err), payload
				}
				existing = fresh
			}
			if existing.DefaultRoute {
				if err := r.AwgClient.ToggleDefaultRoute(ctx, tunnelID); err != nil {
					return "err", fmt.Sprintf("toggle default-route off for %s before delete: %v", tunnelID, err), payload
				}
			}
			if existing.Enabled {
				if err := r.AwgClient.ToggleEnabled(ctx, tunnelID); err != nil {
					return "err", fmt.Sprintf("toggle enabled off for %s before delete: %v", tunnelID, err), payload
				}
			}
		}
		forcedLegacy := forceLegacyCleanup && legacyAWGTunnelID(tunnelID)
		if err := r.AwgClient.DeleteTunnel(ctx, tunnelID); err != nil {
			if forcedLegacy {
				if cleanupErr := r.forceForgetLegacyAWGTunnel(ctx, tunnelID); cleanupErr != nil {
					return "err", fmt.Sprintf("legacy cleanup %s after delete error %v: %v", tunnelID, err, cleanupErr), payload
				}
				r.reportNow(ctx)
				return "ok", fmt.Sprintf("tunnel %s deleted with legacy cleanup after awgmgr delete error: %v", tunnelID, err), payload
			}
			return "err", err.Error(), payload
		}
		if remaining, err := getTunnel(ctx, r.AwgClient, tunnelID); err == nil {
			if !legacyAWGDeleteFallbackAllowed(remaining) && !forcedLegacy {
				return "err", fmt.Sprintf("tunnel_delete: %s still exists after delete", tunnelID), payload
			}
			if err := r.forceForgetLegacyAWGTunnel(ctx, tunnelID); err != nil {
				return "err", fmt.Sprintf("legacy cleanup %s: %v", tunnelID, err), payload
			}
		} else if !tunnelNotFoundError(err) {
			return "err", fmt.Sprintf("verify delete %s: %v", tunnelID, err), payload
		}
		r.reportNow(ctx)
		return "ok", fmt.Sprintf("tunnel %s deleted", tunnelID), payload
	case "tunnel_analyze":
		// Проверка конфига до импорта (awg-manager 2.18.x). Старая панель
		// ручки не знает — ответ supported=false, а не ошибка: мастер замены
		// пропустит шаг, а не сорвёт замену.
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		confB64, _ := cmd.Args["conf"].(string)
		out, err := AnalyzeTunnel(ctx, r.AwgClient, confB64)
		if err != nil {
			return "err", err.Error(), payload
		}
		return "ok", out, payload
	case "tunnel_import":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		if r.Exec == nil {
			return "err", "exec not configured", payload
		}
		confB64, _ := cmd.Args["conf"].(string)
		name, _ := cmd.Args["name"].(string)
		replace, _ := cmd.Args["replace"].(bool)
		backend, _ := cmd.Args["backend"].(string)
		targetID, _ := cmd.Args["target_id"].(string)
		if confB64 == "" || name == "" {
			return "err", "tunnel_import: conf and name are required", payload
		}
		out, err := ImportTunnel(ctx, r.AwgClient, r.Exec, r.sleep, confB64, name, replace, backend, targetID)
		switch st := importCommandStatus(err); st {
		case "err":
			return st, err.Error(), payload
		default:
			return st, out, payload
		}
	case "service_restart":
		name, _ := cmd.Args["name"].(string)
		if r.Exec == nil {
			return "err", "exec not configured", payload
		}
		switch name {
		case "hrneo_start":
			out, err := r.Exec(ctx, "/opt/etc/init.d/S99hrneo", "start")
			if err != nil {
				return "err", fmt.Sprintf("S99hrneo start: %v\n%s", err, string(out)), payload
			}
			return "ok", "hrneo start sent\n" + string(out), payload
		case "hrneo_stop":
			out, err := r.Exec(ctx, "/opt/etc/init.d/S99hrneo", "stop")
			if err != nil {
				return "err", fmt.Sprintf("S99hrneo stop: %v\n%s", err, string(out)), payload
			}
			return "ok", "hrneo stop sent\n" + string(out), payload
		case "hrneo":
			out, err := r.Exec(ctx, "/opt/etc/init.d/S99hrneo", "restart")
			if err != nil {
				return "err", fmt.Sprintf("S99hrneo restart: %v\n%s", err, string(out)), payload
			}
			return "ok", "hrneo restart sent\n" + string(out), payload
		case "hrdns":
			out, err := r.Exec(ctx, "/opt/etc/init.d/S09hrdns", "restart")
			if err != nil {
				return "err", fmt.Sprintf("S09hrdns restart: %v\n%s", err, string(out)), payload
			}
			return "ok", "hrdns restart sent\n" + string(out), payload
		case "awgmgr":
			out, err := r.Exec(ctx, "/opt/etc/init.d/S99awg-manager", "restart")
			if err != nil {
				return "err", fmt.Sprintf("S99awg-manager restart: %v\n%s", err, string(out)), payload
			}
			return "ok", "awg-manager restart sent\n" + string(out), payload
		case "router":
			if !r.AllowRouterReboot {
				return "err", "router reboot disabled in agent config", payload
			}
			out, err := r.Exec(ctx, "ndmc", "-c", "system reboot")
			if err != nil {
				return "err", fmt.Sprintf("ndmc system reboot: %v\n%s", err, string(out)), payload
			}
			return "ok", "reboot scheduled\n" + string(out), payload
		default:
			return "err", "unknown service: " + name, payload
		}

	case "firmware_status":
		if r.Exec == nil {
			return "err", "exec not configured", payload
		}
		fs, err := GetFirmwareStatus(ctx, r.Exec, r.RCI)
		if err != nil {
			return "err", err.Error(), payload
		}
		b, jerr := json.Marshal(fs)
		if jerr != nil {
			return "err", "encode firmware_status: " + jerr.Error(), payload
		}
		return "ok", string(b), payload

	case "firmware_install":
		if !r.AllowFirmwareInstall {
			return "err", "firmware install disabled in agent config", payload
		}
		if r.Exec == nil {
			return "err", "exec not configured", payload
		}
		msg, err := InstallFirmware(ctx, r.Exec, r.RCI)
		if err != nil {
			return "err", err.Error(), payload
		}
		return "ok", msg, payload

	case "version_audit":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		if r.Exec == nil {
			return "err", "exec not configured", payload
		}
		va, err := VersionAudit(ctx, r.AwgClient, r.Exec, r.RCI)
		if err != nil {
			return "err", err.Error(), payload
		}
		out, err := EncodeVersionAudit(va)
		if err != nil {
			return "err", "encode version_audit: " + err.Error(), payload
		}
		return "ok", out, payload

	case "router_doctor":
		s, o := RouterDoctor(ctx, r.AwgClient, r.Exec)
		return s, o, payload

	case "dns_reset":
		if r.Exec == nil {
			return "err", "exec not configured", payload
		}
		mode, modeOK := cmd.Args["mode"].(string)
		if _, exists := cmd.Args["mode"]; exists && !modeOK {
			return "err", "dns_reset: mode must be a string", payload
		}
		dryRun, dryOK := cmd.Args["dry_run"].(bool)
		if _, exists := cmd.Args["dry_run"]; exists && !dryOK {
			return "err", "dns_reset: dry_run must be a boolean", payload
		}
		planID, _ := cmd.Args["plan_id"].(string)
		if r.DNSConfigLock != nil {
			if !r.DNSConfigLock.TryLock() {
				return "err", "Сторож DNS сейчас проверяет конфигурацию. Повторите запрос через несколько секунд.", payload
			}
			defer r.DNSConfigLock.Unlock()
		}
		if !dryRun {
			// AGENT-04: сторож DNS держит роутер (запасные серверы, переход
			// или уборка) -- его строки живут только в текущем конфиге.
			// Сброс снёс бы их и сохранил конфиг, а сторож потом убирал бы
			// уже эталонные строки. Отказ до любых команд.
			if hold, err := dnswatchcfg.Hold(r.DNSWatchdogStatePath); err != nil {
				return "err", fmt.Sprintf("dns_reset: не удалось прочитать состояние сторожа DNS, сбрасывать DNS небезопасно: %v", err), payload
			} else if hold != "" {
				return "err", "dns_reset: сторож DNS сейчас держит роутер на запасных DNS-серверах или не закончил уборку после них. Сбросить DNS можно, когда он вернётся на свой сервер, или после перезагрузки роутера", payload
			}
		}
		s, o, probed := DNSResetProbed(ctx, r.Exec, DNSResetOpts{
			Mode:   mode,
			DryRun: dryRun,
			PlanID: planID,
			Now:    r.now,
			// v0.57: каждый сервер эталона пробуется перед применением;
			// мёртвые не пишутся, ни одного живого заграничного -- отказ.
			Probe:     r.DNSProbe,
			Postcheck: r.DNSPostcheck,
			// Свой резолвер оператора сбросом не сносим: иначе «починить DNS»
			// кнопкой увело бы сторожа в idle ровно тем действием, которым
			// человек чинит DNS.
			KeepHosts: ownResolverHosts(r.OwnResolverEndpoint),
			// Снимок «до» -- рядом с конфигом агента (/opt/etc/wg-monitor).
			// Без этой строки DNSReset молча пропускает снимок, а экран
			// обещал бы путь к файлу, которого нет.
			SnapshotDir: dnsSnapshotDir(r.ConfigPath),
			FircActive: func(fctx context.Context) bool {
				if r.AwgClient == nil {
					return false
				}
				ar, err := r.AwgClient.AWGMRouteStatus(fctx)
				return err == nil && ar != nil && (ar.IsActive() || ar.IsEnabled())
			},
			AllowWithFirc: func() bool {
				v, _ := cmd.Args["allow_firc_system_dns"].(bool)
				return v
			}(),
		})
		// «err» -- настройки не прочитались и ничего не менялось.
		if !dryRun && s != "err" && r.DNSChanged != nil {
			r.DNSChanged()
		}
		return s, o, probed

	case "dns_engine_setup":
		if r.Exec == nil {
			return "err", "exec not configured", payload
		}
		dryRun, _ := cmd.Args["dry_run"].(bool)
		engine, _ := cmd.Args["engine"].(string)
		if r.DNSConfigLock != nil {
			if !r.DNSConfigLock.TryLock() {
				return "err", "Сторож DNS сейчас проверяет конфигурацию. Повторите запрос через несколько секунд.", payload
			}
			defer r.DNSConfigLock.Unlock()
		}
		if !dryRun {
			if hold, err := dnswatchcfg.Hold(r.DNSWatchdogStatePath); err != nil {
				return "err", fmt.Sprintf("dns_engine_setup: не удалось прочитать состояние сторожа DNS: %v", err), payload
			} else if hold != "" {
				return "err", "dns_engine_setup: сторож DNS сейчас держит роутер на запасных DNS-серверах. Повторите позже.", payload
			}
		}
		s, o := DNSEngineSetupJSON(ctx, DNSEngineSetupRequest{
			Engine: engine,
			DryRun: dryRun,
		}, DNSEngineSetupOpts{
			Exec:        r.Exec,
			AwgClient:   r.AwgClient,
			Probe:       r.DNSProbe,
			Postcheck:   r.DNSPostcheck,
			Now:         r.now,
			KeepHosts:   ownResolverHosts(r.OwnResolverEndpoint),
			SnapshotDir: dnsSnapshotDir(r.ConfigPath),
		})
		if !dryRun && s != "err" && r.DNSChanged != nil {
			r.DNSChanged()
		}
		if !dryRun && s != "err" {
			r.reportNow(ctx)
		}
		return s, o, payload

	case "dns_open":
		// «Открывается ли сайт с этого роутера»: только чтение. Пустое имя
		// DNSOpen отвергает сам, не спрашивая роутер впустую.
		if r.Exec == nil {
			return "err", "exec not configured", payload
		}
		domain, _ := cmd.Args["domain"].(string)
		s, o := DNSOpen(ctx, r.Exec, domain)
		return s, o, payload

	case "route_status", "tunnels_status":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		var out string
		var err error
		if cmd.Action == "tunnels_status" {
			out, err = TunnelsStatus(ctx, r.AwgClient)
		} else {
			out, err = RouteStatus(ctx, r.AwgClient)
		}
		if err != nil {
			return "err", err.Error(), payload
		}
		return "ok", out, payload
	case "route_lookup":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		domain, _ := cmd.Args["domain"].(string)
		target := normalizeRouteTarget(domain)
		if target.Type != "domain" {
			return "err", "route_lookup: invalid domain", payload
		}
		// Только чтение: замок routeMu не берётся. Вопрос «куда пойдёт сайт»
		// не должен ждать чужой правки маршрутов, а правка -- его.
		fw := -1
		if r.FirmwareSiteGroups != nil {
			fw = r.FirmwareSiteGroups()
		}
		var fwRules []keenetic.FirmwareSiteRule
		if r.FirmwareSiteRules != nil {
			fwRules = r.FirmwareSiteRules()
		}
		out, err := RouteLookupWithFirmware(ctx, r.AwgClient, target.Value, fw, fwRules)
		if err != nil {
			return "err", err.Error(), payload
		}
		return "ok", out, payload
	case "route_rebind":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		srcID, _ := cmd.Args["src_tunnel_id"].(string)
		dstID, _ := cmd.Args["dst_tunnel_id"].(string)
		if srcID == "" || dstID == "" {
			return "err", "route_rebind: src_tunnel_id and dst_tunnel_id are required", payload
		}
		r.routeMu.Lock()
		defer r.routeMu.Unlock()
		out, err := RouteRebind(ctx, r.AwgClient, srcID, dstID)
		if err != nil {
			return "err", err.Error(), payload
		}
		return routeRebindCommandStatus(out), out, payload
	case "route_policy_promote":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		policy, _ := cmd.Args["policy_name"].(string)
		tunnelID, _ := cmd.Args["tunnel_id"].(string)
		if strings.TrimSpace(policy) == "" || strings.TrimSpace(tunnelID) == "" {
			return "err", "route_policy_promote: policy_name and tunnel_id are required", payload
		}
		// Тот же мьютекс, что у route_rebind: две правки маршрутизации разом
		// оставили бы роутер в состоянии, которого не ждал никто.
		r.routeMu.Lock()
		defer r.routeMu.Unlock()
		var expectedChain []string
		switch raw := cmd.Args["expected_chain"].(type) {
		case []string:
			expectedChain = make([]string, len(raw))
			for i, s := range raw {
				expectedChain[i] = strings.TrimSpace(s)
			}
		case []any:
			expectedChain = make([]string, 0, len(raw))
			for _, elem := range raw {
				s, _ := elem.(string)
				expectedChain = append(expectedChain, strings.TrimSpace(s))
			}
		}
		out, err := RoutePolicyPromoteJSON(ctx, r.AwgClient, wire.RoutePolicyPromoteRequest{
			PolicyName:    strings.TrimSpace(policy),
			TunnelID:      strings.TrimSpace(tunnelID),
			ExpectedChain: expectedChain,
		})
		if err != nil {
			return "err", err.Error(), payload
		}
		return "ok", out, payload
	case "route_add_plan":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		req := routeAddRequestFromArgs(cmd.Args)
		out, err := RouteAddPlanJSON(ctx, r.AwgClient, req)
		if err != nil {
			return "err", err.Error(), payload
		}
		return "ok", out, payload
	case "tunnel_power":
		// Включение и выключение туннеля ПО ИДЕНТИФИКАТОРУ, через
		// awg-manager. Прежняя пара tunnel_enable/tunnel_disable ходит
		// ndmc'ом и потому умеет только NDMS-интерфейсы; половина туннелей
		// живого роутера -- opkg, у них имени в NDMS нет вовсе. Мастеру
		// замены конфига это нужно на шагах включения и отката, а экрану --
		// чтобы кнопка была и у opkg-туннеля.
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		tunnelID, _ := cmd.Args["tunnel_id"].(string)
		tunnelID = strings.TrimSpace(tunnelID)
		if tunnelID == "" {
			return "err", "tunnel_power: tunnel_id is required", payload
		}
		on, _ := cmd.Args["on"].(bool)
		status, out := r.tunnelPower(ctx, tunnelID, on)
		if status != "err" {
			r.reportNow(ctx)
		}
		return status, out, payload
	case "tunnel_traffic":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		tunnelID, _ := cmd.Args["tunnel_id"].(string)
		period, _ := cmd.Args["period"].(string)
		if strings.TrimSpace(tunnelID) == "" {
			return "err", "tunnel_traffic: tunnel_id is required", payload
		}
		out, err := TunnelTrafficJSON(ctx, r.AwgClient, strings.TrimSpace(tunnelID), strings.TrimSpace(period))
		if err != nil {
			return "err", err.Error(), payload
		}
		return "ok", out, payload
	case "route_templates":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		out, err := RouteTemplatesJSON(ctx, r.AwgClient)
		if err != nil {
			return "err", err.Error(), payload
		}
		return "ok", out, payload
	case "route_geo_tags":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		out, err := RouteGeoTagsJSON(ctx, r.AwgClient)
		if err != nil {
			return "err", err.Error(), payload
		}
		return "ok", out, payload
	case "route_add":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		req := routeAddRequestFromArgs(cmd.Args)
		r.routeMu.Lock()
		defer r.routeMu.Unlock()
		out, err := RouteAddJSON(ctx, r.AwgClient, req)
		if err != nil {
			return "err", err.Error(), payload
		}
		return routeApplyCommandStatus(out), out, payload
	case "route_delete_plan":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		req := routeDeleteRequestFromArgs(cmd.Args)
		out, err := RouteDeletePlanJSON(ctx, r.AwgClient, req)
		if err != nil {
			return "err", err.Error(), payload
		}
		return "ok", out, payload
	case "route_delete":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		req := routeDeleteRequestFromArgs(cmd.Args)
		r.routeMu.Lock()
		defer r.routeMu.Unlock()
		out, err := RouteDeleteJSON(ctx, r.AwgClient, req)
		if err != nil {
			return "err", err.Error(), payload
		}
		return routeApplyCommandStatus(out), out, payload
	case "route_migrate_plan":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		out, err := RouteMigratePlanJSON(ctx, r.AwgClient, routeMigrateRequestFromArgs(cmd.Args))
		if err != nil {
			return "err", err.Error(), payload
		}
		return "ok", out, payload
	case "route_migrate":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		r.routeMu.Lock()
		defer r.routeMu.Unlock()
		out, err := RouteMigrateJSON(ctx, r.AwgClient, routeMigrateRequestFromArgs(cmd.Args))
		if err != nil {
			return "err", err.Error(), payload
		}
		return routeApplyCommandStatus(out), out, payload
	case "hrneo_inventory":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		out, err := HRNeoInventoryJSON(ctx, r.AwgClient)
		if err != nil {
			return "err", err.Error(), payload
		}
		return "ok", out, payload
	case "hrneo_doctor":
		if r.AwgClient == nil {
			return "err", "awgmgr client not configured", payload
		}
		if r.Exec == nil {
			return "err", "exec not configured", payload
		}
		s, out := HRNeoDoctor(ctx, r.AwgClient, r.Exec)
		return s, out, payload
	case "update_backend_url":
		newURL, _ := cmd.Args["url"].(string)
		if newURL == "" {
			return "err", "update_backend_url: url arg is required", payload
		}
		if r.ConfigPath == "" {
			return "err", "update_backend_url: config path not set on runner", payload
		}
		out, err := UpdateBackendURL(ctx, newURL, r.ConfigPath)
		if err != nil {
			return "err", err.Error(), payload
		}
		return "ok", out, payload
	case "agent_config_get":
		out, err := GetAgentConfig(r.ConfigPath)
		if err != nil {
			return "err", err.Error(), payload
		}
		return "ok", out, payload
	case "update_agent_config":
		out, err := UpdateAgentConfig(ctx, cmd.Args, r.ConfigPath, r.DNSWatchdogStatePath)
		if err != nil {
			return "err", err.Error(), payload
		}
		return "ok", out, payload
	case "self_update":
		version, _ := cmd.Args["version"].(string)
		if version == "" {
			return "err", "self_update: version is required", payload
		}
		repoBase, _ := cmd.Args["repo_base"].(string)
		repoResolveIP, _ := cmd.Args["repo_resolve_ip"].(string)
		allowDowngrade, _ := cmd.Args["allow_downgrade"].(bool)
		out, err := SelfUpdate(ctx, version, r.Version, allowDowngrade, repoBase, repoResolveIP, r.BackendURL)
		if err != nil {
			return "err", err.Error(), payload
		}
		return "ok", out, payload
	case "exit_ip_probe":
		status, out := r.runExitIPProbe(ctx, cmd.Args)
		return status, out, payload
	case "awgm_logs":
		out, err := AwgmLogsJSON(ctx, r.AwgClient, cmd.Args)
		if err != nil {
			return "err", err.Error(), payload
		}
		return "ok", out, payload
	default:
		return "err", "unknown action: " + cmd.Action, payload
	}
}

func routeRebindCommandStatus(out string) string {
	var res wire.RouteRebindResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		return "ok"
	}
	if res.DNS.Failed+res.Static.Failed+res.HRNeo.Failed > 0 ||
		len(res.DNS.Errors)+len(res.Static.Errors)+len(res.HRNeo.Errors) > 0 {
		return "partial"
	}
	return "ok"
}

// routeApplyCommandStatus downgrades route_add/route_delete's command status
// to "partial" when the underlying wire.RouteApplyResult carries a non-empty
// Warning (e.g. the mutation applied but the post-change RoutingRefresh or
// HR-Neo restart failed) — mirroring routeRebindCommandStatus above.
func routeApplyCommandStatus(out string) string {
	var res wire.RouteApplyResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		return "ok"
	}
	if strings.TrimSpace(res.Warning) != "" {
		return "partial"
	}
	return "ok"
}

const (
	defaultLogTailLines = 80
	maxLogTailLines     = 300
)

func logLinesArg(args map[string]any) int {
	return boundedIntArg(args, "lines", defaultLogTailLines, 1, maxLogTailLines)
}

func boundedIntArg(args map[string]any, key string, def, min, max int) int {
	if args == nil {
		return def
	}
	if min > max {
		return def
	}
	switch v := args[key].(type) {
	case int:
		return clampIntArg(v, def, min, max)
	case int64:
		return clampInt64Arg(v, def, min, max)
	case float64:
		return clampFloat64Arg(v, def, min, max)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return clampInt64Arg(n, def, min, max)
		}
	}
	return def
}

func clampIntArg(v, def, min, max int) int {
	if v < min {
		return def
	}
	if v > max {
		return max
	}
	return v
}

func clampInt64Arg(v int64, def, min, max int) int {
	if v < int64(min) {
		return def
	}
	if v > int64(max) {
		return max
	}
	return int(v)
}

func clampFloat64Arg(v float64, def, min, max int) int {
	if math.IsNaN(v) {
		return def
	}
	if math.IsInf(v, 1) {
		return max
	}
	if math.IsInf(v, -1) {
		return def
	}
	if v < float64(min) {
		return def
	}
	if v > float64(max) {
		return max
	}
	return int(v)
}

func tunnelIDFromCheckName(checkName string) string {
	checkName = strings.TrimSpace(checkName)
	if !strings.HasPrefix(checkName, "tunnel_") {
		return ""
	}
	return strings.TrimPrefix(checkName, "tunnel_")
}

func boolEnableLabel(enable bool) string {
	if enable {
		return "enabled"
	}
	return "disabled"
}

// safeTunnelID guards the awg-manager tunnel id before it reaches a URL query.
// Tunnel ids are short slugs ("awg11"); anything else is refused rather than
// escaped, so a crafted id can never grow into a second request parameter.
func safeTunnelID(v string) bool {
	if v == "" || len(v) > 64 {
		return false
	}
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

func safeNDMSName(name string) bool {
	if name == "" || len(name) > 32 {
		return false
	}
	for _, r := range name {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

func routeAddRequestFromArgs(args map[string]any) wire.RouteAddRequest {
	req := wire.RouteAddRequest{}
	req.Kind, _ = args["kind"].(string)
	req.Name, _ = args["name"].(string)
	req.TunnelID, _ = args["tunnel_id"].(string)
	req.UseHRNeo, _ = args["use_hr_neo"].(bool)
	req.TemplateID, _ = args["template_id"].(string)
	req.DraftHash, _ = args["draft_hash"].(string)
	req.Targets = stringSliceArg(args["targets"])
	return req
}

func routeMigrateRequestFromArgs(args map[string]any) wire.RouteMigrateRequest {
	req := wire.RouteMigrateRequest{}
	req.RouteID, _ = args["route_id"].(string)
	req.PreviewHash, _ = args["preview_hash"].(string)
	return req
}

func routeDeleteRequestFromArgs(args map[string]any) wire.RouteDeleteRequest {
	req := wire.RouteDeleteRequest{}
	req.Kind, _ = args["kind"].(string)
	req.RouteID, _ = args["route_id"].(string)
	req.PreviewHash, _ = args["preview_hash"].(string)
	return req
}

func stringSliceArg(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// dnsSnapshotDir -- каталог снимков «до» сброса DNS: тот же, где лежит конфиг
// агента. Пути конфига нет -- снимок не пишется, а ответ сброса говорит об этом.
func dnsSnapshotDir(configPath string) string {
	if configPath == "" {
		return ""
	}
	return filepath.Dir(configPath)
}
