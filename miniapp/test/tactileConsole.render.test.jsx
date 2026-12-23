// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render } from 'preact'
import { act } from 'preact/test-utils'

const SNAP = {
  tunnels: [
    { id: 'awg10', name: 'Амстердам', type: 'managed', status: 'running', enabled: true, has_handshake: true, handshake_age_sec: 20 },
    { id: 'awg14', name: 'Хельсинки', type: 'managed', status: 'running', enabled: true, has_handshake: true, handshake_age_sec: 35 },
  ],
  policies: [
    { name: 'Policy0', active_tunnel_id: 'awg10', via_vpn: true, dns: 5, hr_neo: 0, interfaces: [{ tunnel_id: 'awg10' }, { tunnel_id: 'awg14' }] },
  ],
}

const mockState = vi.hoisted(() => ({ checks: null }))

vi.mock('../src/api.js', async (importOriginal) => ({
  ...(await importOriginal()),
  fetchRouter: () => Promise.resolve({
    router: { id: 7, nickname: 'Дом', status: 'online', stale: false, last_seen_age_sec: 10 },
    incidents: [],
  }),
  fetchRouterChecksWithIncidents: () => Promise.resolve(mockState.checks),
  fetchRouterSettings: () => Promise.resolve({ role: 'owner' }),
  fetchRouterVersions: () => Promise.resolve(null),
  fetchAwg3Issuable: () => Promise.resolve({ panels: [] }),
  listAutorepair: () => Promise.resolve({ tunnels: {}, reasons: {} }),
}))

const CMD = vi.hoisted(() => ({ value: null }))
vi.mock('../src/useCommand.js', () => ({ useCommand: () => CMD.value }))

const { TunnelsTab } = await import('../src/screens/TunnelsTab.jsx')
const flush = () => act(async () => { await new Promise((r) => setTimeout(r, 0)) })

beforeEach(() => {
  mockState.checks = {
    checks: [],
    incidents: [],
    tunnels: [
      { tunnel_id: 'awg10', name: 'Амстердам', status: 'ok', run_state: 'running', latency_ms: 42, ts: new Date().toISOString() },
      { tunnel_id: 'awg14', name: 'Хельсинки', status: 'ok', run_state: 'running', latency_ms: 58, ts: new Date().toISOString() },
    ],
    traffic: {
      mode: 'split',
      carrier_basis: 'policy',
      carrier_tunnel_id: 'awg10',
      carrier_alive: true,
      reserve_tunnel_ids: ['awg14'],
    },
  }
  CMD.value = {
    busy: false,
    result: { status: 'ok', output: JSON.stringify(SNAP) },
    error: null,
    errorCode: null,
    run: () => Promise.resolve(null),
  }
})

describe('Тактильный пульт: пересобранный TunnelsTab (мок 1)', () => {
  it('рендерит единый Hero с встроенным TrafficPath, сгруппированную карточку и список туннелей', async () => {
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => {
      render(
        <TunnelsTab
          routerID={7}
          asleep={false}
          openSheet={() => {}}
          openLayer={() => {}}
          onOpenRoutes={() => {}}
        />,
        root,
      )
    })
    await flush()
    await flush()

    const hero = root.querySelector('.hero.tactile-hero')
    expect(hero).toBeTruthy()
    expect(hero.querySelector('.traffic-path')).toBeTruthy()
    expect(hero.querySelector('.btn-pill-sig')?.textContent.trim()).toBe('Обновить')
    expect(hero.querySelector('.tactile-hero-title')?.textContent).toBe('Дом')

    const group = root.querySelector('.tactile-group')
    expect(group).toBeTruthy()
    expect(group.querySelector('.traffic-title')?.textContent).toBe('Амстердам')
    expect(group.querySelector('.tactile-metrics')).toBeTruthy()
    expect(group.querySelector('.tactile-reserve-row')).toBeTruthy()
    expect(group.textContent).toContain('Маршруты: куда идёт трафик')

    expect(root.querySelectorAll('.tunnel-overview-row').length).toBe(2)
    expect(root.querySelector('.btn-primary.new-tunnel')?.textContent.trim()).toBe('Новый VPN-туннель')
    expect(root.querySelectorAll('.btn-primary').length).toBe(1)

    render(null, root)
    root.remove()
  })

  it('без подтверждённого резерва рисует жёлтую точку .tactile-dot-warn, а не зелёную', async () => {
    mockState.checks = {
      checks: [],
      incidents: [],
      tunnels: [
        { tunnel_id: 'awg10', name: 'Амстердам', status: 'ok', run_state: 'running', latency_ms: 42, ts: new Date().toISOString() },
      ],
      traffic: {
        mode: 'split',
        carrier_basis: 'policy',
        carrier_tunnel_id: 'awg10',
        carrier_alive: true,
        reserve_tunnel_ids: [],
      },
    }
    CMD.value = {
      busy: false,
      result: { status: 'ok', output: JSON.stringify({ tunnels: [SNAP.tunnels[0]], policies: [{ name: 'Policy0', active_tunnel_id: 'awg10', via_vpn: true, dns: 5, hr_neo: 0, interfaces: [{ tunnel_id: 'awg10' }] }] }) },
      error: null,
      errorCode: null,
      run: () => Promise.resolve(null),
    }

    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => {
      render(<TunnelsTab routerID={7} asleep={false} openSheet={() => {}} onOpenRoutes={() => {}} />, root)
    })
    await flush()
    await flush()

    const row = root.querySelector('.tactile-reserve-row')
    expect(row).toBeTruthy()
    expect(row.textContent).toContain('Готовый запасной VPN-туннель не подтверждён')
    expect(row.querySelector('.tactile-dot-warn')).toBeTruthy()
    expect(row.querySelector('.tactile-dot-ok')).toBe(null)

    render(null, root)
    root.remove()
  })
})
