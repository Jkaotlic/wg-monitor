import { describe, it, expect } from 'vitest'
import { tunnelOverviewRows, tunnelsView } from '../src/tunnelsView.js'
import { withCheckVerdict } from '../src/routes.js'

// Форма снимка -- wire.RouteSnapshot. Данные сняты с домашнего роутера:
// политика HydraRoute ведёт в awg11, за ним два звена резерва, ещё
// несколько туннелей в цепочке не состоят вовсе.
const SNAP = {
  policy_model: true,
  tunnels: [
    { id: 'awg11', name: 'awg3-work-via-ru1', iface: 'opkgtun11', type: 'managed', status: 'running', handshake_age_sec: 18, has_handshake: true },
    { id: 'awg20', name: 'NetherlandsKerkradeS24', iface: 'nwg0', type: 'managed', status: 'running' },
    { id: 'awg10', name: 'awg3-main-work', iface: 'opkgtun10', type: 'managed', status: 'disabled' },
    { id: 'awg21', name: 'Запасной', iface: 'opkgtun21', type: 'managed', status: 'disabled' },
    { id: 'eth3', name: 'Подключение Ethernet', iface: 'eth3', type: 'wan' },
  ],
  policies: [
    {
      name: 'HydraRoute', dns: 26, hr_neo: 26, via_vpn: true, active_tunnel_id: 'awg11',
      interfaces: [
        { bind: 'OpkgTun11', name: 'awg3-work-via-ru1', role: 'active', tunnel_id: 'awg11', via_vpn: true },
        { bind: 'Wireguard0', name: 'NetherlandsKerkradeS24', role: 'fallback', tunnel_id: 'awg20', via_vpn: true },
        { bind: 'OpkgTun10', name: 'awg3-main-work', role: 'unavailable', tunnel_id: 'awg10', via_vpn: true },
      ],
    },
    { name: 'RU', dns: 2, interfaces: [{ bind: 'GigabitEthernet1', name: 'Ethernet', role: 'active' }] },
  ],
  counts: {},
}

describe('tunnelsView -- активная линия', () => {
  it('называет линию, которая несёт трафик, и сколько назначений на ней', () => {
    const v = tunnelsView(SNAP)
    expect(v.active.id).toBe('awg11')
    expect(v.active.name).toBe('awg3-work-via-ru1')
    expect(v.active.iface).toBe('opkgtun11')
    expect(v.active.rules).toBe(26)
    expect(v.active.handshakeAgeSec).toBe(18)
  })

  // Политика "мимо VPN" активной линией не считается: её звено -- провайдер,
  // а не туннель, и рисовать его карточкой живой линии значило бы соврать.
  it('политика мимо VPN активной линией не становится', () => {
    const v = tunnelsView({
      ...SNAP,
      policies: [{ name: 'RU', dns: 2, interfaces: [{ bind: 'GigabitEthernet1', role: 'active' }] }],
    })
    expect(v.active).toBe(null)
  })

  it('пустой снимок не падает', () => {
    expect(tunnelsView(null)).toEqual({ state: 'none', active: null, policyName: '', chain: [], unused: [] })
  })

  it('подтверждённый прямой режим не называется аварией VPN', () => {
    const v = tunnelsView(SNAP, { mode: 'direct', carrier_basis: 'none' })
    expect(v.state).toBe('direct')
    expect(v.active).toBe(null)
  })
})

describe('tunnelsView -- порядок подхвата', () => {
  it('раскладывает цепочку по ролям: работает, готов подхватить, выключен', () => {
    const v = tunnelsView(SNAP)
    expect(v.policyName).toBe('HydraRoute')
    expect(v.chain.map((c) => [c.tunnelID, c.role])).toEqual([
      ['awg11', 'active'],
      ['awg20', 'ready'],
      ['awg10', 'off'],
    ])
  })

  // "Готов подхватить" -- это про туннель, который поднят и ждёт. Выключенный
  // вручную подхватить не может, и обещать это цветом нельзя.
  it('готовым считается только поднятое звено', () => {
    const v = tunnelsView(SNAP)
    expect(v.chain[1].note).toBe('отвечает')
    expect(v.chain[2].note).toBe('выключен')
  })

  // Заголовок строки уже говорит "Работает сейчас". Значение справа обязано
  // добавлять факт, а не повторять его другими словами.
  it('активное звено не повторяет свой заголовок значением', () => {
    const v = tunnelsView(SNAP)
    expect(v.chain[0].note).toBe('')
    expect(v.chain[0].handshakeAgeSec).toBe(18)
  })
})

describe('tunnelsView -- не используются', () => {
  it('свои туннели вне цепочки собираются отдельно', () => {
    const v = tunnelsView(SNAP)
    expect(v.unused.map((t) => t.id)).toEqual(['awg21'])
  })

  // WAN и системные записи каталога NDMS туннелями не являются: показать их
  // в разделе "не используются" значило бы предложить их поднять.
  it('WAN-записи в список не попадают', () => {
    const v = tunnelsView(SNAP)
    expect(v.unused.some((t) => t.id === 'eth3')).toBe(false)
  })

  it('включённый, но упавший туннель не называется выключенным', () => {
    const broken = {
      ...SNAP,
      tunnels: [...SNAP.tunnels.filter((t) => t.id !== 'awg21'), { id: 'awg21', name: 'Запасной', type: 'managed', enabled: true, status: 'broken' }],
    }
    expect(tunnelsView(broken).unused[0]).toMatchObject({ id: 'awg21', role: 'down', switchedOff: false })
  })

  it('выключенный настройкой туннель остаётся выключенным', () => {
    expect(tunnelsView(SNAP).unused[0]).toMatchObject({ id: 'awg21', role: 'off', switchedOff: true })
  })
})

describe('расхождение источников', () => {
  it('поднятый по проверке, но без связи по awg-manager помечается конфликтом', () => {
    const v = tunnelsView(SNAP, null, [{ tunnel_id: 'awg11', status: 'ok', run_state: 'running', awgm_conn: 'disconnected' }])
    expect(v.active.sourceConflict).toEqual({ tone: 'danger', text: 'Источники расходятся: проверка бота успешна, awg-manager сообщает «Нет связи».' })
  })

  it('показывает расхождение и на резервном звене цепочки', () => {
    const v = tunnelsView(SNAP, null, [{ tunnel_id: 'awg20', status: 'ok', run_state: 'running', awgm_conn: 'disconnected' }])
    expect(v.chain.find((row) => row.tunnelID === 'awg20').sourceConflict).toMatchObject({ tone: 'danger' })
  })
})

describe('единая лента VPN-туннелей', () => {
  it('сохраняет порядок подхвата, затем добавляет неиспользуемые без дублей', () => {
    const view = tunnelsView(SNAP)
    const rows = tunnelOverviewRows(view)

    expect(rows.map((r) => [r.id, r.role])).toEqual([
      ['awg11', 'active'],
      ['awg20', 'ready'],
      ['awg10', 'off'],
      ['awg21', 'off'],
    ])
    expect(new Set(rows.map((r) => r.id)).size).toBe(rows.length)
  })
})

// Включить и выключить туннель можно только через NDMS-интерфейс: агент
// делает это ndmc'ом. Раскладка обязана нести его имя, иначе экран нарисует
// кнопку, которая ответит отказом с сервера.
describe('tunnelsView: чем можно управлять', () => {
  const SNAP = {
    tunnels: [
      { id: 'awg11', name: 'work', iface: 'opkgtun11', type: 'managed', status: 'running', has_handshake: true, handshake_age_sec: 30 },
      { id: 'awg20', name: 'reserve', iface: 'nwg0', ndms_name: 'Wireguard0', type: 'managed', status: 'disabled' },
      { id: 'awg7', name: 'spare', iface: 'nwg1', ndms_name: 'Wireguard1', type: 'managed', status: 'disabled' },
    ],
    policies: [{
      name: 'HydraRoute',
      active_tunnel_id: 'awg11',
      dns: 26,
      interfaces: [
        { bind: 'OpkgTun11', name: 'work', role: 'active', tunnel_id: 'awg11' },
        { bind: 'Wireguard0', name: 'reserve', role: 'unavailable', tunnel_id: 'awg20' },
      ],
    }],
  }

  it('звено цепочки несёт имя NDMS-интерфейса и своё состояние', () => {
    const link = tunnelsView(SNAP).chain.find((c) => c.tunnelID === 'awg20')
    expect(link.ndmsName).toBe('Wireguard0')
    expect(link.live).toBe('down')
  })

  // Opkg-туннель в NDMS не заведён вовсе: имени нет, и кнопки под ним не
  // будет -- это не пробел, а отсутствие способа.
  it('у opkg-туннеля имени интерфейса нет', () => {
    expect(tunnelsView(SNAP).chain.find((c) => c.tunnelID === 'awg11').ndmsName).toBe('')
  })

  it('неиспользуемый туннель тоже несёт имя интерфейса', () => {
    const row = tunnelsView(SNAP).unused.find((t) => t.id === 'awg7')
    expect(row.ndmsName).toBe('Wireguard1')
  })
})

// Резервное звено, которое ЛЕЖИТ, экран называл «выключено вручную» -- то
// есть докладывал о чужом решении там, где случилась поломка. Это два
// противоположных вывода: выключенное включают кнопкой, упавшее чинят. Данных
// на различение хватало всегда: enabled -- это настройка, status -- факт.
describe('роль звена различает выключенное и упавшее', () => {
  const snap = (tunnel) => ({
    tunnels: [
      { id: 'awg12', name: 'активный', iface: 'opkgtun12', type: 'managed', enabled: true, status: 'up' },
      tunnel,
    ],
    policies: [{
      name: 'HydraRoute',
      active_tunnel_id: 'awg12',
      dns: 10,
      interfaces: [
        { bind: 'OpkgTun12', name: 'активный', tunnel_id: 'awg12' },
        { bind: 'OpkgTun10', name: 'резерв', tunnel_id: 'awg10' },
      ],
    }],
  })
  const reserve = (t) => tunnelsView(snap(t)).chain.find((c) => c.tunnelID === 'awg10')

  it('включён и отвечает -- готов подхватить', () => {
    const link = reserve({ id: 'awg10', name: 'резерв', type: 'managed', enabled: true, status: 'up' })
    expect(link.role).toBe('ready')
  })

  it('выключен настройкой -- выключен', () => {
    const link = reserve({ id: 'awg10', name: 'резерв', type: 'managed', enabled: false, status: 'down' })
    expect(link.role).toBe('off')
    expect(link.note).toBe('выключен')
  })

  it('включён, но не поднялся -- упал, а не выключен', () => {
    const link = reserve({ id: 'awg10', name: 'резерв', type: 'managed', enabled: true, status: 'down' })
    expect(link.role).toBe('down')
    // Заголовок строки скажет «Не отвечает», значение справа добавляет факт,
    // которого в заголовке нет: линия при этом включена.
    expect(link.note).toBe('включён')
  })

  it('роутер не сказал -- так и говорим', () => {
    const link = reserve({ id: 'awg10', name: 'резерв', type: 'managed', enabled: true })
    expect(link.role).toBe('unknown')
    expect(link.note).toBe('роутер не сказал')
  })
})

// Заголовок линии -- имя, которое дал человек. Когда имени нет, раньше на его
// место вставал идентификатор (awg11) или имя интерфейса (OpkgTun11), и экран
// начинал говорить по-машинному ровно там, где человек ищет ответ.
describe('tunnelsView -- машинное имя за тап', () => {
  const NONAME = {
    policy_model: true,
    tunnels: [
      { id: 'awg11', name: '', iface: 'opkgtun11', type: 'managed', status: 'running' },
      { id: 'awg20', name: '', iface: 'nwg0', type: 'managed', status: 'running' },
    ],
    policies: [
      {
        name: 'HydraRoute', dns: 3, via_vpn: true, active_tunnel_id: 'awg11',
        interfaces: [
          { bind: 'OpkgTun11', name: '', role: 'active', tunnel_id: 'awg11', via_vpn: true },
        ],
      },
    ],
    counts: {},
  }

  it('безымянная линия называется линией, а не идентификатором', () => {
    const v = tunnelsView(NONAME)
    expect(v.active.title).toBe('VPN-туннель без имени')
    expect(v.active.title).not.toContain('awg11')
    expect(v.active.code).toBe('awg11')
  })

  it('у звена цепочки идентификатор лежит отдельно от заголовка', () => {
    const v = tunnelsView(NONAME)
    expect(v.chain[0].title).toBe('VPN-туннель без имени')
    expect(v.chain[0].code).toBe('awg11')
  })

  it('именованная линия показывает своё имя, идентификатор остаётся рядом', () => {
    const v = tunnelsView(SNAP)
    expect(v.active.title).toBe('awg3-work-via-ru1')
    expect(v.active.code).toBe('awg11')
    expect(v.chain[1].title).toBe('NetherlandsKerkradeS24')
    expect(v.chain[1].code).toBe('awg20')
  })
})

// v0.65: слово awg-manager у каждого звена, неиспользуемого и несущего --
// из проекции проверки (events.tunnels), а не из снимка: withCheckVerdict
// пишет в копию снимка status 'dead', и слово подменилось бы мнением бота.
describe('tunnelsView -- слово awg-manager', () => {
  const events = [
    { tunnel_id: 'awg11', status: 'fail', run_state: 'running', awgm_conn: 'disconnected' },
    { tunnel_id: 'awg20', status: 'ok', run_state: 'running', awgm_conn: 'connected', awgm_conn_latency_ms: 64 },
  ]
  const dead = withCheckVerdict(SNAP, { tunnels: events })

  it('снимок говорит dead, а awg-manager -- «Нет связи» из проекции', () => {
    expect(dead.tunnels.find((x) => x.id === 'awg11').status).toBe('dead')
    const v = tunnelsView(dead, undefined, events)
    expect(v.chain.find((c) => c.tunnelID === 'awg11').awgm.label).toBe('Нет связи')
    expect(v.chain.find((c) => c.tunnelID === 'awg20').awgm).toMatchObject({ label: 'Активен', note: '64 мс' })
    expect(v.active.awgm.label).toBe('Нет связи')
  })

  it('неиспользуемый получает слово, у кого проверки нет -- null', () => {
    const v = tunnelsView(SNAP, undefined, [...events, { tunnel_id: 'awg21', status: 'ok', run_state: 'disabled' }])
    expect(v.unused.find((u) => u.id === 'awg21').awgm.label).toBe('Выключен')
    expect(v.chain.find((c) => c.tunnelID === 'awg10').awgm).toBe(null)
  })

  it('без проверок -- слов нет, раскладка прежняя', () => {
    const v = tunnelsView(SNAP)
    expect(v.chain.every((c) => c.awgm === null)).toBe(true)
    expect(v.active.awgm).toBe(null)
  })
})

it('явный пустой список резервов не превращает поднятое звено в готовый резерв', () => {
  const traffic = { mode: 'split', carrier_basis: 'policy', carrier_tunnel_id: 'awg11', carrier_alive: true, reserve_tunnel_ids: [] }
  expect(tunnelsView(SNAP, traffic).chain.find((link) => link.tunnelID === 'awg20').role).toBe('unconfirmedReserve')
})

it('режим awgm_route переводит раскладку туннелей в per-destination вид', () => {
  const v = tunnelsView(SNAP, { mode: 'awgm_route', carrier_basis: 'none' })
  expect(v.state).toBe('singbox')
  expect(v.active).toBe(null)
})
