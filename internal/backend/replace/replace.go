// Package replace -- мастер замены конфига туннеля.
//
// Семь шагов, и до успеха последнего откат доступен на каждом:
//
//  1. выпустить конфиг у провайдера (или взять переданный .conf; сервер, клиенту не показывается);
//  2. проверить, примет ли роутер этот конфиг (analyze);
//  3. импортировать НОВЫМ туннелем рядом (прежний остаётся нетронутым);
//  4. дождаться рукопожатия;
//  5. сделать новый туннель первым звеном политики;
//  6. проверить, что наружу видно другой адрес;
//  7. выключить прежний туннель -- но НЕ удалять.
//
// Почему заданием, а не цепочкой команд из приложения: операция должна
// переживать закрытие приложения, а откат -- оставаться доступным с другого
// устройства. Поэтому состояние живёт в общем Store (том же, что у
// provision), а не в экране.
//
// Прежний туннель не удаляется никогда. Удаление необратимо, а вся эта
// операция построена на том, что откат возможен в любой момент.
package replace

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/provision"
	"github.com/Jkaotlic/wg-monitor/internal/backend/upstream"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// KindReplaceConfig -- вид задания в общем Store.
const KindReplaceConfig provision.JobKind = "replace_config"

// Имена шагов. Экран печатает их словами, поэтому здесь -- ключи, а не текст.
const (
	StepIssue     = "issue"
	StepAnalyze   = "analyze"
	StepImport    = "import"
	StepHandshake = "handshake"
	StepPromote   = "promote"
	StepVerify    = "verify"
	StepRetire    = "retire"
)

// ErrAlreadyRunning -- на роутере уже идёт замена. Параллельные замены
// запрещены: две операции разом оставили бы маршрутизацию в состоянии,
// которого не ждал никто.
// ErrAgentTooOld -- мастер отказался начинать: агент роутера не умеет команд,
// без которых задание не доживёт до конца.
var ErrAgentTooOld = errors.New("агент роутера слишком старый для замены конфига")

var ErrAlreadyRunning = errors.New("на этом роутере уже идёт замена конфига — дождитесь её завершения")

// Commander -- очередь команд агенту. Ровно два метода: положить и дождаться.
type Commander interface {
	Enqueue(userID int64, cmd wire.Command) error
	AwaitResult(ctx context.Context, userID int64, id string, timeout time.Duration) (*wire.CommandResult, bool)
}

// Cabinet выпускает конфиг у провайдера. Содержимое конфига уходит отсюда
// прямо в команду агенту и клиенту не показывается никогда.
type Cabinet interface {
	IssueConfig(ctx context.Context, routerID int64, provider, optionID string) (Issued, error)
}

type Issued struct {
	TunnelName string
	Conf       []byte
	Backend    string
}

// OriginWriter запоминает, каким конфигом поднят туннель. Без этого система
// не может ответить на вопрос «чем сейчас живёт маршрутизация».
type OriginWriter interface {
	Record(routerID int64, tunnelID, tunnelName, provider, option string, issuedAt time.Time) error
}

type Deps struct {
	Store    *provision.Store
	Commands Commander
	Cabinet  Cabinet
	Origin   OriginWriter
	// Notify пишет в топик роутера, когда всё кончилось. Работает при
	// закрытом приложении -- в этом и смысл.
	Notify func(ctx context.Context, routerID int64, text string)
	// BaseCtx принадлежит процессу, а не запросу: задание переживает
	// возврат HTTP-хендлера, который его запустил.
	BaseCtx context.Context
	Now     func() time.Time
	Logger  *slog.Logger
	// AwaitStep -- сколько ждать ответа агента на один шаг. Перезагрузка
	// роутера посреди операции -- штатное событие, а не провал, поэтому по
	// спеке это минуты, а не секунды.
	AwaitStep time.Duration
	// HandshakeTries/HandshakeWait -- сколько раз и с каким шагом
	// переспрашивать снимок, ожидая рукопожатия нового туннеля.
	HandshakeTries int
	HandshakeWait  time.Duration
	Sleep          func(context.Context, time.Duration)
	// Retired -- прежний VPN-туннель списан (выключен и остался на роутере).
	// Его настройка автопочинки больше ни к чему не относится. nil -- никого
	// не звать.
	Retired func(routerID int64, tunnelID string)
}

type StartReq struct {
	RouterID    int64
	Nickname    string
	Provider    string
	OptionID    string
	OldTunnelID string
	PolicyName  string
	// AgentVersion -- версия агента из users.last_deployed_version.
	// Пустая строка означает, что версия неизвестна.
	AgentVersion string
	// IssueFunc overrides d.Cabinet.IssueConfig for providers outside
	// Cabinet (awg3panel, selfhosted, direct .conf upload).
	IssueFunc func(ctx context.Context) (Issued, error)
	// SkipOrigin skips recording tunnel_config_origin when true.
	SkipOrigin bool
	// RebindRules also rebinds per-domain DNS and static IP rules from
	// OldTunnelID to the newly imported tunnel via route_rebind.
	RebindRules bool
}

// MinAgentVersion -- версия агента, ниже которой мастер не начинает работу.
// Определяется не вкусом, а тем, чего у старого агента физически нет:
// route_policy_promote появился в v0.17.0, tunnel_power -- в v0.18.0, и оба
// нужны мастеру. На v0.14.4 всё кончалось хуже, чем отказом: шаг «выпустить»
// успевал потратить конфиг в платном кабинете, шаг «импорт» -- завести
// туннель на роутере, и только promote упирался в незнакомую команду. Откат
// при этом сам опирался на tunnel_power, которого там тоже нет, -- лишний
// туннель оставался на роутере.
const MinAgentVersion = "v0.18.0"

// MinAgentExitProbe is the first agent with exit_ip_probe by tunnel_id.
const MinAgentExitProbe = "v0.47.0"

// Steps -- чеклист задания в порядке выполнения.
func Steps() []provision.Step {
	return []provision.Step{
		{Name: StepIssue, Status: provision.StepPending},
		{Name: StepAnalyze, Status: provision.StepPending},
		{Name: StepImport, Status: provision.StepPending},
		{Name: StepHandshake, Status: provision.StepPending},
		{Name: StepPromote, Status: provision.StepPending},
		{Name: StepVerify, Status: provision.StepPending},
		{Name: StepRetire, Status: provision.StepPending},
	}
}

func (d Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d Deps) sleep(ctx context.Context, dur time.Duration) {
	if d.Sleep != nil {
		d.Sleep(ctx, dur)
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(dur):
	}
}

func (d Deps) awaitStep() time.Duration {
	if d.AwaitStep > 0 {
		return d.AwaitStep
	}
	return 15 * time.Minute
}

func (d Deps) handshakeTries() int {
	if d.HandshakeTries > 0 {
		return d.HandshakeTries
	}
	return 10
}

func (d Deps) handshakeWait() time.Duration {
	if d.HandshakeWait > 0 {
		return d.HandshakeWait
	}
	return 15 * time.Second
}

// Start заводит задание и уходит: сама работа идёт в фоне, потому что она
// длиннее любого http-запроса.
func (d Deps) Start(req StartReq) (string, error) {
	if err := req.checkAgentVersion(); err != nil {
		return "", err
	}
	if !d.Store.TryLock(req.Nickname) {
		return "", ErrAlreadyRunning
	}
	job := d.Store.Create(KindReplaceConfig, req.Nickname, Steps())
	go d.run(job.ID, req)
	return job.ID, nil
}

func (req StartReq) checkAgentVersion() error {
	// Отсекаем известную несовместимость до выпуска конфига и импорта.
	// Неизвестная версия проверяется по ответу агента с обычным откатом.
	minimum := MinAgentVersion
	if req.PolicyName == "" {
		minimum = MinAgentExitProbe
	}
	if upstream.SoftwareNewerThan(req.AgentVersion, minimum) {
		return fmt.Errorf("%w: на роутере агент %s, мастеру нужен %s или новее",
			ErrAgentTooOld, req.AgentVersion, minimum)
	}
	return nil
}

func (d Deps) run(jobID string, req StartReq) {
	defer d.Store.Unlock(req.Nickname)
	ctx := d.BaseCtx
	if ctx == nil {
		ctx = context.Background()
	}
	_ = d.RunOnJob(ctx, jobID, req)
}

// RunOnJob выполняет замену на УЖЕ созданном задании и НЕ трогает замок:
// им владеет вызывающий. Так мастер переиспользуется движком починки линии,
// который держит общий замок сам и добавляет свои шаги до и после.
//
// Возвращается ошибка сценария; откат к этому моменту уже сделан внутри.
func (d Deps) RunOnJob(ctx context.Context, jobID string, req StartReq) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if d.Logger != nil {
		d.Logger.Info("replace started",
			"job_id", jobID, "nickname", req.Nickname, "provider", req.Provider,
			"option", req.OptionID, "old_tunnel", req.OldTunnelID, "policy", req.PolicyName)
	}
	state := &runState{}
	if err := req.checkAgentVersion(); err != nil {
		d.rollback(ctx, jobID, req, state, err)
		return err
	}
	if err := d.execute(ctx, jobID, req, state); err != nil {
		d.rollback(ctx, jobID, req, state, err)
		return err
	}
	d.finish(ctx, jobID, req, state)
	return nil
}

// runState -- то, что уже сделано и что придётся отменять.
type runState struct {
	NewTunnelID   string
	NewTunnelName string
	Imported      bool
	Promoted      bool
	Rebound       bool
	// Retire -- чем кончилось выключение прежнего VPN-туннеля: retireDone,
	// retireUnconfirmed (partial: команду принял, остановку не увидел) или
	// retireFailed. Итог в личку говорит именно это.
	Retire string
}

const (
	retireDone        = "done"
	retireUnconfirmed = "unconfirmed"
	retireFailed      = "failed"
)

type routeRebindPreflightError string

func (e routeRebindPreflightError) Error() string { return string(e) }

func (d Deps) execute(ctx context.Context, jobID string, req StartReq, state *runState) error {
	// 1. Конфиг выпускает сервер: клиент передал только выбор.
	d.step(jobID, StepIssue, provision.StepActive, "спрашиваем кабинет")
	var (
		issued Issued
		err    error
	)
	if req.IssueFunc != nil {
		issued, err = req.IssueFunc(ctx)
	} else {
		issued, err = d.Cabinet.IssueConfig(ctx, req.RouterID, req.Provider, req.OptionID)
	}
	if err != nil {
		d.step(jobID, StepIssue, provision.StepFailed, err.Error())
		return fmt.Errorf("кабинет не выдал конфиг: %w", err)
	}
	if len(issued.Conf) == 0 {
		d.step(jobID, StepIssue, provision.StepFailed, "кабинет вернул пустой конфиг")
		return errors.New("кабинет вернул пустой конфиг")
	}
	state.NewTunnelName = issued.TunnelName
	d.step(jobID, StepIssue, provision.StepDone, "конфиг получен, VPN-туннель будет называться «"+issued.TunnelName+"»")

	// 1½. Проверка до импорта: примет ли модуль роутера этот конфиг. Пока на
	// роутере ничего не заведено — это единственное место, где отказ ничего
	// не стоит.
	analyzedVersion, err := d.analyze(ctx, jobID, req.RouterID, issued.Conf)
	if err != nil {
		return err
	}

	// 2. Импорт НОВЫМ туннелем: replace=false, прежний остаётся на месте.
	d.step(jobID, StepImport, provision.StepActive, "кладём конфиг на роутер")
	backend := issued.Backend
	if backend == "" || backend == "nativewg" {
		backend = wire.SelectAWGImportBackend(issued.Conf, analyzedVersion)
	}
	res, err := d.command(ctx, req.RouterID, "tunnel_import", map[string]any{
		"conf":    base64.StdEncoding.EncodeToString(issued.Conf),
		"name":    issued.TunnelName,
		"replace": false,
		"backend": backend,
	})
	if err != nil {
		d.step(jobID, StepImport, provision.StepFailed, err.Error())
		return fmt.Errorf("новый VPN-туннель завести не вышло: %w", err)
	}
	state.Imported = true
	state.NewTunnelID = tunnelIDFromImport(res.Output)
	if state.NewTunnelID == "" {
		if id, ok := d.findTunnelByName(ctx, req.RouterID, issued.TunnelName); ok {
			state.NewTunnelID = id
		}
	}
	// Всё, что дальше пишется в шаги, подсказку и личку, читает владелец, и
	// VPN-туннели в этом тексте называются так, как в приложении: полной
	// формой «VPN-туннель» и именем. Идентификатор («awg21») он нигде, кроме
	// мелкой подписи, не видел.
	if state.NewTunnelID == "" {
		d.step(jobID, StepImport, provision.StepFailed, "роутер не подтвердил, что новый VPN-туннель заведён")
		return errors.New("роутер не подтвердил, что новый VPN-туннель заведён")
	}
	d.step(jobID, StepImport, provision.StepDone, "новый VPN-туннель «"+state.NewTunnelName+"» поднят рядом с прежним")

	// 3. Рукопожатие: без него VPN-туннель не живой, что бы ни говорил статус.
	d.step(jobID, StepHandshake, provision.StepActive, "ждём, когда VPN-туннель обменяется ключами")
	if err := d.WaitHandshake(ctx, req.RouterID, state.NewTunnelID, state.NewTunnelName); err != nil {
		d.step(jobID, StepHandshake, provision.StepFailed, err.Error())
		return err
	}
	d.step(jobID, StepHandshake, provision.StepDone, "ключами обменялся, канал живой")

	// 4. Главным делаем звено в политике и/или переносим индивидуальные правила.
	d.step(jobID, StepPromote, provision.StepActive, "переводим маршрутизацию на новый VPN-туннель")
	if req.PolicyName != "" {
		if _, err := d.command(ctx, req.RouterID, "route_policy_promote", map[string]any{
			"policy_name": req.PolicyName,
			"tunnel_id":   state.NewTunnelID,
		}); err != nil {
			d.step(jobID, StepPromote, provision.StepFailed, err.Error())
			return fmt.Errorf("не удалось перевести общий набор на новый VPN-туннель: %w", err)
		}
		state.Promoted = true
	}
	rebindNote := ""
	if req.RebindRules && req.OldTunnelID != "" {
		if _, err := d.command(ctx, req.RouterID, "route_rebind", map[string]any{
			"src_tunnel_id": req.OldTunnelID,
			"dst_tunnel_id": state.NewTunnelID,
		}); err != nil {
			var preflightErr routeRebindPreflightError
			if req.PolicyName == "" || errors.As(err, &preflightErr) {
				d.step(jobID, StepPromote, provision.StepFailed, err.Error())
				return fmt.Errorf("не удалось перенести правила на новый VPN-туннель: %w", err)
			}
			rebindNote = " (правила домена/IP не перенеслись: " + err.Error() + ")"
		} else {
			state.Rebound = true
		}
	}
	switch {
	case req.PolicyName != "" && state.Rebound:
		d.step(jobID, StepPromote, provision.StepDone, "общий набор «"+req.PolicyName+"» и правила идут через «"+state.NewTunnelName+"»")
	case req.PolicyName != "":
		d.step(jobID, StepPromote, provision.StepDone, "общий набор «"+req.PolicyName+"» идёт через «"+state.NewTunnelName+"»"+rebindNote)
	case state.Rebound:
		d.step(jobID, StepPromote, provision.StepDone, "правила маршрутизации переведены на «"+state.NewTunnelName+"»")
	default:
		d.step(jobID, StepPromote, provision.StepDone, "правила маршрутизации не переключались")
	}

	// 5. Рукопожатия мало: оно бывает и при не ходящем трафике. Критерий --
	// адрес выхода сменился и отличается от прямого.
	d.step(jobID, StepVerify, provision.StepActive, "смотрим, каким адресом видно снаружи")
	var verdict string
	if req.PolicyName != "" && upstream.SoftwareNewerThan(req.AgentVersion, MinAgentExitProbe) {
		verdict, err = d.VerifyExit(ctx, req.RouterID)
	} else {
		verdict, err = d.VerifyTunnelExit(ctx, req.RouterID, state.NewTunnelID)
	}
	if err != nil {
		d.step(jobID, StepVerify, provision.StepFailed, err.Error())
		return err
	}
	d.step(jobID, StepVerify, provision.StepDone, verdict)

	// 6. Прежний туннель выключается, но остаётся: откат возможен всегда.
	if req.OldTunnelID == "" {
		state.Retire = retireDone
		d.step(jobID, StepRetire, provision.StepDone, "прежний VPN-туннель не указан")
		return nil
	}
	d.step(jobID, StepRetire, provision.StepActive, "выключаем прежний VPN-туннель")
	if _, err := d.command(ctx, req.RouterID, "tunnel_power", map[string]any{
		"tunnel_id": req.OldTunnelID,
		"on":        false,
	}); err != nil {
		// Не провал операции: новый туннель уже несёт трафик. Прежний
		// остался включённым -- это видно на экране туннелей, и выключить
		// его можно там же.
		if routerStatus(err) == "partial" {
			// Выключение роутер принял, но остановки за срок не увидел
			// (tunnel_power v0.61): «остался включённым» было бы неправдой.
			d.step(jobID, StepRetire, provision.StepFailed, "выключение прежнего VPN-туннеля не подтвердилось: роутер команду принял, но остановку пока не видно — проверьте на экране туннелей")
			state.Retire = retireUnconfirmed
			return nil
		}
		d.step(jobID, StepRetire, provision.StepFailed, "прежний VPN-туннель остался включённым: "+err.Error())
		state.Retire = retireFailed
		return nil
	}
	state.Retire = retireDone
	d.step(jobID, StepRetire, provision.StepDone, "прежний VPN-туннель выключен и остался на роутере")
	if d.Retired != nil {
		d.Retired(req.RouterID, req.OldTunnelID)
	}
	return nil
}

// analyze -- шаг мастера над AnalyzeConf: двигает шаг «проверяем конфиг».
// Ошибки анализа останавливают замену: модуль отверг бы конфиг, и новый
// VPN-туннель не поднялся бы. Замечания идут в описание шага. Старый агент
// (не знает команды) и старая панель (supported=false) проверку пропускают,
// но замену не срывают: проверить нечем — не значит, что конфиг плох.
func (d Deps) analyze(ctx context.Context, jobID string, routerID int64, conf []byte) (string, error) {
	d.step(jobID, StepAnalyze, provision.StepActive, "спрашиваем роутер, примет ли он конфиг")
	detail, version, _, err := d.AnalyzeConfVersion(ctx, routerID, conf)
	if err != nil {
		d.step(jobID, StepAnalyze, provision.StepFailed, detail)
		return version, err
	}
	d.step(jobID, StepAnalyze, provision.StepDone, detail)
	return version, nil
}

func (d Deps) finish(ctx context.Context, jobID string, req StartReq, state *runState) {
	if d.Origin != nil && !req.SkipOrigin {
		if err := d.Origin.Record(req.RouterID, state.NewTunnelID, state.NewTunnelName, req.Provider, req.OptionID, d.now()); err != nil && d.Logger != nil {
			d.Logger.Warn("replace: origin not recorded", "err", err)
		}
	}
	if d.Logger != nil {
		d.Logger.Info("replace done", "job_id", jobID, "nickname", req.Nickname,
			"new_tunnel", state.NewTunnelID, "new_name", state.NewTunnelName)
	}
	routeSummary := "маршрутизация идёт через «" + state.NewTunnelName + "»"
	if req.PolicyName != "" {
		routeSummary = "общий набор «" + req.PolicyName + "» идёт через «" + state.NewTunnelName + "»"
	} else if state.Rebound {
		routeSummary = "правила маршрутизации идут через «" + state.NewTunnelName + "»"
	}
	d.Store.Update(jobID, func(j *provision.Job) {
		j.State = provision.StateSuccess
		j.Hint = "готово: " + routeSummary
	})
	old := "прежний VPN-туннель выключен и остался на роутере."
	switch state.Retire {
	case retireUnconfirmed:
		old = "выключение прежнего VPN-туннеля не подтвердилось — проверьте его на экране туннелей."
	case retireFailed:
		old = "прежний VPN-туннель выключить не удалось: он остался включённым, выключить его можно на экране туннелей."
	}
	d.notify(ctx, req.RouterID, fmt.Sprintf(
		"Замена конфига завершена.\nНовый VPN-туннель «%s» работает: %s, %s",
		state.NewTunnelName, routeSummary, old))
}

// rollback возвращает роутер в исходное состояние: политику -- прежнему
// туннелю, новый туннель -- в выключенное. Новый туннель НЕ удаляется:
// удаление необратимо, а разбираться с ним человек будет на своём экране.
func (d Deps) rollback(ctx context.Context, jobID string, req StartReq, state *runState, cause error) {
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	notes := []string{}
	if state.Rebound && req.OldTunnelID != "" && state.NewTunnelID != "" {
		if _, err := d.command(rollbackCtx, req.RouterID, "route_rebind", map[string]any{
			"src_tunnel_id": state.NewTunnelID,
			"dst_tunnel_id": req.OldTunnelID,
		}); err != nil {
			notes = append(notes, "вернуть правила маршрутизации на прежний VPN-туннель не удалось: "+err.Error())
		} else {
			notes = append(notes, "правила маршрутизации возвращены на прежний VPN-туннель")
		}
	}
	if state.Promoted && req.OldTunnelID != "" && req.PolicyName != "" {
		if _, err := d.command(rollbackCtx, req.RouterID, "route_policy_promote", map[string]any{
			"policy_name": req.PolicyName,
			"tunnel_id":   req.OldTunnelID,
		}); err != nil {
			notes = append(notes, "вернуть общий набор на прежний VPN-туннель не удалось: "+err.Error())
		} else {
			notes = append(notes, "общий набор снова идёт через прежний VPN-туннель")
		}
	}
	if state.Imported && state.NewTunnelID != "" {
		if _, err := d.command(rollbackCtx, req.RouterID, "tunnel_power", map[string]any{
			"tunnel_id": state.NewTunnelID,
			"on":        false,
		}); err != nil {
			if routerStatus(err) == "partial" {
				notes = append(notes, "выключение нового VPN-туннеля не подтвердилось: роутер команду принял, но остановку пока не видно — проверьте на экране туннелей")
			} else {
				notes = append(notes, "выключить новый VPN-туннель не удалось: "+err.Error())
			}
		} else {
			notes = append(notes, "новый VPN-туннель выключен и оставлен на роутере")
		}
	}
	hint := cause.Error()
	if len(notes) > 0 {
		hint += ". Откат: " + strings.Join(notes, "; ")
	}
	if d.Logger != nil {
		d.Logger.Warn("replace rolled back", "job_id", jobID, "nickname", req.Nickname,
			"cause", cause.Error(), "rollback", strings.Join(notes, "; "),
			"new_tunnel", state.NewTunnelID)
	}
	d.Store.Update(jobID, func(j *provision.Job) {
		j.State = provision.StateFailed
		j.Hint = hint
	})
	d.notify(rollbackCtx, req.RouterID, "Замена конфига не удалась.\n"+hint)
}

func (d Deps) notify(ctx context.Context, routerID int64, text string) {
	if d.Notify == nil {
		return
	}
	d.Notify(ctx, routerID, text)
}

func (d Deps) step(jobID, name string, status provision.StepStatus, detail string) {
	// Операция идёт без человека у экрана и может длиться минуты. Лог -- то
	// единственное место, где потом видно, что происходило и на чём встало:
	// задание живёт в памяти и через полчаса будет сметено.
	if d.Logger != nil {
		d.Logger.Info("replace step", "job_id", jobID, "step", name, "status", string(status), "detail", detail)
	}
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

// command кладёт команду агенту и дожидается ответа. Молчание агента --
// не провал сам по себе: роутер мог перезагрузиться, и ждём мы минутами.
func (d Deps) command(ctx context.Context, routerID int64, action string, args map[string]any) (*wire.CommandResult, error) {
	id, err := newCmdID()
	if err != nil {
		return nil, err
	}
	cmd := wire.Command{ID: id, Action: action, Args: args, IssuedAt: d.now().UTC()}
	if err := d.Commands.Enqueue(routerID, cmd); err != nil {
		d.logCommandFailure(action, "enqueue", err.Error())
		return nil, errors.New(CommandNotSent)
	}
	res, ok := d.Commands.AwaitResult(ctx, routerID, id, d.awaitStep())
	if !ok || res == nil {
		d.logCommandFailure(action, "no answer", "")
		return nil, errors.New(RouterFailure(false, ""))
	}
	// partial у tunnel_import -- туннель заведён, но сам в политику HydraRoute
	// не встал; политику мастер ставит своим шагом дальше.
	importedAnyway := action == "tunnel_import" && res.Status == "partial"
	if res.Status != "ok" && !importedAnyway {
		d.logCommandFailure(action, res.Status, res.Output)
		if action == "route_rebind" && res.Status == "err" {
			marker, _, _ := strings.Cut(res.Output, ": ")
			switch marker {
			case wire.RouteRebindReadOnlyMarker:
				return nil, routeRebindPreflightError("локальные правила нужно перенести вручную через «HRWeb»")
			case wire.RouteRebindInventoryUnavailableMarker:
				return nil, routeRebindPreflightError("роутер не смог прочитать список правил маршрутизации")
			}
		}
		return nil, &routerError{status: res.Status, text: RouterFailure(true, res.Status)}
	}
	return res, nil
}

// routerError -- отказ роутера с его статусом: вызывающему иногда важно,
// чем именно ответил роутер (partial у tunnel_power -- «команду принял, но
// состояния не увидел»), а текст для владельца остаётся тем же.
type routerError struct{ status, text string }

func (e *routerError) Error() string { return e.text }

// routerStatus -- статус ответа роутера в ошибке command; "" -- не ответ.
func routerStatus(err error) string {
	var re *routerError
	if errors.As(err, &re) {
		return re.status
	}
	return ""
}

// Тексты отказа роутера для владельца. Общие для мастера замены и починки:
// обе говорят с роутером одной очередью, и одно событие обязано звучать
// одинаково на обоих экранах.
const (
	CommandNotSent = "не удалось передать команду роутеру"
	RouterGarbled  = "роутер прислал непонятный ответ"
)

// RouterFailure -- как отказ роутера звучит для владельца. Сырой ответ агента
// -- имя команды, инженерный английский, текст ошибки awg-manager -- ему
// ничего не говорит и уходит в лог оператору. Человеку достаётся фраза, а что
// именно не вышло, называет вызывающий: «новый VPN-туннель завести не вышло:
// роутер ответил ошибкой».
func RouterFailure(answered bool, status string) string {
	switch {
	case !answered:
		return "роутер не ответил за отведённое время"
	case status == "timeout":
		return "роутер не уложился в отведённое время"
	case status == "locked":
		return "на роутере идёт другая операция — повторите через минуту"
	default:
		return "роутер ответил ошибкой"
	}
}

// logCommandFailure сохраняет то, что владельцу не показывают: какая команда,
// с каким статусом и что ответил агент. Без этого оператору нечем разобрать
// провал -- задание живёт в памяти и через полчаса сметается.
func (d Deps) logCommandFailure(action, status, output string) {
	if d.Logger != nil {
		d.Logger.Warn("replace command failed", "action", action, "status", status, "output", strings.TrimSpace(output))
	}
}

func (d Deps) findTunnelByName(ctx context.Context, routerID int64, name string) (string, bool) {
	res, err := d.command(ctx, routerID, "route_status", map[string]any{})
	if err != nil {
		return "", false
	}
	var snap wire.RouteSnapshot
	if err := json.Unmarshal([]byte(res.Output), &snap); err != nil {
		return "", false
	}
	for _, t := range snap.Tunnels {
		if strings.EqualFold(strings.TrimSpace(t.Name), strings.TrimSpace(name)) {
			return t.ID, true
		}
	}
	return "", false
}

// importIDRe читает идентификатор из ответа импорта: агент печатает его в
// человеческой строке «Туннель "amnezia_nl" создан (id=awg21)».
var importIDRe = regexp.MustCompile(`id=([A-Za-z0-9_.-]+)`)

func tunnelIDFromImport(output string) string {
	m := importIDRe.FindStringSubmatch(output)
	if len(m) != 2 {
		return ""
	}
	return strings.TrimSpace(strings.Trim(m[1], `")`))
}

var exitIPRe = regexp.MustCompile(`Exit IP:\s*([0-9a-fA-F.:]+)`)

func exitIP(output string) string {
	m := exitIPRe.FindStringSubmatch(output)
	if len(m) != 2 {
		return ""
	}
	return m[1]
}

func orUnknown(v string) string {
	if v == "" {
		return "неизвестно"
	}
	return v
}

func newCmdID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "replace-" + hex.EncodeToString(b[:]), nil
}
