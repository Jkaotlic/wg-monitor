import { describe, it, expect } from 'vitest'
import {
  defaultDestination,
  routingVerdict,
  policyRows,
  tunnelRows,
  parseRouteSnapshot,
  tunnelLive,
  defaultRouteBadge,
  tunnelRuleSummary,
  policyRuleSummary,
  rulesByBind,
  ruleBackendLabel,
  visibleTunnelRows,
  promoteTargets,
  rebindTargets,
  canRebindTunnel,
  snapshotState,
  OTHER_SOURCE_ID,
  otherSourceRow,
  otherSourceSummary,
  rebindSheetText,
  rebindSubtitle,
  bindTunnelName,
} from '../src/routes.js'

// Форма снимка -- wire.RouteSnapshot (pkg/wire/routing.go): tunnels[],
// counts{}, policies[], rules[], singbox_router, warnings[].
describe('routingVerdict', () => {
  it('sing-box перебивает всё: раскладка HR-Neo не действует', () => {
    const v = routingVerdict({ singbox_router: { enabled: true }, tunnels: [] })
    expect(v.mode).toBe('unknown')
    // Механизм должен быть назван -- иначе оператор не поймёт, почему
    // раскладка ниже не отвечает на его вопрос.
    expect(`${v.title} ${v.detail}`).toMatch(/sing-box/i)
  })

  it('линия с default_route -- она несёт обход, но не «весь трафик»', () => {
    const v = routingVerdict({
      tunnels: [{ id: 'awg12', name: 'Amsterdam', iface: 'opkgtun12', status: 'running', default_route: true }],
      counts: { awg12: { dns: 2 } },
      rules: [
        { bind: 'OpkgTun12', name: 'Figma' },
        { bind: 'OpkgTun12', name: 'GitHub' },
      ],
    })
    expect(v.mode).toBe('vpn')
    expect(v.title).toMatch(/Amsterdam/)
    // Единого «весь трафик идёт туда-то» в этой системе не существует:
    // через линию идёт только прописанное, остальное -- напрямую. Экран,
    // обещающий общий ответ, врёт -- и расходится с главным, который про
    // это честен.
    const text = `${v.title} ${v.detail}`
    expect(text).not.toMatch(/Трафик идёт через/)
    expect(text).not.toMatch(/несёт основной маршрут/)
    // Вместо обещания -- счёт того, что реально идёт через линию. Число
    // обязано совпадать с тем, что написано в её собственной строке ниже:
    // два разных счётчика на одном экране человек читает как враньё.
    expect(text).toMatch(/2 правила/)
  })

  // Шапка и строка линии считают одно и то же. Раньше шапка брала длину
  // списка правил снимка (только явно названные), а строка линии -- полный
  // счёт вместе с теми, что приходят из общего набора политики. На экране
  // получалось «3 правила» сверху и «36 правил» строкой ниже.
  it('шапка считает то же, что и строка линии', () => {
    // Счёт линии приходит из counts снимка: явно названные правила плюс те,
    // что даёт политика. В списке ниже видны только первые.
    const snapshot = {
      tunnels: [{ id: 'awg12', name: 'Amsterdam', iface: 'opkgtun12', status: 'running', default_route: true }],
      counts: { awg12: { dns: 5, static: 1 } },
      rules: [{ id: '1', bind: 'opkgtun12', name: 'Figma' }],
    }
    const v = routingVerdict(snapshot)
    const row = tunnelRows(snapshot).find((r) => r.id === 'awg12')
    const shown = tunnelRuleSummary(row).match(/\d+/)?.[0]
    expect(`${v.title} ${v.detail}`).toContain(shown)
  })

  it('без default_route -- напрямую', () => {
    expect(routingVerdict({ tunnels: [{ id: 'awg12', name: 'Amsterdam' }] }).mode).toBe('direct')
  })

  it('несколько туннелей с default_route -- честное "неизвестно"', () => {
    // Каждый может лишь ЗАЯВЛЯТЬ, что он главный; угадывать нельзя.
    const v = routingVerdict({
      tunnels: [
        { id: 'awg10', name: 'A', default_route: true },
        { id: 'awg11', name: 'B', default_route: true },
      ],
    })
    expect(v.mode).toBe('unknown')
  })

  it('пустой снимок -- неизвестно, а не "напрямую"', () => {
    expect(routingVerdict({}).mode).toBe('unknown')
    expect(routingVerdict(null).mode).toBe('unknown')
  })

  it('снимок с предупреждениями помечается неполным', () => {
    const v = routingVerdict({
      tunnels: [{ id: 'a', default_route: true }],
      warnings: ['/api/routing/tunnels failed'],
    })
    expect(v.partial).toBe(true)
  })
})

describe('policyRows', () => {
  it('разворачивает политику в цепочку интерфейсов по приоритету', () => {
    const rows = policyRows({
      policies: [
        {
          name: 'HydraRoute',
          dns: 32,
          hr_neo: 32,
          interfaces: [{ bind: 'OpkgTun11' }, { bind: 'Wireguard1' }],
        },
      ],
    })
    expect(rows).toHaveLength(1)
    expect(rows[0].chain.map((i) => i.label)).toEqual(['OpkgTun11', 'Wireguard1'])
    expect(rows[0].rules).toBe(32)
  })

  it('политика без интерфейсов даёт пустую цепочку', () => {
    expect(policyRows({ policies: [{ name: 'RU', dns: 3 }] })[0].chain).toEqual([])
  })

  // Экран решает, рисовать ли "привязки нет" вместо списка звеньев, ровно по
  // chain.length -- отсутствие интерфейсов у политики должно оставаться
  // отличимым от одного недоступного интерфейса, иначе оба случая молча
  // схлопнутся в одну и ту же (неверную для одного из них) картинку.
  it('пустая цепочка отличима от цепочки с одним недоступным звеном', () => {
    const noInterfaces = policyRows({ policies: [{ name: 'RU', dns: 3 }] })[0]
    const oneUnavailable = policyRows({
      policies: [{ name: 'RU', dns: 3, interfaces: [{ bind: 'eth0', role: 'unavailable' }] }],
    })[0]
    expect(noInterfaces.chain).toHaveLength(0)
    expect(oneUnavailable.chain).toHaveLength(1)
  })

  it('снимок без политик даёт пустой список', () => {
    expect(policyRows({})).toEqual([])
    expect(policyRows(null)).toEqual([])
  })
})

const liveSnapshot = {
  policies: [
    {
      name: 'HydraRoute',
      dns: 26,
      hr_neo: 26,
      active_tunnel_id: 'awg11',
      via_vpn: true,
      interfaces: [
        { bind: 'OpkgTun11', name: 'awg3-work-via-ru1', role: 'active', available: true, tunnel_id: 'awg11', via_vpn: true },
        { bind: 'Wireguard0', name: 'NetherlandsKerkradeS24', role: 'unavailable', order: 1, tunnel_id: 'awg20' },
        { bind: 'OpkgTun10', name: 'awg3-main-work', role: 'unavailable', order: 2, tunnel_id: 'awg10' },
      ],
    },
    {
      name: 'RU',
      dns: 2,
      hr_neo: 2,
      interfaces: [{ bind: 'GigabitEthernet1', name: 'Подключение Ethernet', role: 'active', available: true }],
    },
  ],
}

describe('policyRows', () => {
  it('раскладывает цепочку по ролям, а не в одну строку', () => {
    const [hydra] = policyRows(liveSnapshot)
    expect(hydra.chain.map((i) => i.role)).toEqual(['active', 'unavailable', 'unavailable'])
    expect(hydra.chain[0].label).toBe('awg3-work-via-ru1')
    expect(hydra.rules).toBe(26)
  })

  it('помечает политику, которая выходит мимо VPN', () => {
    const [, ru] = policyRows(liveSnapshot)
    expect(ru.viaVPN).toBe(false)
    expect(ru.egress).toBe('мимо VPN')
  })

  it('не помечает политику, идущую через туннель', () => {
    const [hydra] = policyRows(liveSnapshot)
    expect(hydra.viaVPN).toBe(true)
    expect(hydra.egress).toBe('')
  })

  // policy_model обязателен и здесь: без него снимок мог собрать старый
  // агент, который роли расставляет по своей (другой) логике, и "нет
  // живого звена" стало бы догадкой. Бот гейтит эту пометку тем же флагом.
  it('говорит прямо, когда в цепочке нет живого звена', () => {
    const [dead] = policyRows({
      policy_model: true,
      policies: [{ name: 'Dead', dns: 1, interfaces: [{ bind: 'OpkgTun10', role: 'unavailable' }] }],
    })
    expect(dead.egress).toBe('нет доступного интерфейса')
  })

  // Старый агент присылает role на КАЖДОМ звене (старая ветка снимка
  // размечает роли по доступности туннелей), поэтому "нет активного звена"
  // на его данных -- такая же догадка, как и "мимо VPN". Прежняя версия
  // теста этого не показывала: её фикстура имела активное звено и проходила
  // бы даже с неверной проверкой.
  it('снимок старого агента не размечается догадками', () => {
    const withActive = policyRows({
      policies: [{ name: 'HydraRoute', dns: 7, interfaces: [{ bind: 'nwg1', name: 'amst', role: 'active', available: true }] }],
    })[0]
    expect(withActive.egress).toBe('')

    const noActive = policyRows({
      policies: [
        {
          name: 'HydraRoute',
          dns: 7,
          interfaces: [
            { bind: 'nwg1', name: 'amst', role: 'unavailable' },
            { bind: 'nwg0', name: 'fra', role: 'unavailable' },
          ],
        },
      ],
    })[0]
    // Бот на таких данных молчит (routePolicyEgressNote), мини-апп обязан
    // молчать так же -- иначе экраны расходятся на одном и том же снимке.
    expect(noActive.egress).toBe('')
  })

  // policy_model -- это факт, который агент знает о себе: он и решает,
  // читались ли политики. Вывести это из данных нельзя: у политики, чья
  // цепочка целиком уходит мимо VPN, нет ни одного tunnel_id, и роутер с
  // одной такой политикой прежняя эвристика принимала за старого агента,
  // теряя метку "мимо VPN".
  it('верит флагу policy_model, когда туннелей в политике нет вовсе', () => {
    const [ru] = policyRows({
      policy_model: true,
      policies: [
        {
          name: 'RU',
          dns: 2,
          interfaces: [
            { bind: 'GigabitEthernet1', name: 'Подключение Ethernet', role: 'active', available: true },
          ],
        },
      ],
    })
    expect(ru.egress).toBe('мимо VPN')
  })
})

// Правила, привязанные политикой, живут только в policies[] и в counts не
// попадают (иначе панель бота, складывающая оба источника, удвоила бы итог).
// Экран обязан свести их обратно -- к активному туннелю политики и ни к
// какому другому, ровно как routePolicyDNSByTunnelID в панели бота.
describe('tunnelRows', () => {
  it('приписывает правила политики её активному туннелю', () => {
    const rows = tunnelRows({
      policy_model: true,
      tunnels: [
        { id: 'awg11', name: 'work', iface: 'opkgtun11' },
        { id: 'awg10', name: 'main', iface: 'opkgtun10' },
      ],
      counts: {},
      policies: [
        {
          name: 'HydraRoute',
          dns: 26,
          hr_neo: 26,
          active_tunnel_id: 'awg11',
          via_vpn: true,
          interfaces: [
            { bind: 'OpkgTun11', role: 'active', available: true, tunnel_id: 'awg11', via_vpn: true },
            { bind: 'OpkgTun10', role: 'unavailable', tunnel_id: 'awg10' },
          ],
        },
      ],
    })
    const byID = Object.fromEntries(rows.map((r) => [r.id, r]))
    expect(byID.awg11.total).toBe(26)
    expect(byID.awg11.policyRules).toBe(26)
    // Резерв цепочки трафика не несёт: приписать ему те же 26 значило бы
    // посчитать их дважды -- ровно тот дефект, который убрал active_tunnel_id.
    expect(byID.awg10.total).toBe(0)
  })

  it('складывает собственные правила туннеля с правилами его политики', () => {
    const [row] = tunnelRows({
      policy_model: true,
      tunnels: [{ id: 'awg11', name: 'work', iface: 'opkgtun11' }],
      counts: { awg11: { dns: 3, static: 2, hr_neo: 1 } },
      policies: [{ name: 'HydraRoute', dns: 26, hr_neo: 26, active_tunnel_id: 'awg11', via_vpn: true }],
    })
    expect(row.total).toBe(31)
    expect(row.policyRules).toBe(26)
    expect(row.hrNeo).toBe(27)
  })

  it('политика мимо VPN не приписывается ни одному туннелю', () => {
    const rows = tunnelRows({
      policy_model: true,
      tunnels: [{ id: 'awg11', name: 'work', iface: 'opkgtun11' }],
      counts: {},
      policies: [
        {
          name: 'RU',
          dns: 2,
          interfaces: [{ bind: 'GigabitEthernet1', role: 'active', available: true }],
        },
      ],
    })
    expect(rows[0].total).toBe(0)
  })

  // На снимке старого агента active_tunnel_id нет. Бот в этом случае
  // сопоставляет звенья цепочки с туннелями по iface/имени -- мини-апп
  // повторяет ту же запасную раскладку, иначе на одних данных экраны
  // покажут разное.
  it('на снимке старого агента сопоставляет цепочку по iface и имени', () => {
    const rows = tunnelRows({
      tunnels: [
        { id: 'awg11', name: 'amst', iface: 'nwg1' },
        { id: 'awg12', name: 'fra', iface: 'nwg0' },
      ],
      counts: {},
      policies: [
        {
          name: 'HydraRoute',
          dns: 7,
          interfaces: [{ bind: 'nwg1' }, { bind: 'nwg0' }],
        },
      ],
    })
    const byID = Object.fromEntries(rows.map((r) => [r.id, r]))
    expect(byID.awg11.total).toBe(7)
    expect(byID.awg12.total).toBe(7)
  })

  it('без политик остаются только собственные счётчики туннеля', () => {
    const [row] = tunnelRows({
      tunnels: [{ id: 'awg11', name: 'work', iface: 'opkgtun11' }],
      counts: { awg11: { dns: 4, static: 1, hr_neo: 2 } },
    })
    expect(row.total).toBe(5)
    expect(row.policyRules).toBe(0)
    expect(row.hrNeo).toBe(2)
    expect(row.name).toBe('work')
  })

  it('пустой снимок даёт пустой список', () => {
    expect(tunnelRows(null)).toEqual([])
    expect(tunnelRows({})).toEqual([])
  })
})

describe('parseRouteSnapshot', () => {
  it('разбирает JSON из вывода команды', () => {
    const snap = parseRouteSnapshot(JSON.stringify({ tunnels: [{ id: 'awg1' }] }))
    expect(snap.tunnels).toHaveLength(1)
  })

  it('на мусоре возвращает null, а не половину снимка', () => {
    expect(parseRouteSnapshot('не json')).toBe(null)
    expect(parseRouteSnapshot('')).toBe(null)
    expect(parseRouteSnapshot(null)).toBe(null)
  })
})


// Три придирки к тексту таба «Маршруты», снятые с живого снимка домашнего
// роутера (26 правил через политику HydraRoute, три туннеля с
// default_route=true, из них работает один): одно и то же число не должно
// повторяться в строке трижды, движок HR Neo не должен зваться так же, как
// соседняя политика «HydraRoute», и зелёный бейдж «основной маршрут» не
// должен висеть на выключенном туннеле.
describe('tunnelLive', () => {
  // Словарь тот же, что у агента (routingStatusEnabled,
  // internal/agent/actions/route_targets.go:56). Вторая формула для той же
  // величины разошлась бы с первой.
  it('running/up/started/active -- туннель поднят', () => {
    for (const status of ['running', 'up', 'started', 'active', 'RUNNING']) {
      expect(tunnelLive({ status })).toBe('up')
    }
  })

  it('disabled -- туннель выключен', () => {
    expect(tunnelLive({ status: 'disabled' })).toBe('down')
    expect(tunnelLive({ status: 'stopped' })).toBe('down')
  })

  // enabled в снимке НЕ говорит о том, включён ли туннель: агент дожимает
  // его до true из каталога маршрутизации NDMS
  // (route_status.go:190, `Enabled || ep.Enabled`), чтобы выключенный
  // туннель оставался мишенью для переноса правил. Живой роутер отдаёт
  // awg10 как enabled:false/status:"disabled", а снимок -- enabled:true.
  // Судить о жизни туннеля можно только по status.
  it('не верит полю enabled -- судит по status', () => {
    expect(tunnelLive({ enabled: true, status: 'disabled' })).toBe('down')
  })

  it('пустой status -- неизвестно, а не "выключен"', () => {
    expect(tunnelLive({})).toBe('unknown')
    expect(tunnelLive({ status: '' })).toBe('unknown')
  })
})

describe('defaultRouteBadge', () => {
  it('туннель работает и несёт основной маршрут -- зелёный бейдж', () => {
    expect(defaultRouteBadge({ defaultRoute: true, live: 'up' })).toEqual({
      tone: 'ok',
      text: 'основной маршрут',
    })
  })

  // Главная придирка: выключенный туннель основной маршрут не несёт, чем бы
  // он ни был настроен, и зелёная пилюля на нём -- прямая неправда.
  it('выключенный туннель не получает зелёный бейдж', () => {
    const badge = defaultRouteBadge({ defaultRoute: true, live: 'down' })
    expect(badge.tone).toBe('muted')
    expect(badge.text).toBe('назначен основным, но выключен')
  })

  it('когда состояние неизвестно -- бейдж без утверждения о выключенности', () => {
    expect(defaultRouteBadge({ defaultRoute: true, live: 'unknown' })).toEqual({
      tone: 'muted',
      text: 'назначен основным',
    })
  })

  it('без default_route бейджа нет вовсе', () => {
    expect(defaultRouteBadge({ defaultRoute: false, live: 'up' })).toBe(null)
  })
})

describe('tunnelRuleSummary', () => {
  // Строка под линией отвечает на один вопрос: сколько через неё идёт.
  // Раскладка по механизмам («через политику», «через HR Neo») -- словарь
  // движка маршрутизации, и она уехала в «Подробности»: человек, который
  // открыл экран узнать, куда ходит его трафик, читает первое и спотыкается
  // о второе.
  it('говорит сколько идёт через линию, без механизмов', () => {
    expect(tunnelRuleSummary({ total: 26, policyRules: 26, hrNeo: 26 })).toBe('26 правил идут через него')
    expect(tunnelRuleSummary({ total: 31, policyRules: 26, hrNeo: 27 })).toBe('31 правило идёт через него')
  })

  it('склоняется по числу', () => {
    expect(tunnelRuleSummary({ total: 1, policyRules: 0, hrNeo: 0 })).toBe('1 правило идёт через него')
    expect(tunnelRuleSummary({ total: 2, policyRules: 0, hrNeo: 0 })).toBe('2 правила идут через него')
    expect(tunnelRuleSummary({ total: 5, policyRules: 0, hrNeo: 0 })).toBe('5 правил идут через него')
  })

  // Пустая линия -- тоже ответ, и молчать о ней нельзя: человек должен
  // видеть, что она заведена, но ничего не несёт.
  it('пустая линия говорит об этом прямо', () => {
    expect(tunnelRuleSummary({ total: 0, policyRules: 0, hrNeo: 0 })).toBe('через него пока ничего не идёт')
  })
})

describe('policyRuleSummary', () => {
  // Вторая придирка: под политикой RU стояло "2 правил (2 через
  // HydraRoute)" -- и число повторено, и движок назван именем соседней
  // политики, будто правила RU уходят в политику HydraRoute.
  it('политика, где все правила -- HR Neo, не поминает движок вовсе', () => {
    expect(policyRuleSummary({ rules: 2, hrNeo: 2 })).toBe('2 правила')
    expect(policyRuleSummary({ rules: 26, hrNeo: 26 })).toBe('26 правил')
  })

  it('называет движок, только когда он покрывает часть правил', () => {
    expect(policyRuleSummary({ rules: 10, hrNeo: 4 })).toBe('10 правил · 4 через HydraRoute Neo')
  })

  it('политика без правил', () => {
    expect(policyRuleSummary({ rules: 0, hrNeo: 0 })).toBe('правил нет')
  })
})

describe('routingVerdict и выключенные туннели', () => {
  // На домашнем роутере default_route=true стоит у всех трёх туннелей, но
  // работает один. Старый вердикт объявлял главный туннель неизвестным,
  // хотя выключенный туннель претендентом быть не может.
  it('выключенные претенденты не делают главный туннель неизвестным', () => {
    const v = routingVerdict({
      tunnels: [
        { id: 'awg10', name: 'main', default_route: true, status: 'disabled' },
        { id: 'awg11', name: 'work', default_route: true, status: 'running' },
        { id: 'awg20', name: 'nl', default_route: true, status: 'disabled' },
      ],
    })
    expect(v.mode).toBe('vpn')
    expect(v.title).toContain('work')
  })

  it('спорят только работающие туннели', () => {
    const v = routingVerdict({
      tunnels: [
        { id: 'awg10', name: 'main', default_route: true, status: 'running' },
        { id: 'awg11', name: 'work', default_route: true, status: 'running' },
        { id: 'awg20', name: 'nl', default_route: true, status: 'disabled' },
      ],
    })
    expect(v.mode).toBe('unknown')
    expect(v.detail).toContain('main')
    expect(v.detail).toContain('work')
    expect(v.detail).not.toContain('nl')
  })

  it('все претенденты выключены -- трафик идёт напрямую, и экран говорит почему', () => {
    const v = routingVerdict({
      tunnels: [{ id: 'awg10', name: 'main', default_route: true, status: 'disabled' }],
    })
    expect(v.mode).toBe('direct')
    expect(v.detail).toContain('main')
    expect(v.detail).toContain('выключен')
  })

  // Снимок агента, который status не присылал, судить о выключенности не
  // даёт -- и вердикт на нём остаётся прежним.
  it('снимок без status ведёт себя как раньше', () => {
    const v = routingVerdict({
      tunnels: [
        { id: 'awg10', name: 'main', default_route: true },
        { id: 'awg11', name: 'work', default_route: true },
      ],
    })
    expect(v.mode).toBe('unknown')
    expect(v.detail).toContain('main')
    expect(v.detail).toContain('work')
  })
})

describe('tunnelRows -- состояние туннеля', () => {
  it('строка несёт состояние туннеля, а не только его настройку', () => {
    const rows = tunnelRows({
      tunnels: [
        { id: 'awg10', name: 'main', default_route: true, enabled: true, status: 'disabled' },
        { id: 'awg11', name: 'work', default_route: true, enabled: true, status: 'running' },
      ],
      counts: {},
    })
    const byID = Object.fromEntries(rows.map((r) => [r.id, r]))
    expect(byID.awg10.live).toBe('down')
    expect(byID.awg11.live).toBe('up')
  })
})

describe('подписи в списке правил', () => {
  // Заголовок группы приезжает из снимка как "policy:HydraRoute" -- это
  // системный идентификатор, а не текст для человека, и на экране он до сих
  // пор стоял как есть.
  it('группа правил политики подписана словами, а не идентификатором', () => {
    const groups = rulesByBind({
      rules: [
        { id: '1', bind: 'policy:HydraRoute' },
        { id: '2', bind: 'opkgtun11' },
        { id: '3' },
      ],
    })
    const byBind = Object.fromEntries(groups.map((g) => [g.bind, g.label]))
    expect(byBind['policy:HydraRoute']).toBe('Общий набор «HydraRoute»')
    // Имя интерфейса -- уже имя, его выдумывать не надо.
    expect(byBind['opkgtun11']).toBe('opkgtun11')
    expect(byBind['без привязки']).toBe('без привязки')
  })

  // Заголовком группы стояло имя интерфейса -- «OpkgTun10», «opkgtun11».
  // Человек его нигде не видел: в приложении линия зовётся своим именем, и
  // раскладка «что куда ходит» обязана говорить тем же словарём.
  it('группа правил подписана именем линии, а не интерфейса', () => {
    const groups = rulesByBind({
      tunnels: [
        { id: 'awg12', name: 'Амстердам', iface: 'opkgtun12' },
        { id: 'awg10', name: 'Франкфурт', iface: 'opkgtun10' },
      ],
      rules: [
        { id: '1', bind: 'opkgtun12', name: 'Figma' },
        { id: '2', bind: 'OpkgTun10', name: 'офисная сеть' },
      ],
    })
    const labels = groups.map((g) => g.label)
    expect(labels).toContain('Амстердам')
    // Регистр интерфейса из снимка приходит как попало -- узнавать линию это
    // мешать не должно.
    expect(labels).toContain('Франкфурт')
    expect(labels.join(' ')).not.toMatch(/opkgtun/i)
  })

  // Линия, которой в снимке нет, остаётся собой: выдумывать ей имя нечем,
  // и молчать тоже нельзя.
  it('незнакомая привязка показывается как есть', () => {
    const groups = rulesByBind({
      tunnels: [],
      rules: [{ id: '1', bind: 'opkgtun99', name: 'что-то' }],
    })
    expect(groups[0].label).toBe('opkgtun99')
  })

  // Строка под линией говорила «36 правил, из них 32 через политику · 28
  // через HR Neo». Механизм и цепочка -- словарь движка: они уехали в
  // «Подробности», а здесь остаётся то, что человек понимает без объяснений.
  it('строка линии считает правила без механизмов', () => {
    const text = tunnelRuleSummary({ total: 36, policyRules: 32, hrNeo: 28 })
    expect(text).toMatch(/36/)
    expect(text).not.toMatch(/политик/i)
    expect(text).not.toMatch(/HydraRoute|HR Neo/i)
    // Словарь приложения: VPN-туннель не зовётся «линией».
    expect(text).not.toMatch(/лини/i)
  })

  it('движок правила называется HydraRoute Neo, а не hydraroute', () => {
    expect(ruleBackendLabel('hydraroute')).toBe('HydraRoute Neo')
    // Незнакомый движок эхом, а не проглочен -- то же правило честности,
    // что у checkLabel в labels.js.
    expect(ruleBackendLabel('ndms')).toBe('ndms')
    expect(ruleBackendLabel('')).toBe('')
  })
})

describe('visibleTunnelRows', () => {
  // В снимке живого роутера три своих туннеля и пять записей WAN/system из
  // каталога NDMS. Раздел зовётся "Туннели в маршрутизации", а показывал в
  // том числе "Wi-Fi клиент 2.4 ГГц" и "Подключение Ethernet" -- пустыми
  // строками "правил на него нет".
  it('оставляет свои туннели и прячет пустые WAN/system-записи', () => {
    const rows = visibleTunnelRows([
      { id: 'awg11', type: 'managed', total: 26 },
      { id: 'awg10', type: 'managed', total: 0 },
      { id: 'eth3', type: 'wan', total: 0 },
      { id: 'Wireguard4', type: 'system', total: 0 },
    ])
    expect(rows.map((r) => r.id)).toEqual(['awg11', 'awg10'])
  })

  // Скрыть строку, на которой висят правила, значило бы спрятать часть
  // раскладки -- этого не делаем даже ради опрятного списка.
  it('WAN-запись с правилами остаётся видимой', () => {
    const rows = visibleTunnelRows([{ id: 'eth3', type: 'wan', total: 3 }])
    expect(rows.map((r) => r.id)).toEqual(['eth3'])
  })

  it('пустой список переживает', () => {
    expect(visibleTunnelRows([])).toEqual([])
    expect(visibleTunnelRows(undefined)).toEqual([])
  })
})

// Куда уходит трафик, не заявленный ни одним правилом. Это вторая половина
// модели оператора ("в туннель только названное, ОСТАЛЬНОЕ напрямую"), и на
// экране её не было вовсе.
describe('defaultDestination', () => {
  // Авторитетный ответ приходит из снимка (default_egress, он же
  // settings.download.routeTag) и перебивает любые флаги: на живом роутере
  // default_route стоит у ВСЕХ трёх туннелей, пока трафик уходит напрямую.
  // Считать умолчание по флагам -- значит утверждать обратное правде.
  it('верит полю снимка, а не флагам туннелей', () => {
    const d = defaultDestination({
      default_egress: 'direct',
      tunnels: [
        { id: 'awg10', name: 'main', default_route: true, status: 'running' },
        { id: 'awg11', name: 'work', default_route: true, status: 'running' },
      ],
    })
    expect(d.mode).toBe('direct')
    expect(d.text).toBe('Всё, что не названо ниже, идёт напрямую через провайдера.')
  })

  it('названный туннель называется по имени, а не по идентификатору', () => {
    const d = defaultDestination({
      default_egress: 'awg11',
      tunnels: [{ id: 'awg11', name: 'work', default_route: false, status: 'running' }],
    })
    expect(d.mode).toBe('vpn')
    expect(d.text).toBe('Всё, что не названо ниже, идёт через «work».')
  })

  // Снимок старого агента поля не несёт. Замолчать на нём было бы хуже, чем
  // сказать по тому, что есть, -- остаётся прежняя догадка по флагам.
  it('без поля остаётся догадка по живым флагам', () => {
    const d = defaultDestination({
      tunnels: [{ id: 'awg11', name: 'work', default_route: true, status: 'running' }],
    })
    expect(d.mode).toBe('vpn')
    expect(d.text).toContain('work')
  })

  it('без поля и без живых претендентов -- напрямую', () => {
    const d = defaultDestination({
      tunnels: [{ id: 'awg10', name: 'main', default_route: true, status: 'disabled' }],
    })
    expect(d.mode).toBe('direct')
  })

  it('спорят несколько живых -- честное "не видно"', () => {
    const d = defaultDestination({
      tunnels: [
        { id: 'awg11', name: 'work', default_route: true, status: 'running' },
        { id: 'awg12', name: 'spare', default_route: true, status: 'running' },
      ],
    })
    expect(d.mode).toBe('unknown')
  })
})

// Задача 7 плана управления маршрутами: смена главного туннеля политики.
describe('promoteTargets', () => {
  const SNAP = {
    policy_model: true,
    tunnels: [
      { id: 'awg11', name: 'work', type: 'managed', status: 'running' },
      { id: 'awg10', name: 'main', type: 'managed', status: 'disabled' },
    ],
    policies: [{
      name: 'HydraRoute',
      active_tunnel_id: 'awg11',
      interfaces: [
        { bind: 'OpkgTun11', name: 'work', role: 'active', tunnel_id: 'awg11' },
        { bind: 'OpkgTun10', name: 'main', role: 'unavailable', tunnel_id: 'awg10' },
      ],
    }],
  }

  // Главным можно сделать только то, что УЖЕ в цепочке: добавление нового
  // интерфейса -- другая операция с другим радиусом поражения.
  it('предлагает звенья цепочки, кроме уже активного', () => {
    expect(promoteTargets(SNAP, 'awg11')).toEqual([
      { policyName: 'HydraRoute', tunnelID: 'awg10', tunnelName: 'main', expectedChain: ['awg11', 'awg10'], live: 'down', checkFailed: false, checkStale: false, checkUnverified: false, switchedOff: true },
    ])
  })

  it('сохраняет нетуннельные звенья пустыми строками в expectedChain', () => {
    const snap = {
      policy_model: true,
      tunnels: SNAP.tunnels,
      policies: [{
        name: 'HydraRoute',
        active_tunnel_id: 'awg11',
        interfaces: [
          { bind: 'OpkgTun11', name: 'work', role: 'active', tunnel_id: 'awg11' },
          { bind: 'ISP', name: 'ISP', role: 'fallback' },
          { bind: 'OpkgTun10', name: 'main', role: 'unavailable', tunnel_id: 'awg10' },
        ],
      }],
    }
    expect(promoteTargets(snap, 'awg11')[0].expectedChain).toEqual(['awg11', '', 'awg10'])
  })

  // Снимок старого агента политик не читает, и кнопку рисовать не на чем.
  it('без модели политик не предлагает ничего', () => {
    expect(promoteTargets({ ...SNAP, policy_model: false, policies: [] }, 'awg11')).toEqual([])
  })

  // Туннель, который не несёт ни одной политики, -- не точка для смены
  // главного: менять там нечего.
  it('для туннеля без своей политики список пуст', () => {
    expect(promoteTargets(SNAP, 'awg10')).toEqual([])
  })

  // Звено мимо VPN (провайдер) тоннелем не является, и сделать его главным
  // этим действием нельзя -- у него нет tunnel_id.
  it('звенья без tunnel_id пропускаются', () => {
    const snap = {
      ...SNAP,
      policies: [{
        name: 'RU',
        active_tunnel_id: 'awg11',
        interfaces: [
          { bind: 'OpkgTun11', name: 'work', role: 'active', tunnel_id: 'awg11' },
          { bind: 'GigabitEthernet1', name: 'Провайдер', role: 'fallback' },
        ],
      }],
    }
    expect(promoteTargets(snap, 'awg11')).toEqual([])
  })
})

describe('rebindTargets', () => {
  const ROWS = [
    { id: 'awg11', name: 'work', type: 'managed', total: 26 },
    { id: 'awg10', name: 'main', type: 'managed', total: 0 },
    { id: 'eth3', name: 'Провайдер', type: 'wan', total: 2 },
  ]

  // Перенести правила можно только в свой туннель: WAN и системные
  // интерфейсы -- это "мимо VPN", и предлагать их как цель переноса значит
  // предлагать выключить защиту, не сказав об этом.
  it('целями переноса бывают только свои туннели, кроме исходного', () => {
    expect(rebindTargets(ROWS, 'awg11')).toEqual([{ id: 'awg10', name: 'main', type: 'managed', total: 0 }])
  })

  it('без исходного туннеля отдаёт все свои туннели', () => {
    expect(rebindTargets(ROWS, '').map((r) => r.id)).toEqual(['awg11', 'awg10'])
  })
})

// Найдено при сверке с живым роутером 20.08.2026: «Перенести всё» опирается
// на route_rebind, а тот на роутере с моделью политик переписывает ПОЛИТИЧЕСКИЕ
// правила в привязку к интерфейсу (ветка «src -- туннель с default_route» в
// rebindHRNeoPolicyInterfaces). То есть кнопка меняла бы саму модель
// маршрутизации, обещая «перенести правила».
//
// Пока это не исправлено в агенте, кнопка предлагается только там, где
// переносить действительно есть что своего: у туннеля есть собственные
// правила, а не только приехавшие через политику.
describe('canRebindTunnel', () => {
  it('туннель со своими правилами переносить можно', () => {
    expect(canRebindTunnel({ type: 'managed', total: 5, policyRules: 2 })).toBe(true)
  })

  it('туннель, у которого все правила из политики, -- нельзя', () => {
    expect(canRebindTunnel({ type: 'managed', total: 26, policyRules: 26 })).toBe(false)
  })

  it('пустой туннель переносить нечем', () => {
    expect(canRebindTunnel({ type: 'managed', total: 0, policyRules: 0 })).toBe(false)
  })

  it('чужой интерфейс (WAN) не наш туннель', () => {
    expect(canRebindTunnel({ type: 'wan', total: 4, policyRules: 0 })).toBe(false)
  })
})

// Экран туннелей на снимок, который не разобрался, не говорил ничего: ответ
// «ок» пришёл, разбор молча вернул null, и человек видел пустоту вместо
// строчки о том, что случилось. Пустой экран -- худший вид ответа: он
// одинаково выглядит и когда туннелей нет, и когда их не смогли прочитать.
describe('snapshotState', () => {
  it('снимок разобран -- показываем данные', () => {
    expect(snapshotState({ snapshot: { tunnels: [] } })).toBe('ready')
  })

  it('пока ждём ответ -- ожидание, даже если ответа ещё нет', () => {
    expect(snapshotState({ busy: true })).toBe('loading')
  })

  it('сеть или дедлайн -- ошибка', () => {
    expect(snapshotState({ error: 'дедлайн вышел' })).toBe('error')
  })

  it('роутер ответил отказом -- отказ, а не «не разобрали»', () => {
    expect(snapshotState({ result: { status: 'err', output: 'no such action' } })).toBe('refused')
  })

  it('ответ «ок», а снимка нет -- честно называем это неразобранным', () => {
    expect(snapshotState({ result: { status: 'ok', output: 'какой-то текст' } })).toBe('unreadable')
  })

  it('ничего ещё не спрашивали', () => {
    expect(snapshotState({})).toBe('idle')
  })
})

// Цикл 4: перенос из «Напрямую (WAN)» и честный текст об обратном переносе.
describe('источник «Напрямую (WAN)»', () => {
  it('строка есть, только когда в снимке есть правила без VPN-туннеля', () => {
    expect(otherSourceRow({ other: { dns: 3, static: 1, hr_neo: 2 } })).toEqual({
      id: OTHER_SOURCE_ID,
      name: 'Напрямую (WAN)',
      type: 'other',
      live: 'unknown',
      defaultRoute: false,
      total: 4,
      policyRules: 0,
      hrNeo: 2,
    })
    expect(OTHER_SOURCE_ID).toBe('__other__')
    expect(otherSourceRow({ other: { dns: 0, static: 0 } })).toBe(null)
    expect(otherSourceRow({})).toBe(null)
    expect(otherSourceRow(null)).toBe(null)
  })

  it('подпись согласует глагол с числом', () => {
    expect(otherSourceSummary({ total: 4 })).toBe('4 правила идут мимо VPN-туннелей, напрямую через провайдера')
    expect(otherSourceSummary({ total: 21 })).toBe('21 правило идёт мимо VPN-туннелей, напрямую через провайдера')
  })
})

describe('rebindSheetText', () => {
  const src = { id: 'nwg1', name: 'amsterdam', total: 3, policyRules: 0 }

  it('из «Напрямую (WAN)» -- обратного переноса нет, так и сказано', () => {
    const other = otherSourceRow({ other: { dns: 3, static: 1 } })
    expect(rebindSheetText(other, { id: 'nwg2', name: 'spare', total: 0, policyRules: 0 })).toEqual({
      title: 'Перенести всё в «spare»?',
      body: '4 правила из «Напрямую (WAN)» пойдут через VPN-туннель «spare». Обратно в «Напрямую (WAN)» приложение правила не переносит.',
    })
  })

  it('цель пустая -- отменить можно обратным переносом', () => {
    expect(rebindSheetText(src, { id: 'nwg2', name: 'spare', total: 0, policyRules: 0 }).body).toBe(
      '3 правила уедут из «amsterdam» в «spare». В «amsterdam» не останется ничего. Отменить можно обратным переносом с «spare».',
    )
  })

  it('на цели уже есть свои правила -- обратный перенос заберёт и их, с числом', () => {
    expect(rebindSheetText(src, { id: 'nwg3', name: 'old-home', total: 2, policyRules: 0 }).body).toBe(
      '3 правила уедут из «amsterdam» в «old-home». В «amsterdam» не останется ничего. Отменить можно обратным переносом, но он заберёт и 2 правила, которые уже были на «old-home».',
    )
    expect(rebindSheetText({ ...src, total: 1 }, { id: 'nwg3', name: 'x', total: 6, policyRules: 5 }).body).toBe(
      '1 правило уедет из «amsterdam» в «x». В «amsterdam» не останется ничего. Отменить можно обратным переносом, но он заберёт и 1 правило, которое уже было на «x».',
    )
  })

  it('правила общего набора на цели обратный перенос не трогает -- их не считаем', () => {
    expect(rebindSheetText(src, { id: 'nwg3', name: 'x', total: 5, policyRules: 5 }).body).toMatch(/Отменить можно обратным переносом с «x»\.$/)
  })
})

describe('rebindSheetText -- MINI-03: правила общего набора остаются', () => {
  it('считает только свои правила и не обещает «не останется ничего»', () => {
    const src = { id: 'nwg1', name: 'amsterdam', total: 5, policyRules: 2 }
    const body = rebindSheetText(src, { id: 'nwg2', name: 'spare', total: 0, policyRules: 0 }).body
    expect(body).toBe(
      '3 правила уедут из «amsterdam» в «spare». Правила общего набора (2) останутся — их переносит «Сделать главным». Отменить можно обратным переносом с «spare».',
    )
    expect(body).not.toMatch(/не останется ничего/)
  })

  it('подзаголовок выбора цели считает свои правила и говорит про оставшиеся', () => {
    expect(rebindSubtitle({ id: 'nwg1', name: 'amsterdam', total: 5, policyRules: 2 })).toBe(
      'Всё, что сейчас ведёт в «amsterdam» (3 правила); правила общего набора (2) останутся',
    )
    expect(rebindSubtitle({ id: 'nwg1', name: 'amsterdam', total: 3, policyRules: 0 })).toBe(
      'Всё, что сейчас ведёт в «amsterdam» (3 правила)',
    )
  })
})

describe('bindTunnelName', () => {
  it('интерфейс -- имя VPN-туннеля без учёта регистра, незнакомое -- как есть', () => {
    const snap = { tunnels: [{ id: 'awg10', name: 'Amsterdam', iface: 'opkgtun10' }] }
    expect(bindTunnelName(snap, 'OpkgTun10')).toBe('Amsterdam')
    expect(bindTunnelName(snap, 'ISP')).toBe('ISP')
    expect(bindTunnelName(null, 'ISP')).toBe('ISP')
  })
})

describe('цели выбора несут непроверенное состояние', () => {
  it('tunnelRows и promoteTargets передают check_unverified', async () => {
    const { tunnelRows, promoteTargets } = await import('../src/routes.js')
    const snap = {
      policy_model: true,
      tunnels: [
        { id: 'awg11', name: 'work', status: 'running', enabled: true },
        { id: 'awg10', name: 'main', status: 'running', enabled: true, check_unverified: true },
      ],
      policies: [{
        name: 'HydraRoute',
        active_tunnel_id: 'awg11',
        interfaces: [
          { bind: 'OpkgTun11', name: 'work', role: 'active', tunnel_id: 'awg11' },
          { bind: 'OpkgTun10', name: 'main', role: 'fallback', tunnel_id: 'awg10' },
        ],
      }],
    }
    expect(tunnelRows(snap).find((r) => r.id === 'awg10').checkUnverified).toBe(true)
    expect(tunnelRows(snap).find((r) => r.id === 'awg11').checkUnverified).toBe(false)
    expect(promoteTargets(snap, 'awg11')[0].checkUnverified).toBe(true)
  })
})

describe('AWGM Route и подпись типа туннеля', () => {
  it('routingVerdict учитывает awgm_route и режим awgm_route', async () => {
    const { routingVerdict, tunnelTypeLabel } = await import('../src/routes.js')
    const v = routingVerdict({ tunnels: [], awgm_route: { active: true } }, { mode: 'awgm_route' })
    expect(v.mode).toBe('unknown')
    expect(v.title).toBe('Маршрут выбирает AWGM Route')
    expect(tunnelTypeLabel('vless')).toBe('VLESS')
    expect(tunnelTypeLabel('sing-box')).toBe('sing-box')
    expect(tunnelTypeLabel('desync')).toBe('Desync')
    expect(tunnelTypeLabel('awg')).toBe('')
  })
})
