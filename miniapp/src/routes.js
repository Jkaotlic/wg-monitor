// Чтение снимка маршрутизации (wire.RouteSnapshot, pkg/wire/routing.go).
//
// Привязка правил к туннелям читается из политик доступа роутера и раскладке
// ниже можно верить. Управления маршрутами здесь всё равно нет, и это
// сознательно: перенос правил между туннелями -- отдельная операция с
// подтверждением и откатом, она относится к фазе рабочего места оператора.
// Пока экран только показывает.

import { TUNNEL_EVENT_FRESH_MS, tunnelEventFresh } from './tunnelFreshness.js'
import { rulesCount, pluralRu } from './labels.js'
import { isRunningState, withSnapshotCarrier } from './trafficPath.js'

// Жив ли туннель прямо сейчас. Судить об этом можно ТОЛЬКО по status:
// поле enabled в снимке отвечает на другой вопрос -- годится ли интерфейс
// как мишень для переноса правил, и агент дожимает его до true из каталога
// маршрутизации NDMS (route_status.go:190). Живой роутер отдаёт выключенный
// туннель как enabled:false/status:"disabled", а в снимке он приезжает как
// enabled:true -- и экран, поверивший enabled, назвал бы выключенный туннель
// работающим. Словарь состояний тот же, что у агента (routingStatusEnabled,
// route_targets.go:56); вторая формула для той же величины разошлась бы с
// первой. Пустой status -- честное "неизвестно": так отвечает снимок агента,
// который это поле ещё не присылал, и выдавать его за "выключен" нельзя.
export function tunnelLive(t) {
  const status = (t?.status ?? '').trim().toLowerCase()
  if (status === '') return 'unknown'
  return ['running', 'up', 'started', 'active'].includes(status) ? 'up' : 'down'
}

// Выключен ли туннель НАСТРОЙКОЙ. Отличать это от «не поднялся» обязательно:
// выключенное включают кнопкой, упавшее чинят, и перепутать их значит послать
// человека не туда. Слово роутера («disabled») здесь важнее флага enabled:
// awg-manager так называет именно снятый вручную туннель, а флага в снимке
// старого агента может не быть вовсе.
const SWITCHED_OFF_STATUSES = ['disabled', 'stopped', 'off']

export function tunnelSwitchedOff(t) {
  const status = (t?.status ?? '').trim().toLowerCase()
  if (SWITCHED_OFF_STATUSES.includes(status)) return true
  return t?.enabled === false
}

// withCheckVerdict -- снимок route_status с вердиктом проверок tunnel_*.
// Снимок знает только интерфейс: «running» у туннеля, чья удалённая сторона
// мертва, -- правда интерфейса и неправда для человека (workrouter 18.09:
// awg-manager «нет связи», вкладка «работает»). Проваленная проверка ставит
// в КОПИИ снимка статус «dead» -- дальше вкладка показывает его тем же путём,
// что и упавший интерфейс. Выключенные настройкой не трогаем.
//
// failed -- проверки загрузить не удалось (MINI-06). Тогда «running» у
// интерфейса ничего не доказывает: раньше сбой загрузки возвращал мёртвому
// туннелю «работает». Поднятые туннели получают пустой статус -- «состояние
// неизвестно»; выключенные настройкой остаются выключенными.
export function withCheckVerdict(snapshot, events, { failed = false, nowMs = Date.now(), maxAgeMs = TUNNEL_EVENT_FRESH_MS, enforceFreshness = false, requireTimestamp = false } = {}) {
  if (failed && snapshot && Array.isArray(snapshot.tunnels)) {
    return {
      ...snapshot,
      tunnels: snapshot.tunnels.map((t) =>
        tunnelLive(t) === 'up' && !tunnelSwitchedOff(t) ? { ...t, status: '', verdict_unknown: true } : t,
      ),
    }
  }
  const eventRows = events?.tunnels ?? []
  const rowFresh = (t) => {
    if (!t?.ts) return !requireTimestamp
    return !enforceFreshness || tunnelEventFresh(t, nowMs, maxAgeMs)
  }
  const freshRows = eventRows.filter(rowFresh)
  const stale = new Set(eventRows.filter((t) => !rowFresh(t)).map((t) => t.tunnel_id))
  const failing = new Set(freshRows.filter((t) => t?.status === 'fail').map((t) => t.tunnel_id))
  // Проверка ничего не проверила (unknown, v0.46): интерфейс поднят, а жива
  // ли удалённая сторона -- неизвестно. Статус снимка не трогаем, только метка.
  const unchecked = new Set(freshRows.filter((t) => t?.status !== 'ok' && t?.status !== 'fail').map((t) => t.tunnel_id))
  // И в обратную сторону (Fix 3 v0.56): последняя проверка -- ok и роутер в
  // ней сказал running, а снимок маршрутов -- «down». Проверки и счёт зовут
  // его работающим; строка, «Порядок подхвата» и «Маршруты» -- тоже.
  // Выключенный настройкой не трогаем.
  const passing = new Set(
    freshRows.filter((t) => t?.status === 'ok' && isRunningState(t?.run_state)).map((t) => t.tunnel_id),
  )
  const reported = new Set(eventRows.map((t) => t?.tunnel_id))
  if (!snapshot || (!requireTimestamp && failing.size === 0 && unchecked.size === 0 && passing.size === 0 && stale.size === 0) || !Array.isArray(snapshot.tunnels)) return snapshot
  return {
    ...snapshot,
    tunnels: snapshot.tunnels.map((t) => {
      if (stale.has(t.id) && !tunnelSwitchedOff(t)) return { ...t, verdict_stale: true }
      if (tunnelSwitchedOff(t)) return t
      const live = tunnelLive(t)
      if (live === 'unknown' && failing.has(t.id)) return { ...t, status: 'dead' }
      if (passing.has(t.id) && live !== 'up') return { ...t, status: 'running', check_ok: true }
      if (live !== 'up') return t
      // check_failed -- метка для слов: роутер туннель поднял, проверка нет.
      if (failing.has(t.id)) return { ...t, status: 'dead', check_failed: true }
      if (unchecked.has(t.id) || (requireTimestamp && !reported.has(t.id))) return { ...t, check_unverified: true }
      return t
    }),
  }
}

// Открытая тревога по VPN-туннелю (снимается за 2-3 удачных отчёта): метка
// alarm_open на снимке -- одна на экран VPN-туннеля, героя и цепочку вкладки.
// Список и счёт читают те же тревоги напрямую. Выключенный настройкой не
// трогаем, уже упавший -- тоже: он и так «не отвечает».
export function withOpenAlarms(snapshot, incidents) {
  const names = new Set((incidents ?? []).map((i) => i?.check_name).filter((n) => typeof n === 'string'))
  if (!snapshot || names.size === 0 || !Array.isArray(snapshot.tunnels)) return snapshot
  return {
    ...snapshot,
    tunnels: snapshot.tunnels.map((t) => (names.has(`tunnel_${t.id}`) && tunnelLive(t) === 'up' && !tunnelSwitchedOff(t) ? { ...t, alarm_open: true } : t)),
  }
}

// Последний снимок маршрутов каждого роутера, который видело приложение
// (вкладки «VPN-туннели» и «Маршруты»). Экран «Роутер» снимок сам не
// спрашивает -- это команда роутеру; но когда сервер несущего не знает, он
// берёт активное звено из недавнего снимка, чтобы назвать того же, что
// вкладка (B1, withSnapshotCarrier).
const ROUTE_SNAPSHOT_MAX_AGE_MS = 2 * 60_000
const routeSnapshots = new Map()

export function rememberRouteSnapshot(routerID, snapshot, now = Date.now()) {
  if (routerID == null || !snapshot) return
  routeSnapshots.set(String(routerID), { snapshot, at: now })
}

// Ответ route_status ложится в кеш под роутером, ДЛЯ КОТОРОГО его спрашивали
// (useCommand ставит его в result.for_router), а не под открытый сейчас:
// опоздавший ответ прошлого роутера иначе лёг бы под id нового. Возвращает
// true, если ответ -- про открытый сейчас роутер и его можно показывать.
export function rememberCommandSnapshot(currentRouterID, result, snapshot, now = Date.now()) {
  const owner = result?.for_router ?? currentRouterID
  rememberRouteSnapshot(owner, snapshot, now)
  return String(owner) === String(currentRouterID)
}

export function recentRouteSnapshot(routerID, now = Date.now()) {
  const hit = routeSnapshots.get(String(routerID))
  if (!hit || now - hit.at > ROUTE_SNAPSHOT_MAX_AGE_MS) return null
  return hit.snapshot
}

export function parseRouteSnapshot(output) {
  if (typeof output !== 'string' || output === '') return null
  try {
    const snap = JSON.parse(output)
    return snap && typeof snap === 'object' ? snap : null
  } catch {
    return null
  }
}

// Что показывать вместо снимка, пока его нет. Раньше каждый экран считал это
// сам, и они разошлись: маршруты честно говорили «снимок пришёл, но разобрать
// не удалось», а туннели в том же случае показывали пустоту -- неотличимую от
// «туннелей нет».
//
// «ок» без разобранного снимка -- отдельное состояние, а не ошибка связи: так
// отвечает агент, который команду знает, но описывает мир в формате, которого
// приложение не понимает (обычно -- старый агент на роутере).
export function snapshotState({ busy, error, result, snapshot } = {}) {
  if (snapshot && busy) return 'refreshing'
  if (snapshot && error) return 'stale-error'
  if (snapshot && result && result.status !== 'ok') return 'stale-refused'
  if (snapshot) return 'ready'
  if (busy) return 'loading'
  if (error) return 'error'
  if (result && result.status !== 'ok') return 'refused'
  if (result) return 'unreadable'
  return 'idle'
}

// rulesThrough -- сколько всего идёт через этот VPN-туннель. Считается ровно так же,
// как в её собственной строке (tunnelRows → total): в списке ниже видны
// только явно названные правила, а через VPN-туннель идут ещё и те, что приходят
// из общего набора политики. Два разных счётчика на одном экране человек
// читает как враньё, поэтому число здесь одно и то же.
function rulesThrough(snapshot, tunnelID) {
  const row = tunnelRows(snapshot).find((r) => r.id === tunnelID)
  return row?.total ?? 0
}

// traffic -- ответ сервера (/events) с несущим (B1): «Маршруты» говорят о
// несущем то же, что «Роутер» и «VPN-туннели». Без traffic.carrier_basis
// (бэкенд старше v0.56, проверки не загрузились) -- прежний вывод по
// настройке «основной маршрут» из снимка.
// incidents -- открытые тревоги из того же ответа, что у «Роутера»
// (fetchRouterChecksWithIncidents): несущий с открытой тревогой по нему --
// не «обход идёт», как и на «Роутере» (carrierAlive, I1).
function uncertain(t) {
  return tunnelLive(t) === 'unknown' || t.verdict_stale || t.verdict_unknown || t.check_unverified
}

function unverifiedRoute(t) {
  return {
    mode: 'unknown',
    title: `Доступность VPN-туннеля «${t.name || t.id}» не подтверждена`,
    detail: 'Маршрут назначен. Для проверки связи нужен свежий результат.',
  }
}

export function routingVerdict(snapshot, traffic, incidents = []) {
  const partial = Boolean(snapshot?.warnings?.length)

  // Порядок важен: sing-box выбирает маршрут для каждого адреса отдельно,
  // поэтому единого ответа "напрямую или через VPN" тут не существует, и
  // любой другой вердикт был бы враньём. Сервер знает это по проверке
  // роутера, даже когда снимок о sing-box молчит.
  if (snapshot?.singbox_router?.enabled || traffic?.mode === 'singbox') {
    return {
      mode: 'unknown',
      partial,
      title: 'Маршрут выбирает sing-box',
      detail:
        'Для каждого адреса отдельно. Ни правила HydraRoute Neo — движка умной раздельной маршрутизации, ни статические маршруты на этом роутере не действуют: картинка ниже показывает их, но не то, куда реально идёт трафик.',
    }
  }
  if (snapshot?.awgm_route?.enabled && !snapshot?.awgm_route?.active) {
    return {
      mode: 'unknown',
      partial,
      title: 'AWGM Route включён, но не активен',
      detail: 'Режим AWGM Route (firc) выбран на роутере, но служба сейчас не активна. Изменение правил на этом экране заблокировано.',
    }
  }
  if (snapshot?.awgm_route?.active || traffic?.mode === 'awgm_route') {
    return {
      mode: 'unknown',
      partial,
      title: 'Маршрут выбирает AWGM Route',
      detail: 'Для каждого адреса отдельно через AWGM Route (firc). Правила HydraRoute Neo на этом роутере не действуют.',
    }
  }

  const tunnels = Array.isArray(snapshot?.tunnels) ? snapshot.tunnels : []

  // Несущий по одному правилу (сервер, а без него -- активное звено снимка).
  // «Главный VPN-туннель» по настройке default_route -- другой вопрос, и
  // отвечать им на «куда идёт обход» значило спорить с соседними экранами.
  if (traffic?.carrier_basis) {
    const tr = withSnapshotCarrier(traffic, snapshot)
    const t = tr.carrier_tunnel_id ? tunnels.find((x) => x.id === tr.carrier_tunnel_id) : null
    if (t) {
      const name = t.name || t.id
      const alarmed = (incidents ?? []).some((i) => i?.check_name === `tunnel_${t.id}`)
      if (tr.carrier_alive === false || tunnelLive(t) === 'down' || alarmed) {
        return {
          mode: 'unknown',
          partial,
          title: `VPN-туннель обхода «${name}» не отвечает`,
          detail: 'Заблокированное роутер ведёт через него — такие сайты могут не открываться.',
        }
      }
      if (uncertain(t)) return { ...unverifiedRoute(t), partial }
      const n = rulesThrough(snapshot, t.id)
      return {
        mode: 'vpn',
        partial,
        title: `Обход идёт через «${name}»`,
        detail: n > 0
          ? `В VPN-туннель отправлено ${rulesCount(n)} — только они и идут через обход.`
          : 'Через него пока ничего не отправлено — весь трафик идёт напрямую.',
      }
    }
    if (tr.mode !== 'direct') {
      return {
        mode: 'unknown',
        partial,
        title: 'Какой VPN-туннель несёт обход, роутер не сообщил',
        detail: 'Гадать по настройкам не будем: состояние каждого VPN-туннеля — ниже.',
      }
    }
  }

  // default_route -- это НАСТРОЙКА туннеля, а не факт о трафике: выключенный
  // туннель остаётся с ней и претендентом на основной маршрут быть не может.
  // Поэтому спорящими считаются только те, про кого не известно, что они
  // лежат; "неизвестно" остаётся в споре, иначе снимок старого агента, где
  // status не приходит вовсе, потерял бы всех претендентов разом.
  const claiming = tunnels.filter((t) => t.default_route)
  const carrying = claiming.filter((t) => tunnelLive(t) !== 'down')

  if (carrying.length === 1) {
    const t = carrying[0]
    if (uncertain(t)) return { ...unverifiedRoute(t), partial }
    // Единого «весь трафик идёт туда-то» в этой системе не существует: через
    // VPN-туннель идёт только прописанное, остальное -- напрямую через провайдера.
    // Прежний вердикт обещал общий ответ и расходился с главным экраном,
    // который про это честен.
    const n = rulesThrough(snapshot, t.id)
    return {
      mode: 'vpn',
      partial,
      title: n > 0
        ? `Обход идёт через «${t.name || t.id}»`
        : `VPN-туннель «${t.name || t.id}» готов, но пуст`,
      // Вторую половину модели -- «остальное напрямую» -- договаривает
      // defaultDestination строкой ниже, и повторять её здесь незачем.
      detail: n > 0
        ? `В VPN-туннель отправлено ${rulesCount(n)} — только они и идут через обход.`
        : 'Через него пока ничего не отправлено — весь трафик идёт напрямую.',
    }
  }
  if (carrying.length > 1) {
    // Каждый туннель может лишь ЗАЯВЛЯТЬ, что он главный. Назвать первого --
    // угадать; экран говорит "неизвестно" и перечисляет спорящих.
    return {
      mode: 'unknown',
      partial,
      title: 'Главный VPN-туннель не определён',
      detail: `Основным настроены сразу несколько: ${carrying.map((t) => t.name || t.id).join(', ')}. Пока их больше одного, кто именно несёт трафик — по снимку не видно.`,
    }
  }
  if (claiming.length > 0) {
    // Претенденты есть, но все выключены. Трафик при этом действительно идёт
    // напрямую -- и назвать причину важнее, чем повторить общий вывод: иначе
    // оператор ищет поломку маршрутизации там, где просто выключен туннель.
    // Слова те же, что на плашке строки (routeBadge): включённый, но не
    // отвечающий -- «не отвечает», и только снятый настройкой -- «выключен».
    const silent = claiming.filter((t) => !tunnelSwitchedOff(t))
    if (silent.length > 0) {
      const sNames = silent.map((t) => t.name || t.id).join(', ')
      return {
        mode: 'unknown',
        partial,
        title: silent.length > 1 ? 'Главные VPN-туннели не отвечают' : `Главный VPN-туннель «${sNames}» не отвечает`,
        detail: `Основным ${silent.length > 1 ? 'назначены' : 'назначен'} «${sNames}», но ${silent.length > 1 ? 'они не отвечают' : 'он не отвечает'} — обход сейчас не работает.`,
      }
    }
    const names = claiming.map((t) => t.name || t.id).join(', ')
    return {
      mode: 'direct',
      partial,
      title: 'Трафик идёт напрямую',
      detail: `Основным настроен ${claiming.length > 1 ? 'сразу несколько VPN-туннелей' : 'VPN-туннель'} «${names}», но ${claiming.length > 1 ? 'все они выключены' : 'он выключен'} — трафик уходит через провайдера.`,
    }
  }
  if (tunnels.length > 0) {
    return {
      mode: 'direct',
      partial,
      title: 'Трафик идёт напрямую',
      detail: 'Ни один VPN-туннель не несёт основной маршрут — трафик уходит через провайдера.',
    }
  }
  return {
    mode: 'unknown',
    partial,
    title: 'Снимок маршрутизации пуст',
    detail: 'Роутер не сообщил ни одного VPN-туннеля. Соберите снимок заново.',
  }
}

// Куда уходит трафик, не заявленный ни одним правилом, -- вторая половина
// модели оператора: "в туннель только названное, остальное напрямую".
//
// Авторитетный ответ несёт сам снимок (default_egress, он же
// settings.download.routeTag у роутера), и он перебивает любые флаги. Флаг
// default_route описывает НАСТРОЙКУ туннеля: на живом роутере он стоит у всех
// трёх сразу, пока трафик уходит напрямую, так что экран, считающий умолчание
// по флагам, утверждает ровно обратное правде.
export function defaultDestination(snapshot) {
  const tunnels = Array.isArray(snapshot?.tunnels) ? snapshot.tunnels : []
  const egress = (snapshot?.default_egress ?? '').trim()

  if (egress === 'direct') {
    return { mode: 'direct', text: 'Всё, что не названо ниже, идёт напрямую через провайдера.' }
  }
  if (egress) {
    const named = tunnels.find((t) => t.id === egress)
    return { mode: 'vpn', text: `Всё, что не названо ниже, идёт через «${named?.name || egress}».` }
  }

  // Поля нет -- снимок агента старше этой фазы. Замолчать на нём было бы
  // хуже, чем ответить по тому, что есть: претендентом считается только
  // живой туннель, потому что выключенный основной маршрут не несёт.
  const carrying = tunnels.filter((t) => t.default_route && tunnelLive(t) !== 'down')
  if (carrying.length === 1) {
    const t = carrying[0]
    return { mode: 'vpn', text: `Всё, что не названо ниже, идёт через «${t.name || t.id}».` }
  }
  if (carrying.length > 1) {
    return { mode: 'unknown', text: 'Куда идёт всё остальное — по снимку не видно.' }
  }
  return { mode: 'direct', text: 'Всё, что не названо ниже, идёт напрямую через провайдера.' }
}

// Читал ли агент политики роутера. policy_model -- факт, который агент знает
// о СЕБЕ, и вывести его из данных нельзя: у политики, чья цепочка целиком
// уходит мимо VPN, нет ни одного tunnel_id, и роутер с единственной такой
// политикой неотличим от агента, который политики читать не умеет вовсе.
// Флаг авторитетен; перебор политик -- запасной путь для снимков, собранных
// до его появления. Та же логика в панели бота: routeSnapshotHasPolicyIdentity.
function hasPolicyIdentity(snapshot) {
  if (snapshot?.policy_model) return true
  const policies = Array.isArray(snapshot?.policies) ? snapshot.policies : []
  return policies.some(
    (p) => p.active_tunnel_id || (p.interfaces ?? []).some((i) => i.tunnel_id),
  )
}

// Правила, привязанные политикой, лежат ТОЛЬКО в policies[]: в counts они не
// попадают, иначе панель бота, складывающая оба источника в общий итог,
// удвоила бы цифру. Поэтому раскладка "по туннелям" обязана свести их
// обратно сама -- к активному туннелю политики и ни к какому другому.
// Референс -- routePolicyDNSByTunnelID в internal/backend/tg/routes_panel.go.
function policyRulesByTunnel(snapshot) {
  const policies = Array.isArray(snapshot?.policies) ? snapshot.policies : []
  const out = new Map()
  const credit = (id, dns, hrNeo) => {
    const prev = out.get(id) ?? { dns: 0, hrNeo: 0 }
    out.set(id, { dns: prev.dns + dns, hrNeo: prev.hrNeo + hrNeo })
  }
  if (hasPolicyIdentity(snapshot)) {
    for (const p of policies) {
      const dns = p.dns ?? 0
      if (dns === 0 || !p.active_tunnel_id) continue
      credit(p.active_tunnel_id, dns, p.hr_neo ?? 0)
    }
    return out
  }
  // Снимок старого агента: active_tunnel_id в нём нет, и звенья цепочки
  // приходится сопоставлять с туннелями по iface и имени. Раскладка при
  // этом множит правила по всей цепочке -- неточно, но ровно так же, как в
  // панели бота, и лучше, чем потерять привязку целиком.
  const tunnels = Array.isArray(snapshot?.tunnels) ? snapshot.tunnels : []
  if (policies.length === 0 || tunnels.length === 0) return out
  const byBind = new Map()
  const byName = new Map()
  for (const t of tunnels) {
    const bind = (t.iface ?? '').trim()
    if (bind) byBind.set(bind.toLowerCase(), t.id)
    const name = (t.name ?? '').trim()
    if (name) byName.set(name.toLowerCase(), t.id)
  }
  for (const p of policies) {
    const dns = p.dns ?? 0
    if (dns === 0) continue
    const seen = new Set()
    for (const iface of p.interfaces ?? []) {
      const bind = (iface.bind ?? '').trim()
      const name = (iface.name ?? '').trim()
      const id = (bind && byBind.get(bind.toLowerCase())) || (name && byName.get(name.toLowerCase()))
      if (!id || seen.has(id)) continue
      seen.add(id)
      credit(id, dns, p.hr_neo ?? 0)
    }
  }
  return out
}

// Строка туннеля в раскладке: собственные правила плюс правила политики,
// которую он несёт прямо сейчас.
export function tunnelRows(snapshot) {
  const tunnels = Array.isArray(snapshot?.tunnels) ? snapshot.tunnels : []
  const policyRules = policyRulesByTunnel(snapshot)
  return tunnels.map((t) => {
    const counts = snapshot?.counts?.[t.id]
    const own = (counts?.dns ?? 0) + (counts?.static ?? 0)
    const viaPolicy = policyRules.get(t.id) ?? { dns: 0, hrNeo: 0 }
    return {
      id: t.id,
      name: t.name || t.id,
      defaultRoute: Boolean(t.default_route),
      live: tunnelLive(t),
      // Проверка провалена при поднятом на роутере (withCheckVerdict): слово «работает» нельзя.
      checkFailed: Boolean(t.check_failed),
      switchedOff: tunnelSwitchedOff(t),
      // Проверка пришла, но ничего не проверила: «работает» тоже нельзя.
      checkUnverified: Boolean(t.check_unverified),
      checkStale: Boolean(t.verdict_stale),
      type: t.type ?? '',
      total: own + viaPolicy.dns,
      policyRules: viaPolicy.dns,
      hrNeo: (counts?.hr_neo ?? 0) + viaPolicy.hrNeo,
    }
  })
}

// Цепочка -- это приоритет: первое доступное звено несёт трафик политики,
// остальные ждут своей очереди. Экран показывает её звеньями, а не строкой:
// оператору важно, КАКОЕ звено активно, а не вся строка целиком.
export function policyRows(snapshot) {
  const policies = Array.isArray(snapshot?.policies) ? snapshot.policies : []
  const identity = hasPolicyIdentity(snapshot)
  return policies.map((p) => {
    const interfaces = p.interfaces ?? []
    const chain = interfaces.map((i) => ({
      label: i.name || i.bind,
      bind: i.bind,
      role: i.role || 'unavailable',
      viaVPN: Boolean(i.via_vpn),
    }))
    const active = chain.find((i) => i.role === 'active')
    // Гейт ровно тот же, что у панели бота (routePolicyEgressNote): обе
    // пометки -- и "мимо VPN", и "нет доступного интерфейса" -- держатся на
    // том, что роли и via_vpn расставил агент, читающий политики. Старая
    // ветка снимка тоже присылает role на каждом звене, но по другой логике,
    // так что и "нет активного" на её данных было бы догадкой.
    let egress = ''
    if (chain.length > 0 && identity) {
      if (!active) egress = 'нет доступного интерфейса'
      else if (!active.viaVPN) egress = 'мимо VPN'
    }
    return {
      name: p.name,
      chain,
      // Статических маршрутов у политики нет (wire.RoutePolicySummary): они
      // привязаны к туннелю и живут в counts (MINI-09).
      rules: p.dns ?? 0,
      hrNeo: p.hr_neo ?? 0,
      viaVPN: Boolean(p.via_vpn),
      egress,
    }
  })
}

// Правила группируются по привязке: оператор спрашивает "что уходит в этот
// туннель", а не "какое правило под каким номером".
export function rulesByBind(snapshot) {
  const rules = Array.isArray(snapshot?.rules) ? snapshot.rules : []
  const byName = lineNameByInterface(snapshot)
  const byBind = new Map()
  for (const r of rules) {
    const key = r.bind || 'без привязки'
    if (!byBind.has(key)) byBind.set(key, [])
    byBind.get(key).push(r)
  }
  return [...byBind.entries()]
    .sort((a, b) => a[0].localeCompare(b[0]))
    .map(([bind, items]) => ({ bind, label: bindLabel(bind, byName), rules: items }))
}

// lineNameByInterface -- имя VPN-туннеля по имени его интерфейса. Регистр в снимке
// приходит как попало («OpkgTun10» в правиле против «opkgtun10» у туннеля), и
// узнавать туннель это мешать не должно.
function lineNameByInterface(snapshot) {
  const out = new Map()
  const tunnels = Array.isArray(snapshot?.tunnels) ? snapshot.tunnels : []
  for (const t of tunnels) {
    // Поле называется iface -- как в снимке роутера; interface в JS ключевое
    // слово, и в проекции его нет.
    const iface = (t.iface || '').trim().toLowerCase()
    const name = (t.name || t.id || '').trim()
    if (iface && name) out.set(iface, name)
  }
  return out
}

// Заголовок группы правил -- имя VPN-ТУННЕЛЯ, через который они идут.
//
// Раньше здесь стояло имя интерфейса («OpkgTun10»): системное имя, которого
// человек нигде не видел. В приложении VPN-туннель зовётся своим именем, и
// раскладка «что куда ходит» обязана говорить тем же словарём.
//
// Незнакомая привязка остаётся собой: выдумать ей имя нечем, а молчать хуже.
function bindLabel(bind, byName) {
  const policy = /^policy:(.+)$/.exec(bind)
  // Привязка через набор правил роутера: человеку он известен как набор, а
  // не как «политика» -- словарь движка маршрутизации.
  if (policy) return `Общий набор «${policy[1]}»`
  const name = byName?.get(String(bind).trim().toLowerCase())
  return name || bind
}

// Движок правила приезжает идентификатором ("hydraroute"). Показываем его тем
// же именем, что и на вкладке роутера; всё незнакомое -- эхом, а не молчанием.
export function ruleBackendLabel(backend) {
  return backend === 'hydraroute' ? HR_NEO : backend
}

// Бейдж основного маршрута. default_route -- настройка, а не факт: на живом
// роутере она стоит у всех трёх туннелей, из которых работает один. Зелёная
// пилюля на выключенном туннеле утверждала бы, что трафик идёт через него.
export function defaultRouteBadge(row) {
  if (!row?.defaultRoute) return null
  // Проверка главнее (A1.1): поднят на роутере, но не отвечает -- не «выключен».
  if (row.checkFailed) return { tone: 'muted', text: 'назначен основным, но не отвечает' }
  if (row.live === 'down') return { tone: 'muted', text: row.switchedOff === false ? 'назначен основным, но не отвечает' : 'назначен основным, но выключен' }
  if (row.live === 'unknown' || row.checkStale || row.checkUnverified) return { tone: 'muted', text: 'назначен основным' }
  return { tone: 'ok', text: 'основной маршрут' }
}

// Движок обхода блокировок и одна из политик роутера зовутся почти одинаково
// -- "HydraRoute". В строке "2 правила (2 через HydraRoute)" под политикой RU
// это читалось как "правила RU уходят в политику HydraRoute", то есть прямо
// наоборот. Поэтому движок здесь зовётся полным именем -- "HydraRoute Neo":
// «Neo» отличает его от политики, а сокращение «HR Neo» человеку не говорило
// ничего. Пояснение «движок умной раздельной маршрутизации» ставится там,
// где движок назван в предложении; в счётчиках и подписях -- только имя.
const HR_NEO = 'HydraRoute Neo'

// Строка под туннелем. Правило одно: одно и то же число не повторяется.
// Было "26 правил ведут сюда · 26 из них через политику · 26 через
// HydraRoute" -- три одинаковых числа, из которых знание несёт первое.
// Строка под VPN-туннелем. Механизм («через политику», «через HydraRoute Neo») и цепочка --
// словарь движка маршрутизации: он уехал в «Подробности», а здесь остаётся
// то, что человек понимает без объяснений, -- сколько всего через него идёт.
export function tunnelRuleSummary(row) {
  const total = row?.total ?? 0
  if (total === 0) return 'через него пока ничего не идёт'
  // Глагол согласуется с последней цифрой, а не с самим числом: «31 правило
  // идёт», но «5 правил идут».
  const d10 = total % 10
  const d100 = total % 100
  const one = d10 === 1 && d100 !== 11
  return `${rulesCount(total)} ${one ? 'идёт' : 'идут'} через него`
}

// Строка под политикой -- то же правило про повтор числа и то же имя движка.
export function policyRuleSummary(row) {
  const rules = row?.rules ?? 0
  if (rules === 0) return 'правил нет'
  const hrNeo = row.hrNeo ?? 0
  const count = rulesCount(rules)
  return hrNeo > 0 && hrNeo < rules ? `${count} · ${hrNeo} через ${HR_NEO}` : count
}

// Что показывать в списке "Туннели в маршрутизации". Снимок несёт не только
// туннели: из каталога маршрутизации NDMS в него попадают WAN и системные
// интерфейсы (Wi-Fi клиент, Ethernet, серверный Wireguard) -- они нужны
// будущему переносу правил как мишени, но в списке туннелей это пять пустых
// строк подряд, и заголовок раздела на них врёт. Показываем свои туннели и
// всё, на чём реально висят правила: скрыть строку с правилами значило бы
// спрятать часть раскладки.
export function visibleTunnelRows(rows) {
  return (rows ?? []).filter((r) => r.type === 'managed' || r.total > 0)
}

// Что можно сделать главным в политике, которая сейчас ведёт в этот туннель.
// Только звенья, уже состоящие в цепочке: добавить в политику новый интерфейс
// -- другая операция, она меняет не порядок, а список того, чем политика
// может подхватиться, и относится к мастеру замены конфига.
//
// live едет вместе со звеном не для красоты: сделать главным выключённый
// туннель можно (порядок сменится), но трафик пойдёт через него не раньше,
// чем он поднимется, и экран обязан сказать это ДО нажатия.
export function promoteTargets(snapshot, activeTunnelID) {
  if (!snapshot?.policy_model || !activeTunnelID) return []
  const tunnels = Array.isArray(snapshot.tunnels) ? snapshot.tunnels : []
  const byID = new Map(tunnels.map((t) => [t.id, t]))
  const out = []
  for (const p of snapshot.policies ?? []) {
    if (p.active_tunnel_id !== activeTunnelID) continue
    const expectedChain = (p.interfaces ?? []).map((it) => it.tunnel_id ?? '')
    for (const link of p.interfaces ?? []) {
      // Звено без tunnel_id -- это провайдер или мост, а не наш туннель:
      // route_policy_promote адресует звено именно туннелем, и назвать
      // такое звено ему нечем.
      if (!link.tunnel_id || link.tunnel_id === activeTunnelID) continue
      const t = byID.get(link.tunnel_id)
      out.push({
        policyName: p.name,
        tunnelID: link.tunnel_id,
        tunnelName: t?.name || link.name || link.tunnel_id,
        expectedChain,
        live: t ? tunnelLive(t) : 'unknown',
        checkFailed: Boolean(t?.check_failed),
        switchedOff: t ? tunnelSwitchedOff(t) : false,
        checkUnverified: Boolean(t?.check_unverified),
        checkStale: Boolean(t?.verdict_stale),
      })
    }
  }
  return out
}

// Куда можно перенести правила. Только свои туннели: WAN и системные
// интерфейсы тоже принимают правила, но перенос в них -- это "пустить мимо
// VPN", и предлагать такое в одном списке с туннелями значит спрятать
// последствие за одинаковой строкой.
export function rebindTargets(rows, srcTunnelID = '') {
  return (rows ?? []).filter((r) => r.type === 'managed' && r.id !== srcTunnelID)
}

// Можно ли предлагать «Перенести всё» у этого туннеля.
//
// Только там, где у туннеля есть СВОИ правила: они привязаны к интерфейсу, и
// перенос делает ровно то, что обещает. Правила, приехавшие через политику,
// привязаны цепочкой самой политики -- их «переносят» сменой главного звена
// («Сделать главным»), а не этой кнопкой.
//
// Сверка с живым роутером (20.08.2026) показала, зачем это правило: агент
// тогда переписывал политические правила в привязку к интерфейсу, если
// исходный туннель помечен default_route (а на домашнем роутере им помечены
// все четыре) -- то есть «перенести правила» меняло саму модель
// маршрутизации. В агенте это починено, и теперь перенос такие правила
// пропускает: кнопка над ними была бы обещанием без действия.
export function canRebindTunnel(row) {
  if (!row || row.type !== 'managed') return false
  const own = (row.total ?? 0) - (row.policyRules ?? 0)
  return own > 0
}

// Правила без VPN-туннеля -- то, что снимок складывает в other (привязки к WAN
// и системным интерфейсам). Бот переносил их источником __other__; в приложении
// это строка «Напрямую (WAN)» в списке раскладки, с тем же переносом. Целью
// __other__ быть не может: агент не умеет переносить «в WAN» (сервер отвечает
// invalid_route_id), и rebindTargets её не предлагает -- строки нет в rows.
export const OTHER_SOURCE_ID = '__other__'
export const OTHER_SOURCE_NAME = 'Напрямую (WAN)'

export function otherSourceRow(snapshot) {
  const o = snapshot?.other ?? {}
  const total = (o.dns ?? 0) + (o.static ?? 0)
  if (total <= 0) return null
  return {
    id: OTHER_SOURCE_ID,
    name: OTHER_SOURCE_NAME,
    type: 'other',
    live: 'unknown',
    defaultRoute: false,
    total,
    policyRules: 0,
    hrNeo: o.hr_neo ?? 0,
  }
}

// Глагол согласуется с последней цифрой: «21 правило идёт», «4 правила идут».
function singular(n) {
  return n % 10 === 1 && n % 100 !== 11
}

export function otherSourceSummary(row) {
  const total = row?.total ?? 0
  return `${rulesCount(total)} ${singular(total) ? 'идёт' : 'идут'} мимо VPN-туннелей, напрямую через провайдера`
}

// Текст листа переноса. «Откат» бота был обратным переносом, который уносит и
// правила, уже стоявшие на цели, -- экран говорит это до нажатия и с числом.
// Считаются только СВОИ правила цели: правила общего набора перенос не трогает
// ни туда, ни обратно (canRebindTunnel).
export function rebindSheetText(src, dst) {
  const title = `Перенести всё в «${dst.name}»?`
  const policy = src?.id === OTHER_SOURCE_ID ? 0 : (src?.policyRules ?? 0)
  const n = (src?.total ?? 0) - policy
  if (src?.id === OTHER_SOURCE_ID) {
    return {
      title,
      body: `${rulesCount(n)} из «${OTHER_SOURCE_NAME}» ${singular(n) ? 'пойдёт' : 'пойдут'} через VPN-туннель «${dst.name}». Обратно в «${OTHER_SOURCE_NAME}» приложение правила не переносит.`,
    }
  }
  const moved = `${rulesCount(n)} ${singular(n) ? 'уедет' : 'уедут'} из «${src.name}» в «${dst.name}». ${
    policy > 0
      ? `Правила общего набора (${policy}) останутся — их переносит «Сделать главным».`
      : `В «${src.name}» не останется ничего.`
  }`
  const already = Math.max(0, (dst.total ?? 0) - (dst.policyRules ?? 0))
  const undo =
    already > 0
      ? `Отменить можно обратным переносом, но он заберёт и ${rulesCount(already)}, ${pluralRu(already, 'которое уже было', 'которые уже были', 'которые уже были')} на «${dst.name}».`
      : `Отменить можно обратным переносом с «${dst.name}».`
  return { title, body: `${moved} ${undo}` }
}

// Подзаголовок выбора цели: то, что реально уедет, и что останется.
export function rebindSubtitle(src) {
  if (src?.id === OTHER_SOURCE_ID) {
    return `Всё, что сейчас идёт напрямую через провайдера (${rulesCount(src.total)})`
  }
  const policy = src?.policyRules ?? 0
  const own = (src?.total ?? 0) - policy
  const tail = policy > 0 ? `; правила общего набора (${policy}) останутся` : ''
  return `Всё, что сейчас ведёт в «${src.name}» (${rulesCount(own)})${tail}`
}

// Имя VPN-туннеля по привязке правила (интерфейсу); незнакомое -- как есть.
export function bindTunnelName(snapshot, bind) {
  const key = String(bind ?? '').trim().toLowerCase()
  return lineNameByInterface(snapshot).get(key) || String(bind ?? '')
}

const TUNNEL_TYPE_LABELS = {
  singbox: 'sing-box',
  'sing-box': 'sing-box',
  'awgm-box': 'sing-box',
  vless: 'VLESS',
  vmess: 'VMess',
  trojan: 'Trojan',
  hysteria: 'Hysteria',
  hysteria2: 'Hysteria2',
  tuic: 'TUIC',
  shadowsocks: 'Shadowsocks',
  ss: 'Shadowsocks',
  xray: 'Xray',
  desync: 'Desync',
}

// Короткая подпись протокола для не-WireGuard туннелей (WG/AWG -- пусто).
export function tunnelTypeLabel(type) {
  const key = String(type ?? '').trim().toLowerCase()
  return TUNNEL_TYPE_LABELS[key] ?? ''
}
