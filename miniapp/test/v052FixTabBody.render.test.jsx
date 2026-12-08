// @vitest-environment jsdom
import { describe, it, expect, vi } from 'vitest'
import { render } from 'preact'
import { act } from 'preact/test-utils'

const mocks = vi.hoisted(() => ({ props: null, routesMounted: false }))
vi.mock('../src/screens/TunnelsTab.jsx', () => ({
  TunnelsTab: (p) => {
    mocks.props = p
    return <div class="stub" />
  },
}))
vi.mock('../src/screens/RoutesTab.jsx', () => ({
  RoutesTab: () => {
    mocks.routesMounted = true
    return <div class="stub" />
  },
}))
vi.mock('../src/screens/RouterDetail.jsx', () => ({ RouterDetail: () => <div class="stub" /> }))
vi.mock('../src/screens/DiagTab.jsx', () => ({ DiagTab: () => <div class="stub" /> }))
vi.mock('../src/screens/EventsTab.jsx', () => ({ EventsTab: () => <div class="stub" /> }))

const { TabBody } = await import('../src/screens/TabBody.jsx')
const ROUTERS = [{ id: 7, nickname: 'home', status: 'online' }]

async function flags(over) {
  const root = document.createElement('div')
  const nav = { routerID: 7, tab: 'tunnels', overlay: null, sheet: null, ...over }
  await act(async () => render(<TabBody nav={nav} dispatch={() => {}} routers={ROUTERS} isAdmin={false} />, root))
  render(null, root)
  return { cabinetOpen: mocks.props.cabinetOpen, routesOpen: mocks.props.routesOpen }
}

describe('v0.52 fix 1: слой в слое -- не закрытие родителя', () => {
  it('cabinetOpen держится на cabinet и его дочерних слоях', async () => {
    for (const overlay of ['cabinet', 'cabinetissue']) expect(await flags({ overlay })).toEqual({ cabinetOpen: true, routesOpen: false })
    expect(await flags({ overlay: null })).toEqual({ cabinetOpen: false, routesOpen: false })
  })
  it('вкладка routes рисует RoutesTab напрямую без обнуления состояния', async () => {
    mocks.routesMounted = false
    await flags({ tab: 'routes', overlay: 'routeadd' })
    expect(mocks.routesMounted).toBe(true)
    expect(await flags({ tab: 'tunnels', overlay: null })).toEqual({ cabinetOpen: false, routesOpen: false })
  })
})
