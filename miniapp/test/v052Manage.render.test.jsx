// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render } from 'preact'
import { act } from 'preact/test-utils'

const mocks = vi.hoisted(() => ({ settings: null, versions: null, settingsFn: null }))
vi.mock('../src/api.js', async (importOriginal) => ({
  ...(await importOriginal()),
  fetchRouterSettings: () => (mocks.settingsFn ? mocks.settingsFn() : Promise.resolve(mocks.settings)),
  fetchRouterChecks: () => Promise.resolve({ checks: [], tunnels: [] }),
  fetchRouterVersions: () => Promise.resolve(mocks.versions),
  fetchAccess: () => Promise.resolve({ owner: null, operators: [] }),
  fetchAgentConnection: () => Promise.resolve({ awgm_url: 'https://awg.example.com' }),
  fetchRouterFacts: () => Promise.resolve(null),
}))
const { ManageTab } = await import('../src/screens/ManageTab.jsx')
const { AppContext } = await import('../src/appContext.js')

const noop = () => {}
const flush = () => act(async () => { await new Promise((r) => setTimeout(r, 0)) })
const button = (root, text) => [...root.querySelectorAll('button')].find((b) => b.textContent.trim() === text)
async function manage(isAdmin, focusGroup = null, routerName = 'home') {
  const root = document.createElement('div')
  document.body.appendChild(root)
  await act(async () =>
    render(
      <AppContext.Provider value={{ mode: 'miniapp', wide: false }}>
        <ManageTab routerID={2} routerName={routerName} isAdmin={isAdmin} focusGroup={focusGroup} openSheet={noop} openLayer={noop} onOpenAgentConfig={noop} onOpenAgentConnection={noop} onOpenDNSReset={noop} onOpenPackages={noop} onOpenPorthop={noop} onOpenSpace={noop} />
      </AppContext.Provider>,
      root,
    ),
  )
  await flush()
  await flush()
  return root
}
const cleanup = (root) => {
  render(null, root)
  root.remove()
}

beforeEach(() => {
  mocks.settings = { role: 'admin', agent_version: 'v0.47.0', panel_known: true, panel_scope: 'public', panel_url: 'https://awg.example.com' }
  mocks.versions = null
  mocks.settingsFn = null
})

const groups = (root) => [...root.querySelectorAll('.settings-panel.manage-group')].map((d) => d.id)
const titles = (root) => [...root.querySelectorAll('.settings-panel.manage-group .manage-group-title')].map((t) => t.textContent)

describe('открытый каталог «Настроек»', () => {
  it('админ: все группы открыты сразу без чипов-якорей и без справки «Что умеет»', async () => {
    const root = await manage(true)
    expect(groups(root)).toEqual(['mg-people', 'mg-agent', 'mg-service', 'mg-danger'])
    expect(titles(root)).toEqual(['Люди и уведомления', 'Роутер и агент', 'Обслуживание', 'Опасное'])
    expect(root.querySelector('details.manage-group')).toBe(null)
    expect(root.querySelector('.manage-anchors')).toBe(null)
    expect(root.querySelectorAll('.btn-primary')).toHaveLength(0)
    expect(root.querySelector('details.danger-zone')).toBe(null)
    cleanup(root)
  })
  it('дом каждого пункта', async () => {
    const root = await manage(true, 'service')
    const service = root.querySelector('#mg-service')
    for (const t of ['Сверить версии', 'Проверить прошивку', 'Перезагрузить роутер', 'Перезапустить awg-manager', 'Обновить пакеты Entware', 'Открыть смену порта', 'Открыть свободное место', 'Открыть пакеты по расписанию', 'Открыть эталонный DNS']) {
      expect(button(service, t), t).toBeTruthy()
    }
    expect(button(service, 'Перезапустить HydraRoute')).toBeUndefined()
    expect(root.querySelector('#mg-people').textContent).toContain('Уведомления о роутере')
    expect(root.querySelector('#mg-people #mg-access')).toBeTruthy()
    const agent = root.querySelector('#mg-agent')
    expect(agent.textContent).toContain('Панель роутера')
    expect(agent.textContent).toContain('Опрос и тревоги')
    expect(button(agent, 'Открыть настройки агента')).toBeTruthy()
    expect(button(agent, 'Открыть подключение агента')).toBeTruthy()
    expect(button(root.querySelector('#mg-danger'), 'Перенаправить агента')).toBeTruthy()
    cleanup(root)
  })
  it('оператор: «Перезагрузить роутер» постоянно, без плашки; админских пунктов нет', async () => {
    mocks.settings = { role: 'operator', agent_version: 'v0.47.0' }
    mocks.versions = { rows: [], unknown: [] }
    const root = await manage(false, 'service')
    expect(button(root.querySelector('#mg-service'), 'Перезагрузить роутер')).toBeTruthy()
    expect(root.querySelector('#mg-danger')).toBe(null)
    expect(root.querySelector('#mg-access')).toBe(null)
    expect(root.querySelector('#mg-agent').textContent).not.toContain('Панель роутера')
    cleanup(root)
  })
  it('«Опрос и тревоги»: сноски «у бота» больше нет', async () => {
    mocks.settings = { role: 'owner', agent_version: 'v0.47.0' }
    const root = await manage(false, 'agent')
    expect(root.textContent).not.toContain('там, где он запущен')
    expect(root.textContent).toContain('Эти числа меняет администратор')
    cleanup(root)
  })
  it('справка «Что умеет приложение» удалена для краткости', async () => {
    const admin = await manage(true)
    expect(admin.textContent).not.toContain('Что умеет приложение')
    cleanup(admin)
    const owner = await manage(false)
    expect(owner.textContent).not.toContain('Парк —')
    cleanup(owner)
  })
  it('усталость/прошивка красит итог «Обслуживания»: прошивка -- danger, перезагрузка -- warn', async () => {
    mocks.versions = { installed: { awgmgr: '2.19.9' }, rows: [{ component: 'firmware', available: '5.03', installed: '5.02' }], reboot_hint: true }
    const root = await manage(true)
    expect(root.querySelector('#mg-service .fold-note').className).toContain('fold-note-danger')
    cleanup(root)
    mocks.versions = { installed: { awgmgr: '2.19.9' }, rows: [], reboot_hint: true }
    const warn = await manage(true)
    expect(warn.querySelector('#mg-service .fold-note').className).toContain('fold-note-warn')
    expect(warn.querySelector('#mg-service').textContent).toContain('Перезагрузить роутер')
    cleanup(warn)
  })
  it('без права обслуживания: ни «Перезагрузить роутер», ни админских пунктов', async () => {
    mocks.settings = { role: 'viewer' }
    const root = await manage(false)
    expect(button(root, 'Перезагрузить роутер')).toBeUndefined()
    expect(root.querySelector('#mg-access')).toBe(null)
    cleanup(root)
  })
  it('настройки ещё грузятся -- «агент старый» не выдумывается', async () => {
    mocks.settings = null
    const root = await manage(true)
    expect(root.textContent).not.toContain('агент старый')
    cleanup(root)
  })
  it('пустые версии -- один блок с одной «Сверить версии», без «сведений нет»', async () => {
    mocks.versions = { installed: {}, unknown: [{ reason: 'no_snapshot' }], rows: [] }
    const root = await manage(true, 'service')
    const service = root.querySelector('#mg-service')
    expect(service.textContent.split('Версии ещё не получены').length - 1).toBe(1)
    expect(service.textContent).not.toContain('сведений нет')
    expect([...service.querySelectorAll('button')].filter((b) => b.textContent.trim() === 'Сверить версии')).toHaveLength(1)
    cleanup(root)
  })
  it('владелец: без «Эталонного DNS», смены порта, места и доступа, «Панель роутера» в «Роутер и агент»', async () => {
    mocks.settings = { role: 'owner', agent_version: 'v0.47.0', panel_known: true, panel_scope: 'public', panel_url: 'https://awg.example.com' }
    const root = await manage(false, 'agent')
    expect(root.textContent).not.toContain('Эталонный DNS')
    expect(root.textContent).not.toContain('Смена порта при блокировке')
    expect(root.textContent).not.toContain('Свободное место')
    expect(root.querySelector('#mg-access')).toBe(null)
    expect(root.querySelector('#mg-danger')).toBe(null)
    expect(root.querySelector('#mg-agent').textContent).toContain('Панель роутера')
    cleanup(root)
  })
  it('настройки не прочитались (отказ) -- «агент старый» не выдумывается, пустого раздела нет', async () => {
    mocks.settingsFn = () => Promise.reject(new Error('boom'))
    const admin = await manage(true)
    expect(admin.textContent).not.toContain('агент старый')
    expect(admin.querySelector('#mg-service')).toBeTruthy()
    cleanup(admin)
    // Оператору без настроек в «Роутер и агент» показывать нечего: раздела нет.
    const operator = await manage(false)
    expect(operator.querySelector('#mg-agent')).toBe(null)
    cleanup(operator)
  })
  it('без имени роутера нет пустого блока «Перезагрузка роутера»', async () => {
    mocks.settings = { role: 'operator', agent_version: 'v0.47.0' }
    const root = await manage(false, 'service', '')
    expect(root.textContent).not.toContain('Перезагрузка роутера')
    expect(button(root, 'Перезагрузить роутер')).toBeUndefined()
    cleanup(root)
    // С плашкой «нужна перезагрузка» блок остаётся: у плашки есть что сказать.
    mocks.versions = { installed: {}, rows: [], reboot_hint: 'kmod' }
    const banner = await manage(false, 'service', '')
    expect(banner.textContent).toContain('Перезагрузка роутера')
    cleanup(banner)
  })
})
