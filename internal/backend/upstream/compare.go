package upstream

import (
	"context"
	"strconv"
	"strings"

	"golang.org/x/mod/semver"

	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// UpdateInfo is the canonical "X needs an update" record used by both the
// smart-reply Updates section and the Maintenance panel rendering. Both UI
// surfaces project this into their own struct (LOGIC-09).
type UpdateInfo struct {
	// Component -- устойчивый ключ ("awgmgr" | "hrneo" | "firmware"), тот же,
	// которым говорят Unknown и состояние новости в базе. Name -- подпись для
	// человека, и опираться на неё в коде нельзя: переименование подписи молча
	// разъехалось бы с ключом новости, и «отложить» перестало бы попадать в ту
	// строку, которую человек видел.
	Component string
	Name      string
	Installed string
	Available string
	Hint      string
}

// Причины, по которым про компонент нельзя сказать ничего. Список закрытый:
// неизвестной причины наружу быть не может, иначе экран снова начнёт молчать
// вместо ответа.
//
//   - ReasonNotConfigured -- источник обновлений выключен конфигом (пустой
//     репозиторий в cmd/backend/main.go:172-181 молча не заводит источник);
//   - ReasonUnavailable   -- источник настроен, но не ответил (403, сеть);
//   - ReasonNoSnapshot    -- роутер ещё не рассказал, что у него стоит;
//   - ReasonAgentTooOld   -- агент старый и про модуль ядра не сообщает.
const (
	ReasonNotConfigured = "upstream_not_configured"
	ReasonUnavailable   = "upstream_unavailable"
	ReasonNoSnapshot    = "no_snapshot"
	ReasonAgentTooOld   = "agent_too_old"
)

// Unknown -- «про этот компонент мы не знаем, и вот почему».
//
// Component: "awgmgr" | "hrneo" | "firmware" | "kmod".
type Unknown struct {
	Component string
	Reason    string
}

// ComputeUpdates возвращает и «что вышло», и «почему неизвестно».
//
// Два возвращаемых значения, а не одно, потому что «обновлений нет» и «мы не
// знаем» -- разные ответы, и молчать вторым нельзя. Пустой репозиторий, 403 от
// GitHub и настоящая свежесть выглядели на экране одинаково: блока не было ни
// в одном из трёх случаев. Теперь у каждой неизвестности есть имя, а у имени --
// своя строка на экране.
//
// nil-safe для cache: cache == nil означает, что источников нет вовсе, то есть
// ReasonNotConfigured, а не «всё актуально».
func ComputeUpdates(ctx context.Context, cache *Cache, va wire.VersionAudit) ([]UpdateInfo, []Unknown) {
	var out []UpdateInfo
	var unknown []Unknown

	// Прошивку приносит сам роутер (ndmc components list), и GitHub к ней
	// отношения не имеет: выключенный источник апстрима про неё молчать не
	// должен.
	switch {
	case va.FirmwareCurrent == "":
		unknown = append(unknown, Unknown{Component: "firmware", Reason: ReasonNoSnapshot})
	case va.FirmwareAvail != "" && FirmwareNewerThan(va.FirmwareCurrent, va.FirmwareAvail):
		out = append(out, UpdateInfo{
			Component: "firmware",
			Name:      "KeeneticOS",
			Installed: va.FirmwareCurrent,
			Available: va.FirmwareAvail,
		})
	}

	// Модуль ядра ни с чем по парку не сравнивается: «нужна перезагрузка» --
	// это расхождение установленного и загруженного модуля (RebootHint). Здесь
	// остаётся единственный честный ответ -- агент про модуль вовсе не сообщает.
	if va.KmodVersion == "" {
		unknown = append(unknown, Unknown{Component: "kmod", Reason: ReasonAgentTooOld})
	}

	if avail, reason := latestFor(ctx, cache, "awgmgr", va.AwgmgrVersion); reason != "" {
		unknown = append(unknown, Unknown{Component: "awgmgr", Reason: reason})
	} else if SoftwareNewerThan(va.AwgmgrVersion, avail) {
		out = append(out, UpdateInfo{
			Component: "awgmgr",
			Name:      "awg-manager",
			Installed: va.AwgmgrVersion,
			Available: avail,
			Hint:      AwgManagerUpdateHint(va.AwgmgrVersion, avail),
		})
	}

	if avail, reason := latestFor(ctx, cache, "hrneo", va.HrneoVersion); reason != "" {
		unknown = append(unknown, Unknown{Component: "hrneo", Reason: reason})
	} else if SoftwareNewerThan(va.HrneoVersion, avail) {
		out = append(out, UpdateInfo{
			Component: "hrneo",
			Name:      "HydraRoute-Neo",
			Installed: va.HrneoVersion,
			Available: avail,
		})
	}

	return out, unknown
}

// latestFor отвечает либо доступной версией, либо причиной, по которой её
// узнать не удалось. Пустая причина означает, что ответ получен.
//
// Порядок проверок не случаен: сначала «роутер молчит» (нечего сравнивать),
// потом «источник выключен» (нечем сравнивать), и только потом поход в кэш.
// Иначе выключенный источник и молчащий роутер слились бы в одну причину.
func latestFor(ctx context.Context, cache *Cache, source, installed string) (string, string) {
	if installed == "" {
		return "", ReasonNoSnapshot
	}
	if cache == nil || !cache.Configured(source) {
		return "", ReasonNotConfigured
	}
	v, err := cache.Latest(ctx, source)
	if err != nil || v == "" {
		return "", ReasonUnavailable
	}
	return v, ""
}

// AwgManagerUpdateHint -- что обновление панели значит для владельца роутера.
//
// Текст по-русски и о последствии: подсказку читает человек, а не оператор
// бэкенда. Прежняя английская формулировка про NativeWG и 2.10.6 нарушала
// правило продукта и вдобавок опиралась на номер релиза -- связь релиза панели
// со сменой модуля ядра разведка 12.09.2026 подтвердить не смогла (шаг B9:
// сравнения по парку нет, поле выставлено наружу только этим циклом).
//
// Движок (kernel/native) в условии больше не участвует: живой роутер с
// activeBackend=kernel тоже несёт модуль ядра (замер 12.09.2026: kmod
// 3.1.20260906 на KN-1811), и молчать про него значило бы умолчать о настоящем
// последствии. Формулировка «может сменить» честна для обоих движков: здесь мы
// предупреждаем о риске, а о свершившейся смене говорит RebootHint.
func AwgManagerUpdateHint(installed, available string) string {
	if !SoftwareNewerThan(installed, available) {
		return ""
	}
	return "Обновление может сменить модуль ядра, и VPN-туннели поднимутся только после перезагрузки роутера."
}

// RebootHint отвечает по-русски и о последствии. Строится на расхождении
// установленной и загруженной версии модуля ядра (wire.RebootNeeded): модуль
// сменили, ядро держит старый. После перезагрузки версии совпадают, и
// предупреждение гаснет само -- история снимков для этого не нужна.
func RebootHint(installedKmod, loadedKmod string) string {
	if !wire.RebootNeeded(installedKmod, loadedKmod) {
		return ""
	}
	return "Сменился модуль ядра AmneziaWG — VPN-туннели поднимутся после перезагрузки роутера."
}

// SoftwareNewerThan returns true if `candidate` is strictly newer than
// `installed` in semver order, including optional opkg `-<rev>` package
// revisions and `+r<N>` / `+auto<N>` build-metadata revisions (e.g.
// `3.24.1-2` > `3.24.1-1`, `2.22.0+r2` > `2.22.0+r1` > `2.22.0`,
// `3.24.2-1+auto2` > `3.24.2-1+auto1` > `3.24.2-1`).
// Returns false if either input is empty or not parseable as semver —
// false-positive update warnings are worse than missed ones.
//
// Leading "v" or "V" is stripped before comparison; the canonical "v" prefix
// required by golang.org/x/mod/semver is added back internally.
func SoftwareNewerThan(installed, candidate string) bool {
	if installed == "" || candidate == "" {
		return false
	}
	iBase, iRev, iMeta, iOK := parseOpkgSemver(installed)
	cBase, cRev, cMeta, cOK := parseOpkgSemver(candidate)
	if !iOK || !cOK {
		return false
	}
	if cmp := semver.Compare(cBase, iBase); cmp != 0 {
		return cmp > 0
	}
	if cRev != iRev {
		return cRev > iRev
	}
	return cMeta > iMeta
}

func parseOpkgSemver(raw string) (base string, rev int, metaRev int, ok bool) {
	s := normalize(raw)
	core := s
	if plus := strings.IndexByte(core, '+'); plus >= 0 {
		metaRev = parseBuildMetaRevision(core[plus+1:])
		core = core[:plus]
	}
	if idx := strings.LastIndexByte(core, '-'); idx > 0 {
		suffix := core[idx+1:]
		isDigits := suffix != ""
		for i := 0; i < len(suffix); i++ {
			if suffix[i] < '0' || suffix[i] > '9' {
				isDigits = false
				break
			}
		}
		prefix := core[:idx]
		if isDigits && semver.IsValid(prefix) && semver.Prerelease(prefix) == "" {
			if r, err := strconv.Atoi(suffix); err == nil {
				return prefix, r, metaRev, true
			}
		}
	}
	if !semver.IsValid(s) {
		return "", 0, 0, false
	}
	return s, 0, metaRev, true
}

// parseBuildMetaRevision extracts a trailing numeric revision from common
// opkg/awg-manager build metadata tags such as "r2" or "auto3". Returns 0 when
// the metadata does not carry a numeric revision.
func parseBuildMetaRevision(meta string) int {
	m := strings.ToLower(strings.TrimSpace(meta))
	for _, prefix := range []string{"auto", "r"} {
		if strings.HasPrefix(m, prefix) {
			num := m[len(prefix):]
			if num == "" {
				return 0
			}
			for i := 0; i < len(num); i++ {
				if num[i] < '0' || num[i] > '9' {
					return 0
				}
			}
			if v, err := strconv.Atoi(num); err == nil {
				return v
			}
		}
	}
	return 0
}

func normalize(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "v")
	s = strings.TrimPrefix(s, "V")
	return "v" + s
}

// FirmwareNewerThan compares Keenetic firmware versions. KeeneticOS uses a
// dotted format that is not strict semver: it can include uppercase letter
// segments (e.g. "5.00.C.11.0-0") and arbitrary length. Strategy:
//
//  1. Split both on '.'.
//  2. Compare segments pairwise: numeric vs numeric → integer compare;
//     anything else → byte-wise compare.
//  3. If all shared segments equal, longer wins.
//
// Returns false on empty input.
func FirmwareNewerThan(installed, candidate string) bool {
	if installed == "" || candidate == "" {
		return false
	}
	a := strings.Split(installed, ".")
	b := strings.Split(candidate, ".")
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if cmp := compareSeg(a[i], b[i]); cmp != 0 {
			return cmp < 0 // a < b means installed < candidate → candidate newer
		}
	}
	return len(b) > len(a)
}

func compareSeg(a, b string) int {
	// «3-9» против «3-10»: хвост сборки через «-» сравниваем по частям
	// числами, иначе строка «3-9» окажется больше «3-10».
	if strings.Contains(a, "-") || strings.Contains(b, "-") {
		ap := strings.Split(a, "-")
		bp := strings.Split(b, "-")
		n := len(ap)
		if len(bp) < n {
			n = len(bp)
		}
		for i := 0; i < n; i++ {
			if c := compareSegPart(ap[i], bp[i]); c != 0 {
				return c
			}
		}
		switch {
		case len(ap) < len(bp):
			return -1
		case len(ap) > len(bp):
			return 1
		}
		return 0
	}
	return compareSegPart(a, b)
}

func compareSegPart(a, b string) int {
	ai, aerr := parsePosInt(a)
	bi, berr := parsePosInt(b)
	if aerr == nil && berr == nil {
		switch {
		case ai < bi:
			return -1
		case ai > bi:
			return 1
		default:
			return 0
		}
	}
	return strings.Compare(a, b)
}

// parsePosInt is a stripped-down strconv.Atoi that returns an error for
// anything but a non-empty all-digit string. Avoids strconv's wider error
// space and lets compareSeg fall through to lex compare when either side
// has letters or punctuation.
func parsePosInt(s string) (int, error) {
	if s == "" {
		return 0, errNotPosInt
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, errNotPosInt
		}
	}
	return strconv.Atoi(s)
}

var errNotPosInt = newErr("not a positive integer")

type sentinelErr string

func (e sentinelErr) Error() string { return string(e) }
func newErr(s string) error         { return sentinelErr(s) }

// News -- одна новость роутера, как её ведёт таблица router_update_reminders:
// ключ (Component, Version). У выпуска пакета есть Update; у повода
// перезагрузиться (Component "kmod_reboot", Version -- установленная версия
// модуля) -- RebootHint.
type News struct {
	Component  string
	Version    string
	Update     *UpdateInfo
	RebootHint string
}

// CollectNews -- все новости роутера по снимку версий: выпуски из
// ComputeUpdates в их порядке и затем повод перезагрузиться. Один сборщик на
// экран «Обновления» и на мягкое напоминание: второй рядом разъехался бы с
// первым, и бот звал бы обновлять то, чего экран не показывает.
func CollectNews(ctx context.Context, cache *Cache, va wire.VersionAudit) ([]News, []Unknown) {
	updates, unknown := ComputeUpdates(ctx, cache, va)
	news := make([]News, 0, len(updates)+1)
	for i := range updates {
		u := updates[i]
		news = append(news, News{Component: u.Component, Version: u.Available, Update: &u})
	}
	if hint := RebootHint(va.KmodVersion, va.KmodLoadedVersion); hint != "" {
		news = append(news, News{Component: "kmod_reboot", Version: va.KmodVersion, RebootHint: hint})
	}
	return news, unknown
}
