// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render } from 'preact'
import { act } from 'preact/test-utils'

const mocks = vi.hoisted(() => ({
  router: null,
  checks: null,
  snap: null,
  trafficOutcome: null,
  commands: new Map(),
  nextCmdID: 1,
}))

vi.mock('../src/api.js', async (importOriginal) => ({
  ...(await importOriginal()),
  fetchRouter: (id) => Promise.resolve(mocks.router(id)),
  fetchRouterChecks: (id) => Promise.resolve(mocks.checks(id)),
  fetchRouterChecksWithIncidents: (id) => Promise.resolve(mocks.checks(id)).then((ev) => ({ incidents: [], ...ev })),
  fetchRouterSettings: () => Promise.resolve({ role: 'admin', agent_version: 'v0.70.0' }),
  fetchAwg3Issuable: () => Promise.resolve([]),
  fetchRouterVersions: () => Promise.resolve(null),
  listAutorepair: () => Promise.resolve({ tunnels: {}, reasons: {} }),
  sendCommand: (routerID, action, args) => {
    const cmdID = `cmd-${mocks.nextCmdID++}`
    mocks.commands.set(cmdID, { routerID, action, args })
    return Promise.resolve({ cmd_id: cmdID })
  },
}))

vi.mock('../src/commandWait.js', async (importOriginal) => ({
  ...(await importOriginal()),
  waitCommand: async (routerID, cmdID) => {
    const req = mocks.commands.get(cmdID)
    if (!req) return null
    if (req.action === 'tunnels_status') {
      const s = typeof mocks.snap === 'function' ? mocks.snap(routerID) : mocks.snap
      return { status: 'ok', output: JSON.stringify(s) }
    }
    if (req.action === 'tunnel_traffic') {
      return mocks.trafficOutcome(routerID, req.args?.tunnel_id)
    }
    return null
  },
}))

const { TunnelsTab } = await import('../src/screens/TunnelsTab.jsx')
const { RouterDetail } = await import('../src/screens/RouterDetail.jsx')
const { AppContext } = await import('../src/appContext.js')

const flush = () => act(async () => { await new Promise((r) => setTimeout(r, 0)) })

function snapFor(tunnelID, name = tunnelID) {
  return {
    tunnels: [{ id: tunnelID, name, type: 'managed', status: 'running', enabled: true, has_handshake: true, handshake_age_sec: 15 }],
    policies: [{ name: 'Policy0', active_tunnel_id: tunnelID, via_vpn: true, links: [{ tunnel_id: tunnelID, role: 'active' }] }],
  }
}

describe('D6 fixes: TunnelsTab traffic error visibility and RouterDetail dnsBad sync', () => {
  beforeEach(() => {
    mocks.commands.clear()
    mocks.nextCmdID = 1
    mocks.router = (id) => ({
      router: { id, nickname: `r-${id}`, kind: 'static', status: 'online', stale: false, last_seen_age_sec: 10 },
      incidents: [],
    })
    mocks.checks = () => ({ checks: [], tunnels: [{ tunnel_id: 'awg10', status: 'ok', run_state: 'running', ts: new Date().toISOString() }], traffic: null })
    mocks.snap = () => snapFor('awg10', 'nl-main')
    mocks.trafficOutcome = () => Promise.resolve({ status: 'ok', output: JSON.stringify({ rx_total: 1024, tx_total: 512, points: [{ rx: 1024, tx: 512 }] }) })
  })

  it('TunnelsTab shows status !== ok error message for tunnel_traffic instead of swallowing it', async () => {
    mocks.trafficOutcome = () => Promise.resolve({ status: 'err', output: 'command failed' })
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => render(<TunnelsTab routerID={1} asleep={false} openSheet={() => {}} />, root))
    await flush()
    await flush()
    expect(root.textContent).toContain('Роутер не отдал обмен за сутки — попробуйте ещё раз.')
    render(null, root)
    root.remove()
  })

  it('TunnelsTab shows traffic.error text when tunnel_traffic fails or rejects', async () => {
    mocks.trafficOutcome = () => Promise.reject(new Error('роутер недоступен'))
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => render(<TunnelsTab routerID={1} asleep={false} openSheet={() => {}} />, root))
    await flush()
    await flush()
    expect(root.textContent).toContain('Обмен за сутки')
    expect(root.querySelector('.state-error.traffic-detail')?.textContent).toBeTruthy()
    expect(root.textContent).not.toContain('Сколько байт прошло через активный VPN-туннель за сутки.')
    render(null, root)
    root.remove()
  })

  it('TunnelsTab does not leak previous router/tunnel traffic result or error on switch', async () => {
    let resolveLate
    mocks.snap = (id) => (id === 1 ? snapFor('awg10', 'nl-one') : snapFor('awg20', 'de-two'))
    mocks.trafficOutcome = (routerID, tunnelID) => {
      if (routerID === 1 && tunnelID === 'awg10') {
        return new Promise((resolve) => {
          resolveLate = () => resolve({ status: 'ok', output: JSON.stringify({ rx_total: 99 * 1024 * 1024, tx_total: 1024, points: [{ rx: 1024, tx: 1024 }] }) })
        })
      }
      return Promise.resolve({ status: 'err', output: 'no data' })
    }
    mocks.checks = (id) => ({
      checks: [],
      tunnels: [{ tunnel_id: id === 1 ? 'awg10' : 'awg20', status: 'ok', run_state: 'running', ts: new Date().toISOString() }],
      traffic: null,
    })

    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => render(<TunnelsTab routerID={1} asleep={false} openSheet={() => {}} />, root))
    await flush()
    await act(async () => render(<TunnelsTab routerID={2} asleep={false} openSheet={() => {}} />, root))
    await flush()
    await flush()

    // Router 2 returned status: err for awg20.
    expect(root.textContent).toContain('Роутер не отдал обмен за сутки — попробуйте ещё раз.')

    // Late resolution for router 1 / awg10 must not overwrite router 2 / awg20.
    await act(async () => resolveLate?.())
    await flush()
    expect(root.textContent).toContain('Роутер не отдал обмен за сутки — попробуйте ещё раз.')
    expect(root.textContent).not.toMatch(/99,0\s*МБ/)

    render(null, root)
    root.remove()
  })

  it.each([
    ['dns fail', [{ check_name: 'dns', status: 'fail' }], true],
    ['resolver_guard fail', [{ check_name: 'resolver_guard', status: 'fail' }], true],
    ['dns_split hrdns_running false', [{ check_name: 'dns_split', status: 'ok', details: { hrdns_running: false } }], true],
    ['dns_split resolves fail', [{ check_name: 'dns_split', status: 'ok', details: { resolves: 'fail' } }], true],
    ['healthy dns checks', [{ check_name: 'dns', status: 'ok' }, { check_name: 'resolver_guard', status: 'ok' }, { check_name: 'dns_split', status: 'ok', details: { hrdns_running: true, resolves: 'ok' } }], false],
  ])('RouterDetail dnsBad matches TunnelsTab for %s', async (_label, checksList, expectedButton) => {
    mocks.checks = () => ({ checks: checksList, tunnels: [], traffic: null })
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () =>
      render(
        <AppContext.Provider value={{ mode: 'web', wide: false }}>
          <RouterDetail id={1} isAdmin onOpenDNSReset={() => {}} openSheet={() => {}} onTab={() => {}} />
        </AppContext.Provider>,
        root,
      ),
    )
    await flush()
    const hasBtn = root.textContent.includes('Проблема с DNS — открыть эталонный DNS')
    expect(hasBtn).toBe(expectedButton)
    render(null, root)
    root.remove()
  })
})
