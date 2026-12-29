package backend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/Jkaotlic/wg-monitor/internal/backend/awg3panel"
	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// Автопочинка VPN-туннеля со стороны мини-аппа (v0.54): настройка на
// туннель, подсказка источника и метки для вкладки «VPN-туннели».
//
// Права -- те же, что у прочих действий, меняющих роутер: владелец,
// операторы и админ (miniappRouterAllowed). Источник «свой сервер» -- только
// тем, кому разрешена выдача с этой панели (miniappCanIssueAwg3).

type miniappAutorepairResp struct {
	Enabled       bool                   `json:"enabled"`
	Provider      string                 `json:"provider"`
	Option        string                 `json:"option"`
	AllowRelocate bool                   `json:"allow_relocate"`
	Policy        wire.AutoRepairPolicy  `json:"policy"`
	Suggested     *miniappAutorepairPick `json:"suggested,omitempty"`
	Sources       []miniappAutorepairSrc `json:"sources"`
	// Blocked -- почему автопочинка включена, но стоит (лимит попыток,
	// провал до человека). Пусто -- не стоит.
	Blocked string `json:"blocked,omitempty"`
	// RenamePending -- прежнее имя VPN-туннеля, если после включения его
	// переименовали: перезапуск идёт, а выпуск конфига ждёт, пока человек
	// подтвердит автопочинку (PUT включения перепишет имя). Пусто -- имя то же.
	RenamePending string `json:"rename_pending,omitempty"`
	// SourceOff -- источник настройки выключен целиком (v0.61.3: «Amnezia
	// Premium»): что сделать человеку; автопочинка только перезапускает,
	// конфиг не выпускает. Пусто -- источник работает.
	SourceOff string `json:"source_off,omitempty"`
	// RelocateSpent -- страна «Amnezia Premium», которую автопочинка уже
	// выпустила при смене локации (одна на настройку); "" -- не выпускала.
	RelocateSpent string `json:"relocate_spent"`
	// OptionUnconfirmed -- вариант настройки стоит на роутере, но проверку
	// не прошёл: автопочинка сменила локацию, и доказать её не вышло.
	OptionUnconfirmed bool `json:"option_unconfirmed,omitempty"`
	// SourceHidden -- источник настройки «свой сервер», но вариант (панель и
	// интерфейс) этому человеку не показан: выдачи с этой панели ему не
	// разрешено. Экран пишет «из «Свой сервер»», а не «только перезапуск»,
	// и подтверждает включение с keep_source, не трогая источник.
	SourceHidden bool `json:"source_hidden,omitempty"`
	// NeedsSource -- автопочинка включена, но источник/вариант перевыпуска не
	// выбран (доступен только перезапуск).
	NeedsSource bool `json:"needs_source,omitempty"`
	// HasBackup -- есть ли у VPN-туннеля запасной в общем наборе правил.
	// Снимок наборов правил живёт на роутере и бэкендом не хранится, а
	// спрашивать роутер из GET нельзя -- поэтому пока всегда nil: «не знаем».
	HasBackup *bool `json:"has_backup,omitempty"`
	CanEdit   bool  `json:"can_edit"`
}

type miniappAutorepairPick struct {
	Provider string `json:"provider"`
	Option   string `json:"option"`
	Why      string `json:"why"`
}

type miniappAutorepairOpt struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type miniappAutorepairSrc struct {
	Provider string                 `json:"provider"`
	Label    string                 `json:"label"`
	Options  []miniappAutorepairOpt `json:"options"`
	OK       bool                   `json:"ok"`
	Note     string                 `json:"note,omitempty"`
	// Code -- код сбоя ключа шифрования кабинетов (cabinet_key_missing /
	// cabinet_key_wrong); пусто -- причина другая.
	Code string `json:"code,omitempty"`
}

type miniappAutorepairReq struct {
	Enabled            bool                   `json:"enabled"`
	Provider           string                 `json:"provider"`
	Option             string                 `json:"option"`
	AllowRelocate      bool                   `json:"allow_relocate"`
	Policy             *wire.AutoRepairPolicy `json:"policy"`
	PolicyOnly         bool                   `json:"policy_only"`
	RelocatePermission *bool                  `json:"relocate_permission"`
	// KeepSource -- включить, оставив записанный источник «свой сервер» как
	// есть (Provider, Option, AllowRelocate и право выпуска UpdatedBy): так
	// подтверждает тот, кому вариант не показан (SourceHidden).
	KeepSource bool `json:"keep_source"`
}

// Состояния меток вкладки «VPN-туннели». Выключенных в ответе нет.
const (
	autorepairStateOn      = "on"
	autorepairStateLimited = "limited"
	autorepairStateBlocked = "blocked"
	// autorepairStateSourceOff -- источник настройки выключен целиком
	// (v0.61.3: «Amnezia Premium»): только перезапуск, нужен другой источник.
	autorepairStateSourceOff = "source_off"
)

// miniappAutorepairCabinets -- кабинеты-источники и их имена на случай, если
// кабинет не ответил и подписи от него нет. «Amnezia Premium» здесь нет:
// кабинет отключён (v0.61.3), выпускать из него автопочинке нечем.
var miniappAutorepairCabinets = []struct{ provider, label string }{
	{RepairProviderHideMy, "HideMy.name"},
}

// miniappAutorepairTunnelID -- id VPN-туннеля из пути. awg-manager называет
// туннели короткими латинскими id («awg12»); всё прочее -- не туннель, и
// писать под таким ключом настройку незачем.
func miniappAutorepairTunnelID(r *http.Request) (string, bool) {
	tid := strings.TrimSpace(r.PathValue("tunnel_id"))
	if tid == "" || len(tid) > 64 {
		return "", false
	}
	for _, c := range tid {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.'
		if !ok {
			return "", false
		}
	}
	return tid, true
}

// miniappAutorepairRouter -- общий вход трёх маршрутов: роутер виден этому
// человеку, иначе 404 (чужой роутер не виден даже для отказа).
func miniappAutorepairRouter(d Deps, w http.ResponseWriter, r *http.Request) (int64, int64, *db.User, bool) {
	tg, _ := miniappUserFromContext(r.Context())
	routerID, ok := parseMiniappRouterID(r)
	if !ok || !miniappRouterAllowed(d, tg, routerID) {
		writeJSONError(w, http.StatusNotFound, "not_found", "router not found")
		return 0, 0, nil, false
	}
	u, err := d.DB.Users().GetByID(routerID)
	if errors.Is(err, db.ErrUserNotFound) || (err == nil && u == nil) {
		writeJSONError(w, http.StatusNotFound, "not_found", "router not found")
		return 0, 0, nil, false
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "router lookup failed")
		return 0, 0, nil, false
	}
	return tg, routerID, u, true
}

// miniappAutorepairBlocked -- причина стопа автопочинки; пусто -- не стоит
// или движка нет.
func miniappAutorepairBlocked(d Deps, nickname, tunnelID string) string {
	if d.LinkRepair == nil || d.LinkRepair.Attempts.KV == nil {
		return ""
	}
	if blocked, why := d.LinkRepair.Attempts.Blocked(nickname, miniappTunnelPrefix+tunnelID); blocked {
		return why
	}
	return ""
}

// miniappAutorepairRenamed -- настройку включали для VPN-туннеля с другим
// именем (то же правило, что у движка: не знаем одного из имён -- своя).
func miniappAutorepairRenamed(stored, current string) bool {
	stored, current = strings.TrimSpace(stored), strings.TrimSpace(current)
	return stored != "" && current != "" && stored != current
}

// miniappAutorepairRenameReason -- причина стопа в списке меток.
const miniappAutorepairRenameReason = "VPN-туннель переименован — подтвердите автопочинку на его экране"

// miniappAutorepairAwg3 -- панели своих серверов, с которых этот человек
// может выпускать на этот роутер, тем же отбором, что экран выпуска.
func miniappAutorepairAwg3(ctx context.Context, d Deps, tg, routerID int64) []awg3panel.IssuablePanel {
	if d.Awg3Panels == nil {
		return nil
	}
	list, err := d.Awg3Panels.IssuablePanels(ctx, tg, miniappIsAdmin(tg, d.TelegramAdminUserID))
	if err != nil {
		if d.Logger != nil {
			d.Logger.Warn("autorepair: панели своих серверов не прочитались", "err", err)
		}
		return nil
	}
	out := make([]awg3panel.IssuablePanel, 0, len(list))
	for _, p := range list {
		if miniappCanIssueAwg3(d, tg, routerID, p.ID) {
			out = append(out, p)
		}
	}
	return out
}

// miniappAutorepairSources -- из чего можно выпускать конфиг для этого
// VPN-туннеля: кабинеты роутера и разрешённые панели своих серверов.
func miniappAutorepairSources(ctx context.Context, d Deps, tg, routerID int64, panels []awg3panel.IssuablePanel) []miniappAutorepairSrc {
	out := []miniappAutorepairSrc{}
	for _, c := range miniappAutorepairCabinets {
		src := miniappAutorepairSrc{Provider: c.provider, Label: c.label, Options: []miniappAutorepairOpt{}}
		switch {
		case d.VPNCabinet == nil:
			src.Note = "кабинеты провайдеров не подключены к бэкенду"
		default:
			acc, err := d.VPNCabinet.Account(ctx, routerID, c.provider)
			switch {
			case err != nil:
				if d.Logger != nil {
					d.Logger.Warn("autorepair: кабинет не ответил", "provider", c.provider, "err", err)
				}
				src.Note = "кабинет не ответил — попробуйте позже"
			case acc.KeyProblem != "":
				src.Code, src.Note = acc.KeyProblem, miniappCabinetErrorText(acc.KeyProblem)
			case !acc.Connected:
				src.Note = strings.TrimSpace(acc.Note)
				if src.Note == "" {
					src.Note = "кабинет не подключён"
				}
			default:
				src.OK = true
				if l := strings.TrimSpace(acc.Label); l != "" {
					src.Label = l
				}
				for _, o := range acc.Options {
					if id := strings.TrimSpace(o.ID); id != "" {
						src.Options = append(src.Options, miniappAutorepairOpt{ID: id, Label: o.Label})
					}
				}
			}
		}
		out = append(out, src)
	}
	// Свой сервер -- только если хоть одна панель разрешена: показывать
	// источник, которым человек воспользоваться не может, -- обещать лишнее.
	if len(panels) > 0 {
		src := miniappAutorepairSrc{Provider: RepairProviderAwg3, Label: "Свой сервер", Options: []miniappAutorepairOpt{}}
		var down []string
		for _, p := range panels {
			if p.Unavailable {
				down = append(down, "«"+p.Label+"»")
				continue
			}
			for _, i := range p.Ifaces {
				title := strings.TrimSpace(i.Title)
				if title == "" {
					title = i.ID
				}
				src.Options = append(src.Options, miniappAutorepairOpt{
					ID:    p.ID + "/" + i.ID,
					Label: "«" + p.Label + "» · «" + title + "»",
				})
			}
		}
		src.OK = len(src.Options) > 0
		if len(down) > 0 {
			src.Note = "не отвечает: " + strings.Join(down, ", ")
		}
		out = append(out, src)
	}
	return out
}

// miniappAutorepairSuggest -- откуда, скорее всего, выпущен этот VPN-туннель.
// Порядок -- спека §2: происхождение, имя своего сервера, имя кабинета.
// Подсказка режим не включает: подтверждает человек.
func miniappAutorepairSuggest(d Deps, routerID int64, tunnelID string, panels []awg3panel.IssuablePanel, sources []miniappAutorepairSrc) *miniappAutorepairPick {
	// offered -- у «Amnezia Premium» подсказывается только страна из списка
	// (выпущенная): иначе подсказка вела бы к новому месту в подписке.
	offered := func(provider, option string) bool {
		if provider != RepairProviderAmnezia {
			return true
		}
		for _, s := range sources {
			if s.Provider != provider {
				continue
			}
			for _, o := range s.Options {
				if o.ID == option {
					return true
				}
			}
		}
		return false
	}
	if o, ok, err := d.DB.TunnelOrigins().Get(routerID, tunnelID); err == nil && ok {
		switch o.Provider {
		case RepairProviderAmnezia, RepairProviderHideMy, RepairProviderAwg3:
			// Свой сервер -- только панель, с которой этому человеку
			// разрешена выдача (panels уже отобраны правом).
			if o.Provider == RepairProviderAwg3 && !miniappAutorepairPanelListed(panels, o.Variant) {
				break
			}
			if strings.TrimSpace(o.Variant) != "" && offered(o.Provider, o.Variant) {
				return &miniappAutorepairPick{Provider: o.Provider, Option: o.Variant, Why: "так он был выпущен"}
			}
		}
	}
	name := miniappTunnelNameForCheck(d, routerID, miniappTunnelPrefix+tunnelID)
	if name == "" {
		return nil
	}
	for _, p := range panels {
		for _, i := range p.Ifaces {
			if awg3panel.TunnelName(p.ID, i.ID) == name {
				return &miniappAutorepairPick{Provider: RepairProviderAwg3, Option: p.ID + "/" + i.ID,
					Why: "так называются VPN-туннели со своего сервера «" + p.Label + "»"}
			}
		}
	}
	connected := func(provider string) bool {
		for _, s := range sources {
			if s.Provider == provider {
				return s.OK
			}
		}
		return false
	}
	for _, c := range []struct{ prefix, provider string }{
		{"amnezia_", RepairProviderAmnezia},
		{"hidemy_", RepairProviderHideMy},
	} {
		if rest, ok := strings.CutPrefix(name, c.prefix); ok && rest != "" && connected(c.provider) && offered(c.provider, rest) {
			return &miniappAutorepairPick{Provider: c.provider, Option: rest,
				Why: "так называются VPN-туннели из кабинета"}
		}
	}
	return nil
}

// miniappAutorepairPanelOf -- id панели из варианта «панель/интерфейс» в
// нижнем регистре (так id панелей и хранятся).
func miniappAutorepairPanelOf(option string) string {
	panel, _, _ := strings.Cut(option, "/")
	return strings.ToLower(strings.TrimSpace(panel))
}

// miniappAutorepairPanelListed -- панель варианта есть среди разрешённых.
func miniappAutorepairPanelListed(panels []awg3panel.IssuablePanel, option string) bool {
	id := miniappAutorepairPanelOf(option)
	if id == "" {
		return false
	}
	for _, p := range panels {
		if strings.ToLower(p.ID) == id {
			return true
		}
	}
	return false
}

func miniappAutorepairBuild(ctx context.Context, d Deps, tg int64, u *db.User, tunnelID string) (miniappAutorepairResp, error) {
	s, found, err := d.DB.TunnelRepairSettings().Get(u.ID, tunnelID)
	if err != nil {
		return miniappAutorepairResp{}, err
	}
	resp := miniappAutorepairResp{CanEdit: true, Policy: wire.DefaultAutoRepairPolicy()}
	if found {
		resp.Enabled, resp.Provider, resp.Option, resp.AllowRelocate = s.Enabled, s.Provider, s.Option, s.AllowRelocate
		if s.Policy != nil {
			resp.Policy = *s.Policy
		}
		resp.RelocateSpent = s.RelocateSpent
		resp.SourceOff = RepairSourceOff(s.Provider)
		// Вариант своего сервера (панель и интерфейс) -- только тому, кому
		// с этой панели разрешена выдача: остальным -- что источник «свой
		// сервер», без подробностей чужой панели.
		if s.Provider == RepairProviderAwg3 && !miniappCanIssueAwg3(d, tg, u.ID, miniappAutorepairPanelOf(s.Option)) {
			resp.Option = ""
			// Скрытый источник подтверждают только у включённой настройки
			// (после переименования): выключенную без права на панель
			// включают заново со своим источником.
			resp.SourceHidden = s.Enabled
		}
		if o, ok, err := d.DB.TunnelOrigins().Get(u.ID, tunnelID); err == nil && ok && o.Unconfirmed &&
			o.Provider == s.Provider && o.Variant == s.Option && resp.Option != "" {
			resp.OptionUnconfirmed = true
		}
	}
	if resp.Enabled {
		resp.Blocked = miniappAutorepairBlocked(d, u.Nickname, tunnelID)
		cur := miniappTunnelNameForCheck(d, u.ID, miniappTunnelPrefix+tunnelID)
		if miniappAutorepairRenamed(s.TunnelName, cur) {
			resp.RenamePending = strings.TrimSpace(s.TunnelName)
		}
		resp.NeedsSource = !resp.SourceHidden && resp.SourceOff == "" &&
			(strings.TrimSpace(resp.Provider) == "" || strings.TrimSpace(resp.Option) == "")
	}
	panels := miniappAutorepairAwg3(ctx, d, tg, u.ID)
	resp.Sources = miniappAutorepairSources(ctx, d, tg, u.ID, panels)
	resp.Suggested = miniappAutorepairSuggest(d, u.ID, tunnelID, panels, resp.Sources)
	return resp, nil
}

func writeMiniappAutorepair(w http.ResponseWriter, resp miniappAutorepairResp) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(resp)
}

// miniappAutorepairGetHandler -- настройка автопочинки VPN-туннеля, источники
// и подсказка, для экрана туннеля и листа включения.
func miniappAutorepairGetHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("part") != "autorepair" {
			http.NotFound(w, r)
			return
		}
		tg, _, u, ok := miniappAutorepairRouter(d, w, r)
		if !ok {
			return
		}
		tid, ok := miniappAutorepairTunnelID(r)
		if !ok {
			writeJSONError(w, http.StatusBadRequest, "bad_tunnel", "bad tunnel_id")
			return
		}
		resp, err := miniappAutorepairBuild(r.Context(), d, tg, u, tid)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "settings not read")
			return
		}
		writeMiniappAutorepair(w, resp)
	}
}

// miniappAutorepairPutHandler включает и выключает автопочинку VPN-туннеля.
//
// Включение проверяет источник: кабинет подключён, свой сервер разрешён этому
// человеку; и снимает стоп после провала (D1) -- человек посмотрел и решил
// попробовать снова. Выключение проверок не требует и источник не трогает:
// повторное включение откроет лист с тем же выбором.
func miniappAutorepairPutHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tg, routerID, u, ok := miniappAutorepairRouter(d, w, r)
		if !ok {
			return
		}
		tid, ok := miniappAutorepairTunnelID(r)
		if !ok {
			writeJSONError(w, http.StatusBadRequest, "bad_tunnel", "bad tunnel_id")
			return
		}
		if !requireJSONContentType(w, r) {
			return
		}
		var req miniappAutorepairReq
		if !decodeWizardJSON(w, r, &req) {
			return
		}
		req.Provider = strings.TrimSpace(req.Provider)
		req.Option = strings.TrimSpace(req.Option)
		switch req.Provider {
		case "", RepairProviderAmnezia, RepairProviderHideMy, RepairProviderAwg3:
		default:
			writeJSONError(w, http.StatusBadRequest, "bad_provider", "неизвестный источник")
			return
		}
		if req.Provider == RepairProviderAwg3 {
			// id панели -- в нижнем регистре, как его хранит список панелей:
			// иначе движок и допуск не узнают свою панель.
			if panel, iface, ok := strings.Cut(req.Option, "/"); ok {
				req.Option = strings.ToLower(strings.TrimSpace(panel)) + "/" + strings.TrimSpace(iface)
			}
		}
		if req.Provider == "" {
			// Урезанный режим -- только перезапуск: варианту и смене локации
			// без источника взяться неоткуда.
			req.Option, req.AllowRelocate = "", false
		}
		repo := d.DB.TunnelRepairSettings()
		cur, found, err := repo.Get(routerID, tid)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "settings not read")
			return
		}
		// VPN-туннель должен быть у роутера (те же события, что у экрана
		// VPN-туннелей). Исключение -- выключить уже записанную настройку
		// пропавшего туннеля: это уборка, она ничего не обещает.
		names := miniappTunnelNames(d, routerID)
		tunnelName, known := names[miniappTunnelPrefix+tid]
		if !known && (req.PolicyOnly || req.Enabled || !found) {
			writeJSONError(w, http.StatusNotFound, "tunnel_not_found", "VPN-туннель не найден на роутере")
			return
		}
		if req.PolicyOnly {
			if req.Policy == nil {
				writeJSONError(w, http.StatusBadRequest, "bad_repair_policy", "Укажите правила автопочинки.")
				return
			}
			if cur.Provider == RepairProviderAwg3 && !miniappCanIssueAwg3(d, tg, routerID, miniappAutorepairPanelOf(cur.Option)) {
				req.Policy.Reissue = cur.Policy == nil || cur.Policy.Reissue
			}
			if req.RelocatePermission != nil && (cur.Provider == RepairProviderHideMy || cur.Provider == RepairProviderAmnezia) {
				cur.AllowRelocate = *req.RelocatePermission
			}
			cur.UserID, cur.TunnelID, cur.Policy = routerID, tid, req.Policy
			if err := repo.Put(cur); err != nil {
				writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "Не удалось сохранить правила автопочинки.")
				return
			}
		} else if !req.Enabled {
			if (found && cur.Enabled) || req.Policy != nil {
				cur.UserID, cur.TunnelID, cur.Enabled = routerID, tid, false
				if req.Policy != nil {
					if found && cur.Provider == RepairProviderAwg3 && !miniappCanIssueAwg3(d, tg, routerID, miniappAutorepairPanelOf(cur.Option)) {
						req.Policy.Reissue = cur.Policy == nil || cur.Policy.Reissue
					}
					cur.Policy = req.Policy
				}
				if err := repo.Put(cur); err != nil {
					writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "settings not saved")
					return
				}
			}
		} else {
			next := db.TunnelRepairSetting{
				UserID: routerID, TunnelID: tid, Enabled: true,
				// Имя -- из тех же событий роутера, что и подсказка источника:
				// по нему движок узнает, что под этим id уже другой VPN-туннель.
				TunnelName: tunnelName,
				Provider:   req.Provider, Option: req.Option, AllowRelocate: req.AllowRelocate, Policy: req.Policy,
				UpdatedBy: tg,
			}
			if req.KeepSource {
				// Подтверждает тот, кому вариант своего сервера не показан
				// (MINI-02): источник и право выпуска остаются за тем, кто его
				// выбрал, -- движок выпускает конфиг от имени UpdatedBy. Права
				// на панель у подтверждающего нет по определению, его не сверяем.
				// Только у включённой настройки: выключенную keep_source снова
				// включил бы от чужого имени (или от того, кому выпуск запрещён).
				if !found || !cur.Enabled || cur.Provider != RepairProviderAwg3 {
					writeJSONError(w, http.StatusBadRequest, "bad_keep_source",
						"Включить автопочинку со своего сервера может только тот, кому разрешена выдача с его панели: выберите другой источник.")
					return
				}
				next.Provider, next.Option, next.AllowRelocate, next.UpdatedBy =
					cur.Provider, cur.Option, cur.AllowRelocate, cur.UpdatedBy
				if next.Policy == nil {
					if cur.Policy != nil {
						cp := *cur.Policy
						next.Policy = &cp
					}
				} else {
					// Re-enabling an existing provider's issuance belongs to
					// a person who can issue from that provider.
					next.Policy.Reissue = cur.Policy == nil || cur.Policy.Reissue
				}
			} else if !miniappAutorepairCheckSource(r.Context(), d, w, tg, routerID, req) {
				return
			} else if req.Provider == "" && next.Policy != nil && next.Policy.Reissue {
				next.Policy.Reissue = false
			}
			repair := d.LinkRepair
			resuming := !cur.Enabled && repair != nil && repair.Attempts.KV != nil
			if resuming && repair.Store != nil {
				if !repair.Store.TryLock(u.Nickname) {
					writeJSONError(w, http.StatusConflict, "already_running", "На роутере уже идёт починка или переключение. Дождитесь окончания и включите автопочинку ещё раз.")
					return
				}
				defer repair.Store.Unlock(u.Nickname)
				cur, found, err = repo.Get(routerID, tid)
				if err != nil {
					writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "settings not read")
					return
				}
				resuming = !cur.Enabled
			}
			if err := repo.Put(next); err != nil {
				writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "settings not saved")
				return
			}
			if resuming {
				if err := repair.ResumeAutomaticReturn(u.Nickname, miniappTunnelPrefix+tid); err != nil {
					var restoreErr error
					if found {
						restoreErr = repo.Put(cur)
					} else {
						restoreErr = repo.Delete(routerID, tid)
					}
					if d.Logger != nil {
						d.Logger.Warn("autorepair: решение о возврате не записалось", "nickname", u.Nickname, "tunnel_id", tid, "err", err, "restore_err", restoreErr)
					}
					writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "automatic return not resumed")
					return
				}
			}
			if !resuming && repair != nil && repair.Attempts.KV != nil {
				if err := repair.Attempts.Clear(u.Nickname, miniappTunnelPrefix+tid); err != nil && d.Logger != nil {
					d.Logger.Warn("autorepair: стоп не снялся", "nickname", u.Nickname, "tunnel_id", tid, "err", err)
				}
			}
		}
		if d.Logger != nil {
			d.Logger.Info("miniapp autorepair set", "nickname", u.Nickname, "tunnel_id", tid,
				"enabled", req.Enabled, "provider", req.Provider, "keep_source", req.KeepSource, "by", tg)
		}
		resp, err := miniappAutorepairBuild(r.Context(), d, tg, u, tid)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "settings not read")
			return
		}
		writeMiniappAutorepair(w, resp)
	}
}

// miniappAutorepairCheckSource -- источник при включении доступен. Пустой
// источник -- урезанный режим (только перезапуск), его проверять не на чем.
func miniappAutorepairCheckSource(ctx context.Context, d Deps, w http.ResponseWriter, tg, routerID int64, req miniappAutorepairReq) bool {
	switch req.Provider {
	case "":
		return true
	case RepairProviderAmnezia:
		// Кабинет отключён (v0.61.3): с ним автопочинка не включается.
		miniappAmneziaOff(w, req.Provider, nil)
		return false
	case RepairProviderAwg3:
		panel, iface, ok := strings.Cut(req.Option, "/")
		panel, iface = strings.ToLower(strings.TrimSpace(panel)), strings.TrimSpace(iface)
		if !ok || panel == "" || iface == "" {
			writeJSONError(w, http.StatusBadRequest, "bad_option", "выберите панель и интерфейс своего сервера")
			return false
		}
		if !miniappCanIssueAwg3(d, tg, routerID, panel) {
			writeJSONError(w, http.StatusForbidden, "source_forbidden", "выпуск с этого сервера вам не разрешён")
			return false
		}
		return true
	default:
		if req.Option == "" {
			writeJSONError(w, http.StatusBadRequest, "bad_option", "выберите страну или сервер")
			return false
		}
		if d.VPNCabinet == nil {
			writeJSONError(w, http.StatusConflict, "source_not_connected", "кабинет не подключён")
			return false
		}
		acc, err := d.VPNCabinet.Account(ctx, routerID, req.Provider)
		if err == nil && acc.KeyProblem != "" {
			writeMiniappCabinetError(w, http.StatusServiceUnavailable, acc.KeyProblem)
			return false
		}
		if err != nil || !acc.Connected {
			writeJSONError(w, http.StatusConflict, "source_not_connected", "кабинет не подключён")
			return false
		}
		return true
	}
}

// miniappAutorepairListHandler -- метки вкладки «VPN-туннели» одним запросом.
// Снимок роутера не трогается: он приходит от агента, а настройка живёт на
// бэкенде.
func miniappAutorepairListHandler(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, routerID, u, ok := miniappAutorepairRouter(d, w, r)
		if !ok {
			return
		}
		list, err := d.DB.TunnelRepairSettings().List(routerID)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, errCodeInternal, "settings not read")
			return
		}
		// Reasons -- почему VPN-туннель «стоит», когда причина не в счётчике
		// попыток (переименован и ждёт подтверждения).
		resp := struct {
			Tunnels map[string]string `json:"tunnels"`
			Reasons map[string]string `json:"reasons,omitempty"`
		}{Tunnels: map[string]string{}, Reasons: map[string]string{}}
		var names map[string]string
		for _, s := range list {
			if !s.Enabled {
				continue
			}
			if strings.TrimSpace(s.TunnelName) != "" && names == nil {
				names = miniappTunnelNames(d, routerID)
			}
			state := autorepairStateOn
			switch {
			case miniappAutorepairBlocked(d, u.Nickname, s.TunnelID) != "" && RepairSourceOff(s.Provider) != "":
				// Стоп попыток (потолок или провал до обновления) главнее
				// выключенного источника: автопочинка стоит вовсе, и «только
				// перезапуск» был бы неправдой.
				state = autorepairStateBlocked
			case RepairSourceOff(s.Provider) != "":
				// Источник выключен -- главнее переименования: подтверждать
				// настройку, выпуск по которой всё равно не идёт, незачем.
				state = autorepairStateSourceOff
			case miniappAutorepairRenamed(s.TunnelName, names[miniappTunnelPrefix+s.TunnelID]):
				state = autorepairStateBlocked
				resp.Reasons[s.TunnelID] = miniappAutorepairRenameReason
			case miniappAutorepairBlocked(d, u.Nickname, s.TunnelID) != "":
				state = autorepairStateBlocked
			case s.Provider == "":
				state = autorepairStateLimited
			}
			resp.Tunnels[s.TunnelID] = state
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(resp)
	}
}
