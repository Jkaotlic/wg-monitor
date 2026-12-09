package backend

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
)

// miniappSettingsResp — то, по каким правилам бот судит об этом роутере.
//
// Экран настроек показывает их числами, и числа обязаны быть ЖИВЫМИ: в макете
// пороги стояли «60/120 сек» от руки, а на домашнем бэкенде это 120/180/3600.
// Нарисованная настройка, которой нет, хуже отсутствующей строки: по ней
// человек считает, через сколько придёт тревога.
//
// Здесь настройки бота из backend.yaml и признаки панели ЭТОГО роутера из
// базы (как и role). Версии панели и прошивки экран берёт из фактов проверок
// (/events), и дублировать их сюда значило бы завести второй источник правды
// об одном.
type miniappSettingsResp struct {
	// SilenceAfterSec — сколько секунд без отчёта делают роутер «молчащим».
	// Значение уже выбрано по типу роутера: у мобильного оно другое, и
	// показывать оба, заставляя человека угадывать своё, незачем.
	SilenceAfterSec int `json:"silence_after_sec"`
	// OfflineAfterSec заполняется только у мобильных: у статичного «молчит» и
	// «выключен» -- одно и то же событие, и второе число там было бы копией.
	OfflineAfterSec      int    `json:"offline_after_sec,omitempty"`
	AlertAfterFails      int    `json:"alert_after_fails"`
	NoisyAlertAfterFails int    `json:"noisy_alert_after_fails,omitempty"`
	RecoveryAfterOKs     int    `json:"recovery_after_oks"`
	AgentVersion         string `json:"agent_version,omitempty"`
	Mobile               bool   `json:"mobile,omitempty"`
	// Role -- кем этот человек приходится роутеру: "owner", "operator" или
	// "admin". Экран рисует по ней кнопки, которых серверу иначе пришлось бы
	// отказывать -- обслуживание (включая установку прошивки) открыто всем
	// трём (решение оператора 14.09), а Role остаётся для действий, чей круг
	// уже: например, панель (PanelKnown/PanelScope/PanelURL) видят только владелец и админ.
	Role string `json:"role,omitempty"`
	// NotifyMuted -- выключены ли уведомления об этом роутере лично у того,
	// кто смотрит экран. У каждого получателя своё значение, поэтому оно и
	// живёт в ответе экрана, а не в общих настройках роутера.
	NotifyMuted bool `json:"notify_muted"`
	// PanelKnown/PanelScope/PanelURL -- панель awg-manager роутера: известна
	// ли, откроется ли вне дома и сама ссылка (прошедший panelAddress, без
	// логина и пароля). Ссылку клиент открывает во внешнем браузере напрямую
	// (решение оператора 18.09 отменило билеты и «адрес не попадает в API»).
	// Видят владелец и админ; оператору роутера строки нет вовсе.
	PanelKnown bool   `json:"panel_known,omitempty"`
	PanelScope string `json:"panel_scope,omitempty"`
	PanelURL   string `json:"panel_url,omitempty"`
}

func miniappRouterSettingsHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		telegramUserID, _ := miniappUserFromContext(r.Context())
		routerID, ok := parseMiniappRouterID(r)
		if !ok || !miniappRouterAllowed(d, telegramUserID, routerID) {
			writeJSONError(w, http.StatusNotFound, "not_found", "router not found")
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
		role := ""
		if miniappIsAdmin(telegramUserID, d.TelegramAdminUserID) {
			role = "admin"
		} else if r, rerr := d.DB.RouterAccessRole(routerID, telegramUserID); rerr == nil {
			role = r
		}
		policy := dashboardStatusPolicyFromDeps(d)
		// Состояние личного выключателя: у каждого получателя своё, поэтому
		// читается по паре «человек + роутер», а не по роутеру.
		muted, mErr := d.DB.NotifyMutes().IsMuted(telegramUserID, routerID)
		if mErr != nil && d.Logger != nil {
			d.Logger.Warn("miniapp: notify mute lookup failed", "router_id", routerID, "err", mErr)
		}
		resp := miniappSettingsResp{
			AlertAfterFails:  d.Thresholds.Fail,
			RecoveryAfterOKs: d.Thresholds.Recovery,
			Mobile:           u.IsMobile(),
			Role:             role,
			NotifyMuted:      muted,
		}
		if u.IsMobile() {
			resp.SilenceAfterSec = int(policy.MobileStaleAfter / time.Second)
			resp.OfflineAfterSec = int(policy.MobileOfflineAfter / time.Second)
			// У мобильного порог тревоги свой: 4G-линия моргает сама по себе,
			// и общий счёт провалов дал бы тревогу на каждом переезде.
			if d.MobileFailThreshold > resp.AlertAfterFails {
				resp.AlertAfterFails = d.MobileFailThreshold
			}
		} else {
			resp.SilenceAfterSec = int(policy.StaticStaleAfter / time.Second)
		}
		if d.AlertPolicy.NoisyFailThreshold > resp.AlertAfterFails {
			resp.NoisyAlertAfterFails = d.AlertPolicy.NoisyFailThreshold
		}
		if u.LastDeployedVersion != nil {
			resp.AgentVersion = *u.LastDeployedVersion
		}
		if addr := miniappPanelURLFor(role, u.AWGMURL); addr != "" {
			resp.PanelKnown = true
			resp.PanelScope = panelScope(addr)
			resp.PanelURL = addr
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(resp)
	}
}
