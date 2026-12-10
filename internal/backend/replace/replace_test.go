package replace

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/provision"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// fakeCommander -- очередь команд в тесте: запоминает, что уехало агенту, и
// отвечает по сценарию.
type fakeCommander struct {
	mu             sync.Mutex
	sent           []wire.Command
	replies        map[string]wire.CommandResult // по действию
	handshakeAfter int                           // сколько раз route_status ответит «рукопожатия нет»
	statusCalls    int
	silent         map[string]bool // действия, на которые роутер молчит
	garbageStatus  bool            // route_status отвечает не снимком
}

func (f *fakeCommander) Enqueue(_ int64, cmd wire.Command) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, cmd)
	return nil
}

func (f *fakeCommander) AwaitResult(_ context.Context, _ int64, id string, _ time.Duration) (*wire.CommandResult, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var action string
	for _, c := range f.sent {
		if c.ID == id {
			action = c.Action
		}
	}
	if f.silent[action] {
		return nil, false
	}
	if action == "route_status" {
		if f.garbageStatus {
			return &wire.CommandResult{ID: id, Status: "ok", Output: "<html>502 Bad Gateway</html>"}, true
		}
		f.statusCalls++
		snap := wire.RouteSnapshot{Tunnels: []wire.TunnelMeta{
			{ID: "awg21", Name: "amnezia_nl", HasHandshake: f.statusCalls > f.handshakeAfter, HandshakeAge: 3},
			{ID: "awg11", Name: "old"},
			// Обмен ключами был, но давно: живым такой VPN-туннель не считается.
			{ID: "awg31", Name: "stale", HasHandshake: true, HandshakeAge: 900},
			// Обмен был, а возраста агент не прислал (0 на проводе) -- свежим
			// не считается.
			{ID: "awg41", Name: "ageless", HasHandshake: true},
		}}
		b, _ := json.Marshal(snap)
		return &wire.CommandResult{ID: id, Status: "ok", Output: string(b)}, true
	}
	if res, ok := f.replies[action]; ok {
		res.ID = id
		return &res, true
	}
	return &wire.CommandResult{ID: id, Status: "ok", Output: "готово"}, true
}

func (f *fakeCommander) actions() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.sent))
	for _, c := range f.sent {
		out = append(out, c.Action)
	}
	return out
}

func (f *fakeCommander) argsOf(action string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.sent {
		if c.Action == action {
			return c.Args
		}
	}
	return nil
}

type fakeCabinet struct {
	conf []byte
	err  error
}

func (f fakeCabinet) IssueConfig(context.Context, int64, string, string) (Issued, error) {
	if f.err != nil {
		return Issued{}, f.err
	}
	return Issued{TunnelName: "amnezia_nl", Conf: f.conf, Backend: "nativewg"}, nil
}

type fakeOrigin struct {
	mu   sync.Mutex
	rows []string
}

func (f *fakeOrigin) Record(routerID int64, tunnelID, tunnelName, provider, option string, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows = append(f.rows, strings.Join([]string{tunnelID, tunnelName, provider, option}, "/"))
	return nil
}

// noteLog -- сообщения в личку, как их получил бы владелец. Мастер сначала
// закрывает задание и только потом пишет, поэтому законченное задание ещё не
// значит отправленное сообщение: читать его надо через wait, под замком.
type noteLog struct {
	mu    sync.Mutex
	texts []string
}

func (n *noteLog) add(_ context.Context, _ int64, text string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.texts = append(n.texts, text)
}

func (n *noteLog) wait(t *testing.T, count int) []string {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		n.mu.Lock()
		got := append([]string(nil), n.texts...)
		n.mu.Unlock()
		if len(got) >= count {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("сообщений в личку меньше %d", count)
	return nil
}

func deps(t *testing.T, cmd *fakeCommander, cab Cabinet, origin *fakeOrigin, notes *noteLog) Deps {
	t.Helper()
	return Deps{
		Store:          provision.NewStore(),
		Commands:       cmd,
		Cabinet:        cab,
		Origin:         origin,
		Notify:         notes.add,
		BaseCtx:        context.Background(),
		AwaitStep:      time.Second,
		HandshakeTries: 3,
		HandshakeWait:  time.Millisecond,
		Sleep:          func(context.Context, time.Duration) {},
	}
}

// ownerReads -- всё, что из мастера читает человек: детали шагов на экране
// замены (и на экране починки, которая идёт через этот же мастер), итоговая
// подсказка и сообщение в личку.
func ownerReads(job provision.Job, notes []string) []string {
	out := []string{job.Hint}
	for _, s := range job.Steps {
		out = append(out, s.Detail)
	}
	return append(out, notes...)
}

// assertOwnerVocabulary -- словарь приложения. Там это VPN-туннель с именем,
// которое дал владелец, а идентификатор («awg21») -- мелкая подпись; общий
// набор правил, а не политика; обмен ключами, а не рукопожатие. «Линия»
// отменена владельцем проекта: в каждом упоминании -- «VPN-туннель». Человек
// переходит из сообщения в приложение и обязан найти там то, о чём читал.
func assertOwnerVocabulary(t *testing.T, texts []string) {
	t.Helper()
	for _, text := range texts {
		low := strings.ToLower(text)
		for _, bad := range []string{"awg21", "awg11", "лини", "политик", "рукопожат"} {
			if strings.Contains(low, bad) {
				t.Errorf("человек читает %q: %q", bad, text)
			}
		}
		if words := latinOutsideQuotes(text); len(words) > 0 {
			t.Errorf("человек читает инженерию %v: %q", words, text)
		}
	}
}

// latinOutsideQuotes -- латинские слова вне ёлочек. Имена VPN-туннелей и
// наборов владелец видит в ёлочках, «VPN» -- часть слова «VPN-туннель». Всё
// остальное латиницей -- имя команды агента, ответ awg-manager или ошибка
// разбора JSON: инженерия, которую владелец прочесть не может.
var (
	quotedRe    = regexp.MustCompile(`«[^»]*»`)
	latinWordRe = regexp.MustCompile(`[A-Za-z]{2,}`)
)

func latinOutsideQuotes(text string) []string {
	bare := quotedRe.ReplaceAllString(text, "«»")
	bare = strings.ReplaceAll(bare, "VPN", "")
	return latinWordRe.FindAllString(bare, -1)
}

func waitJob(t *testing.T, d Deps, id string) provision.Job {
	t.Helper()
	// 15 с, а не 3: под нагрузкой всего прогона фоновое задание не успевало,
	// и такой же ожидатель в linkrepair флапал.
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		job, ok := d.Store.Get(id)
		if ok && job.State != provision.StateRunning {
			return job
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("задание не завершилось за отведённое время")
	return provision.Job{}
}

func startReq() StartReq {
	return StartReq{
		RouterID: 1, Nickname: "testkeen",
		Provider: "amnezia", OptionID: "nl",
		OldTunnelID: "awg11", PolicyName: "HydraRoute",
		AgentVersion: "v0.46.0",
	}
}

// Счастливый путь: шесть шагов, прежний туннель выключен и НЕ удалён,
// происхождение записано, в топик ушло уведомление.
func TestReplace_HappyPath(t *testing.T) {
	cmd := &fakeCommander{replies: map[string]wire.CommandResult{
		"tunnel_import":    {Status: "ok", Output: `✅ Туннель "amnezia_nl" создан (id=awg21)`},
		"check_via_tunnel": {Status: "ok", Output: "Exit IP: 203.0.113.19"},
		"check_direct":     {Status: "ok", Output: "Exit IP: 203.0.113.7"},
	}}
	origin := &fakeOrigin{}
	notes := &noteLog{}
	d := deps(t, cmd, fakeCabinet{conf: []byte("[Interface]\n")}, origin, notes)

	id, err := d.Start(startReq())
	if err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, d, id)
	if job.State != provision.StateSuccess {
		t.Fatalf("state=%s hint=%s steps=%+v", job.State, job.Hint, job.Steps)
	}
	for _, s := range job.Steps {
		if s.Status != provision.StepDone {
			t.Errorf("шаг %s = %s (%s)", s.Name, s.Status, s.Detail)
		}
	}
	// Конфиг уехал агенту -- и только агенту.
	importArgs := cmd.argsOf("tunnel_import")
	if importArgs["conf"] != base64.StdEncoding.EncodeToString([]byte("[Interface]\n")) {
		t.Fatalf("агенту не тот конфиг: %+v", importArgs)
	}
	// Прежний туннель НЕ удаляется, а выключается.
	if got := cmd.argsOf("tunnel_power"); got["tunnel_id"] != "awg11" || got["on"] != false {
		t.Fatalf("прежний туннель обязан быть выключен, а не удалён: %+v", got)
	}
	for _, a := range cmd.actions() {
		if a == "tunnel_delete" {
			t.Fatal("удаление туннеля недопустимо ни при каком исходе")
		}
	}
	if len(origin.rows) != 1 || !strings.HasPrefix(origin.rows[0], "awg21/amnezia_nl/amnezia/nl") {
		t.Fatalf("происхождение конфига не записано: %+v", origin.rows)
	}
	got := notes.wait(t, 1)
	// Новый VPN-туннель владелец найдёт в приложении по имени, а не по id=awg21.
	if len(got) != 1 || !strings.Contains(got[0], "VPN-туннель «amnezia_nl»") {
		t.Fatalf("в личку не ушло внятное уведомление: %+v", got)
	}
	assertOwnerVocabulary(t, ownerReads(job, got))
}

// Рукопожатия нет: до политики дело не доходит, новый туннель выключается,
// прежний не трогается вовсе.
func TestReplace_NoHandshakeRollsBack(t *testing.T) {
	cmd := &fakeCommander{
		replies:        map[string]wire.CommandResult{"tunnel_import": {Status: "ok", Output: "создан (id=awg21)"}},
		handshakeAfter: 99,
	}
	notes := &noteLog{}
	d := deps(t, cmd, fakeCabinet{conf: []byte("[Interface]\n")}, &fakeOrigin{}, notes)

	id, _ := d.Start(startReq())
	job := waitJob(t, d, id)
	if job.State != provision.StateFailed {
		t.Fatalf("state=%s", job.State)
	}
	if !strings.Contains(job.Hint, "обменялся ключами") {
		t.Fatalf("подсказка не называет причину: %q", job.Hint)
	}
	assertOwnerVocabulary(t, ownerReads(job, notes.wait(t, 1)))
	for _, a := range cmd.actions() {
		if a == "route_policy_promote" {
			t.Fatal("до политики дело доходить не должно: линия не поднялась")
		}
	}
	power := cmd.argsOf("tunnel_power")
	if power["tunnel_id"] != "awg21" || power["on"] != false {
		t.Fatalf("новый туннель обязан быть выключен откатом: %+v", power)
	}
}

// Адрес выхода не сменился -- значит трафик через новый туннель не идёт.
// Откат обязан вернуть политику прежнему туннелю.
func TestReplace_SameExitIPRollsBackPolicy(t *testing.T) {
	cmd := &fakeCommander{replies: map[string]wire.CommandResult{
		"tunnel_import":    {Status: "ok", Output: "создан (id=awg21)"},
		"check_via_tunnel": {Status: "ok", Output: "Exit IP: 203.0.113.7"},
		"check_direct":     {Status: "ok", Output: "Exit IP: 203.0.113.7"},
	}}
	notes := &noteLog{}
	d := deps(t, cmd, fakeCabinet{conf: []byte("[Interface]\n")}, &fakeOrigin{}, notes)

	id, _ := d.Start(startReq())
	job := waitJob(t, d, id)
	if job.State != provision.StateFailed {
		t.Fatalf("state=%s hint=%s", job.State, job.Hint)
	}
	if !strings.Contains(job.Hint, "тот же адрес") {
		t.Fatalf("подсказка не объясняет провал: %q", job.Hint)
	}
	// Политику вернули прежнему туннелю: promote ушёл дважды, второй -- на старый.
	promotes := 0
	var lastPromote map[string]any
	cmd.mu.Lock()
	for _, c := range cmd.sent {
		if c.Action == "route_policy_promote" {
			promotes++
			lastPromote = c.Args
		}
	}
	cmd.mu.Unlock()
	if promotes != 2 || lastPromote["tunnel_id"] != "awg11" {
		t.Fatalf("откат политики не сделан: promotes=%d last=%+v", promotes, lastPromote)
	}
	got := notes.wait(t, 1)
	if !strings.Contains(strings.Join(got, " "), "не удалась") {
		t.Fatalf("в личку не ушло сообщение о провале: %+v", got)
	}
	// Откат владелец читает так же, как успех: что с его линиями теперь.
	assertOwnerVocabulary(t, ownerReads(job, got))
}

// Одна замена на роутер: вторая не заводится, а честно говорит, что идёт первая.
func TestReplace_OneAtATime(t *testing.T) {
	cmd := &fakeCommander{
		replies:        map[string]wire.CommandResult{"tunnel_import": {Status: "ok", Output: "создан (id=awg21)"}},
		handshakeAfter: 99,
	}
	notes := &noteLog{}
	d := deps(t, cmd, fakeCabinet{conf: []byte("[Interface]\n")}, &fakeOrigin{}, notes)
	d.HandshakeWait = 50 * time.Millisecond
	d.Sleep = func(ctx context.Context, dur time.Duration) { time.Sleep(dur) }

	if _, err := d.Start(startReq()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Start(startReq()); err == nil {
		t.Fatal("вторая замена не должна запускаться")
	} else if !strings.Contains(err.Error(), "уже идёт") {
		t.Fatalf("err = %v", err)
	}
}

// Кабинет отказал -- на роутер не уходит ничего вовсе.
func TestReplace_CabinetFailureTouchesNothing(t *testing.T) {
	cmd := &fakeCommander{}
	notes := &noteLog{}
	d := deps(t, cmd, fakeCabinet{err: context.DeadlineExceeded}, &fakeOrigin{}, notes)

	id, _ := d.Start(startReq())
	job := waitJob(t, d, id)
	if job.State != provision.StateFailed {
		t.Fatalf("state=%s", job.State)
	}
	if len(cmd.actions()) != 0 {
		t.Fatalf("роутер не должен был получить ни одной команды: %v", cmd.actions())
	}
}

// Мастер не спрашивал, умеет ли агент то, что ему предстоит. На роутере с
// v0.14.4 это кончалось хуже, чем отказом: шаг 1 успевал ВЫПУСТИТЬ конфиг в
// платном кабинете, шаг 2 -- завести на роутере новый туннель, и только на
// promote агент отвечал «не знаю такой команды». Откат при этом опирался на
// tunnel_power -- команду, которой у старого агента тоже нет, -- поэтому
// лишний туннель оставался на роутере, а конфиг был потрачен.
//
// Отказ обязан случиться ДО первого необратимого шага.
func TestReplace_RefusesOldAgent(t *testing.T) {
	cmd := &fakeCommander{}
	cab := &countingCabinet{}
	notes := &noteLog{}
	d := deps(t, cmd, cab, &fakeOrigin{}, notes)

	req := startReq()
	req.AgentVersion = "v0.14.4"
	id, err := d.Start(req)

	if !errors.Is(err, ErrAgentTooOld) {
		t.Fatalf("ожидали ErrAgentTooOld, получили %v (job=%q)", err, id)
	}
	if id != "" {
		t.Fatalf("задание не должно заводиться: %q", id)
	}
	if cab.calls != 0 {
		t.Fatalf("кабинет не должен был выпускать конфиг: вызовов %d", cab.calls)
	}
	// Замок обязан остаться свободным: иначе один отказ запирал бы роутер на
	// весь TTL задания.
	if !d.Store.TryLock(req.Nickname) {
		t.Fatal("замок роутера остался занят после отказа")
	}
	if !strings.Contains(err.Error(), "0.14.4") {
		t.Errorf("в отказе нет текущей версии: %v", err)
	}
}

func TestReplace_AllowsCurrentAndUnknownAgent(t *testing.T) {
	for _, v := range []string{"v0.18.0", "v0.19.3", "", "неизвестно"} {
		cmd := &fakeCommander{replies: map[string]wire.CommandResult{
			"tunnel_import":    {Status: "ok", Output: `✅ Туннель "amnezia_nl" создан (id=awg21)`},
			"check_via_tunnel": {Status: "ok", Output: "Exit IP: 203.0.113.19"},
			"check_direct":     {Status: "ok", Output: "Exit IP: 203.0.113.7"},
			"exit_ip_probe":    {Status: "ok", Output: `{"vpn_ip":"203.0.113.19","direct_ip":"203.0.113.7","changed":true}`},
		}}
		notes := &noteLog{}
		d := deps(t, cmd, fakeCabinet{conf: []byte("[Interface]\n")}, &fakeOrigin{}, notes)
		req := startReq()
		req.AgentVersion = v
		// Неизвестную версию не запрещаем: агент мог не сообщить её вовсе, а
		// отказ по незнанию перекрыл бы работу исправным роутерам.
		id, err := d.Start(req)
		if err != nil {
			t.Fatalf("версия %q: %v", v, err)
		}
		if job := waitJob(t, d, id); job.State != provision.StateSuccess {
			t.Fatalf("версия %q: state=%s hint=%s", v, job.State, job.Hint)
		}
	}
}

// Отказ роутера доходит до владельца: в подсказку на экране и в личку. Раньше
// туда уезжал сырой ответ агента -- «route_policy_promote: роутер не ответил»,
// «tunnel_import: awgmgr client not configured», ошибка разбора JSON. Имя
// команды и инженерный английский -- в лог оператору, а человек читает, ЧТО
// не вышло и почему, словами.
func TestReplace_RouterFailuresReachOwnerAsWords(t *testing.T) {
	base := func() map[string]wire.CommandResult {
		return map[string]wire.CommandResult{
			"tunnel_import":    {Status: "ok", Output: `✅ Туннель "amnezia_nl" создан (id=awg21)`},
			"check_via_tunnel": {Status: "ok", Output: "Exit IP: 203.0.113.19"},
			"check_direct":     {Status: "ok", Output: "Exit IP: 203.0.113.7"},
		}
	}
	cases := []struct {
		name  string
		setup func(*fakeCommander)
		want  []string // что подсказка обязана назвать
	}{
		{"молчит на переводе набора", func(f *fakeCommander) {
			f.silent = map[string]bool{"route_policy_promote": true}
		}, []string{"общий набор", "не ответил"}},
		{"молчит на проверке адреса", func(f *fakeCommander) {
			f.silent = map[string]bool{"check_via_tunnel": true}
		}, []string{"адрес выхода", "не ответил"}},
		{"молчит, пока ждём обмена ключами", func(f *fakeCommander) {
			f.silent = map[string]bool{"route_status": true}
		}, []string{"ключами", "не ответил"}},
		{"агент отказал импорту", func(f *fakeCommander) {
			f.replies["tunnel_import"] = wire.CommandResult{Status: "err", Output: "awgmgr client not configured"}
		}, []string{"завести", "ошибкой"}},
		{"агент не уложился", func(f *fakeCommander) {
			f.replies["tunnel_import"] = wire.CommandResult{Status: "timeout", Output: "tunnel_import exceeded its execution timeout: signal: killed"}
		}, []string{"завести", "не уложился"}},
		{"снимок не разобрался", func(f *fakeCommander) {
			f.garbageStatus = true
		}, []string{"ключами", "непонятн"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := &fakeCommander{replies: base()}
			tc.setup(cmd)
			notes := &noteLog{}
			d := deps(t, cmd, fakeCabinet{conf: []byte("[Interface]\n")}, &fakeOrigin{}, notes)

			id, err := d.Start(startReq())
			if err != nil {
				t.Fatal(err)
			}
			job := waitJob(t, d, id)
			if job.State != provision.StateFailed {
				t.Fatalf("state=%s hint=%q", job.State, job.Hint)
			}
			for _, w := range tc.want {
				if !strings.Contains(job.Hint, w) {
					t.Errorf("подсказка не называет %q: %q", w, job.Hint)
				}
			}
			assertOwnerVocabulary(t, ownerReads(job, notes.wait(t, 1)))
		})
	}
}

type countingCabinet struct{ calls int }

func (c *countingCabinet) IssueConfig(_ context.Context, _ int64, _, _ string) (Issued, error) {
	c.calls++
	return Issued{Conf: []byte("[Interface]\n"), TunnelName: "amnezia_nl"}, nil
}

// RunOnJob обязан отработать на задании, созданном чужим кодом, и не трогать
// замок: им владеет вызывающий. Иначе движок починки линии, который держит
// замок сам и добавляет свои шаги до и после, встанет на дедлоке.
func TestRunOnJob_UsesCallerJobAndLock(t *testing.T) {
	cmd := &fakeCommander{replies: map[string]wire.CommandResult{
		"tunnel_import":    {Status: "ok", Output: `✅ Туннель "amnezia_nl" создан (id=awg21)`},
		"check_via_tunnel": {Status: "ok", Output: "Exit IP: 203.0.113.19"},
		"check_direct":     {Status: "ok", Output: "Exit IP: 203.0.113.7"},
	}}
	notes := &noteLog{}
	d := deps(t, cmd, fakeCabinet{conf: []byte("[Interface]\n")}, &fakeOrigin{}, notes)
	req := startReq()

	if !d.Store.TryLock(req.Nickname) {
		t.Fatal("замок должен браться")
	}
	job := d.Store.Create("чужой_вид", req.Nickname, Steps())

	if err := d.RunOnJob(context.Background(), job.ID, req); err != nil {
		t.Fatalf("RunOnJob: %v", err)
	}

	// Замок обязан остаться взятым -- RunOnJob его не снимает.
	if d.Store.TryLock(req.Nickname) {
		t.Fatal("RunOnJob снял чужой замок")
	}
	got, ok := d.Store.Get(job.ID)
	if !ok {
		t.Fatal("задание пропало")
	}
	if got.Kind != "чужой_вид" {
		t.Fatalf("вид задания подменён на %q", got.Kind)
	}
	if got.State != provision.StateSuccess {
		t.Fatalf("state=%s hint=%s", got.State, got.Hint)
	}
}

// Прежний VPN-туннель списан: его настройка автопочинки больше ни к чему не
// относится (id может уйти новому туннелю) -- мастер зовёт Retired.
func TestReplace_RetireDropsOldTunnel(t *testing.T) {
	cmd := &fakeCommander{replies: map[string]wire.CommandResult{
		"tunnel_import":    {Status: "ok", Output: `✅ Туннель "amnezia_nl" создан (id=awg21)`},
		"check_via_tunnel": {Status: "ok", Output: "Exit IP: 203.0.113.19"},
		"check_direct":     {Status: "ok", Output: "Exit IP: 203.0.113.7"},
	}}
	d := deps(t, cmd, fakeCabinet{conf: []byte("[Interface]\n")}, &fakeOrigin{}, &noteLog{})
	var mu sync.Mutex
	var retired []string
	d.Retired = func(routerID int64, tunnelID string) {
		mu.Lock()
		defer mu.Unlock()
		retired = append(retired, fmt.Sprint(routerID, "/", tunnelID))
	}
	id, err := d.Start(startReq())
	if err != nil {
		t.Fatal(err)
	}
	if job := waitJob(t, d, id); job.State != provision.StateSuccess {
		t.Fatalf("state=%s", job.State)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(retired) != 1 || retired[0] != "1/awg11" {
		t.Fatalf("списание прежнего VPN-туннеля: %v", retired)
	}
}

// Ревью Task 7 (AG-02): выключение прежнего VPN-туннеля роутер принял, но
// остановку за срок не увидел (partial). Это не «остался включённым»:
// команда ушла, туннель, скорее всего, ещё останавливается.
func TestReplace_RetirePartialSaysNotConfirmed(t *testing.T) {
	cmd := &fakeCommander{replies: map[string]wire.CommandResult{
		"tunnel_import":    {Status: "ok", Output: `✅ Туннель "amnezia_nl" создан (id=awg21)`},
		"check_via_tunnel": {Status: "ok", Output: "Exit IP: 203.0.113.19"},
		"check_direct":     {Status: "ok", Output: "Exit IP: 203.0.113.7"},
		"tunnel_power":     {Status: "partial", Output: "туннель «nl» не остановился за 15 с: сейчас останавливается"},
	}}
	d := deps(t, cmd, fakeCabinet{conf: []byte("[Interface]\n")}, &fakeOrigin{}, &noteLog{})
	id, err := d.Start(startReq())
	if err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, d, id)
	var detail string
	for _, s := range job.Steps {
		if s.Name == StepRetire {
			if s.Status != provision.StepFailed {
				t.Fatalf("retire step = %s (%s)", s.Status, s.Detail)
			}
			detail = s.Detail
		}
	}
	if strings.Contains(detail, "остался включённым") || !strings.Contains(detail, "выключение прежнего VPN-туннеля не подтвердилось") {
		t.Fatalf("retire detail = %q", detail)
	}
	assertOwnerVocabulary(t, []string{detail})
}

// Ревью Task 7, раунд 2: итог в личку говорит о прежнем VPN-туннеле то, что
// было на деле: не подтвердилось -- так и сказано, не вышло -- остался
// включённым; «выключен» -- только когда выключение подтвердилось.
func TestReplace_FinishNoteFollowsRetireOutcome(t *testing.T) {
	cases := []struct {
		name  string
		reply wire.CommandResult
		want  string
	}{
		{"partial", wire.CommandResult{Status: "partial", Output: "туннель «nl» не остановился за 15 с: сейчас останавливается"}, "не подтвердилось"},
		{"err", wire.CommandResult{Status: "err", Output: "Роутер не смог остановить туннель «nl» — повторите или проверьте экран туннелей"}, "остался включённым"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := &fakeCommander{replies: map[string]wire.CommandResult{
				"tunnel_import":    {Status: "ok", Output: `✅ Туннель "amnezia_nl" создан (id=awg21)`},
				"check_via_tunnel": {Status: "ok", Output: "Exit IP: 203.0.113.19"},
				"check_direct":     {Status: "ok", Output: "Exit IP: 203.0.113.7"},
				"tunnel_power":     tc.reply,
			}}
			notes := &noteLog{}
			d := deps(t, cmd, fakeCabinet{conf: []byte("[Interface]\n")}, &fakeOrigin{}, notes)
			id, err := d.Start(startReq())
			if err != nil {
				t.Fatal(err)
			}
			job := waitJob(t, d, id)
			got := notes.wait(t, 1)
			if len(got) != 1 {
				t.Fatalf("notes: %+v", got)
			}
			if strings.Contains(got[0], "прежний VPN-туннель выключен") || !strings.Contains(got[0], tc.want) {
				t.Fatalf("итог в личку: %q", got[0])
			}
			assertOwnerVocabulary(t, ownerReads(job, got))
		})
	}
}

// Ревью Task 7, раунд 2: откат выключил новый VPN-туннель, но остановку не
// увидел (partial) -- это «не подтвердилось», а не «не удалось».
func TestReplace_RollbackPartialPowerOffNotConfirmed(t *testing.T) {
	cmd := &fakeCommander{
		replies: map[string]wire.CommandResult{
			"tunnel_import": {Status: "ok", Output: "создан (id=awg21)"},
			"tunnel_power":  {Status: "partial", Output: "туннель awg21 не остановился за 15 с: сейчас останавливается"},
		},
		handshakeAfter: 99,
	}
	notes := &noteLog{}
	d := deps(t, cmd, fakeCabinet{conf: []byte("[Interface]\n")}, &fakeOrigin{}, notes)
	id, _ := d.Start(startReq())
	job := waitJob(t, d, id)
	if job.State != provision.StateFailed {
		t.Fatalf("state=%s", job.State)
	}
	if strings.Contains(job.Hint, "выключить новый VPN-туннель не удалось") || !strings.Contains(job.Hint, "выключение нового VPN-туннеля не подтвердилось") {
		t.Fatalf("подсказка: %q", job.Hint)
	}
	assertOwnerVocabulary(t, ownerReads(job, notes.wait(t, 1)))
}

// Агент v0.61.1+ отвечает на tunnel_import partial, когда туннель заведён, но
// в политику HydraRoute сам не встал. У мастера политика -- свой шаг дальше,
// так что partial здесь -- «туннель есть», а не отказ роутера с откатом.
func TestReplace_ImportPartialStillImported(t *testing.T) {
	cmd := &fakeCommander{replies: map[string]wire.CommandResult{
		"tunnel_import":    {Status: "partial", Output: "⚠️ VPN-туннель «amnezia_nl» создан, но за 40 секунд не поднялся, поэтому в политику HydraRoute он не добавлен.\n✅ Туннель \"amnezia_nl\" создан (id=awg21)"},
		"check_via_tunnel": {Status: "ok", Output: "Exit IP: 203.0.113.19"},
		"check_direct":     {Status: "ok", Output: "Exit IP: 203.0.113.7"},
	}}
	origin := &fakeOrigin{}
	d := deps(t, cmd, fakeCabinet{conf: []byte("[Interface]\n")}, origin, &noteLog{})
	id, err := d.Start(startReq())
	if err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, d, id)
	if job.State != provision.StateSuccess {
		t.Fatalf("state=%s hint=%s steps=%+v", job.State, job.Hint, job.Steps)
	}
	if len(origin.rows) != 1 || !strings.HasPrefix(origin.rows[0], "awg21/") {
		t.Fatalf("новый туннель awg21 не опознан из ответа partial: %+v", origin.rows)
	}
}

func TestReplace_RebindRulesWithoutPolicyAndSkipOrigin(t *testing.T) {
	cmd := &fakeCommander{replies: map[string]wire.CommandResult{
		"tunnel_import": {Status: "ok", Output: `✅ Туннель "my_tun" создан (id=awg21)`},
		"exit_ip_probe": {Status: "ok", Output: `{"vpn_ip":"203.0.113.19","direct_ip":"203.0.113.7","changed":true}`},
	}}
	origin := &fakeOrigin{}
	notes := &noteLog{}
	d := deps(t, cmd, fakeCabinet{}, origin, notes)
	req := startReq()
	req.Provider = "conf"
	req.PolicyName = ""
	req.AgentVersion = ""
	req.RebindRules = true
	req.SkipOrigin = true
	req.IssueFunc = func(context.Context) (Issued, error) {
		return Issued{TunnelName: "my_tun", Conf: []byte("[Interface]\n"), Backend: "nativewg"}, nil
	}
	id, err := d.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, d, id)
	if job.State != provision.StateSuccess {
		t.Fatalf("state=%s hint=%s steps=%+v", job.State, job.Hint, job.Steps)
	}
	rebindArgs := cmd.argsOf("route_rebind")
	if rebindArgs == nil || rebindArgs["src_tunnel_id"] != "awg11" || rebindArgs["dst_tunnel_id"] != "awg21" {
		t.Fatalf("route_rebind args = %+v", rebindArgs)
	}
	if cmd.argsOf("route_policy_promote") != nil {
		t.Fatal("route_policy_promote must not run when PolicyName is empty")
	}
	if got := cmd.argsOf("exit_ip_probe"); got["tunnel_id"] != "awg21" {
		t.Fatalf("exit_ip_probe args = %+v", got)
	}
	if len(origin.rows) != 0 {
		t.Fatalf("SkipOrigin must skip origin write, got %+v", origin.rows)
	}
	assertOwnerVocabulary(t, ownerReads(job, notes.wait(t, 1)))
}

func TestReplace_RollbackRebindsRulesBackOnVerifyFailure(t *testing.T) {
	cmd := &fakeCommander{replies: map[string]wire.CommandResult{
		"tunnel_import":    {Status: "ok", Output: `✅ Туннель "my_tun" создан (id=awg21)`},
		"check_via_tunnel": {Status: "ok", Output: "Exit IP: 203.0.113.19"},
		"check_direct":     {Status: "ok", Output: "Exit IP: 203.0.113.7"},
		"exit_ip_probe":    {Status: "ok", Output: `{"vpn_ip":"203.0.113.7","direct_ip":"203.0.113.7","changed":false}`},
	}}
	d := deps(t, cmd, fakeCabinet{}, &fakeOrigin{}, &noteLog{})
	req := startReq()
	req.Provider = "conf"
	req.PolicyName = ""
	req.AgentVersion = "v0.47.0"
	req.RebindRules = true
	req.SkipOrigin = true
	req.IssueFunc = func(context.Context) (Issued, error) {
		return Issued{TunnelName: "my_tun", Conf: []byte("[Interface]\n"), Backend: "nativewg"}, nil
	}
	id, err := d.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, d, id)
	if job.State != provision.StateFailed {
		t.Fatalf("state=%s, want failed", job.State)
	}
	if got := cmd.argsOf("exit_ip_probe"); got["tunnel_id"] != "awg21" {
		t.Fatalf("exit_ip_probe args = %+v", got)
	}
	if got := cmd.argsOf("tunnel_power"); got["tunnel_id"] != "awg21" || got["on"] != false {
		t.Fatalf("rollback tunnel_power args = %+v", got)
	}
	var rebinds []map[string]any
	cmd.mu.Lock()
	for _, c := range cmd.sent {
		if c.Action == "route_rebind" {
			rebinds = append(rebinds, c.Args)
		}
	}
	cmd.mu.Unlock()
	if len(rebinds) != 2 || rebinds[1]["src_tunnel_id"] != "awg21" || rebinds[1]["dst_tunnel_id"] != "awg11" {
		t.Fatalf("rollback route_rebind missing or wrong: %+v", rebinds)
	}
}

func TestReplace_WithPolicyProbesTheImportedTunnel(t *testing.T) {
	cmd := &fakeCommander{replies: map[string]wire.CommandResult{
		"tunnel_import": {Status: "ok", Output: `✅ Туннель "amnezia_nl" создан (id=awg21)`},
		"exit_ip_probe": {Status: "ok", Output: `{"vpn_ip":"203.0.113.19","direct_ip":"203.0.113.7","changed":true}`},
	}}
	d := deps(t, cmd, fakeCabinet{conf: []byte("[Interface]\n")}, &fakeOrigin{}, &noteLog{})
	req := startReq()
	req.AgentVersion = "v0.47.0"
	id, err := d.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	if job := waitJob(t, d, id); job.State != provision.StateSuccess {
		t.Fatalf("state=%s hint=%s", job.State, job.Hint)
	}
	if got := cmd.argsOf("exit_ip_probe"); got["tunnel_id"] != "awg21" {
		t.Fatalf("exit_ip_probe args = %+v", got)
	}
	if cmd.argsOf("check_via_tunnel") != nil {
		t.Fatal("the global exit probe ran")
	}
}

func TestReplace_RebindOnOldAgentDoesNotIssue(t *testing.T) {
	cmd := &fakeCommander{}
	d := deps(t, cmd, fakeCabinet{}, &fakeOrigin{}, &noteLog{})
	req := startReq()
	req.PolicyName = ""
	req.RebindRules = true
	req.IssueFunc = func(context.Context) (Issued, error) {
		t.Error("issued a config without a per-tunnel probe on the agent")
		return Issued{}, errors.New("unexpected config issuance")
	}
	if id, err := d.Start(req); !errors.Is(err, ErrAgentTooOld) || id != "" {
		if id != "" {
			waitJob(t, d, id)
		}
		t.Fatalf("Start = %q, %v, want ErrAgentTooOld", id, err)
	}
	job := d.Store.Create(KindReplaceConfig, req.Nickname, Steps())
	if err := d.RunOnJob(context.Background(), job.ID, req); !errors.Is(err, ErrAgentTooOld) {
		t.Fatalf("RunOnJob = %v, want ErrAgentTooOld", err)
	}
	if got := cmd.actions(); len(got) != 0 {
		t.Fatalf("unexpected commands: %v", got)
	}
}

func TestReplace_RebindPreflightKeepsOldTunnelAndRestoresPolicy(t *testing.T) {
	for _, tc := range []struct {
		marker string
		hint   string
	}{
		{wire.RouteRebindReadOnlyMarker, "HRWeb"},
		{wire.RouteRebindInventoryUnavailableMarker, "список правил"},
	} {
		t.Run(tc.marker, func(t *testing.T) {
			assertRebindPreflightRollback(t, tc.marker, tc.hint)
		})
	}
}

func assertRebindPreflightRollback(t *testing.T, marker, hint string) {
	t.Helper()
	cmd := &fakeCommander{replies: map[string]wire.CommandResult{
		"tunnel_import":    {Status: "ok", Output: "created (id=awg21)"},
		"route_rebind":     {Status: "err", Output: marker + ": preflight denied"},
		"check_via_tunnel": {Status: "ok", Output: "Exit IP: 203.0.113.19"},
		"check_direct":     {Status: "ok", Output: "Exit IP: 203.0.113.7"},
	}}
	d := deps(t, cmd, fakeCabinet{conf: []byte("[Interface]\n")}, &fakeOrigin{}, &noteLog{})
	req := startReq()
	req.RebindRules = true
	id, err := d.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, d, id)
	if job.State != provision.StateFailed || !strings.Contains(job.Hint, hint) {
		t.Fatalf("state=%s hint=%s, want failure mentioning %q", job.State, job.Hint, hint)
	}

	var promoted, powered []any
	cmd.mu.Lock()
	for _, c := range cmd.sent {
		switch c.Action {
		case "route_policy_promote":
			promoted = append(promoted, c.Args["tunnel_id"])
		case "tunnel_power":
			powered = append(powered, c.Args["tunnel_id"])
		}
	}
	cmd.mu.Unlock()
	if len(promoted) != 2 || promoted[0] != "awg21" || promoted[1] != req.OldTunnelID {
		t.Fatalf("expected a policy promotion and rollback, got %v", promoted)
	}
	if len(powered) != 1 || powered[0] != "awg21" {
		t.Fatalf("expected only the new tunnel to be powered off, got %v", powered)
	}
}

func TestReplace_AWG3ConfigUsesKernelBackend(t *testing.T) {
	cmd := &fakeCommander{replies: map[string]wire.CommandResult{
		"tunnel_import":        {Status: "ok", Output: "created (id=awg21)"},
		"route_policy_promote": {Status: "ok", Output: "ok"},
		"tunnel_power":         {Status: "ok", Output: "ok"},
		"check_via_tunnel":     {Status: "ok", Output: "Exit IP: 203.0.113.19"},
		"check_direct":         {Status: "ok", Output: "Exit IP: 203.0.113.7"},
	}}
	cab := fakeCabinet{conf: []byte("[Interface]\nPrivateKey = k\nHeaderProtectionKey = hpkey\n")}
	d := deps(t, cmd, cab, &fakeOrigin{}, &noteLog{})
	id, err := d.Start(startReq())
	if err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, d, id)
	if job.State != provision.StateSuccess {
		t.Fatalf("state=%s hint=%s", job.State, job.Hint)
	}
	cmd.mu.Lock()
	defer cmd.mu.Unlock()
	for _, c := range cmd.sent {
		if c.Action == "tunnel_import" {
			if c.Args["backend"] != "kernel" {
				t.Fatalf("backend = %v, want kernel", c.Args["backend"])
			}
			return
		}
	}
	t.Fatal("tunnel_import command was not sent")
}

type cancelingCommander struct {
	*fakeCommander
	cancel      context.CancelFunc
	rollbackCtx []error
}

func (c *cancelingCommander) AwaitResult(ctx context.Context, uid int64, id string, timeout time.Duration) (*wire.CommandResult, bool) {
	c.mu.Lock()
	var action string
	for _, cmd := range c.sent {
		if cmd.ID == id {
			action = cmd.Action
		}
	}
	c.mu.Unlock()
	if action == "exit_ip_probe" {
		c.cancel()
		return nil, false
	}
	if action == "tunnel_power" || len(c.sent) > 4 {
		c.rollbackCtx = append(c.rollbackCtx, ctx.Err())
	}
	return c.fakeCommander.AwaitResult(ctx, uid, id, timeout)
}

func TestReplace_RollbackRunsWhenParentCtxCanceled(t *testing.T) {
	baseCmd := &fakeCommander{replies: map[string]wire.CommandResult{
		"tunnel_import":        {Status: "ok", Output: `created (id=awg21)`},
		"route_policy_promote": {Status: "ok", Output: "ok"},
		"route_rebind":         {Status: "ok", Output: "ok"},
		"tunnel_power":         {Status: "ok", Output: "ok"},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := &cancelingCommander{fakeCommander: baseCmd, cancel: cancel}
	var logs noteLog
	d := deps(t, baseCmd, fakeCabinet{conf: []byte("[Interface]\nPrivateKey = k\n")}, &fakeOrigin{}, &logs)
	d.Commands = cmd
	req := startReq()
	req.AgentVersion = "v0.47.0"
	req.RebindRules = true
	if !d.Store.TryLock(req.Nickname) {
		t.Fatal("lock failed")
	}
	defer d.Store.Unlock(req.Nickname)
	job := d.Store.Create("replace", req.Nickname, Steps())
	if err := d.RunOnJob(ctx, job.ID, req); err == nil {
		t.Fatal("expected verify failure after parent cancel")
	}
	saved, ok := d.Store.Get(job.ID)
	if !ok || saved.State != provision.StateFailed {
		t.Fatalf("job=%+v ok=%v, want failed", saved, ok)
	}
	cmd.mu.Lock()
	defer cmd.mu.Unlock()
	var actions []string
	for _, c := range cmd.sent {
		actions = append(actions, c.Action)
	}
	// Expected order: tunnel_import, route_status, route_policy_promote, route_rebind, exit_ip_probe,
	// then LIFO rollback: route_rebind, route_policy_promote, tunnel_power.
	n := len(actions)
	if n < 8 || actions[n-3] != "route_rebind" || actions[n-2] != "route_policy_promote" || actions[n-1] != "tunnel_power" {
		t.Fatalf("unexpected command/rollback sequence: %v", actions)
	}
	for i, err := range cmd.rollbackCtx {
		if err != nil {
			t.Fatalf("rollback command #%d received canceled ctx: %v", i, err)
		}
	}
}
