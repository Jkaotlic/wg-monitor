package backend

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/awg3panel"
	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
	"github.com/Jkaotlic/wg-monitor/internal/backend/linkrepair"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// autorepairEnv -- кабинетное окружение (владелец 100, оператор 555, админ
// 999) с движком починки: экран автопочинки читает и счётчик попыток, и
// кабинеты, и панели своих серверов.
func autorepairEnv(t *testing.T) *cabinetEnv {
	t.Helper()
	env := newCabinetEnv(t, func(d *Deps) {
		d.LinkRepair = &linkrepair.Deps{Attempts: linkrepair.Attempts{KV: d.DB.KV()}}
	})
	// Кабинет «Amnezia Premium» отключён (v0.61.3) и источником не бывает;
	// подключённый кабинет в этих тестах -- «HideMy.name».
	env.cab.accounts = map[string]VPNAccount{
		"hidemyname": {Provider: "hidemyname", Label: "HideMy.name", Connected: true,
			Options: []VPNOption{{ID: "nl", Label: "Нидерланды"}, {ID: "de", Label: "Германия"}, {ID: "fi", Label: "Финляндия"}}},
	}
	env.awg3.issuable = []awg3panel.IssuablePanel{{ID: "main", Label: "Main (Амстердам)",
		Ifaces: []awg3panel.Iface{{ID: "awg1", Title: "main"}, {ID: "awg2", Title: "reserve"}}}}
	env.awg3.issuers = map[string][]int64{"main": {cabOperator}}
	return env
}

func seedAutorepairTunnel(t *testing.T, env *cabinetEnv, tid, name string) {
	t.Helper()
	details := `{"tunnel_id":"` + tid + `","tunnel_name":"` + name + `"}`
	if err := env.d.Events().Insert(env.ownedID, "tunnel_"+tid, "ok", details, time.Now()); err != nil {
		t.Fatalf("событие VPN-туннеля: %v", err)
	}
}

func decodeAutorepair(t *testing.T, body []byte) miniappAutorepairResp {
	t.Helper()
	var resp miniappAutorepairResp
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("ответ не разобрать: %v: %s", err, body)
	}
	return resp
}

func (e *cabinetEnv) nickname(t *testing.T) string {
	t.Helper()
	u, err := e.d.Users().GetByID(e.ownedID)
	if err != nil {
		t.Fatalf("роутер: %v", err)
	}
	return u.Nickname
}

func TestAutorepair_GetDefaultsOff(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg12", "Дача")
	rec := env.do(t, cabOwner, http.MethodGet, "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body.String())
	}
	resp := decodeAutorepair(t, rec.Body.Bytes())
	if resp.Enabled || resp.Provider != "" || !resp.CanEdit {
		t.Fatalf("строки нет -- выключено, править может владелец: %+v", resp)
	}
	if resp.Suggested != nil {
		t.Fatalf("подсказки быть не должно: %+v", resp.Suggested)
	}
	if resp.HasBackup != nil {
		t.Fatalf("о резерве бэкенд без роутера не знает -- поле пустое: %v", *resp.HasBackup)
	}
	byProv := map[string]miniappAutorepairSrc{}
	for _, s := range resp.Sources {
		byProv[s.Provider] = s
	}
	if _, ok := byProv["amnezia"]; ok {
		t.Fatalf("«Amnezia Premium» отключён и источником не предлагается: %+v", resp.Sources)
	}
	hm, ok := byProv["hidemyname"]
	if !ok || !hm.OK || len(hm.Options) != 3 || hm.Options[0].ID != "nl" || hm.Options[0].Label != "Нидерланды" {
		t.Fatalf("подключённый кабинет обязан быть с вариантами: %+v", resp.Sources)
	}
	// Владелец не выдаёт с панели -- своего сервера в списке нет.
	if _, ok := byProv["awg3"]; ok {
		t.Fatalf("панель без допуска не предлагается: %+v", resp.Sources)
	}

	// Оператор с допуском видит свой сервер с парами «панель/интерфейс».
	rec = env.do(t, cabOperator, http.MethodGet, "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair", "")
	resp = decodeAutorepair(t, rec.Body.Bytes())
	var awg3 *miniappAutorepairSrc
	for i := range resp.Sources {
		if resp.Sources[i].Provider == "awg3" {
			awg3 = &resp.Sources[i]
		}
	}
	if awg3 == nil || !awg3.OK || len(awg3.Options) != 2 || awg3.Options[0].ID != "main/awg1" {
		t.Fatalf("свой сервер для допущенного: %+v", resp.Sources)
	}
	for _, s := range resp.Sources {
		for _, text := range []string{s.Label, s.Note} {
			if words := latinOutsideGuillemets(text); len(words) > 0 && s.Provider == "awg3" {
				t.Errorf("латиница вне ёлочек %v: %q", words, text)
			}
		}
	}

	// Неподключённый кабинет -- ok=false с объяснением.
	delete(env.cab.accounts, "hidemyname")
	rec = env.do(t, cabOwner, http.MethodGet, "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair", "")
	for _, s := range decodeAutorepair(t, rec.Body.Bytes()).Sources {
		if s.Provider == "hidemyname" && (s.OK || s.Note == "") {
			t.Fatalf("неподключённый кабинет -- ok=false с объяснением: %+v", s)
		}
	}
}

func TestAutorepair_SuggestFromOrigin(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg12", "Дача")
	if err := env.d.TunnelOrigins().Record(env.ownedID, "awg12", "Дача", "hidemyname", "nl", time.Now(), 0); err != nil {
		t.Fatal(err)
	}
	rec := env.do(t, cabOwner, http.MethodGet, "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair", "")
	resp := decodeAutorepair(t, rec.Body.Bytes())
	if resp.Suggested == nil || resp.Suggested.Provider != "hidemyname" || resp.Suggested.Option != "nl" ||
		resp.Suggested.Why != "так он был выпущен" {
		t.Fatalf("подсказка из происхождения: %+v", resp.Suggested)
	}
	if resp.Enabled {
		t.Fatal("подсказка режим не включает")
	}
}

func TestAutorepair_SuggestFromAwg3Name(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg13", awg3panel.TunnelName("main", "awg2"))
	rec := env.do(t, cabOperator, http.MethodGet, "/v1/miniapp/routers/{id}/tunnels/awg13/autorepair", "")
	resp := decodeAutorepair(t, rec.Body.Bytes())
	if resp.Suggested == nil || resp.Suggested.Provider != "awg3" || resp.Suggested.Option != "main/awg2" {
		t.Fatalf("подсказка по имени своего сервера: %+v", resp.Suggested)
	}
	if words := latinOutsideGuillemets(resp.Suggested.Why); len(words) > 0 {
		t.Fatalf("латиница вне ёлочек %v: %q", words, resp.Suggested.Why)
	}
	// Тот, кому панель не разрешена, подсказки на неё не получает.
	rec = env.do(t, cabOwner, http.MethodGet, "/v1/miniapp/routers/{id}/tunnels/awg13/autorepair", "")
	if resp := decodeAutorepair(t, rec.Body.Bytes()); resp.Suggested != nil {
		t.Fatalf("подсказка на чужую панель: %+v", resp.Suggested)
	}
}

func TestAutorepair_SuggestFromCabinetName(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg14", "amnezia_de")
	seedAutorepairTunnel(t, env, "awg15", "hidemy_a1b2c3")
	// «Amnezia Premium» отключён (v0.61.3): по имени amnezia_ не подсказывается
	// и при сохранённом ключе.
	rec := env.do(t, cabOwner, http.MethodGet, "/v1/miniapp/routers/{id}/tunnels/awg14/autorepair", "")
	if resp := decodeAutorepair(t, rec.Body.Bytes()); resp.Suggested != nil {
		t.Fatalf("подсказка по имени amnezia_: %+v", resp.Suggested)
	}
	rec = env.do(t, cabOwner, http.MethodGet, "/v1/miniapp/routers/{id}/tunnels/awg15/autorepair", "")
	resp := decodeAutorepair(t, rec.Body.Bytes())
	if resp.Suggested == nil || resp.Suggested.Provider != "hidemyname" || resp.Suggested.Option != "a1b2c3" {
		t.Fatalf("подсказка по имени hidemy_: %+v", resp.Suggested)
	}
	// Кабинет HideMy.name не подключён -- подсказывать его нельзя.
	delete(env.cab.accounts, "hidemyname")
	rec = env.do(t, cabOwner, http.MethodGet, "/v1/miniapp/routers/{id}/tunnels/awg15/autorepair", "")
	if resp := decodeAutorepair(t, rec.Body.Bytes()); resp.Suggested != nil {
		t.Fatalf("неподключённый кабинет в подсказке: %+v", resp.Suggested)
	}
}

func TestAutorepair_PutRejectsUnconnectedSource(t *testing.T) {
	env := autorepairEnv(t)
	delete(env.cab.accounts, "hidemyname")
	seedAutorepairTunnel(t, env, "awg12", "Дача")
	rec := env.do(t, cabOwner, http.MethodPut, "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair",
		`{"enabled":true,"provider":"hidemyname","option":"a1b2c3"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "source_not_connected") {
		t.Fatalf("код %d, хотим 409 source_not_connected: %s", rec.Code, rec.Body.String())
	}
	if _, ok, _ := env.d.TunnelRepairSettings().Get(env.ownedID, "awg12"); ok {
		t.Fatal("отказ не пишет настройку")
	}
	rec = env.do(t, cabOwner, http.MethodPut, "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair",
		`{"enabled":true,"provider":"selfhosted","option":"x"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "bad_provider") {
		t.Fatalf("код %d, хотим 400 bad_provider: %s", rec.Code, rec.Body.String())
	}
}

func TestAutorepair_PutAwg3NeedsIssuer(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg12", "Дача")
	body := `{"enabled":true,"provider":"awg3","option":"main/awg1"}`
	rec := env.do(t, cabOwner, http.MethodPut, "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair", body)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "source_forbidden") {
		t.Fatalf("код %d, хотим 403 source_forbidden: %s", rec.Code, rec.Body.String())
	}
	rec = env.do(t, cabOperator, http.MethodPut, "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("допущенный оператор: код %d: %s", rec.Code, rec.Body.String())
	}
	s, ok, err := env.d.TunnelRepairSettings().Get(env.ownedID, "awg12")
	if err != nil || !ok || !s.Enabled || s.Provider != "awg3" || s.Option != "main/awg1" || s.UpdatedBy != cabOperator {
		t.Fatalf("настройка: %+v ok=%v err=%v", s, ok, err)
	}
	resp := decodeAutorepair(t, rec.Body.Bytes())
	if !resp.Enabled || resp.Provider != "awg3" || resp.Option != "main/awg1" {
		t.Fatalf("ответ PUT -- настройка как есть: %+v", resp)
	}
}

func TestAutorepair_PutEnableClearsBlock(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg12", "Дача")
	nick := env.nickname(t)
	kv := linkrepair.Attempts{KV: env.d.KV()}
	if err := kv.Record(nick, "tunnel_awg12", false); err != nil {
		t.Fatal(err)
	}
	if ok, _ := kv.Allow(nick, "tunnel_awg12"); ok {
		t.Fatal("после провала автопочинка обязана стоять")
	}
	rec := env.do(t, cabOwner, http.MethodPut, "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair",
		`{"enabled":true,"provider":"hidemyname","option":"nl","allow_relocate":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body.String())
	}
	if ok, why := kv.Allow(nick, "tunnel_awg12"); !ok {
		t.Fatalf("включение снимает стоп (D1), а стоит: %s", why)
	}
	resp := decodeAutorepair(t, rec.Body.Bytes())
	if resp.Blocked != "" || !resp.AllowRelocate {
		t.Fatalf("ответ: %+v", resp)
	}

	// Выключение -- без проверок источника, источник остаётся на месте.
	rec = env.do(t, cabOwner, http.MethodPut, "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair", `{"enabled":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("выключение: код %d: %s", rec.Code, rec.Body.String())
	}
	s, ok, _ := env.d.TunnelRepairSettings().Get(env.ownedID, "awg12")
	if !ok || s.Enabled || s.Provider != "hidemyname" || s.Option != "nl" {
		t.Fatalf("выключение не трогает источник: %+v", s)
	}
}

func TestAutorepair_PolicyOnlyLeavesSourceAndEnabledIntact(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg12", "Дача")
	path := "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair"
	rec := env.do(t, cabOwner, http.MethodPut, path, `{"enabled":true,"provider":"hidemyname","option":"nl","allow_relocate":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("включение: %d %s", rec.Code, rec.Body.String())
	}
	rec = env.do(t, cabOwner, http.MethodPut, path, `{"policy_only":true,"policy":{"failover":false,"restart":true,"reissue":false,"failback":false},"relocate_permission":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("политика: %d %s", rec.Code, rec.Body.String())
	}
	resp := decodeAutorepair(t, rec.Body.Bytes())
	if !resp.Enabled || resp.Provider != "hidemyname" || resp.Option != "nl" || resp.AllowRelocate ||
		resp.Policy.Failover || !resp.Policy.Restart || resp.Policy.Reissue || resp.Policy.Failback {
		t.Fatalf("изменение правил заменило источник или переключило общую настройку: %+v", resp)
	}
	legacy := env.do(t, cabOwner, http.MethodPut, path, `{"enabled":false}`)
	if legacy.Code != http.StatusOK || decodeAutorepair(t, legacy.Body.Bytes()).Policy != resp.Policy {
		t.Fatalf("старый клиент потерял явную политику: %d %s", legacy.Code, legacy.Body.String())
	}
}

func TestAutorepair_OnlyReenableReleasesBackupHold(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg12", "Дача")
	nickname := env.nickname(t)
	check := "tunnel_awg12"
	path := "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair"
	repair := linkrepair.Deps{Attempts: linkrepair.Attempts{KV: env.d.KV()}}
	req := linkrepair.StartReq{Nickname: nickname, CheckName: check}
	chains := linkrepair.ReportChains{"hydraroute": {"awg10", "awg12"}}
	put := func(body string) {
		t.Helper()
		if rec := env.do(t, cabOwner, http.MethodPut, path, body); rec.Code != http.StatusOK {
			t.Fatalf("PUT: %d %s", rec.Code, rec.Body.String())
		}
	}
	put(`{"enabled":true}`)
	seedLegacyBackupHold(t, env.d, nickname, check, "HydraRoute")
	put(`{"enabled":true,"provider":"hidemyname","option":"nl"}`)
	if repair.ReturnDue(req, chains) {
		t.Fatal("an unrelated settings edit released the held route")
	}
	put(`{"enabled":false}`)
	if repair.ReturnDue(req, chains) {
		t.Fatal("disabling repair released the held route")
	}
	put(`{"enabled":true}`)
	if !repair.ReturnDue(req, chains) {
		t.Fatal("reenabling automatic repair did not release its held route")
	}
	assertBackupHoldIntent(t, env.d, nickname, check, false)
}

func TestAutorepair_FailedReenableKeepsHoldAndCanBeRetried(t *testing.T) {
	for _, tt := range []struct{ name, trigger string }{
		{"settings write", `CREATE TRIGGER fail_enable BEFORE UPDATE ON tunnel_repair_settings
			WHEN NEW.enabled = 1 BEGIN SELECT RAISE(FAIL, 'settings unavailable'); END`},
		{"hold release", `CREATE TRIGGER fail_enable BEFORE UPDATE ON tg_state
			WHEN NEW.key LIKE 'linkrepair:moved:%' BEGIN SELECT RAISE(FAIL, 'hold unavailable'); END`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := autorepairEnv(t)
			seedAutorepairTunnel(t, env, "awg12", "Дача")
			if err := env.d.TunnelRepairSettings().Put(db.TunnelRepairSetting{UserID: env.ownedID, TunnelID: "awg12", TunnelName: "Дача"}); err != nil {
				t.Fatal(err)
			}
			nickname := env.nickname(t)
			check := "tunnel_awg12"
			seedLegacyBackupHold(t, env.d, nickname, check, "HydraRoute")
			if _, err := env.d.SQL().Exec(tt.trigger); err != nil {
				t.Fatal(err)
			}
			path := "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair"
			rec := env.do(t, cabOwner, http.MethodPut, path, `{"enabled":true}`)
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("PUT: %d %s", rec.Code, rec.Body.String())
			}
			setting, _, err := env.d.TunnelRepairSettings().Get(env.ownedID, "awg12")
			if err != nil || setting.Enabled {
				t.Fatalf("failed re-enable changed settings: %+v %v", setting, err)
			}
			repair := linkrepair.Deps{Attempts: linkrepair.Attempts{KV: env.d.KV()}}
			req := linkrepair.StartReq{Nickname: nickname, CheckName: check}
			chains := linkrepair.ReportChains{"hydraroute": {"awg10", "awg12"}}
			if repair.ReturnDue(req, chains) {
				t.Fatal("failed re-enable released the route")
			}
			if _, err := env.d.SQL().Exec(`DROP TRIGGER fail_enable`); err != nil {
				t.Fatal(err)
			}
			rec = env.do(t, cabOwner, http.MethodPut, path, `{"enabled":true}`)
			if rec.Code != http.StatusOK || !repair.ReturnDue(req, chains) {
				t.Fatalf("retry: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestAutorepair_ListStates(t *testing.T) {
	env := autorepairEnv(t)
	repo := env.d.TunnelRepairSettings()
	for _, s := range []db.TunnelRepairSetting{
		{UserID: env.ownedID, TunnelID: "awg12", Enabled: true, Provider: "hidemyname", Option: "nl"},
		{UserID: env.ownedID, TunnelID: "awg13", Enabled: true},
		{UserID: env.ownedID, TunnelID: "awg14", Enabled: true, Provider: "hidemyname", Option: "de"},
		{UserID: env.ownedID, TunnelID: "awg15", Enabled: false, Provider: "hidemyname", Option: "de"},
		// Источник выключен (v0.61.3) -- своя метка; но стоп попыток главнее:
		// автопочинка тогда стоит вовсе, и «только перезапуск» был бы неправдой.
		{UserID: env.ownedID, TunnelID: "awg16", Enabled: true, Provider: "amnezia", Option: "nl"},
		{UserID: env.ownedID, TunnelID: "awg17", Enabled: true, Provider: "amnezia", Option: "nl"},
	} {
		if err := repo.Put(s); err != nil {
			t.Fatal(err)
		}
	}
	for _, tid := range []string{"awg14", "awg17"} {
		if err := (linkrepair.Attempts{KV: env.d.KV()}).Record(env.nickname(t), "tunnel_"+tid, false); err != nil {
			t.Fatal(err)
		}
	}
	rec := env.do(t, cabOperator, http.MethodGet, "/v1/miniapp/routers/{id}/autorepair", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Tunnels map[string]string `json:"tunnels"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"awg12": "on", "awg13": "limited", "awg14": "blocked", "awg16": "source_off", "awg17": "blocked"}
	if len(resp.Tunnels) != len(want) {
		t.Fatalf("метки: %v, хотим %v", resp.Tunnels, want)
	}
	for k, v := range want {
		if resp.Tunnels[k] != v {
			t.Fatalf("метки: %v, хотим %v", resp.Tunnels, want)
		}
	}

	// GET одного VPN-туннеля называет причину стопа.
	rec = env.do(t, cabOwner, http.MethodGet, "/v1/miniapp/routers/{id}/tunnels/awg14/autorepair", "")
	if r := decodeAutorepair(t, rec.Body.Bytes()); r.Blocked == "" || !r.Enabled {
		t.Fatalf("стоп обязан называться: %+v", r)
	}
}

func TestAutorepair_ForeignRouter404(t *testing.T) {
	env := autorepairEnv(t)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair", ""},
		{http.MethodPut, "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair", `{"enabled":true}`},
		{http.MethodGet, "/v1/miniapp/routers/{id}/autorepair", ""},
	} {
		rec := env.do(t, cabStranger, c.method, c.path, c.body)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s: код %d, хотим 404", c.method, c.path, rec.Code)
		}
	}
	if _, ok, _ := env.d.TunnelRepairSettings().Get(env.ownedID, "awg12"); ok {
		t.Fatal("чужой записал настройку")
	}
}

// Тумблер на роутер удалён: им никто не пользовался, а настройка теперь живёт
// на VPN-туннеле.
func TestRepairAutoRouteRemoved(t *testing.T) {
	env := autorepairEnv(t)
	rec := env.do(t, cabOwner, http.MethodPut, "/v1/miniapp/routers/{id}/repair/auto", `{"enabled":true}`)
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT /repair/auto: код %d, хотим 404/405", rec.Code)
	}
}

// Включение запоминает имя VPN-туннеля: под этим id потом может оказаться
// другой туннель, и движок обязан это заметить.
func TestAutorepair_PutStoresTunnelName(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg12", "Дача")
	rec := env.do(t, cabOwner, http.MethodPut, "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair",
		`{"enabled":true,"provider":"hidemyname","option":"nl"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body.String())
	}
	s, ok, err := env.d.TunnelRepairSettings().Get(env.ownedID, "awg12")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if s.TunnelName != "Дача" {
		t.Fatalf("имя VPN-туннеля в настройке %q, ждали «Дача»", s.TunnelName)
	}
}

// VPN-туннель переименовали после включения: GET называет прежнее имя
// (rename_pending), список ставит «стоит» с причиной, а PUT включения
// переписывает имя -- и расхождение уходит.
func TestAutorepair_RenamePendingUntilConfirmed(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg12", "Дача")
	if err := env.d.TunnelRepairSettings().Put(db.TunnelRepairSetting{
		UserID: env.ownedID, TunnelID: "awg12", TunnelName: "Старый", Enabled: true, Provider: "hidemyname", Option: "nl",
	}); err != nil {
		t.Fatal(err)
	}
	path := "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair"
	rec := env.do(t, cabOwner, http.MethodGet, path, "")
	if r := decodeAutorepair(t, rec.Body.Bytes()); r.RenamePending != "Старый" || !r.Enabled {
		t.Fatalf("расхождение имени не видно: %+v", r)
	}

	var list struct {
		Tunnels map[string]string `json:"tunnels"`
		Reasons map[string]string `json:"reasons"`
	}
	rec = env.do(t, cabOwner, http.MethodGet, "/v1/miniapp/routers/{id}/autorepair", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.Tunnels["awg12"] != "blocked" || !strings.Contains(list.Reasons["awg12"], "подтвердите") {
		t.Fatalf("список: %+v", list)
	}
	if words := latinOutsideGuillemets(list.Reasons["awg12"]); len(words) > 0 {
		t.Fatalf("латиница в причине: %v", words)
	}

	rec = env.do(t, cabOwner, http.MethodPut, path, `{"enabled":true,"provider":"hidemyname","option":"nl"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body.String())
	}
	if r := decodeAutorepair(t, rec.Body.Bytes()); r.RenamePending != "" {
		t.Fatalf("после подтверждения расхождение осталось: %+v", r)
	}
	if s, _, _ := env.d.TunnelRepairSettings().Get(env.ownedID, "awg12"); s.TunnelName != "Дача" {
		t.Fatalf("имя не переписано: %+v", s)
	}
	list.Tunnels, list.Reasons = nil, nil
	rec = env.do(t, cabOwner, http.MethodGet, "/v1/miniapp/routers/{id}/autorepair", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.Tunnels["awg12"] != "on" || list.Reasons["awg12"] != "" {
		t.Fatalf("список после подтверждения: %+v", list)
	}
}

// Смена страны «Amnezia Premium» уже израсходована -- GET это говорит, лист
// не обещает её снова.
func TestAutorepair_GetRelocateSpent(t *testing.T) {
	env := autorepairEnv(t)
	repo := env.d.TunnelRepairSettings()
	if err := repo.Put(db.TunnelRepairSetting{UserID: env.ownedID, TunnelID: "awg12", Enabled: true, Provider: "amnezia", Option: "nl", AllowRelocate: true}); err != nil {
		t.Fatal(err)
	}
	path := "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair"
	rec := env.do(t, cabOwner, http.MethodGet, path, "")
	if !strings.Contains(rec.Body.String(), `"relocate_spent":""`) {
		t.Fatalf("поле обязано быть и пустым: %s", rec.Body.String())
	}
	if err := repo.SpendRelocation(env.ownedID, "awg12", "de"); err != nil {
		t.Fatal(err)
	}
	if r := decodeAutorepair(t, env.do(t, cabOwner, http.MethodGet, path, "").Body.Bytes()); r.RelocateSpent != "de" {
		t.Fatalf("relocate_spent: %+v", r)
	}
}

// A4.2: включить автопочинку VPN-туннеля, которого у роутера нет, нельзя --
// 404, настройка не пишется. Выключить уже записанную для пропавшего --
// можно: это уборка, а не обещание.
func TestAutorepair_PutUnknownTunnel404(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg12", "Дача")
	rec := env.do(t, cabOwner, http.MethodPut, "/v1/miniapp/routers/{id}/tunnels/awg77/autorepair",
		`{"enabled":true,"provider":"amnezia","option":"nl"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("код %d, хотим 404: %s", rec.Code, rec.Body.String())
	}
	if _, ok, _ := env.d.TunnelRepairSettings().Get(env.ownedID, "awg77"); ok {
		t.Fatal("настройка для чужого VPN-туннеля записана")
	}
	rec = env.do(t, cabOwner, http.MethodPut, "/v1/miniapp/routers/{id}/tunnels/awg77/autorepair", `{"enabled":false}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("выключение без настройки и туннеля: код %d, хотим 404", rec.Code)
	}
	if err := env.d.TunnelRepairSettings().Put(db.TunnelRepairSetting{UserID: env.ownedID, TunnelID: "awg78", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	rec = env.do(t, cabOwner, http.MethodPut, "/v1/miniapp/routers/{id}/tunnels/awg78/autorepair", `{"enabled":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("выключение настройки пропавшего VPN-туннеля: код %d: %s", rec.Code, rec.Body.String())
	}
	if s, _, _ := env.d.TunnelRepairSettings().Get(env.ownedID, "awg78"); s.Enabled {
		t.Fatal("настройка пропавшего VPN-туннеля не выключилась")
	}
}

// A4.2: id панели своего сервера пишется в нижнем регистре -- движок и
// допуск сравнивают его с id панели как есть.
func TestAutorepair_PutAwg3PanelIDLowercased(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg12", "Дача")
	rec := env.do(t, cabOperator, http.MethodPut, "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair",
		`{"enabled":true,"provider":"awg3","option":" MAIN / awg1 "}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body.String())
	}
	s, _, _ := env.d.TunnelRepairSettings().Get(env.ownedID, "awg12")
	if s.Option != "main/awg1" {
		t.Fatalf("вариант записан как %q, ждали main/awg1", s.Option)
	}
}

// A4.2: сохранённый вариант своего сервера и подсказка из происхождения
// видны только тому, кому разрешена выдача с этой панели.
func TestAutorepair_Awg3OptionFilteredByPanelRight(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg12", "Дача")
	seedAutorepairTunnel(t, env, "awg13", "Склад")
	if err := env.d.TunnelRepairSettings().Put(db.TunnelRepairSetting{
		UserID: env.ownedID, TunnelID: "awg12", TunnelName: "Дача", Enabled: true, Provider: "awg3", Option: "main/awg1", UpdatedBy: cabOperator,
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.d.TunnelOrigins().Record(env.ownedID, "awg13", "Склад", "awg3", "main/awg2", time.Now(), 0); err != nil {
		t.Fatal(err)
	}
	path12 := "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair"
	path13 := "/v1/miniapp/routers/{id}/tunnels/awg13/autorepair"

	owner := decodeAutorepair(t, env.do(t, cabOwner, http.MethodGet, path12, "").Body.Bytes())
	if owner.Option != "" {
		t.Fatalf("владельцу без допуска к панели показан вариант %q", owner.Option)
	}
	if !owner.Enabled || owner.Provider != "awg3" {
		t.Fatalf("владелец обязан видеть, что автопочинка включена: %+v", owner)
	}
	if op := decodeAutorepair(t, env.do(t, cabOperator, http.MethodGet, path12, "").Body.Bytes()); op.Option != "main/awg1" {
		t.Fatalf("допущенному оператору вариант не показан: %q", op.Option)
	}

	if r := decodeAutorepair(t, env.do(t, cabOwner, http.MethodGet, path13, "").Body.Bytes()); r.Suggested != nil {
		t.Fatalf("подсказка из происхождения на чужую панель: %+v", r.Suggested)
	}
	r := decodeAutorepair(t, env.do(t, cabOperator, http.MethodGet, path13, "").Body.Bytes())
	if r.Suggested == nil || r.Suggested.Option != "main/awg2" {
		t.Fatalf("допущенный оператор без подсказки из происхождения: %+v", r.Suggested)
	}
}

// A4.3: GET говорит, что вариант настройки на роутере стоит, но проверку не
// прошёл.
func TestAutorepair_GetOptionUnconfirmed(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg12", "Дача")
	if err := env.d.TunnelRepairSettings().Put(db.TunnelRepairSetting{UserID: env.ownedID, TunnelID: "awg12", TunnelName: "Дача", Enabled: true, Provider: "amnezia", Option: "nl", AllowRelocate: true}); err != nil {
		t.Fatal(err)
	}
	path := "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair"
	if r := decodeAutorepair(t, env.do(t, cabOwner, http.MethodGet, path, "").Body.Bytes()); r.OptionUnconfirmed {
		t.Fatal("без отметки вариант назван неподтверждённым")
	}
	LinkRepairSaveUnconfirmed(env.d, nil)(env.ownedID, "awg12", "amnezia", "de")
	r := decodeAutorepair(t, env.do(t, cabOwner, http.MethodGet, path, "").Body.Bytes())
	if r.Option != "de" || !r.OptionUnconfirmed {
		t.Fatalf("ответ: option=%q unconfirmed=%v", r.Option, r.OptionUnconfirmed)
	}
}

// Зашифрованный файл кабинета без ключа: экран автопочинки говорит про ключ
// шифрования теми же словами и кодом, что экран кабинетов, а не «кабинет не
// подключён»; выбрать такой источник нельзя.
func TestAutorepair_SealedCabinetSpeaksAboutKey(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg12", "Дача")
	env.cab.accounts["hidemyname"] = VPNAccount{Provider: "hidemyname", Label: "HideMy.name",
		KeyProblem: "cabinet_key_missing", Note: "что-то своё"}
	rec := env.do(t, cabOwner, http.MethodGet, "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair", "")
	resp := decodeAutorepair(t, rec.Body.Bytes())
	var found bool
	for _, s := range resp.Sources {
		if s.Provider != "hidemyname" {
			continue
		}
		found = true
		if s.OK || s.Code != "cabinet_key_missing" || !strings.Contains(s.Note, "напишите администратору") {
			t.Fatalf("источник: %+v", s)
		}
	}
	if !found {
		t.Fatal("источника «HideMy.name» нет в ответе")
	}
	rec = env.do(t, cabOwner, http.MethodPut, "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair",
		`{"enabled":true,"provider":"hidemyname","option":"nl"}`)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "cabinet_key_missing") {
		t.Fatalf("код %d, хотим 503 cabinet_key_missing: %s", rec.Code, rec.Body.String())
	}
}

// MINI-02: тому, у кого нет права выдачи с панели своего сервера, вариант не
// показывается, но экран узнаёт, что источник скрыт, а не пуст: иначе
// «включена со своего сервера» читается как «только перезапуск».
func TestAutorepair_Awg3SourceHiddenWithoutRight(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg12", "Дача")
	if err := env.d.TunnelRepairSettings().Put(db.TunnelRepairSetting{
		UserID: env.ownedID, TunnelID: "awg12", TunnelName: "Дача", Enabled: true, Provider: "awg3", Option: "main/awg1", UpdatedBy: cabOperator,
	}); err != nil {
		t.Fatal(err)
	}
	path := "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair"
	rec := env.do(t, cabOwner, http.MethodGet, path, "")
	r := decodeAutorepair(t, rec.Body.Bytes())
	if !r.SourceHidden || r.Option != "" || r.Provider != "awg3" || !r.Enabled {
		t.Fatalf("без права: ждали source_hidden, пустой вариант, awg3: %s", rec.Body.String())
	}
	if op := decodeAutorepair(t, env.do(t, cabOperator, http.MethodGet, path, "").Body.Bytes()); op.SourceHidden || op.Option != "main/awg1" {
		t.Fatalf("допущенному источник не скрывается: %+v", op)
	}
}

// MINI-02: подтверждение без права на панель (keep_source) оставляет
// источник, выбранный допущенным, и его право выпуска (UpdatedBy -- движок
// выпускает от его имени); имя VPN-туннеля переписывается, как при обычном
// включении, стоп снимается.
func TestAutorepair_PutKeepSourcePreservesAwg3(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg12", "Дача")
	repo := env.d.TunnelRepairSettings()
	if err := repo.Put(db.TunnelRepairSetting{
		UserID: env.ownedID, TunnelID: "awg12", TunnelName: "Старый", Enabled: true,
		Provider: "awg3", Option: "main/awg1", AllowRelocate: true, UpdatedBy: cabOperator,
	}); err != nil {
		t.Fatal(err)
	}
	nick := env.nickname(t)
	kv := linkrepair.Attempts{KV: env.d.KV()}
	if err := kv.Record(nick, "tunnel_awg12", false); err != nil {
		t.Fatal(err)
	}
	path := "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair"
	rec := env.do(t, cabOwner, http.MethodPut, path, `{"enabled":true,"keep_source":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("код %d: %s", rec.Code, rec.Body.String())
	}
	s, ok, err := repo.Get(env.ownedID, "awg12")
	if err != nil || !ok || !s.Enabled || s.Provider != "awg3" || s.Option != "main/awg1" || !s.AllowRelocate || s.UpdatedBy != cabOperator {
		t.Fatalf("источник стёрт: %+v ok=%v err=%v", s, ok, err)
	}
	if s.TunnelName != "Дача" {
		t.Fatalf("имя не подтверждено: %q", s.TunnelName)
	}
	if ok, why := kv.Allow(nick, "tunnel_awg12"); !ok {
		t.Fatalf("подтверждение снимает стоп, а стоит: %s", why)
	}
	resp := decodeAutorepair(t, rec.Body.Bytes())
	if !resp.SourceHidden || resp.Provider != "awg3" || resp.RenamePending != "" {
		t.Fatalf("ответ: %+v", resp)
	}

	// Выключение -- как прежде: источник на месте.
	rec = env.do(t, cabOwner, http.MethodPut, path, `{"enabled":false,"keep_source":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("выключение: код %d: %s", rec.Code, rec.Body.String())
	}
	if s, _, _ := repo.Get(env.ownedID, "awg12"); s.Enabled || s.Provider != "awg3" || s.Option != "main/awg1" {
		t.Fatalf("выключение тронуло источник: %+v", s)
	}
}

// MINI-02: keep_source годится только для записанного своего сервера; иначе
// 400 bad_keep_source и запись не тронута.
func TestAutorepair_PutKeepSourceRejected(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg12", "Дача")
	seedAutorepairTunnel(t, env, "awg13", "Склад")
	repo := env.d.TunnelRepairSettings()
	if err := repo.Put(db.TunnelRepairSetting{
		UserID: env.ownedID, TunnelID: "awg12", TunnelName: "Дача", Enabled: false, Provider: "hidemyname", Option: "nl", UpdatedBy: cabOperator,
	}); err != nil {
		t.Fatal(err)
	}
	rec := env.do(t, cabOwner, http.MethodPut, "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair", `{"enabled":true,"keep_source":true}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "bad_keep_source") {
		t.Fatalf("не свой сервер: код %d, хотим 400 bad_keep_source: %s", rec.Code, rec.Body.String())
	}
	if s, _, _ := repo.Get(env.ownedID, "awg12"); s.Enabled || s.Provider != "hidemyname" || s.Option != "nl" || s.UpdatedBy != cabOperator {
		t.Fatalf("отказ тронул запись: %+v", s)
	}
	rec = env.do(t, cabOwner, http.MethodPut, "/v1/miniapp/routers/{id}/tunnels/awg13/autorepair", `{"enabled":true,"keep_source":true}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "bad_keep_source") {
		t.Fatalf("без записи: код %d, хотим 400 bad_keep_source: %s", rec.Code, rec.Body.String())
	}
	if _, ok, _ := repo.Get(env.ownedID, "awg13"); ok {
		t.Fatal("отказ записал настройку")
	}
}

// MINI-02, ревью: выключенную настройку своего сервера keep_source не
// включает -- иначе тот, кому выдача с панели не разрешена, включил бы
// выпуск от имени выбравшего. Ответ GET не просит подтверждения.
func TestAutorepair_PutKeepSourceRejectedWhenDisabled(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg12", "Дача")
	repo := env.d.TunnelRepairSettings()
	if err := repo.Put(db.TunnelRepairSetting{
		UserID: env.ownedID, TunnelID: "awg12", TunnelName: "Дача", Enabled: false,
		Provider: "awg3", Option: "main/awg1", UpdatedBy: cabOperator,
	}); err != nil {
		t.Fatal(err)
	}
	path := "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair"
	if r := decodeAutorepair(t, env.do(t, cabOwner, http.MethodGet, path, "").Body.Bytes()); r.SourceHidden || r.Option != "" {
		t.Fatalf("выключенная настройка: source_hidden=%v option=%q", r.SourceHidden, r.Option)
	}
	rec := env.do(t, cabOwner, http.MethodPut, path, `{"enabled":true,"keep_source":true}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "bad_keep_source") {
		t.Fatalf("код %d, хотим 400 bad_keep_source: %s", rec.Code, rec.Body.String())
	}
	if words := latinOutsideGuillemets(errMessage(t, rec.Body.Bytes())); len(words) > 0 {
		t.Fatalf("латиница в отказе: %v", words)
	}
	s, _, _ := repo.Get(env.ownedID, "awg12")
	if s.Enabled || s.Provider != "awg3" || s.Option != "main/awg1" || s.UpdatedBy != cabOperator {
		t.Fatalf("отказ тронул запись: %+v", s)
	}
}

func TestAutorepair_KeepSourceAndDisableCannotEscalateReissue(t *testing.T) {
	env := autorepairEnv(t)
	seedAutorepairTunnel(t, env, "awg12", "Дача")
	repo := env.d.TunnelRepairSettings()
	if err := repo.Put(db.TunnelRepairSetting{
		UserID: env.ownedID, TunnelID: "awg12", TunnelName: "Дача", Enabled: true,
		Provider: "awg3", Option: "main/awg1", AllowRelocate: true, UpdatedBy: cabOperator,
		Policy: &wire.AutoRepairPolicy{Failover: true, Restart: true, Reissue: false, Failback: true},
	}); err != nil {
		t.Fatal(err)
	}
	path := "/v1/miniapp/routers/{id}/tunnels/awg12/autorepair"

	// keep_source без policy не должен сбрасывать Reissue=false в nil (= default true).
	rec := env.do(t, cabOwner, http.MethodPut, path, `{"enabled":true,"keep_source":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("keep_source: код %d: %s", rec.Code, rec.Body.String())
	}
	s, ok, _ := repo.Get(env.ownedID, "awg12")
	if !ok || s.Policy == nil || s.Policy.Reissue {
		t.Fatalf("keep_source без policy включил/обнулил Reissue: %+v", s.Policy)
	}

	// Выключение не должно давать поднять Reissue=true оператору без права awg3.
	rec = env.do(t, cabOwner, http.MethodPut, path, `{"enabled":false,"policy":{"failover":true,"restart":true,"reissue":true,"failback":true}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable with reissue=true: код %d: %s", rec.Code, rec.Body.String())
	}
	s, ok, _ = repo.Get(env.ownedID, "awg12")
	if !ok || s.Enabled || s.Policy == nil || s.Policy.Reissue {
		t.Fatalf("выключение с policy подняло Reissue=true: %+v", s.Policy)
	}
}

func errMessage(t *testing.T, body []byte) string {
	t.Helper()
	var e map[string]any
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("ответ не разобрать: %v: %s", err, body)
	}
	for _, k := range []string{"message", "error"} {
		if v, ok := e[k].(string); ok && v != "" {
			return v
		}
	}
	return string(body)
}
