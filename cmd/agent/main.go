package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent"
	"github.com/Jkaotlic/wg-monitor/internal/agent/actions"
	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
	"github.com/Jkaotlic/wg-monitor/internal/agent/checks"
	"github.com/Jkaotlic/wg-monitor/internal/agent/cmdloop"
	"github.com/Jkaotlic/wg-monitor/internal/agent/dnsref"
	"github.com/Jkaotlic/wg-monitor/internal/agent/dnswatch"
	"github.com/Jkaotlic/wg-monitor/internal/agent/hrdns"
	"github.com/Jkaotlic/wg-monitor/internal/agent/keenetic"
	"github.com/Jkaotlic/wg-monitor/internal/agent/unstick"
	"github.com/Jkaotlic/wg-monitor/internal/agent/wakehook"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// Version is overridable at link time: -ldflags "-X main.Version=0.5.0"
var Version = "0.8.0-tunnel-import"

var dnsConfigLock sync.Mutex

func main() {
	configPath := flag.String("config", "/opt/etc/wg-monitor/config.yaml", "path to YAML config")
	allowHTTP := flag.Bool("allow-http", false, "allow http:// backend URL (dev only)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *showVersion {
		_, _ = os.Stdout.WriteString(Version + "\n")
		return
	}

	// Bootstrap logger to stderr until config (which may point the log file
	// elsewhere, or disable it) is loaded.
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))

	var loadOpts []agent.LoadOption
	if *allowHTTP {
		loadOpts = append(loadOpts, agent.WithAllowHTTP())
	}
	cfg, err := agent.LoadConfig(*configPath, loadOpts...)
	if err != nil {
		slog.Error("config load", "err", err, "path", *configPath)
		os.Exit(2)
	}

	// Real logger: stderr (journald on the VPS/dev) + a rotating file so the
	// agent's logs survive S99's stderr->/dev/null on Entware routers.
	logSink := io.Writer(os.Stderr)
	var logFileErr error
	if lf := cfg.Logging.ResolveFile(); lf != "" {
		if rf, ferr := agent.NewLogFile(lf, cfg.Logging.MaxBytes); ferr != nil {
			logFileErr = ferr
		} else {
			logSink = io.MultiWriter(os.Stderr, rf)
		}
	}
	logger := slog.New(slog.NewTextHandler(logSink, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)
	if logFileErr != nil {
		logger.Warn("agent log file unavailable; logging to stderr only", "err", logFileErr)
	}

	logger.Info("starting", "nickname", cfg.Agent.Nickname, "backend", cfg.Backend.URL,
		"interval", cfg.Agent.Interval(), "version", Version,
		"awg_manager", cfg.AwgManager.URL())

	client := agent.NewClient(cfg.Backend.URL, cfg.Backend.Token, Version, 10*time.Second)
	awgClient := awgmgr.New(cfg.AwgManager.URL())
	awgClient.LocalHRNeo = awgmgr.NewDefaultLocalHRNeo()
	awgPassword, err := cfg.AwgManager.PasswordValue()
	if err != nil {
		logger.Error("config load", "err", err, "path", *configPath)
		os.Exit(2)
	}
	if cfg.AwgManager.Login != "" || awgPassword != "" {
		awgClient.SetCredentials(cfg.AwgManager.Login, awgPassword)
	}

	// v0.47: сигналы awg-manager и KeenOS (адрес выхода, пингчек, линии, хук).
	signals := buildSignals(cfg, awgClient, wakehook.DefaultDir, wakehook.DefaultWakeFile)
	logger.Info("wake hook", "state", signals.hookState)

	// Single-Check probes
	singleChecks := buildSingleChecks(cfg, awgClient, logger)
	// DNS watchdog (opt-in per router): the loop runs in its own goroutine
	// below; resolver_guard only reports its snapshot.
	dnsWatchdog, resolverGuard := buildDNSWatchdog(cfg, actions.DefaultExec, logger)
	if resolverGuard != nil {
		singleChecks = append(singleChecks, resolverGuard)
	}
	var maintenanceActive atomic.Bool
	unstickWatcher, unstickCheck := buildUnstick(cfg, awgClient, actions.DefaultExec, logger, maintenanceActive.Load)
	singleChecks = append(singleChecks, unstickCheck)
	if unstickWatcher != nil {
		signals.hub.Unstick = unstickWatcher.Facts
	}
	// MultiChecks emit per-tunnel results
	multiChecks := []checks.MultiCheck{
		checks.TunnelsCheck{
			Client:          awgClient,
			Confirm:         checks.ConfirmTunnel,
			Traffic:         &checks.TunnelTrafficHistory{},
			HandshakeMaxAge: cfg.Checks.AWG.HandshakeMaxAge(),
			AwgmDownSince:   signals.tracker.DownSince,
			// Окно терпимости -- два плановых отчёта (A2.10).
			Grace: &checks.RunGrace{Window: 2 * cfg.Agent.Interval()},
		},
		// Серверы имён русских сайтов (v0.55, C): MultiCheck, потому что без
		// ру-апстримов в настройках строки проверки нет вовсе.
		buildDNSRuCheck(cfg, awgClient),
	}

	deps := checks.Deps{Runner: checks.OSExec{}}
	rep := agent.NewReporter(agent.ReporterConfig{
		Sender:      client,
		Version:     Version,
		Interval:    cfg.Agent.Interval(),
		Checks:      singleChecks,
		MultiChecks: multiChecks,
		Deps:        deps,
		AwgClient:   awgClient,
		StatePath:   cfg.State.ResolvedPath(),
		// AGENT-11: метка первого успешного отчёта -- скрипт замены бинаря
		// без неё откатывает обновление.
		ReportOKPath:       actions.SelfUpdateReportOKPath(),
		ReportRejectedPath: actions.SelfUpdateReportRejectedPath(),
		ConfigPath:         *configPath,
		BackendURL:         cfg.Backend.URL,
		Facts:              signals.hub,
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Command channel: long-poll /v1/cmd, dispatch to actions.Runner.
	// force_recheck («Проверить ещё раз» на экранах диагностики и сброса
	// DNS в мини-аппе) идёт в reporter.ForceReport: свежий пингчек и
	// внеплановый отчёт без принудительного Resumed (AG-05); не дошёл отчёт --
	// команда отвечает err, а не ok. Tunnel actions use rep.SendNow.
	opkg := &actions.OpkgRunner{
		LockPath: "/opt/var/wg-monitor/opkg.lock",
		// Установка отвязана от срока команды и может идти до 20 минут
		// (AGENT-14): замок не должен протухнуть посреди неё.
		LockTTL: 25 * time.Minute,
		Exec:    actions.DefaultExec,
		// Общий замок с cron-обновлением пакетов (AGENT-14).
		SharedLockDir: actions.OpkgCronSharedLockDir,
	}
	refreshOpkgCronScript(logger)
	refreshEntwareCleanScript(logger)
	runner := buildRunner(cfg, *configPath, awgClient, opkg, rep.ForceReport, singleChecks, multiChecks)
	runner.MaintenanceChanged = maintenanceActive.Store
	runner.VerifyMaintenance = rep.VerifyMaintenance
	// Действия с туннелем шлют внеплановый отчёт без Resumed (AG-05);
	// ForceReport -- только force_recheck.
	runner.ReportNow = rep.SendNow
	runner.ExitProbeNow = signals.prober.ProbeNow
	if unstickWatcher != nil {
		runner.OnCommand = unstickWatcher.NoteCommand
	}
	runner.OnMutationDone = func(action string) {
		if action == "entware_clean_run" || action == "opkg_upgrade" || action == "opkg_upgrade_selected" || action == "hrneo_update" || action == "opkg_feed_disable" {
			for _, c := range singleChecks {
				if es, ok := c.(*checks.EntwareSpaceCheck); ok {
					es.Invalidate()
				}
			}
		}
		rep.RequestWake()
	}
	loop := cmdloop.New(client, runner, 30)
	loop.SetResultCachePath(cfg.State.CommandResultPath())
	waitCmdLoop := runLoopBounded(ctx, loop.Run, 15*time.Second, "cmdloop", logger)
	signals.start(ctx, rep.RequestWake)
	// Сторож зависаний: своя петля -- лесенка с ожиданиями 60/90 с не
	// влезает в бюджет проверки репортёра.
	waitUnstick := runUnstick(ctx, unstickWatcher, unstickWaitLimit, logger)

	// The watchdog's own probe, candidate probes and ndmc calls don't fit the
	// reporter's 10 s per-check budget, so it is a loop of its own. On
	// shutdown main waits for it to finish the step in progress — a switch
	// runs to its end on a detached context — bounded so a hung ndmc can't
	// hold the exit.
	waitDNSWatchdog := runDNSWatchdog(ctx, dnsWatchdog, dnswatch.SwitchTimeout+10*time.Second, logger)

	rep.Run(ctx)
	waitCmdLoop()
	waitDNSWatchdog()
	waitDNSConfigRelease(logger)
	waitUnstick()
	logger.Info("stopped")
}

func waitDNSConfigRelease(logger *slog.Logger) {
	done := make(chan struct{})
	go func() {
		dnsConfigLock.Lock()
		defer dnsConfigLock.Unlock()
		close(done)
	}()
	timer := time.NewTimer(45 * time.Second)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		logger.Warn("DNS configuration operation did not finish before shutdown")
	}
}

// runDNSWatchdog starts the watchdog loop (nil → nothing) and returns a
// function that, once ctx is done, waits at most limit for the loop to finish
// its current step, so a shutdown can't kill the process in the middle of a
// switch.
func runDNSWatchdog(ctx context.Context, w *dnswatch.Watcher, limit time.Duration, logger *slog.Logger) (wait func()) {
	if w == nil {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	return func() {
		t := time.NewTimer(limit)
		defer t.Stop()
		select {
		case <-done:
		case <-t.C:
			logger.Warn("dns watchdog did not finish its step before shutdown", "waited", limit)
		}
	}
}

// dnsWatchdogConfig maps the agent's dns_watchdog block — already validated
// and defaulted by LoadConfig — to the watchdog's runtime config.
func dnsWatchdogConfig(cfg *agent.Config) dnswatch.Config {
	w := cfg.DNSWatchdog
	return dnswatch.Config{
		Endpoint:          w.Endpoint,
		CanaryDomain:      w.CanaryDomain,
		RUCanary:          w.RUCanary,
		BootstrapIP:       w.BootstrapIP,
		Interval:          time.Duration(w.IntervalSec) * time.Second,
		FailThreshold:     w.FailThreshold,
		OKThreshold:       w.OKThreshold,
		Cooldown:          time.Duration(w.CooldownSec) * time.Second,
		MaxForeign:        w.MaxForeign,
		RUZones:           w.RUZones,
		RUCandidates:      w.RUCandidates,
		ForeignCandidates: w.ForeignCandidates,
		PinnedZones:       w.PinnedZones,
		PinnedCandidate:   w.PinnedCandidate,
		StatePath:         cfg.State.DNSWatchdogStatePath(),
	}
}

// buildUnstick собирает сторож зависших состояний awg-manager (v0.59) и его
// проверку. Выключен в конфиге -- сторожа нет, проверка отвечает disabled.
func buildUnstick(cfg *agent.Config, awg unstick.AWG, exec actions.ExecFunc, logger *slog.Logger, maintenanceActive func() bool) (*unstick.Watcher, checks.Check) {
	if !cfg.Unstick.IsEnabled() {
		return nil, unstick.Check{Disabled: true}
	}
	if exec == nil {
		exec = actions.DefaultExec
	}
	cronRunning := upgradeInProgress(actions.OpkgCronSharedLockDir, time.Now)
	var kernelUnavailable func(context.Context) bool
	if sysClient, ok := awg.(interface {
		SystemInfo(context.Context) (*awgmgr.SystemInfo, error)
	}); ok {
		kernelUnavailable = func(ctx context.Context) bool {
			info, err := sysClient.SystemInfo(ctx)
			if err != nil || info == nil {
				return false
			}
			return strings.EqualFold(info.ActiveBackend, "nativewg") ||
				(info.IsOS5 && !info.KernelModuleLoaded && !info.KernelModuleExists)
		}
	}
	w := unstick.New(unstick.Config{
		Enabled:         true,
		BrokenAfter:     unstickThreshold(cfg.Unstick.BrokenAfterSec),
		NeedsAfter:      unstickThreshold(cfg.Unstick.NeedsAfterSec),
		TransitionAfter: unstickThreshold(cfg.Unstick.TransitionAfterSec),
		StatePath:       cfg.State.UnstickStatePath(),
	}, unstick.Deps{
		AWG:               awg,
		RestartService:    awgmServiceRestart(exec),
		UpgradeInProgress: func() bool { return maintenanceActive != nil && maintenanceActive() || cronRunning() },
		WANReachable:      directWANReachable,
		KernelUnavailable: kernelUnavailable,
		Logger:            logger.With("component", "unstick"),
	})
	return w, unstick.Check{Source: w}
}

// directWANReachable checks direct WAN connectivity via concurrent TCP dials
// to Yandex DNS HTTPS endpoints before unstick restarts multiple tunnels.
func directWANReachable(ctx context.Context) bool {
	targets := []string{"77.88.8.8:443", "77.88.8.1:443"}
	pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	okCh := make(chan bool, len(targets))
	var d net.Dialer
	for _, addr := range targets {
		go func(a string) {
			conn, err := d.DialContext(pctx, "tcp", a)
			if err == nil {
				_ = conn.Close()
				okCh <- true
				return
			}
			okCh <- false
		}(addr)
	}
	for range targets {
		if <-okCh {
			return true
		}
	}
	return false
}

// unstickWaitLimit -- сколько выход агента ждёт сторожа: перезапуск службы
// (unstickRestartTimeout) плюс запас.
const unstickWaitLimit = unstickRestartTimeout + 10*time.Second

// runUnstick запускает петлю сторожа (nil -- ничего) и возвращает функцию,
// которая после отмены ctx ждёт её завершения не дольше limit: перезапуск
// службы идёт на отсоединённом контексте, и выход посреди init-скрипта
// оставил бы awg-manager лежать.
func runUnstick(ctx context.Context, w *unstick.Watcher, limit time.Duration, logger *slog.Logger) (wait func()) {
	if w == nil {
		return func() {}
	}
	return runLoopBounded(ctx, w.Run, limit, "unstick", logger)
}

// runLoopBounded запускает run в горутине; wait ждёт её не дольше limit.
func runLoopBounded(ctx context.Context, run func(context.Context), limit time.Duration, name string, logger *slog.Logger) (wait func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		run(ctx)
	}()
	return func() {
		t := time.NewTimer(limit)
		defer t.Stop()
		select {
		case <-done:
		case <-t.C:
			logger.Warn(name+" did not finish its step before shutdown", "waited", limit)
		}
	}
}

// unstickRestartTimeout -- потолок перезапуска службы. Контекст отсоединён от
// остановки агента: иначе SIGTERM убьёт init-скрипт между stop и start, и
// awg-manager останется лежать, а повтор разрешён лишь через час.
const unstickRestartTimeout = 90 * time.Second

// unstickMinThreshold -- нижняя граница порога из конфига: меньше -- лечить
// то, что и так переходит из состояния в состояние.
const unstickMinThreshold = 30 * time.Second

// unstickThreshold переводит порог из конфига в секундах: <=0 -- 0 (умолчание
// пакета), положительное меньше 30 с подтягивается до 30 с.
func unstickThreshold(n int) time.Duration {
	if n <= 0 {
		return 0
	}
	d := time.Duration(n) * time.Second
	if d < unstickMinThreshold {
		return unstickMinThreshold
	}
	return d
}

// opkgLockAbandonedAfter -- замок cron-обновления старше этого брошен
// (как opkgSharedLockStale в actions).
const opkgLockAbandonedAfter = 2 * time.Hour

// upgradeInProgress -- идёт ли автообновление пакетов по cron: замок занят
// (pid из замка жив, а без pid -- по возрасту) и каталог моложе 2 ч. Замок
// мёртвого владельца брошен сразу (AG-06); живой или переиспользованный pid
// глушит сторожа не дольше прежнего потолка 2 ч. Само обновление
// перезапускает awg-manager -- сторожу в это время лечить нечего.
func upgradeInProgress(dir string, now func() time.Time) func() bool {
	return func() bool {
		t := now()
		if !actions.MkdirLockState(dir, t, opkgLockAbandonedAfter).Held() {
			return false
		}
		fi, err := os.Stat(dir)
		return err == nil && t.Sub(fi.ModTime()) < opkgLockAbandonedAfter
	}
}

// refreshOpkgCronScript -- уже установленный cron-скрипт автообновления
// переписывается текущим текстом (иначе старый скрипт без kill -0 жил бы до
// opkg_cron_install). Не установлен -- не ставит.
func refreshOpkgCronScript(log *slog.Logger) {
	changed, err := (&actions.OpkgCronManager{}).RefreshScript()
	switch {
	case err != nil:
		log.Warn("opkg cron: обновить скрипт не удалось", "err", err)
	case changed:
		log.Info("opkg cron: скрипт обновлён до текущей версии")
	}
}

// refreshEntwareCleanScript -- то же для скрипта очистки Entware (AG-01):
// установленная копия без снятия брошенного замка переписывается, а замок
// без pid, брошенный скриптом до v0.61, снимается -- иначе ночная очистка
// по расписанию так и писала бы «занято» до перезагрузки.
func refreshEntwareCleanScript(log *slog.Logger) {
	m := &actions.EntwareCleanManager{}
	changed, err := m.RefreshScript()
	switch {
	case err != nil:
		log.Warn("entware cleanup: обновить скрипт не удалось", "err", err)
	case changed:
		log.Info("entware cleanup: скрипт обновлён до текущей версии")
	}
	m.ClearAbandonedLock()
}

// awgmServiceRestart -- ступень 2 сторожа: перезапуск службы awg-manager.
func awgmServiceRestart(exec actions.ExecFunc) func(context.Context) error {
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unstickRestartTimeout)
		defer cancel()
		out, err := exec(ctx, "/opt/etc/init.d/S99awg-manager", "restart")
		if err != nil {
			return fmt.Errorf("S99awg-manager restart: %v: %s", err, out)
		}
		return nil
	}
}

// buildDNSWatchdog returns the DNS watchdog loop and its resolver_guard check
// when the block is enabled, (nil, nil) otherwise. A block LoadConfig switched
// off as unusable is logged as an error: silently off would pass for a
// guarded router.
func buildDNSWatchdog(cfg *agent.Config, exec actions.ExecFunc, logger *slog.Logger) (*dnswatch.Watcher, checks.Check) {
	if cfg.DNSWatchdog.ConfigError != "" {
		logger.Error("dns_watchdog disabled: config error", "err", cfg.DNSWatchdog.ConfigError)
		return nil, nil
	}
	if !cfg.DNSWatchdog.Enabled {
		return nil, nil
	}
	w := dnswatch.New(dnsWatchdogConfig(cfg), dnswatch.Deps{Exec: exec, Logger: logger, DNSConfigLock: &dnsConfigLock})
	return w, dnswatch.Check{Source: w}
}

// buildSingleChecks собирает одиночные проверки отчёта. Вынесено из main, чтобы
// регистрацию каждой можно было проверить тестом: удалённая строка иначе
// компилируется и молчит.
func buildSingleChecks(cfg *agent.Config, awgClient *awgmgr.Client, logger *slog.Logger) []checks.Check {
	list := []checks.Check{
		checks.AwgManagerCheck{Client: awgClient},
		checks.HydraRouteCheck{Client: awgClient, Policies: func(ctx context.Context, dns []awgmgr.DNSRoute) ([]wire.PolicyBrief, error) {
			return actions.PolicyBriefs(ctx, awgClient, dns)
		}},
		buildDNSCheck(cfg, awgClient, logger),
		// По указателю: вердикт кешируется в самой проверке.
		buildDNSSplitCheck(awgClient),
		&checks.EntwareSpaceCheck{},
	}
	if cfg.ExternalReach.Enabled {
		if er := buildExternalReachCheck(cfg, awgClient, logger); er != nil {
			list = append(list, er)
		}
	}
	return list
}

// buildRunner собирает исполнителя команд. Вынесено из main, чтобы проводку
// защит сброса DNS (свой резолвер, снимок «до», сброс кеша проверки) можно было
// проверить тестом: удалённое поле иначе компилируется и молчит.
func buildRunner(cfg *agent.Config, configPath string, awgClient *awgmgr.Client, opkg *actions.OpkgRunner,
	forceRecheck func(context.Context) error, singleChecks []checks.Check, multiChecks []checks.MultiCheck) *actions.Runner {
	return &actions.Runner{
		AwgClient:            awgClient,
		ForceRecheck:         forceRecheck,
		Opkg:                 opkg,
		Exec:                 actions.DefaultExec,
		RCI:                  actions.DefaultRCI,
		AllowRouterReboot:    cfg.Maintenance.AllowRouterReboot,
		AllowFirmwareInstall: cfg.Maintenance.AllowFirmwareInstall,
		ConfigPath:           configPath,
		DNSWatchdogStatePath: cfg.State.DNSWatchdogStatePath(),
		BackendURL:           cfg.Backend.URL,
		Version:              Version,
		OwnResolverEndpoint:  cfg.DNSWatchdog.Endpoint,
		DNSChanged:           dnsChangedHook(singleChecks, multiChecks),
		FirmwareSiteGroups:   func() int { return int(firmwareSiteGroups.Load()) },
		FirmwareSiteRules:    getFirmwareSiteRules,
		// v0.57: сброс DNS пробует эталон той же пробой, что сторож DNS.
		DNSProbe: dnswatch.ProbeLine,
		DNSPostcheck: func(ctx context.Context, domain string) error {
			_, err := resolveVia(ctx, "127.0.0.1", strings.TrimSuffix(domain, ".")+".")
			return err
		},
		DNSConfigLock: &dnsConfigLock,
	}
}

// dnsChangedHook -- что сделать после настоящего сброса DNS: отпустить кеш
// проверок раздельного DNS (dns_split) и русских серверов имён (dns_ru),
// чтобы следующий отчёт рассказал о новых настройках.
func dnsChangedHook(list []checks.Check, multi []checks.MultiCheck) func() {
	var fns []func()
	fns = append(fns, activeDNSCache.Invalidate)
	for _, c := range list {
		if split, ok := c.(*checks.DNSSplit); ok {
			fns = append(fns, split.Invalidate)
		}
	}
	for _, c := range multi {
		if ru, ok := c.(*checks.DNSRu); ok {
			fns = append(fns, ru.Invalidate)
		}
	}
	if len(fns) == 0 {
		return nil
	}
	return func() {
		for _, fn := range fns {
			fn()
		}
	}
}

// buildDNSRuCheck собирает проверку серверов имён русских сайтов. Роль
// апстрима (ру или нет) и имя пробы по зоне -- из эталона dnsref; проба -- та
// же сборка, что у проверки dns; заграничное имя, под которым строится
// вопрос «роутер вообще резолвит», -- то же, что у dns.
func buildDNSRuCheck(cfg *agent.Config, awgClient *awgmgr.Client) *checks.DNSRu {
	return &checks.DNSRu{
		Endpoints: readCachedDNSEndpoints,
		Engine: func(ctx context.Context) checks.DNSEngineInfo {
			_, eng, _ := activeDNSCache.get(ctx)
			return eng
		},
		// Без журнала: о недоступной карте интерфейсов в том же отчёте уже
		// пишет проверка dns -- одной строки в журнале на отчёт достаточно.
		PrepareProbe:    dnsProbeBase(awgClient, nil).PrepareProbe,
		LocalProbe:      checks.PlainAProbe(3 * time.Second),
		ForeignName:     cfg.Checks.DNS.TestDomain,
		StatePath:       cfg.State.DNSRuStatePath(),
		PerProbeTimeout: 3 * time.Second,
		ConfigInterval:  dnsSplitInterval,
	}
}

// dnsSplitInterval -- как часто пересчитывать вердикт раздельного DNS. Агент
// отчитывается куда чаще, и десяток запросов в минуту на роутер был бы новым
// постоянным фоном по всему парку.
const dnsSplitInterval = 10 * time.Minute

// buildDNSSplitCheck собирает читающую проверку раздельного DNS целиком из
// эталона dnsref. Зоны читаются из настроек роутера, а не сравнением ответов
// резолверов: те отдают на русские сайты одинаковые адреса.
func buildDNSSplitCheck(awgClient *awgmgr.Client) *checks.DNSSplit {
	return &checks.DNSSplit{
		Zones:      dnsref.RUZones(),
		YandexHost: dnsref.YandexDoTHost(),
		Canary:     dnsref.RUCanary(),
		Endpoints:  readCachedDNSEndpoints,
		Engine: func(ctx context.Context) checks.DNSEngineInfo {
			_, eng, _ := activeDNSCache.get(ctx)
			return eng
		},
		Resolve: resolveVia,
		RouteLookup: dnsSplitRouteLookup(func(ctx context.Context, host string) (string, error) {
			return actions.RouteLookupWithFirmware(ctx, awgClient, host, int(firmwareSiteGroups.Load()), getFirmwareSiteRules())
		}),
		PerProbeTimeout: 2 * time.Second,
		MinInterval:     dnsSplitInterval,
	}
}

// firmwareSiteGroups -- число собственных списков сайтов прошивки по
// последнему чтению running-config. Своего чтения у него нет: значение
// записывает то же чтение, что кормит проверки DNS.
var (
	firmwareSiteGroups atomic.Int64
	firmwareSiteRules  atomic.Pointer[[]keenetic.FirmwareSiteRule]
	lastDNSEngine      atomic.Pointer[checks.DNSEngineInfo]
)

func init() {
	firmwareSiteGroups.Store(-1) // No successful running-config read yet.
}

func setFirmwareSiteRules(rules []keenetic.FirmwareSiteRule) {
	if rules == nil {
		firmwareSiteRules.Store(nil)
		return
	}
	copyRules := append([]keenetic.FirmwareSiteRule(nil), rules...)
	firmwareSiteRules.Store(&copyRules)
}

func getFirmwareSiteRules() []keenetic.FirmwareSiteRule {
	p := firmwareSiteRules.Load()
	if p == nil {
		return nil
	}
	return *p
}

// noteRunningConfig запоминает признак списков прошивки и правила object-group fqdn
// из уже прочитанного конфига.
func noteRunningConfig(rc string) {
	firmwareSiteGroups.Store(int64(keenetic.CountFQDNGroups(rc)))
	rules := keenetic.ParseFirmwareSiteRules(rc)
	if rules == nil {
		rules = []keenetic.FirmwareSiteRule{}
	}
	setFirmwareSiteRules(rules)
}

const runningConfigCacheTTL = 5 * time.Second

type runningConfigSnap struct {
	eps []keenetic.DNSEndpoint
	eng checks.DNSEngineInfo
	err error
	at  time.Time
}

type runningConfigCall struct {
	done chan struct{}
	snap runningConfigSnap
}

// runningConfigCache coalesces concurrent per-tick reads of `running-config`
// across dns, dns_ru, and dns_split so one tick invokes `ndmc` once and sees
// a coherent snapshot without racing on globals.
type runningConfigCache struct {
	mu       sync.Mutex
	ttl      time.Duration
	now      func() time.Time
	read     func(context.Context) ([]keenetic.DNSEndpoint, checks.DNSEngineInfo, error)
	gen      uint64
	hasSnap  bool
	snap     runningConfigSnap
	inFlight *runningConfigCall
}

func newRunningConfigCache(ttl time.Duration, read func(context.Context) ([]keenetic.DNSEndpoint, checks.DNSEngineInfo, error)) *runningConfigCache {
	return &runningConfigCache{
		ttl:  ttl,
		now:  time.Now,
		read: read,
	}
}

func (c *runningConfigCache) Invalidate() {
	c.mu.Lock()
	c.gen++
	c.hasSnap = false
	c.snap = runningConfigSnap{}
	c.mu.Unlock()
}

func (c *runningConfigCache) get(ctx context.Context) ([]keenetic.DNSEndpoint, checks.DNSEngineInfo, error) {
	c.mu.Lock()
	if c.hasSnap && c.ttl > 0 && c.now().Sub(c.snap.at) < c.ttl {
		snap := c.snap
		c.mu.Unlock()
		return snap.eps, snap.eng, snap.err
	}
	if call := c.inFlight; call != nil {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.snap.eps, call.snap.eng, call.snap.err
		case <-ctx.Done():
			return nil, checks.DNSEngineInfo{Engine: "keenetic"}, ctx.Err()
		}
	}
	call := &runningConfigCall{done: make(chan struct{})}
	c.inFlight = call
	startGen := c.gen
	c.mu.Unlock()

	eps, eng, err := c.read(ctx)
	snap := runningConfigSnap{eps: eps, eng: eng, err: err, at: c.now()}
	call.snap = snap

	c.mu.Lock()
	if c.inFlight == call {
		c.inFlight = nil
	}
	if c.gen == startGen && ctx.Err() == nil {
		c.snap = snap
		c.hasSnap = true
	}
	c.mu.Unlock()
	close(call.done)
	return eps, eng, err
}

var activeDNSCache = newRunningConfigCache(runningConfigCacheTTL, func(ctx context.Context) ([]keenetic.DNSEndpoint, checks.DNSEngineInfo, error) {
	return readActiveDNSVia(ctx, checks.OSExec{}, hrdns.NewDefault())
})

func readCachedDNSEndpoints(ctx context.Context) ([]keenetic.DNSEndpoint, error) {
	eps, _, err := activeDNSCache.get(ctx)
	return eps, err
}

// readDNSEndpointsVia -- то же чтение через заданный запуск команд. Сбой
// чтения сбрасывает признак списков прошивки в «неизвестно»: число из прошлого
// удачного чтения выдавалось бы за нынешнее (ревью v0.56, I2).
func readDNSEndpointsVia(ctx context.Context, r keenetic.CmdRunner) ([]keenetic.DNSEndpoint, error) {
	eps, _, err := readActiveDNSVia(ctx, r, hrdns.NewDefault())
	return eps, err
}

func readActiveDNSVia(ctx context.Context, r keenetic.CmdRunner, hd *hrdns.Detector) ([]keenetic.DNSEndpoint, checks.DNSEngineInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rc, err := keenetic.NDMC{Runner: r}.Show(ctx, "running-config")
	if err != nil {
		firmwareSiteGroups.Store(-1)
		setFirmwareSiteRules(nil)
		var prev checks.DNSEngineInfo
		if cur := lastDNSEngine.Load(); cur != nil {
			prev = *cur
			prev.Groups = nil
		}
		return nil, prev, err
	}
	noteRunningConfig(rc)
	if keenetic.HasOpkgDNSOverride(rc) {
		if hd == nil {
			hd = hrdns.NewDefault()
		}
		st := hd.Status()
		if st.Installed || st.Running || st.ConfigExists {
			parsed, parseErr := hd.ParseConfig()
			eng := checks.DNSEngineInfo{
				Engine:       "hrdns",
				HRDNSRunning: st.Running,
				Groups:       parsed.Groups,
				Warnings:     parsed.Warnings,
			}
			lastDNSEngine.Store(&eng)
			if parseErr != nil {
				return nil, eng, parseErr
			}
			return append([]keenetic.DNSEndpoint(nil), parsed.Endpoints...), eng, nil
		}
		eng := checks.DNSEngineInfo{Engine: "override_other"}
		lastDNSEngine.Store(&eng)
		// opkg dns-override активен: Keenetic dns-proxy обходится, поэтому
		// возвращать его upstreams как активные неверно.
		return nil, eng, nil
	}
	eng := checks.DNSEngineInfo{Engine: "keenetic"}
	lastDNSEngine.Store(&eng)
	return keenetic.ParseDNSEndpoints(rc), eng, nil
}

// dnsSplitRouteLookup превращает JSON-ответ route_lookup в структуру. Второго
// инструмента маршрута не заводим: спрашиваем тот же, что и кнопка
// «Куда пойдёт сайт».
func dnsSplitRouteLookup(raw func(ctx context.Context, host string) (string, error)) func(context.Context, string) (wire.RouteLookupResult, error) {
	return func(ctx context.Context, host string) (wire.RouteLookupResult, error) {
		out, err := raw(ctx, host)
		if err != nil {
			return wire.RouteLookupResult{}, err
		}
		var res wire.RouteLookupResult
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			return wire.RouteLookupResult{}, err
		}
		return res, nil
	}
}

// resolveVia спрашивает имя у конкретного DNS-сервера обычным запросом.
func resolveVia(ctx context.Context, server, name string) ([]string, error) {
	addr := dnsServerAddr(server)
	r := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	}
	return r.LookupHost(ctx, name)
}

// dnsServerAddr дописывает 53-й порт туда, где его нет.
func dnsServerAddr(server string) string {
	if _, _, err := net.SplitHostPort(server); err == nil {
		return server
	}
	return net.JoinHostPort(server, "53")
}

func buildDNSCheck(cfg *agent.Config, awgClient *awgmgr.Client, logger *slog.Logger) checks.Check {
	dc := cfg.Checks.DNS

	var endpoints []keenetic.DNSEndpoint
	var endpointProvider func(context.Context) ([]keenetic.DNSEndpoint, error)

	for _, ec := range dc.Endpoints {
		ep := keenetic.DNSEndpoint{
			Type:     ec.Type,
			Host:     ec.Host,
			Port:     ec.Port,
			URL:      ec.URL,
			NDMSName: ec.NDMSName,
		}
		if ep.Port == 0 {
			switch ep.Type {
			case "plain":
				ep.Port = 53
			case "dot":
				ep.Port = 853
			}
		}
		endpoints = append(endpoints, ep)
	}

	c := dnsProbeBase(awgClient, logger)
	if dc.AutoDiscover {
		endpointProvider = func(ctx context.Context) ([]keenetic.DNSEndpoint, error) {
			eps, _, err := activeDNSCache.get(ctx)
			if err != nil && logger != nil {
				logger.Warn("dns auto-discover skipped", "err", err)
			}
			return eps, err
		}
		c.EngineProvider = func(ctx context.Context) checks.DNSEngineInfo {
			_, eng, _ := activeDNSCache.get(ctx)
			return eng
		}
	}
	c.Endpoints = endpoints
	c.EndpointProvider = endpointProvider
	c.TestDomain = dc.TestDomain
	c.FailThreshold = dc.FailThreshold
	c.RKNTestDomains = dc.RKNTestDomains
	return c
}

// dnsProbeBase -- как пробуется апстрим: транспорты, таймауты и привязка
// plain-, DoT- и DoH-апстримов к интерфейсу VPN-туннеля. Одна сборка на проверки dns и
// dns_ru -- иначе одна и та же строка настроек пробовалась бы разными путями.
func dnsProbeBase(awgClient *awgmgr.Client, logger *slog.Logger) checks.DNS {
	return checks.DNS{
		IfaceDialFn:     checks.IfaceDialer,
		IfaceExists:     func(iface string) bool { _, err := net.InterfaceByName(iface); return err == nil },
		HTTPClient:      &http.Client{Timeout: 5 * time.Second},
		PerProbeTimeout: 3 * time.Second,
		IfaceMapProvider: func(ctx context.Context) (map[string]string, error) {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			ifaceMap, err := fetchIfaceMap(ctx, awgClient)
			if err != nil {
				if logger != nil {
					logger.Warn("iface map unavailable; plain DNS will use default routing", "err", err)
				}
				return nil, err
			}
			return ifaceMap, nil
		},
	}
}

func fetchIfaceMap(ctx context.Context, awgClient *awgmgr.Client) (map[string]string, error) {
	ta, err := awgClient.TunnelsAll(ctx)
	if err != nil {
		return nil, err
	}
	m := make(map[string]string, len(ta.Tunnels))
	for _, t := range ta.Tunnels {
		if t.InterfaceName == "" || !dnsIfaceMapTunnelUsable(t) {
			continue
		}
		m[t.InterfaceName] = t.InterfaceName
		if t.NDMSName != "" {
			m[t.NDMSName] = t.InterfaceName
		}
	}
	return m, nil
}

func dnsIfaceMapTunnelUsable(t awgmgr.Tunnel) bool {
	if !t.Enabled {
		return false
	}
	status := strings.ToLower(strings.TrimSpace(t.Status))
	if status == "" {
		status = strings.ToLower(strings.TrimSpace(t.State))
	}
	return status == "" || status == "running" || status == "connected"
}

// pickDefaultRouteIface returns the linux iface name (e.g. "nwg1") of the
// tunnel marked defaultRoute=true. Empty when no such tunnel exists or
// awg-manager is unreachable — caller is expected to fall back to the
// system default route.
func pickDefaultRouteIface(ctx context.Context, c *awgmgr.Client, logger *slog.Logger) (string, error) {
	if c == nil {
		return "", nil
	}
	ta, err := c.TunnelsAll(ctx)
	if err != nil {
		if logger != nil {
			logger.Warn("external_reach: cannot pick default-route iface", "err", err)
		}
		return "", err
	}
	// Prefer the tunnel awg-manager actually routes default traffic through
	// (settings.download.routeTag). Several tunnels can each report
	// defaultRoute=true, but only one is the live egress; binding external_reach
	// to the first-listed default would probe the wrong tunnel and give a false
	// reachability signal. Best-effort: on Settings error keep the legacy
	// first-defaultRoute heuristic.
	activeID := ""
	if s, serr := c.Settings(ctx); serr == nil {
		activeID = s.ActiveDefaultTunnelID()
	}
	if activeID != "" {
		for _, t := range ta.Tunnels {
			if t.ID == activeID && t.Enabled && t.InterfaceName != "" {
				return t.InterfaceName, nil
			}
		}
	}
	for _, t := range ta.Tunnels {
		if t.DefaultRoute && t.Enabled && t.InterfaceName != "" {
			return t.InterfaceName, nil
		}
	}
	return "", nil
}

var externalReachHTTPClientForIface = func(iface string) *http.Client {
	return &http.Client{
		Timeout: 6 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext:       checks.IfaceDialer(iface).DialContext,
		},
	}
}

type defaultRouteExternalReachCheck struct {
	targets       []checks.ExternalReachTarget
	failThreshold int
	awgClient     *awgmgr.Client
	logger        *slog.Logger
}

func (c defaultRouteExternalReachCheck) Name() string { return "external_reach" }

func (c defaultRouteExternalReachCheck) Run(ctx context.Context, deps checks.Deps) wire.Check {
	start := time.Now()
	// When the sing-box router is the active routing method (e.g. client-c:
	// singboxRouter.enabled + deviceMode "all"), awg-manager routes per sing-box's
	// own policy using the tunnels as outbounds, and download.routeTag is "direct".
	// A single iface-bound (or WAN-direct) probe from the router cannot replicate
	// that per-destination routing, so it gives a misleading signal — which showed
	// up as a false "external services unreachable" HARD. Report OK with a note
	// that routing is sing-box-managed instead of probing.
	if c.awgClient != nil {
		sbCtx, sbCancel := context.WithTimeout(ctx, 5*time.Second)
		sb, err := c.awgClient.EffectiveSingboxRouter(sbCtx)
		sbCancel()
		if err == nil && sb != nil && sb.Active {
			if c.logger != nil {
				c.logger.Info("external_reach: sing-box router active — skipping router-side probe", "device_mode", sb.DeviceMode)
			}
			return checks.OK("external_reach", start, map[string]any{
				"skipped":     true,
				"reason":      "singbox_router_active",
				"routing_via": "singbox",
				"device_mode": sb.DeviceMode,
			})
		}
		arCtx, arCancel := context.WithTimeout(ctx, 5*time.Second)
		ar, arErr := c.awgClient.AWGMRouteStatus(arCtx)
		arCancel()
		if arErr == nil && ar != nil && ar.IsActive() {
			if c.logger != nil {
				c.logger.Info("external_reach: awgm-route active — skipping router-side probe", "mode", ar.Mode)
			}
			return checks.OK("external_reach", start, map[string]any{
				"skipped":     true,
				"reason":      "awgm_route_active",
				"routing_via": "awgm_route",
				"mode":        ar.Mode,
			})
		}
	}
	pickCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	viaIface, pickErr := pickDefaultRouteIface(pickCtx, c.awgClient, c.logger)
	cancel()
	if pickErr != nil {
		return checks.Unverified("external_reach", start, "awg-manager unavailable; cannot pick default-route interface", map[string]any{
			"reason": "awgm_unavailable",
			"error":  pickErr.Error(),
		})
	}
	if viaIface == "" {
		if c.logger != nil {
			c.logger.Warn("external_reach: no defaultRoute tunnel found")
		}
		return checks.ExternalReachCheck{
			Targets:         c.targets,
			FailThreshold:   c.failThreshold,
			PerProbeTimeout: 5 * time.Second,
			ConfigReason:    "no_default_route_tunnel",
			ConfigError:     "no enabled defaultRoute tunnel found in awg-manager; external_reach is configured to bind to a tunnel and will not probe through system WAN",
		}.Run(ctx, deps)
	}
	if c.logger != nil {
		c.logger.Info("external_reach iface-bound", "iface", viaIface, "targets", len(c.targets))
	}
	return checks.ExternalReachCheck{
		Targets:         c.targets,
		FailThreshold:   c.failThreshold,
		HTTPClient:      externalReachHTTPClientForIface(viaIface),
		PerProbeTimeout: 5 * time.Second,
		ViaInterface:    viaIface,
	}.Run(ctx, deps)
}

func buildExternalReachCheck(cfg *agent.Config, awgClient *awgmgr.Client, logger *slog.Logger) checks.Check {
	pc := cfg.ExternalReach
	if len(pc.Targets) == 0 {
		logger.Warn("external_reach enabled but no targets — skipping")
		return nil
	}

	targets := make([]checks.ExternalReachTarget, 0, len(pc.Targets))
	for _, t := range pc.Targets {
		targets = append(targets, checks.ExternalReachTarget{Name: t.Name, URL: t.URL})
	}

	httpc := &http.Client{Timeout: 6 * time.Second}
	if pc.BindToDefault {
		return defaultRouteExternalReachCheck{
			targets:       targets,
			failThreshold: pc.FailThreshold,
			awgClient:     awgClient,
			logger:        logger,
		}
	}

	return checks.ExternalReachCheck{
		Targets:         targets,
		FailThreshold:   pc.FailThreshold,
		HTTPClient:      httpc,
		PerProbeTimeout: 5 * time.Second,
	}
}
