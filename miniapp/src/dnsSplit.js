// Раздельный DNS: чистые функции раздела на экране «DNS». Проверка dns_split
// агента отвечает кодами (internal/agent/checks/dns_split.go), слова для
// владельца подбираются здесь — без технического жаргона.

import { agentAtLeast, agentVersionKnown } from './agentConfig.js'

// Имена зон так, как их пишет человек, а не роутер (punycode).
const ZONE_NAMES = {
  'xn--p1ai': 'рф',
  'xn--80adxhks': 'москва',
  'xn--d1acj3b': 'дети',
  'xn--p1acf': 'рус',
}

const PROVIDER_NAMES = {
  yandex: 'Яндекс',
  google: 'Google',
  cloudflare: 'Cloudflare',
  controld: 'Control D',
  quad9: 'Quad9',
  adguard: 'AdGuard',
  nextdns: 'NextDNS',
  custom: 'свой DNS-сервер',
}

// Порядок групп: поломка схемы первой -- человек видит её раньше нормы.
const GROUPS = [
  { key: 'other', tone: 'warn', lead: 'Отданы другому DNS-серверу, не Яндексу и не Google' },
  {
    key: 'mixed',
    tone: 'warn',
    lead: 'Поделены со сторонним DNS-сервером — часть запросов уйдёт на чужой сервер',
  },
  { key: 'yandex_doh', tone: 'warn', lead: 'Яндекс, но не тем способом, что в эталоне' },
  { key: 'none', tone: 'warn', lead: 'Без отдельного правила — уходят на общие DNS-серверы' },
  { key: 'unknown', tone: 'muted', lead: 'Неизвестно — роутер не отдал свои настройки' },
  { key: 'google', tone: 'ok', lead: 'Google, защищённое соединение' },
  { key: 'yandex_dot', tone: 'ok', lead: 'Яндекс, защищённое соединение' },
  { key: 'yandex_google', tone: 'ok', lead: 'Яндекс и Google, защищённое соединение' },
]

function zoneName(zone) {
  return `.${ZONE_NAMES[zone] ?? zone}`
}

function formatProviders(list) {
  const names = []
  for (const id of list ?? []) {
    const label = PROVIDER_NAMES[id] ?? id
    if (label && !names.includes(label)) names.push(label)
  }
  if (names.length === 0) return ''
  if (names.length === 1) return names[0]
  if (names.length === 2) return `${names[0]} и ${names[1]}`
  return `${names.slice(0, -1).join(', ')} и ${names[names.length - 1]}`
}

function sitesWord(n) {
  const m10 = n % 10
  const m100 = n % 100
  if (m10 === 1 && m100 !== 11) return 'сайт'
  if (m10 >= 2 && m10 <= 4 && (m100 < 12 || m100 > 14)) return 'сайта'
  return 'сайтов'
}

function routeLine(d) {
  switch (d.route) {
    case 'direct':
      return { text: 'Запросы к Яндексу, по правилам роутера, идут напрямую, мимо VPN-туннеля.', tone: 'ok' }
    case 'tunnel':
      return {
        text: `Запросы к Яндексу идут через VPN-туннель «${d.route_tunnel || 'без имени'}» — Яндекс видит заграничный адрес и может отдавать адреса сайтов не для России.`,
        tone: 'warn',
      }
    case 'mixed':
      return { text: 'Правила роутера ведут запросы к Яндексу в разные места.', tone: 'warn' }
    default:
      return { text: 'Не удалось узнать, как идут запросы к Яндексу.', tone: 'muted' }
  }
}

function engineView(d) {
  switch (d.engine) {
    case 'hrdns':
      return d.hrdns_running === false
        ? {
            key: 'hrdns',
            running: false,
            label: 'HydraRoute DNS · не запущен',
            tone: 'danger',
            note: 'Служба HydraRoute DNS включена на роутере, но сейчас не запущена — имена сайтов могут не открываться.',
          }
        : {
            key: 'hrdns',
            running: true,
            label: 'HydraRoute DNS · работает',
            tone: 'ok',
            note: 'DNS распределяется через HydraRoute DNS — изменения делаются в его панели HRweb.',
          }
    case 'override_other':
      return {
        key: 'override_other',
        running: true,
        label: 'Сторонний DNS в Entware',
        tone: 'muted',
        note: 'Встроенный DNS роутера отключён, имена сайтов обслуживает сторонняя служба в Entware.',
      }
    default:
      return { key: 'keenetic', running: true, label: 'Штатный DNS роутера', tone: 'ok', note: '' }
  }
}

function ruRouteSub(d) {
  switch (d.route) {
    case 'direct':
      return 'напрямую, мимо VPN'
    case 'tunnel':
      return `через VPN-туннель «${d.route_tunnel || 'без имени'}»`
    case 'mixed':
      return 'идёт по разным путям'
    default:
      return ''
  }
}

function foreignRouteSub(d) {
  switch (d.foreign_route) {
    case 'tunnel':
      return `через VPN-туннель «${d.foreign_route_tunnel || 'без имени'}»`
    case 'direct':
      return 'напрямую от роутера'
    case 'mixed':
      return 'идёт по разным путям'
    default:
      return ''
  }
}

function distributionView(d, rows) {
  const out = []

  // 1. Российские сайты
  const ruProvs = formatProviders(d.ru_providers)
  const hasWarnRU = rows.some((r) => r.tone === 'warn')
  const hasOnlyUnknownRU = rows.length > 0 && rows.every((r) => r.key === 'unknown')
  let ruValue = ruProvs
  if (!ruValue) {
    if (rows.some((r) => r.key === 'yandex_google')) ruValue = 'Яндекс и Google'
    else if (rows.some((r) => r.key === 'yandex_dot' || r.key === 'yandex_doh')) ruValue = 'Яндекс'
    else if (rows.some((r) => r.key === 'google')) ruValue = 'Google'
    else if (rows.some((r) => r.key === 'none')) ruValue = 'общий DNS роутера'
    else if (hasOnlyUnknownRU) ruValue = 'неизвестно'
    else ruValue = 'другой DNS-сервер'
  }
  let ruTone = 'ok'
  if (hasOnlyUnknownRU) ruTone = 'muted'
  else if (hasWarnRU || d.route === 'tunnel' || d.route === 'mixed') ruTone = 'warn'
  if (rows.length > 0 || ruProvs) {
    out.push({
      key: 'ru',
      title: 'Российские сайты',
      value: ruValue,
      sub: ruRouteSub(d) || undefined,
      tone: ruTone,
    })
  }

  // 2. Заграничные и остальные сайты (когда агент их прислал)
  if (d.foreign_verdict) {
    const fProvs = formatProviders(d.foreign_providers)
    let fValue = fProvs
    let fTone = 'ok'
    switch (d.foreign_verdict) {
      case 'cloudflare':
        fValue = fProvs || 'Cloudflare'
        break
      case 'custom':
        fValue = fProvs || 'Свой DNS-сервер'
        break
      case 'other':
        fValue = fProvs || 'Заграничный DNS'
        break
      case 'ru_resolver':
        fValue = fProvs ? `${fProvs} — для заграничных сайтов лучше нероссийский DNS` : 'Российский DNS-сервер'
        fTone = 'warn'
        break
      case 'plain_isp':
        fValue = 'Обычный DNS провайдера без шифрования'
        fTone = 'warn'
        break
      case 'none':
        fValue = 'Не настроен общий DNS-сервер'
        fTone = 'warn'
        break
      default:
        fValue = 'Неизвестно'
        fTone = 'muted'
        break
    }
    out.push({
      key: 'foreign',
      title: 'Заграничные и остальные сайты',
      value: fValue,
      sub: foreignRouteSub(d) || undefined,
      tone: fTone,
    })
  }

  // 3. VPN-туннели и отдельные группы HydraRoute DNS
  const vpnList = Array.isArray(d.vpn_dns) ? d.vpn_dns : []
  for (let i = 0; i < vpnList.length; i++) {
    const item = vpnList[i]
    if (!item || typeof item !== 'object') continue
    const provText = formatProviders(item.providers) || 'общий DNS'
    if (item.scope === 'group') {
      const countText = item.domains > 0 ? ` · ${item.domains} ${sitesWord(item.domains)}` : ''
      out.push({
        key: `group-${item.name || i}`,
        title: `Группа «${item.name || 'правила'}»${countText}`,
        value: provText,
        sub: item.iface ? `через интерфейс ${item.iface}` : undefined,
        tone: item.providers?.length ? 'ok' : 'warn',
      })
    } else if (item.iface) {
      out.push({
        key: `vpn-${item.iface}-${i}`,
        title: `Туннель ${item.iface}`,
        value: provText,
        sub: 'DNS, назначенный туннелем',
        tone: 'muted',
      })
    }
  }

  return out
}

// Агент, с которого проверка dns_split приходит в отчёте (cmd/agent/main.go
// подключил её в v0.31.0).
export const DNS_SPLIT_MIN_VERSION = 'v0.31.0'

export const DNS_SPLIT_TEXTS = {
  tooOld: 'Эта проверка появится после обновления агента на роутере.',
  notYet: 'Проверка ещё не пришла: она приходит с каждым отчётом роутера.',
  unknownAgent: 'Проверка ещё не пришла. Версию агента роутер не сообщил, поэтому сказать, дело в версии или во времени, нельзя.',
}

function missingNote(agentVersion) {
  if (!agentVersionKnown(agentVersion)) return DNS_SPLIT_TEXTS.unknownAgent
  return agentAtLeast(agentVersion, DNS_SPLIT_MIN_VERSION) ? DNS_SPLIT_TEXTS.notYet : DNS_SPLIT_TEXTS.tooOld
}

// dnsSplitView(checks, { silent }) -> { missing, note, engine, distribution, rows, route, resolves, foot }.
export function dnsSplitView(checks, { silent = false, agentVersion = '' } = {}) {
  const c = (checks ?? []).find((x) => x.check_name === 'dns_split')
  if (!c) {
    return {
      missing: true,
      note: missingNote(agentVersion),
      engine: null,
      distribution: [],
      rows: [],
      route: null,
      resolves: null,
      foot: [],
    }
  }
  const d = c.details ?? {}
  const zones = d.zones && typeof d.zones === 'object' ? d.zones : {}
  const byVerdict = new Map()
  for (const [zone, verdict] of Object.entries(zones)) {
    const key = GROUPS.some((g) => g.key === verdict) ? verdict : 'unknown'
    if (!byVerdict.has(key)) byVerdict.set(key, [])
    byVerdict.get(key).push(zoneName(zone))
  }
  const rows = GROUPS.filter((g) => byVerdict.has(g.key)).map((g) => {
    const list = byVerdict.get(g.key).join(', ')
    return { key: g.key, tone: g.tone, lead: g.lead, zones: list, text: `${g.lead}: ${list}` }
  })

  const resolves =
    d.resolves === 'fail'
      ? { text: 'Роутер не ответил на запрос имени сайта — сайты по имени могут не открываться.', tone: 'warn' }
      : null

  const foot = [
    silent
      ? 'Пока роутер молчит, это данные на момент последнего отчёта, а не на сейчас.'
      : 'Это вывод по настройкам роутера, а не замер трафика.',
    'Какой адрес видит сайт, решает маршрут до него — проверьте его в «Куда пойдёт сайт» во вкладке «Маршруты».',
  ]

  return {
    missing: false,
    note: '',
    engine: engineView(d),
    distribution: distributionView(d, rows),
    rows,
    route: routeLine(d),
    resolves,
    foot,
  }
}

const DNS_WARNING_TEXT = {
  dot_hostname_loop: {
    tone: 'warn',
    text: 'Адрес сервера имён указан доменным именем и может пытаться разрешиться сам через себя — добавьте серверы по IP-адресу.',
  },
  plain_udp_only: {
    tone: 'warn',
    text: 'Все серверы имён настроены без шифрования — переведите их на защищённый режим (эталонный DNS).',
  },
  single_ru_hostname_upstream: {
    tone: 'warn',
    text: 'Для русских сайтов указан только один сервер имён по доменному имени — добавьте второй запасной сервер по IP-адресу.',
  },
}

// dnsWarningsView collects user-facing warnings from dns, dns_ru, and dns_split checks.
export function dnsWarningsView(dnsCheck, ruCheck, splitCheck) {
  const out = []
  const seen = new Set()
  const add = (code, rawText = '', tone = 'warn') => {
    const key = String(code || rawText || '').trim()
    if (!key || seen.has(key)) return
    seen.add(key)
    const mapped = DNS_WARNING_TEXT[key]
    if (mapped) {
      out.push({ code: key, tone: mapped.tone, text: mapped.text })
      return
    }
    const text = String(rawText || key).trim()
    if (text) out.push({ code: key, tone, text })
  }
  for (const w of dnsCheck?.details?.dns_warnings ?? []) add(w)
  for (const w of ruCheck?.details?.dns_warnings ?? []) add(w)
  for (const w of splitCheck?.details?.hrdns_warnings ?? []) add(w, w)
  return out
}
