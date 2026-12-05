// @vitest-environment jsdom
import { beforeEach, describe, it, expect, vi } from 'vitest'
import { render } from 'preact'
import { act } from 'preact/test-utils'

const SNAP = {
  tunnels: [{ id: 'awg10', name: 'vpn-nl', type: 'managed', status: 'running', enabled: true, has_handshake: true, handshake_age_sec: 30 }],
  policies: [{ name: 'Policy0', active_tunnel_id: 'awg10', interfaces: [] }],
}
const WITH_RESERVE = {
  tunnels: [...SNAP.tunnels, { id: 'awg14', name: 'vpn-de', type: 'managed', status: 'running', enabled: true, has_handshake: true, handshake_age_sec: 30 }],
  policies: [{ ...SNAP.policies[0], interfaces: [{ tunnel_id: 'awg10' }, { tunnel_id: 'awg14' }] }],
}
const api = vi.hoisted(() => ({ tunnels: [], startReplace: vi.fn(() => Promise.resolve({ steps: [] })) }))
vi.mock('../src/api.js', async (importOriginal) => ({
  ...(await importOriginal()),
  fetchRouterChecks: () => Promise.resolve({ checks: [], tunnels: [{ tunnel_id: 'awg10', status: 'ok', run_state: 'running' }] }),
  fetchRouterChecksWithIncidents: () => Promise.resolve({ incidents: [], tunnels: api.tunnels }),
  fetchRouterSettings: () => Promise.resolve({ role: 'owner' }),
  fetchAwg3Issuable: () => Promise.resolve({ panels: [] }),
  fetchRouterFacts: () => Promise.resolve(null),
  fetchVPNAccounts: () => Promise.resolve({ accounts: [] }),
  fetchReplaceStatus: () => Promise.resolve(null),
  startReplace: api.startReplace,
}))
const CMD = vi.hoisted(() => ({ value: null }))
vi.mock('../src/useCommand.js', () => ({ useCommand: () => CMD.value }))
function setSnapshot(snapshot) {
  CMD.value = { busy: false, result: { status: 'ok', output: JSON.stringify(snapshot) }, error: null, errorCode: null, run: () => Promise.resolve(null) }
}
beforeEach(() => {
  setSnapshot(SNAP)
  api.tunnels = SNAP.tunnels.map(({ id }) => ({ tunnel_id: id, status: 'ok' }))
  api.startReplace.mockClear()
})

const { TunnelsTab } = await import('../src/screens/TunnelsTab.jsx')
const flush = () => act(async () => { await new Promise((r) => setTimeout(r, 0)) })

async function mount(props) {
  const root = document.createElement('div')
  document.body.appendChild(root)
  await act(async () => render(<TunnelsTab routerID={4} asleep={false} openSheet={() => {}} {...props} />, root))
  await flush()
  return root
}
const cleanup = (root) => {
  render(null, root)
  root.remove()
}
const replaceButton = (root) => [...root.querySelectorAll('.overlay button')].find((b) => b.textContent.trim() === 'Заменить конфиг')

async function selectReplacementConfig(root) {
  const field = root.querySelector('#replace-conf-text')
  await act(async () => {
    field.value = '[Interface]\nPrivateKey = k\n[Peer]\nPublicKey = p\nEndpoint = 198.51.100.5:51820\n'
    field.dispatchEvent(new Event('input', { bubbles: true }))
  })
  const useConf = [...root.querySelectorAll('button')].find((b) => b.textContent.trim() === 'Использовать свой .conf')
  await act(async () => useConf.click())
}

async function submitReplacement(root) {
  await selectReplacementConfig(root)
  await act(async () => replaceButton(root).click())
}

describe('v0.52: слои «VPN-туннелей» -- через навигацию', () => {
  it('строка списка открывает слой tunnel с id, а не локальный экран', async () => {
    const calls = []
    const root = await mount({ layer: null, layerParams: {}, openLayer: (o, p) => calls.push([o, p]), closeLayer: () => {} })
    const row = [...root.querySelectorAll('.list-row')].find((r) => r.textContent.includes('vpn-nl'))
    await act(async () => row.click())
    expect(calls).toEqual([['tunnel', { tunnelID: 'awg10' }]])
    expect(root.querySelector('.overlay')).toBe(null)
    cleanup(root)
  })

  it('layer=tunnel рисует экран VPN-туннеля; «Назад» зовёт closeLayer', async () => {
    let closed = 0
    const root = await mount({ layer: 'tunnel', layerParams: { tunnelID: 'awg10' }, openLayer: () => {}, closeLayer: () => closed++ })
    expect(root.querySelector('.overlay-title').textContent).toBe('VPN-туннель')
    await act(async () => root.querySelector('.overlay-back').click())
    expect(closed).toBe(1)
    cleanup(root)
  })

  it('«Заменить конфиг» живёт в экране работающего VPN-туннеля и открывает слой replace', async () => {
    const calls = []
    const root = await mount({ layer: 'tunnel', layerParams: { tunnelID: 'awg10' }, openLayer: (o, p) => calls.push([o, p]), closeLayer: () => {} })
    const btn = [...root.querySelectorAll('.overlay button')].find((b) => b.textContent.trim() === 'Заменить конфиг')
    await act(async () => btn.click())
    expect(calls[0][0]).toBe('replace')
    expect(calls[0][1]).toMatchObject({ tunnel: { id: 'awg10' }, policyName: 'Policy0', returnTo: 'tunnel', returnParams: { tunnelID: 'awg10' } })
    cleanup(root)
  })

  it.each(['', 'Office'])('замена awg14 отправляет только его активную политику %j', async (policyName) => {
    setSnapshot(policyName ? { ...WITH_RESERVE, policies: [...WITH_RESERVE.policies, { name: policyName, active_tunnel_id: 'awg14' }] } : WITH_RESERVE)
    api.tunnels.push({ tunnel_id: 'awg14', status: 'ok' })
    const calls = []
    const tunnel = await mount({ layer: 'tunnel', layerParams: { tunnelID: 'awg14' }, openLayer: (...args) => calls.push(args) })
    try {
      await act(async () => replaceButton(tunnel).click())
      expect(calls[0]).toMatchObject(['replace', { tunnel: { id: 'awg14' }, policyName }])
      const root = await mount({ layer: 'replace', layerParams: calls[0][1] })
      try {
        await submitReplacement(root)
        expect(api.startReplace).toHaveBeenCalledExactlyOnceWith(4, expect.objectContaining({
          old_tunnel_id: 'awg14', policy_name: policyName, rebind_rules: true,
        }))
      } finally {
        cleanup(root)
      }
    } finally {
      cleanup(tunnel)
    }
  })

  it('туннель из снимка без строки проверки нельзя перевыпустить', async () => {
    setSnapshot(WITH_RESERVE)
    const root = await mount({ layer: 'tunnel', layerParams: { tunnelID: 'awg14' }, openLayer: () => {} })
    try {
      expect(root.textContent).toContain('vpn-de')
      expect(replaceButton(root)).toBeUndefined()
    } finally {
      cleanup(root)
    }
  })

  it('политика из параметров мастера проверяется по текущему снимку', async () => {
    setSnapshot(WITH_RESERVE)
    api.tunnels.push({ tunnel_id: 'awg14', status: 'ok' })
    const root = await mount({ layer: 'replace', layerParams: { tunnel: { id: 'awg14', name: 'vpn-de' }, policyName: 'Policy0' } })
    try {
      await submitReplacement(root)
      expect(api.startReplace).toHaveBeenCalledExactlyOnceWith(4, expect.objectContaining({
        old_tunnel_id: 'awg14', policy_name: '', rebind_rules: true,
      }))
    } finally {
      cleanup(root)
    }
  })

  it('сохранённая в мастере цель без строки проверки не запускает замену', async () => {
    setSnapshot(WITH_RESERVE)
    const root = await mount({ layer: 'replace', layerParams: { tunnel: { id: 'awg14', name: 'vpn-de' }, policyName: '' } })
    try {
      await selectReplacementConfig(root)
      expect(replaceButton(root).disabled).toBe(true)
      await act(async () => replaceButton(root).click())
      expect(api.startReplace).not.toHaveBeenCalled()
    } finally {
      cleanup(root)
    }
  })

  it('layer=replace и layer=confimport рисуют свои экраны', async () => {
    const r1 = await mount({ layer: 'replace', layerParams: { tunnel: { id: 'awg10', title: 'vpn-nl' }, policyName: 'Policy0' }, openLayer: () => {}, closeLayer: () => {} })
    expect(r1.querySelector('.overlay-title').textContent).toBe('Заменить конфиг')
    cleanup(r1)
    const r2 = await mount({ layer: 'confimport', layerParams: {}, openLayer: () => {}, closeLayer: () => {} })
    expect(r2.querySelector('.overlay-title').textContent).toBe('Загрузить конфиг .conf')
    cleanup(r2)
  })

  it('fix 1: переход из родителя в дочерний слой не перечитывает снимок, закрытие родителя -- один раз', async () => {
    const runs = []
    CMD.value = { ...CMD.value, run: (...a) => { runs.push(a); return Promise.resolve(null) } }
    const root = document.createElement('div')
    document.body.appendChild(root)
    const draw = (props) => act(async () => render(<TunnelsTab routerID={4} asleep={false} openSheet={() => {}} layer={null} layerParams={{}} openLayer={() => {}} closeLayer={() => {}} {...props} />, root))
    await draw({ cabinetOpen: true })
    await flush()
    const before = runs.length
    await draw({ cabinetOpen: true })
    await draw({ cabinetOpen: true })
    expect(runs.length).toBe(before)
    await draw({ cabinetOpen: false })
    expect(runs.length).toBe(before + 1)
    cleanup(root)
  })

  it('строк «Загрузить конфиг .conf» и «Заменить конфиг VPN-туннеля» на вкладке больше нет', async () => {
    const root = await mount({ layer: null, layerParams: {}, openLayer: () => {}, closeLayer: () => {} })
    expect(root.textContent).not.toContain('Заменить конфиг VPN-туннеля')
    expect([...root.querySelectorAll('.list-row')].some((r) => r.textContent.includes('Загрузить конфиг .conf'))).toBe(false)
    cleanup(root)
  })
})
