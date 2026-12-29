package backend

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/Jkaotlic/wg-monitor/internal/backend/awg3panel"
	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/internal/backend/provision"
	"github.com/Jkaotlic/wg-monitor/internal/backend/replace"
	"github.com/Jkaotlic/wg-monitor/internal/backend/selfhostedamnezia"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// Мастер замены конфига со стороны HTTP: запустить и посмотреть, как идёт.
//
// Задание живёт в бэкенде, а не в экране: операция длиннее любого запроса и
// обязана переживать закрытие приложения. Поэтому запуск отвечает сразу, а
// экран потом спрашивает состояние -- с любого устройства и в любой момент.

type miniappReplaceReq struct {
	Provider    string `json:"provider"`
	OptionID    string `json:"option_id"`
	InstanceID  string `json:"instance_id,omitempty"`
	OldTunnelID string `json:"old_tunnel_id"`
	PolicyName  string `json:"policy_name"`
	RebindRules bool   `json:"rebind_rules,omitempty"`
	TunnelName  string `json:"tunnel_name,omitempty"`
	Conf        string `json:"conf,omitempty"`
}

func (miniappReplaceReq) String() string       { return miniappHiddenValue }
func (miniappReplaceReq) GoString() string     { return miniappHiddenValue }
func (miniappReplaceReq) LogValue() slog.Value { return slog.StringValue(miniappHiddenValue) }

type miniappReplaceStep struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

type miniappReplaceResp struct {
	JobID string               `json:"job_id,omitempty"`
	State string               `json:"state,omitempty"`
	Hint  string               `json:"hint,omitempty"`
	Steps []miniappReplaceStep `json:"steps,omitempty"`
	// Running -- идёт ли замена прямо сейчас. Экран рисует по нему шаги
	// вместо кнопки: параллельные замены запрещены.
	Running bool `json:"running"`
	// CheckName и TunnelID -- что чинит починка линии (MINI-05): экран
	// рисует «Чиню» только у этого VPN-туннеля. Замена конфига их не шлёт.
	CheckName string `json:"check_name,omitempty"`
	TunnelID  string `json:"tunnel_id,omitempty"`
}

func miniappReplaceJobResp(job provision.Job) miniappReplaceResp {
	out := miniappReplaceResp{
		JobID:   job.ID,
		State:   string(job.State),
		Hint:    job.Hint,
		Running: job.State == provision.StateRunning,
	}
	for _, s := range job.Steps {
		out.Steps = append(out.Steps, miniappReplaceStep{Name: s.Name, Status: string(s.Status), Detail: s.Detail})
	}
	return out
}

// miniappReplaceStartHandler запускает замену. Доступно всем, у кого есть
// доступ к роутеру: замена конфига -- это починка (прежний туннель остаётся
// на месте), а дробить права оператора значит показывать ему кнопку, которая
// ему запрещена (спека рабочего места, §4.2).
func miniappReplaceStartHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		telegramUserID, _ := miniappUserFromContext(r.Context())
		routerID, ok := parseMiniappRouterID(r)
		if !ok || !miniappRouterAllowed(d, telegramUserID, routerID) {
			writeJSONError(w, http.StatusNotFound, "not_found", "router not found")
			return
		}
		if d.Replace == nil {
			writeJSONError(w, http.StatusServiceUnavailable, errCodeInternal, "config replacement is not configured")
			return
		}
		if !requireJSONContentType(w, r) {
			return
		}
		var req miniappReplaceReq
		if !decodeWizardJSONLimit(w, r, &req, miniappImportMaxBody) {
			return
		}
		provider := strings.ToLower(strings.TrimSpace(req.Provider))
		known := provider == "awg3panel" || provider == "selfhosted" || provider == "conf"
		if !known {
			for _, p := range miniappVPNProviders {
				if p == provider {
					known = true
					break
				}
			}
		}
		if !known {
			writeJSONError(w, http.StatusBadRequest, "unknown_provider", "provider is not one this app knows")
			return
		}
		// Кабинет Amnezia отключён (v0.61.3): отказ до выпуска, задание не
		// заводится, на роутере ничего не меняется.
		if miniappAmneziaOff(w, provider, nil) {
			return
		}
		oldTunnelID := strings.TrimSpace(req.OldTunnelID)
		policyName := strings.TrimSpace(req.PolicyName)
		if oldTunnelID == "" || (policyName == "" && !req.RebindRules) {
			writeJSONError(w, http.StatusBadRequest, "missing_fields", "old_tunnel_id and either policy_name or rebind_rules are required")
			return
		}
		// Заменяемый туннель проверяется по latest_events ЭТОГО роутера (без 30-минутного
		// отсечения): чужой или выдуманный идентификатор не проходит, а давно
		// остановленный или офлайн-туннель остаётся заменяемым.
		if !miniappResolveKnownTunnel(d, routerID, oldTunnelID) {
			writeJSONError(w, http.StatusBadRequest, "unknown_tunnel", "old_tunnel_id does not match a known tunnel on this router")
			return
		}
		u, err := d.DB.Users().GetByID(routerID)
		if errors.Is(err, db.ErrUserNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", "router not found")
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "router lookup failed")
			return
		}

		startReq := replace.StartReq{
			RouterID:    routerID,
			Nickname:    u.Nickname,
			Provider:    provider,
			OptionID:    strings.TrimSpace(req.OptionID),
			OldTunnelID: oldTunnelID,
			PolicyName:  policyName,
			RebindRules: req.RebindRules,
		}
		switch provider {
		case "awg3panel":
			instID := strings.ToLower(strings.TrimSpace(req.InstanceID))
			if d.Awg3Panels == nil {
				writeMiniappCabinetError(w, http.StatusServiceUnavailable, "awg3_not_configured")
				return
			}
			if !miniappCanIssueAwg3(d, telegramUserID, routerID, instID) {
				writeMiniappDeployError(w, http.StatusNotFound, "not_found", "Роутер не найден")
				return
			}
			iface := strings.TrimSpace(req.OptionID)
			if instID == "" || iface == "" {
				writeJSONError(w, http.StatusBadRequest, "missing_fields", "instance_id and option_id are required")
				return
			}
			tunnelName := awg3panel.TunnelName(instID, iface)
			panels := d.Awg3Panels
			nickname := u.Nickname
			startReq.OptionID = iface
			startReq.SkipOrigin = true
			startReq.IssueFunc = func(ctx context.Context) (replace.Issued, error) {
				rc, err := panels.FreshConfigForRouter(ctx, instID, iface, nickname)
				if err != nil {
					return replace.Issued{}, err
				}
				return replace.Issued{TunnelName: tunnelName, Conf: rc.Conf, Backend: wire.SelectAWGImportBackend(rc.Conf, "")}, nil
			}
		case "selfhosted":
			if !miniappIsAdmin(telegramUserID, d.TelegramAdminUserID) {
				writeMiniappDeployError(w, http.StatusNotFound, "not_found", "Роутер не найден")
				return
			}
			if d.SelfHosted == nil {
				writeMiniappCabinetError(w, http.StatusServiceUnavailable, "selfhosted_not_configured")
				return
			}
			instID := strings.TrimSpace(req.InstanceID)
			if instID == "" {
				writeJSONError(w, http.StatusBadRequest, "missing_fields", "instance_id is required")
				return
			}
			sh := d.SelfHosted
			clientName := miniappSelfHostedClientName(u.Nickname)
			nickname := u.Nickname
			startReq.OptionID = instID
			startReq.SkipOrigin = true
			startReq.IssueFunc = func(ctx context.Context) (replace.Issued, error) {
				issued, inst, err := sh.Issue(ctx, instID, clientName)
				if err != nil {
					return replace.Issued{}, err
				}
				return replace.Issued{
					TunnelName: selfhostedamnezia.TunnelName(inst.ID, nickname),
					Conf:       issued.Config,
					Backend:    wire.SelectAWGImportBackend(issued.Config, ""),
				}, nil
			}
		case "conf":
			rawConf := []byte(strings.TrimSpace(req.Conf))
			if len(rawConf) == 0 || len(rawConf) > miniappImportMaxConf {
				writeJSONError(w, http.StatusBadRequest, "invalid_conf", "conf is required and must be within limit")
				return
			}
			if _, ok := parseMiniappImportConf(rawConf); !ok {
				writeJSONError(w, http.StatusBadRequest, "invalid_conf", "conf must contain valid [Interface] PrivateKey and [Peer] PublicKey")
				return
			}
			tName := strings.ToLower(strings.TrimSpace(req.TunnelName))
			if tName == "" {
				tName = "conf_replace"
			}
			if !miniappImportNameRe.MatchString(tName) {
				writeJSONError(w, http.StatusBadRequest, "invalid_name", "invalid tunnel_name")
				return
			}
			confCopy := append([]byte(nil), rawConf...)
			startReq.OptionID = tName
			startReq.SkipOrigin = true
			startReq.IssueFunc = func(context.Context) (replace.Issued, error) {
				return replace.Issued{TunnelName: tName, Conf: confCopy, Backend: wire.SelectAWGImportBackend(confCopy, "")}, nil
			}
		default:
			if startReq.OptionID == "" {
				writeJSONError(w, http.StatusBadRequest, "missing_fields", "option_id is required")
				return
			}
		}

		// Версия агента -- та, о которой роутер сообщил сам в последнем
		// отчёте. Мастер по ней решает, доживёт ли задание до конца: команд
		// promote и tunnel_power у старого агента нет, а узнать это на
		// четвёртом шаге -- значит уже потратить конфиг и завести на роутере
		// лишний туннель.
		agentVersion := ""
		if u.LastDeployedVersion != nil {
			agentVersion = *u.LastDeployedVersion
		}
		startReq.AgentVersion = agentVersion
		jobID, err := d.Replace.Start(startReq)
		if errors.Is(err, replace.ErrAgentTooOld) {
			// Отказ по состоянию роутера, а не по форме запроса: экран должен
			// сказать «обновите агента», а не «что-то пошло не так».
			writeJSONError(w, http.StatusBadRequest, "agent_too_old", err.Error())
			return
		}
		if errors.Is(err, replace.ErrAlreadyRunning) {
			// Не ошибка запроса, а состояние роутера: экран покажет идущую
			// операцию вместо кнопки.
			writeJSONError(w, http.StatusConflict, "already_running", err.Error())
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, err.Error())
			return
		}
		if d.Logger != nil {
			d.Logger.Info("miniapp replace started",
				"nickname", u.Nickname, "user_id", u.ID, "provider", provider, "option", req.OptionID, "job_id", jobID)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(miniappReplaceResp{JobID: jobID, State: string(provision.StateRunning), Running: true})
	}
}

// miniappReplaceStatusHandler отвечает, что сейчас с заменой на этом роутере.
// Спрашивают именно про роутер, а не про идентификатор задания: операцию
// могли запустить с другого устройства.
func miniappReplaceStatusHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		telegramUserID, _ := miniappUserFromContext(r.Context())
		routerID, ok := parseMiniappRouterID(r)
		if !ok || !miniappRouterAllowed(d, telegramUserID, routerID) {
			writeJSONError(w, http.StatusNotFound, "not_found", "router not found")
			return
		}
		if d.Replace == nil || d.Replace.Store == nil {
			writeJSONError(w, http.StatusServiceUnavailable, errCodeInternal, "config replacement is not configured")
			return
		}
		u, err := d.DB.Users().GetByID(routerID)
		if err != nil {
			writeJSONError(w, http.StatusNotFound, "not_found", "router not found")
			return
		}
		job, ok := d.Replace.Store.LatestForKind(u.Nickname, replace.KindReplaceConfig)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if !ok {
			// Пустой ответ -- это «замен не было», а не ошибка.
			_ = json.NewEncoder(w).Encode(miniappReplaceResp{})
			return
		}
		_ = json.NewEncoder(w).Encode(miniappReplaceJobResp(job))
	}
}

func miniappResolveKnownTunnel(d Deps, routerID int64, tunnelID string) bool {
	tunnelID = strings.TrimSpace(tunnelID)
	if tunnelID == "" {
		return false
	}
	if _, ok := miniappResolveTunnelArgs(d, routerID, tunnelID); ok {
		return true
	}
	_, ok, err := d.DB.Events().LatestEvent(routerID, miniappTunnelPrefix+tunnelID)
	return err == nil && ok
}
