import { tunnelEventFresh } from './tunnelFreshness.js'
import { isRunningState } from './trafficPath.js'
// The single place system vocabulary becomes human vocabulary.
//
// Wording is ported from the bot rather than invented: the operator reads those
// exact phrases every day, and two dialects for one fleet would be worse than
// either. Sources: internal/backend/alerts/smart_reply.go,
// internal/backend/alerts/format.go:700-710, internal/backend/tg/tunnels_panel.go:50-90.
//
// Pure module: no imports from screens, no DOM, no side effects. Every export
// below is a plain function or constant so later screens can pull in exactly
// the label they need.

// Одна таблица подписей проверок -- общий файл с ботом (alerts/check_names.json,
// тест «ровно одна запись на ключ проверки агента» -- check_names_test.go).
// Имена существительными; своих словарей у экранов нет (B4, v0.56).
import CHECK_LABELS from '../../internal/backend/alerts/check_names.json'

// Check names are identifiers, not prose. Anything we don't have a human name
// for is shown as-is rather than mangled -- an honest unknown beats a wrong guess.
// VPN-туннель из имени проверки: id и человеческое имя из списка роутера
// (tunnels[] ответа /checks -- тот же источник, из которого шапка «Сейчас»
// берёт имя). Имя, совпадающее с id, именем не считается.
export function tunnelOf(checkName, tunnels = []) {
  if (!checkName?.startsWith('tunnel_')) return null
  const id = checkName.slice('tunnel_'.length)
  const t = (tunnels ?? []).find((x) => x?.tunnel_id === id)
  const name = t?.name && t.name !== id ? t.name : ''
  return { id, name }
}

export function checkLabel(name, tunnels = []) {
  if (CHECK_LABELS[name]) return CHECK_LABELS[name]
  const t = tunnelOf(name, tunnels)
  if (t) return t.name ? `VPN-туннель «${t.name}»` : `VPN-туннель ${t.id}`
  return name
}

// What a HARD incident means and what to do about it -- the incident card's
// second line, next to the plain check name from checkLabel above. Ported
// where the bot's own copy translates directly (categoryHeadline and the
// writeXWhatBroke bodies in alerts/format.go, the per-category hints in
// alerts/smart_reply.go's smartReplyActionHints); where the bot writes for an
// operator who already knows what DNS/HydraRoute/awg-manager are and this
// screen's reader may not, the "why" line explains the mechanism in plain
// words instead. See this task's report for the line-by-line comparison and
// every place the wording below departs from the bot's.
const INCIDENT_COPY = {
  external_reach: {
    what: 'Сервисы не открываются через обход',
    why: 'Через активный VPN-туннель не открываются проверочные сайты: дело либо в самом VPN-туннеле, либо в маршрутизации. Обычные сайты напрямую могут работать.',
  },
  dns: {
    what: 'Не определяются адреса сайтов',
    why: 'Роутер не может превратить имя сайта в адрес. Сайты не откроются, даже если интернет есть.',
  },
  hydraroute: {
    what: 'Не работает обход блокировок',
    why: 'Служба обхода не работает — заблокированные сайты будут открываться напрямую, как будто обхода нет.',
  },
  awg_manager: {
    what: 'Нет связи с панелью роутера',
    why: 'Агент не достучался до панели роутера. Данные о VPN-туннелях могут устареть.',
  },
  tunnels: {
    what: 'Не все VPN-туннели на связи',
    why: 'Часть VPN-туннелей не отвечает. Через них трафик не пойдёт — правила, которые на них завязаны, уйдут напрямую или не сработают.',
  },
  agent_heartbeat: {
    what: 'Роутер не выходит на связь',
    why: 'Агент перестал присылать отчёты. Всё, что показано о роутере, — данные на момент последнего отчёта, а не сейчас.',
  },
  // Бот различает три исхода по details.reason (alerts/format.go): роутер
  // ушёл на запасные, запасные недоступны, запасные не снялись рядом со
  // своим. Карточка знает только имя проверки, поэтому «что» не утверждает,
  // что свой сервер молчит, а «почему» честно называет все три -- третий
  // словами бота. Про третий не сказано «свой отвечает»: в окне удержания
  // запасные остаются как раз тогда, когда свой молчит.
  // Слова бота (alerts/format.go, dnsRuHeadline/dnsRuWhatBroke).
  dns_ru: {
    what: 'Русские сайты могут не открываться',
    why: 'Русские сайты (банки, госуслуги) могут не открываться: не отвечает сервер имён для русских сайтов. Остальные сайты открываются — серверы имён для них отвечают.',
  },
  resolver_guard: {
    what: 'Неполадка с DNS-серверами роутера',
    why: 'Чаще всего свой DNS-сервер не отвечает и роутер временно перешёл на запасные DNS-серверы — сайты открываются, а когда свой снова ответит, роутер вернётся на него сам. Если и запасные недоступны, сайты по имени могут не открываться. Бывает и так, что роутер снова на своём DNS-сервере, а запасные DNS-серверы не снялись — сайты открываются, но часть запросов идёт мимо фильтров; роутер убирает их сам.',
  },
  entware_space: {
    what: 'Мало места на накопителе Entware',
    why: 'На разделе /opt заканчивается свободное место — обновления пакетов и журналы могут не поместиться, пока не очистите кэш и временные файлы.',
  },
  bypass_leak: {
    what: 'Обнаружена утечка трафика мимо VPN',
    why: 'Часть трафика, который должен идти через обход, ушла напрямую через провайдера. Проверьте маршрутизацию, DNS и активный VPN-туннель.',
  },
  awgm_unstick: {
    what: 'Повторные зависания панели или туннелей',
    why: 'Агенту приходилось автоматически перезапускать компоненты awg-manager или туннели. Если тревога повторяется, проверьте журнал и стабильность канала.',
  },
}

// checkName is either one of the four plain checks above or a `tunnel_<id>`
// incident; both are handled here so IncidentCard never has to branch on the
// name shape itself. Reuses checkLabel for the tunnel-id fallback (same
// "VPN-туннель <id>" text the id gets everywhere else) and for the
// never-seen-this-check fallback -- an incident this function has no specific
// copy for gets checkLabel's honest name and an empty "why" rather than a
// guessed explanation, the same rule checkLabel itself follows for a name it
// doesn't recognize.
// tunnels -- список VPN-туннелей роутера: тревога называет туннель тем же
// именем, что шапка (v0.50, спека п. 1.3); id уходит в code -- мелкой
// подписью рядом, только когда имя есть.
export function incidentCopy(checkName, tunnels = []) {
  if (INCIDENT_COPY[checkName]) return { ...INCIDENT_COPY[checkName], code: '' }
  const t = tunnelOf(checkName, tunnels)
  if (t) {
    return {
      what: `${checkLabel(checkName, tunnels)} не отвечает`,
      why: 'Трафик через этот VPN-туннель не проходит: сервер не обменивается ключами или не отвечает на проверку.',
      code: t.name ? t.id : '',
    }
  }
  return { what: checkLabel(checkName), why: '', code: '' }
}

// Та же фраза, но БЕЗ машинного идентификатора VPN-туннеля.
//
// «VPN-туннель awg12 не отвечает» уместно внутри роутера, где рядом лежит снимок
// маршрутов и имена VPN-туннелей. В списке роутеров и в ленте «Что было» ничего
// этого нет, и awg12 человеку не говорит ничего -- значит и печатать его там
// незачем.
export function incidentWhatPlain(checkName) {
  if (checkName?.startsWith('tunnel_')) return 'Один из VPN-туннелей не отвечает'
  return incidentCopy(checkName).what
}

// guardVerdict -- один словарь исходов сторожа своего DNS-сервера, общий для
// diag.js (guardRow, строка «Свой DNS-сервер» на экране диагностики) и
// checkState ниже (строка resolver_guard в «Прочих проверках»). Раньше idle/
// ready читались в двух местах двумя копиями одного правила -- разошлись бы
// на первой же правке одной из них.
export function guardVerdict(check) {
  const d = check.details ?? {}
  if (check.status === 'ok') {
    if (d.idle) return 'idle'
    if (d.ready === false) return 'unread'
    return 'ok'
  }
  if (check.status === 'fail') {
    if (d.reason === 'foreign_leftover') return 'leftover'
    if (d.reason === 'fallback' || (d.mode === 'fallback' && d.reason !== 'no_live_fallback')) {
      return 'fallback'
    }
    return 'down'
  }
  return 'unknown'
}

export const NOT_CHECKED_LABEL = 'не проверено'
const NOT_CHECKED = { label: NOT_CHECKED_LABEL, tone: 'muted' }

const GUARD_STATE = {
  ok: { label: 'работает', tone: 'ok' },
  fallback: { label: 'на запасных', tone: 'warn' },
  leftover: { label: 'запасные рядом', tone: 'warn' },
  down: { label: 'не работает', tone: 'danger' },
  idle: { label: 'не следит', tone: 'muted' },
  unread: { label: 'ещё не прочитал настройки', tone: 'muted' },
}

// checkState -- подпись и цвет строки в «Прочих проверках» (RouterDetail).
// "не работает" is the spec's wording for a failed check (§3.7). The fallback
// echoes an unrecognized status rather than swallowing it -- same honesty
// rule as checkLabel above: a status this function hasn't seen yet must not
// be spoken as either "работает" or "не работает".
//
// resolver_guard -- жёлтая мини-апп, когда роутер уже работает с запасных
// (в диагностике это тоже жёлтое), и "не следит"/"ещё не прочитал настройки"
// вместо "работает": ok у сторожа не всегда значит исправность.
//
// stale -- роутер молчит (staleness.js, MINI-02): всё в списке измерено до
// того, как он замолчал. «Работает» в настоящем времени тогда -- ложь, а
// строка «Отчёты от роутера» -- прямо неправда: отчёты-то и не приходят.
export function checkState(check, { stale = false } = {}) {
  // «unknown» (бэкенд v0.46): агент не смог ничего проверить. Не «работает»
  // и не «не работает» -- серое «не проверено», и в счёт исправных или
  // сломанных не идёт. Давность этого не меняет: не проверено -- и тогда.
  if (check.status === 'unknown' && check.check_name !== 'agent_heartbeat') return { ...NOT_CHECKED }
  if (stale) {
    if (check.check_name === 'agent_heartbeat') return { label: 'не приходят', tone: 'danger' }
    if (check.status === 'fail') return { label: 'не работало на момент отчёта', tone: 'danger' }
    return { label: 'на момент отчёта: в порядке', tone: 'muted' }
  }
  if (check.check_name === 'resolver_guard') {
    const state = GUARD_STATE[guardVerdict(check)]
    if (state) return state
    return { label: check.status ?? 'неизвестно', tone: 'muted' }
  }
  if (check.check_name === 'entware_space') {
    if (check.status === 'fail') return { label: 'мало места', tone: 'danger' }
    if (check.details?.low === true) return { label: 'место заканчивается', tone: 'warn' }
    if (check.status === 'ok') return { label: 'места хватает', tone: 'ok' }
  }
  if (check.status === 'fail') return { label: 'не работает', tone: 'danger' }
  if (check.status === 'ok') return { label: 'работает', tone: 'ok' }
  return { label: check.status ?? 'неизвестно', tone: 'muted' }
}

// Mirrors alerts/format.go:700-710 (humanPingStatus) exactly, including its
// fallback: an unrecognized status is echoed as-is rather than swallowed into
// blank, same honesty rule as checkLabel above -- a status this function
// hasn't seen yet is still information, not nothing.
export function pingLabel(status) {
  switch (status) {
    case 'alive':
    case 'ok':
    case 'running':
      return 'живая'
    case 'dead':
    case 'fail':
    case 'failed':
      return 'падает'
    case 'disabled':
      return 'выключена'
    default:
      return status ?? ''
  }
}

// Failure and disabled wording is ported verbatim from humanTunnelStatus
// (tg/tunnels_panel.go:79-90) -- "остановлен" / "выключен" / "не на связи"
// mean the same thing to the bot's audience and this one, so they get the
// same words. The healthy branch is NOT a mirror, though: the bot's healthy
// row prints only "обмен ключами " + humanAgeShort(...) (tg/tunnels_panel.go:
// 60-61) -- a bare duration, no verdict -- because whoever reads the bot
// already has the context to judge whether that duration is fine. The mini
// app's reader can't be assumed to, so this branch adds a verdict word the
// bot never says; the consuming screen renders both together (e.g. "работает
// · обмен ключами 45 сек назад").
//
// One further departure, forced rather than chosen for clarity: `t.enabled`
// here is miniapp_tunnels.go's `*bool` (json `enabled,omitempty`), a NULLABLE
// tri-state -- true, false, or absent because an old agent (or an unparseable
// details blob) never reported it. tunnels_panel.go's `Enabled` is a plain
// bool sourced from a live awg-manager call, so it can safely treat "not
// enabled" as the first branch. We cannot: collapsing "we don't know" into
// `!t.enabled` would render an unknown as "выключен" (disabled) -- a guess
// presented as fact, which is the exact failure mode this whole phase exists
// to prevent. So "unknown" gets its own branch, checked before we assume
// either true or false.
export function tunnelStateLabel(t) {
  if (t.enabled === false) return 'выключен'
  if (t.enabled == null) return 'неизвестно'
  // Проверка главнее состояния роутера (A1.1): упавшая проверка не оставляет «работает».
  if (isRunningState(t.run_state) && (t.status === 'fail' || t.status === 'dead')) return 'поднят, но не отвечает'
  if (t.run_state && !isRunningState(t.run_state)) {
    return { stopped: 'остановлен', disabled: 'выключен', dead: 'не на связи', fail: 'не на связи', failed: 'не на связи' }[t.run_state] ?? t.run_state
  }
  if (!t.run_state) return 'состояние неизвестно'
  if (t.status !== 'ok') return 'поднят, не проверено'
  if (!t.tunnel_type && t.handshake_age_sec == null) return 'обмена ключами ещё не было'
  return 'работает'
}

// Сколько VPN-туннелей работает -- ОДНО правило для «Сейчас» и «Проверок»
// (MINI-07; было «3 из 3 на связи» против «1 работает из 3»). Работающий --
// поднятый интерфейс, чья проверка не провалена и по кому нет тревоги.
// Одного «поднят» мало: на workrouter 18.09 интерфейс nl2 стоял running с
// мёртвой удалённой стороной, а одного «проверка ok» мало тем более --
// она не знает, что роутер туннель остановил.
//
// Статус «unknown» (проверка ничего не проверила) -- ни работающий, ни
// упавший: он считается отдельно (uncheckedTunnelCount).
export function workingTunnelCount(tunnels = [], incidents = []) {
  return tunnelCountSummary(tunnels, incidents).working
}

export function uncheckedTunnelCount(tunnels = []) {
  return tunnelCountSummary(tunnels, []).unchecked
}

// «Свой» VPN-туннель -- управляемый awg-manager. Строки tunnel_* агент пишет
// только по списку управляемых (checks/tunnels.go, tunnels/all .tunnels), так
// что у них типа нет и они все свои; чужой NDMS-интерфейс из снимка маршрутов
// приходит с type != managed и в счёт не входит (B3).
export function isOwnTunnel(t) {
  const type = String(t?.type ?? '').trim().toLowerCase()
  return type === '' || type === 'managed'
}

// ОДИН счёт на все экраны («Роутер», «Проверки», вкладка «VPN-туннели»):
// свои / работают / не проверено.
export function tunnelCountSummary(tunnels = [], incidents = [], freshness = {}) {
  const own = (tunnels ?? []).filter(isOwnTunnel).map((t) => {
    if ((!['ok', 'fail', 'dead', 'unknown'].includes(t.status) || (t.status === 'ok' && !t.run_state && t.enabled !== false)) ||
        (freshness.enforceFreshness && !tunnelEventFresh(t, freshness.nowMs, freshness.maxAgeMs))) return { ...t, status: 'unknown' }
    return t
  })
  const working = own.filter(
    (t) =>
      tunnelStateLabel(t) === 'работает' &&
      t.status === 'ok' &&
      isRunningState(t.run_state) &&
      !(incidents ?? []).some((i) => i.check_name === `tunnel_${t.tunnel_id}`),
  ).length
  return { total: own.length, working, unchecked: own.filter((t) => t.status === 'unknown').length }
}

export function workingTunnelNote(live, total, unchecked = 0, scope = 'настроенных') {
  const base = `${live === 1 ? 'работает' : 'работают'} из ${total} ${scope}`
  return unchecked > 0 ? `${base} · ${unchecked} ${NOT_CHECKED_LABEL}` : base
}

// Not sourced from a single bot function: alerts/format.go:1178 (humanAgeSec)
// and tg/tunnels_panel.go:92 (humanAgeShort) already disagree with each other
// (no day bucket in either, different remainder handling), and neither is one
// of this file's cited sources. This is a fresh, simpler single-unit
// formatter -- the mini app needs a "дн" bucket the bot's helpers don't have
// (a router can sit offline for days, not just hours).
export function humanAge(sec) {
  if (sec == null) return ''
  if (sec < 60) return `${sec} сек`
  if (sec < 3600) return `${Math.floor(sec / 60)} мин`
  if (sec < 86400) return `${Math.floor(sec / 3600)} ч`
  return `${Math.floor(sec / 86400)} дн`
}

// UI action vocabulary for buttons the mini app offers. Not a 1:1 mirror of
// backend action strings (miniapp_actions.go/miniapp_commands.go use
// "force_recheck", "tunnel_restart", ttl values "1h"/"4h"/"24h" -- a future
// screen maps those to these keys explicitly rather than by string equality).
// Where a matching bot button exists, its wording wins: "Перезапустить
// VPN-туннель" mirrors "🔁 Перезапустить туннель" (alerts/smart_reply.go:285,332)
// in the app's vocabulary, where the tunnel is always named in full,
// and "Повторить проверку" mirrors "🩺 Повторить проверку"
// (callbacks/notifier.go:142), both minus the emoji (this UI has its own
// icons). "ack"/"mute" have no equivalent standalone Telegram button caption
// to port from -- the bot spells these "Квитировать" / "Заглушить";
// RouterDetail.jsx renders the plainer wording below instead (Task 11), for
// the same reason this whole file exists.
export const ACTION_LABELS = {
  ack: 'Понятно, вижу',
  mute: 'Больше не напоминать',
  // Три варианта тишины подписаны одним словом каждый: на экране 390 px
  // "Не беспокоить 4 часа" занимает строку целиком, и три такие кнопки
  // превращают карточку тревоги в столбик. Смысл несёт подпись группы
  // ("Не беспокоить"), а кнопка -- только срок.
  silence1h: 'Час',
  silence4h: '4 часа',
  silence24h: 'Сутки',
  silenceGroup: 'Не беспокоить',
  recheck: 'Проверить заново',
  restartTunnel: 'Перезапустить VPN-туннель',
}

// What a dispatched agent command's result means, once the agent has
// actually answered (busy/pending has its own copy at the call site -- this
// is only the resolved four: pkg/wire/types.go's CommandResult.Status is
// ok/err/locked/timeout).
//
// "err" surfaces the agent's own diagnostic (result.output) rather than a
// canned phrase -- swallowing it would hide the one thing the operator needs
// to decide what to do next, and every other check/incident string in this
// file already prefers an honest specific over a vague generic. tunnel_restart
// is the one exception, handled before this branch is reached -- see below.
//
// "ok" deliberately does NOT echo result.output, unlike err. For
// tunnel_restart specifically, Output is the agent's raw "restarted <ndms>
// ..." line (humanRestartResult, alerts/command_result.go:134-148), and
// ndms_name is router-internal topology the mini app is never otherwise
// shown (miniappResolveTunnelNDMSName, miniapp_commands.go, resolves it
// server-side and never attaches it to any response type a client sees).
// Printing it here on success would leak that same value back out through
// the command-result endpoint instead of the tunnel list -- a side door,
// not a fix, so success gets a fixed phrase per action instead.
//
// The failure side has the identical leak and needs the identical guard:
// tunnel_restart's error Output is the agent's ndmc failure string (runner.go
// actions/runner.go:523/526/530, e.g. "ndmc interface Wireguard0 down: exit
// status 1") -- same ndms_name/interface topology as the success line above,
// just spelled differently. Echoing result.output here would undo the ok
// branch's suppression through the other half of the same switch, so
// tunnel_restart gets a fixed failure phrase too, checked before the generic
// echo below. force_recheck/check_via_tunnel/check_direct are unaffected:
// their Output is exit IPs and per-site checkmarks, not router topology, so
// they keep the honest echo.
// Когда после команды обновлять список: успех, а у tunnel_power ещё и
// partial -- состояние туннеля могло смениться, экран не должен врать.
export function commandRefreshesList(action, status) {
  return status === 'ok' || ((action === 'tunnel_power' || action === 'tunnel_migrate_backend') && status === 'partial')
}

export function commandOutcomeLabel(action, result) {
  switch (result.status) {
    case 'locked':
      return 'Такая команда уже выполняется'
    case 'timeout':
      return 'Роутер не ответил вовремя'
    case 'err': {
      if (action === 'tunnel_restart') return 'Не удалось перезапустить VPN-туннель'
      const output = result.output?.trim() || ''
      // Агент отвечает "unknown action: X", когда на роутере стоит версия
      // старше приложения. Человеку это читается как поломка приложения, а
      // на деле это разница версий -- и чинится она обновлением агента.
      if (/^unknown action:/i.test(output)) return AGENT_OLDER_THAN_APP
      return output || 'Команда завершилась с ошибкой'
    }
    default:
      if (action === 'tunnel_restart') return 'VPN-туннель перезапущен'
      if (action === 'tunnel_migrate_backend') {
        const real = String(result.output ?? '').trim()
        if (result.status === 'partial') return real ? `Перевод завершён частично: ${real}` : 'Перевод завершён частично — проверьте список туннелей'
        return 'VPN-туннель переведён на NativeWG'
      }
      // Частичный сброс DNS -- не «готово»: часть команд роутер не принял,
      // и что именно осталось, показывает экран сброса.
      // tunnel_power: роутер принял команду, но туннель за 15 с не дошёл до
      // нужного состояния; Output называет настоящее -- не успех.
      if (action === 'tunnel_power' && result.status === 'partial') {
        const real = String(result.output ?? '').trim()
        return real ? `Не подтвердилось: ${real}` : 'Не подтвердилось: туннель не дошёл до нужного состояния'
      }
      if (action === 'dns_reset' && result.status === 'partial') return 'Сброс DNS прошёл не целиком — подробности на экране'
      return routeOutcomeLabel(action, result.output) || 'Готово'
  }
}

// AGENT_OLDER_THAN_APP -- ответ агента «unknown action: X»: на роутере версия
// старше приложения. Одни слова для любой команды, в том числе для вопроса
// «Куда пойдёт сайт» (routeLookup.js, lookupRefusal).
export const AGENT_OLDER_THAN_APP = 'Агент на этом роутере старше приложения и такого пока не умеет — обновите агента.'

// Маршрутные команды отвечают не строкой, а payload'ом из pkg/wire/routing.go,
// и "Готово" на нём -- не краткость, а потеря: перенос умеет пройти
// наполовину (CategoryResult.Failed), повышение звена -- сменить порядок, не
// сдвинув трафик, а add/delete -- применить правку и не суметь обновить
// маршрутизацию после неё (RouteApplyResult.Warning). Каждый из трёх случаев
// человек обязан увидеть до того, как решит, что дело сделано.
function routeOutcomeLabel(action, output) {
  const payload = parseJSON(output)
  if (!payload) return ''
  switch (action) {
    case 'route_rebind':
      return rebindOutcome(payload)
    case 'route_policy_promote':
      return promoteOutcome(payload)
    case 'route_add':
    case 'route_delete':
    case 'route_migrate':
      return applyOutcome(action, payload)
    default:
      return ''
  }
}

function parseJSON(output) {
  if (typeof output !== 'string' || output.trim() === '') return null
  try {
    const value = JSON.parse(output)
    return value && typeof value === 'object' ? value : null
  } catch {
    return null
  }
}

// hr_neo -- подмножество dns (комментарий у wire.RouteRebindResult), поэтому
// в сумму оно не идёт: сложить их значило бы посчитать одни и те же правила
// дважды.
function rebindOutcome(res) {
  const cats = [res.dns, res.static]
  if (cats.every((c) => !c || typeof c.ok !== 'number')) return ''
  const moved = cats.reduce((n, c) => n + (c?.ok ?? 0), 0)
  const failed = cats.reduce((n, c) => n + (c?.failed ?? 0), 0)
  if (failed > 0) {
    const why = (res.dns?.errors ?? res.static?.errors ?? [])[0]
    const tail = why ? ` (${why})` : ''
    return `Перенесено ${moved} ${pluralRu(moved, 'правило', 'правила', 'правил')}, не удалось ${failed}${tail}`
  }
  if (moved === 0) return 'Переносить было нечего: правил на этом VPN-туннеле нет'
  return `Перенесено ${rulesCount(moved)}`
}

// Ответ -- свежая политика (wire.RoutePolicySummary). Первое звено цепочки и
// звено, несущее трафик, -- разные вещи: повысить можно выключённый туннель,
// и тогда порядок сменился, а трафик остался там же. Сказать про это обязан
// тот же экран, который повышение и запустил.
function promoteOutcome(policy) {
  const links = Array.isArray(policy.interfaces) ? policy.interfaces : []
  const first = links[0]
  if (!policy.name || !first) return ''
  const linkName = (l) => l.name || l.bind
  const active = links.find((l) => l.tunnel_id && l.tunnel_id === policy.active_tunnel_id)
  if (!active) {
    return `«${linkName(first)}» теперь первый в общем наборе «${policy.name}», но сейчас ни одно подключение в наборе не работает`
  }
  if (active.bind !== first.bind) {
    return `«${linkName(first)}» теперь первый в общем наборе «${policy.name}», но трафик пока идёт через «${linkName(active)}»`
  }
  return `Правила общего набора «${policy.name}» идут через «${linkName(first)}»`
}

function applyOutcome(action, res) {
  const name = (res.route_name || res.route_id || '').trim()
  if (!name) return ''
  // Агент оставил статику: новое правило не нашлось на роутере. Это не
  // «перенесён с оговоркой», а «не перенесён» -- и человек должен это знать.
  if (action === 'route_migrate' && res.not_applied) {
    return `Маршрут «${name}» не перенесён: новое правило HydraRoute Neo не подтвердилось, старый маршрут оставлен. Загляните в список правил — там может остаться лишнее.`
  }
  const base =
    action === 'route_add'
      ? `Правило «${name}» создано`
      : action === 'route_migrate'
        ? `Маршрут «${name}» перенесён в HydraRoute Neo`
        : `Правило «${name}» убрано`
  const warning = (res.warning || '').trim()
  return warning ? `${base}, но с оговоркой: ${warning}` : base
}

// Четыре состояния роутера из dashboard_handler.go:780-796 -- единственный
// словарь состояний в приложении. Второй развалился бы с этим при первой же
// правке бэкенда.
const STATUS_LABEL = {
  online: 'В сети',
  sleeping: 'Спит',
  offline: 'Офлайн',
  alert: 'Тревога',
}

export function statusLabel(status) {
  return STATUS_LABEL[status] ?? status
}

// Подпись легенды панели -- та же из общей таблицы: второго словаря у легенды нет.
export function legendLabel(name) {
  return checkLabel(name)
}

// Русское числительное с существительным: 1 правило, 2 правила, 5 правил.
// Нужно потому, что "2 правил" на экране маршрутов читается как опечатка, а
// не как счётчик, и подрывает доверие к самим цифрам.
export function pluralRu(n, one, few, many) {
  const mod100 = Math.abs(n) % 100
  const mod10 = mod100 % 10
  if (mod100 >= 11 && mod100 <= 14) return many
  if (mod10 === 1) return one
  if (mod10 >= 2 && mod10 <= 4) return few
  return many
}

// Живость туннеля словами. Словарь один на приложение: второй разошёлся бы
// с первым на первой же правке, а строки эти стоят рядом на одном экране.
export const TUNNEL_LIVE_LABEL = {
  up: 'работает',
  down: 'выключен',
  unknown: 'состояние неизвестно',
}

// Слово о цели в списках выбора (перенос, главный, «Добавить сайт»): проверка
// главнее состояния роутера (A1.1). Проверка пришла, но ничего не проверила
// (check_unverified) -- «работает» сказать нельзя: то же слово, что в
// удалении VPN-туннеля (tunnelDelete.js).
export function tunnelTargetLabel(t) {
  if (t?.checkStale) return t.live === 'down' ? 'не отвечает, проверка устарела' : 'проверка устарела'
  if (t?.checkFailed) return 'поднят, но не отвечает'
  if (t?.checkUnverified && t?.live === 'up') return 'поднят, не проверено'
  // Включённый, но не поднявшийся -- «не отвечает», как на вкладке «VPN-туннели»;
  // «выключен» -- только выключенный настройкой.
  if (t?.live === 'down' && t.switchedOff === false) return 'не отвечает'
  return tunnelLiveLabel(t?.live)
}

export function tunnelLiveLabel(live) {
  return TUNNEL_LIVE_LABEL[live] ?? live ?? ''
}

export function rulesCount(n) {
  return `${n} ${pluralRu(n, 'правило', 'правила', 'правил')}`
}
