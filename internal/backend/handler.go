package backend

import (
	"context"
	"encoding/json"
	"errors"
	"expvar"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/Jkaotlic/wg-monitor/internal/backend/alerts"
	cmdpkg "github.com/Jkaotlic/wg-monitor/internal/backend/cmd"
	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/internal/backend/heartbeat"
	"github.com/Jkaotlic/wg-monitor/internal/backend/linkrepair"
	"github.com/Jkaotlic/wg-monitor/internal/backend/notify"
	"github.com/Jkaotlic/wg-monitor/internal/backend/provision"
	"github.com/Jkaotlic/wg-monitor/internal/backend/replace"
	"github.com/Jkaotlic/wg-monitor/internal/backend/revive"
	"github.com/Jkaotlic/wg-monitor/internal/backend/state"
	"github.com/Jkaotlic/wg-monitor/internal/backend/tg"
	"github.com/Jkaotlic/wg-monitor/internal/backend/upstream"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

const (
	maxReportBytes = 64 * 1024
	maxResultBytes = 1024 * 1024
	// Долгое ожидание обязано укладываться под обрыв облачного релея KeenDNS
	// (15 с): иначе пустой ответ 204 до агента не доходит, каждый простой
	// считается ошибкой, а неотправленные результаты не переотправляются --
	// агент делает это только после 204. Агент просит 30 с, сервер держит 12.
	defaultCmdWait      = 12 * time.Second
	maxCmdWait          = 12 * time.Second
	maxReportFutureSkew = 2 * time.Minute
)

// Version is set by main.Version via SetVersion at startup so /healthz can
// surface it without circular import. Defaults to "unknown" if unset.
var serverVersion = "unknown"

// SetVersion is called from main with the build version string.
func SetVersion(v string) { serverVersion = v }

// errCode → HTTP status mapping for writeJSONError. Codes are wire-stable
// (see pkg/wire/errors.md once we ship one); HTTP status follows API-03.
const (
	errCodeBadJSON       = "bad_json"
	errCodeIDRequired    = "id_required"
	errCodeStatusReq     = "status_required"
	errCodeBodyTooLarge  = "body_too_large"
	errCodeMethodNotAll  = "method_not_allowed"
	errCodeInvalidWait   = "invalid_wait"
	errCodeUnsupportedCT = "unsupported_content_type"
	errCodeInvalidReport = "invalid_report"
	errCodeInternal      = "internal"
)

// writeJSONError emits {code,message} JSON with the given HTTP status. Used by
// /v1/* endpoints (API-02). /healthz keeps text/plain for k8s-style probes.
func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}{Code: code, Message: message})
}

// requireJSONContentType enforces application/json (or empty) on POST bodies
// (API-08). Empty Content-Type stays accepted for backward compat with old
// agents that didn't set the header. Returns true on success.
func requireJSONContentType(w http.ResponseWriter, r *http.Request) bool {
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		return true
	}
	// Strip parameters (`application/json; charset=utf-8`).
	if i := indexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	ct = trimSpace(ct)
	if ct != "application/json" {
		writeJSONError(w, http.StatusUnsupportedMediaType, errCodeUnsupportedCT,
			"expected application/json")
		return false
	}
	return true
}

// normaliseDetailsJSON canonicalises a check's details map for storage. nil
// or empty map → empty string (NULL-equivalent semantically; cheaper to scan
// than `"null"` literal). DB-13: previously `json.Marshal(nil)` produced the
// literal string `"null"` which downstream readers had to special-case.
func normaliseDetailsJSON(details map[string]any) string {
	if len(details) == 0 {
		return ""
	}
	b, err := json.Marshal(details)
	if err != nil || string(b) == "null" {
		return ""
	}
	return string(b)
}

func normaliseReportTimestamp(ts, receivedAt time.Time) time.Time {
	now := receivedAt.UTC()
	if ts.IsZero() {
		return now
	}
	ts = ts.UTC()
	if ts.After(now.Add(maxReportFutureSkew)) {
		return now
	}
	return ts
}

func reportFreshForUser(user *db.User, ts time.Time) bool {
	if user == nil || user.LastSeenAt == nil {
		return true
	}
	return !ts.UTC().Before(user.LastSeenAt.UTC())
}

func canonicalizeReportedChecks(checks []wire.Check) (string, bool) {
	seen := make(map[string]struct{}, len(checks))
	for i := range checks {
		name := strings.TrimSpace(checks[i].Name)
		status := strings.ToLower(strings.TrimSpace(checks[i].Status))
		checks[i].Name = name
		checks[i].Status = status
		switch {
		case name == "":
			return "check name required", false
		case len(name) > 128:
			return "check name too long", false
		case strings.ContainsAny(name, " \t\r\n"):
			return "check name must not contain whitespace", false
		case status == "unknown":
			// Защита на всякий случай: «не смог проверить» по контракту
			// v0.46 -- ok с details.unverified. Прямой "unknown" не роняет
			// весь отчёт (и heartbeat с ним), а приводится к той же форме.
			checks[i].Status = "ok"
			if checks[i].Details == nil {
				checks[i].Details = map[string]any{}
			}
			checks[i].Details["unverified"] = true
		case status != "ok" && status != "fail":
			return "check status must be ok or fail", false
		}
		if _, ok := seen[name]; ok {
			return "duplicate check name", false
		}
		seen[name] = struct{}{}
	}
	return "", true
}

func mobileWakeAfter(d Deps) time.Duration {
	if d.MobileWakeAfter > 0 {
		return d.MobileWakeAfter
	}
	return 5 * time.Minute
}

// offlineAlertOpen -- по роутеру открыта тревога «не на связи»
// (agent_heartbeat в hard). Ошибка чтения -- «нет»: лишняя карточка лучше
// пропавшей.
func offlineAlertOpen(d Deps, uid int64) bool {
	if d.DB == nil {
		return false
	}
	st, err := d.DB.State().Get(uid, "agent_heartbeat")
	return err == nil && st.CurrentStatus == "hard"
}

func shouldNotifyMobileWake(user *db.User, ts time.Time, threshold time.Duration) bool {
	if user == nil || !user.IsMobile() {
		return false
	}
	if user.LastSeenAt == nil {
		return false
	}
	last := user.LastSeenAt.UTC()
	ts = ts.UTC()
	return ts.After(last) && ts.Sub(last) >= threshold
}

// relayParent returns the parent context for cmdResultHandler relay goroutines:
// d.ShutdownCtx if wired, else context.Background. Wired path lets srv.Shutdown
// signal in-flight TG sends instead of letting them outlive the server.
func relayParent(d Deps) context.Context {
	if d.ShutdownCtx != nil {
		return d.ShutdownCtx
	}
	return context.Background()
}

// relayConcurrencyLimit bounds the fire-and-forget TG relay goroutines spawned
// from the /v1/report and /v1/cmd/result hot paths. Without a bound, a
// fleet-wide resume storm (VPN server restart → every agent resumes at once)
// spawns one goroutine per agent, each holding a TG call up to 10s; TG then
// 429s and the goroutines pile up, potentially outliving Shutdown (BE-02).
const relayConcurrencyLimit = 32

// relaySem is a process-wide semaphore for relay goroutines. Package-level so it
// is shared across the by-value Deps copies every handler receives.
var relaySem = make(chan struct{}, relayConcurrencyLimit)

// relayWG считает все фоновые уведомления и доставки тревог -- и те, что
// ушли на месте при полном пуле: они тоже пишут в базу (отметки доставки),
// и остановка бэкенда ждёт их до d.Close() (WaitRelayDrain).
var relayWG sync.WaitGroup

// relayDrain -- идёт ли слив (WaitRelayDrain). Add у WaitGroup параллельно с
// Wait запрещён (паника «Add called concurrently with Wait»), а обработчик,
// переживший srv.Shutdown (5 с), может запустить доставку посреди слива.
// Поэтому учёт (relayTrack) и подъём флага -- под одним мьютексом: после
// подъёма Add не вызывается. Во время слива тревога доставляется без учёта
// (её всё равно ждать некому, а бросить -- потерять), прочие уведомления и
// старт автопочинки бросаются.
var relayDrain struct {
	mu       sync.Mutex
	draining bool
}

// relayTrack учитывает фоновую задачу в relayWG; false -- идёт слив, задача
// не учтена (relayWG.Done для неё звать нельзя).
func relayTrack() bool {
	relayDrain.mu.Lock()
	defer relayDrain.mu.Unlock()
	if relayDrain.draining {
		return false
	}
	relayWG.Add(1)
	return true
}

// relayDraining -- идёт слив: новые уведомления и автопочинку не начинаем.
func relayDraining() bool {
	relayDrain.mu.Lock()
	defer relayDrain.mu.Unlock()
	return relayDrain.draining
}

// spawnRelay runs fn in a bounded background goroutine parented to the relay
// (shutdown) context with a 10s timeout. When the relay pool is saturated the
// notification is dropped (and logged) instead of spawning an unbounded
// goroutine — best-effort TG notices are the right thing to shed under a storm.
func spawnRelay(d Deps, label string, fn func(ctx context.Context)) {
	spawnRelayTimeout(d, label, 10*time.Second, fn)
}

// spawnRelayTimeout is spawnRelay with a caller-chosen timeout, sharing the
// same bounded relaySem pool. The /v1/cmd/result notifier relays (bulk,
// routes, maint, pingcheck, opkg, default TG — C4) use a longer 30s budget
// than the /v1/report wake/deploy relays because they can carry larger
// rendered payloads (fleet-batch edits, opkg output); this preserves each
// site's already-tuned timeout while still bounding total relay concurrency
// through the one shared pool, so a fleet-wide resume/bulk-result storm
// can't spawn unbounded TG-calling goroutines (BE-02/C4).
func spawnRelayTimeout(d Deps, label string, timeout time.Duration, fn func(ctx context.Context)) {
	if !relayTrack() {
		d.Logger.Warn("backend stopping; dropping background notify", "label", label)
		return
	}
	select {
	case relaySem <- struct{}{}:
	default:
		relayWG.Done()
		d.Logger.Warn("relay pool saturated; dropping background notify", "label", label, "limit", relayConcurrencyLimit)
		return
	}
	goRelay(d, timeout, fn)
}

// spawnAlertDelivery -- доставка тревоги из /v1/report (FRESH-04): отчёт
// отвечает агенту, не дожидаясь Telegram. Доставки одной пары (роутер,
// проверка) идут строго по очереди (alerts.EnqueueDelivery, общая с обходом
// напоминаний). В отличие от прочих уведомлений тревогу при занятом пуле не
// бросаем: отметка last_alert_at уже стоит, и брошенная тревога пришла бы
// лишь напоминанием через 6 часов. Пути:
//
//   - есть место в пуле relay -- фоновая горутина: ждёт предыдущую доставку
//     проверки, затем свой срок alertDeliveryTimeout (30 с);
//   - пул полон -- такая же фоновая горутина без места в пуле, пока их
//     меньше alertSlotlessLimit (общий потолок на процесс): ответ на отчёт
//     не ждёт Telegram, а горутины не растут без предела даже у флапающей
//     проверки;
//   - выше потолка -- доставка на месте тем же порядком: ожидание
//     предыдущей по проверке (до остановки бэкенда), затем свой срок
//     alertDeliveryTimeout; отчёт ждёт, но тревога не теряется;
//   - идёт слив (WaitRelayDrain) -- любой из путей выше, но без учёта в
//     relayWG: Add параллельно с Wait запрещён, а бросить тревогу -- потерять.
func spawnAlertDelivery(d Deps, label string, userID int64, checkName string, fn func(ctx context.Context)) {
	// Очередь общая с обходом напоминаний (alerts.EnqueueDelivery).
	prev, release := alerts.EnqueueDelivery(userID, checkName)
	// background: доставка в своей горутине ждёт предыдущую той же пары
	// (роутер, проверка) и только потом отсчитывает свой срок (30 с):
	// зависший Telegram держит каждый шаг не дольше его срока, вся цепочка
	// конечна. Остановка бэкенда ожидание прерывает.
	background := func() {
		defer release()
		if prev != nil {
			select {
			case <-prev:
			case <-relayParent(d).Done():
			}
		}
		ctx, cancel := context.WithTimeout(relayParent(d), alertDeliveryTimeout)
		defer cancel()
		fn(ctx)
	}
	tracked := relayTrack() // слив уже идёт -- доставка без учёта
	untrack := func() {
		if tracked {
			relayWG.Done()
		}
	}
	select {
	case relaySem <- struct{}{}:
		go func() {
			defer untrack()
			defer func() { <-relaySem }()
			background()
		}()
		return
	default:
	}
	// Пул полон -- в фон без места в пуле, пока таких меньше потолка: ответ
	// на отчёт не ждёт Telegram, а число горутин ограничено при любой
	// длине цепочки по проверке.
	if alertSlotless.Add(1) <= alertSlotlessLimit {
		d.Logger.Warn("relay pool saturated; delivering alert in background without a slot", "label", label, "limit", relayConcurrencyLimit)
		go func() {
			defer untrack()
			defer alertSlotless.Add(-1)
			background()
		}()
		return
	}
	alertSlotless.Add(-1)
	// Выше потолка -- на месте: отчёт подождёт, тревога дойдёт. Та же
	// логика, что в фоне: предыдущую доставку проверки ждём до остановки
	// бэкенда, а свой срок alertDeliveryTimeout отсчитываем после неё --
	// общий срок на оба шага долгая предыдущая съела бы, и тревога ушла бы
	// с истёкшим контекстом (потерялась).
	d.Logger.Warn("relay pool and slotless alert cap saturated; delivering alert inline", "label", label, "limit", relayConcurrencyLimit, "slotless_limit", alertSlotlessLimit)
	defer untrack()
	background()
}

// alertQueueLen -- сколько очередей доставки не закончено (для тестов).
func alertQueueLen() int { return alerts.DeliveryQueueLen() }

// WaitRelayDrain ждёт конца всех фоновых уведомлений и доставок тревог,
// включая ушедшие на месте при полном пуле: они пишут в базу (отметки
// доставки), поэтому остановка бэкенда ждёт их до d.Close(). Без
// ограничения по времени -- его ставит вызывающий; контекст доставок к
// этому моменту уже отменён, так что они заканчиваются быстро.
//
// На время ожидания поднят флаг слива (relayDrain): поздние задачи в
// relayWG не попадают, и Add не идёт параллельно с Wait. После Wait флаг
// снимается -- WaitGroup снова можно использовать (тесты зовут слив не раз).
func WaitRelayDrain() {
	relayDrain.mu.Lock()
	relayDrain.draining = true
	relayDrain.mu.Unlock()
	relayWG.Wait()
	relayDrain.mu.Lock()
	relayDrain.draining = false
	relayDrain.mu.Unlock()
}

// alertSlotlessLimit -- потолок фоновых доставок тревог без места в пуле
// relay (пул полон): выше него доставка идёт на месте, чтобы горутины не
// росли без предела при шторме или флапающей проверке.
const alertSlotlessLimit = 32

// alertSlotless -- сколько таких доставок сейчас идёт.
var alertSlotless atomic.Int32

// alertDeliveryTimeout -- бюджет доставки одной тревоги: рассылка с
// повторами (sendWithRetry пережидает retry_after при 429). Переменная --
// тесты сокращают.
var alertDeliveryTimeout = 30 * time.Second

// goRelay запускает fn с местом в relaySem, уже занятым вызывающим.
// Учёт в relayWG (relayTrack) уже сделан вызывающим.
func goRelay(d Deps, timeout time.Duration, fn func(ctx context.Context)) {
	go func() {
		defer relayWG.Done()
		defer func() { <-relaySem }()
		ctx, cancel := context.WithTimeout(relayParent(d), timeout)
		defer cancel()
		fn(ctx)
	}()
}

// trimSpace + indexByte are tiny one-line helpers to avoid importing strings
// only for two calls — handler.go already pulls many deps. Using stdlib here
// would also be fine.
func indexByte(s string, c byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == c {
			return i
		}
	}
	return -1
}

func trimSpace(s string) string {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\t') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t') {
		s = s[:len(s)-1]
	}
	return s
}

type Dispatcher interface {
	Handle(ctx context.Context, userID int64, nickname, checkName string, tr state.Transition, check wire.Check) error
	// Apply -- синхронная часть Handle: запись автомата. Возвращает доставку
	// в Telegram (nil -- слать нечего); /v1/report запускает её в фоне,
	// чтобы агент не ждал рассылки с повторами (FRESH-04).
	Apply(userID int64, nickname, checkName string, tr state.Transition, check wire.Check) (deliver func(ctx context.Context) error, err error)
}

// Resumer is a back-edge from /v1/report into the heartbeat watcher.
// When an agent reports Resumed=true (just rejoined after a gap), the
// watcher needs to know so it can suppress a spurious OFFLINE alert
// during the resume-grace window. Implemented by *heartbeat.Watcher;
// tests can pass nil.
type Resumer interface {
	MarkResumed(userID int64)
}

// UnstickNotifier -- беззвучное «линия зависла — вывел» владельцу (v0.59).
// nil-safe.
type UnstickNotifier interface {
	SendUnstick(ctx context.Context, userID int64, nickname string, events []wire.UnstickEvent) error
}

// WakeNotifier is fired from /v1/report when an agent's Report carries
// Resumed=true AND the user is kind=mobile. It renders the adaptive 🚗
// card and posts to the router's TG-topic. nil-safe (handler skips).
type WakeNotifier interface {
	SendWake(ctx context.Context, userID int64, nickname string, checks []wire.Check) error
}

// DeployNotifier emits topic-level outcomes for backend/VPS-mediated agent
// updates that do not have an originating Telegram message to reply to.
type DeployNotifier interface {
	SendDeferredUpdate(ctx context.Context, userID int64, nickname, targetVersion, status, output string) error
}

// CommandSink is the subset of cmd.Queue used by the HTTP handlers.
// Decoupled so tests can swap in a fake.
type CommandSink interface {
	Dequeue(ctx context.Context, userID int64, holdTimeout time.Duration) (*wire.Command, bool)
	RecordResult(userID int64, result wire.CommandResult) error
	CommandByID(userID int64, cmdID string) (wire.Command, bool)
	Enqueue(userID int64, cmd wire.Command) error
	DropPending(userID int64, action string) []wire.Command
	AwaitResult(ctx context.Context, userID int64, id string, timeout time.Duration) (*wire.CommandResult, bool)
}

// MiniappTGClient is the narrow Telegram capability the mini-app alert-action
// handlers need for their best-effort sync of the original alert message:
// strip its inline keyboard and post a threaded breadcrumb reply. *tg.Client
// satisfies it.
type MiniappTGClient interface {
	EditMessageReplyMarkup(ctx context.Context, chatID, messageID int64, markup *tg.InlineKeyboardMarkup) error
	SendMessage(ctx context.Context, chatID int64, threadID *int64, text, parseMode string, replyTo *int64) (int64, error)
}

type Deps struct {
	Logger              *slog.Logger
	DB                  *db.DB
	Dispatcher          Dispatcher
	Resumer             Resumer
	CommandSink         CommandSink
	WakeNotifier        WakeNotifier    // nil-safe (handler skips if nil or user is static)
	UnstickNotifier     UnstickNotifier // nil-safe (handler skips)
	DeployNotifier      DeployNotifier  // nil-safe (handler skips deferred update notices)
	Thresholds          state.Thresholds
	AlertPolicy         AlertPolicy
	MobileFailThreshold int
	// ShutdownCtx, when non-nil, parents the relay goroutines spawned by
	// cmdResultHandler so SIGTERM cancels in-flight TG sends instead of letting
	// them outlive srv.Shutdown (BUG-15). Nil falls back to context.Background
	// for callers that don't wire it.
	ShutdownCtx context.Context
	// ReportRatePerSec / ReportBurst configure the per-token /v1/report rate
	// limit (API-06). Zero disables. Recommended: 0.2 r/s + burst 5 = "1 every
	// 5s sustained, burst of 5". /v1/cmd is naturally long-poll-bounded so we
	// limit only the write path.
	ReportRatePerSec        float64
	ReportBurst             int
	MobileWakeAfter         time.Duration
	MobileLifecycleDisabled bool
	// DashboardStaleAfter* controls operator-console online/sleeping/offline
	// labels. Zero uses heartbeat defaults: static 5m, mobile 30m.
	DashboardStaleAfterStatic time.Duration
	DashboardStaleAfterMobile time.Duration
	// WizardToken enables /v1/wizard/* endpoints when non-empty. Set from
	// cfg.Wizard.Token by main. Empty → endpoints not registered (fail-closed).
	WizardToken    string
	DashboardToken string
	// DistrustForwardedFor -- ключ лимита входа всегда RemoteAddr, заголовок
	// X-Forwarded-For не читается (config trust_forwarded_for: false).
	DistrustForwardedFor bool
	// ReleaseProxyLimiter -- лимит промахов кэша прокси релизов по адресу
	// (SEC-02): раздача без авторизации, и перебор старых тегов держал оба
	// слота занятыми. nil-safe: без лимитера поведение прежнее. NewMux
	// заполняет сам.
	ReleaseProxyLimiter *remoteRateLimiter
	// Replace -- движок замены конфига туннеля (мастер из шести шагов с
	// откатом, internal/backend/replace). nil-safe: без него экран отвечает
	// «не настроено», а не падает.
	Replace *replace.Deps

	// LinkRepair -- движок починки упавшей линии: увести на резерв,
	// перевыпустить конфиг мастером замены, вернуть линию на место.
	LinkRepair *linkrepair.Deps

	// StartLinkRepair -- как сторож зовёт починку. Отдельным полем, а не
	// прямым вызовом LinkRepair.Start: так проверяется, что нечинибельные
	// поломки движок не беспокоят вовсе.
	StartLinkRepair func(linkrepair.StartReq) (string, error)
	// VPNCabinet отдаёт мини-аппу кабинеты провайдеров (Amnezia Premium,
	// HideMy.name) и выпускает из них конфиги. nil-safe: без него экран
	// кабинетов отвечает «не настроено», а не падает.
	VPNCabinet VPNCabinet
	// VPNCabinetKeys -- ключи и коды кабинетов роутера для мини-аппа
	// (реализует callbacks.Router). nil -- маршруты кабинета отвечают 503.
	VPNCabinetKeys VPNCabinetKeys
	// SelfHosted -- свои VPN-серверы (selfhostedamnezia.Service). nil -- 503.
	SelfHosted SelfHostedVPS
	// Awg3Panels -- awg3-панели оператора на его VPS (awg3panel.Service,
	// цикл v0.49). nil -- маршруты /v1/miniapp/awg3panels отвечают 503.
	Awg3Panels Awg3Panels
	// MiniappDocs -- .conf документом в личку нажавшему (*tg.Client). nil -- 503.
	MiniappDocs MiniappDocSender
	// PeopleTG -- getChat для дотягивания имён в справочнике людей (v0.58,
	// *tg.Client). nil -- список отдаётся без дотягивания.
	PeopleTG MiniappPeopleTG
	// TelegramBotToken and TelegramAdminUserID enable /v1/miniapp/* endpoints
	// when TelegramBotToken is non-empty. Set from cfg.Telegram.BotToken and
	// cfg.Telegram.AdminUserID by main. Empty BotToken → endpoints not
	// registered (fail-closed, mirrors WizardToken/DashboardToken).
	TelegramBotToken      string
	TelegramAdminUserID   int64
	TelegramPrimaryChatID int64
	TelegramExtraChatIDs  []int64
	// MiniappTG lets the mini-app alert-action handlers strip buttons and post
	// a breadcrumb on the original Telegram alert (best-effort). Nil disables
	// the sync (the DB write still happens). Wired from the shared *tg.Client.
	MiniappTG MiniappTGClient
	// AlertMemory -- память тревог диспетчера: снятие кнопок из приложения
	// сообщается ей, чтобы нить починки не вернула их правкой (BOT-06). nil
	// -- не сообщать.
	AlertMemory notify.AlertMemory
	// MuteCutoffHour (0-23 MSK) is the "тихо до утра" cutoff used by the
	// mini-app mute endpoint, matching the callback MuteAction. Sourced from
	// the same cfg.State.MuteCutoffHour the bot uses.
	MuteCutoffHour    int
	BackendUpdatePath string
	// ReleaseCacheDir -- каталог дискового кэша бинарей выпуска (SEC-01):
	// проверенный по подписанным суммам бинарь отдаётся отсюда без слота
	// раздачи. Пусто -- без кэша, как раньше (через память и слот).
	ReleaseCacheDir string

	// Крючки тестов (nil в работе): подменить чтение роутера в приёме
	// отчёта (BUG-01) и вклиниться между чтением и записью правки карточки
	// (DEP-02). Полями, а не глобальными переменными: тест не трогает
	// общее состояние пакета.
	testReportUserByID    func(uid int64) (*db.User, error)
	testDashboardEditRead func()
	// testPeopleBackfill -- фоновое дотягивание имён справочника людей,
	// которого тест дожидается (wait). nil -- своё на каждый мукс.
	testPeopleBackfill *miniappPeopleBackfill
	PublicBaseURL      string
	// PublicIP is the backend's fleet-facing public IPv4 (config public_ip),
	// injected into the provisioning bootstrap as curl --resolve so a router
	// with broken DNS can still download the agent during repair. Empty → the
	// download resolves the host normally (unchanged behaviour).
	PublicIP string
	// AWGMRelayPath explicitly overrides the Python relay for provisioning and
	// repair. An empty path uses the relay embedded in this release.
	AWGMRelayPath string
	// HeartbeatStats отдаёт панели счётчики сторожа heartbeat. nil означает,
	// что сторож не подключён (тесты, урезанные сборки), и раздел в сводке
	// просто не появляется -- вместо нулей, которые читались бы как «сторож
	// мёртв».
	HeartbeatStats func() heartbeat.Stats
	// BackupStatus -- состояние ночного бэкапа из backup-status.json рядом с
	// базой. nil означает «не подключено»: поля backup в ответах нет. Файла
	// нет или он битый -- это не nil, а Known=false («состояние неизвестно»).
	BackupStatus *BackupStatusSource
	// Upstream -- кэш релизов апстрима (GitHub, TTL 12 ч). nil означает, что
	// сравнивать не с чем, и экран обязан сказать «проверка обновлений не
	// настроена», а не выглядеть как «всё актуально». Ходить в GitHub мимо
	// этого кэша нельзя: лимит анонимного API -- 60 запросов в час, а ошибка
	// кэшируется на 12 часов.
	Upstream *upstream.Cache
	// Provision holds the async router-provisioning engine's collaborators
	// (Store + BaseCtx + Relay + LastSeen + Now + Logger — see
	// internal/backend/provision.Deps). Zero value (nil Store) means the
	// engine is not wired: the provision-install/repair/poll handlers
	// respond 503 rather than dereferencing a nil Store, while the register
	// path (mint token + persist metadata) still works standalone, since it
	// never touches Store/Relay/Start at all. Constructed and populated in
	// cmd/backend/main.go, including BaseCtx = the process's own long-lived
	// context and a ticker driving Store.Sweep (see provision/job.go).
	Provision provision.Deps
	// Revive -- оживление агента на выключенном роутере (cycle 2б). nil --
	// функция выключена: нет revive.key_file или ключ не той длины; маршруты
	// мини-аппа отвечают revive_disabled. Методы безопасны на nil.
	Revive          *revive.Service
	EntwareRecovery *EntwareRecoveryService
	// ReviveOverride подменяет Revive для маршрутов мини-аппа: тесты и
	// песочница подставляют фейк без ключа шифрования и без воркера. В
	// проде пусто -- маршруты берут Revive.
	ReviveOverride ReviveAPI
	// CabinetSealWarning -- предупреждение про ключи кабинетов на диске
	// (SealCabinetStores на старте, v0.55 B1): лежат открытыми, нет ключа или
	// ключ не тот. Пусто -- всё в порядке. Уходит в строку «Бэкенд» сводки парка.
	CabinetSealWarning string
	// ReleaseChecksumsOverride подменяет проверенную подписью загрузку
	// checksums.txt для установки и переустановки агента. Только песочница и
	// тесты: у песочницы нет ни GitHub, ни роутера. cmd/backend это поле не
	// заполняет никогда -- сторожит TestBackendMainNeverOverridesReleaseChecksums.
	ReleaseChecksumsOverride func(ctx context.Context, base, version string) (map[string]string, error)
}

type AlertPolicy struct {
	NoisyFailThreshold     int
	NoisyRecoveryThreshold int
	// BypassLeakEnabled -- alerts.bypass_leak.enabled: ведёт ли автомат тревог
	// проверку bypass_leak и видят ли её экраны. Выключено (по умолчанию) --
	// строки пишутся, но молча (тихий режим, спека A v0.56).
	BypassLeakEnabled bool
}

func NewMux(d Deps) http.Handler {
	mux := http.NewServeMux()
	// /healthz: liveness only — process is up & accepting HTTP. Caddy uses
	// it for upstream health, no DB checks. JSON envelope so the deploy
	// wizard can `curl /healthz | jq .version` without SSH (API-12).
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(struct {
			Status  string `json:"status"`
			Version string `json:"version"`
		}{Status: "ok", Version: serverVersion})
	})
	// A reverse proxy can forward requests even when the backend listens
	// on loopback. Require operator credentials at the handler as well.
	if d.DashboardToken != "" {
		mux.Handle("GET /debug/vars", DashboardAuthMiddleware(d.DashboardToken, d.Logger)(expvar.Handler()))
	}
	// /readyz: deep health — DB ping + sanity checks. External monitoring
	// (smoke/doctor/cron) should use this. 503 means "process is up but
	// can't service requests" — restart, page operator, etc.
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if d.DB == nil {
			http.Error(w, "db not configured", http.StatusServiceUnavailable)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		// HealthCheck (a real table read), not just PingContext: a bare ping
		// returns OK on SQLite-corruption / disk-error classes where the
		// connection is alive but reads silently fail — the exact silent failure
		// mode an external probe needs to catch (see docs/external-uptime-probe.md).
		if err := d.DB.HealthCheck(ctx); err != nil {
			d.Logger.Warn("readyz db check failed", "err", err)
			http.Error(w, "db check: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ready\n")
	})
	auth := AuthMiddleware(d.DB.Users(), d.Logger)
	limiter := newUserRateLimiter(d.ReportRatePerSec, d.ReportBurst)
	rate := RateLimitMiddleware(limiter, d.Logger)
	// /v1/report is the write-path that hits the SQLite writer-mutex; cap
	// its throughput per-token. /v1/cmd long-poll is naturally bounded; result
	// post is small and infrequent (one per cmd) — leave un-limited.
	reqID := requestIDMiddleware()
	// SEC-02: прокси релизов публичен; лимитируем промахи кэша (походы на
	// GitHub) по адресу, чтобы перебор тегов не держал слоты и не стрелял
	// параллельными fetch'ами. Попадания в кэш бесплатны.
	releaseLimiter := newRemoteRateLimiter(releaseProxyMissRatePerSec, releaseProxyMissBurst)
	if releaseLimiter != nil {
		releaseLimiter.ignoreForwarded = d.DistrustForwardedFor
	}
	d.ReleaseProxyLimiter = releaseLimiter
	mux.Handle("GET /v1/releases/download/{version}/{asset}", reqID(http.HandlerFunc(releaseAssetProxyHandler(d))))
	mux.Handle("/v1/report", reqID(auth(rate(http.HandlerFunc(reportHandler(d))))))
	if d.CommandSink != nil {
		mux.Handle("/v1/cmd", reqID(auth(http.HandlerFunc(cmdGetHandler(d)))))
		mux.Handle("/v1/cmd/result", reqID(auth(http.HandlerFunc(cmdResultHandler(d)))))
	}
	// Wizard sync endpoints — feature-flagged on cfg.Wizard.Token being non-empty.
	// Single global token, separate from per-agent tokens. Pattern uses Go 1.22+
	// {nickname} path variable on the PUT.
	if d.WizardToken != "" {
		wizAuth := WizardAuthMiddleware(d.WizardToken, d.Logger)
		mux.Handle("GET /v1/wizard/agents", reqID(wizAuth(wizardListAgentsHandler(d))))
		mux.Handle("POST /v1/wizard/enrollments", reqID(wizAuth(wizardEnrollmentHandler(d))))
		mux.Handle("PUT /v1/wizard/agents/{nickname}", reqID(wizAuth(wizardPutAgentHandler(d))))
		mux.Handle("POST /v1/wizard/agents/{nickname}/deploy", reqID(wizAuth(wizardDeployHandler(d))))
		mux.Handle("POST /v1/wizard/backend/deploy", reqID(wizAuth(wizardBackendDeployHandler(d))))
		mux.Handle("POST /v1/wizard/agents/{nickname}/commands", reqID(wizAuth(wizardCommandHandler(d))))
		mux.Handle("POST /v1/wizard/agents/{nickname}/maintenance", reqID(wizAuth(wizardMaintenanceHandler(d))))
		mux.Handle("GET /v1/wizard/cmd/{cmd_id}", reqID(wizAuth(wizardCmdResultHandler(d))))
	}
	// Лимит попыток на входах в систему. Один лимитер на все три входа
	// (форма дашборда, обмен личной ссылки, сессия мини-аппа) намеренно:
	// перебор ведётся с адреса, а не по одному эндпоинту, и считать его надо
	// там же.
	entrance := newRemoteRateLimiter(entranceRatePerSec, entranceBurst)
	if entrance != nil {
		entrance.ignoreForwarded = d.DistrustForwardedFor
	}
	if d.DashboardToken != "" {
		registerDashboardRoutes(mux, d, entrance)
	}
	if d.TelegramBotToken != "" {
		registerMiniappRoutes(mux, d, entrance)
	}
	return mux
}

func thresholdsForUser(base state.Thresholds, mobileFailThreshold int, u *db.User) state.Thresholds {
	if u != nil && u.IsMobile() && mobileFailThreshold > base.Fail {
		base.Fail = mobileFailThreshold
	}
	return base
}

// resolverGuardCheck is the agent's DNS watchdog check (spec dns-watchdog).
const resolverGuardCheck = "resolver_guard"

func thresholdsForCheck(base state.Thresholds, policy AlertPolicy, checkName string) state.Thresholds {
	// The agent already debounced resolver_guard failures (a fail streak plus a
	// cooldown before every switch): each fail it reports is a state it has
	// already settled — a switch to the fallback resolvers that has happened
	// (fallback), an own resolver down with no live fallback to switch to
	// (no_live_fallback), or fallback lines left next to the own one
	// (foreign_leftover) — so the fail threshold is 1.
	// The FSM's ok→fail step is still Soft, so HARD lands on the second
	// consecutive report instead of the third. Recovery keeps the base value:
	// no_live_fallback is decided while the router is still on its own
	// resolver, and one good probe flips the check ok with no cooldown — a
	// recovery threshold of 1 would let an intermittent server flap alerts.
	if strings.EqualFold(strings.TrimSpace(checkName), resolverGuardCheck) {
		base.Fail = 1
		return base
	}
	if !isNoisyCheck(checkName) {
		return base
	}
	if policy.NoisyFailThreshold > base.Fail {
		base.Fail = policy.NoisyFailThreshold
	}
	if policy.NoisyRecoveryThreshold > base.Recovery {
		base.Recovery = policy.NoisyRecoveryThreshold
	}
	return base
}

func isNoisyCheck(checkName string) bool {
	name := strings.ToLower(strings.TrimSpace(checkName))
	switch name {
	case "dns", "external_reach":
		return true
	default:
		return strings.HasPrefix(name, "dns_") || strings.Contains(name, "wifi")
	}
}

func suppressMobileResumeStartupFailure(u *db.User, resumed bool, c wire.Check) bool {
	if u == nil || !u.IsMobile() || !resumed || c.Status != "fail" {
		return false
	}
	name := strings.ToLower(strings.TrimSpace(c.Name))
	switch name {
	case "dns", "hydraroute", "awg_manager", "tunnels", "external_reach":
		return true
	default:
		return strings.HasPrefix(name, "dns_") || strings.HasPrefix(name, "tunnel_")
	}
}

// resolverGuardWatchdogOff is the recovery reason alerts.FormatRecovery reads
// for a watchdog that stopped reporting while its HARD was open.
const resolverGuardWatchdogOff = "watchdog_off"

// resolverGuardNotReady: the watchdog has not read the router's settings yet
// (after an agent start, or while running-config is unreadable).
// checkUnverified -- агент не смог проверить (v0.46: ok с
// details.unverified=true). Это не наблюдение: автомат тревог им не
// двигается ни в какую сторону.
func checkUnverified(c wire.Check) bool {
	v, ok := c.Details["unverified"].(bool)
	return ok && v
}

func resolverGuardNotReady(c wire.Check) bool {
	if !strings.EqualFold(strings.TrimSpace(c.Name), resolverGuardCheck) || c.Status != "ok" {
		return false
	}
	ready, ok := c.Details["ready"].(bool)
	return ok && !ready
}

// closeHardAsRecovery builds the "recovery the automaton never produced"
// state.Transition that clearMissingResolverGuardHard and
// clearMissingTunnelHards both need (check gone from a fresh report, not a
// real ok answer), dispatches it exactly like a normal recovery would, and
// falls back to a plain state save when no dispatcher is wired (matches
// every other call site in this file). Callers keep their own "is it
// missing" logic and their own log lines — the error is returned so each
// can log it with its own fields, and log the success line only when it is
// nil.
func closeHardAsRecovery(d Deps, userID int64, nickname, checkName, reason string, prev db.IncidentState) error {
	next := prev
	next.CurrentStatus = "ok"
	next.ConsecutiveFails = 0
	next.ConsecutiveOKs = prev.ConsecutiveOKs + 1
	next.HardSince = nil
	next.Acked = false
	check := wire.Check{Name: checkName, Status: "ok", Details: map[string]any{"reason": reason}}
	tr := state.Transition{Kind: state.Recovery, Next: next}
	if d.Dispatcher != nil {
		// Автомат -- сейчас, «восстановилось» -- в фоне: отчёт не ждёт
		// Telegram (FRESH-04).
		deliver, err := d.Dispatcher.Apply(userID, nickname, checkName, tr, check)
		if err != nil || deliver == nil {
			return err
		}
		spawnAlertDelivery(d, "recovery-missing-check", userID, checkName, func(ctx context.Context) {
			if err := deliver(ctx); err != nil {
				d.Logger.Warn("clear missing check hard: deliver recovery", "nickname", nickname, "check", checkName, "err", err)
			}
		})
		return nil
	}
	return d.DB.State().Save(userID, checkName, next)
}

// clearMissingResolverGuardHard closes an open resolver_guard HARD when a fresh
// full report no longer carries the check: the watchdog was switched off by a
// file edit, its config broke, or the agent was rolled back. Nothing else would
// ever close it, and realert would remind about the fallback forever.
func clearMissingResolverGuardHard(d Deps, userID int64, nickname string, checks []wire.Check, reportIsFresh bool) {
	clearMissingCheckHard(d, userID, nickname, checks, reportIsFresh, resolverGuardCheck, resolverGuardWatchdogOff)
}

// dnsRuCheck -- серверы имён русских сайтов (агент v0.55, спека C). Строки нет,
// когда в настройках роутера нет ру-апстримов.
const dnsRuCheck = "dns_ru"

// unstickStuckTunnelIDs extracts tunnel_id strings from awgm_unstick details.
func unstickStuckTunnelIDs(details map[string]any) []string {
	raw, ok := details["tunnels"].([]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id, _ := m["tunnel_id"].(string)
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// clearMissingDNSRuHard закрывает открытую тревогу dns_ru, когда свежий полный
// отчёт её больше не несёт: ру-апстримы убрали из настроек роутера (или агент
// откатили). Иначе напоминания шли бы вечно.
func clearMissingDNSRuHard(d Deps, userID int64, nickname string, checks []wire.Check, reportIsFresh bool) {
	clearMissingCheckHard(d, userID, nickname, checks, reportIsFresh, dnsRuCheck, alerts.DNSRuGoneReason)
}

// clearMissingCheckHard -- общее правило для проверок, которые агент просто
// перестаёт присылать: свежий полный отчёт (с agent_heartbeat -- агент
// добавляет его в каждый) без строки checkName закрывает её HARD с причиной
// reason.
func clearMissingCheckHard(d Deps, userID int64, nickname string, checks []wire.Check, reportIsFresh bool, checkName, reason string) {
	if !reportIsFresh || d.DB == nil {
		return
	}
	full := false
	for _, c := range checks {
		name := strings.TrimSpace(c.Name)
		if strings.EqualFold(name, checkName) {
			return
		}
		if name == "agent_heartbeat" {
			full = true
		}
	}
	if !full {
		return
	}
	prev, err := d.DB.State().Get(userID, checkName)
	if err != nil {
		d.Logger.Warn("clear missing check hard: state get", "nickname", nickname, "check", checkName, "err", err)
		return
	}
	if prev.CurrentStatus != "hard" {
		return
	}
	if err := closeHardAsRecovery(d, userID, nickname, checkName, reason, prev); err != nil {
		d.Logger.Warn("clear missing check hard: dispatch recovery", "nickname", nickname, "check", checkName, "err", err)
		return
	}
	d.Logger.Info("cleared hard: check gone from a fresh report", "nickname", nickname, "check", checkName)
}

func clearMissingTunnelHards(d Deps, userID int64, nickname string, checks []wire.Check, inventoryAt time.Time) {
	liveTunnelChecks := map[string]bool{}
	for _, c := range checks {
		if strings.HasPrefix(c.Name, miniappTunnelPrefix) {
			liveTunnelChecks[c.Name] = true
		}
	}
	rows, err := d.DB.State().ActiveHardForUserStatus(userID)
	if err != nil {
		d.Logger.Warn("clear missing tunnel hards: list active hard", "nickname", nickname, "err", err)
		return
	}
	for _, row := range rows {
		if !strings.HasPrefix(row.CheckName, miniappTunnelPrefix) || liveTunnelChecks[row.CheckName] {
			continue
		}
		latest, found, err := d.DB.Events().LatestEvent(userID, row.CheckName)
		if err != nil {
			d.Logger.Warn("clear missing tunnel hard: latest event", "nickname", nickname, "check", row.CheckName, "err", err)
			continue
		}
		if found && !latest.TS.Before(inventoryAt) {
			continue
		}
		prev, err := d.DB.State().Get(userID, row.CheckName)
		if err != nil {
			d.Logger.Warn("clear missing tunnel hard: state get", "nickname", nickname, "check", row.CheckName, "err", err)
			continue
		}
		if prev.CurrentStatus != "hard" {
			continue
		}
		if err := closeHardAsRecovery(d, userID, nickname, row.CheckName, "missing_from_fresh_tunnel_inventory", prev); err != nil {
			d.Logger.Warn("clear missing tunnel hard: dispatch recovery", "nickname", nickname, "check", row.CheckName, "err", err)
			continue
		}
		d.Logger.Info("cleared missing tunnel hard",
			"nickname", nickname, "check", row.CheckName,
			"live_tunnel_checks", len(liveTunnelChecks),
		)
	}
}

func commandVersionArg(cmd wire.Command) string {
	if cmd.Args == nil {
		return ""
	}
	switch v := cmd.Args["version"].(type) {
	case string:
		return strings.TrimSpace(v)
	default:
		return ""
	}
}

// reportUserByID -- чтение роутера в приёме отчёта; тест подставляет ошибку
// базы через Deps.testReportUserByID, не ломая проверку токена перед ним.
func reportUserByID(d Deps, uid int64) (*db.User, error) {
	if d.testReportUserByID != nil {
		return d.testReportUserByID(uid)
	}
	return d.DB.Users().GetByID(uid)
}

func reportHandler(d Deps) http.HandlerFunc {
	var reportLocks sync.Map // router ID -> *semaphore.Weighted
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, errCodeMethodNotAll, "method not allowed")
			return
		}
		if !requireJSONContentType(w, r) {
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxReportBytes+1))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, errCodeBadJSON, "read body: "+err.Error())
			return
		}
		if len(body) > maxReportBytes {
			writeJSONError(w, http.StatusRequestEntityTooLarge, errCodeBodyTooLarge, "body too large")
			return
		}
		var rep wire.Report
		if err := json.Unmarshal(body, &rep); err != nil {
			writeJSONError(w, http.StatusBadRequest, errCodeBadJSON, "bad json")
			return
		}
		for i := range rep.Checks {
			rep.Checks[i] = normalizeReportedCheck(rep.Checks[i])
		}
		if msg, ok := canonicalizeReportedChecks(rep.Checks); !ok {
			writeJSONError(w, http.StatusUnprocessableEntity, errCodeInvalidReport, msg)
			return
		}
		uid := UserIDFromContext(r.Context())
		nick := NicknameFromContext(r.Context())
		// One router's next inventory must wait for the previous report to
		// finish updating alert state. Other routers can report independently.
		// A disconnected client must not cancel an otherwise valid ingest.
		ingestCtx, cancelIngest := context.WithTimeout(context.WithoutCancel(r.Context()), 15*time.Second)
		defer cancelIngest()
		lock, _ := reportLocks.LoadOrStore(uid, semaphore.NewWeighted(1))
		writer := lock.(*semaphore.Weighted)
		if err := writer.Acquire(ingestCtx, 1); err != nil {
			d.Logger.Warn("report: router ingest still busy", "nickname", nick, "err", err)
			w.Header().Set("Retry-After", "5")
			writeJSONError(w, http.StatusServiceUnavailable, errCodeInternal, "router ingest still busy")
			return
		}
		defer writer.Release(1)
		// BUG-01: без строки роутера отчёт не принимаем вслепую -- nil давал
		// «свежий» отчёт (FSM двигался прошлым) и статический порог
		// мобильному. Удалённый роутер -- 401, как у проверки токена; прочая
		// ошибка (база занята) -- 503, агент пришлёт следующий отчёт.
		user, err := reportUserByID(d, uid)
		if err != nil {
			if errors.Is(err, db.ErrUserNotFound) {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			d.Logger.Warn("report: router lookup failed", "nickname", nick, "err", err)
			w.Header().Set("Retry-After", "5")
			writeJSONError(w, http.StatusServiceUnavailable, errCodeInternal, "router lookup failed")
			return
		}
		thresholds := thresholdsForUser(d.Thresholds, d.MobileFailThreshold, user)
		ts := normaliseReportTimestamp(rep.Timestamp, time.Now())
		reportIsFresh := reportFreshForUser(user, ts)

		// v0.56: строку bypass_leak пишет только бэкенд (ниже); присланная
		// агентом под этим именем отбрасывается.
		rep.Checks = slices.DeleteFunc(rep.Checks, func(c wire.Check) bool { return c.Name == bypassLeakCheck })

		notifyWake := !d.MobileLifecycleDisabled && reportIsFresh && shouldNotifyMobileWake(user, ts, mobileWakeAfter(d))
		if notifyWake && offlineAlertOpen(d, uid) {
			// M-3: при heartbeat.mobile_lifecycle=false мобильный роутер
			// уходит в обычную тревогу «не на связи», и ответ на неё --
			// «снова на связи» от сторожа молчания. Карточка пробуждения
			// стала бы вторым сообщением о том же возвращении.
			notifyWake = false
		}
		// The wake card describes only the checks actually sent by the router.
		reportedChecks := rep.Checks

		// v0.56: вердикт «трафик мимо VPN-туннеля» -- до транзакции, тем же
		// путём в events, что и строки агента. Хук-отчёт и
		// несвежий не считаются: внеочередные отчёты ускорили бы порог «три
		// подряд», а несвежий рассказывает про прошлое.
		if reportIsFresh && rep.Trigger != wire.TriggerHook {
			rep.Checks = append(rep.Checks, bypassLeakReportCheck(d, uid, &rep, ts))
		}

		// Ingest всех событий + UpdateLastSeen — одной транзакцией. Раньше
		// был N+1 без atomicity: краш или ctx.Cancel в середине цикла
		// оставлял часть events записанными без advance LastSeen, или
		// наоборот; FSM этих агентов оставался "глух" до следующего отчёта.
		// Транзакция гарантирует "всё или ничего" по части ingest-а; FSM-
		// dispatch делается ОТДЕЛЬНО после commit'а — он имеет TG side
		// effects, обернуть в DB-tx нельзя.
		tx, err := d.DB.SQL().BeginTx(ingestCtx, nil)
		if err != nil {
			d.Logger.Warn("report tx begin", "nickname", nick, "err", err)
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "tx begin")
			return
		}
		// Reports may have queued concurrently since reportUserByID. Recheck
		// the gap under the same transaction that advances last_seen_at.
		if notifyWake {
			var previous *time.Time
			if err := tx.QueryRowContext(ingestCtx, "SELECT last_seen_at FROM users WHERE id = ?", uid).Scan(&previous); err != nil {
				tx.Rollback()
				d.Logger.Warn("report: last seen lookup", "nickname", nick, "err", err)
				writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "last seen lookup")
				return
			}
			notifyWake = previous != nil && ts.Sub(*previous) >= mobileWakeAfter(d)
		}
		progress, err := tx.ExecContext(ingestCtx,
			`UPDATE users SET last_seen_at = ?
			   WHERE id = ? AND (last_seen_at IS NULL OR last_seen_at < ?)`, ts, uid, ts)
		if err != nil {
			tx.Rollback()
			d.Logger.Warn("update last_seen", "nickname", nick, "err", err)
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "update last_seen")
			return
		}
		advanced, _ := progress.RowsAffected()
		// GHOST-01: время последнего успешного инвентаря туннелей -- у
		// роутера, той же транзакцией. Экран судит по нему о призраках, не
		// проходя events назад по строкам tunnels=fail.
		verifiedTunnelInventory := false
		for _, c := range rep.Checks {
			if c.Name == miniappTunnelsInventoryCheck && c.Status == "ok" && !checkUnverified(c) {
				if _, err := tx.ExecContext(ingestCtx, db.TunnelsInventoryOKAtSQL, ts, uid, ts); err != nil {
					tx.Rollback()
					d.Logger.Warn("update tunnels inventory time", "nickname", nick, "err", err)
					writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "update tunnels inventory time")
					return
				}
				verifiedTunnelInventory = true
				break
			}
		}
		// INSERT OR IGNORE — idempotent on (user_id, check_name, ts) per
		// uq_events_user_check_ts (API-01). Agent retry on transient TCP error
		// no longer duplicates the report's events.
		insertStmt, err := tx.PrepareContext(ingestCtx,
			`INSERT OR IGNORE INTO events(user_id, check_name, status, details_json, ts) VALUES(?,?,?,?,?)`)
		if err != nil {
			tx.Rollback()
			d.Logger.Warn("report tx prepare", "nickname", nick, "err", err)
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "prepare")
			return
		}
		var dupes int
		dispatchChecks := make([]wire.Check, 0, len(rep.Checks))
		for _, c := range rep.Checks {
			detailsJSON := normaliseDetailsJSON(c.Details)
			res, err := insertStmt.ExecContext(ingestCtx, uid, c.Name, c.Status, detailsJSON, ts)
			if err != nil {
				insertStmt.Close()
				tx.Rollback()
				d.Logger.Warn("event insert (tx rollback)", "nickname", nick, "check", c.Name, "err", err)
				writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "event insert")
				return
			}
			if n, _ := res.RowsAffected(); n == 0 {
				dupes++
			} else {
				dispatchChecks = append(dispatchChecks, c)
			}
		}
		insertStmt.Close()
		reconcileTunnels := verifiedTunnelInventory && reportIsFresh && advanced > 0 && rep.Trigger != wire.TriggerHook
		if reconcileTunnels {
			if _, err := tx.ExecContext(ingestCtx, db.ClearMissingTunnelFailuresSQL, uid, ts); err != nil {
				tx.Rollback()
				d.Logger.Warn("clear missing tunnel failures (tx rollback)", "nickname", nick, "err", err)
				writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "clear missing tunnel failures")
				return
			}
		}
		// v0.47: серии пингчека awg-manager -- в той же транзакции, что события.
		if _, err := upsertReportPingRuns(ingestCtx, tx, uid, rep.Facts); err != nil {
			tx.Rollback()
			d.Logger.Warn("ping runs upsert (tx rollback)", "nickname", nick, "err", err)
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "ping runs")
			return
		}
		// v0.59: журнал сторожа зависаний -- в той же транзакции; вставка,
		// которая легла, -- новое событие.
		unstickFresh, uerr := insertReportUnstickEvents(ingestCtx, tx, uid, rep.Facts, time.Now().UTC())
		if uerr != nil {
			tx.Rollback()
			d.Logger.Warn("unstick events insert (tx rollback)", "nickname", nick, "err", uerr)
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "unstick events")
			return
		}
		if err := tx.Commit(); err != nil {
			d.Logger.Warn("report tx commit", "nickname", nick, "err", err)
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "commit")
			return
		}

		if dupes > 0 {
			addReportDup(dupes)
			d.Logger.Info("report idempotent retry",
				"nickname", nick, "duplicates", dupes, "total", len(rep.Checks),
				"req_id", RequestIDFromContext(r.Context()),
			)
		}
		incReports()
		if advanced > 0 {
			if rep.Resumed && d.Resumer != nil {
				d.Resumer.MarkResumed(uid)
			}
			if notifyWake && d.WakeNotifier != nil {
				spawnRelay(d, "wake", func(bg context.Context) {
					if err := d.WakeNotifier.SendWake(bg, uid, nick, reportedChecks); err != nil {
						d.Logger.Warn("wake notifier", "nickname", nick, "err", err)
					}
				})
			}
		}

		// Снимок версий роутера. Отчёт приносит только «стало», а «было»
		// помнит одна база: кэш версий в памяти умирал с каждым рестартом
		// бэкенда, и блок обновлений после него пустел.
		//
		// Пишем ПОСЛЕ commit намеренно: пул базы пришпилен к одному
		// соединению, и запись внутри ещё открытой транзакции встала бы
		// насмерть на своём же writer-локе.
		//
		// Ошибку только логируем: снимок — удобство, а не причина отвергнуть
		// отчёт роутера. Стаявший отчёт пропускаем по той же причине, что и
		// FSM: он рассказывает про прошлое и двигал бы историю версий назад.
		if reportIsFresh {
			for _, c := range dispatchChecks {
				if c.Name != "awg_manager" {
					continue
				}
				snap, ok := versionSnapshotFromReport(normaliseDetailsJSON(c.Details))
				if !ok {
					continue
				}
				if err := d.DB.RouterVersions().Upsert(uid, snap); err != nil {
					d.Logger.Warn("router versions upsert", "nickname", nick, "err", err)
				}
			}
		}

		// v0.47: факты роутера. Стаявший отчёт рассказывает про прошлое -- его
		// факты не перекрывают свежие.
		if reportIsFresh && rep.Facts != nil {
			saveReportFacts(d, uid, nick, rep.Facts, time.Now().UTC())
		}
		if len(unstickFresh) > 0 && d.UnstickNotifier != nil {
			evs, nickname := unstickFresh, nick
			spawnRelay(d, "unstick", func(bg context.Context) {
				if err := d.UnstickNotifier.SendUnstick(bg, uid, nickname, evs); err != nil {
					d.Logger.Warn("unstick notifier", "nickname", nickname, "err", err)
				}
			})
		}
		// v0.47: отчёт от хука KeenOS обновляет экран, но автомат тревог не
		// двигает -- FSM твердеет по счёту отчётов (state.Thresholds.Fail), и
		// внеочередные отчёты при флаппинге ускорили бы тревогу.
		if rep.Trigger == wire.TriggerHook {
			d.Logger.Info("hook report: fsm skipped", "nickname", nick,
				"check_count", len(dispatchChecks), "req_id", RequestIDFromContext(r.Context()))
			dispatchChecks = nil
		}

		// Post-commit: FSM dispatch. Каждая итерация — отдельный State.Save
		// внутри Dispatcher.Handle (single-statement, атомарная per check).
		// Если dispatch падает (TG 5xx), state уже сохранён до TG-send
		// после rc19 fix BUG-02 — следующий report не дублирует alert.
		for _, c := range dispatchChecks {
			if c.Name == "agent_heartbeat" {
				continue
			}
			if c.Name == bypassLeakCheck && !d.AlertPolicy.BypassLeakEnabled {
				// Тихий режим: строка пишется, тревоги нет. Открытая с тех
				// пор, как флаг был включён, тревога закрывается молча.
				bypassLeakCloseQuiet(d, uid)
				continue
			}
			if !reportIsFresh {
				d.Logger.Info("skip stale user report event",
					"nickname", nick, "check", c.Name,
					"report_ts", ts.UTC(),
					"req_id", RequestIDFromContext(r.Context()),
				)
				continue
			}
			latest, ok, err := d.DB.Events().LatestEvent(uid, c.Name)
			if err != nil {
				d.Logger.Warn("latest event check", "nickname", nick, "check", c.Name, "err", err)
				continue
			}
			if !ok || !latest.TS.Equal(ts.UTC()) {
				var latestTS time.Time
				if ok {
					latestTS = latest.TS
				}
				d.Logger.Info("skip stale report event",
					"nickname", nick, "check", c.Name,
					"report_ts", ts.UTC(), "latest_ts", latestTS,
					"req_id", RequestIDFromContext(r.Context()),
				)
				continue
			}
			if suppressMobileResumeStartupFailure(user, rep.Resumed, c) {
				d.Logger.Info("skip mobile resume startup failure",
					"nickname", nick, "check", c.Name,
					"req_id", RequestIDFromContext(r.Context()),
				)
				continue
			}
			if checkUnverified(c) {
				d.Logger.Debug("skip unverified check",
					"nickname", nick, "check", c.Name, "reason", c.Details["error"], "req_id", RequestIDFromContext(r.Context()))
				continue
			}
			if resolverGuardNotReady(c) {
				// «Ещё не прочитал настройки» -- не ответ о DNS. Двигать автомат
				// им нельзя: два таких ok закрывали аварию, которая не кончилась.
				d.Logger.Info("skip resolver_guard not yet read",
					"nickname", nick, "req_id", RequestIDFromContext(r.Context()))
				continue
			}
			prev, err := d.DB.State().Get(uid, c.Name)
			if err != nil {
				d.Logger.Warn("state.Get", "err", err)
				continue
			}
			if isDisabledTunnelOK(c) && prev.CurrentStatus != "" && prev.CurrentStatus != "ok" {
				next := prev
				next.CurrentStatus = "ok"
				next.ConsecutiveFails = 0
				next.ConsecutiveOKs = prev.ConsecutiveOKs + 1
				next.HardSince = nil
				next.LastAlertAt = nil
				next.LastAlertMsgID = nil
				next.SilencedUntil = nil
				next.AckedUntil = nil
				next.Acked = false
				if err := d.DB.State().Save(uid, c.Name, next); err != nil {
					d.Logger.Warn("state.Save disabled tunnel clear", "nickname", nick, "check", c.Name, "err", err)
				} else {
					if err := d.DB.AlertMessages().Clear(uid, c.Name); err != nil {
						d.Logger.Warn("alert_messages.Clear disabled tunnel", "nickname", nick, "check", c.Name, "err", err)
					}
					if err := d.DB.RepairIntents().Delete(uid, c.Name); err != nil {
						d.Logger.Warn("repair_intents.Delete disabled tunnel", "nickname", nick, "check", c.Name, "err", err)
					}
					if d.LinkRepair != nil && strings.HasPrefix(c.Name, miniappTunnelPrefix) {
						if d.LinkRepair.Attempts.KV != nil {
							_ = d.LinkRepair.Attempts.Clear(nick, c.Name)
						}
						d.LinkRepair.ClearMoveSaid(nick, c.Name)
					}
					d.Logger.Info("silently cleared disabled tunnel incident",
						"nickname", nick, "check", c.Name,
						"prev_status", prev.CurrentStatus,
						"req_id", RequestIDFromContext(r.Context()),
					)
				}
				continue
			}
			checkThresholds := thresholdsForCheck(thresholds, d.AlertPolicy, c.Name)
			tr := state.Apply(prev, c.Status, time.Now(), checkThresholds)
			if c.Name == bypassLeakCheck {
				// Порог и снятие бэкенд отсчитал в самой строке.
				tr = bypassLeakApply(prev, c.Status, time.Now())
			}
			// FSM transition timeline for post-mortem (OBS-09). Hard/Recovery
			// stay at Info; SoftFlap is Debug to avoid noise on transient flaps.
			switch tr.Kind {
			case state.Hard, state.Recovery:
				d.Logger.Info("fsm transition",
					"nickname", nick, "check", c.Name,
					"kind", tr.Kind.String(),
					"prev_status", prev.CurrentStatus, "next_status", tr.Next.CurrentStatus,
					"consecutive_fails", tr.Next.ConsecutiveFails,
				)
			case state.SoftFlap:
				d.Logger.Debug("fsm transition",
					"nickname", nick, "check", c.Name, "kind", tr.Kind.String(),
					"consecutive_fails", tr.Next.ConsecutiveFails,
				)
			}
			// Автомат записан синхронно (Apply) -- следующий отчёт читает его
			// как prev, и отложенная запись дала бы дубль тревоги (BUG-02).
			// Доставка -- в фоне: рассылка с повторами длится до полуминуты, а
			// агент ждёт ответа на отчёт 10 с и писал «send report failed»,
			// хотя отчёт принят (FRESH-04). Контекст доставки -- серверный
			// (relayParent, не r.Context() -- C6): отвал агента посреди
			// отчёта не должен рвать отправку тревоги; срок свой, 30 с.
			if tr.Kind == state.Hard && d.StartLinkRepair != nil {
				_, tunnelOK := linkrepair.ScenarioFor(c.Name)
				_, serviceOK := linkrepair.ServiceScenarioFor(c.Name, c.Details)
				if tunnelOK || serviceOK {
					tunnelName, _ := c.Details["tunnel_name"].(string)
					tr.Next.RepairIntent = &db.RepairIntentSource{ReportAt: ts,
						ExpiresAt: time.Now().Add(autoRepairIntentLife), AgentVersion: rep.AgentVersion, TunnelName: tunnelName}
				}
			}
			// awgm_unstick (gave_up): escalate autorepair-enabled stuck tunnels
			// into linkrepair and suppress duplicate Telegram alert when every
			// stuck tunnel already has an open HARD incident on tunnel_<id>.
			suppressUnstickAlert := false
			if c.Name == "awgm_unstick" && c.Status == "fail" {
				if reason, _ := c.Details["reason"].(string); reason == "gave_up" {
					stuckIDs := unstickStuckTunnelIDs(c.Details)
					if len(stuckIDs) > 0 {
						allAlreadyHard := true
						for _, tid := range stuckIDs {
							chkName := miniappTunnelPrefix + tid
							st, serr := d.DB.State().Get(uid, chkName)
							if serr != nil || st.CurrentStatus != "hard" || st.HardSince == nil {
								allAlreadyHard = false
								continue
							}
							if d.StartLinkRepair != nil {
								if tset, found, gerr := d.DB.TunnelRepairSettings().Get(uid, tid); gerr == nil && found && tset.Enabled {
									if pend, perr := d.DB.RepairIntents().Pending(uid, chkName, *st.HardSince, time.Now()); perr == nil && !pend {
										_ = d.DB.RepairIntents().Ensure(uid, chkName, *st.HardSince, db.RepairIntentSource{
											ReportAt:     ts,
											ExpiresAt:    time.Now().Add(autoRepairIntentLife),
											AgentVersion: rep.AgentVersion,
											TunnelName:   tset.TunnelName,
										})
									}
								}
							}
						}
						if tr.Kind == state.Hard && allAlreadyHard {
							suppressUnstickAlert = true
						}
					}
				}
			}
			deliver, err := d.Dispatcher.Apply(uid, nick, c.Name, tr, c)
			if err != nil {
				d.Logger.Warn("dispatch", "check", c.Name, "kind", tr.Kind, "err", err)
			}
			if suppressUnstickAlert {
				deliver = nil
			}
			// VPN-туннель ожил сам -- стоп автопочинки после провала снимается
			// (D1): иначе однажды не починенный туннель не чинился бы больше
			// никогда. Окно попыток остаётся: флапающему туннелю потолок тот же.
			if tr.Kind == state.Recovery && d.LinkRepair != nil && d.LinkRepair.Attempts.KV != nil &&
				strings.HasPrefix(c.Name, miniappTunnelPrefix) {
				if err := d.LinkRepair.Attempts.Clear(nick, c.Name); err != nil {
					d.Logger.Warn("автопочинка: стоп не снялся", "nickname", nick, "check", c.Name, "err", err)
				}
				d.LinkRepair.ClearMoveSaid(nick, c.Name)
			}
			// Трафик и VPN-туннель (v0.64). Живой, а трафик с него уведён -- вернуть;
			// лежит в тревоге -- увод мог не состояться, нового Hard автомат не даст.
			// Занятый замок, молчание агента и рестарт бэкенда откладывают это на
			// следующий отчёт, а не теряют. Условия считаются по самому отчёту:
			// агенту ни одной команды, если делать нечего.
			var trafficStep func()
			if d.LinkRepair != nil && strings.HasPrefix(c.Name, miniappTunnelPrefix) && !repairMaintenanceBusy(d, uid) {
				tunnelName, _ := c.Details["tunnel_name"].(string)
				moveReq := linkrepair.StartReq{RouterID: uid, Nickname: nick, CheckName: c.Name, AgentVersion: rep.AgentVersion, Auto: true, TunnelName: tunnelName}
				switch {
				case c.Status == "ok" && tr.Next.CurrentStatus == "ok" && (tr.Kind == state.Recovery || tr.Kind == state.Noop):
					if d.LinkRepair.HasMove(nick, c.Name) && d.LinkRepair.ReturnDue(moveReq, reportChains(rep.Checks)) {
						trafficStep = func() { d.LinkRepair.ReturnMoved(moveReq) }
					}
				case c.Status == "fail" && tr.Kind == state.Noop && tr.Next.CurrentStatus == "hard":
					if tr.Next.HardSince != nil && d.StartLinkRepair != nil {
						pending, err := d.DB.RepairIntents().Pending(uid, c.Name, *tr.Next.HardSince, time.Now())
						if err != nil || pending {
							break
						}
					}
					stuck := reportStuckOnDeadLink(rep.Checks, strings.TrimPrefix(c.Name, miniappTunnelPrefix))
					chains := reportChains(rep.Checks)
					trafficStep = func() { d.LinkRepair.AfterFailedReport(moveReq, chains, stuck) }
				}
			}
			if deliver != nil {
				checkName, kind := c.Name, tr.Kind
				spawnAlertDelivery(d, "dispatch", uid, checkName, func(ctx context.Context) {
					if err := deliver(ctx); err != nil {
						d.Logger.Warn("dispatch", "check", checkName, "kind", kind, "err", err)
					}
				})
			}
			if trafficStep != nil {
				spawnRelay(d, "repair-traffic", func(ctx context.Context) {
					if ctx.Err() == nil && !relayDraining() {
						trafficStep()
					}
				})
			}
		}
		// v0.47: хук-отчёт не двигает автомат тревог -- то же правило, что и
		// dispatchChecks=nil выше. closeHardAsRecovery шлёт state.Recovery в
		// FSM и настоящее уведомление о «починилось» через d.Dispatcher.Handle;
		// пропустить его так же обязательно, как и обычный dispatch.
		if reconcileTunnels {
			clearMissingTunnelHards(d, uid, nick, rep.Checks, ts)
		}
		if rep.Trigger != wire.TriggerHook {
			clearMissingResolverGuardHard(d, uid, nick, rep.Checks, reportIsFresh)
			clearMissingDNSRuHard(d, uid, nick, rep.Checks, reportIsFresh)
		}
		// OBS-14: full check-summary INFO sampled to 1-in-10 reports + every
		// resumed marker. Per-check status changes already emit dedicated
		// FSM-transition logs (OBS-09); spamming Info every 60s for every
		// agent doubled journal volume without adding signal. Debug carries
		// the full payload for op-on-call who flips log_level=debug.
		anyFail := false
		for _, c := range rep.Checks {
			if c.Status == "fail" {
				anyFail = true
				break
			}
		}
		if anyFail || rep.Resumed || globalReportTracker.shouldLogReport() {
			d.Logger.Info("report",
				"nickname", nick, "agent_version", rep.AgentVersion,
				"resumed", rep.Resumed,
				"check_count", len(rep.Checks), "summary", checksSummaryRollup(rep.Checks),
				"req_id", RequestIDFromContext(r.Context()),
			)
		} else {
			d.Logger.Debug("report",
				"nickname", nick, "agent_version", rep.AgentVersion,
				"check_count", len(rep.Checks), "checks", checkSummary(rep.Checks),
				"req_id", RequestIDFromContext(r.Context()),
			)
		}
		// Pull-based self_update needs the agent's reported version visible
		// to the wizard so it can poll for the post-swap flip. The UPDATE is
		// guarded by a value-changed predicate so the common case (steady
		// state, same version every minute) skips the writer-mutex hit.
		if rep.AgentVersion != "" && reportIsFresh {
			update, err := d.DB.Users().UpdateLastSeenAgentVersionResult(uid, rep.AgentVersion)
			if err != nil {
				d.Logger.Warn("update last_deployed_version from heartbeat", "nickname", nick, "err", err)
			} else {
				if update.PendingCleared && d.DeployNotifier != nil {
					version := update.Version
					nickname := nick
					spawnRelay(d, "deploy-deferred", func(bg context.Context) {
						if err := d.DeployNotifier.SendDeferredUpdate(bg, uid, nickname, version, "ok", "heartbeat confirmed new agent version"); err != nil {
							d.Logger.Warn("deploy notifier success", "nickname", nickname, "version", version, "err", err)
						}
					})
				} else if update.PendingTarget != "" {
					// Роутер на связи, версия агента уже доказана отчётом, а
					// назначенное обновление всё ещё не доехало. Здесь и только
					// здесь решается сдача: опрос версии не видит и права
					// объявлять «не ставится» не имеет (review Important #1) --
					// иначе только что обновившийся роутер получал бы ложную
					// тревогу, если первый опрос пришёл раньше первого отчёта.
					if !giveUpIfExhausted(d, uid, nick) {
						ensurePendingDeployQueued(d, uid, nick, time.Now().UTC())
					}
				}
				if update.PendingTarget == "" {
					ensurePendingDNSJobQueued(d, uid, nick, time.Now().UTC())
				}
			}
		}
		if rep.AgentArch != "" && reportIsFresh {
			if err := d.DB.Users().UpdateArch(uid, rep.AgentArch); err != nil {
				d.Logger.Warn("update arch from heartbeat", "nickname", nick, "err", err)
			}
		}
		resp := wire.ReportResponse{HookReports: true}
		if d.PublicBaseURL != "" {
			resp.CanonicalURL = strings.TrimRight(d.PublicBaseURL, "/")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(resp)
	}
}

// reportPolicies -- сводка политик самого отчёта (едет в проверке hydraroute). nil --
// нет её: старый агент, сбой чтения.
func reportPolicies(checks []wire.Check) []wire.PolicyBrief {
	for _, c := range checks {
		if c.Name != "hydraroute" || c.Details == nil {
			continue
		}
		v, ok := c.Details["policies"]
		if !ok {
			return nil
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return nil
		}
		var policies []wire.PolicyBrief
		if json.Unmarshal(raw, &policies) != nil {
			return nil
		}
		return policies
	}
	return nil
}

func reportChains(checks []wire.Check) linkrepair.ReportChains {
	return linkrepair.ChainsFromBriefs(reportPolicies(checks))
}

// reportStuckOnDeadLink -- по самому отчёту: VPN-туннель id стоит первым звеном
// цепочки, а в ней есть живой по своей проверке запасной.
func reportStuckOnDeadLink(checks []wire.Check, id string) bool {
	status := make(map[string]string, len(checks))
	for _, c := range checks {
		status[c.Name] = c.Status
	}
	for _, p := range reportPolicies(checks) {
		if len(p.Links) == 0 || p.Links[0].TunnelID != id {
			continue
		}
		for _, l := range p.Links[1:] {
			if l.TunnelID != "" && l.TunnelID != id && l.Role != "unavailable" && status[miniappTunnelPrefix+l.TunnelID] == "ok" {
				return true
			}
		}
	}
	return false
}

func checkSummary(checks []wire.Check) []string {
	out := make([]string, len(checks))
	for i, c := range checks {
		out[i] = c.Name + "=" + c.Status
	}
	return out
}

// checksSummaryRollup compresses N "name=status" lines into one "Aok/Bfail"
// counter for the sampled INFO log (OBS-14). Cheap to grep / dashboard.
func checksSummaryRollup(checks []wire.Check) string {
	ok, fail, other := 0, 0, 0
	for _, c := range checks {
		switch c.Status {
		case "ok":
			ok++
		case "fail":
			fail++
		default:
			other++
		}
	}
	out := strconv.Itoa(ok) + "ok"
	if fail > 0 {
		out += "/" + strconv.Itoa(fail) + "fail"
	}
	if other > 0 {
		out += "/" + strconv.Itoa(other) + "other"
	}
	return out
}

// cmdGetHandler implements long-poll dequeue. ?wait=N caps the hold window
// (seconds, default and max 12 -- see maxCmdWait). 200+JSON when a command is ready, 204 on
// timeout. Auth context provides the userID — agents only see their own queue.
func cmdGetHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, errCodeMethodNotAll, "method not allowed")
			return
		}
		wait := defaultCmdWait
		if v := r.URL.Query().Get("wait"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				writeJSONError(w, http.StatusBadRequest, errCodeInvalidWait, "bad wait")
				return
			}
			wait = time.Duration(n) * time.Second
			if wait > maxCmdWait {
				wait = maxCmdWait
			}
		}
		uid := UserIDFromContext(r.Context())
		nick := NicknameFromContext(r.Context())
		// Досылка ДО выдачи: включившийся агент приходит сюда раньше первого
		// отчёта, и протухшая команда в голове очереди иначе ушла бы в пустоту.
		nowWake := time.Now().UTC()
		ensurePendingDeployQueued(d, uid, nick, nowWake)
		ensurePendingDNSJobQueued(d, uid, nick, nowWake)
		c, ok := d.CommandSink.Dequeue(r.Context(), uid, wait)
		if !ok {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// Ответ до агента не дошёл -- команда обратно в очередь: иначе она
		// потеряна, а self_update ещё и держит место в раздаче (12 минут).
		undelivered := func(reason string, err error) {
			if rq, ok := d.CommandSink.(interface {
				ReturnUndelivered(userID int64, cmd wire.Command)
			}); ok {
				rq.ReturnUndelivered(uid, *c)
			}
			d.Logger.Warn("cmd undelivered", "nickname", nick, "cmd_id", c.ID, "action", c.Action, "reason", reason, "err", err)
		}
		if err := r.Context().Err(); err != nil {
			undelivered("client gone", err)
			return
		}
		allowed, err := authorizeDeployCommand(d, uid, *c, time.Now().UTC())
		if !allowed {
			if q, ok := d.CommandSink.(interface{ DiscardUndelivered(int64, string) }); ok {
				q.DiscardUndelivered(uid, c.ID)
			}
			if d.DB != nil {
				_ = FinishOperationByCommand(d.DB, uid, c.ID, "not_delivered", "assignment_revoked_or_paused", time.Now())
			}
			if err != nil && d.Logger != nil {
				d.Logger.Warn("cmd deployment gate", "nickname", nick, "cmd_id", c.ID, "err", err)
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if c.Action == "dns_engine_setup" && strings.HasPrefix(c.ID, pendingDNSJobCmdPrefix) && !authorizePendingDNSJob(d, uid, c.ID, time.Now().UTC()) {
			if q, ok := d.CommandSink.(interface{ DiscardUndelivered(int64, string) }); ok {
				q.DiscardUndelivered(uid, c.ID)
			}
			if d.DB != nil {
				_ = FinishOperationByCommand(d.DB, uid, c.ID, "not_delivered", "dns_job_cancelled_or_expired", time.Now())
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		body, err := json.Marshal(c)
		if err != nil {
			d.Logger.Error("cmd marshal", "err", err)
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "internal")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write(body); err != nil {
			undelivered("write failed", err)
			return
		}
		incCmdEnqueued()
		d.Logger.Info("cmd dispatched",
			"nickname", nick, "cmd_id", c.ID, "action", c.Action,
			"req_id", RequestIDFromContext(r.Context()),
		)
		if c.Action == "self_update" {
			countPendingDeployAttempt(d, uid, nick, commandVersionArg(*c), c.DeploySince)
		}
	}
}

// Only the operator-facing enqueue path adds this tag. Automatic repair and
// replacement also send route_policy_promote, but they cannot release a hold.
const operatorRoutePromotionPrefix = "operator-route-"

func cmdResultHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, errCodeMethodNotAll, "method not allowed")
			return
		}
		if !requireJSONContentType(w, r) {
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxResultBytes+1))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, errCodeBadJSON, "read body: "+err.Error())
			return
		}
		if len(body) > maxResultBytes {
			writeJSONError(w, http.StatusRequestEntityTooLarge, errCodeBodyTooLarge, "body too large")
			return
		}
		var res wire.CommandResult
		if err := json.Unmarshal(body, &res); err != nil {
			writeJSONError(w, http.StatusBadRequest, errCodeBadJSON, "bad json")
			return
		}
		if res.ID == "" {
			// 422: parsed correctly but required field is empty (API-03).
			writeJSONError(w, http.StatusUnprocessableEntity, errCodeIDRequired, "id required")
			return
		}
		// Status: log-and-accept для unknown значений. Раньше backend
		// возвращал 400 на любой статус не из whitelist'а — это ломало
		// schema evolution: новый агент с дополнительным статусом ("partial",
		// "rate_limited", и т.п.) терял результат, пока backend не обновлён.
		// Postel's law для внутреннего API: liberal in what we accept.
		if res.Status == "" {
			writeJSONError(w, http.StatusUnprocessableEntity, errCodeStatusReq, "status required")
			return
		}
		if !wire.IsValidCommandResultStatus(res.Status) {
			d.Logger.Warn("cmd result with unknown status — accepting forward-compat",
				"status", res.Status, "cmd_id", res.ID,
				"nickname", NicknameFromContext(r.Context()))
		}
		uid := UserIDFromContext(r.Context())
		nick := NicknameFromContext(r.Context())
		finishJournal := func() bool {
			if d.DB == nil {
				return true
			}
			err := finishCommandOperation(d.DB, uid, res.ID, res.Status, time.Now())
			if err == nil || errors.Is(err, db.ErrOperationNotFound) || errors.Is(err, db.ErrOperationAlreadyFinished) {
				return true
			}
			d.Logger.Error("operation journal finish failed", "cmd_id", res.ID, "err", err)
			// RecordResult may already have succeeded. A 500 makes the agent retry;
			// the duplicate path below then retries this idempotent DB transition.
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "operation journal failed")
			return false
		}
		recordDNSJobResultIfMatch := func() {
			if cmd, ok := d.CommandSink.CommandByID(uid, res.ID); ok && cmd.Action == "dns_engine_setup" && strings.HasPrefix(cmd.ID, pendingDNSJobCmdPrefix) {
				recordPendingDNSJobResult(d, uid, nick, cmd.ID, res.Status, res.Output, time.Now().UTC())
			}
		}
		if err := d.CommandSink.RecordResult(uid, res); err != nil {
			if errors.Is(err, cmdpkg.ErrDuplicateResult) {
				d.Logger.Info("duplicate cmd result ignored",
					"nickname", nick, "cmd_id", res.ID, "status", res.Status,
					"req_id", RequestIDFromContext(r.Context()))
				if finishJournal() {
					recordDNSJobResultIfMatch()
					w.WriteHeader(http.StatusOK)
				}
				return
			}
			if errors.Is(err, cmdpkg.ErrUnissuedResult) {
				d.Logger.Info("stale cmd result ignored",
					"nickname", nick, "cmd_id", res.ID, "status", res.Status,
					"req_id", RequestIDFromContext(r.Context()))
				if finishJournal() {
					w.WriteHeader(http.StatusOK)
				}
				return
			}
			d.Logger.Warn("cmd result record", "nickname", nick, "err", err)
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "record failed")
			return
		}
		incCmdResult()
		if d.LinkRepair != nil && res.Status == "ok" && strings.HasPrefix(res.ID, operatorRoutePromotionPrefix) {
			if cmd, found := d.CommandSink.CommandByID(uid, res.ID); found && cmd.Action == "route_policy_promote" {
				var verified wire.RoutePolicySummary
				if err := json.Unmarshal([]byte(res.Output), &verified); err == nil {
					d.LinkRepair.ManualRouteChoice(nick, argString(cmd.Args, "policy_name"), argString(cmd.Args, "tunnel_id"), verified, cmd.IssuedAt)
				}
			}
		}
		// The result POST is the authoritative terminal event. Polling is only a
		// view concern and may never happen for background/canary commands.
		if !finishJournal() {
			return
		}
		// Снимок версий из ответа version_audit. Пишется ДО relay и НЕ ЗАВИСИТ
		// от него: relay случается только при наличии origin-ref, то есть когда
		// человек нажал кнопку в Telegram. Суточный опрос (updatespoll) ставит
		// команду сам, адресата у неё нет вовсе, и пока запись снимка жила
		// внутри отрисовки панели обслуживания, ответ такого опроса терялся
		// целиком -- поллер работал бы вхолостую.
		//
		// Действие берём из самой команды: в wire.CommandResult его нет, а
		// угадывать по форме ответа значило бы разбирать как версии любой текст,
		// который вернул роутер.
		if d.DB != nil {
			if cmd, found := d.CommandSink.CommandByID(uid, res.ID); found && cmd.Action == "version_audit" && res.Status == "ok" {
				var va wire.VersionAudit
				if err := json.Unmarshal([]byte(res.Output), &va); err != nil {
					d.Logger.Warn("version_audit snapshot: decode failed", "nickname", nick, "cmd_id", res.ID, "err", err)
				} else if err := d.DB.RouterVersions().Upsert(uid, VersionSnapshotFromAudit(va)); err != nil {
					d.Logger.Warn("version_audit snapshot: upsert failed", "nickname", nick, "cmd_id", res.ID, "err", err)
				}
			}
		}
		// Агент подтвердил удаление VPN-туннеля -- его настройка автопочинки
		// уходит вместе с ним: id awg-manager может отдать новому туннелю, а
		// согласие на автопочинку к нему не переходит.
		if d.DB != nil {
			if cmd, found := d.CommandSink.CommandByID(uid, res.ID); found && cmd.Action == "tunnel_delete" && res.Status == "ok" {
				if tid := deletedTunnelID(cmd.Args); tid != "" {
					if err := d.DB.TunnelRepairSettings().Delete(uid, tid); err != nil {
						d.Logger.Warn("tunnel_delete: настройка автопочинки не удалилась", "nickname", nick, "tunnel_id", tid, "err", err)
					}
					// Происхождение конфига и отметка «не подтверждена» -- тоже
					// про удалённый туннель: новый с тем же id их не наследует.
					if err := d.DB.TunnelOrigins().Delete(uid, tid); err != nil {
						d.Logger.Warn("tunnel_delete: происхождение конфига не удалилось", "nickname", nick, "tunnel_id", tid, "err", err)
					}
				}
			}
		}
		// Кнопок в боте больше нет (цикл 5): итог команды забирает тот, кто её
		// поставил, -- мини-апп своим опросом. Пересылать его в Telegram
		// некуда и незачем.
		//
		// Кроме одного: у назначенного обновления агента адресата нет вовсе
		// (команду ставит бэкенд сам), и неудачу надо запомнить -- досылка на
		// контакте попробует снова, а на пределе попыток напишет людям.
		if cmd, ok := d.CommandSink.CommandByID(uid, res.ID); ok && cmd.Action == "self_update" && res.Status == "ok" && cmd.RolloutID != "" && d.DB != nil {
			if err := d.DB.Rollouts().RecordInstallReport(cmd.RolloutID, uid, time.Now()); err != nil {
				d.Logger.Warn("rollout install receipt", "cmd_id", cmd.ID, "err", err)
			}
		}
		recordDNSJobResultIfMatch()
		if cmd, ok := d.CommandSink.CommandByID(uid, res.ID); ok && cmd.Action == "self_update" && res.Status != "ok" {
			output := res.Output
			if strings.TrimSpace(output) == "" {
				output = "status " + res.Status
			}
			if isReleaseProxyBusyFailure(output) {
				recordPendingDeployBusy(d, uid, nick, cmd.ID, commandVersionArg(cmd), output, cmd.DeploySince)
			} else {
				recordPendingDeployFailure(d, uid, nick, commandVersionArg(cmd), output, cmd.DeploySince)
			}
		}
		d.Logger.Info("cmd result",
			"nickname", nick, "cmd_id", res.ID, "status", res.Status,
			"duration_ms", res.DurationMs,
			"req_id", RequestIDFromContext(r.Context()),
		)
		w.WriteHeader(http.StatusOK)
	}
}
