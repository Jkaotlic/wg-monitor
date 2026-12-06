// @vitest-environment jsdom
import { describe, it, expect, vi } from 'vitest'
import { render } from 'preact'
import { act } from 'preact/test-utils'
import { respond } from '../dev/fixtures.js'

const mocks = vi.hoisted(() => ({ router: null, checks: null }))

vi.mock('../src/api.js', async (importOriginal) => ({
  ...(await importOriginal()),
  fetchRouter: () => Promise.resolve(mocks.router),
  fetchRouterChecks: () => Promise.resolve(mocks.checks),
}))

vi.mock('../src/useCommand.js', () => ({
  useCommand: () => ({ busy: false, result: null, error: null, errorCode: null, run: () => Promise.resolve(null) }),
}))

const { RouterDetail } = await import('../src/screens/RouterDetail.jsx')
const { AppContext } = await import('../src/appContext.js')

async function mount(wide, actions = {}, extraChecks = []) {
  // Фикстура роутера 1 несёт настоящие по форме тревоги (INCIDENTS).
  mocks.router = structuredClone(respond('GET', '/v1/miniapp/routers/1'))
  mocks.checks = structuredClone(respond('GET', '/v1/miniapp/routers/1/events'))
  mocks.checks.checks.push(...extraChecks)
  const root = document.createElement('div')
  document.body.appendChild(root)
  await act(async () =>
    render(
      <AppContext.Provider value={{ mode: 'web', wide }}>
        <RouterDetail id={1} openSheet={() => {}} onTab={() => {}} {...actions} />
      </AppContext.Provider>,
      root,
    ),
  )
  await act(async () => { await new Promise((r) => setTimeout(r, 0)) })
  return root
}

describe('«Сейчас» на широком экране', () => {
  it('две колонки: слева схема и плитки, справа тревоги', async () => {
    const root = await mount(true)
    const main = root.querySelector('.now-grid > .now-main')
    const side = root.querySelector('.now-grid > .now-side')
    expect(main.querySelector('.hero')).toBeTruthy()
    expect(main.querySelector('.stat-grid')).toBeTruthy()
    expect(side.textContent).toContain('Активные тревоги')
    expect(side.textContent).not.toContain('Быстрые действия')
    // «Администрирование» уехало во вкладку «Управление» (v0.41).
    expect(root.textContent).not.toContain('Администрирование')
    expect(main.textContent).not.toContain('Быстрые действия')
    // Имя роутера -- в шапке основной области, в герое не дублируется.
    expect(root.querySelector('.hero h1')).toBe(null)
    render(null, root)
    root.remove()
  })

  it('телефон: прежняя одна колонка, имя в герое', async () => {
    const root = await mount(false)
    expect(root.querySelector('.now-grid')).toBe(null)
    expect(root.querySelector('.hero h1').textContent).toBe(mocks.router.router.nickname)
    const titles = [...root.querySelectorAll('.section-title')].map((n) => n.textContent)
    expect(titles).toContain('Активные тревоги')
    expect(titles).not.toContain('Быстрые действия')
    render(null, root)
    root.remove()
  })
})

it.each([true, false])('маршруты и перевыпуск доступны с главного экрана (wide=%s)', async (wide) => {
  const onOpenRoutes = vi.fn()
  const onOpenReplace = vi.fn()
  const root = await mount(wide, { onOpenRoutes, onOpenReplace })
  try {
    const nav = root.querySelector('nav[aria-label="Управление VPN"]')
    expect(nav).toBeTruthy()
    const buttons = [...nav.querySelectorAll('button')]
    buttons.find((button) => button.textContent.includes('Маршруты')).click()
    buttons.find((button) => button.textContent.includes('Перевыпустить туннель')).click()
    expect(onOpenRoutes).toHaveBeenCalledTimes(1)
    expect(onOpenReplace).toHaveBeenCalledTimes(1)
  } finally {
    render(null, root)
    root.remove()
  }
})

it.each([
  { name: 'предупреждение', status: 'ok', details: { low: true }, isAdmin: true, visible: true },
  { name: 'критический статус без details', status: 'fail', isAdmin: true, visible: true },
  { name: 'достаточно места', status: 'ok', details: { low: false }, isAdmin: true, visible: false },
  { name: 'нет замера', status: 'ok', isAdmin: true, visible: false },
  { name: 'оператор без прав администратора', status: 'ok', details: { low: true }, isAdmin: false, visible: false },
])('быстрое действие Entware: $name', async ({ status, details, isAdmin, visible }) => {
  const onOpenSpace = vi.fn()
  const check = { check_name: 'entware_space', status, details, ts: new Date().toISOString() }
  const root = await mount(false, { isAdmin, onOpenSpace }, [check])
  try {
    const button = [...root.querySelectorAll('button')]
      .find((el) => el.textContent.includes('Мало места на накопителе Entware'))
    if (visible) {
      expect(button).toBeTruthy()
      button.click()
      expect(onOpenSpace).toHaveBeenCalledTimes(1)
    } else {
      expect(button).toBeUndefined()
    }
  } finally {
    render(null, root)
    root.remove()
  }
})
