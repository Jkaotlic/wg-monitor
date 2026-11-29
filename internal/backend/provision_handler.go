package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/internal/backend/provision"
	"github.com/Jkaotlic/wg-monitor/internal/installtmpl"
)

// Positive, fixed budgets handed to provision.StartReq. provision.Deps.Start
// never defends against a zero/negative budget (a non-positive
// context.WithTimeout expires instantly, which would misreport a healthy run
// as "timed out at step X" — see runner.go's own doc + this plan's B6 review
// cross-task requirement). These match the provisioning-rework design spec's
// grounded defaults: a 10-minute install budget and a 120s verify-online
// budget (sized off the live fleet's ~68s median report interval).
const (
	provisionInstallBudget = 10 * time.Minute
	provisionVerifyBudget  = 120 * time.Second
)

// defaultProvisionTerminalUser is the only account the awg-manager terminal
// relay ever logs into — mirrors agent_deploy_router.go/agent_revive.go's
// existing "root" convention.
const defaultProvisionTerminalUser = "root"

// verifiedChecksumsFetcher wraps verifiedReleaseChecksums (release_verify.go,
// Task 1) so handler tests can stub the network fetch — same pattern as
// releaseChecksumsFetcher (release_checksums.go) for the older, unsigned
// path. Production code never reassigns this; every provision/reinstall path
// MUST go through the signature-verified helper, never the older unsigned
// fetchReleaseChecksums -- через provisionChecksums; подмена там же только для
// песочницы.
var verifiedChecksumsFetcher = verifiedReleaseChecksums

// provisionChecksums -- чем проверять выпуск: подмена песочницы, если задана,
// иначе проверка подписи. Прод подмены не знает (см. поле Deps).
func provisionChecksums(d Deps) func(context.Context, string, string) (map[string]string, error) {
	if d.ReleaseChecksumsOverride != nil {
		return d.ReleaseChecksumsOverride
	}
	return verifiedChecksumsFetcher
}

// dashboardProvisionReq is the body for POST /v1/dashboard/provision. Kind
// selects register (mint token + persist metadata, no relay) vs provision
// (install now: validate, verify checksums, mint, start the async job).
type dashboardProvisionReq struct {
	Kind           string `json:"kind"` // "register" | "provision"
	Nickname       string `json:"nickname"`
	AgentKind      string `json:"agent_kind"`
	TelegramGroup  int64  `json:"telegram_group"`
	ThreadID       int64  `json:"thread_id"`
	AWGMURL        string `json:"awgm_url"`
	AWGMAuth       string `json:"awgm_auth"`
	RootPassword   string `json:"root_password"`
	AWGMLogin      string `json:"awgm_login"`
	AWGMPassword   string `json:"awgm_password"`
	AWGMAPIKey     string `json:"awgm_api_key"`
	Version        string `json:"version"`
	AllowDowngrade bool   `json:"allow_downgrade"`
}

// dashboardRegisterResp is returned by the register path only: the raw
// enrollment token is shown to the operator exactly once, same as today's
// wizard/dashboard enrollment endpoints. JobID/Steps are best-effort (present
// only when the provisioning engine is wired) — an instant, already-"success"
// job so the dashboard can render register-only agents through the same
// polling code path as an install, without ever calling engine.Start.
type dashboardRegisterResp struct {
	OK         bool             `json:"ok"`
	Kind       string           `json:"kind"`
	Nickname   string           `json:"nickname"`
	RawToken   string           `json:"raw_token"`
	BackendURL string           `json:"backend_url"`
	JobID      string           `json:"job_id,omitempty"`
	Steps      []provision.Step `json:"steps,omitempty"`
}

// dashboardJobStartResp is the ONLY shape a provision-install or repair
// response ever carries: a job id plus its seeded step checklist. Never the
// raw relay transcript, never a token — the client polls
// GET /v1/dashboard/provision/{job_id} for progress.
type dashboardJobStartResp struct {
	JobID string           `json:"job_id"`
	Steps []provision.Step `json:"steps"`
}

// dashboardRepairReq is the body for POST /v1/dashboard/agents/{nickname}/repair.
type dashboardRepairReq struct {
	Mode           string `json:"mode"` // "repoint" | "reinstall"
	RootPassword   string `json:"root_password"`
	NewBackendURL  string `json:"new_backend_url"`
	Version        string `json:"version"`
	AWGMLogin      string `json:"awgm_login"`
	AWGMPassword   string `json:"awgm_password"`
	AWGMAPIKey     string `json:"awgm_api_key"`
	AllowDowngrade bool   `json:"allow_downgrade"`
}

// dashboardProvisionHandler serves POST /v1/dashboard/provision. The body's
// `kind` selects register (inline mint+persist, no engine involvement at
// all) or provision (validate, verify checksums, mint, start the async
// install job).
func dashboardProvisionHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, errCodeMethodNotAll, "method not allowed")
			return
		}
		if d.DB == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "db_not_configured", "db not configured")
			return
		}
		if !requireJSONContentType(w, r) {
			return
		}
		var req dashboardProvisionReq
		if !decodeWizardJSON(w, r, &req) {
			return
		}
		req.Nickname = strings.TrimSpace(req.Nickname)

		switch strings.TrimSpace(req.Kind) {
		case string(provision.KindRegister):
			dashboardHandleRegister(w, r, d, req)
		case string(provision.KindProvision):
			dashboardHandleProvisionInstall(w, r, d, req)
		default:
			writeJSONError(w, http.StatusBadRequest, "invalid_provision_kind", `kind must be "register" or "provision"`)
		}
	}
}

// registerAgentInput -- что нужно, чтобы выдать токен и записать метаданные
// роутера. Секретов нет: токен выпускается внутри.
type registerAgentInput struct {
	Nickname  string
	AgentKind string
	AWGMURL   string
	AWGMAuth  string
	// UpdateTopic -- переназначить группу и тему (только дашборд: мини-апп
	// группы не спрашивает, UpdateTelegramTopic пишет NULL на нулях).
	UpdateTopic   bool
	TelegramGroup int64
	ThreadID      int64
}

// registerAgent -- выпуск токена и запись метаданных без HTTP.
func registerAgent(d Deps, in registerAgentInput) (wizardEnrollmentResp, *repairStartError) {
	existing, err := lookupExistingUser(d.DB, in.Nickname)
	if err != nil {
		return wizardEnrollmentResp{}, &repairStartError{http.StatusInternalServerError, errCodeInternal, err.Error()}
	}
	enrollment, userID, err := createAgentEnrollment(d.DB, in.Nickname, in.AgentKind, in.ThreadID)
	if err != nil {
		return wizardEnrollmentResp{}, provisionEnrollmentStartError(err)
	}
	if in.UpdateTopic {
		if err := d.DB.Users().UpdateTelegramTopic(userID, in.TelegramGroup, in.ThreadID); err != nil {
			return wizardEnrollmentResp{}, &repairStartError{http.StatusInternalServerError, errCodeInternal, err.Error()}
		}
	}
	if err := d.DB.Users().UpdateDeployInfo(enrollment.Nickname,
		provisionDeployInfo(existing, in.AgentKind, in.ThreadID, in.AWGMURL, in.AWGMAuth)); err != nil {
		return wizardEnrollmentResp{}, &repairStartError{http.StatusInternalServerError, errCodeInternal, err.Error()}
	}
	return enrollment, nil
}

// dashboardHandleRegister -- обёртка дашборда над registerAgent.
func dashboardHandleRegister(w http.ResponseWriter, r *http.Request, d Deps, req dashboardProvisionReq) {
	// PROV-01: те же две защиты, что у приглашения мини-аппа. Живой агент
	// (хоть раз отчитывался) токен не перевыпускает: хеш перепишется, агент
	// получит 401 и замолчит -- для него «Переустановить». И выпуск -- под
	// замком: идущая установка этого роутера иначе закоммитила бы на
	// config_written токен, который регистрация уже переписала.
	existing, err := lookupExistingUser(d.DB, req.Nickname)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, errCodeInternal, err.Error())
		return
	}
	if existing != nil && existing.LastSeenAt != nil {
		writeJSONError(w, http.StatusConflict, "nickname_taken",
			"agent with this nickname is live — use reinstall instead of re-registering")
		return
	}
	if d.Provision.Store != nil {
		release, locked := tryProvisionMintLock(d.Provision.Store, req.Nickname)
		if !locked {
			writeJSONError(w, http.StatusConflict, "provision_already_running",
				"provisioning already in progress for this router")
			return
		}
		defer release()
	}
	enrollment, serr := registerAgent(d, registerAgentInput{
		Nickname: req.Nickname, AgentKind: req.AgentKind, AWGMURL: req.AWGMURL, AWGMAuth: req.AWGMAuth,
		UpdateTopic: true, TelegramGroup: req.TelegramGroup, ThreadID: req.ThreadID,
	})
	if serr != nil {
		writeJSONError(w, serr.Status, serr.Code, serr.Message)
		return
	}
	resp := dashboardRegisterResp{
		OK:         true,
		Kind:       string(provision.KindRegister),
		Nickname:   enrollment.Nickname,
		RawToken:   enrollment.RawToken,
		BackendURL: wizardEnrollmentBackendURL(r, d.PublicBaseURL),
	}
	// Best-effort: an instant, already-terminal job so the dashboard can
	// render a register-only agent through the same polling code path as an
	// install, without register ever touching Relay/Start. Skipped cleanly
	// when the engine isn't wired — register must work standalone (it only
	// ever needs the DB).
	if d.Provision.Store != nil {
		job := d.Provision.Store.Create(provision.KindRegister, enrollment.Nickname, provision.Template(provision.KindRegister))
		d.Provision.Store.Update(job.ID, func(j *provision.Job) { j.State = provision.StateSuccess })
		resp.JobID = job.ID
		resp.Steps = job.Steps
	}
	if d.Logger != nil {
		d.Logger.Info("dashboard provision: register", "nickname", enrollment.Nickname)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(resp)
}

// dashboardHandleProvisionInstall validates the router-access fields, resolves
// + signature-verifies the target release, rejects a downgrade, mints an
// enrollment token, assembles the bootstrap_install relay job, and starts the
// async engine. Returns ONLY {job_id, steps} — never the token, never any
// relay output.
//
// This is a thin wrapper around runProvisionInstallCore (Task 10): it only
// resolves the fields specific to dashboardProvisionReq's own request shape
// (a register-or-install body that may target a brand-new nickname, so
// awgm_url/root_password come from the request itself, and the Telegram
// topic is always (re)assigned from telegram_group/thread_id — even to
// intentionally clear it via zero values). dashboardDeployRouterHandler
// (agent_deploy_router.go) is the other caller of the shared core, for an
// always-already-enrolled nickname whose awgm_url/awgm_auth come from the
// stored row instead.
func dashboardHandleProvisionInstall(w http.ResponseWriter, r *http.Request, d Deps, req dashboardProvisionReq) {
	if d.Provision.Store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "provision_not_configured", "provisioning engine not configured")
		return
	}

	awgmURL := strings.TrimSpace(req.AWGMURL)
	if err := validateDashboardAWGMURL(awgmURL); err != nil || awgmURL == "" {
		writeJSONError(w, http.StatusBadRequest, "no_awgm_url", "awgm_url is required and must be an absolute http(s) URL")
		return
	}
	// PROV-02: пустоту проверяем по обрезанному, в задание уходит набранное
	// как есть -- пароль root с пробелом по краю тоже пароль (как в мини-аппе).
	rootPassword := req.RootPassword
	if strings.TrimSpace(rootPassword) == "" {
		writeJSONError(w, http.StatusBadRequest, "root_password_required",
			"router root password is required (used once for the terminal login, never stored)")
		return
	}

	// existing is nil for a brand-new nickname (nothing to downgrade from);
	// it is also reused by the shared core to preserve merge-safe metadata.
	existing, err := lookupExistingUser(d.DB, req.Nickname)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, errCodeInternal, err.Error())
		return
	}

	runProvisionInstallCore(w, r, d, provisionInstallCoreParams{
		Nickname:       req.Nickname,
		AgentKind:      req.AgentKind,
		ThreadID:       req.ThreadID,
		AWGMURL:        awgmURL,
		AWGMAuth:       strings.TrimSpace(req.AWGMAuth),
		RootPassword:   rootPassword,
		AWGMLogin:      strings.TrimSpace(req.AWGMLogin),
		AWGMPassword:   req.AWGMPassword,
		AWGMAPIKey:     strings.TrimSpace(req.AWGMAPIKey),
		Version:        req.Version,
		AllowDowngrade: req.AllowDowngrade,
		Existing:       existing,
		UpdateTopic:    true,
		TelegramGroup:  req.TelegramGroup,
	})
}

// provisionInstallCoreParams bundles the fields dashboardHandleProvisionInstall
// (provision_handler.go) and dashboardDeployRouterHandler
// (agent_deploy_router.go) both resolve from their own differently-shaped
// request bodies before handing off to the one shared engine core,
// runProvisionInstallCore — Task 10 factors this out so the P0-vuln fix
// (signature-verified checksums, mint-under-lock, engine.Start) lives exactly
// once instead of being copy-pasted into the old deploy-router handler.
type provisionInstallCoreParams struct {
	Nickname     string
	AgentKind    string
	ThreadID     int64
	AWGMURL      string
	AWGMAuth     string
	RootPassword string
	AWGMLogin    string
	AWGMPassword string
	AWGMAPIKey   string
	Version      string
	// AllowDowngrade overrides the anti-downgrade rejection below.
	AllowDowngrade bool
	// Existing is the row as it stood before this request: nil for a
	// brand-new nickname (dashboardHandleProvisionInstall only — it allows
	// registering while installing); always non-nil for
	// dashboardDeployRouterHandler, which 404s first if the nickname isn't
	// already enrolled. Used both for the anti-downgrade compare and to
	// preserve merge-safe metadata (provisionDeployInfo).
	Existing *db.User
	// UpdateTopic, when true, calls UpdateTelegramTopic(userID, TelegramGroup,
	// ThreadID) right after the token mint. dashboardHandleProvisionInstall's
	// request shape carries telegram_group/thread_id and always wants this,
	// even to intentionally clear a topic via zero values.
	// dashboardDeployRouterHandler's request has no such fields and must
	// NEVER touch the topic: unlike UpdateDeployInfo's own ThreadID column
	// (merge-safe — a zero is a preserving no-op, see db.UpdateDeployInfo's
	// CASE WHEN), UpdateTelegramTopic writes NULL unconditionally on a zero
	// value, so this cannot simply default to "pass zero" — it must be
	// skipped outright.
	UpdateTopic   bool
	TelegramGroup int64
	// AfterCommit, если задан, зовётся с номером роутера сразу после коммита
	// токена (config_written): строки нового роутера до него нет. Мини-апп
	// сохраняет здесь пароль root для авто-оживления (v0.45) -- к этому шагу
	// вход в терминал этим паролем уже прошёл.
	AfterCommit func(userID int64)
}

// startProvisionInstall -- тело установки без HTTP: версия, запрет отката до
// похода за checksums, проверенные подписью checksums, публичный адрес, замок
// до выпуска токена, сборка задания relay и запуск движка. Коммит токена --
// только на config_written. Порядок проверок и тексты -- ровно те, что были
// у обработчика дашборда: он отдаёт Message как есть.
func startProvisionInstall(ctx context.Context, d Deps, p provisionInstallCoreParams) (jobID, version string, serr *repairStartError) {
	if d.Provision.Store == nil {
		return "", "", &repairStartError{http.StatusServiceUnavailable, "provision_not_configured", "provisioning engine not configured"}
	}
	version, err := resolveProvisionVersion(ctx, p.Version)
	if err != nil {
		return "", "", &repairStartError{http.StatusBadGateway, "latest_version_failed", err.Error()}
	}
	// Anti-downgrade BEFORE the checksums network fetch.
	if p.Existing != nil && !p.AllowDowngrade && isVersionDowngrade(version, stringValue(p.Existing.LastDeployedVersion)) {
		return "", "", &repairStartError{http.StatusBadRequest, "downgrade_rejected",
			fmt.Sprintf("target version %s is older than the currently installed %s — pass allow_downgrade to override",
				version, stringValue(p.Existing.LastDeployedVersion))}
	}
	sums, err := provisionChecksums(d)(ctx, releaseDownloadBase, version)
	if err != nil {
		return "", "", &repairStartError{http.StatusBadGateway, "checksums_failed", err.Error()}
	}
	backendURL := strings.TrimRight(strings.TrimSpace(d.PublicBaseURL), "/")
	if backendURL == "" {
		return "", "", &repairStartError{http.StatusInternalServerError, "no_public_base_url", "backend PublicBaseURL is not configured"}
	}

	// Single-flight lock BEFORE the token mint: createAgentEnrollment re-mints
	// unconditionally, two concurrent requests must not both mint. Released
	// right before Start so Start's own TryLock re-acquires it.
	release, ok := tryProvisionMintLock(d.Provision.Store, p.Nickname)
	if !ok {
		return "", "", &repairStartError{http.StatusConflict, "provision_already_running",
			"provisioning already in progress for this router"}
	}
	defer release()

	rawToken, nickname, kind, err := mintProvisionToken(p.Nickname, p.AgentKind)
	if err != nil {
		return "", "", provisionEnrollmentStartError(err)
	}

	deployInfo := provisionDeployInfo(p.Existing, p.AgentKind, p.ThreadID, p.AWGMURL, p.AWGMAuth)
	commit := func() error {
		userID, err := d.DB.Users().UpsertEnrollment(nickname, rawToken, kind, p.ThreadID)
		if err != nil {
			return err
		}
		if p.UpdateTopic {
			if err := d.DB.Users().UpdateTelegramTopic(userID, p.TelegramGroup, p.ThreadID); err != nil {
				return err
			}
		}
		if err := d.DB.Users().UpdateDeployInfo(nickname, deployInfo); err != nil {
			return err
		}
		if p.AfterCommit != nil {
			p.AfterCommit(userID)
		}
		return nil
	}

	job := awgmInstallJob{
		BaseURL:           p.AWGMURL,
		APIKey:            strings.TrimSpace(p.AWGMAPIKey),
		Login:             strings.TrimSpace(p.AWGMLogin),
		Password:          p.AWGMPassword,
		TerminalUser:      defaultProvisionTerminalUser,
		TerminalPassword:  p.RootPassword,
		Mode:              "bootstrap_install",
		Nickname:          nickname,
		TargetVersion:     version,
		BackendURL:        backendURL,
		RawToken:          rawToken,
		ReleaseBase:       backendURL + "/v1/releases/download",
		InitScript:        installtmpl.InitScript(),
		Checksums:         sums,
		DownloadResolveIP: d.PublicIP,
	}
	jobJSON, err := json.Marshal(job)
	if err != nil {
		return "", "", &repairStartError{http.StatusInternalServerError, errCodeInternal, err.Error()}
	}

	release()
	jobID, err = d.Provision.Start(provision.StartReq{
		Kind:          provision.KindProvision,
		Nickname:      nickname,
		RelayPath:     resolvedRelayPath(d),
		JobJSON:       jobJSON,
		RawToken:      rawToken,
		ExtraSecrets:  []string{p.RootPassword, p.AWGMPassword, strings.TrimSpace(p.AWGMAPIKey)},
		Version:       version,
		InstallBudget: provisionInstallBudget,
		VerifyBudget:  provisionVerifyBudget,
		CommitToken:   commit,
	})
	if err != nil {
		return "", "", provisionEngineStartError(err)
	}
	if d.Logger != nil {
		d.Logger.Info("provision install started", "nickname", nickname, "job_id", jobID, "version", version)
	}
	return jobID, version, nil
}

// runProvisionInstallCore -- обёртка дашборда: ответ {job_id, steps} или
// отказ ядра как есть (английский текст -- контракт старого дашборда).
func runProvisionInstallCore(w http.ResponseWriter, r *http.Request, d Deps, p provisionInstallCoreParams) {
	jobID, _, serr := startProvisionInstall(r.Context(), d, p)
	if serr != nil {
		writeJSONError(w, serr.Status, serr.Code, serr.Message)
		return
	}
	respondProvisionJobStarted(w, d, jobID, provision.KindProvision)
}

// dashboardProvisionPollHandler serves GET /v1/dashboard/provision/{job_id}:
// the client's poll target while a provision/repair job runs. 404 on an
// unknown id (never existed, or already evicted by the store's TTL sweep).
func dashboardProvisionPollHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, errCodeMethodNotAll, "method not allowed")
			return
		}
		if d.Provision.Store == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "provision_not_configured", "provisioning engine not configured")
			return
		}
		jobID := r.PathValue("job_id")
		if jobID == "" {
			writeJSONError(w, http.StatusBadRequest, errCodeBadJSON, "job_id required")
			return
		}
		job, ok := d.Provision.Store.Get(jobID)
		if !ok {
			writeJSONError(w, http.StatusNotFound, "job_not_found", "unknown job id")
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(job)
	}
}

// dashboardRepairHandler serves POST /v1/dashboard/agents/{nickname}/repair
// for an already-enrolled agent: mode "repoint" rewrites backend.url and
// restarts; "reinstall" re-runs the full signature-verified bootstrap_install
// against the existing nickname (fresh token, same as provision-install).
func dashboardRepairHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, errCodeMethodNotAll, "method not allowed")
			return
		}
		if d.DB == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "db_not_configured", "db not configured")
			return
		}
		if d.Provision.Store == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "provision_not_configured", "provisioning engine not configured")
			return
		}
		nickname := r.PathValue("nickname")
		if nickname == "" {
			writeJSONError(w, http.StatusBadRequest, errCodeBadJSON, "nickname required")
			return
		}
		if !requireJSONContentType(w, r) {
			return
		}
		var req dashboardRepairReq
		if !decodeWizardJSON(w, r, &req) {
			return
		}
		// PROV-02: пароль root -- как набран; пустоту судим по обрезанному.
		if strings.TrimSpace(req.RootPassword) == "" {
			writeJSONError(w, http.StatusBadRequest, "root_password_required",
				"router root password is required (used once for the terminal login, never stored)")
			return
		}

		user, err := d.DB.Users().GetByNickname(nickname)
		if err != nil {
			if errors.Is(err, db.ErrUserNotFound) {
				writeJSONError(w, http.StatusNotFound, "user_not_found", "nickname not registered")
				return
			}
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, err.Error())
			return
		}
		if user == nil {
			writeJSONError(w, http.StatusNotFound, "user_not_found", "nickname not registered")
			return
		}

		switch strings.TrimSpace(req.Mode) {
		case "repoint":
			dashboardHandleRepairRepoint(w, r, d, nickname, user, req)
		case "reinstall":
			dashboardHandleRepairReinstall(w, r, d, nickname, user, req)
		default:
			writeJSONError(w, http.StatusBadRequest, "invalid_repair_mode", `mode must be "repoint" or "reinstall"`)
		}
	}
}

// repointInput -- учётные данные перенаправления. Только в памяти, в журнал
// не попадает ни одно поле.
type repointInput struct {
	RootPassword  string
	NewBackendURL string
	AWGMLogin     string
	AWGMPassword  string
	AWGMAPIKey    string
}

func (repointInput) String() string       { return "repointInput{скрыто}" }
func (repointInput) GoString() string     { return "repointInput{скрыто}" }
func (repointInput) LogValue() slog.Value { return slog.StringValue("скрыто") }

// startRepairRepoint -- перенаправление без HTTP: переписать backend.url и
// перезапустить агента через терминал awg-manager. Токен не перевыпускается.
func startRepairRepoint(d Deps, nickname string, user *db.User, in repointInput) (jobID, newURL string, serr *repairStartError) {
	if d.Provision.Store == nil {
		return "", "", &repairStartError{http.StatusServiceUnavailable, "provision_not_configured", "provisioning engine not configured"}
	}
	newURL, err := reviveNewBackendURL(in.NewBackendURL, d.PublicBaseURL)
	if err != nil {
		return "", "", &repairStartError{http.StatusBadRequest, "invalid_backend_url", err.Error()}
	}
	awgmURL := strings.TrimSpace(stringValue(user.AWGMURL))
	if err := validateDashboardAWGMURL(awgmURL); err != nil || awgmURL == "" {
		return "", "", &repairStartError{http.StatusBadRequest, "no_awgm_url",
			"agent has no AWG Manager URL — repoint runs over the awg-manager terminal, set awgm_url first"}
	}
	job := awgmReviveJob{
		BaseURL:          awgmURL,
		APIKey:           strings.TrimSpace(in.AWGMAPIKey),
		Login:            strings.TrimSpace(in.AWGMLogin),
		Password:         in.AWGMPassword,
		TerminalUser:     defaultProvisionTerminalUser,
		TerminalPassword: in.RootPassword,
		BootstrapScript:  buildReviveScript(newURL),
		Mode:             "", // default relay mode: run_bootstrap over the terminal
	}
	jobJSON, err := json.Marshal(job)
	if err != nil {
		return "", "", &repairStartError{http.StatusInternalServerError, errCodeInternal, err.Error()}
	}
	jobID, err = d.Provision.Start(provision.StartReq{
		Kind:          provision.KindRepairRepoint,
		Nickname:      nickname,
		RelayPath:     resolvedRelayPath(d),
		JobJSON:       jobJSON,
		ExtraSecrets:  []string{in.RootPassword, in.AWGMPassword, strings.TrimSpace(in.AWGMAPIKey)},
		InstallBudget: provisionInstallBudget,
		VerifyBudget:  provisionVerifyBudget,
	})
	if err != nil {
		return "", "", provisionEngineStartError(err)
	}
	return jobID, newURL, nil
}

// dashboardHandleRepairRepoint -- обёртка дашборда над startRepairRepoint.
func dashboardHandleRepairRepoint(w http.ResponseWriter, _ *http.Request, d Deps, nickname string, user *db.User, req dashboardRepairReq) {
	jobID, newURL, serr := startRepairRepoint(d, nickname, user, repointInput{
		RootPassword: req.RootPassword, NewBackendURL: req.NewBackendURL,
		AWGMLogin: req.AWGMLogin, AWGMPassword: req.AWGMPassword, AWGMAPIKey: req.AWGMAPIKey,
	})
	if serr != nil {
		writeJSONError(w, serr.Status, serr.Code, serr.Message)
		return
	}
	if d.Logger != nil {
		d.Logger.Info("dashboard repair: repoint started", "nickname", nickname, "job_id", jobID, "new_backend_url", newURL)
	}
	respondProvisionJobStarted(w, d, jobID, provision.KindRepairRepoint)
}

// dashboardHandleRepairReinstall re-runs the full signature-verified
// bootstrap_install against an already-enrolled nickname: same shape as
// provision-install, but awgm_url comes from the stored row (the repair
// request carries no awgm_url of its own) and the enrollment token is
// re-minted fresh. The body lives in startRepairReinstall so the agent-revive
// worker (internal/backend/revive) can run the exact same engine call without
// an HTTP request; this handler only maps its typed error onto the response.
func dashboardHandleRepairReinstall(w http.ResponseWriter, r *http.Request, d Deps, nickname string, user *db.User, req dashboardRepairReq) {
	jobID, version, serr := startRepairReinstall(r.Context(), d, nickname, user, reinstallInput{
		RootPassword:   req.RootPassword,
		AWGMLogin:      req.AWGMLogin,
		AWGMPassword:   req.AWGMPassword,
		AWGMAPIKey:     req.AWGMAPIKey,
		Version:        req.Version,
		AllowDowngrade: req.AllowDowngrade,
	})
	if serr != nil {
		writeJSONError(w, serr.Status, serr.Code, serr.Message)
		return
	}
	if d.Logger != nil {
		d.Logger.Info("dashboard repair: reinstall started", "nickname", nickname, "job_id", jobID, "version", version)
	}
	respondProvisionJobStarted(w, d, jobID, provision.KindRepairReinstall)
}

// reinstallInput -- учётные данные и версия для одной переустановки. Живёт
// только в памяти на время вызова; ни одно поле не пишется в журнал.
type reinstallInput struct {
	RootPassword   string
	AWGMLogin      string
	AWGMPassword   string
	AWGMAPIKey     string
	Version        string
	AllowDowngrade bool
	// AfterCommit, если задан, зовётся сразу после коммита токена
	// (config_written): вход в терминал этим паролем уже прошёл. Мини-апп
	// сохраняет здесь пароль root (REV-03, как у провижининга).
	AfterCommit func()
}

// repairStartError -- отказ запуска переустановки: HTTP-статус и код, которые
// дашборд отдаёт как есть, а оживление переводит в русский текст.
type repairStartError struct {
	Status  int
	Code    string
	Message string
}

func (e *repairStartError) Error() string { return e.Code + ": " + e.Message }

// startRepairReinstall -- тело переустановки без HTTP. Порядок проверок тот
// же, что был в обработчике: адрес панели, версия, запрет даунгрейда до
// похода за checksums, публичный адрес, замок до перевыпуска токена, коммит
// токена только после config_written.
func startRepairReinstall(ctx context.Context, d Deps, nickname string, user *db.User, in reinstallInput) (jobID, version string, serr *repairStartError) {
	if d.DB == nil {
		return "", "", &repairStartError{http.StatusServiceUnavailable, "db_not_configured", "db not configured"}
	}
	if d.Provision.Store == nil {
		return "", "", &repairStartError{http.StatusServiceUnavailable, "provision_not_configured", "provisioning engine not configured"}
	}
	awgmURL := strings.TrimSpace(stringValue(user.AWGMURL))
	if err := validateDashboardAWGMURL(awgmURL); err != nil || awgmURL == "" {
		return "", "", &repairStartError{http.StatusBadRequest, "no_awgm_url",
			"agent has no AWG Manager URL — reinstall runs over the awg-manager terminal, set awgm_url first"}
	}

	version, err := resolveProvisionVersion(ctx, in.Version)
	if err != nil {
		return "", "", &repairStartError{http.StatusBadGateway, "latest_version_failed", err.Error()}
	}
	// Anti-downgrade before the checksums network fetch — same fail-fast order
	// as dashboardHandleProvisionInstall. user.LastDeployedVersion is already
	// in hand, so rejecting a downgrade costs nothing and skips a wasted
	// GitHub round trip.
	if !in.AllowDowngrade && isVersionDowngrade(version, stringValue(user.LastDeployedVersion)) {
		return "", "", &repairStartError{http.StatusBadRequest, "downgrade_rejected",
			fmt.Sprintf("target version %s is older than the currently installed %s — pass allow_downgrade to override",
				version, stringValue(user.LastDeployedVersion))}
	}

	sums, err := provisionChecksums(d)(ctx, releaseDownloadBase, version)
	if err != nil {
		return "", "", &repairStartError{http.StatusBadGateway, "checksums_failed", err.Error()}
	}

	backendURL := strings.TrimRight(strings.TrimSpace(d.PublicBaseURL), "/")
	if backendURL == "" {
		return "", "", &repairStartError{http.StatusInternalServerError, "no_public_base_url", "backend PublicBaseURL is not configured"}
	}

	// Single-flight lock BEFORE the token re-mint (see tryProvisionMintLock):
	// two concurrent reinstalls of the same nickname must not both re-mint and
	// desync the winning job's raw token from the stored hash. Released right
	// before Start so Start's own TryLock re-acquires it.
	release, ok := tryProvisionMintLock(d.Provision.Store, nickname)
	if !ok {
		return "", "", &repairStartError{http.StatusConflict, "provision_already_running",
			"provisioning already in progress for this router"}
	}
	defer release()

	// Re-mint the enrollment token; the DB write is deferred to the
	// config_written commit hook so a failed reinstall never rotates a live
	// agent's token.
	rawToken, _, kind, err := mintProvisionToken(nickname, user.Kind)
	if err != nil {
		return "", "", provisionEnrollmentStartError(err)
	}
	commit := func() error {
		if _, err := d.DB.Users().UpsertEnrollment(nickname, rawToken, kind, int64Value(user.TelegramThreadID)); err != nil {
			return err
		}
		if in.AfterCommit != nil {
			in.AfterCommit()
		}
		return nil
	}

	job := awgmInstallJob{
		BaseURL:           awgmURL,
		APIKey:            strings.TrimSpace(in.AWGMAPIKey),
		Login:             strings.TrimSpace(in.AWGMLogin),
		Password:          in.AWGMPassword,
		TerminalUser:      defaultProvisionTerminalUser,
		TerminalPassword:  in.RootPassword,
		Mode:              "bootstrap_install",
		Nickname:          nickname,
		TargetVersion:     version,
		BackendURL:        backendURL,
		RawToken:          rawToken,
		ReleaseBase:       backendURL + "/v1/releases/download",
		InitScript:        installtmpl.InitScript(),
		Checksums:         sums,
		DownloadResolveIP: d.PublicIP,
	}
	jobJSON, err := json.Marshal(job)
	if err != nil {
		return "", "", &repairStartError{http.StatusInternalServerError, errCodeInternal, err.Error()}
	}

	// Hand the single-flight lock off to Start (same nickname, same goroutine).
	release()
	jobID, err = d.Provision.Start(provision.StartReq{
		Kind:          provision.KindRepairReinstall,
		Nickname:      nickname,
		RelayPath:     resolvedRelayPath(d),
		JobJSON:       jobJSON,
		RawToken:      rawToken,
		ExtraSecrets:  []string{in.RootPassword, in.AWGMPassword, strings.TrimSpace(in.AWGMAPIKey)},
		Version:       version,
		InstallBudget: provisionInstallBudget,
		VerifyBudget:  provisionVerifyBudget,
		CommitToken:   commit,
	})
	if err != nil {
		return "", "", provisionEngineStartError(err)
	}
	return jobID, version, nil
}

// respondProvisionJobStarted writes the {job_id, steps} response shared by
// provision-install and both repair modes. It reads the freshly-created Job
// back from the Store when possible (the just-started worker may already
// have advanced a step by the time this runs) and falls back to the kind's
// static template otherwise.
func respondProvisionJobStarted(w http.ResponseWriter, d Deps, jobID string, kind provision.JobKind) {
	steps := provision.Template(kind)
	if stored, ok := d.Provision.Store.Get(jobID); ok {
		steps = stored.Steps
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(dashboardJobStartResp{JobID: jobID, Steps: steps})
}

// resolvedRelayPath returns the awgm-relay.py path to hand the engine: a
// wizard-installed override when configured, else the well-known path a
// wizard install would have used — mirrors agent_deploy_router.go/
// agent_revive.go's identical fallback. provision.resolveRelayScript (its own
// copy, see relay.go) still self-provisions the embedded relay to a temp file
// whenever neither path exists on disk, so this is a pure preference, never a
// hard requirement.
func resolvedRelayPath(d Deps) string {
	if d.AWGMRelayPath != "" {
		return d.AWGMRelayPath
	}
	return defaultAWGMRelayPath
}

// resolveProvisionVersion returns the operator-requested version, trimmed, or
// falls back to the latest published stable release.
func resolveProvisionVersion(ctx context.Context, requested string) (string, error) {
	version := strings.TrimSpace(requested)
	if version != "" {
		return version, nil
	}
	return lookupDashboardLatestVersion(ctx)
}

// isVersionDowngrade reports whether target ranks strictly below current in
// this project's own release-tag order (major.minor.patch, then RC number —
// see compareDashboardReleaseTags/parseDashboardReleaseTagRank in
// dashboard_handler.go, already used to rank the GitHub releases feed).
//
// This deliberately does NOT reuse upstream.SoftwareNewerThan: that helper's
// golang.org/x/mod/semver-backed prerelease compare treats a whole "-rcN"
// suffix as one opaque ASCII-lexical identifier (no dot separator to split
// "rc" from the number), so "rc9" sorts AFTER "rc10" — '9' (0x39) is a
// greater byte than '1' (0x31). That is the wrong order for a fleet that has
// actually shipped double- and triple-digit RC tags (rc133 seen in
// production — see project memory). compareDashboardReleaseTags parses the
// RC suffix as an integer instead, so rc9 < rc10 correctly, and reusing it
// keeps "which version is newer" a single already-tested source of truth
// shared with "latest available" resolution, rather than a second, subtly
// different implementation of the same question.
//
// An empty target or current is never a downgrade — there is nothing to
// compare against (a brand-new nickname has no LastDeployedVersion yet), and
// this must never produce a false-positive rejection.
func isVersionDowngrade(target, current string) bool {
	target = strings.TrimSpace(target)
	current = strings.TrimSpace(current)
	if target == "" || current == "" {
		return false
	}
	return compareDashboardReleaseTags(target, current) < 0
}

// provisionDeployInfo builds the DeployInfo to persist for a register/provision
// (or deploy-router, Task 10) request. current is the row as it stood before
// this request (nil for a brand-new nickname) — system-managed fields
// (versions, pending markers) and metadata this request shape has no fields
// for (ssh/ring/arch/mac; the engine auto-detects arch and always uses the
// awgm/relay path, per the provisioning-rework design spec) are preserved
// from it rather than blanked, matching dashboardEditMetadata's merge-safe
// convention.
//
// Takes plain fields rather than dashboardProvisionReq (its only caller until
// Task 10) so dashboardDeployRouterHandler's differently-shaped request —
// whose awgm_url/awgm_auth come from the stored row, not a request body field
// — can share this exact same persistence logic via runProvisionInstallCore
// instead of duplicating it.
func provisionDeployInfo(current *db.User, agentKind string, threadID int64, awgmURL, awgmAuth string) db.DeployInfo {
	info := db.DeployInfo{
		Kind:       agentKind,
		ThreadID:   threadID,
		AWGMURL:    strings.TrimSpace(awgmURL),
		AWGMAuth:   strings.TrimSpace(awgmAuth),
		DeployMode: "awgm",
	}
	if current == nil {
		return info
	}
	if info.AWGMURL == "" {
		info.AWGMURL = stringValue(current.AWGMURL)
	}
	if info.AWGMAuth == "" {
		info.AWGMAuth = stringValue(current.AWGMAuth)
	}
	info.SSHHost = stringValue(current.SSHHost)
	info.SSHPort = int64Value(current.SSHPort)
	info.SSHUser = stringValue(current.SSHUser)
	info.Arch = stringValue(current.Arch)
	info.Ring = stringValue(current.Ring)
	info.ExpectedMAC = stringValue(current.ExpectedMAC)
	info.LastDeployedVersion = stringValue(current.LastDeployedVersion)
	info.PendingVersion = stringValue(current.PendingVersion)
	info.PendingSince = stringValue(current.PendingSince)
	info.LastDeploy = stringValue(current.LastDeploy)
	return info
}

// lookupExistingUser is a nil-friendly GetByNickname: db.ErrUserNotFound
// collapses to (nil, nil) rather than propagating as an error, since "no row
// yet" is the expected, non-exceptional case for a brand-new provision.
func lookupExistingUser(database *db.DB, nickname string) (*db.User, error) {
	u, err := database.Users().GetByNickname(nickname)
	if err != nil {
		if errors.Is(err, db.ErrUserNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return u, nil
}

// provisionEnrollmentStartError maps createAgentEnrollment's sentinel errors
// to the same 400 codes the existing wizard/dashboard enrollment endpoints
// use — kept name-compatible with the request field this endpoint actually
// has (agent_kind, not kind — kind is the register/provision selector here).
func provisionEnrollmentStartError(err error) *repairStartError {
	switch {
	case errors.Is(err, errEnrollmentInvalidNickname):
		return &repairStartError{http.StatusBadRequest, "invalid_nickname", "nickname must match ^[a-z][a-z0-9_-]{1,15}$"}
	case errors.Is(err, errEnrollmentInvalidKind):
		return &repairStartError{http.StatusBadRequest, "invalid_kind", "agent_kind must be static or mobile"}
	default:
		return &repairStartError{http.StatusInternalServerError, errCodeInternal, err.Error()}
	}
}

// provisionEngineStartError maps provision.Deps.Start's only documented
// failure mode (ErrAlreadyRunning) to 409 Conflict, handing its already
// operator-friendly Error() text straight through. This can only fire in the
// few-ns gap between a caller releasing the pre-mint lock and Start
// re-acquiring it (tryProvisionMintLock closes the wide window).
func provisionEngineStartError(err error) *repairStartError {
	if errors.Is(err, provision.ErrAlreadyRunning) {
		return &repairStartError{http.StatusConflict, "already_running", err.Error()}
	}
	return &repairStartError{http.StatusInternalServerError, errCodeInternal, err.Error()}
}

// tryProvisionMintLock takes the provisioning engine's per-nickname
// single-flight lock so a token re-mint cannot race a concurrent
// provision/reinstall for the same router (createAgentEnrollment overwrites
// token_hash unconditionally, so a double-mint would desync the winning
// job's raw token from the stored hash and break a live agent's auth). The
// lock is the SAME one provision.Deps.Start acquires internally, so the
// caller MUST release before calling Start. Callers hold Store non-nil, so
// this does not nil-guard it. release идемпотентен: его безопасно звать и
// через defer, и явно перед Start.
func tryProvisionMintLock(store *provision.Store, nickname string) (release func(), ok bool) {
	if !store.TryLock(nickname) {
		return nil, false
	}
	released := false
	return func() {
		if released {
			return
		}
		released = true
		store.Unlock(nickname)
	}, true
}
