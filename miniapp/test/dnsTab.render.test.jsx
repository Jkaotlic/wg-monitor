// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render } from 'preact'
import { act } from 'preact/test-utils'

const mocks = vi.hoisted(() => ({
  router: null,
  checks: null,
  run: null,
  onAppliedCalls: 0,
}))

vi.mock('../src/api.js', async (importOriginal) => ({
  ...(await importOriginal()),
  fetchRouter: () => Promise.resolve(mocks.router),
  fetchRouterChecks: () => Promise.resolve(mocks.checks),
  fetchRouterSettings: () => Promise.resolve({ role: 'admin', agent_version: 'v0.49.0' }),
  fetchRouterVersions: () => Promise.resolve(null),
  fetchAccess: () => Promise.resolve({ owner: null, operators: [] }),
  fetchAgentConnection: () => Promise.resolve({ awgm_url: 'https://awg.example.com' }),
  fetchRouterFacts: () => Promise.resolve({
    supported: true,
    native_dns: { lists: [{ name: 'Youtube', domains: 12, tunnel_id: 'awg10', owner: 'router' }] },
  }),
  postCommand: () => Promise.resolve({ status: 'ok', output: '{}' }),
}))

vi.mock('../src/useCommand.js', async () => {
  const { useState } = await import('preact/hooks')
  return {
    useCommand: () => {
      const [state] = useState({ busy: false, result: null, error: null, errorCode: null, sleepNote: '' })
      return {
        ...state,
        run: (...args) => {
          mocks.run?.(...args)
          return Promise.resolve(null)
        },
      }
    },
  }
})

const { DNSTab } = await import('../src/screens/DNSTab.jsx')
const { Header } = await import('../src/ui/Header.jsx')
const { ManageTab } = await import('../src/screens/ManageTab.jsx')
const { AppContext } = await import('../src/appContext.js')

const flush = () => act(async () => { await new Promise((r) => setTimeout(r, 0)) })

function cleanup(root) {
  render(null, root)
  root.remove()
}

beforeEach(() => {
  mocks.run = null
  mocks.router = { router: { id: 2, nickname: 'Дача', status: 'online', last_seen_age_sec: 15, agent_version: 'v0.60.0' } }
  mocks.checks = {
    checks: [
      {
        check_name: 'dns',
        status: 'ok',
        details: {
          endpoints_detail: [
            { target: '1.1.1.1', type: 'dot', reachable: true, rkn_status: 'clean' },
            { target: '9.9.9.9', type: 'doh', reachable: true, rkn_status: 'suspect' },
            { target: '77.88.8.8', type: 'udp', reachable: true, rkn_status: 'n/a' },
          ],
        },
      },
      { check_name: 'dns_ru', status: 'ok', details: {} },
      { check_name: 'dns_split', status: 'ok', details: { route: 'direct', zones: { ru: 'yandex_dot', 'xn--p1ai': 'yandex_dot', com: 'none' }, resolves: 'ok' } },
      { check_name: 'resolver_guard', status: 'ok', details: {} },
    ],
  }
})

describe('DNSTab: раздельный DNS, RKN-вердикты и эталонный DNS', () => {
  it('показывает статус-полоску, зоны доменного сплита, серверы DNS с RKN-статусами и блоки для админа', async () => {
    const onOpenSites = vi.fn()
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => {
      render(<DNSTab routerID={2} routerName="Дача" asleep={false} isAdmin openSheet={() => {}} onOpenSites={onOpenSites} />, root)
    })
    await flush()
    await flush()

    expect(root.querySelector('.status-strip').textContent).toContain('Раздельный DNS требует внимания')
    expect(root.querySelector('.status-strip').textContent).toContain('Сторож DNS: следит')
    expect(root.textContent).toContain('Раздельный DNS по доменным зонам')
    expect(root.textContent).toContain('.ru, .рф')
    expect(root.textContent).toContain('Яндекс, защищённое соединение')
    expect(root.textContent).toContain('.com')
    expect(root.textContent).toContain('Запросы к Яндексу, по правилам роутера, идут напрямую, мимо VPN-туннеля.')
    expect(root.textContent).toContain('Серверы DNS на роутере')
    expect(root.textContent).toContain('1.1.1.1')
    expect(root.textContent).toContain('чист')
    expect(root.textContent).toContain('9.9.9.9')
    expect(root.textContent).toContain('подмена DNS')
    expect(root.textContent).toContain('77.88.8.8')
    expect(root.textContent).toContain('не проверено')
    expect(root.textContent).toContain('Списки сайтов в самой прошивке')
    expect(root.textContent).toContain('Youtube')
    expect(root.textContent).toContain('Эталонный и резервный DNS')

    const siteBtn = [...root.querySelectorAll('button')].find((b) => b.textContent.includes('Проверить конкретный сайт в Маршрутах'))
    expect(siteBtn).toBeTruthy()
    await act(async () => siteBtn.click())
    expect(onOpenSites).toHaveBeenCalledTimes(1)

    cleanup(root)
  })

  it('скрывает сброс DNS на эталон от не-админа', async () => {
    mocks.checks = {
      checks: [
        { check_name: 'dns', status: 'ok', details: { endpoints_detail: [] } },
        { check_name: 'dns_split', status: 'ok', details: { route: 'direct', zones: { ru: 'yandex_dot' }, resolves: 'ok' } },
      ],
    }
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => {
      render(<DNSTab routerID={2} routerName="Дача" asleep={false} isAdmin={false} openSheet={() => {}} />, root)
    })
    await flush()
    await flush()

    expect(root.querySelector('.status-strip').textContent).toContain('Раздельный DNS работает')
    expect(root.textContent).toContain('Раздельный DNS по доменным зонам')
    expect(root.textContent).not.toContain('Эталонный и резервный DNS')

    cleanup(root)
  })

  it('показывает HydraRoute DNS, распределение «Что куда идёт» и сводку по facts без endpoints_detail', async () => {
    mocks.checks = {
      checks: [
        {
          check_name: 'dns',
          status: 'ok',
          facts: { resolvers: 4, resolvers_failed: 0, rkn_probed: 2, rkn_suspect: 0 },
        },
        {
          check_name: 'dns_split',
          status: 'ok',
          details: {
            engine: 'hrdns',
            hrdns_running: true,
            ru_providers: ['yandex', 'google'],
            foreign_verdict: 'cloudflare',
            foreign_providers: ['cloudflare'],
            foreign_route: 'direct',
            vpn_dns: [{ scope: 'group', name: 'vpn', iface: 'nwg0', providers: ['cloudflare'], domains: 19 }],
            route: 'direct',
            zones: { ru: 'yandex_google', su: 'yandex_google' },
            resolves: 'ok',
          },
        },
      ],
    }
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => {
      render(<DNSTab routerID={2} routerName="Дача" asleep={false} isAdmin openSheet={() => {}} />, root)
    })
    await flush()
    await flush()

    expect(root.textContent).toContain('Служба DNS: HydraRoute DNS · работает')
    expect(root.textContent).toContain('Что куда идёт')
    expect(root.textContent).toContain('Российские сайты')
    expect(root.textContent).toContain('Заграничные и остальные сайты')
    expect(root.textContent).toContain('Группа «vpn» · 19 сайтов')
    expect(root.textContent).toContain('Отвечают серверы DNS')
    expect(root.textContent).toContain('4 из 4')
    expect(root.textContent).toContain('чисто')
    expect(root.textContent).toContain('включён HydraRoute DNS')
    expect(root.textContent).not.toContain('назад назад')
    expect(root.textContent).not.toContain('Посмотреть, что изменится')

    cleanup(root)
  })

  it('Сторож DNS: fail переводится по-русски и красит шапку в проблему', async () => {
    mocks.checks = {
      checks: [
        { check_name: 'dns', status: 'ok', facts: { resolvers: 2, resolvers_failed: 0 } },
        { check_name: 'dns_split', status: 'ok', details: { route: 'direct', zones: { ru: 'yandex_dot' }, resolves: 'ok' } },
        { check_name: 'resolver_guard', status: 'fail', details: {} },
      ],
    }
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => {
      render(<DNSTab routerID={2} routerName="Дача" asleep={false} isAdmin={false} openSheet={() => {}} />, root)
    })
    await flush()
    await flush()

    expect(root.querySelector('.status-strip').textContent).toContain('Есть проблемы с DNS')
    expect(root.querySelector('.status-strip').textContent).toContain('Сторож DNS: не работает')

    cleanup(root)
  })

  it('показывает unverified предупреждение и ошибки dns и dns_ru без endpoints_detail', async () => {
    mocks.checks = {
      checks: [
        { check_name: 'dns', status: 'unknown', details: { unverified: true, error: 'HydraRoute DNS не запущен' } },
        { check_name: 'dns_ru', status: 'fail', details: { error: 'российские серверы DNS не отвечают' } },
      ],
    }
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => {
      render(<DNSTab routerID={2} routerName="Дача" asleep={false} isAdmin={false} openSheet={() => {}} />, root)
    })
    await flush()
    await flush()

    expect(root.querySelector('.status-strip').textContent).toContain('Есть проблемы с DNS')
    expect(root.textContent).toContain('HydraRoute DNS не запущен')
    expect(root.textContent).toContain('Русские DNS-апстримы: российские серверы DNS не отвечают')

    cleanup(root)
  })
})

describe('Header & ManageTab: Парк в шапке и диагностика из Настроек', () => {
  it('шапка телефона рисует кнопку Парк и подсвечивает активное состояние', async () => {
    const onPark = vi.fn()
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => {
      render(<Header title="Дача" onPick={() => {}} onPark={onPark} parkActive />, root)
    })
    const btn = root.querySelector('.app-header-park')
    expect(btn).toBeTruthy()
    expect(btn.textContent.trim()).toBe('Парк')
    expect(btn.classList.contains('app-header-park-active')).toBe(true)
    expect(btn.getAttribute('aria-pressed')).toBe('true')
    await act(async () => btn.click())
    expect(onPark).toHaveBeenCalledTimes(1)
    cleanup(root)
  })

  it('раздел «Диагностика и история» в Настройках открывает проверки и события', async () => {
    const onOpenDiag = vi.fn()
    const noop = () => {}
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => {
      render(
        <AppContext.Provider value={{ mode: 'miniapp', wide: false }}>
          <ManageTab
            routerID={2}
            routerName="Дача"
            isAdmin={false}
            openSheet={noop}
            openLayer={noop}
            onOpenDiag={onOpenDiag}
            onOpenAgentConfig={noop}
            onOpenAgentConnection={noop}
            onOpenDNSReset={noop}
            onOpenPackages={noop}
            onOpenPorthop={noop}
            onOpenSpace={noop}
          />
        </AppContext.Provider>,
        root,
      )
    })
    await flush()
    await flush()

    expect(root.textContent).toContain('Диагностика и история')
    const checksBtn = [...root.querySelectorAll('button')].find((b) => b.textContent.includes('Проверки и замеры IP'))
    const histBtn = [...root.querySelectorAll('button')].find((b) => b.textContent.includes('История событий'))
    expect(checksBtn).toBeTruthy()
    expect(histBtn).toBeTruthy()
    await act(async () => checksBtn.click())
    await act(async () => histBtn.click())
    expect(onOpenDiag).toHaveBeenNthCalledWith(1, 'now')
    expect(onOpenDiag).toHaveBeenNthCalledWith(2, 'history')
    cleanup(root)
  })
})
