package revive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
)

// Статусы намерения (см. db.Revive*).
const (
	StatusWaiting   = db.ReviveWaiting
	StatusRunning   = db.ReviveRunning
	StatusDone      = db.ReviveDone
	StatusFailed    = db.ReviveFailed
	StatusCancelled = db.ReviveCancelled
	StatusExpired   = db.ReviveExpired
)

// Умолчания из спеки.
const (
	DefaultExpiryDays       = 30
	DefaultMaxAttempts      = 5
	DefaultProbeEvery       = 3 * time.Minute
	DefaultAgentFreshWindow = 10 * time.Minute
	DefaultReachableProbes  = 2
	DefaultConfirmGap       = 30 * time.Second
)

// Intent -- намерение оживления как оно лежит в базе.
type Intent = db.ReviveIntent

// ScheduleRequest -- то, что админ ввёл при постановке. Пароли живут в
// памяти только до шифрования.
type ScheduleRequest struct {
	RootPassword string
	AWGMLogin    string
	AWGMPassword string
	AWGMAPIKey   string
	AWGMURL      string
	ExpiresDays  int
	RequestedBy  int64
}

// IntentView -- состояние для экрана. Тексты русские, без секретов и
// внутренних имён.
type IntentView struct {
	Status        string    `json:"status"`
	ExpiresAt     time.Time `json:"expires_at"`
	Attempts      int       `json:"attempts"`
	LastErrorText string    `json:"last_error_text"`
	LastProbeText string    `json:"last_probe_text"`
	LastProbeAt   time.Time `json:"last_probe_at,omitzero"`
	LastJobID     string    `json:"last_job_id,omitempty"`
	// Auto -- поставлено авто-проходом (RequestedBySystem), а не админом.
	Auto bool `json:"auto"`
}

// Engine -- движок переустановки (адаптер в пакете backend). Launch получает
// расшифрованные секреты в памяти и обязан не писать их никуда, кроме
// задания для терминала роутера. Outcome: ok=false -- задание неизвестно
// (вытеснено или бэкенд перезапускался).
type Engine interface {
	Launch(ctx context.Context, routerID int64, s Secrets, targetVersion string) (jobID string, err error)
	Outcome(jobID string) (Outcome, bool)
}

// Outcome -- итог задания переустановки. Text -- русская причина неудачи.
type Outcome struct {
	Finished   bool
	Success    bool
	AuthFailed bool
	// RootAuthFailed -- из них отказал именно вход root в терминал (а не
	// панель): только тогда сохранённый пароль root стирается (REV-04).
	RootAuthFailed bool
	// CredentialsVerified -- вход в терминал роутера этим паролем прошёл
	// (шаг config_written достигнут), даже если установка потом не удалась.
	// Только тогда пароль ручного оживления сохраняется (REV-03).
	CredentialsVerified bool
	Version             string
	Text                string
}

// LaunchError -- отказ запуска. Permanent -- повторять бессмысленно
// (нет адреса панели, даунгрейд); Text -- русская причина без секретов.
// NoAttempt -- отказ не по вине оживления (Fix round 1, Minor #3: движок
// переустановки занят чужим заданием на этом же роутере, например дашборд
// уже чинит или ставит) -- воркер не тратит на него одну из пяти попыток.
// Никогда не бывает true одновременно с Permanent.
type LaunchError struct {
	Permanent bool
	NoAttempt bool
	Text      string
}

func (e *LaunchError) Error() string { return e.Text }

// Notifier -- рассылка по получателям роутера; *notify.Fanout подходит как есть
// (админ получает всё).
type Notifier interface {
	Send(ctx context.Context, routerUserID int64, text, parseMode string) (int, error)
}

// AdminNotifier -- весть только админу, без получателей роутера (REV-02:
// отказ авто-оживления владельцу ни к чему -- он его не ставил, а экран
// «Парк» видит только админ).
type AdminNotifier interface {
	SendAdmin(ctx context.Context, text string) error
}

type Config struct {
	DB       *db.DB
	Key      []byte
	Engine   Engine
	Notifier Notifier
	// AdminNotifier -- куда идут вести об авто-оживлении, кроме успеха; nil
	// -- никуда (владельцу они не уходят в любом случае).
	AdminNotifier AdminNotifier
	// Probe -- опрос панели; nil -- NewProber(ProbeTimeout).Probe.
	Probe func(ctx context.Context, awgmURL string) string
	Now   func() time.Time
	// Sleep ждёт d или отмены ctx; false -- отменено. nil -- настоящий таймер.
	Sleep   func(ctx context.Context, d time.Duration) bool
	BaseCtx context.Context
	Logger  *slog.Logger

	MaxAttempts      int
	ProbeEvery       time.Duration
	AgentFreshWindow time.Duration
	ReachableProbes  int
	ConfirmGap       time.Duration

	// NeedsReinstall -- агент на связи, но переустанавливать его всё равно
	// надо (v0.45: слишком старый, сам не обновится). nil -- никого: агент
	// на связи = оживлять нечего, как раньше.
	NeedsReinstall func(u *db.User) bool
}

// Service -- оживление агента. nil-получатель означает «функция выключена».
type Service struct {
	cfg    Config
	box    *Box
	logger *slog.Logger

	// work сериализует обработку намерений: воркер и проверка после
	// постановки не запускают одно и то же дважды.
	work sync.Mutex

	jobsMu sync.Mutex
	// jobs -- routerID -> задание идущей переустановки. since -- когда эта
	// запись появилась (Fix round 2, мандатное ревью): pollOne считает
	// jobLaunching, провисевшую дольше jobLaunchingTimeout, потерянной --
	// защита от того, что запись, переводящая строку из running, никогда не
	// прошла (SQLite busy и т.п.), а forgetJob по какой-то причине не
	// дотянулся (сеть/паника) -- без этого intent завис бы до перезапуска.
	jobs map[int64]jobEntry
	// lastJobs хранит последний jobID переустановки на роутере (для просмотра шагов в UI).
	lastJobs map[int64]string

	wg sync.WaitGroup

	// testBeforeCancelFinish, если задан, зовётся в Cancel между Get и
	// Finish -- нужен только тесту гонки waiting->running (fix round 1,
	// Important #1): без хука эту гонку нельзя воспроизвести детерминированно,
	// так как Get и Finish -- два отдельных обращения к БД в одной горутине.
	testBeforeCancelFinish func()
	// testBeforePut, если задан, зовётся в put под замком перед записью:
	// тест имитирует адрес панели, записанный другим путём после проверки в
	// Schedule.
	testBeforePut func()

	// panelURLSafe -- допустим ли сохранённый адрес для опроса и запуска.
	// По умолчанию -- та же проверка, что при постановке;
	// тесты пакета пропускают свою httptest-панель.
	panelURLSafe func(raw string) bool

	// testAfterMarkRunning, если задан, зовётся в launch сразу после
	// успешного MarkRunning, до чтения секрета -- нужен только тесту порядка
	// "расшифровка строго после MarkRunning" (fix round 2, Minor #3): без
	// хука эту границу нельзя пометить детерминированно.
	testAfterMarkRunning func(routerID int64)

	// testFinishErr, если задан и возвращает ошибку, подменяет собой вызов
	// Revive().Finish в finish -- нужен только тесту "Finish упал, job не
	// забыт, повторного запуска нет" (fix round 2, Minor #1): настоящую
	// ошибку записи в sqlite посреди теста не воспроизвести детерминированно.
	testFinishErr func() error

	// testBeforeFinishWrite, если задан, зовётся в самом начале finish --
	// ПОСЛЕ того, как вызывающий (checkOne/launch/pollOne) уже отпустил
	// s.work, но ДО forgetJob и записи в БД (Fix round 2, мандатное ревью).
	// Нужен тестам гонки "Schedule успевает переставить намерение, пока
	// finish ещё не записал итог по старому": без хука эту гонку нельзя
	// воспроизвести детерминированно.
	testBeforeFinishWrite func()

	// testBackToWaitingErr, если задан и возвращает ошибку, подменяет собой
	// вызов Revive().BackToWaiting[NoAttempt] -- нужен тесту "запись после
	// Launch не прошла (SQLite busy), но intent восстанавливается на
	// следующем обходе" (Fix round 2, Important B, мандатное ревью).
	testBackToWaitingErr func() error
}

// jobEntry -- запись в карте s.jobs: сам идентификатор (или jobLaunching) и
// момент, когда он туда попал.
type jobEntry struct {
	id    string
	since time.Time
}

func New(cfg Config) (*Service, error) {
	if cfg.DB == nil {
		return nil, errors.New("revive: нет базы")
	}
	if cfg.Engine == nil {
		return nil, errors.New("revive: нет движка переустановки")
	}
	box, err := NewBox(cfg.Key)
	if err != nil {
		return nil, err
	}
	cfg.Key = nil // ключ дальше живёт только внутри AEAD
	if cfg.Probe == nil {
		cfg.Probe = NewProber(ProbeTimeout).Probe
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Sleep == nil {
		cfg.Sleep = realSleep
	}
	if cfg.BaseCtx == nil {
		cfg.BaseCtx = context.Background()
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = DefaultMaxAttempts
	}
	if cfg.ProbeEvery <= 0 {
		cfg.ProbeEvery = DefaultProbeEvery
	}
	if cfg.AgentFreshWindow <= 0 {
		cfg.AgentFreshWindow = DefaultAgentFreshWindow
	}
	if cfg.ReachableProbes <= 0 {
		cfg.ReachableProbes = DefaultReachableProbes
	}
	if cfg.ConfirmGap <= 0 {
		cfg.ConfirmGap = DefaultConfirmGap
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Service{cfg: cfg, box: box, logger: logger, jobs: map[int64]jobEntry{}, lastJobs: map[int64]string{}, panelURLSafe: panelURLSafe}, nil
}

func (s *Service) Enabled() bool { return s != nil && s.box != nil }

// Wait дожидается фоновых проверок, запущенных постановкой. Для тестов и
// аккуратной остановки.
func (s *Service) Wait() {
	if s != nil {
		s.wg.Wait()
	}
}

func (s *Service) now() time.Time { return s.cfg.Now().UTC() }

// Schedule ставит (или переставляет) оживление. Порядок отказов: выключено,
// нет роутера, нет учётных данных, адрес панели, живой агент, уже идёт.
func (s *Service) Schedule(ctx context.Context, routerID int64, req ScheduleRequest) (Intent, error) {
	if !s.Enabled() {
		return Intent{}, ErrDisabled
	}
	u, err := s.cfg.DB.Users().GetByID(routerID)
	if errors.Is(err, db.ErrUserNotFound) {
		return Intent{}, ErrRouterNotFound
	}
	if err != nil {
		return Intent{}, err
	}

	// Пароли хранятся как введены: пробел -- законный символ пароля
	// (решение координатора 15.09). Обрезка решает только «пусто или нет»
	// (Usable); логин и ключ -- идентификаторы, их края срезаются.
	creds := NewSecrets(
		req.RootPassword,
		strings.TrimSpace(req.AWGMLogin),
		req.AWGMPassword,
		strings.TrimSpace(req.AWGMAPIKey),
	)
	if !creds.Usable() {
		return Intent{}, ErrNoCredentials
	}

	storedRaw := strings.TrimSpace(derefString(u.AWGMURL))
	storedNorm, storedNormOK := normalizeAWGMURL(storedRaw)
	asked := strings.TrimSpace(req.AWGMURL)
	switch {
	case asked != "" && storedRaw != "":
		norm, ok := normalizeAWGMURL(asked)
		if !ok {
			return Intent{}, ErrInvalidURL
		}
		// Тот же адрес -- не конфликт (двойное нажатие, повтор постановки).
		same := (storedNormOK && norm == storedNorm) || (!storedNormOK && norm == storedRaw)
		if !same {
			return Intent{}, ErrURLAlreadySet
		}
		asked = ""
	case asked == "" && storedRaw == "":
		return Intent{}, ErrNoAWGMURL
	case asked == "" && !s.panelURLSafe(storedRaw):
		return Intent{}, ErrInvalidURL
	}
	if asked != "" {
		norm, ok := normalizeAWGMURL(asked)
		if !ok {
			return Intent{}, ErrInvalidURL
		}
		asked = norm
	}

	now := s.now()
	if s.agentFresh(u, now) && !s.needsReinstall(u) {
		return Intent{}, ErrAgentAlive
	}

	got, err := s.put(routerID, req.RequestedBy, creds, asked, req.ExpiresDays, now)
	if err != nil {
		return Intent{}, err
	}
	s.confirmSoon(routerID)
	return got, nil
}

// put -- собственно запись намерения, под s.work: тем же замком, который
// checkOne держит на весь обход одного намерения, включая опрос (до
// ProbeTimeout). Fix round 2, Important #1: без этого замка конкурентный
// Put() мог прийти посреди checkOne (между его Get и записью итога) и
// подменить строку под уже прочитанным, устаревшим `in` -- серия, счётчик
// попыток и TargetVersion, которые checkOne потом пишет или использует для
// запуска, ушли бы на новую (переставленную) строку по чужим, старым
// числам, а «попыток: 5» на исчерпанных стеклах попыток мог стереть свежий
// пароль. Put -- быстрая операция, поэтому Schedule ждёт не дольше одного
// обхода checkOne, что приемлемо (проба -- до ProbeTimeout).
func (s *Service) put(routerID, requestedBy int64, creds Secrets, awgmURL string, expiresDays int, now time.Time) (Intent, error) {
	s.work.Lock()
	defer s.work.Unlock()
	return s.putLocked(routerID, requestedBy, creds, awgmURL, expiresDays, now)
}

// putLocked -- put под уже взятым s.work (AutoSchedule проверяет намерение и
// ставит своё под одним замком).
func (s *Service) putLocked(routerID, requestedBy int64, creds Secrets, awgmURL string, expiresDays int, now time.Time) (Intent, error) {
	if s.testBeforePut != nil {
		s.testBeforePut()
	}
	if cur, err := s.cfg.DB.Revive().Get(routerID); err != nil {
		return Intent{}, err
	} else if cur != nil && cur.Status == StatusRunning {
		return Intent{}, ErrRunning
	}

	nonce, ct, err := s.box.Seal(routerID, creds)
	if err != nil {
		return Intent{}, err
	}
	// Срок: 1..30 дней; 0, отрицательное и больше 30 -- 30 (умолчание спеки).
	days := expiresDays
	if days <= 0 || days > DefaultExpiryDays {
		days = DefaultExpiryDays
	}
	expiry := time.Duration(days) * 24 * time.Hour
	// Fix round 1, #2: Put -- ДО SetAWGMURLIfEmpty. Если Seal или Put упадут
	// (DB-ошибка), адрес панели не осядет в users без единого намерения в
	// базе: повторная постановка с тем же адресом не упрётся в
	// awgm_url_already_set на пустом месте.
	// Финальное ревью 15.09: намерение и адрес панели -- одной транзакцией.
	// Раньше Put коммитился, а SetAWGMURLIfEmpty проигрывал адресу,
	// записанному другим путём, -- и отказ уходил при живом намерении с чужим
	// адресом. Теперь другой адрес откатывает всё, тот же -- не конфликт.
	intent := db.ReviveIntent{RouterID: routerID, CreatedAt: now, ExpiresAt: now.Add(expiry), RequestedBy: requestedBy}
	if awgmURL != "" {
		err = s.cfg.DB.Revive().PutSettingURL(intent, nonce, ct, awgmURL)
	} else {
		err = s.cfg.DB.Revive().Put(intent, nonce, ct)
	}
	if errors.Is(err, db.ErrReviveRunning) {
		return Intent{}, ErrRunning
	}
	if errors.Is(err, db.ErrReviveURLConflict) {
		return Intent{}, ErrURLAlreadySet
	}
	if err != nil {
		return Intent{}, err
	}
	s.clearLastJob(routerID)

	s.logger.Info("оживление агента поставлено", "router_id", routerID, "expires_at", now.Add(expiry), "requested_by", requestedBy)

	got, err := s.cfg.DB.Revive().Get(routerID)
	if err != nil || got == nil {
		return Intent{}, errors.Join(errors.New("revive: намерение не прочиталось"), err)
	}
	return *got, nil
}

// Cancel снимает ожидающее оживление и стирает секрет. Идущую переустановку
// отменить нельзя (пре-флайт 15.09): прерванная на полпути она оставит роутер
// без агента, а её итог всё равно придёт -- отвечаем ErrRunning.
func (s *Service) Cancel(ctx context.Context, routerID int64) (bool, error) {
	if !s.Enabled() {
		return false, ErrDisabled
	}
	// Fix round 1, #1: ошибка Get раньше тихо проглатывалась (err == nil &&
	// ...) -- Cancel просто шёл дальше к Finish, как если бы намерения не
	// было. Теперь она возвращается как есть.
	cur, err := s.cfg.DB.Revive().Get(routerID)
	if err != nil {
		return false, err
	}
	if cur != nil && cur.Status == StatusRunning {
		return false, ErrRunning
	}
	if s.testBeforeCancelFinish != nil {
		s.testBeforeCancelFinish()
	}
	// Fix round 2, мандатное ревью: поколение из cur (прочитанного выше) --
	// если между этим Get и Finish Schedule успел переставить намерение,
	// Finish обязан молча отступить, а не закрыть чужую, свежую попытку.
	var generation int64
	if cur != nil {
		generation = cur.Generation
	}
	ok, err := s.cfg.DB.Revive().Finish(routerID, []string{StatusWaiting}, StatusCancelled, "отменено", s.now(), generation)
	if err != nil {
		return false, err
	}
	if !ok {
		// Кто-то успел раньше: либо намерения уже нет, либо (гонка с
		// воркером) его статус сменился на running между Get выше и этим
		// Finish. forgetJob здесь недопустим ни в одном из случаев: у
		// waiting-намерения задания ещё нет, а у running оно принадлежит
		// воркеру и не должно теряться из-под него (fix round 1, #1).
		after, err := s.cfg.DB.Revive().Get(routerID)
		if err != nil {
			return false, err
		}
		if after != nil && after.Status == StatusRunning {
			return false, ErrRunning
		}
		return false, nil
	}
	s.forgetJob(routerID)
	s.logger.Info("оживление агента отменено", "router_id", routerID)
	return true, nil
}

// StatusFor -- состояние для экрана; nil, если оживление не ставили.
func (s *Service) StatusFor(routerID int64) (*IntentView, error) {
	if s == nil || s.cfg.DB == nil {
		return nil, nil
	}
	in, err := s.cfg.DB.Revive().Get(routerID)
	if err != nil || in == nil {
		return nil, err
	}
	return &IntentView{
		Status:        in.Status,
		ExpiresAt:     in.ExpiresAt,
		Attempts:      in.Attempts,
		LastErrorText: in.LastError,
		LastProbeText: probeText(in.LastProbeState),
		LastProbeAt:   in.LastProbeAt,
		LastJobID:     s.lastJob(routerID),
		Auto:          in.RequestedBy == RequestedBySystem,
	}, nil
}

func (s *Service) agentFresh(u *db.User, now time.Time) bool {
	return u.LastSeenAt != nil && now.Sub(u.LastSeenAt.UTC()) < s.cfg.AgentFreshWindow
}

func reviveLastJobKey(routerID int64) string {
	return fmt.Sprintf("revive_last_job:%d", routerID)
}

func (s *Service) setJob(routerID int64, jobID string) {
	s.jobsMu.Lock()
	s.jobs[routerID] = jobEntry{id: jobID, since: s.now()}
	persist := jobID != "" && jobID != jobLaunching
	if persist && s.lastJobs != nil {
		s.lastJobs[routerID] = jobID
	}
	s.jobsMu.Unlock()
	if persist && s.cfg.DB != nil {
		_ = s.cfg.DB.KV().Set(reviveLastJobKey(routerID), jobID)
	}
}

func (s *Service) lastJob(routerID int64) string {
	s.jobsMu.Lock()
	if s.lastJobs != nil {
		if id := s.lastJobs[routerID]; id != "" {
			s.jobsMu.Unlock()
			return id
		}
	}
	s.jobsMu.Unlock()
	if s.cfg.DB != nil {
		if id, err := s.cfg.DB.KV().Get(reviveLastJobKey(routerID)); err == nil && id != "" {
			s.jobsMu.Lock()
			if s.lastJobs != nil {
				s.lastJobs[routerID] = id
			}
			s.jobsMu.Unlock()
			return id
		}
	}
	return ""
}

func (s *Service) clearLastJob(routerID int64) {
	s.jobsMu.Lock()
	if s.lastJobs != nil {
		delete(s.lastJobs, routerID)
	}
	s.jobsMu.Unlock()
	if s.cfg.DB != nil {
		_ = s.cfg.DB.KV().Set(reviveLastJobKey(routerID), "")
	}
}

func (s *Service) job(routerID int64) (string, bool) {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	e, ok := s.jobs[routerID]
	return e.id, ok
}

// jobSince -- когда текущая запись в s.jobs появилась; false, если её нет.
func (s *Service) jobSince(routerID int64) (time.Time, bool) {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	e, ok := s.jobs[routerID]
	return e.since, ok
}

func (s *Service) forgetJob(routerID int64) {
	s.jobsMu.Lock()
	delete(s.jobs, routerID)
	s.jobsMu.Unlock()
}

// panelURLSafe -- адрес панели проходит проверку постановки (https, внешнее
// имя). Воркер проверяет сохранённый адрес перед опросом и перед запуском.
func panelURLSafe(raw string) bool {
	_, ok := normalizeAWGMURL(raw)
	return ok
}

// NormalizePanelURL -- та же проверка для песочницы мини-аппа: её фейковый
// сервис обязан отказывать ровно так же, иначе снимки учили бы неправде.
func NormalizePanelURL(raw string) (string, bool) { return normalizeAWGMURL(raw) }

// normalizeAWGMURL -- проверка адреса панели, пришедшего через постановку
// (мини-апп). Сохранённые адреса заново проверяются при оживлении.
//
// Финальное ревью 15.09, I1 (решение координатора): бэкенд живёт на Pi, чья
// сеть совпадает с домашней сетью роутеров оператора, и 192.168.31.1 есть у
// каждого. Локальный адрес привёл бы воркер в ЧУЖОЙ роутер: пароль root и
// токен bronya ушли бы не туда, а с http -- ещё и открытым текстом. Поэтому:
//   - только https;
//   - только имя хоста: IP-литералы отклоняются ВСЕ (не только частные) --
//     панель роутера снаружи достижима по имени KeenDNS, а разбор диапазонов
//     (RFC1918, CGNAT, ULA, TEST-NET...) -- лишнее место для ошибки;
//   - имя с точкой и не локальное: localhost, *.localhost, *.local, *.lan,
//     *.home.arpa, *.internal резолвятся в сети Pi.
func normalizeAWGMURL(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return "", false
	}
	if !publicPanelHost(u.Hostname()) {
		return "", false
	}
	return strings.TrimRight(u.String(), "/"), true
}

var localHostSuffixes = []string{".localhost", ".local", ".lan", ".home.arpa", ".internal"}

func publicPanelHost(host string) bool {
	h := strings.ToLower(host)
	if h == "" || strings.HasSuffix(h, ".") || net.ParseIP(h) != nil {
		return false
	}
	if h == "localhost" || !strings.Contains(h, ".") {
		return false
	}
	for _, suf := range localHostSuffixes {
		if strings.HasSuffix(h, suf) {
			return false
		}
	}
	return true
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func realSleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
