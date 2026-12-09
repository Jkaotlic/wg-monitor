package replace

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// Проверки мастера замены, вынесенные для лесенки автопочинки: те же
// критерии «получилось», что и у мастера, без задания и шагов на экране.

// AnalyzeConf спрашивает роутер (awg-manager 2.18.x), примет ли модуль этот
// конфиг, — до импорта. skipped=true: роутер анализ не умеет (старый агент
// или старая панель) -- это не ошибка. err != nil: роутер примет конфиг с
// ошибками. detail -- описание для шага на экране.
func (d Deps) AnalyzeConf(ctx context.Context, routerID int64, conf []byte) (detail string, skipped bool, err error) {
	detail, _, skipped, err = d.AnalyzeConfVersion(ctx, routerID, conf)
	return detail, skipped, err
}

// AnalyzeConfVersion спрашивает роутер (awg-manager 2.18.x+), примет ли модуль
// конфиг, и возвращает detected version (например, "2.0" или "3.0").
func (d Deps) AnalyzeConfVersion(ctx context.Context, routerID int64, conf []byte) (detail, version string, skipped bool, err error) {
	const skippedText = "проверку конфига этот роутер пока не умеет — пропускаю"
	res, cerr := d.command(ctx, routerID, "tunnel_analyze", map[string]any{
		"conf": base64.StdEncoding.EncodeToString(conf),
	})
	if cerr != nil {
		return skippedText, "", true, nil
	}
	var out struct {
		Supported bool           `json:"supported"`
		Version   string         `json:"version"`
		Errors    []analyzeIssue `json:"errors"`
		Warnings  []analyzeIssue `json:"warnings"`
	}
	if json.Unmarshal([]byte(res.Output), &out) != nil || !out.Supported {
		return skippedText, "", true, nil
	}
	if len(out.Errors) > 0 {
		msgs := joinIssues(out.Errors)
		return "роутер не примет этот конфиг: " + msgs, out.Version, false, errors.New("роутер не примет выпущенный конфиг: " + msgs)
	}
	if len(out.Warnings) > 0 {
		return "конфиг подходит, но есть замечания: " + joinIssues(out.Warnings), out.Version, false, nil
	}
	return "конфиг подходит модулю роутера", out.Version, false, nil
}

// analyzeIssue — ошибка или замечание анализа. Message awg-manager пишет
// по-русски и для человека, поэтому оно уходит владельцу как есть.
type analyzeIssue struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func joinIssues(issues []analyzeIssue) string {
	msgs := make([]string, 0, len(issues))
	for _, is := range issues {
		if m := strings.TrimSpace(is.Message); m != "" {
			msgs = append(msgs, m)
		} else if is.Code != "" {
			msgs = append(msgs, is.Code)
		}
	}
	return strings.Join(msgs, "; ")
}

// FreshHandshakeSec -- обмен ключами не старше этого считается свежим.
// HasHandshake у агента значит «обмен был когда-нибудь»: упавший VPN-туннель,
// работавший час назад, несёт его до сих пор. WireGuard повторяет обмен раз
// в две минуты, пока VPN-туннель живой, отсюда три минуты с запасом.
//
// Возраст 0 на проводе -- «агент возраста не прислал» (поле omitempty), а не
// «только что»: такой обмен свежим не считается (v0.55, A4.4). Настоящий
// обмен в ту же секунду, что и снимок, стоит одного лишнего опроса -- через
// паузу возраст уже не ноль.
const FreshHandshakeSec = 180

// freshHandshake -- обмен ключами был и известно, что недавно.
func freshHandshake(t wire.TunnelMeta) bool {
	return t.HasHandshake && t.HandshakeAge > 0 && t.HandshakeAge <= FreshHandshakeSec
}

// WaitHandshake ищет линию в снимке по идентификатору, а в текст для человека
// кладёт её имя. Отмена ctx (остановка бэкенда) прерывает ожидание сразу.
// Тексты без «новый»: тем же ожиданием лесенка автопочинки проверяет
// перезапущенный VPN-туннель, а он не новый.
func (d Deps) WaitHandshake(ctx context.Context, routerID int64, tunnelID, name string) error {
	last := ""
	for i := 0; i < d.handshakeTries(); i++ {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("ожидание обмена ключами прервано: %w", err)
		}
		res, err := d.command(ctx, routerID, "route_status", map[string]any{})
		if err != nil {
			return fmt.Errorf("не узнали у роутера, обменялся ли VPN-туннель ключами: %w", err)
		}
		var snap wire.RouteSnapshot
		if err := json.Unmarshal([]byte(res.Output), &snap); err != nil {
			d.logCommandFailure("route_status", "unparsable", err.Error())
			return errors.New("не узнали у роутера, обменялся ли VPN-туннель ключами: " + RouterGarbled)
		}
		// last -- что показал именно этот снимок: туннель, бывший в прошлом
		// снимке и пропавший в этом, не должен звучать «есть, но не обменялся».
		last = fmt.Sprintf("VPN-туннеля «%s» на роутере не видно", name)
		for _, t := range snap.Tunnels {
			if t.ID != tunnelID {
				continue
			}
			if freshHandshake(t) {
				return nil
			}
			last = fmt.Sprintf("VPN-туннель «%s» на роутере есть, но ключами ещё не обменялся", name)
			if t.HasHandshake {
				last = fmt.Sprintf("VPN-туннель «%s» обменивался ключами давно, свежего обмена нет", name)
			}
		}
		d.sleep(ctx, d.handshakeWait())
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("ожидание обмена ключами прервано: %w", err)
	}
	return errors.New("VPN-туннель так и не обменялся ключами: " + last)
}

// VerifyExit -- критерий успеха. Одного рукопожатия недостаточно: оно бывает
// и когда трафик не ходит, поэтому спрашиваем адрес выхода через туннель и
// напрямую и требуем, чтобы они отличались.
func (d Deps) VerifyExit(ctx context.Context, routerID int64) (string, error) {
	viaRes, err := d.command(ctx, routerID, "check_via_tunnel", map[string]any{})
	if err != nil {
		return "", fmt.Errorf("адрес выхода через VPN-туннель проверить не вышло: %w", err)
	}
	directRes, err := d.command(ctx, routerID, "check_direct", map[string]any{})
	if err != nil {
		return "", fmt.Errorf("адрес выхода напрямую проверить не вышло: %w", err)
	}
	via := exitIP(viaRes.Output)
	direct := exitIP(directRes.Output)
	if via == "" {
		return "", errors.New("через VPN-туннель адрес выхода не определился")
	}
	if direct != "" && via == direct {
		return "", fmt.Errorf("снаружи виден тот же адрес, что и напрямую (%s): трафик в обход не пошёл", via)
	}
	return fmt.Sprintf("через VPN-туннель %s, напрямую %s", via, orUnknown(direct)), nil
}

// VerifyTunnelExit -- критерий успеха для лесенки автопочинки: адрес выхода
// именно через этот VPN-туннель (exit_ip_probe по tunnel_id, агент v0.47+),
// а не через активное звено набора правил. После увода трафика на резерв
// VerifyExit проверил бы резерв, а не починенный VPN-туннель.
//
// Доказано: замер без ошибки, адрес через VPN-туннель известен и выход
// сменился (признак changed от агента; нет признака -- адрес через туннель
// отличается от прямого, если прямой известен). Ошибку замера агент пишет
// инженерным языком -- она уходит в лог, владельцу -- фраза.
func (d Deps) VerifyTunnelExit(ctx context.Context, routerID int64, tunnelID string) (string, error) {
	res, err := d.command(ctx, routerID, "exit_ip_probe", map[string]any{"tunnel_id": tunnelID})
	if err != nil {
		return "", fmt.Errorf("адрес выхода через VPN-туннель проверить не вышло: %w", err)
	}
	var p wire.ExitProbe
	if err := json.Unmarshal([]byte(res.Output), &p); err != nil {
		d.logCommandFailure("exit_ip_probe", "unparsable", err.Error())
		return "", errors.New("адрес выхода через VPN-туннель проверить не вышло: " + RouterGarbled)
	}
	if strings.TrimSpace(p.Err) != "" {
		d.logCommandFailure("exit_ip_probe", "probe error", p.Err)
		return "", errors.New("через VPN-туннель адрес выхода не определился")
	}
	via := strings.TrimSpace(p.VPNIP)
	direct := strings.TrimSpace(p.DirectIP)
	if via == "" {
		return "", errors.New("через VPN-туннель адрес выхода не определился")
	}
	same := p.Changed != nil && !*p.Changed
	if p.Changed == nil && direct != "" && via == direct {
		same = true
	}
	if same {
		return "", fmt.Errorf("снаружи виден тот же адрес, что и напрямую (%s): трафик в обход не пошёл", via)
	}
	return fmt.Sprintf("через VPN-туннель %s, напрямую %s", via, orUnknown(direct)), nil
}
