import { describe, it, expect } from 'vitest'
import { TABS, PARK_TAB, barTabs, tabLabel, barLabel, normalizeTab, navReducer, MANAGE_FOCUS } from '../src/nav.js'
import { navFromURL, urlFromNav } from '../src/navUrl.js'

const IDS = [7, 9]
const at = (search, opts) => navFromURL(search, IDS, opts)

describe('v0.52 → v0.69: вкладки 4+1', () => {
  it('ключи вкладок роутера и подписи', () => {
    expect(TABS).toEqual(['tunnels', 'routes', 'dns', 'manage'])
    expect(TABS.map(tabLabel)).toEqual(['Туннели', 'Маршруты', 'DNS', 'Настройки'])
    expect(tabLabel(PARK_TAB)).toBe('Парк')
    expect(barLabel('tunnels')).toBe('Туннели')
  })
  it('нижняя панель без «Роутеры» и без Парка (он в шапке/колонке)', () => {
    expect(barTabs({ isAdmin: false, routerID: 7 })).toEqual(TABS)
    expect(barTabs({ isAdmin: true, routerID: 7 })).toEqual(TABS)
    expect(barTabs({ isAdmin: true, routerID: null })).toEqual([PARK_TAB])
    for (const isAdmin of [true, false]) {
      for (const routerID of [null, 7]) expect(barTabs({ isAdmin, routerID })).not.toContain('fleet')
    }
  })
  it('псевдонимы старых вкладок', () => {
    expect(normalizeTab('router')).toBe('tunnels')
    expect(normalizeTab('routes')).toBe('routes')
    expect(normalizeTab('diag')).toBe('manage')
    expect(normalizeTab('events')).toBe('manage')
  })
})

describe('«Проверки» с видом «Что было» в слое diag', () => {
  const base = { routerID: 7, tab: 'tunnels', overlay: null, sheet: null }
  it('вкладка events открывает «Проверки и события» на «Что было»', () => {
    expect(navReducer(base, { type: 'tab', tab: 'events' })).toEqual({ ...base, tab: 'manage', overlay: 'diag', diagView: 'history' })
  })
  it('переход на другую вкладку сбрасывает diagView', () => {
    const left = navReducer({ ...base, tab: 'manage', overlay: 'diag', diagView: 'history' }, { type: 'tab', tab: 'tunnels' })
    expect('diagView' in left).toBe(false)
    expect(left.overlay).toBe(null)
  })
  it('сегмент переключает вид в «Проверках» или на «Настройках»', () => {
    const diag = { ...base, tab: 'manage', overlay: 'diag' }
    expect(navReducer(diag, { type: 'diagView', view: 'history' }).diagView).toBe('history')
    expect('diagView' in navReducer({ ...diag, diagView: 'history' }, { type: 'diagView', view: 'now' })).toBe(false)
    expect(navReducer(base, { type: 'diagView', view: 'history' })).toBe(base)
  })
  it('смена роутера с «Что было» держит вид в оверлее diag, на другую вкладку -- нет', () => {
    const s = navReducer({ ...base, tab: 'manage', overlay: 'diag', diagView: 'history' }, { type: 'router', id: 9, keepTab: true })
    expect(s).toMatchObject({ routerID: 9, tab: 'manage', overlay: 'diag', diagView: 'history' })
    expect('diagView' in navReducer({ ...base, tab: 'manage', overlay: 'diag', diagView: 'history' }, { type: 'router', id: 9 })).toBe(false)
  })
})

describe('разделы «Настроек»', () => {
  it('старые ссылки и слои раскрывают нужные разделы', () => {
    expect(MANAGE_FOCUS).toEqual({ settings: 'agent', admin: 'service', packages: 'service', porthop: 'service', space: 'service', agentcfg: 'agent', agentconn: 'agent' })
  })
  it('переход в раздел с «Туннелей» (плашка обслуживания)', () => {
    const s = navReducer({ routerID: 7, tab: 'tunnels', overlay: null, sheet: null }, { type: 'manage', section: 'service' })
    expect(s).toMatchObject({ tab: 'manage', manageFocus: 'service', overlay: null, sheet: null })
  })
})

// Приёмка спеки: ссылки из уже отправленных тревог открывают осмысленный экран.
const OLD_LINKS = [
  ['?router=7', { tab: 'tunnels', overlay: null }],
  ['?router=7&tab=router', { tab: 'tunnels', overlay: null }],
  ['?router=7&tab=tunnels', { tab: 'tunnels' }],
  ['?router=7&tab=routes', { tab: 'routes', overlay: null }],
  ['?router=7&tab=dns', { tab: 'dns', overlay: null }],
  ['?router=7&tab=diag', { tab: 'manage', overlay: 'diag' }],
  ['?router=7&tab=events', { tab: 'manage', overlay: 'diag', diagView: 'history' }],
  ['?router=7&tab=manage', { tab: 'manage' }],
  ['?router=7&open=settings', { tab: 'manage', manageFocus: 'agent' }],
  ['?router=7&open=admin', { tab: 'manage', manageFocus: 'service' }],
  ['?router=7&open=routes', { tab: 'routes', overlay: null }],
  ['?router=7&tab=router&open=routes', { tab: 'routes', overlay: null }],
  ['?router=7&open=dnsreset', { tab: 'dns', overlay: null }],
  ['?router=7&tab=tunnels&open=cabinet', { tab: 'tunnels', overlay: 'cabinet' }],
  ['?router=7&open=agentcfg', { overlay: 'agentcfg' }],
  ['?router=7&open=agentconn', { overlay: 'agentconn' }],
  ['?router=7&open=packages', { overlay: 'packages' }],
  ['?router=7&open=porthop', { overlay: 'porthop' }],
  ['?router=7&open=space', { overlay: 'space' }],
]

describe('старые ссылки из тревог', () => {
  it.each(OLD_LINKS)('%s', (search, want) => {
    expect(at(search)).toMatchObject({ routerID: 7, ...want })
  })
  it('2–5 роутеров, красный роутер в другом месте: ссылка на конкретный роутер всё равно выигрывает', () => {
    const routers = [
      { id: 7, nickname: 'Дача', status: 'online', reach: 'online', last_seen_age_sec: 30 },
      { id: 9, nickname: 'Офис', status: 'offline', reach: 'offline', last_seen_age_sec: 4000 },
    ]
    expect(at('?router=7&open=routes', { routers })).toMatchObject({ routerID: 7, tab: 'routes', overlay: null })
    expect(at('?router=7', { routers })).toMatchObject({ routerID: 7, tab: 'tunnels', overlay: null })
  })
  it('роутер, к которому нет доступа (не админ): список, а не чужой роутер и не слой', () => {
    const s = at('?router=99&open=routes', { isAdmin: false })
    expect(s).toMatchObject({ routerID: null, overlay: 'fleet' })
  })
  it('админские ссылки Парка', () => {
    expect(at('?tab=park', { isAdmin: true })).toMatchObject({ routerID: null, tab: 'park', overlay: null })
    expect(at('?router=7&tab=park', { isAdmin: true })).toMatchObject({ routerID: 7, tab: 'park' })
    expect(at('?tab=park&open=selfhosted', { isAdmin: true })).toMatchObject({ tab: 'park', overlay: 'selfhosted' })
  })
  it('«Что было» пишется в адрес как tab=events и читается обратно', () => {
    const s = { routerID: 7, tab: 'manage', overlay: 'diag', diagView: 'history', sheet: null }
    expect(urlFromNav(s)).toBe('?router=7&tab=events')
    expect(urlFromNav(at(urlFromNav(s)))).toBe('?router=7&tab=events')
    expect(urlFromNav({ routerID: 7, tab: 'manage', overlay: 'diag', sheet: null })).toBe('?router=7&tab=diag')
  })
})
