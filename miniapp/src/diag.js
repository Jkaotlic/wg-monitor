// Разбор отчёта awg-manager /api/diagnostics/result в карточки экрана.
//
// Форма проверена на живом awg-manager 2.18.2 (10.09.2026): проверки лежат
// плоским списком tests[], у проверок VPN-туннеля есть tunnelId и tunnelName.
// Прежний разбор ждал выдуманную форму tunnels → {id → {проверка}} и не
// находил ни одной проверки -- экран показывал только «Роутер» и «Канал
// провайдера» с версией панели. Разбор тот же, что у бэкенда в
// internal/backend/alerts/diag_report.go: сверху вердикт «всё ли в порядке»,
// ниже -- только то, что не так, по VPN-туннелям с их именами. Нераспознанный
// ответ не выдумываем, а показываем сырым.

// Проверки awg-manager словами владельца -- те же, что у бэкенда.
const TEST_LABELS = {
  wan_connectivity: 'Интернет у провайдера',
  ndms_health: 'Система роутера отвечает',
  kernel_module: 'Модуль AmneziaWG',
  clock_skew: 'Часы роутера',
  direct_connectivity: 'Интернет напрямую',
  singbox_runtime: 'Прокси-движок',
  singbox_tunnel_connectivity: 'Связь через прокси-движок',
  dns_resolve: 'Адрес сервера VPN-туннеля находится',
  endpoint_reachable: 'Сервер VPN-туннеля отвечает',
  endpoint_route_check: 'Путь до сервера VPN-туннеля',
  awg_handshake: 'Обмен ключами свежий',
  tunnel_connectivity: 'Интернет через VPN-туннель',
  firewall_rules: 'Правила пропуска трафика',
  config_parse: 'Настройки VPN-туннеля читаются',
  interface_state_consistency: 'Состояние VPN-туннеля согласовано',
  mtu_check: 'Размер пакета (MTU)',
  proxy_health: 'Прокси-модуль AmneziaWG',
  pingcheck_health: 'Проверка связи',
  rp_filter: 'Фильтр обратного пути',
  route_leak_check: 'Лишние маршруты',
  dns_leak_check: 'Запросы имён не утекают мимо VPN-туннеля',
  restart_cycle: 'Перезапуск VPN-туннеля',
}

function testLabel(name, description) {
  return TEST_LABELS[name] ?? (description || name)
}

// awg-manager пишет pass, экран говорит ok.
function normStatus(s) {
  const v = String(s ?? '').trim().toLowerCase()
  if (v === 'pass' || v === 'ok' || v === 'success') return 'ok'
  if (v === 'fail' || v === 'failed' || v === 'error') return 'fail'
  if (v === 'warn' || v === 'warning') return 'warn'
  if (v === 'skip' || v === 'skipped') return 'skip'
  return v
}

// Имя VPN-туннеля, каким его назвал владелец; без имени -- идентификатор.
function tunnelLabel(t) {
  return String(t.tunnelName ?? '').trim() || String(t.tunnelId ?? '').trim()
}

export function parseDiag(output) {
  const raw = typeof output === 'string' ? output : ''
  let report = null
  try {
    report = JSON.parse(raw)
  } catch {
    return { parsed: false, raw, cards: [], generatedAt: null, durationMs: null }
  }
  if (!report || typeof report !== 'object') {
    return { parsed: false, raw, cards: [], generatedAt: null, durationMs: null }
  }

  const cards = []
  const tests = Array.isArray(report.tests) ? report.tests.filter((t) => t && t.name) : []

  if (tests.length) {
    let passed = 0
    let failed = 0
    let skipped = 0
    for (const t of tests) {
      const s = normStatus(t.status)
      if (s === 'fail') failed++
      else if (s === 'skip') skipped++
      else passed++
    }
    const checked = passed + failed
    cards.push({
      key: 'summary',
      title: 'Итог',
      verdict: failed ? `нашлись проблемы: ${failed} из ${checked}` : 'всё в порядке',
      tone: failed ? 'danger' : 'ok',
      detail:
        `проверено ${checked} ${pluralRu(checked, 'пункт', 'пункта', 'пунктов')}` +
        (skipped ? ` · пропущено ${skipped} — на этом роутере не нужны` : ''),
    })
  }

  // Незагруженный модуль -- единственное из системной части, с чем владелец
  // может что-то сделать сам.
  const km = report.system?.kernelModule
  if (km && km.exists && km.loaded === false) {
    cards.push({
      key: 'kernel',
      title: 'Модуль AmneziaWG',
      verdict: 'не загружен',
      tone: 'danger',
      detail: 'Может понадобиться перезагрузка роутера.',
    })
  }

  // Только то, что не так, по проверке: человек ищет «что сломалось», а
  // прошедшие проверки уже сосчитаны в итоге.
  const bad = new Map()
  for (const t of tests) {
    const s = normStatus(t.status)
    if (s !== 'fail' && s !== 'warn') continue
    if (!bad.has(t.name)) bad.set(t.name, { label: testLabel(t.name, t.description), rows: [], worst: s })
    const g = bad.get(t.name)
    if (s === 'fail') g.worst = 'fail'
    const where = tunnelLabel(t)
    const what = String(t.detail ?? '').trim()
    g.rows.push(where ? `VPN-туннель «${where}»${what ? `: ${what}` : ''}` : what)
  }
  for (const [name, g] of bad) {
    cards.push({
      key: `test:${name}`,
      title: g.label,
      verdict: g.worst === 'fail' ? 'сбой' : 'есть замечание',
      tone: g.worst === 'fail' ? 'danger' : 'warn',
      detail: g.rows.filter(Boolean).join(' · '),
    })
  }

  return {
    parsed: true,
    raw,
    cards,
    generatedAt: report.generatedAt ?? null,
    durationMs: report.durationMs ?? null,
  }
}

// --- Подпись под «Собрать отчёт» -------------------------------------------
//
// Десятичный разделитель у владельца -- запятая: «16.4 с» из toFixed читается
// как дата или номер версии. Целые секунды -- без «,0», минута и дольше --
// минутами: «95,4 с» человек пересчитывает в уме.
function collectDuration(ms) {
  const tenths = Math.round(ms / 100)
  if (tenths < 1) return 'меньше 0,1 с'
  if (tenths < 600) {
    return tenths % 10 === 0 ? `${tenths / 10} с` : `${Math.floor(tenths / 10)},${tenths % 10} с`
  }
  const sec = Math.round(ms / 1000)
  const min = Math.floor(sec / 60)
  const rest = sec % 60
  return rest ? `${min} мин ${rest} с` : `${min} мин`
}

export function reportStamp(iso, durationMs) {
  if (!iso) return ''
  const when = whenText(iso)
  return Number.isFinite(durationMs) && durationMs > 0
    ? `${when} · сбор занял ${collectDuration(durationMs)}`
    : when
}

const REPORT_HINT = 'Роутер проверит себя заново — это займёт до минуты. VPN-туннели при этом не перезапускаются.'
const REPORT_CALM = 'VPN-туннели при сборе не перезапускаются.'

// До отчёта подпись обещает, что туннели не тронут. После -- на её место
// встаёт отметка, но обещание остаётся коротким хвостом: второе нажатие
// должно быть таким же спокойным, как первое.
export function reportHint(parsed) {
  if (!parsed) return [REPORT_HINT]
  const stamp = reportStamp(parsed.generatedAt, parsed.durationMs)
  return stamp ? [stamp, REPORT_CALM] : [REPORT_CALM]
}

// --- Строки «что спросили и что ответили» ---------------------------------
//
// Экран диагностики отвечает не «какая из проверок моргнула», а «что из этого
// следует»: фраза о последствии, под ней имя проверки мелким, справа -- ответ
// и измерение. Измерения приезжают белым списком фактов (facts, см.
// internal/backend/miniapp_check_facts.go); их отсутствие -- признак агента
// постарше, и тогда честное измерение остаётся одно: когда мерили.

import { pluralRu, incidentCopy, checkLabel, guardVerdict, tunnelCountSummary } from './labels.js'
import { isStale } from './staleness.js'
import { ageByServerClock, clockTime } from './serverClock.js'
import { agoText, whenText } from './when.js'
import { currentStatusEvidence, statusEvidenceCopy } from './statusEvidence.js'

// Разделы вкладки «Проверки» → «Сейчас» (v0.52, спека §2): заголовки -- одни и
// те же для экрана и для указателей places.js.
export const DIAG_SECTIONS = [
  { id: 'answers', title: 'Что спросили и что ответили' },
  { id: 'exit', title: 'Адрес выхода' },
  { id: 'net', title: 'Интернет и DNS' },
  { id: 'ping', title: 'Проверка связи VPN-туннелей' },
  { id: 'inspect', title: 'Осмотр изнутри' },
]

// Порядок вопросов, а не алфавит имён: сначала то, что человек замечает
// первым (сайты не открываются), потом механизмы, и только в конце -- сам
// роутер, отчитывающийся о себе.
const ROW_ORDER = ['dns', 'dns_ru', 'external_reach', 'hydraroute', 'awg_manager', 'tunnels', 'agent_heartbeat']

const ANSWER_TONE = { да: 'ok', нет: 'danger', 'не знаем': 'muted', 'не проверено': 'muted' }
const UNCHECKED = 'не проверено'

// Возраст -- по часам сервера (serverClock.js, MINI-10); без сдвига -- время
// словами, а не возраст по часам телефона.
function measuredAt(ts, clock = {}) {
  if (!ts) return 'измерено — когда, роутер не сказал'
  const sec = ageByServerClock(ts, clock)
  if (sec == null) return Number.isNaN(Date.parse(ts)) ? 'измерено — когда, роутер не сказал' : `измерено ${clockTime(ts)}`
  return `измерено ${agoText(sec)}`
}

function dnsRow(check, clock) {
  const f = check.facts
  if (!f || f.resolvers == null) return { answer: check.status === 'ok' ? 'да' : 'нет', value: measuredAt(check.ts, clock) }
  const total = f.resolvers
  // Ни одного опрошенного резолвера -- вопроса не задавали, и «да» при
  // «0 из 0» было бы неправдой. Агент v0.46+ сам шлёт unknown (CHK-02),
  // агенты постарше -- ok с нулём: экран не верит им так же.
  if (total === 0) return { answer: UNCHECKED, value: 'ни один резолвер не опрошен' }
  const alive = total - (f.resolvers_failed ?? 0)
  // Подмена ответов важнее счётчика живых резолверов: резолвер отвечает, но
  // отвечает не то, и «2 из 2» тут читалось бы как «всё хорошо».
  if (f.rkn_suspect > 0) {
    const n = f.rkn_suspect
    return {
      answer: 'нет',
      tone: 'danger',
      value: `${n} ${pluralRu(n, 'подмена', 'подмены', 'подмен')} ответа`,
    }
  }
  return {
    answer: check.status === 'ok' ? 'да' : 'нет',
    value: `${alive} из ${total} ${pluralRu(total, 'резолвера', 'резолверов', 'резолверов')}`,
  }
}

function reachRow(check, clock) {
  const f = check.facts
  if (!f || f.targets_total == null) return { answer: check.status === 'ok' ? 'да' : 'нет', value: measuredAt(check.ts, clock) }
  const total = f.targets_total
  const alive = total - (f.targets_failed ?? 0)
  return {
    answer: check.status === 'ok' ? 'да' : 'нет',
    value: `${alive} из ${total} ${pluralRu(alive, 'отвечает', 'отвечают', 'отвечают')}`,
  }
}

function hydraRow(check, clock) {
  const f = check.facts
  // sing-box отменяет сам вопрос: маршрут выбирает он, а HydraRoute Neo в этот момент
  // ни при чём -- и «нет» здесь было бы враньём о поломке, которой нет.
  if (f?.singbox_router_active) {
    return { answer: 'не нужен', tone: 'muted', value: 'маршрутом занят sing-box' }
  }
  if (f?.awgm_route_active) {
    const n = f.awgm_route_rules
    return {
      answer: 'не нужен',
      tone: 'muted',
      value: n > 0 ? `маршрутом занят AWGM Route · ${n} ${pluralRu(n, 'правило', 'правила', 'правил')}` : 'маршрутом занят AWGM Route',
    }
  }
  if (!f || f.routes_hr_neo == null) return { answer: check.status === 'ok' ? 'да' : 'нет', value: measuredAt(check.ts, clock) }
  const n = f.routes_hr_neo
  const other = (f.routes_ndms ?? 0) + (f.routes_static ?? 0) + (f.routes_client ?? 0)
  let value = `${n} ${pluralRu(n, 'правило', 'правила', 'правил')} HydraRoute Neo`
  if (n === 0) {
    if (other > 0) value = `${other} ${pluralRu(other, 'правило', 'правила', 'правил')} маршрутизации`
    else if (f.autolist_active) value = 'автосписок включён'
  }
  return {
    answer: check.status === 'ok' ? 'да' : 'нет',
    value,
  }
}

function awgmRow(check, clock) {
  const version = check.facts?.version
  return {
    answer: check.status === 'ok' ? 'да' : 'нет',
    value: version || measuredAt(check.ts, clock),
  }
}

// Живость туннелей считается по самим туннелям, а не по проверке: проекция
// tunnels[] и есть ответ роутера про каждый из них, а сводная проверка знает
// только «всё хорошо / не всё».
//
// Работающий -- по тому же правилу, что плитка «VPN-туннели» (MINI-07,
// labels.workingTunnelCount): поднят, проверка не провалена, тревоги нет.
function tunnelsRow(check, tunnels, clock, incidents, evidence, counts) {
  if (evidence?.state === 'failed') {
    return { answer: 'нет', tone: 'danger', value: 'отказ подтверждён сервером' }
  }
  if (['degraded', 'stale', 'unknown'].includes(evidence?.state)) {
    return { answer: 'не знаем', tone: 'muted', value: statusEvidenceCopy(evidence)?.title ?? 'источники не дали единого ответа' }
  }
  const list = Array.isArray(tunnels) ? tunnels : []
  if (list.length === 0 && !counts?.total) {
    return { answer: check?.status === 'ok' ? 'да' : 'не знаем', value: measuredAt(check?.ts, clock) }
  }
  const { working: alive, total, unchecked } = counts ?? tunnelCountSummary(list, incidents, { enforceFreshness: clock.clockOffsetMs != null, nowMs: clock.nowMs + (clock.clockOffsetMs ?? 0) })
  // «Не проверено» -- ни работающий, ни упавший (статус unknown, v0.46).
  const broken = total - alive - unchecked
  const value = `${alive} из ${total} ${alive === 1 ? 'работает' : 'работают'}${unchecked > 0 ? `, ${unchecked} ${UNCHECKED}` : ''}`
  return {
    answer: broken > 0 ? 'нет' : unchecked > 0 ? UNCHECKED : 'да',
    value,
  }
}


export function checkRows({ checks = [], tunnels = [], tunnelCounts = null, incidents = [], evidence = null, router = null, clockOffsetMs = null, nowMs = Date.now() } = {}) {
  const clock = { clockOffsetMs, nowMs }
  const byName = new Map((checks ?? []).map((c) => [c.check_name, c]))
  // Молчащий роутер делает устаревшими ВСЕ показания: то, что показано ниже,
  // измерено до того, как он замолчал, и выдавать это за ответ «сейчас»
  // нельзя. Поэтому «не знаем» -- не про поломку проверки, а про давность.
  const silent = isStale(router)
  const rows = []
  for (const key of ROW_ORDER) {
    if (key === 'agent_heartbeat') {
      const age = router?.last_seen_age_sec
      rows.push({
        key,
        title: checkLabel(key),
        code: 'agent_heartbeat',
        answer: silent ? 'нет' : 'да',
        tone: silent ? 'danger' : 'ok',
        value: age != null ? agoText(age) : 'ни разу не отчитывался',
      })
      continue
    }
    const check = byName.get(key)
    // Строка туннелей держится на проекции tunnels[], а не на сводной
    // проверке: роутер, не приславший её, всё равно прислал сами туннели.
    if (!check && !(key === 'tunnels' && (tunnels?.length || tunnelCounts?.total))) continue
    let body
    // Проверка ничего не проверила (unknown, v0.46): «не проверено», серым.
    if (check?.status === 'unknown' && key !== 'tunnels') body = { answer: UNCHECKED, tone: 'muted', value: measuredAt(check.ts, clock) }
    else if (key === 'dns') body = dnsRow(check, clock)
    else if (key === 'external_reach') body = reachRow(check, clock)
    else if (key === 'hydraroute') body = hydraRow(check, clock)
    else if (key === 'awg_manager') body = awgmRow(check, clock)
    else if (key === 'dns_ru') body = { answer: check.status === 'ok' ? 'да' : 'нет', value: measuredAt(check.ts, clock) }
    else body = tunnelsRow(check ?? null, tunnels, clock, incidents, currentStatusEvidence(evidence, nowMs + (clockOffsetMs ?? 0)), tunnelCounts)
    const answer = silent ? 'не знаем' : body.answer
    const tone = silent ? 'muted' : body.tone ?? ANSWER_TONE[body.answer] ?? 'muted'
    rows.push({
      key,
      title: checkLabel(key),
      code: key,
      answer,
      tone,
      // Последствие пишется только у сломанного и только когда роутер на
      // связи. «Нет» напротив вопроса не говорит, чем это грозит, а на
      // молчащем роутере поломки может и не быть -- пугать ею нельзя.
      consequence: tone === 'danger' ? incidentCopy(key).what : '',
      value: body.value,
    })
  }
  // Проверка, которой в порядке нет, всё равно приехала от роутера, и молчать
  // о ней нельзя -- показываем в конце человеческим именем, если оно есть
  // (resolver_guard -- «Свой DNS-сервер»), иначе тем, что дал агент.
  for (const c of checks ?? []) {
    if (ROW_ORDER.includes(c.check_name) || c.check_name.startsWith('tunnel_')) continue
    // dns_split всегда ok, в списке она читалась бы вечным «да»: у неё свой
    // раздел на экране (dnsSplit.js).
    if (c.check_name === 'dns_split') continue
    if (c.status === 'unknown') {
      rows.push({
        key: c.check_name,
        title: checkLabel(c.check_name),
        code: c.check_name,
        answer: UNCHECKED,
        tone: 'muted',
        value: measuredAt(c.ts, clock),
      })
      continue
    }
    if (c.check_name === 'resolver_guard') {
      const g = guardRow(c)
      rows.push({
        key: c.check_name,
        title: checkLabel(c.check_name),
        code: c.check_name,
        answer: silent ? 'не знаем' : g.answer,
        tone: silent ? 'muted' : g.tone,
        value: measuredAt(c.ts, clock),
      })
      continue
    }
    if (c.check_name === 'entware_space') {
      const answer = silent ? 'не знаем' : c.status === 'fail' ? 'мало' : c.details?.low === true ? 'заканчивается' : c.status === 'ok' ? 'хватает' : 'нет'
      const tone = silent ? 'muted' : c.status === 'fail' ? 'danger' : c.details?.low === true ? 'warn' : c.status === 'ok' ? 'ok' : 'danger'
      rows.push({
        key: c.check_name,
        title: checkLabel(c.check_name),
        code: c.check_name,
        answer,
        tone,
        value: measuredAt(c.ts, clock),
      })
      continue
    }
    rows.push({
      key: c.check_name,
      title: checkLabel(c.check_name),
      code: c.check_name,
      answer: silent ? 'не знаем' : c.status === 'ok' ? 'да' : 'нет',
      tone: silent ? 'muted' : c.status === 'ok' ? 'ok' : 'danger',
      value: measuredAt(c.ts, clock),
    })
  }
  return rows
}

// guardRow -- ответ строки «Свой DNS-сервер» по вердикту сторожа (guardVerdict
// в labels.js -- один словарь исходов на оба экрана), теми же смыслами, что у
// бота (alerts/format.go): на запасных сайты открываются, это жёлтое; красное
// -- только когда своего нет и запасного живого тоже.
const GUARD_ROW = {
  ok: { answer: 'да', tone: 'ok' },
  fallback: { answer: 'на запасных', tone: 'warn' },
  leftover: { answer: 'запасные рядом', tone: 'warn' },
  down: { answer: 'нет', tone: 'danger' },
  idle: { answer: 'не следит', tone: 'muted' },
  unread: { answer: 'ещё не прочитал настройки', tone: 'muted' },
  unknown: { answer: 'не знаем', tone: 'muted' },
}

export function guardRow(check) {
  return GUARD_ROW[guardVerdict(check)]
}
