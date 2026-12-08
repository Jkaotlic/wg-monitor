// @vitest-environment jsdom
import { describe, it, expect, beforeEach } from 'vitest'
import { render } from 'preact'
import { useReducer } from 'preact/hooks'
import { act } from 'preact/test-utils'
import { navReducer } from '../src/nav.js'
import { navFromURL } from '../src/navUrl.js'
import { useNavURL } from '../src/useNavURL.js'

const IDS = [3, 7]
let api = null

function Probe({ enabled }) {
  const [nav, dispatch] = useReducer(navReducer, navFromURL(window.location.search, IDS))
  useNavURL({ enabled, nav, dispatch, routerIDs: IDS })
  api = { nav, dispatch }
  return null
}

async function mount(enabled = true) {
  const root = document.createElement('div')
  await act(async () => render(<Probe enabled={enabled} />, root))
  return root
}

beforeEach(() => {
  window.history.replaceState(null, '', '/dashboard/?router=7&tab=diag')
})

describe('useNavURL', () => {
  it('первая синхронизация не добавляет запись истории', async () => {
    const before = window.history.length
    const root = await mount()
    expect(window.location.pathname + window.location.search).toBe('/dashboard/?router=7&tab=diag')
    expect(window.history.length).toBe(before)
    render(null, root)
  })

  it('смена вкладки и оверлея -- pushState, лист адрес не меняет', async () => {
    const root = await mount()
    try {
      const before = window.history.length
      await act(async () => api.dispatch({ type: 'tab', tab: 'routes' }))
      expect(window.location.search).toBe('?router=7&tab=routes')
      await act(async () => api.dispatch({ type: 'overlay', overlay: 'agentcfg' }))
      expect(window.location.search).toBe('?router=7&tab=routes&open=agentcfg')
      expect(window.history.length).toBe(before + 2)
      await act(async () => api.dispatch({ type: 'sheet', sheet: { title: 'Точно?' } }))
      expect(window.location.search).toBe('?router=7&tab=routes&open=agentcfg')
      // Лист адрес не меняет, но кладёт запись-метку: «назад» браузера закрывает его (A1.4).
      expect(window.history.length).toBe(before + 3)
    } finally {
      render(null, root)
    }
  })

  it('/dashboard/login после входа заменяется на /dashboard/ с тем же местом', async () => {
    window.history.replaceState(null, '', '/dashboard/login?router=3')
    const root = await mount()
    try {
      expect(window.location.pathname + window.location.search).toBe('/dashboard/?router=3')
    } finally {
      render(null, root)
    }
  })

  it('«назад» браузера над закреплённым мастером: навигация на месте, адрес возвращён', async () => {
    const root = await mount()
    try {
      await act(async () => api.dispatch({ type: 'overlay', overlay: 'selfhosted' }))
      await act(async () => api.dispatch({ type: 'overlay', overlay: 'provision', params: { returnTo: 'selfhosted' } }))
      await act(async () => api.dispatch({ type: 'pin', pinned: true }))
      const pinnedNav = api.nav
      window.history.replaceState(null, '', '/dashboard/?router=7&tab=manage')
      await act(async () => window.dispatchEvent(new PopStateEvent('popstate')))
      expect(api.nav).toBe(pinnedNav)
      expect(window.location.search).toBe('?router=7&tab=manage&open=selfhosted')
    } finally {
      await act(async () => api.dispatch({ type: 'pin', pinned: false }))
      render(null, root)
    }
  })

  it('popstate перечитывает навигацию из адреса', async () => {
    const root = await mount()
    window.history.replaceState(null, '', '/dashboard/?router=3&open=agentcfg')
    await act(async () => window.dispatchEvent(new PopStateEvent('popstate')))
    expect(api.nav.routerID).toBe(3)
    expect(api.nav.overlay).toBe('agentcfg')
    // Старая ссылка на «Обслуживание» -- вкладка «Управление».
    window.history.replaceState(null, '', '/dashboard/?router=3&open=admin')
    await act(async () => window.dispatchEvent(new PopStateEvent('popstate')))
    expect(api.nav.tab).toBe('manage')
    expect(api.nav.overlay).toBe(null)
    expect(window.location.search).toBe('?router=3&tab=manage')
    render(null, root)
  })

  it('popstate на нормализуемый адрес -- замена, а не новая запись: «вперёд» не стирается', async () => {
    const root = await mount()
    const before = window.history.length
    window.history.replaceState(null, '', '/dashboard/?router=99&tab=diag')
    await act(async () => window.dispatchEvent(new PopStateEvent('popstate')))
    // Роутера 99 нет -- адрес приводится к списку, но истории не прибавляется.
    expect(api.nav.routerID).toBe(null)
    expect(window.location.pathname + window.location.search).toBe('/dashboard/')
    expect(window.history.length).toBe(before)
    // Следующее обычное действие снова пишет запись.
    await act(async () => api.dispatch({ type: 'router', id: 3 }))
    expect(window.location.search).toBe('?router=3')
    expect(window.history.length).toBe(before + 1)
    render(null, root)
  })

  it('popstate с псевдонимом tab=router -- адрес заменяется без tab=tunnels', async () => {
    const root = await mount()
    try {
      const before = window.history.length
      window.history.replaceState(null, '', '/dashboard/?router=7&tab=router')
      await act(async () => window.dispatchEvent(new PopStateEvent('popstate')))
      expect(window.location.search).toBe('?router=7')
      expect(window.history.length).toBe(before)
    } finally {
      render(null, root)
    }
  })

  it('выключенный (Telegram) адрес не трогает', async () => {
    window.history.replaceState(null, '', '/miniapp/?router=7')
    const root = await mount(false)
    await act(async () => api.dispatch({ type: 'tab', tab: 'events' }))
    expect(window.location.pathname + window.location.search).toBe('/miniapp/?router=7')
    render(null, root)
  })
})

describe('useNavURL: главный экран при «назад» (N1)', () => {
  const ROUTERS = [
    { id: 3, nickname: 'a', status: 'online', reach: 'online', last_seen_age_sec: 30 },
    { id: 7, nickname: 'b', status: 'alert', reach: 'online', last_seen_age_sec: 30 },
  ]
  let probe = null
  function ProbeR() {
    const [nav, dispatch] = useReducer(navReducer, navFromURL('?router=3', IDS))
    useNavURL({ enabled: true, nav, dispatch, routerIDs: IDS, routers: ROUTERS })
    probe = { nav }
    return null
  }
  it('«назад» на голый адрес открывает роутер в тревоге, а не первый', async () => {
    window.history.replaceState(null, '', '/dashboard/?router=3')
    const root = document.createElement('div')
    await act(async () => render(<ProbeR />, root))
    window.history.replaceState(null, '', '/dashboard/')
    await act(async () => window.dispatchEvent(new PopStateEvent('popstate')))
    expect(probe.nav.routerID).toBe(7)
    render(null, root)
  })
})
