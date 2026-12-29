package linkrepair

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/provision"
	"github.com/Jkaotlic/wg-monitor/internal/backend/replace"
	"github.com/Jkaotlic/wg-monitor/internal/backend/upstream"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

var (
	// ErrNoScenario -- поломка настоящая, но отсюда не чинится. Это ответ,
	// а не ошибка: у пропавшего интернета и молчащего роутера нет шага,
	// который движок мог бы выполнить.
	ErrNoScenario = errors.New("для этой поломки сценария нет")
	// ErrAlreadyRunning -- замок общий с мастером замены: две операции разом
	// оставили бы маршрутизацию в состоянии, которого не ждал никто.
	ErrAlreadyRunning = errors.New("на этом роутере уже идёт починка или замена конфига")
	ErrAutoDeferred   = errors.New("автопочинка отложена до повторной проверки")
	// ErrAutoDisabled -- автозапуск не состоялся: автопочинка этого
	// VPN-туннеля выключена или стоит (лимит попыток, провал до человека).
	ErrAutoDisabled = errors.New("автопочинка этого VPN-туннеля выключена или стоит")
	// ErrNotInAnySet -- VPN-туннель не стоит ни в одном общем наборе правил:
	// через него ничего не идёт, и чинить нечего. Отдельной меткой, чтобы
	// отчёт не пугал «заблокированное не открывается» -- для такого туннеля
	// это неправда.
	ErrNotInAnySet = errors.New("VPN-туннель не входит ни в один общий набор правил — чинить нечего")
)

// MinAgentLadder -- агент, который понимает tunnel_import target_id. Старые
// агенты аргумент молча пропускают и, не найдя туннель по имени, заводят
// НОВЫЙ -- ровно тот мусор, от которого лесенка уходит. Поэтому ступени 2-3
// на агенте старше этого (или неизвестной версии) не выполняются вовсе.
const MinAgentLadder = "v0.54.0"

// notStartedTimeout -- сколько ждать Telegram с правкой «не запускалась».
const notStartedTimeout = 30 * time.Second

// maxRelocations -- сколько других локаций пробует ступень «пересоздать».
// Третья смена страны подряд -- уже не починка, а перебор.
const maxRelocations = 2

// Setting -- настройка автопочинки туннеля, как её видит движок.
type Setting struct {
	Enabled       bool
	Provider      string
	Option        string
	AllowRelocate bool
	Policy        *wire.AutoRepairPolicy
	// TunnelName -- имя VPN-туннеля, для которого настройку включали. Другое
	// имя под тем же id -- VPN-туннель переименовали (или под id уже другой):
	// перезапуск идёт, а выпуск конфига ждёт, пока человек подтвердит
	// автопочинку в приложении (оно и перепишет имя). Пусто -- имя не
	// записано, сверять не с чем.
	TunnelName string
	// RelocateSpent -- страна «Amnezia Premium», которую автопочинка этой
	// настройки уже выпустила при смене локации. Новая страна -- место в
	// подписке, поэтому она одна на настройку навсегда: не пусто -- смены
	// локации больше нет. Повторное включение отметку не снимает (это деньги).
	RelocateSpent string
	// UpdatedBy -- Telegram ID того, кто включил или менял настройку. От его
	// имени автопочинка выпускает конфиг; 0 -- не записано (старые строки).
	UpdatedBy int64
}

// Reporter -- как движок говорит с людьми по ходу починки. Реализация живёт
// в пакете notify (правит сообщения тревоги); nil в Deps -- молчать.
type Reporter interface {
	Begin(ctx context.Context, routerID int64, checkName string) Thread
}

// Thread -- одна починка глазами людей.
type Thread interface {
	Progress(ctx context.Context, text string)
	// Done -- починил: правка; ответ о восстановлении гасится.
	Done(ctx context.Context, text string)
	// NeedHuman -- правка и ответ со звуком; пустой action -- только правка.
	NeedHuman(ctx context.Context, text, action string)
	// NotStarted -- правка «Автопочинка не запускалась: …».
	NotStarted(ctx context.Context, why string)
	// Moved -- факт про трафик без починки (увод и возврат при выключенной
	// автопочинке, v0.64): правка, ответ о восстановлении не гасится.
	Moved(ctx context.Context, text string)
}

// nopThread -- нить без людей: Report не задан.
type nopThread struct{}

func (nopThread) Progress(context.Context, string)          {}
func (nopThread) Done(context.Context, string)              {}
func (nopThread) NeedHuman(context.Context, string, string) {}
func (nopThread) NotStarted(context.Context, string)        {}
func (nopThread) Moved(context.Context, string)             {}

type Deps struct {
	Store *provision.Store
	// Probe -- проверки мастера замены (WaitHandshake, VerifyExit,
	// AnalyzeConf): те же критерии «получилось», без его задания и шагов.
	Probe  replace.Deps
	Source Source
	// Settings -- настройка автопочинки туннеля; ok=false -- строки нет
	// (выключено).
	Settings func(routerID int64, tunnelID string) (Setting, bool)
	// SaveOption -- удачная смена локации запоминается в настройке туннеля.
	SaveOption func(routerID int64, tunnelID, provider, option string)
	// SaveUnconfirmed -- другая локация легла на роутер, но проверку не
	// прошла: настройка и происхождение всё равно указывают на неё (на
	// роутере теперь её конфиг), с отметкой «не подтверждена».
	SaveUnconfirmed func(routerID int64, tunnelID, provider, option string)
	// SpendRelocation записывает, что для настройки выпущена новая страна
	// «Amnezia Premium» (option), -- ДО выпуска: упади бэкенд посреди, отметка
	// уже стоит. Ошибка (или nil) -- страна не выпускается.
	SpendRelocation func(routerID int64, tunnelID, option string) error
	// SourceOff -- источник выключен целиком (v0.61.3: кабинет «Amnezia
	// Premium»): что сделать человеку; "" -- источник работает. Перезапуск
	// (ступень 1) идёт как обычно -- он источника не касается; выпуск
	// (ступени 2-3) не начинается: итог -- эта фраза, без стопа «нужен
	// человек». nil -- выключенных нет.
	SourceOff func(provider string) string
	// Attempts гасит цикл «падает -- чиним»; действует только на автозапуск.
	Attempts    Attempts
	LatestCheck func(routerID int64, check string) (wire.Check, error)
	// Recheck the report and maintenance interlock after waiting for the
	// router's policy snapshot, just before the first automatic mutation.
	AutoStillNeeded func(StartReq) bool
	// LineDead -- звено мертво по своей последней проверке tunnel_<id> (Д3):
	// резервом оно не считается. nil -- мёртвых не знаем.
	LineDead func(routerID int64, tunnelID string) bool
	// Moves -- уводы и возвраты, идущие в фоне; nil -- не считать.
	Moves    *MoveState
	Commands replace.Commander
	Report   Reporter
	// BaseCtx принадлежит процессу, а не запросу: починка переживает
	// возврат HTTP-хендлера, который её запустил.
	BaseCtx   context.Context
	Now       func() time.Time
	AwaitStep time.Duration
	Logger    *slog.Logger
}

type StartReq struct {
	RouterID     int64
	Nickname     string
	CheckName    string
	AgentVersion string
	// Auto -- запуск сторожем, а не кнопкой. Только для него действуют
	// выключатель автопочинки и счётчик попыток: человек, нажавший
	// «Починить», просил явно, и отказывать ему из-за счётчика неверно.
	Auto bool
	// Nonzero only for automatic starts from the durable report worker.
	IncidentAt, TriggerReportAt, LaunchBefore time.Time
	// holdBackup is read from persistent state under the router lock before repair.
	holdBackup bool
	// TunnelName -- имя VPN-туннеля, каким его знает запускающий: автозапуск
	// берёт его из самой проверки, приложение -- из последних событий
	// роутера. Нужно, когда снимок не пришёл и имени взять больше неоткуда.
	// Пустое -- не знает.
	TunnelName string
	// TunnelType -- тип VPN-туннеля (wireguard/amneziawg/vless/sing-box/...).
	TunnelType string
	// By -- Telegram ID нажавшего «Починить». У ручного запуска конфиг
	// выпускается от его имени; 0 -- не знаем (тогда как у автозапуска).
	By int64
}

// renamed -- настройка записана для VPN-туннеля с другим именем. Не знаем
// одного из имён -- сверять не с чем, настройка считается своей.
func (s Setting) renamed(current string) bool {
	stored, cur := strings.TrimSpace(s.TunnelName), strings.TrimSpace(current)
	return stored != "" && cur != "" && stored != cur
}

// pickBackup выбирает линию, которой отдать трафик. Список интерфейсов
// политики уже отсортирован по приоритету, поэтому первый подходящий -- это
// ровно тот, на кого политика уйдёт сама. Интерфейсы без TunnelID (WAN,
// мост, гостевая сеть) не годятся: увести туда значит снять защиту.
//
// dead -- звено мертво по своей проверке (Д3): поднятый интерфейс ещё не значит,
// что туннель везёт трафик. nil -- мёртвых не знаем.
func pickBackup(pol wire.RoutePolicySummary, brokenTunnelID string, dead func(tunnelID string) bool) (string, bool) {
	for _, iface := range pol.Interfaces {
		if iface.TunnelID == "" || iface.TunnelID == brokenTunnelID {
			continue
		}
		if !iface.Available {
			continue
		}
		if dead != nil && dead(iface.TunnelID) {
			continue
		}
		return iface.TunnelID, true
	}
	return "", false
}

// carrierOf -- упал ли резерв, а не первое звено цепочки. Уводить и
// возвращать трафик имеет смысл только для первого звена: оно и несёт трафик,
// когда живо. Упал резерв -- route_policy_promote сделал бы его первым и
// переставил цепочку, которую человек собирал сам.
//
// reserve -- упал резерв. carrier -- звено, через которое трафик идёт сейчас:
// активное и доступное, иначе первое доступное по порядку. Пусто при reserve --
// живого звена нет, и называть лежащее «тем, через что идёт трафик» нельзя.
func carrierOf(pol wire.RoutePolicySummary, brokenTunnelID string) (carrier string, reserve bool) {
	if len(pol.Interfaces) == 0 || pol.Interfaces[0].TunnelID == brokenTunnelID {
		return "", false
	}
	label := func(iface wire.RoutePolicyInterface) string {
		return orID(iface.Name, iface.Bind)
	}
	for _, iface := range pol.Interfaces {
		if iface.Role == "active" && iface.Available && iface.TunnelID != brokenTunnelID {
			return label(iface), true
		}
	}
	for _, iface := range pol.Interfaces {
		if iface.Available && iface.TunnelID != brokenTunnelID {
			return label(iface), true
		}
	}
	return "", true
}

// lineNames -- как VPN-туннели называются для человека. Отчёт о починке
// уходит владельцу в личку, и VPN-туннели в нём обязаны звучать полной формой
// и так, как он их назвал: идентификатор («awg12») он нигде не видел.
type lineNames struct {
	broken string
	// backup -- запасной VPN-туннель, на котором СЕЙЧАС идёт трафик. Пусто --
	// резерва нет или увести не вышло.
	backup string
	// noSnapshot -- снимка от роутера нет (молчит или прислал непонятное):
	// есть ли запасной VPN-туннель и подхватил ли он трафик, неизвестно.
	noSnapshot bool
	// notInSet -- VPN-туннель вне общих наборов правил: через него ничего не
	// идёт.
	notInSet bool
	// failbackFailed -- VPN-туннель починен, но вернуть на него трафик не
	// вышло: трафик остался на запасном.
	failbackFailed bool
	backupHeld     bool
	returnUnknown  bool
	returnDisabled bool
	// reserve -- упал не первый VPN-туннель цепочки, а резерв: уводить и
	// возвращать нечего. carrier -- звено, через которое трафик идёт сейчас;
	// пусто при reserve -- живого звена у трафика нет.
	reserve bool
	carrier string
}

// orID -- первое непустое значение.
func orID(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// agentCanLadder -- понимает ли агент tunnel_import target_id. Неизвестная
// или нечитаемая версия -- «нет»: цена ошибки здесь -- лишний VPN-туннель на
// роутере человека.
func agentCanLadder(version string) bool {
	v := strings.TrimSpace(version)
	if v == "" {
		return false
	}
	if strings.TrimPrefix(strings.TrimPrefix(v, "v"), "V") == strings.TrimPrefix(MinAgentLadder, "v") {
		return true
	}
	return upstream.SoftwareNewerThan(MinAgentLadder, v)
}

// agentTooOldForPromote -- агент старше route_policy_promote: увести и вернуть
// трафик нечем.
func agentTooOldForPromote(version string) bool {
	return upstream.SoftwareNewerThan(version, replace.MinAgentVersion)
}

func (d Deps) baseCtx() context.Context {
	if d.BaseCtx != nil {
		return d.BaseCtx
	}
	return context.Background()
}

func (d Deps) begin(ctx context.Context, req StartReq) Thread {
	if d.Report == nil {
		return nopThread{}
	}
	if th := d.Report.Begin(ctx, req.RouterID, req.CheckName); th != nil {
		return th
	}
	return nopThread{}
}

// Start заводит починку. Все отказы выдаются ДО замка и до первой команды:
// это единственное место, где отказ ничего не стоит.
func (d Deps) Start(req StartReq) (string, error) {
	sc, ok := ScenarioFor(req.CheckName)
	if !ok {
		return d.startServiceRepair(req)
	}
	ctx := d.baseCtx()
	if ctx.Err() != nil || !d.autoStillNeeded(req) {
		return "", ErrAutoDeferred
	}
	if req.Auto && !req.IncidentAt.IsZero() {
		history, err := d.Attempts.load(req.Nickname, req.CheckName)
		if err != nil {
			return "", fmt.Errorf("%w: %v", ErrAutoDeferred, err)
		}
		if !req.IncidentAt.After(history.LastIncident) {
			return "", nil
		}
	}
	set := d.setting(req.RouterID, sc.TunnelID)
	policy := set.effectivePolicy(req)
	// Настройка записана для VPN-туннеля с другим именем: переименовали (или
	// id достался другому). Настройка остаётся, перезапуск идёт как обычно;
	// выпуск конфига ждёт подтверждения человека (см. run).
	renamedTo := ""
	if set.renamed(req.TunnelName) {
		renamedTo = strings.TrimSpace(req.TunnelName)
	}
	// notStarted -- при автозапуске люди уже получили тревогу; почему
	// починка не пошла, дописывается к ней. Ручному запуску ответ виден на
	// экране сразу.
	//
	// Автозапуск зовётся из обработчика отчёта агента: поход в Telegram там
	// держал бы отчёт. Begin -- без сети и синхронно (закрытие проверки
	// ставится сразу), сама правка -- в своей горутине и со сроком.
	notStarted := func(why string) {
		if !req.Auto {
			return
		}
		th := d.begin(ctx, req)
		go func() {
			c, cancel := context.WithTimeout(ctx, notStartedTimeout)
			defer cancel()
			th.NotStarted(c, why)
		}()
	}
	if req.Auto {
		// Выключено -- лесенки нет, тревога уже ушла, а «не запускалась» про
		// выключенное -- шум. Но трафик с мёртвого первого звена на живой резерв
		// уводится и так (Д1): своё задание ему не нужно, экран починки молчит.
		if !set.Enabled {
			if policy.Failover {
				d.stampTry(req)
				d.startMoveOnly(req, sc)
			}
			return "", ErrAutoDisabled
		}
		if !policy.Restart && !policy.Reissue {
			if policy.Failover {
				d.stampTry(req)
				d.startMoveOnly(req, sc)
			}
			return "", ErrAutoDisabled
		}
		if allow, why, tooOften, err := d.Attempts.verdict(req.Nickname, req.CheckName); !allow {
			if err != nil {
				d.logWarn("linkrepair: история попыток не прочиталась — автозапуск отклонён",
					"nickname", req.Nickname, "check", req.CheckName, "err", err)
			}
			cooldown := why == WhyRepairCooldown
			// Потолок попыток -- не новый провал: громкого ответа нет, но что
			// делать, человек читает в той же правке.
			if tooOften {
				why += ". Что делать: " + ActTooOften
			}
			if policy.Failover && cooldown {
				// Save the safety requirement before asking for a snapshot or router lock:
				// retries can arrive through AfterFailedReport with a fresh StartReq.
				if err := d.Attempts.retainBackup(req.Nickname, req.CheckName); err != nil {
					d.logWarn("linkrepair: backup hold intention not saved", "err", err)
				} else {
					d.stampTry(req)
					d.startMoveOnly(req, sc)
				}
			}
			notStarted(why)
			return "", fmt.Errorf("%w: %s", ErrAutoDisabled, why)
		}
	}
	// Порог агента тот же, что у мастера замены: без route_policy_promote
	// увести и вернуть трафик нечем.
	if agentTooOldForPromote(req.AgentVersion) {
		notStarted("агент роутера слишком старый — " + ActAgentOld)
		return "", fmt.Errorf("%w: на роутере агент %s, нужен %s или новее",
			replace.ErrAgentTooOld, req.AgentVersion, replace.MinAgentVersion)
	}
	if !d.Store.TryLock(req.Nickname) {
		notStarted("уже идёт починка или замена конфига")
		return "", ErrAlreadyRunning
	}
	if req.Auto {
		if allow, why, tooOften, err := d.Attempts.verdict(req.Nickname, req.CheckName); !allow {
			cooldown := why == WhyRepairCooldown
			if tooOften {
				why += ". Что делать: " + ActTooOften
			}
			if policy.Failover && cooldown {
				if err := d.Attempts.retainBackup(req.Nickname, req.CheckName); err != nil {
					d.logWarn("linkrepair: backup hold intention not saved", "err", err)
				} else {
					d.stampTry(req)
					d.startMoveOnly(req, sc)
				}
			}
			d.Store.Unlock(req.Nickname)
			notStarted(why)
			if err != nil {
				d.logWarn("linkrepair: attempts under lock", "err", err)
			}
			return "", fmt.Errorf("%w: %s", ErrAutoDisabled, why)
		}

		// Попытка считается с запуска: прерванная итога не напишет. Не
		// записалась -- не стартуем: потолок попыток без записи не работает.
		started, err := d.Attempts.start(req.Nickname, req.CheckName, req.IncidentAt)
		if err != nil {
			d.Store.Unlock(req.Nickname)
			d.logWarn("linkrepair: попытка не записалась — автозапуск отклонён",
				"nickname", req.Nickname, "check", req.CheckName, "err", err)
			notStarted(whyAttemptUnsaved)
			if !req.IncidentAt.IsZero() {
				return "", fmt.Errorf("%w: %s", ErrAutoDeferred, whyAttemptUnsaved)
			}
			return "", fmt.Errorf("%w: %s", ErrAutoDisabled, whyAttemptUnsaved)
		}
		if !started {
			d.Store.Unlock(req.Nickname)
			return "", nil
		}
	}
	job := d.Store.Create(KindLinkRepair, req.Nickname, Steps())
	d.Store.Update(job.ID, func(j *provision.Job) { j.Target = req.CheckName })
	th := d.begin(ctx, req)
	go d.run(job.ID, req, sc, set, renamedTo, th)
	return job.ID, nil
}

func (d Deps) startServiceRepair(req StartReq) (string, error) {
	var details map[string]any
	if d.LatestCheck != nil {
		if chk, err := d.LatestCheck(req.RouterID, req.CheckName); err == nil {
			details = chk.Details
		}
	}
	sc, ok := ServiceScenarioFor(req.CheckName, details)
	if !ok {
		return "", ErrNoScenario
	}
	ctx := d.baseCtx()
	if ctx.Err() != nil || !d.autoStillNeeded(req) {
		return "", ErrAutoDeferred
	}
	if req.Auto && !req.IncidentAt.IsZero() {
		history, err := d.Attempts.load(req.Nickname, req.CheckName)
		if err != nil {
			return "", fmt.Errorf("%w: %v", ErrAutoDeferred, err)
		}
		if !req.IncidentAt.After(history.LastIncident) {
			return "", nil
		}
	}
	if req.Auto {
		if allow, why, _, err := d.Attempts.verdict(req.Nickname, req.CheckName); !allow {
			if err != nil {
				d.logWarn("linkrepair: service attempts unreadable", "nickname", req.Nickname, "check", req.CheckName, "err", err)
			}
			return "", fmt.Errorf("%w: %s", ErrAutoDisabled, why)
		}
	}
	if !d.Store.TryLock(req.Nickname) {
		return "", ErrAlreadyRunning
	}
	if req.Auto {
		started, err := d.Attempts.start(req.Nickname, req.CheckName, req.IncidentAt)
		if err != nil {
			d.Store.Unlock(req.Nickname)
			if !req.IncidentAt.IsZero() {
				return "", fmt.Errorf("%w: %v", ErrAutoDeferred, err)
			}
			return "", fmt.Errorf("%w: %v", ErrAutoDisabled, err)
		}
		if !started {
			d.Store.Unlock(req.Nickname)
			return "", nil
		}
	}
	job := d.Store.Create(KindLinkRepair, req.Nickname, sc.Steps)
	d.Store.Update(job.ID, func(j *provision.Job) { j.Target = req.CheckName })
	th := d.begin(ctx, req)
	go d.runServiceRestart(job.ID, req, sc, th)
	return job.ID, nil
}

func (d Deps) runServiceRestart(jobID string, req StartReq, sc Scenario, th Thread) {
	defer d.Store.Unlock(req.Nickname)
	ctx := d.baseCtx()
	label := "HydraRoute Neo"
	if sc.ServiceName == "hrdns" {
		label = "HydraRoute DNS"
	}
	d.step(jobID, StepServiceRestart, provision.StepActive, "перезапускаю "+label)
	th.Progress(ctx, "Перезапускаю службу "+label+"…")
	if _, err := d.command(ctx, req.RouterID, "service_restart", map[string]any{"name": sc.ServiceName}); err != nil {
		d.step(jobID, StepServiceRestart, provision.StepFailed, err.Error())
		d.Store.Update(jobID, func(j *provision.Job) { j.State = provision.StateFailed })
		if req.Auto {
			_ = d.Attempts.Finish(req.Nickname, req.CheckName, false)
		}
		th.NeedHuman(ctx, "Не удалось перезапустить "+label+": "+err.Error(), "Проверьте состояние службы на роутере.")
		return
	}
	d.step(jobID, StepServiceRestart, provision.StepDone, "перезапущено")
	d.Store.Update(jobID, func(j *provision.Job) { j.State = provision.StateSuccess })
	if req.Auto {
		_ = d.Attempts.Finish(req.Nickname, req.CheckName, true)
	}
	th.Done(ctx, "Служба "+label+" перезапущена.")
}

// run -- лесенка. renamedTo -- новое имя VPN-туннеля, если запускающий уже
// знает, что его переименовали; иначе сверка по снимку.
func (d Deps) run(jobID string, req StartReq, sc Scenario, set Setting, renamedTo string, th Thread) {
	defer d.Store.Unlock(req.Nickname)
	// Выпуск конфига -- от имени того, кто просил: нажавшего «Починить» или
	// включившего автопочинку. Право источник сверяет в момент выпуска:
	// снятый после включения допуск к панели выпуск останавливает.
	issuer := set.UpdatedBy
	if !req.Auto && req.By != 0 {
		issuer = req.By
	}
	ctx := WithIssuer(d.baseCtx(), issuer)
	policy := set.effectivePolicy(req)

	plan, err := d.findPolicies(ctx, req.RouterID, sc.TunnelID)
	brokenName := plan.name
	if err != nil {
		// Снимка нет или VPN-туннель не в наборе -- чинить вслепую нельзя.
		// Имя -- из снимка, иначе от запускающего, иначе id.
		names := lineNames{broken: orID(brokenName, req.TunnelName, sc.TunnelID)}
		action := ""
		if errors.Is(err, ErrNotInAnySet) {
			names.notInSet = true
		} else {
			names.noSnapshot = true
			action = ActRouterSilent
		}
		d.finishFail(ctx, jobID, req, th, StepFailover, names, err, action)
		return
	}
	// Сверка по снимку -- когда запускающий имени не знал.
	if renamedTo == "" && set.renamed(brokenName) {
		renamedTo = brokenName
	}
	names := lineNames{broken: orID(brokenName, req.TunnelName, sc.TunnelID)}
	names.carrier, names.reserve = plan.carrier, plan.reserve
	var log []string // что сделано -- для правок и итоговой фразы

	var trigger wire.Check
	if d.LatestCheck != nil {
		var triggerErr error
		trigger, triggerErr = d.LatestCheck(req.RouterID, req.CheckName)
		if triggerErr != nil {
			d.finishFail(ctx, jobID, req, th, StepFailover, names, errors.New("не удалось прочитать данные сбоя до починки"), ActRouterSilent)
			return
		}
	}

	// Prove the tunnel before the first mutation. Unknown results never clear failure.
	if agentCanExitProbe(req.AgentVersion) && !structuralTrigger(trigger) {
		if _, probeErr := d.Probe.VerifyTunnelExit(ctx, req.RouterID, sc.TunnelID); probeErr == nil {
			if req.Auto {
				if err := d.Attempts.cancelUnmutated(req.Nickname, req.CheckName); err != nil {
					d.logWarn("linkrepair: release read-only attempt", "err", err)
				}
			} else {
				d.manualRepairSucceeded(req)
			}
			d.skip(jobID, "VPN-туннель работает: независимая проверка выхода успешна", StepFailover, StepRestart, StepReissue, StepRecreate, StepFailback)
			d.Store.Update(jobID, func(j *provision.Job) { j.State = provision.StateSuccess })
			th.Done(context.WithoutCancel(ctx), "VPN-туннель «"+names.broken+"» работает: проверка выхода успешна. Перезапуск не понадобился; прежняя проверка могла не получить ответ контрольного адреса.")
			return
		}
	}
	if evidenceErr := d.recordEvidence(req, trigger, plan.snapshot); evidenceErr != nil {
		d.logWarn("linkrepair: incident evidence not saved", "err", evidenceErr)
		d.finishFail(ctx, jobID, req, th, StepFailover, names, errors.New("не удалось сохранить данные сбоя до починки"), ActRouterSilent)
		return
	}
	if !d.autoStillNeeded(req) {
		if err := d.Attempts.cancelUnmutated(req.Nickname, req.CheckName); err != nil {
			d.logWarn("linkrepair: release unstarted attempt", "err", err)
		}
		const why = "Состояние роутера изменилось во время проверки. Автопочинка остановилась до первого изменения."
		d.skip(jobID, why, StepFailover, StepRestart, StepReissue, StepRecreate, StepFailback)
		d.Store.Update(jobID, func(j *provision.Job) { j.State, j.Hint = provision.StateFailed, why })
		th.NotStarted(context.WithoutCancel(ctx), why)
		return
	}

	// Ступень 0. Увести трафик, пока чиним. Резерва может не быть -- это не
	// провал: чинить всё равно надо, человек просто побудет без обхода.
	// Упал резерв -- трафик и так идёт через первое звено, цепочку не трогаем.
	if req.Auto {
		req.holdBackup = d.backupHold(req)
	}
	var moved []policyMove
	if policy.Failover {
		moved = d.failover(ctx, jobID, req, sc.TunnelID, plan, &names, &log)
	} else {
		d.skip(jobID, "автоматическое переключение отключено", StepFailover)
	}
	if d.aborted(ctx, jobID, req, th, names, log) {
		return
	}
	if !d.autoStillNeeded(req) {
		const why = "состояние роутера изменилось — дальнейшие действия пропущены"
		d.skip(jobID, why, StepRestart, StepReissue, StepRecreate, StepFailback)
		if len(moved) == 0 {
			if err := d.Attempts.cancelUnmutated(req.Nickname, req.CheckName); err != nil {
				d.logWarn("linkrepair: release unstarted attempt", "err", err)
			}
		}
		d.Store.Update(jobID, func(j *provision.Job) { j.State, j.Hint = provision.StateFailed, why })
		th.NeedHuman(context.WithoutCancel(ctx), "Автопочинка приостановлена: "+why+"."+trafficText(names), "")
		return
	}

	// Ступень 1. Поднять.
	if policy.Restart {
		th.Progress(ctx, progressText(names, log, "перезапускаю VPN-туннель «"+names.broken+"»"))
		restarted, silent := d.tryRestart(ctx, jobID, req, sc, names)
		if silent {
			d.finishNoAnswer(ctx, jobID, req, th, names, log)
			return
		}
		if restarted {
			d.skip(jobID, "не понадобилось", StepReissue, StepRecreate)
			d.finishOK(ctx, jobID, req, th, moved, sc, names, append(log, textRestarted))
			return
		}
		log = append(log, textRestartNoHelp)
	} else {
		d.skip(jobID, "автоматический перезапуск отключён", StepRestart)
	}
	if d.aborted(ctx, jobID, req, th, names, log) {
		return
	}
	if !policy.Reissue {
		const why = "автоматический выпуск конфига отключён"
		d.skip(jobID, why, StepReissue, StepRecreate)
		d.finishSourceOff(ctx, jobID, req, th, names, log, why)
		return
	}

	// Источник выключен целиком: выпускать не из чего, и это не провал
	// автопочинки -- стоп «нужен человек» не ставится, следующее падение
	// снова получит перезапуск.
	if why := d.sourceOff(set.Provider); why != "" {
		d.skip(jobID, "источник отключён — "+why, StepReissue, StepRecreate)
		d.finishSourceOff(ctx, jobID, req, th, names, log, why)
		return
	}

	// VPN-туннель переименовали: согласие на выпуск конфига давали другому
	// имени. Перезапуск ничего не тратит и уже прошёл; выпуск -- после
	// подтверждения в приложении.
	if renamedTo != "" {
		d.skip(jobID, "VPN-туннель теперь называется «"+renamedTo+"» — выпуск конфига ждёт подтверждения автопочинки в приложении", StepReissue, StepRecreate)
		d.finishNeedHuman(ctx, jobID, req, th, names, log, ActRenamed(renamedTo))
		return
	}

	// Ступени 2-3 требуют агент с target_id и источник.
	if !agentCanLadder(req.AgentVersion) {
		d.skip(jobID, "агент роутера не умеет заменять конфиг на месте", StepReissue, StepRecreate)
		d.finishNeedHuman(ctx, jobID, req, th, names, log, ActAgentOld)
		return
	}
	if set.Provider == "" || d.Source == nil {
		d.skip(jobID, "источник не выбран", StepReissue, StepRecreate)
		d.finishNeedHuman(ctx, jobID, req, th, names, log, ActNoSource)
		return
	}

	// Ступень 2. Тот же конфиг на месте. У «Amnezia Premium» -- только если
	// страна ещё выпущена: отозванную кабинет выпустил бы заново, и это новое
	// место в подписке.
	if set.Provider == "amnezia" {
		if nh := d.checkIssued(ctx, jobID, req, set); nh != nil {
			if d.aborted(ctx, jobID, req, th, names, log) {
				return
			}
			d.skip(jobID, "не понадобилось: источник ждёт человека", StepRecreate)
			d.finishNeedHuman(ctx, jobID, req, th, names, log, nh.Action)
			return
		}
	}
	th.Progress(ctx, progressText(names, log, "выпускаю конфиг заново из "+sourceLabel(set.Provider)))
	ok, nh, _ := d.tryIssue(ctx, jobID, StepReissue, req, sc, names, func() (replace.Issued, error) {
		return d.Source.Issue(ctx, req.RouterID, set.Provider, set.Option)
	})
	if ok {
		d.skip(jobID, "не понадобилось", StepRecreate)
		d.finishOK(ctx, jobID, req, th, moved, sc, names, append(log, textReissued(set.Provider)))
		return
	}
	if noAnswer(nh) {
		d.finishNoAnswer(ctx, jobID, req, th, names, log)
		return
	}
	if nh != nil {
		d.skip(jobID, "не понадобилось: источник ждёт человека", StepRecreate)
		d.finishNeedHuman(ctx, jobID, req, th, names, log, nh.Action)
		return
	}
	log = append(log, textReissueNoHelp)
	if d.aborted(ctx, jobID, req, th, names, log) {
		return
	}

	// Ступень 3. Пересоздать.
	ok, nh, used := d.tryRecreate(ctx, jobID, req, sc, names, set, th, log)
	if ok {
		if set.Provider != "awg3" && used.ID != "" && used.ID != set.Option && d.SaveOption != nil {
			d.SaveOption(req.RouterID, sc.TunnelID, set.Provider, used.ID)
		}
		d.finishOK(ctx, jobID, req, th, moved, sc, names, append(log, textRecreated(set.Provider, optionLabel(used))))
		return
	}
	if noAnswer(nh) {
		d.finishNoAnswer(ctx, jobID, req, th, names, log)
		return
	}
	if nh != nil {
		d.finishNeedHuman(ctx, jobID, req, th, names, log, nh.Action)
		return
	}
	if d.aborted(ctx, jobID, req, th, names, log) {
		return
	}
	d.finishNeedHuman(ctx, jobID, req, th, names, log, lastAction(set))
}

// lastAction -- что сказать человеку, когда не помогла ни одна ступень. Свой
// сервер -- проверить его: локации у него нет. Смена локации уже разрешена
// (и не помогла) -- советовать её разрешить незачем.
func lastAction(set Setting) string {
	switch {
	case set.Provider == "awg3":
		if panel, _, _ := strings.Cut(set.Option, "/"); strings.TrimSpace(panel) != "" {
			return ActVPSPanel(strings.TrimSpace(panel))
		}
		return ActServerDead
	case set.AllowRelocate:
		return ActRelocateNoHelp
	default:
		return ActServerDead
	}
}

// tryRestart -- ступень 1: перезапуск и доказательство. silent -- роутер
// не ответил на перезапуск: занят, и ставить за ним в очередь замену конфига
// нельзя.
func (d Deps) tryRestart(ctx context.Context, jobID string, req StartReq, sc Scenario, names lineNames) (ok, silent bool) {
	d.step(jobID, StepRestart, provision.StepActive, "перезапускаю VPN-туннель «"+names.broken+"»")
	if _, err := d.command(ctx, req.RouterID, "tunnel_restart", map[string]any{"tunnel_id": sc.TunnelID}); err != nil {
		d.step(jobID, StepRestart, provision.StepFailed, "перезапуск не прошёл: "+err.Error())
		return false, errors.Is(err, errNoAnswer)
	}
	verdict, err := d.prove(ctx, req, sc.TunnelID, names.broken)
	if err != nil {
		d.step(jobID, StepRestart, provision.StepFailed, "перезапуск не помог: "+err.Error())
		return false, false
	}
	d.step(jobID, StepRestart, provision.StepDone, "перезапустил, "+verdict)
	return true, false
}

// noAnswer -- ступень кончилась молчанием роутера, а не вердиктом.
func noAnswer(nh *NeedHuman) bool { return nh != nil && errors.Is(nh, errNoAnswer) }

// MinAgentExitProbe -- агент, который меряет адрес выхода по конкретному
// VPN-туннелю (exit_ip_probe tunnel_id, v0.47). Старше -- мерить нечем:
// check_via_tunnel идёт через активное звено набора правил, а после увода
// это резерв. Тогда доказательство -- только свежий обмен ключами.
const MinAgentExitProbe = replace.MinAgentExitProbe

func isProxyTunnelType(tt string) bool {
	switch strings.ToLower(strings.TrimSpace(tt)) {
	case "singbox", "sing-box", "awgm-box", "vless", "vmess", "trojan", "hysteria", "hysteria2", "tuic", "shadowsocks", "ss", "xray", "desync":
		return true
	default:
		return false
	}
}

// prove -- доказательство ступени: свежий обмен ключами и выход через
// ИМЕННО этот VPN-туннель, отличный от прямого. Для proxy-туннелей (sing-box/vless и т.д.)
// рукопожатие WireGuard неприменимо — доказывается только фактический выход.
func (d Deps) prove(ctx context.Context, req StartReq, tunnelID, name string) (string, error) {
	proxy := isProxyTunnelType(req.TunnelType)
	if !proxy {
		if err := d.Probe.WaitHandshake(ctx, req.RouterID, tunnelID, name); err != nil {
			if ctx.Err() != nil {
				return "", errStopped
			}
			return "", err
		}
	}
	if !agentCanExitProbe(req.AgentVersion) {
		if proxy {
			return "", errors.New("агент роутера старше " + MinAgentExitProbe + " и не умеет проверять выход такого VPN-туннеля")
		}
		return "ключами обменялся (адрес выхода этот агент мерить не умеет)", nil
	}
	verdict, err := d.Probe.VerifyTunnelExit(ctx, req.RouterID, tunnelID)
	if err != nil {
		if ctx.Err() != nil {
			return "", errStopped
		}
		return "", err
	}
	return verdict, nil
}

// errStopped -- бэкенд останавливается: ступень не провалена, её прервали.
var errStopped = errors.New("починка прервана: сервер приложения перезапускается")

// tryIssue -- ступени 2 и 3: выпустить конфиг, проверить, положить в ТОТ ЖЕ
// VPN-туннель (target_id), доказать. nh != nil -- источник ждёт человека.
// tryIssue выпускает конфиг и кладёт его в VPN-туннель на месте. imported --
// конфиг на роутер лёг (агент подтвердил замену), даже если потом не
// доказан: тогда на роутере уже он, и запись об источнике обязана идти за
// ним (см. SaveUnconfirmed).
func (d Deps) tryIssue(ctx context.Context, jobID, step string, req StartReq, sc Scenario, names lineNames, issue func() (replace.Issued, error)) (ok bool, nh *NeedHuman, imported bool) {
	d.step(jobID, step, provision.StepActive, "выпускаю конфиг")
	issued, err := issue()
	if err != nil {
		if errors.As(err, &nh) {
			d.logWarn("linkrepair: источник ждёт человека", "step", step, "err", nh.Cause)
			d.step(jobID, step, provision.StepFailed, "источник не выдал конфиг — "+nh.Action)
			return false, nh, false
		}
		// Сырые ошибки источника (кабинет, база) -- оператору в лог.
		d.logWarn("linkrepair: источник не выдал конфиг", "step", step, "err", err)
		d.step(jobID, step, provision.StepFailed, "источник не выдал конфиг")
		return false, nil, false
	}
	if len(issued.Conf) == 0 {
		d.step(jobID, step, provision.StepFailed, "источник вернул пустой конфиг")
		return false, nil, false
	}
	detail, analyzedVersion, _, err := d.Probe.AnalyzeConfVersion(ctx, req.RouterID, issued.Conf)
	if err != nil {
		d.step(jobID, step, provision.StepFailed, detail)
		return false, nil, false
	}
	if ctx.Err() != nil {
		d.step(jobID, step, provision.StepFailed, errStopped.Error())
		return false, nil, false
	}
	backend := issued.Backend
	if backend == "" || backend == "nativewg" {
		backend = wire.SelectAWGImportBackend(issued.Conf, analyzedVersion)
	}
	d.step(jobID, step, provision.StepActive, "кладу конфиг в VPN-туннель «"+names.broken+"»")
	if _, err := d.command(ctx, req.RouterID, "tunnel_import", map[string]any{
		"conf":      base64.StdEncoding.EncodeToString(issued.Conf),
		"name":      issued.TunnelName,
		"replace":   true,
		"backend":   backend,
		"target_id": sc.TunnelID,
	}); err != nil {
		d.step(jobID, step, provision.StepFailed, "заменить конфиг на роутере не вышло: "+err.Error())
		if errors.Is(err, errNoAnswer) {
			// Выполнил ли роутер замену, неизвестно: это не «не помогло», и
			// следующая ступень (вторая замена в очередь за первой, новая
			// страна) не начинается.
			return false, &NeedHuman{Cause: errNoAnswer, Action: ActRouterLate}, false
		}
		return false, nil, false
	}
	verdict, err := d.prove(ctx, req, sc.TunnelID, names.broken)
	if err != nil {
		d.step(jobID, step, provision.StepFailed, "конфиг заменён, но "+err.Error())
		return false, nil, true
	}
	d.step(jobID, step, provision.StepDone, "конфиг заменён, "+verdict)
	return true, nil, true
}

// checkIssued -- страна настройки «Amnezia Premium» всё ещё выпущена. Не
// выпущена (отозвали) или список не получен -- ступень 2 не выпускает: без
// проверки «тот же конфиг» мог бы занять новое место в подписке.
func (d Deps) checkIssued(ctx context.Context, jobID string, req StartReq, set Setting) *NeedHuman {
	opts, err := d.Source.Options(ctx, req.RouterID, set.Provider)
	if ctx.Err() != nil {
		// Остановка, а не отказ кабинета: «обновите ключ» здесь неправда.
		d.step(jobID, StepReissue, provision.StepFailed, errStopped.Error())
		return &NeedHuman{Cause: errStopped, Action: ActAborted}
	}
	if err != nil {
		var nh *NeedHuman
		if errors.As(err, &nh) {
			d.step(jobID, StepReissue, provision.StepFailed, "кабинет не дал список стран — "+nh.Action)
			return nh
		}
		d.logWarn("linkrepair: список стран не получен", "err", err)
		d.step(jobID, StepReissue, provision.StepFailed, "кабинет не дал список стран — выпускать вслепую не стал")
		return &NeedHuman{Cause: err, Action: ActAmneziaKey}
	}
	label := set.Option
	for _, o := range opts {
		if o.ID != set.Option {
			continue
		}
		label = optionLabel(o)
		if o.Issued {
			return nil
		}
	}
	d.step(jobID, StepReissue, provision.StepFailed, "страна «"+label+"» больше не выпущена в кабинете — новое место в подписке не беру")
	return &NeedHuman{Cause: errors.New("страна не выпущена"), Action: ActCountryRevoked(label)}
}

// relocateNewOnce -- у кабинета выпущенная страна -- это ключ, который уже
// стоит на другом устройстве или в другом VPN-туннеле («Amnezia Premium»):
// поставить его сюда -- сломать оба места. Смена локации берёт только ещё
// не выпущенную страну, а она -- место в подписке, поэтому одна на настройку
// навсегда. У «HideMy.name» код открывает все серверы разом.
func relocateNewOnce(provider string) bool { return provider == "amnezia" }

// tryRecreate -- ступень 3. Свой сервер: новый пир. Кабинет: другая
// локация -- только если человек разрешил её менять. used -- вариант,
// который помог.
func (d Deps) tryRecreate(ctx context.Context, jobID string, req StartReq, sc Scenario, names lineNames, set Setting, th Thread, log []string) (ok bool, nh *NeedHuman, used Option) {
	if set.Provider == "awg3" {
		th.Progress(ctx, progressText(names, log, "завожу новое подключение на своём сервере"))
		ok, nh, _ := d.tryIssue(ctx, jobID, StepRecreate, req, sc, names, func() (replace.Issued, error) {
			return d.Source.Fresh(ctx, req.RouterID, set.Provider, set.Option)
		})
		return ok, nh, Option{ID: set.Option}
	}
	if !set.AllowRelocate {
		d.skip(jobID, "смена локации не разрешена", StepRecreate)
		return false, nil, Option{}
	}
	opts, err := d.Source.Options(ctx, req.RouterID, set.Provider)
	if err != nil {
		if errors.As(err, &nh) {
			d.step(jobID, StepRecreate, provision.StepFailed, "кабинет не дал список локаций — "+nh.Action)
			return false, nh, Option{}
		}
		d.logWarn("linkrepair: варианты кабинета не получены", "err", err)
		d.step(jobID, StepRecreate, provision.StepFailed, "кабинет не дал список локаций")
		return false, nil, Option{}
	}
	if relocateNewOnce(set.Provider) {
		return d.tryNewCountry(ctx, jobID, req, sc, names, set, th, log, opts)
	}
	var cands []Option
	for _, o := range opts {
		if o.ID == "" || o.ID == set.Option {
			continue
		}
		cands = append(cands, o)
	}
	if len(cands) == 0 {
		d.step(jobID, StepRecreate, provision.StepFailed, "другой локации у кабинета нет")
		return false, nil, Option{}
	}
	// Отказ кабинета по одной локации -- не повод бросать остальные: человек
	// нужен, только если не помогла ни одна. Тогда -- действие последнего
	// отказа.
	var lastNH *NeedHuman
	for i, opt := range cands {
		if i == maxRelocations || ctx.Err() != nil {
			break
		}
		th.Progress(ctx, progressText(names, log, "пробую локацию «"+optionLabel(opt)+"»"))
		ok, nh, imported := d.tryIssue(ctx, jobID, StepRecreate, req, sc, names, func() (replace.Issued, error) {
			return d.Source.Issue(ctx, req.RouterID, set.Provider, opt.ID)
		})
		if ok {
			return true, nil, opt
		}
		if imported {
			d.saveUnconfirmed(req, sc, set.Provider, opt.ID)
		}
		if noAnswer(nh) {
			return false, nh, Option{}
		}
		if nh != nil {
			lastNH = nh
		}
	}
	return false, lastNH, Option{}
}

// tryNewCountry -- смена локации у «Amnezia Premium»: одна ещё не выпущенная
// страна, один раз на настройку. Отметка пишется до выпуска; не записалась --
// страна не выпускается (иначе следующая починка выпустила бы ещё одну).
func (d Deps) tryNewCountry(ctx context.Context, jobID string, req StartReq, sc Scenario, names lineNames, set Setting, th Thread, log []string, opts []Option) (bool, *NeedHuman, Option) {
	if spent := strings.TrimSpace(set.RelocateSpent); spent != "" {
		label := spent
		for _, o := range opts {
			if o.ID == spent {
				label = optionLabel(o)
			}
		}
		d.step(jobID, StepRecreate, provision.StepFailed,
			"новую страну («"+label+"») автопочинка уже выпускала — вторую не выпускаю: это ещё одно место в подписке")
		return false, &NeedHuman{Cause: errors.New("новая страна уже выпускалась"), Action: ActRelocateSpent}, Option{}
	}
	var opt Option
	for _, o := range opts {
		if o.ID != "" && o.ID != set.Option && !o.Issued {
			opt = o
			break
		}
	}
	if opt.ID == "" {
		d.step(jobID, StepRecreate, provision.StepFailed,
			"все страны уже выпущены — их ключи стоят в других местах, а один ключ в двух местах ломает оба")
		return false, &NeedHuman{Cause: errors.New("невыпущенной страны нет"), Action: ActNoNewCountry}, Option{}
	}
	// Подписка заполнена -- кабинет новую страну не выдаст, а отметка уже
	// сожгла бы единственную смену страны. Спросить до отметки.
	if nh := d.checkRoom(ctx, jobID, req, set); nh != nil {
		return false, nh, Option{}
	}
	notIssued := &NeedHuman{Cause: errors.New("отметка о новой стране не записалась"), Action: ActNewCountryNotIssued}
	if d.SpendRelocation == nil {
		d.step(jobID, StepRecreate, provision.StepFailed, "отметку о новой стране записать некуда — новую страну не выпускаю")
		return false, notIssued, Option{}
	}
	if err := d.SpendRelocation(req.RouterID, sc.TunnelID, opt.ID); err != nil {
		d.logWarn("linkrepair: отметка о новой стране не записалась", "err", err)
		d.step(jobID, StepRecreate, provision.StepFailed, "отметка о новой стране не записалась — новую страну не выпускаю")
		return false, notIssued, Option{}
	}
	th.Progress(ctx, progressText(names, log, "выпускаю новую страну «"+optionLabel(opt)+"»"))
	ok, nh, imported := d.tryIssue(ctx, jobID, StepRecreate, req, sc, names, func() (replace.Issued, error) {
		return d.Source.Issue(ctx, req.RouterID, set.Provider, opt.ID)
	})
	if ok {
		return true, nil, opt
	}
	if imported {
		d.saveUnconfirmed(req, sc, set.Provider, opt.ID)
	}
	if nh == nil && ctx.Err() == nil {
		// Пробовалась одна страна: «другие локации тоже не помогли» -- неправда.
		nh = &NeedHuman{Cause: errors.New("новая страна не помогла"), Action: ActNewCountryNoHelp(optionLabel(opt))}
	}
	return false, nh, Option{}
}

// checkRoom -- в подписке есть место под новую страну. Нет места, кабинет
// не ответил или бэкенд останавливается -- новая страна не выпускается и
// отметка о смене страны не ставится.
func (d Deps) checkRoom(ctx context.Context, jobID string, req StartReq, set Setting) *NeedHuman {
	room, err := d.Source.HasRoom(ctx, req.RouterID, set.Provider)
	if ctx.Err() != nil {
		d.step(jobID, StepRecreate, provision.StepFailed, errStopped.Error())
		return &NeedHuman{Cause: errStopped, Action: ActAborted}
	}
	if err != nil {
		var nh *NeedHuman
		if errors.As(err, &nh) {
			d.step(jobID, StepRecreate, provision.StepFailed, "кабинет не сказал, есть ли место в подписке — "+nh.Action)
			return nh
		}
		d.logWarn("linkrepair: место в подписке не узнать", "err", err)
		d.step(jobID, StepRecreate, provision.StepFailed, "кабинет не сказал, есть ли место в подписке — новую страну не выпускаю")
		return &NeedHuman{Cause: err, Action: ActAmneziaKey}
	}
	if !room {
		d.step(jobID, StepRecreate, provision.StepFailed,
			"подписка «Amnezia Premium» заполнена — новую страну не выпускаю, смена страны не потрачена")
		return &NeedHuman{Cause: errors.New("подписка заполнена"), Action: ActSubscriptionFull}
	}
	return nil
}

// saveUnconfirmed -- на роутер лёг конфиг другой локации, но проверку он не
// прошёл: запись об источнике всё равно идёт за ним.
func (d Deps) saveUnconfirmed(req StartReq, sc Scenario, provider, option string) {
	if d.SaveUnconfirmed != nil && provider != "awg3" && option != "" {
		d.SaveUnconfirmed(req.RouterID, sc.TunnelID, provider, option)
	}
}

// optionLabel -- как вариант кабинета называется для человека.
func optionLabel(o Option) string { return orID(o.Label, o.ID) }

// aborted -- бэкенд останавливается: дальше ступени не идут, трафик остаётся
// там, где он сейчас. Это не вердикт автопочинке, поэтому стоп не ставится.
func (d Deps) aborted(ctx context.Context, jobID string, req StartReq, th Thread, names lineNames, log []string) bool {
	if ctx.Err() == nil {
		return false
	}
	d.skip(jobID, errStopped.Error(), StepRestart, StepReissue, StepRecreate)
	d.skipFailback(jobID, names)
	d.Store.Update(jobID, func(j *provision.Job) {
		// Подсказка -- «что делать»: без неё экран починки показал бы голое
		// «Не получилось». Сделать можно одно -- запустить снова.
		j.State = provision.StateFailed
		j.Hint = ActAborted
	})
	th.NeedHuman(context.WithoutCancel(ctx), failText(names, log), "")
	return true
}

// failover -- ступень 0: увести трафик с упавшего VPN-туннеля в каждом
// наборе правил, где он первое звено. Резерва может не быть -- это не
// провал: чинить всё равно надо, человек просто побудет без обхода. Упал
// резерв -- трафик и так идёт через первое звено, цепочку не трогаем.
// Отказ увода в наборе -- не повод бросать починку: там трафик остаётся,
// где был, и возвращать в нём потом нечего. Молчание -- не отказ: роутер
// мог команду и не получить.
func (d Deps) failover(ctx context.Context, jobID string, req StartReq, tunnelID string, plan policyPlan, names *lineNames, log *[]string) []policyMove {
	if plan.reserve {
		d.step(jobID, StepFailover, provision.StepDone, textCarrier(plan.carrier))
		return nil
	}
	cands := d.backups(req.RouterID, plan, tunnelID)
	if len(cands) == 0 {
		d.step(jobID, StepFailover, provision.StepDone, "запасного VPN-туннеля нет — чиним как есть")
		return nil
	}
	cands = d.verifiedMoveCandidates(ctx, req, cands)
	if len(cands) == 0 {
		d.step(jobID, StepFailover, provision.StepSkipped, "не удалось подтвердить выход через запасной VPN-туннель")
		return nil
	}
	if !d.autoStillNeeded(req) || ctx.Err() != nil {
		d.step(jobID, StepFailover, provision.StepSkipped, "состояние роутера изменилось во время проверки")
		return nil
	}
	rec, _, err := d.loadMoved(req.Nickname, req.CheckName)
	if err == nil {
		err = d.recordPlannedMoves(req, plan, cands, &rec)
	}
	if err != nil {
		d.logWarn("linkrepair: planned failover write failed", "check", req.CheckName, "err", err)
		d.step(jobID, StepFailover, provision.StepFailed, "не удалось записать исходный порядок VPN-туннелей для возврата")
		return nil
	}
	all := make([]string, 0, len(cands))
	for _, c := range cands {
		all = append(all, c.backupNm)
	}
	d.step(jobID, StepFailover, provision.StepActive, "уводим трафик на запасной VPN-туннель «"+joinBackupNames(all)+"»")
	var moved []policyMove
	var refused, unproven []string
	var lastErr error
	for _, c := range cands {
		proven, err := d.promoteBackup(ctx, req, c, &rec)
		if err != nil {
			if ctx.Err() != nil {
				if serr := d.saveMoved(req.Nickname, req.CheckName, rec); serr != nil {
					d.logWarn("linkrepair: failover interruption write failed", "check", req.CheckName, "err", serr)
				}
				d.step(jobID, StepFailover, provision.StepFailed, errStopped.Error())
				return moved
			}
			if !errors.Is(err, errNoAnswer) {
				rec.Moves = slices.DeleteFunc(rec.Moves, func(m movedEntry) bool { return m.Policy == c.policy })
			}
			refused, lastErr = append(refused, c.backupNm), err
			continue
		}
		moved = append(moved, policyMove{policy: c.policy, backup: c.backup, backupName: c.backupNm})
		if !proven {
			unproven = append(unproven, c.backupNm)
			continue
		}
	}
	if err := d.saveMoved(req.Nickname, req.CheckName, rec); err != nil {
		d.logWarn("linkrepair: failover acknowledgement write failed", "check", req.CheckName, "err", err)
	}
	movedNames := make([]string, 0, len(moved))
	for _, m := range moved {
		if !slices.Contains(unproven, m.backupName) {
			movedNames = append(movedNames, m.backupName)
		}
	}
	names.backup = joinBackupNames(movedNames)
	if len(unproven) > 0 {
		what := "порядок изменён, выход через запасной VPN-туннель «" + joinBackupNames(unproven) + "» не подтверждён"
		d.step(jobID, StepFailover, provision.StepFailed, what)
		*log = append(*log, what)
		return moved
	}
	if len(refused) > 0 {
		r := joinBackupNames(refused)
		what := "роутер не дал увести трафик на запасной VPN-туннель «" + r + "»"
		if errors.Is(lastErr, errNoAnswer) {
			what = "роутер не подтвердил увод трафика на запасной VPN-туннель «" + r + "»"
		}
		if len(moved) == 0 {
			d.step(jobID, StepFailover, provision.StepFailed, what+" ("+lastErr.Error()+") — чиним как есть")
			*log = append(*log, what)
			return nil
		}
		d.step(jobID, StepFailover, provision.StepDone, "трафик идёт через запасной VPN-туннель «"+names.backup+"»; "+what)
		*log = append(*log, textMovedTo(names.backup), what)
		return moved
	}
	d.step(jobID, StepFailover, provision.StepDone, "трафик идёт через запасной VPN-туннель «"+names.backup+"»")
	*log = append(*log, textMovedTo(names.backup))
	return moved
}

// backupCand -- на кого уводить трафик в одном наборе правил.
type backupCand struct {
	policy   string
	backup   string
	backupNm string
}

// backups -- живой резерв в каждом наборе, где VPN-туннель первое звено.
func (d Deps) backups(routerID int64, plan policyPlan, tunnelID string) []backupCand {
	dead := func(id string) bool { return d.lineDead(routerID, id) }
	var cands []backupCand
	for _, p := range plan.active {
		if b, ok := pickBackup(p, tunnelID, dead); ok {
			cands = append(cands, backupCand{p.Name, b, ifaceName(p, b)})
		}
	}
	return cands
}

// finishOK -- ступень доказана: вернуть трафик (если уводили), снять стоп,
// сказать людям.
func (d Deps) finishOK(ctx context.Context, jobID string, req StartReq, th Thread, moved []policyMove, sc Scenario, names lineNames, log []string) {
	if len(moved) > 0 && !d.setting(req.RouterID, sc.TunnelID).effectivePolicy(req).Failback {
		names.returnDisabled = true
		d.skip(jobID, "автоматический возврат отключён", StepFailback)
	} else if len(moved) > 0 && req.Auto && (d.backupHold(req) || d.Attempts.recurrent(req.Nickname, req.CheckName)) && d.backupsProven(ctx, req, moved) {
		names.backupHeld = true
		d.holdRecordedMoves(req)
		d.skip(jobID, "повторный сбой: трафик остаётся на проверенном запасном VPN-туннеле", StepFailback)
	} else if len(moved) > 0 {
		d.step(jobID, StepFailback, provision.StepActive, "возвращаю трафик на VPN-туннель «"+names.broken+"»")
		stuck, changed, lastErr := d.restoreAfterRepair(ctx, req, sc.TunnelID, moved)
		switch {
		case changed:
			names.returnUnknown = true
			d.step(jobID, StepFailback, provision.StepSkipped, "текущий порядок отличается от запланированного или не подтверждён; возврат отложен")
		case len(stuck) > 0:
			// VPN-туннель починен, трафик на рабочем запасном -- это не
			// провал починки, но человеку сказать надо.
			d.step(jobID, StepFailback, provision.StepFailed, "вернуть трафик не вышло: "+lastErr.Error())
			names.failbackFailed = true
			names.backup = joinBackupNames(stuck)
			names.returnUnknown = true
		case !d.verifyExit(ctx, req, sc.TunnelID):
			names.returnUnknown = true
			d.step(jobID, StepFailback, provision.StepFailed, "порядок восстановлен, выход через VPN-туннель требует подтверждения")
		default:
			d.step(jobID, StepFailback, provision.StepDone, "трафик снова идёт через VPN-туннель «"+names.broken+"»")
		}
	} else if names.reserve {
		d.step(jobID, StepFailback, provision.StepDone, "возвращать нечего — "+textCarrier(names.carrier))
	} else {
		d.step(jobID, StepFailback, provision.StepDone, "возвращать нечего — запасного VPN-туннеля не было")
	}
	if req.Auto {
		d.finishAttempt(req, true)
	} else {
		d.manualRepairSucceeded(req)
	}
	d.Store.Update(jobID, func(j *provision.Job) { j.State = provision.StateSuccess })
	th.Done(context.WithoutCancel(ctx), doneText(names, log))
}

// finishNeedHuman -- лесенка кончилась без доказанной ступени: трафик
// остаётся на резерве (если он был), VPN-туннель -- как есть. Ничего не
// откатывается «назад на сломанный» (D2).
func (d Deps) finishNeedHuman(ctx context.Context, jobID string, req StartReq, th Thread, names lineNames, log []string, action string) {
	d.skipFailback(jobID, names)
	if req.Auto {
		d.finishAttempt(req, false)
	}
	text := failText(names, log)
	d.Store.Update(jobID, func(j *provision.Job) {
		// Подсказка -- «что делать» на экране починки: только действие.
		j.State = provision.StateFailed
		j.Hint = action
	})
	th.NeedHuman(context.WithoutCancel(ctx), text, action)
}

// finishNoAnswer -- роутер не ответил на команду лесенки вовремя: он на связи
// (снимок пришёл), но занят. Вердикта нет: стоп не ставится, дальше ступени
// не идут, трафик остаётся там, где он сейчас.
func (d Deps) finishNoAnswer(ctx context.Context, jobID string, req StartReq, th Thread, names lineNames, log []string) {
	d.skip(jobID, "не начинал — роутер не ответил вовремя", StepRestart, StepReissue, StepRecreate)
	d.skipFailback(jobID, names)
	if req.Auto {
		d.finishAttempt(req, true)
	}
	d.Store.Update(jobID, func(j *provision.Job) {
		j.State = provision.StateFailed
		j.Hint = ActRouterLate
	})
	th.NeedHuman(context.WithoutCancel(ctx), lateText(names, log), ActRouterLate)
}

// finishFail -- провал до лесенки (снимок, увод): шаг step провален с
// причиной, остальные ступени не начинались.
func (d Deps) finishFail(ctx context.Context, jobID string, req StartReq, th Thread, step string, names lineNames, cause error, action string) {
	d.step(jobID, step, provision.StepFailed, cause.Error())
	d.skip(jobID, "не начинали", StepRestart, StepReissue, StepRecreate)
	d.skipFailback(jobID, names)
	if req.Auto {
		// Роутер молчит или VPN-туннель вне наборов правил -- это не вердикт
		// автопочинке (ремонта не было): попытка считается, но стоп не
		// ставится, следующая тревога снова может её запустить.
		d.finishAttempt(req, names.noSnapshot || names.notInSet)
	}
	text := failText(names, nil)
	d.Store.Update(jobID, func(j *provision.Job) {
		// Подсказка -- только действие; причина -- в шаге step.
		j.State = provision.StateFailed
		j.Hint = action
	})
	th.NeedHuman(context.WithoutCancel(ctx), text, action)
}

// whyAttemptUnsaved -- автозапуск не начат: попытка не записалась в историю.
const whyAttemptUnsaved = "не смог записать попытку в историю"

// sourceOff -- что сделать человеку, если источник настройки выключен
// целиком (Deps.SourceOff); "" -- работает или источника нет.
func (d Deps) sourceOff(provider string) string {
	if d.SourceOff == nil || provider == "" {
		return ""
	}
	return d.SourceOff(provider)
}

// finishSourceOff -- перезапуск не помог, а источник выключен целиком:
// выпуска нет. Как у finishNoAnswer, стопа нет (попытка -- без провала):
// иначе VPN-туннель с таким источником лишился бы и перезапуска до
// вмешательства человека.
func (d Deps) finishSourceOff(ctx context.Context, jobID string, req StartReq, th Thread, names lineNames, log []string, action string) {
	d.skipFailback(jobID, names)
	if req.Auto {
		d.finishAttempt(req, true)
	}
	d.Store.Update(jobID, func(j *provision.Job) {
		j.State = provision.StateFailed
		j.Hint = action
	})
	th.NeedHuman(context.WithoutCancel(ctx), failText(names, log), action)
}

// finishAttempt -- итог автозапуска в историю попыток. Не записался --
// оператору в лог: стоп «нужен человек» тогда не поставлен.
func (d Deps) finishAttempt(req StartReq, ok bool) {
	if err := d.Attempts.Finish(req.Nickname, req.CheckName, ok); err != nil {
		d.logWarn("linkrepair: итог попытки не записался", "nickname", req.Nickname, "check", req.CheckName, "ok", ok, "err", err)
	}
}

func (d Deps) skipFailback(jobID string, names lineNames) {
	if names.reserve {
		d.skip(jobID, "возвращать нечего — "+textCarrier(names.carrier), StepFailback)
		return
	}
	if names.backup != "" {
		d.skip(jobID, "трафик остаётся на запасном VPN-туннеле «"+names.backup+"»", StepFailback)
		return
	}
	d.skip(jobID, "возвращать нечего", StepFailback)
}

// skip помечает пропущенными шаги, которые ещё не начинались.
func (d Deps) skip(jobID, detail string, steps ...string) {
	d.Store.Update(jobID, func(j *provision.Job) {
		for i := range j.Steps {
			for _, name := range steps {
				if j.Steps[i].Name == name && j.Steps[i].Status == provision.StepPending {
					j.Steps[i].Status = provision.StepSkipped
					j.Steps[i].Detail = detail
				}
			}
		}
	})
}

func (d Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d Deps) autoStillNeeded(req StartReq) bool {
	return !req.Auto || d.AutoStillNeeded == nil || d.AutoStillNeeded(req)
}

func (d Deps) setting(routerID int64, tunnelID string) Setting {
	if d.Settings != nil {
		if s, found := d.Settings(routerID, tunnelID); found {
			return s
		}
	}
	return Setting{}
}

func (s Setting) effectivePolicy(req StartReq) wire.AutoRepairPolicy {
	if req.Auto && s.Policy != nil {
		return *s.Policy
	}
	return wire.DefaultAutoRepairPolicy()
}

// Сроки ответа агента на действия лесенки -- копия
// internal/agent/actions.AnswerBudget (срок действия плюс внеплановый отчёт
// после действий с туннелем); тест budget_test.go сверяет их. agentImportBudget
// -- самое долгое действие лесенки: ждать его меньше -- считать «не помогло»
// замену, которая ещё идёт. tunnel_restart отвечает после внепланового
// отчёта (до 30 с сверх 45 с действия, M-1).
const (
	agentImportBudget  = 300 * time.Second
	agentRestartBudget = 75 * time.Second
	agentDefaultBudget = 45 * time.Second
	// minQueueLife -- нижняя граница срока команды в очереди: при коротком
	// ожидании (песочница, тесты) агент всё равно успевает её забрать.
	minQueueLife = 30 * time.Second
)

// agentBudget -- сколько агент может выполнять действие action.
func agentBudget(action string) time.Duration {
	switch action {
	case "tunnel_import":
		return agentImportBudget
	case "tunnel_restart":
		return agentRestartBudget
	}
	return agentDefaultBudget
}

// queueLife -- сколько команда ждёт выдачи агенту: ожидание ответа минус
// срок действия у агента. Выданная в последний момент команда успевает
// ответить, пока её ждут, а не выполняется после того, как починка ушла
// дальше.
func queueLife(action string, wait time.Duration) time.Duration {
	if life := wait - agentBudget(action); life > minQueueLife {
		return life
	}
	return minQueueLife
}

func (d Deps) awaitStep() time.Duration {
	if d.AwaitStep > 0 {
		return d.AwaitStep
	}
	return agentImportBudget + time.Minute
}

func newCmdID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("идентификатор команды не сгенерировался: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// command отправляет агенту команду и ждёт ответа. Механика та же, что у
// мастера замены: очередь и ожидание -- единственный способ поговорить с
// роутером, и заводить второй здесь незачем.
func (d Deps) command(ctx context.Context, routerID int64, action string, args map[string]any) (*wire.CommandResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id, err := newCmdID()
	if err != nil {
		return nil, err
	}
	// Срок жизни в очереди -- ожидание минус срок действия у агента (см.
	// queueLife): команда, которую уже не дождутся, агенту не выдаётся и
	// не выполняется тайком (очередь выбрасывает протухшие при выдаче).
	issued := d.now().UTC()
	wait := d.awaitStep()
	cmd := wire.Command{ID: id, Action: action, Args: args, IssuedAt: issued, ExpiresAt: issued.Add(queueLife(action, wait))}
	if err := d.Commands.Enqueue(routerID, cmd); err != nil {
		d.logCommandFailure(action, "enqueue", err.Error())
		return nil, errors.New(replace.CommandNotSent)
	}
	res, ok := d.Commands.AwaitResult(ctx, routerID, id, wait)
	if !ok || res == nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		d.logCommandFailure(action, "no answer", "")
		return nil, errNoAnswer
	}
	importedPartial := action == "tunnel_import" && res.Status == "partial"
	if res.Status != "ok" && !importedPartial {
		d.logCommandFailure(action, res.Status, res.Output)
		return nil, errors.New(replace.RouterFailure(true, res.Status))
	}
	return res, nil
}

// errNoAnswer -- роутер не ответил на команду: выполнил ли он её, неизвестно.
var errNoAnswer = errors.New(replace.RouterFailure(false, ""))

// logCommandFailure -- то, что владельцу не показывают (какая команда, с
// каким статусом, что ответил агент), остаётся оператору в логе. Причина
// провала уходит в личку, и сырому ответу агента там не место.
func (d Deps) logCommandFailure(action, status, output string) {
	d.logWarn("linkrepair command failed", "action", action, "status", status, "output", strings.TrimSpace(output))
}

func (d Deps) logWarn(msg string, args ...any) {
	if d.Logger != nil {
		d.Logger.Warn(msg, args...)
	}
}

func (d Deps) step(jobID, name string, status provision.StepStatus, detail string) {
	d.Store.Update(jobID, func(j *provision.Job) {
		for i := range j.Steps {
			if j.Steps[i].Name == name {
				j.Steps[i].Status = status
				j.Steps[i].Detail = detail
				return
			}
		}
	})
}

// findPolicies находит все общие наборы правил, где стоит упавший
// VPN-туннель, и делит их на те, где он первое звено (увод и возврат), и
// те, где он резерв (не трогаются). Снимок спрашивается у агента: бэкенд
// состав наборов не хранит.
//
// plan.name -- имя упавшего VPN-туннеля из того же снимка. Оно нужно и тогда, когда
// набора не нашлось: причина уходит владельцу в личку, и идентификатор там
// читать некому. Не пришёл снимок -- имени взять неоткуда, name пустое.
func (d Deps) findPolicies(ctx context.Context, routerID int64, tunnelID string) (plan policyPlan, err error) {
	res, err := d.command(ctx, routerID, "route_status", map[string]any{})
	if err != nil {
		return plan, fmt.Errorf("не узнали у роутера, в каком общем наборе правил этот VPN-туннель: %w", err)
	}
	var snap wire.RouteSnapshot
	if err := json.Unmarshal([]byte(res.Output), &snap); err != nil {
		d.logCommandFailure("route_status", "unparsable", err.Error())
		return plan, errors.New("не узнали у роутера, в каком общем наборе правил этот VPN-туннель: " + replace.RouterGarbled)
	}
	plan.snapshot = snap
	plan.chains = snapshotChains(snap)
	plan.incomplete = len(snap.Warnings) > 0
	for _, t := range snap.Tunnels {
		if t.ID == tunnelID && strings.TrimSpace(t.Name) != "" {
			plan.name = strings.TrimSpace(t.Name)
		}
	}
	reserveSeen := false
	for _, p := range snap.Policies {
		in := false
		for _, iface := range p.Interfaces {
			if iface.TunnelID == tunnelID {
				in = true
				if plan.name == "" && strings.TrimSpace(iface.Name) != "" {
					plan.name = strings.TrimSpace(iface.Name)
				}
			}
		}
		if !in {
			continue
		}
		if c, res := carrierOf(p, tunnelID); res {
			if !reserveSeen {
				reserveSeen, plan.carrier = true, c
			}
			continue
		}
		plan.active = append(plan.active, p)
	}
	if len(plan.active) == 0 && !reserveSeen {
		if tunnelActiveOutsidePolicy(snap, tunnelID) {
			return plan, nil
		}
		// Причина уходит владельцу в личку: ни идентификатора, ни «политики».
		return plan, ErrNotInAnySet
	}
	// Резерв -- только если ни в одном наборе VPN-туннель не первое звено:
	// иначе есть что уводить, а наборы, где он резерв, просто не трогаются.
	plan.reserve = len(plan.active) == 0
	if !plan.reserve {
		plan.carrier = ""
	}
	return plan, nil
}

// policyPlan -- где VPN-туннель стоит в общих наборах правил. active --
// наборы, где он первое звено (там трафик уводится и возвращается); в
// остальных он резерв, и цепочку, собранную человеком, починка не трогает.
// reserve -- он резерв во всех своих наборах; carrier -- через что тогда
// идёт трафик (первый такой набор).
type policyPlan struct {
	snapshot wire.RouteSnapshot
	active   []wire.RoutePolicySummary
	reserve  bool
	carrier  string
	name     string
	// chains -- цепочки всех наборов снимка (policyChainKey -> id звеньев по порядку,
	// "" -- звено мимо VPN). incomplete -- агент сообщил о сбое чтения (Warnings):
	// по такому снимку ничего не решаем.
	chains     ReportChains
	incomplete bool
}

// policyMove -- набор правил, где трафик уведён на запасной.
type policyMove struct {
	policy     string
	backup     string
	backupName string
}

// ifaceName -- имя звена набора по id VPN-туннеля; нет -- id.
func ifaceName(p wire.RoutePolicySummary, id string) string {
	for _, iface := range p.Interfaces {
		if iface.TunnelID == id && strings.TrimSpace(iface.Name) != "" {
			return strings.TrimSpace(iface.Name)
		}
	}
	return id
}

// joinBackupNames -- имена запасных для текста внутри «ёлочек»: один --
// как есть, разные -- «A» и «B» (повторы схлопываются).
func joinBackupNames(names []string) string {
	var out []string
	seen := map[string]bool{}
	for _, n := range names {
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	return strings.Join(out, "» и «")
}

// Retain a backup only after an actual tunnel-specific exit check. Availability
// in the route snapshot alone does not prove the backup carries traffic.
func (d Deps) backupsProven(ctx context.Context, req StartReq, moved []policyMove) bool {
	if !agentCanExitProbe(req.AgentVersion) {
		return false
	}
	seen := map[string]bool{}
	for _, m := range moved {
		if seen[m.backup] {
			continue
		}
		seen[m.backup] = true
		if _, err := d.Probe.VerifyTunnelExit(ctx, req.RouterID, m.backup); err != nil {
			return false
		}
	}
	return true
}

func tunnelActiveOutsidePolicy(snap wire.RouteSnapshot, tunnelID string) bool {
	if (snap.AWGMRoute != nil && snap.AWGMRoute.Active) || (snap.SingboxRouter != nil && snap.SingboxRouter.Enabled) {
		return true
	}
	if snap.DefaultEgress == tunnelID {
		return true
	}
	cnt := snap.Counts[tunnelID]
	return cnt.DNS > 0 || cnt.Static > 0 || cnt.Client > 0
}

func agentCanExitProbe(version string) bool {
	return version == MinAgentExitProbe || version == strings.TrimPrefix(MinAgentExitProbe, "v") || upstream.SoftwareNewerThan(MinAgentExitProbe, version)
}
func structuralTrigger(c wire.Check) bool {
	kind, _ := c.Details["failure_kind"].(string)
	if kind == "interface" || kind == "address_conflict" || kind == "ping_check" {
		return true
	}
	raw, _ := c.Details["error"].(string)
	return strings.Contains(raw, "status=") || strings.Contains(raw, "address conflict") || strings.Contains(raw, "ping-check") || strings.Contains(raw, "pingCheck=")
}
func (d Deps) recordEvidence(req StartReq, trigger wire.Check, snap wire.RouteSnapshot) error {
	if d.LatestCheck == nil {
		return nil
	}
	return (Evidence{KV: d.Attempts.KV, Now: d.Now}).Record(req.Nickname, req.CheckName, trigger, snap)
}
