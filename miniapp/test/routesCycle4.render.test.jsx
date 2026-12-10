// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render } from 'preact'
import { act } from 'preact/test-utils'

// «Маршруты», цикл 4: перенос из «Напрямую (WAN)», честный текст об обратном
// переносе, переход с экрана VPN-туннеля и блок HydraRoute Neo.
const mocks = vi.hoisted(() => ({ calls: [], answers: {}, role: 'owner' }))

vi.mock('../src/useCommand.js', async () => {
  const { useState } = await import('preact/hooks')
  return {
    useCommand: () => {
      const [state, setState] = useState({ busy: false, result: null, error: null, errorCode: null, sleepNote: '' })
      return {
        ...state,
        run: (action, args) => {
          mocks.calls.push({ action, args })
          const res = mocks.answers[action] ?? null
          setState({ busy: false, result: res, error: null, errorCode: null, sleepNote: '' })
          return Promise.resolve(res)
        },
      }
    },
  }
})

vi.mock('../src/api.js', async (importOriginal) => ({
  ...(await importOriginal()),
  fetchRouterSettings: () => Promise.resolve({ role: mocks.role }),
}))

const { RoutesTab } = await import('../src/screens/RoutesTab.jsx')
const { TabBody } = await import('../src/screens/TabBody.jsx')
const { navReducer } = await import('../src/nav.js')
const { useReducer } = await import('preact/hooks')
const { HRNEO_TEXTS } = await import('../src/hrneoBlock.js')

const SNAP = {
  policy_model: true,
  default_egress: 'direct',
  hr_neo: { installed: true, running: true },
  tunnels: [
    { id: 'nwg1', name: 'amsterdam', iface: 'nwg1', type: 'managed', status: 'running' },
    { id: 'nwg2', name: 'spare', iface: 'nwg2', type: 'managed', status: 'running' },
    { id: 'nwg3', name: 'old-home', iface: 'nwg3', type: 'managed', status: 'running' },
  ],
  counts: { nwg1: { dns: 2, static: 1, hr_neo: 2 }, nwg3: { dns: 1, static: 1, hr_neo: 1 } },
  other: { dns: 3, static: 1, hr_neo: 0 },
  policies: [],
  rules: [],
}
const INV = (status, rules = []) => ({ status: 'ok', output: JSON.stringify({ status, rules }) })

const flush = () => act(async () => { await new Promise((r) => setTimeout(r, 0)) })
const buttonsIn = (el) => [...(el?.querySelectorAll('button') ?? [])]
const byText = (el, text) => buttonsIn(el).find((b) => b.textContent.trim() === text)

// v0.52: выбор цели и «Добавить сайт» -- слои навигации; хозяин -- настоящий
// редьюсер nav.js, как в OverlayHost.
function Host(props) {
  const [nav, dispatch] = useReducer(navReducer, { routerID: 7, tab: 'tunnels', overlay: 'routes', sheet: null })
  const p = nav.overlayParams ?? {}
  return (
    <RoutesTab
      {...props}
      layer={nav.overlay}
      layerParams={p}
      openLayer={(overlay, params) => dispatch({ type: 'overlay', overlay, params })}
      closeLayer={() => dispatch({ type: 'overlay', overlay: p.returnTo, params: p.returnParams ?? undefined })}
    />
  )
}

async function mount(props = {}) {
  const root = document.createElement('div')
  document.body.appendChild(root)
  const seen = { sheets: [] }
  await act(async () => render(<Host routerID={7} openSheet={(s) => seen.sheets.push(s)} {...props} />, root))
  await flush()
  await flush()
  return { root, seen }
}

function tunnelRow(root, name) {
  return [...root.querySelectorAll('li.tunnel-row')].find((li) => li.querySelector('.row-title')?.textContent === name)
}

async function pickTarget(root, name) {
  const row = [...root.querySelectorAll('.overlay .list-row-btn')].find((b) => b.querySelector('.row-title')?.textContent === name)
  expect(row, `цели «${name}» нет`).toBeTruthy()
  await act(async () => row.click())
}

beforeEach(() => {
  mocks.calls = []
  mocks.role = 'owner'
  mocks.answers = {
    route_status: { status: 'ok', output: JSON.stringify(SNAP) },
    hrneo_inventory: INV({ installed: true, running: true }, [
      { id: 'r1', name: 'youtube', enabled: true, bind: 'nwg1', domains: ['youtube.example.com', 'ytimg.example.com'] },
      { id: 'r2', name: 'office', enabled: false, policy_name: 'VPN', routes: ['203.0.113.0/24'] },
    ]),
  }
})

describe('перенос из «Напрямую (WAN)»', () => {
  it('строка источника и лист без обещания обратного переноса', async () => {
    const { root, seen } = await mount()
    const other = root.querySelector('li.routes-other')
    expect(other.querySelector('.row-title').textContent).toBe('Напрямую (WAN)')
    expect(other.textContent).toContain('4 правила идут мимо VPN-туннелей, напрямую через провайдера')
    await act(async () => byText(other, 'Перенести всё').click())
    expect(root.querySelector('.overlay .router-lastseen').textContent).toContain('напрямую через провайдера (4 правила)')
    expect([...root.querySelectorAll('.overlay .list-row-btn .row-title')].map((t) => t.textContent)).toEqual(['amsterdam', 'spare', 'old-home'])
    await pickTarget(root, 'spare')
    const sheet = seen.sheets.at(-1)
    expect(sheet).toMatchObject({ action: 'route_rebind', args: { src_tunnel_id: '__other__', dst_tunnel_id: 'nwg2' }, title: 'Перенести всё в «spare»?' })
    expect(sheet.body).toBe('4 правила из «Напрямую (WAN)» пойдут через VPN-туннель «spare». Обратно в «Напрямую (WAN)» приложение правила не переносит.')
    render(null, root)
  })

  it('без правил вне VPN-туннелей строки нет', async () => {
    mocks.answers.route_status = { status: 'ok', output: JSON.stringify({ ...SNAP, other: { dns: 0, static: 0 } }) }
    const { root } = await mount()
    expect(root.querySelector('li.routes-other')).toBe(null)
    render(null, root)
  })
})

describe('честный текст переноса', () => {
  it('на цели свои правила -- обратный перенос заберёт и их, с числом', async () => {
    const { root, seen } = await mount()
    await act(async () => byText(tunnelRow(root, 'amsterdam'), 'Перенести всё').click())
    await pickTarget(root, 'old-home')
    expect(seen.sheets.at(-1).body).toBe(
      '3 правила уедут из «amsterdam» в «old-home». В «amsterdam» не останется ничего. Отменить можно обратным переносом, но он заберёт и 2 правила, которые уже были на «old-home».',
    )
    render(null, root)
  })

  it('цель пустая -- обратный перенос без оговорок', async () => {
    const { root, seen } = await mount()
    await act(async () => byText(tunnelRow(root, 'amsterdam'), 'Перенести всё').click())
    await pickTarget(root, 'spare')
    expect(seen.sheets.at(-1).body).toMatch(/Отменить можно обратным переносом с «spare»\.$/)
    render(null, root)
  })

  it('пришли с экрана VPN-туннеля -- выбор цели открыт сразу', async () => {
    const { root } = await mount({ rebindFrom: 'nwg1' })
    expect(root.querySelector('.overlay .overlay-title').textContent).toBe('Куда перенести')
    expect(root.querySelector('.overlay .router-lastseen').textContent).toContain('«amsterdam»')
    render(null, root)
  })

  it('«Назад» из переноса и добавления сайта возвращает в тот же снимок маршрутов без переспроса', async () => {
    let nav
    function RoutesProbe() {
      const [state, dispatch] = useReducer(navReducer, {
        routerID: 7, tab: 'routes', overlay: null, sheet: null,
        overlayParams: { rebindFrom: 'nwg1', returnTo: 'tunnel', returnParams: { tunnelID: 'nwg1' } },
      })
      nav = state
      return <TabBody nav={state} dispatch={dispatch} routers={[{ id: 7, nickname: 'test-router', status: 'online' }]} isAdmin={false} />
    }
    const root = document.createElement('div')
    try {
      await act(async () => render(<RoutesProbe />, root))
      await flush()
      expect(nav.overlay).toBe('routepick')
      const picker = [...root.querySelectorAll('.overlay')].find((o) => o.querySelector('.overlay-title')?.textContent === 'Куда перенести')
      await act(async () => picker.querySelector('.overlay-back').click())
      await flush()
      expect(nav.overlay).toBe(null)
      expect(nav.tab).toBe('routes')
      expect(root.textContent).not.toContain('Куда перенести')

      await act(async () => byText(root, 'Добавить сайт или адрес').click())
      expect(nav.overlay).toBe('routeadd')
      const add = [...root.querySelectorAll('.overlay')].find((o) => o.querySelector('.overlay-title')?.textContent === 'Добавить сайт или адрес')
      await act(async () => add.querySelector('.overlay-back').click())
      expect(nav.overlay).toBe(null)
      expect(nav.tab).toBe('routes')
      expect(mocks.calls.filter(({ action }) => action === 'route_status')).toHaveLength(1)
    } finally {
      render(null, root)
    }
  })
})

describe('блок HydraRoute Neo', () => {
  const block = (root) => [...root.querySelectorAll('.section')].find((s) => s.querySelector('.section-title')?.textContent === HRNEO_TEXTS.title)

  it('работает: владелец может перезапустить и остановить; правила свёрнуты', async () => {
    const { root, seen } = await mount()
    const b = block(root)
    expect(b, 'блока HydraRoute Neo нет').toBeTruthy()
    expect(b.querySelector('.hrneo-status .badge').textContent).toBe('работает')
    expect(buttonsIn(b.querySelector('.hrneo-actions')).map((x) => x.textContent)).toEqual(['Перезапустить', 'Остановить'])
    const details = b.querySelector('details.hrneo-rules')
    expect(details.open).toBe(false)
    expect(details.querySelector('summary').textContent).toBe('Правила HydraRoute Neo · 2')
    expect([...details.querySelectorAll('.list-row-sub')].map((x) => x.textContent)).toEqual([
      '2 сайта · через «amsterdam»',
      '1 адрес сети · общий набор «VPN» · выключено',
    ])
    expect(details.querySelectorAll('button')).toHaveLength(0)

    await act(async () => byText(b, 'Остановить').click())
    const sheet = seen.sheets.at(-1)
    expect(sheet).toMatchObject({ action: 'service_restart', args: { name: 'hrneo_stop' }, danger: true, title: 'Остановить HydraRoute Neo?' })
    expect(sheet.body).toContain('Правила по имени сайта перестанут работать до запуска.')
    render(null, root)
  })

  it('оператор -- только перезапуск', async () => {
    mocks.role = 'operator'
    const { root } = await mount()
    expect(buttonsIn(block(root).querySelector('.hrneo-actions')).map((x) => x.textContent)).toEqual(['Перезапустить'])
    render(null, root)
  })

  it('остановлен -- «Запустить» владельцу', async () => {
    mocks.answers.hrneo_inventory = INV({ installed: true, running: false })
    const { root, seen } = await mount()
    const b = block(root)
    expect(b.querySelector('.hrneo-status .badge').textContent).toBe('остановлен')
    expect(buttonsIn(b.querySelector('.hrneo-actions')).map((x) => x.textContent)).toEqual(['Перезапустить', 'Запустить'])
    await act(async () => byText(b, 'Запустить').click())
    expect(seen.sheets.at(-1)).toMatchObject({ action: 'service_restart', args: { name: 'hrneo_start' }, danger: false })
    render(null, root)
  })

  it('не установлен -- слова, кнопок нет', async () => {
    mocks.answers.hrneo_inventory = INV({ installed: false, running: false })
    const { root } = await mount()
    const b = block(root)
    expect(b.textContent).toContain('HydraRoute Neo на роутере не установлен.')
    expect(b.querySelector('.hrneo-actions')).toBe(null)
    render(null, root)
  })

  it('старый агент -- состояние по снимку и слова про агента', async () => {
    mocks.answers.hrneo_inventory = { status: 'err', output: 'unknown action: hrneo_inventory' }
    const { root } = await mount()
    const b = block(root)
    expect(b.querySelector('.hrneo-status .badge').textContent).toBe('работает')
    expect(b.textContent).toContain(HRNEO_TEXTS.oldAgent)
    expect(b.querySelector('details.hrneo-rules')).toBe(null)
    render(null, root)
  })
})

// Ревью цикла 4: пришли переносить, а переносить некуда или нечего -- сказать.
describe('переход к переносу без вариантов', () => {
  it('других VPN-туннелей нет -- «переносить некуда»', async () => {
    mocks.answers.route_status = { status: 'ok', output: JSON.stringify({ ...SNAP, tunnels: [SNAP.tunnels[0]], other: { dns: 0, static: 0 } }) }
    const { root } = await mount({ rebindFrom: 'nwg1' })
    expect(root.querySelector('.overlay')).toBe(null)
    expect(root.querySelector('.routes-rebind-none').textContent).toBe('Переносить некуда — сначала добавьте другой VPN-туннель.')
    render(null, root)
  })

  it('своих правил нет и главным делать нечего -- «переносить нечего»', async () => {
    const { root } = await mount({ rebindFrom: 'nwg2' })
    expect(root.querySelector('.overlay')).toBe(null)
    expect(root.querySelector('.routes-rebind-none').textContent).toBe('На «spare» нет своих правил — переносить нечего.')
    render(null, root)
  })
})

// Приёмка цикла 4: HydraRoute Neo не разрывает VPN-туннели и их «Подробности»,
// лист переноса называет команду словами.
describe('приёмка: «Маршруты»', () => {
  it('блок HydraRoute Neo -- после «Подробностей», лист переноса без имени команды', async () => {
    mocks.answers.route_status = {
      status: 'ok',
      output: JSON.stringify({
        ...SNAP,
        policies: [{ name: 'VPN', dns: 1, interfaces: [{ bind: 'nwg1', name: 'amsterdam', role: 'active', tunnel_id: 'nwg1', via_vpn: true }] }],
      }),
    }
    const { root, seen } = await mount()
    const details = root.querySelector('details.routes-details')
    const hr = [...root.querySelectorAll('.section')].find((s) => s.querySelector('.section-title')?.textContent === HRNEO_TEXTS.title)
    expect(details.open).toBe(true)
    expect(details.querySelector('summary h2')).toBeTruthy()
    expect(details.contains(hr)).toBe(true)
    expect(hr.querySelector('.section-title').tagName).toBe('H3')
    await act(async () => byText(tunnelRow(root, 'amsterdam'), 'Перенести всё').click())
    await pickTarget(root, 'spare')
    expect(seen.sheets.at(-1).commandLabel).toBe('перенос правил')
    render(null, root)
  })
})

describe('быстрые действия с маршрутами', () => {
  it('показывает локальные правила, а обычный DNS добавляет через NDMS', async () => {
    mocks.answers.route_status = {
      status: 'ok',
      output: JSON.stringify({
        ...SNAP,
        hr_neo: { installed: true, running: true, source: 'local' },
        rules: [
          { id: 'hr:local', kind: 'dns', backend: 'hydraroute', read_only: true, bind: 'nwg1', targets: [{ value: 'local.example' }] },
          { id: 'static', kind: 'static', bind: 'nwg1', targets: [{ value: '203.0.113.0/24' }] },
        ],
      }),
    }
    const { root } = await mount()
    const localRule = [...root.querySelectorAll('.rules-group li')].find((r) => r.textContent.includes('local.example'))
    expect(localRule).toBeTruthy()
    expect(byText(localRule, 'Убрать')).toBeUndefined()
    expect(localRule.textContent).toContain('HRWeb')
    expect(byText(root, 'В HydraRoute')).toBeUndefined()

    await act(async () => byText(root, 'Добавить сайт или адрес').click())
    await pickTarget(root, 'amsterdam')
    expect(byText(root, 'Гео')).toBeUndefined()
    await act(async () => byText(root, 'Вручную').click())
    const targets = root.querySelector('#route-add-targets')
    await act(async () => {
      targets.value = 'new.example'
      targets.dispatchEvent(new Event('input', { bubbles: true }))
    })
    await act(async () => byText(root, 'Показать, что изменится').click())
    expect(mocks.calls).toContainEqual({
      action: 'route_add_plan',
      args: { kind: 'dns', tunnel_id: 'nwg1', targets: ['new.example'], name: 'new.example', use_hr_neo: false },
    })
    render(null, root)
  })

  it('до проверки сайта можно выбрать источник и цель, затем подтвердить перенос', async () => {
    const { root, seen } = await mount()
    const lookup = root.querySelector('#route-lookup-site')
    const transfer = byText(root, 'Перенести правила')
    expect(transfer).toBeTruthy()
    for (const button of [transfer, byText(root, 'Добавить сайт или адрес')]) {
      expect(button.compareDocumentPosition(lookup) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    }
    await act(async () => transfer.click())
    const sources = root.querySelector('#route-transfer-sources')
    expect([...sources.querySelectorAll('.row-title')].map((node) => node.textContent)).toEqual(['amsterdam', 'old-home', 'Напрямую (WAN)'])
    await act(async () => sources.querySelector('button').click())
    expect(seen.sheets).toHaveLength(0)
    await pickTarget(root, 'spare')
    expect(seen.sheets.at(-1)).toMatchObject({ action: 'route_rebind', args: { src_tunnel_id: 'nwg1', dst_tunnel_id: 'nwg2' } })
    render(null, root)
  })

  it('при неполном снимке быстрые изменения недоступны, причина видна перед проверкой сайта', async () => {
    mocks.answers.route_status = { status: 'ok', output: JSON.stringify({ ...SNAP, warnings: ['timeout'] }) }
    const { root } = await mount()
    expect(byText(root, 'Перенести правила')).toBeUndefined()
    expect(byText(root, 'Добавить сайт или адрес')).toBeUndefined()
    const reason = [...root.querySelectorAll('.admin-note')].find((node) => node.textContent.includes('менять маршруты'))
    expect(reason.compareDocumentPosition(root.querySelector('#route-lookup-site')) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    render(null, root)
  })

  it('mutateBlockReason единообразно блокирует sing-box, awgm_route и неполный снимок', async () => {
    const { mutateBlockReason } = await import('../src/screens/RoutesTab.jsx')
    expect(mutateBlockReason({ singbox_router: { enabled: true } })).toContain('sing-box')
    expect(mutateBlockReason({ awgm_route: { enabled: true } })).toContain('AWGM Route')
    expect(mutateBlockReason({ warnings: ['timeout'] })).toContain('неполный')
    expect(mutateBlockReason({ tunnels: [] })).toBe('')
  })
})
