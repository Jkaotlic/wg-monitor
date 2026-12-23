// @vitest-environment jsdom
import { describe, it, expect, vi } from 'vitest'
import { render } from 'preact'
import { act } from 'preact/test-utils'

vi.mock('../src/screens/TabBody.jsx', () => ({ TabBody: () => <div class="stub-body">body</div> }))
vi.mock('../src/screens/OverlayHost.jsx', () => ({ OverlayHost: () => <div class="stub-overlay">overlay</div> }))

const { PhoneLayout } = await import('../src/ui/PhoneLayout.jsx')
const { Sheet } = await import('../src/ui/Sheet.jsx')
const { TrafficPath } = await import('../src/components/TrafficPath.jsx')
const { TabBar } = await import('../src/ui/TabBar.jsx')
const { Header } = await import('../src/ui/Header.jsx')

async function mount(node) {
  const root = document.createElement('div')
  document.body.appendChild(root)
  await act(async () => {
    render(node, root)
    await Promise.resolve()
  })
  return root
}

function firePointer(el, type, clientY, pointerId = 1) {
  const ev = new Event(type, { bubbles: true, cancelable: true })
  Object.defineProperty(ev, 'clientY', { value: clientY })
  Object.defineProperty(ev, 'pointerId', { value: pointerId })
  el.dispatchEvent(ev)
}

describe('Тактильный пульт: UI-примитивы', () => {
  it('PhoneLayout отводит фон назад при открытой шторке, а шторка остаётся снаружи .phone-stage', async () => {
    const routers = [{ id: 1, nickname: 'Дом', status: 'online' }]
    const baseNav = { routerID: 1, tab: 'tunnels', overlay: null, sheet: null, sheetSeq: 1 }

    const closed = await mount(<PhoneLayout nav={baseNav} dispatch={() => {}} routers={routers} isAdmin={false} />)
    expect(closed.querySelector('.phone-stage').classList.contains('phone-stage-receded')).toBe(false)
    closed.remove()

    const sheet = { routerID: 1, title: 'Тест', body: 'Описание', buttonLabel: 'Ок', perform: () => Promise.resolve() }
    const opened = await mount(<PhoneLayout nav={{ ...baseNav, sheet }} dispatch={() => {}} routers={routers} isAdmin={false} />)
    const stage = opened.querySelector('.phone-stage')
    const sheetLayer = opened.querySelector('.sheet-layer')
    expect(stage.classList.contains('phone-stage-receded')).toBe(true)
    expect(sheetLayer).toBeTruthy()
    expect(stage.contains(sheetLayer)).toBe(false)
    opened.remove()
  })

  it('Sheet: короткий свайп возвращает шторку, свайп > 72px закрывает', async () => {
    const onClose = vi.fn()
    const sheet = { routerID: 1, title: 'Проверка', body: 'Тест свайпа', buttonLabel: 'Ок', perform: () => Promise.resolve() }
    const root = await mount(<Sheet sheet={sheet} asleep={false} onClose={onClose} />)
    const grip = root.querySelector('.sheet-grip-zone')

    await act(async () => {
      firePointer(grip, 'pointerdown', 100)
      firePointer(grip, 'pointermove', 130)
      firePointer(grip, 'pointerup', 130)
    })
    expect(onClose).not.toHaveBeenCalled()
    expect(root.querySelector('.sheet').classList.contains('sheet-dragging')).toBe(false)

    await act(async () => {
      firePointer(grip, 'pointerdown', 100)
      firePointer(grip, 'pointermove', 220)
      firePointer(grip, 'pointercancel', 220)
    })
    expect(onClose).not.toHaveBeenCalled()
    expect(root.querySelector('.sheet').classList.contains('sheet-dragging')).toBe(false)

    await act(async () => {
      firePointer(grip, 'pointerdown', 100)
      firePointer(grip, 'pointermove', 190)
      firePointer(grip, 'pointerup', 190)
    })
    expect(onClose).toHaveBeenCalledTimes(1)
    root.remove()
  })

  it('Sheet: пока локальное действие выполняется (locked), свайп не закрывает шторку', async () => {
    const onClose = vi.fn()
    let finish
    const sheet = {
      routerID: 1,
      title: 'Сохранение',
      body: 'Ждём сервер',
      buttonLabel: 'Выполнить',
      perform: () => new Promise((resolve) => { finish = resolve }),
    }
    const root = await mount(<Sheet sheet={sheet} asleep={false} onClose={onClose} />)
    const btn = root.querySelector('.sheet-actions .btn-primary')
    await act(async () => { btn.click() })

    const grip = root.querySelector('.sheet-grip-zone')
    await act(async () => {
      firePointer(grip, 'pointerdown', 100)
      firePointer(grip, 'pointermove', 220)
      firePointer(grip, 'pointerup', 220)
    })
    expect(onClose).not.toHaveBeenCalled()

    await act(async () => { finish() })
    root.remove()
  })

  it('TrafficPath: живой поток есть у активной ветки и отсутствует у упавшей', async () => {
    const up = await mount(
      <TrafficPath
        traffic={{ mode: 'full', egress_tunnel_id: 'awg10', egress_tunnel_name: 'Амстердам' }}
        incidents={[]}
        tunnels={[{ tunnel_id: 'awg10', name: 'Амстердам', status: 'ok', run_state: 'running' }]}
        stale={false}
      />,
    )
    expect(up.querySelector('.tp-line-flow-sig')).toBeTruthy()
    expect(up.querySelector('.tp-line-flow-direct')).toBe(null)
    up.remove()

    const down = await mount(
      <TrafficPath
        traffic={{ mode: 'full', egress_tunnel_id: 'awg10', egress_tunnel_name: 'Амстердам' }}
        incidents={[{ check_name: 'tunnel_awg10' }]}
        tunnels={[{ tunnel_id: 'awg10', name: 'Амстердам', status: 'fail', run_state: 'running' }]}
        stale={false}
      />,
    )
    expect(down.querySelector('.tp-line-flow-sig')).toBe(null)
    down.remove()
  })

  it('TabBar: декоративный индикатор скрыт от скринридера и подписи вкладок не меняются', async () => {
    const root = await mount(<TabBar tabs={['tunnels', 'routes', 'dns', 'manage']} tab="routes" onTab={() => {}} />)
    const ind = root.querySelector('.tabbar-indicator')
    expect(ind).toBeTruthy()
    expect(ind.getAttribute('aria-hidden')).toBe('true')
    expect([...root.querySelectorAll('.tabbar-item')].map((b) => b.textContent.trim())).toEqual([
      'Туннели',
      'Маршруты',
      'DNS',
      'Настройки',
    ])
    root.remove()
  })

  it('TrafficPath: показывает шапку «Устройства → Роутер», свежесть и задержку в ветке VPN-туннеля', async () => {
    const root = await mount(
      <TrafficPath
        traffic={{ mode: 'full', egress_tunnel_id: 'awg10', egress_tunnel_name: 'Амстердам' }}
        incidents={[]}
        tunnels={[{ tunnel_id: 'awg10', name: 'Амстердам', status: 'ok', run_state: 'running' }]}
        stale={false}
        latencyMs={42}
        freshnessLabel="Проверено 8 с назад"
      />,
    )
    expect(root.querySelector('.traffic-path').getAttribute('role')).toBe('group')
    expect(root.querySelector('.tp-head').textContent).toContain('Устройства → Роутер')
    expect(root.querySelector('.tp-head-fresh').textContent).toBe('Проверено 8 с назад')
    expect(root.querySelector('.tp-branch-up .tp-note').textContent).toBe('42 мс · заблокированное')
    expect(root.querySelector('.tp-line-flow-sig')).toBeTruthy()
    root.remove()
  })

  it('TrafficPath: при unknown без stale точка нейтральная (не зелёная)', async () => {
    const root = await mount(
      <TrafficPath
        traffic={null}
        incidents={[]}
        tunnels={[]}
        stale={false}
        tunnelNoteOverride="проверки не загрузились"
      />,
    )
    expect(root.querySelector('.tp-dot').classList.contains('tp-dot-stale')).toBe(true)
    expect(root.querySelector('.tp-branch-unknown .tp-note').textContent).toBe('проверки не загрузились')
    expect(root.querySelector('.tp-line-flow-sig')).toBe(null)
    root.remove()
  })

  it('Header: кнопка «Парк» содержит скрытую от скринридера иконку и текст ровно «Парк»', async () => {
    const root = await mount(<Header title="Дом" onPick={() => {}} onPark={() => {}} />)
    const btn = root.querySelector('.app-header-park')
    expect(btn.querySelector('svg[aria-hidden="true"]')).toBeTruthy()
    expect(btn.textContent.trim()).toBe('Парк')
    root.remove()
  })
})
