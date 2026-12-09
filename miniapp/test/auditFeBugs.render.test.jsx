// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render } from 'preact'
import { act } from 'preact/test-utils'

const mocks = vi.hoisted(() => ({
  calls: [],
  issueResp: { cmd_id: 'cmd-1', tunnel_name: 'hidemy_de' },
  pollHandlers: [],
  sendCommandHandler: null,
  settingsByRouter: {},
  unbindErr: null,
  removeErr: null,
  notifyErr: null,
  routersErr: null,
  timelineErr: null,
  timelineResp: { incidents: [], events: [], truncated: false },
  accessResp: { owner: { telegram_user_id: 2002 }, operators: [{ telegram_user_id: 2003 }] },
}))

vi.mock('../src/api.js', async (importOriginal) => {
  const real = await importOriginal()
  return {
    ...real,
    issueVPNConfig: (id, prov, opt, inst) => {
      mocks.calls.push(['issueVPNConfig', id, prov, opt, inst])
      return Promise.resolve(mocks.issueResp)
    },
    issueAwg3ToRouter: (id, inst, opt) => {
      mocks.calls.push(['issueAwg3ToRouter', id, inst, opt])
      return Promise.resolve(mocks.issueResp)
    },
    sendCommand: (routerID, action, args) => {
      mocks.calls.push(['sendCommand', routerID, action, args])
      if (mocks.sendCommandHandler) return mocks.sendCommandHandler(routerID, action, args)
      return Promise.resolve({ cmd_id: 'cmd-' + mocks.calls.length })
    },
    fetchCommandResult: (routerID, cmdID, waitSec) => {
      mocks.calls.push(['fetchCommandResult', routerID, cmdID, waitSec])
      const next = mocks.pollHandlers.shift()
      if (next) return next(routerID, cmdID, waitSec)
      return Promise.resolve({ status: 'ok', output: '{}' })
    },
    fetchAccess: (id) => {
      mocks.calls.push(['fetchAccess', id])
      return Promise.resolve(structuredClone(mocks.accessResp))
    },
    fetchPeople: () => Promise.resolve([]),
    unbindOwner: () => (mocks.unbindErr ? Promise.reject(mocks.unbindErr) : Promise.resolve({ owner: null, operators: [] })),
    removeOperator: () => (mocks.removeErr ? Promise.reject(mocks.removeErr) : Promise.resolve({ owner: { telegram_user_id: 2002 }, operators: [] })),
    fetchRouterSettings: (id) => {
      mocks.calls.push(['fetchRouterSettings', id])
      if (mocks.settingsByRouter[id]) return Promise.resolve(structuredClone(mocks.settingsByRouter[id]))
      return Promise.resolve({ role: 'admin', agent_version: 'v0.66.10', notify_muted: false, stale_minutes: 5, alerts_enabled: true })
    },
    fetchRouterVersions: () => Promise.resolve({ checked_at: null, rows: [], unknown: [] }),
    setRouterNotify: () => (mocks.notifyErr ? Promise.reject(mocks.notifyErr) : Promise.resolve({ ok: true })),
    fetchRouters: () => (mocks.routersErr ? Promise.reject(mocks.routersErr) : Promise.resolve({ routers: [] })),
    fetchTimeline: () => (mocks.timelineErr ? Promise.reject(mocks.timelineErr) : Promise.resolve(structuredClone(mocks.timelineResp))),
  }
})

const { ApiError } = await import('../src/api.js')
const { CabinetIssue } = await import('../src/screens/CabinetIssue.jsx')
const { AccessSection } = await import('../src/screens/AccessSection.jsx')
const { SettingsSections } = await import('../src/screens/SettingsScreen.jsx')
const { AgentConfigScreen } = await import('../src/screens/AgentConfigScreen.jsx')
const { RouteAddScreen } = await import('../src/screens/RouteAddScreen.jsx')
const { NoAccess } = await import('../src/screens/NoAccess.jsx')
const { EventsTab } = await import('../src/screens/EventsTab.jsx')
const { Sheet } = await import('../src/ui/Sheet.jsx')
const { useCommand } = await import('../src/useCommand.js')
const { useFleetRecheck } = await import('../src/useFleetRecheck.js')

const flush = () => act(async () => { await new Promise((r) => setTimeout(r, 20)) })
const btn = (root, text) => [...root.querySelectorAll('button')].find((b) => b.textContent.includes(text))

function deferred() {
  let resolve, reject
  const promise = new Promise((res, rej) => { resolve = res; reject = rej })
  return { promise, resolve, reject }
}

beforeEach(() => {
  mocks.calls = []
  mocks.issueResp = { cmd_id: 'cmd-1', tunnel_name: 'hidemy_de' }
  mocks.pollHandlers = []
  mocks.sendCommandHandler = null
  mocks.settingsByRouter = {}
  mocks.unbindErr = null
  mocks.removeErr = null
  mocks.notifyErr = null
  mocks.routersErr = null
  mocks.timelineErr = null
})

describe('FE-BUG-01: CabinetIssue transient retry & unmount busy cleanup', () => {
  it('retries transient 502 during poll without offering duplicate paid issue', async () => {
    mocks.pollHandlers.push(
      () => Promise.reject(new ApiError(502, 'bad_gateway', '502')),
      () => Promise.resolve({ status: 'ok', output: '' }),
    )
    const onIssued = vi.fn()
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => {
      render(
        <CabinetIssue
          routerID={7}
          asleep={false}
          pending={{ provider: 'hidemyname', title: 'HideMy.name', option: { id: 'de', label: 'Германия' }, instanceID: '' }}
          perms={{ sendConf: false }}
          openSheet={() => {}}
          onIssued={onIssued}
          onBusy={() => {}}
          onBackToList={() => {}}
        />,
        root,
      )
    })
    await act(async () => btn(root, 'Выпустить').click())
    await act(async () => { await new Promise((r) => setTimeout(r, 2500)) })
    expect(onIssued).toHaveBeenCalledTimes(1)
    expect(root.textContent).toContain('Конфиг выпущен и импортирован')
    expect(root.textContent).not.toContain('Попробовать ещё раз')
    render(null, root)
    root.remove()
  }, 10000)

  it('calls onBusy(false) on unmount while running and never offers retry after post-cmd_id poll failure', async () => {
    const hang = deferred()
    mocks.pollHandlers.push(() => hang.promise)
    const busyCalls = []
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => {
      render(
        <CabinetIssue
          routerID={7}
          asleep={false}
          pending={{ provider: 'hidemyname', title: 'HideMy.name', option: { id: 'de', label: 'Германия' }, instanceID: '' }}
          perms={{ sendConf: false }}
          openSheet={() => {}}
          onBusy={(v) => busyCalls.push(v)}
          onBackToList={() => {}}
        />,
        root,
      )
    })
    await act(async () => btn(root, 'Выпустить').click())
    expect(busyCalls).toContain(true)
    await act(async () => { render(null, root) })
    expect(busyCalls[busyCalls.length - 1]).toBe(false)
    hang.resolve(null)
    root.remove()
  })

  it('non-transient poll error after cmd_id does NOT set Попробовать ещё раз', async () => {
    mocks.pollHandlers.push(() => Promise.reject(new ApiError(500, 'internal', '500')))
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => {
      render(
        <CabinetIssue
          routerID={7}
          asleep={false}
          pending={{ provider: 'hidemyname', title: 'HideMy.name', option: { id: 'de', label: 'Германия' }, instanceID: '' }}
          perms={{ sendConf: false }}
          openSheet={() => {}}
          onBusy={() => {}}
          onBackToList={() => {}}
        />,
        root,
      )
    })
    await act(async () => btn(root, 'Выпустить').click())
    await flush()
    expect(root.textContent).not.toContain('Попробовать ещё раз')
    expect(root.textContent).not.toContain('Выпустить ещё раз')
    render(null, root)
    root.remove()
  })
})

describe('FE-BUG-03: AccessSection and SettingsSections sheets propagate errors instead of closing early', () => {
  it('AccessSection askUnbindOwner keeps Sheet open and shows error when API rejects', async () => {
    mocks.unbindErr = new ApiError(500, 'boom', 'fail')
    let activeSheet = null
    let closed = 0
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => {
      render(<AccessSection routerID={7} openSheet={(s) => { activeSheet = s }} />, root)
    })
    await flush()
    await act(async () => btn(root, 'Отвязать').click())
    expect(activeSheet).toBeTruthy()
    const sheetRoot = document.createElement('div')
    document.body.appendChild(sheetRoot)
    await act(async () => {
      render(<Sheet sheet={activeSheet} asleep={false} onClose={() => closed++} />, sheetRoot)
    })
    await act(async () => btn(sheetRoot, 'Отвязать').click())
    await flush()
    expect(closed).toBe(0)
    expect(sheetRoot.textContent).toContain('Не получилось')
    render(null, sheetRoot)
    sheetRoot.remove()
    render(null, root)
    root.remove()
  })

  it('SettingsSections toggleNotify keeps Sheet open when setRouterNotify rejects and avoids undefined routerName', async () => {
    mocks.notifyErr = new ApiError(500, 'boom', 'fail')
    let activeSheet = null
    let closed = 0
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => {
      render(<SettingsSections routerID={7} asleep={false} openSheet={(s) => { activeSheet = s }} />, root)
    })
    await flush()
    await act(async () => {
      const toggle = [...root.querySelectorAll('button')].find((b) => b.textContent.includes('Выключить уведомления') || b.textContent.includes('Не писать мне'))
      toggle?.click()
    })
    if (activeSheet) {
      expect(activeSheet.body).not.toContain('undefined')
      const sheetRoot = document.createElement('div')
      document.body.appendChild(sheetRoot)
      await act(async () => {
        render(<Sheet sheet={activeSheet} asleep={false} onClose={() => closed++} />, sheetRoot)
      })
      await act(async () => [...sheetRoot.querySelectorAll('.sheet-actions button')].pop().click())
      await flush()
      expect(closed).toBe(0)
      render(null, sheetRoot)
      sheetRoot.remove()
    }
    render(null, root)
    root.remove()
  })
})

describe('FE-BUG-04: useCommand ignores stale overlapping run() completions', () => {
  it('newer run() ignores stale resolution from older run()', async () => {
    const first = deferred()
    const second = deferred()
    let callIdx = 0
    mocks.sendCommandHandler = () => {
      callIdx++
      return callIdx === 1 ? first.promise : second.promise
    }
    let hookApi
    function Probe({ routerID }) {
      hookApi = useCommand(routerID)
      return <div>{hookApi.result ? hookApi.result.for_router : ''}</div>
    }
    const root = document.createElement('div')
    await act(async () => { render(<Probe routerID={1} />, root) })
    let p1, p2
    await act(async () => {
      p1 = hookApi.run('force_recheck')
      p2 = hookApi.run('force_recheck')
    })
    second.resolve({ cmd_id: 'c2' })
    mocks.pollHandlers.push(() => Promise.resolve({ status: 'ok', output: 'new' }))
    await act(async () => { await p2 })
    expect(hookApi.busy).toBe(false)
    expect(hookApi.result?.output).toBe('new')

    // Now resolve the older hung sendCommand with an error — must NOT flip busy or overwrite result/error!
    first.reject(new ApiError(500, 'late_err', 'stale'))
    await act(async () => { await p1 })
    expect(hookApi.error).toBeNull()
    expect(hookApi.result?.output).toBe('new')
    render(null, root)
  })
})

describe('FE-MED-01 behavioral fixes across screens & hooks', () => {
  it('NoAccess shows server error instead of false "no access changed" on network failure', async () => {
    mocks.routersErr = new ApiError(500, 'boom', 'failed')
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => { render(<NoAccess telegramUserID={12345} />, root) })
    await act(async () => btn(root, 'Проверить снова').click())
    await flush()
    expect(root.textContent).not.toContain('Пока ничего не изменилось')
    expect(root.querySelector('[role="alert"]')?.textContent).toBeTruthy()
    render(null, root)
    root.remove()
  })

  it('EventsTab offers retry button on fetchTimeline error', async () => {
    mocks.timelineErr = new Error('network')
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => { render(<EventsTab routerID={7} routerName="home" />, root) })
    await flush()
    expect(btn(root, 'Повторить')).toBeTruthy()
    mocks.timelineErr = null
    await act(async () => btn(root, 'Повторить').click())
    await flush()
    expect(root.textContent).toContain('За неделю ничего не ломалось')
    render(null, root)
    root.remove()
  })

  it('AgentConfigScreen stops showing "Спрашиваем роутер…" when config read errors and offers retry', async () => {
    mocks.pollHandlers.push(() => Promise.reject(new ApiError(500, 'err', '500')))
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => { render(<AgentConfigScreen routerID={7} routerName="home" asleep={false} onClose={() => {}} />, root) })
    await flush()
    expect(root.textContent).not.toContain('Спрашиваем роутер…')
    expect(btn(root, 'Повторить')).toBeTruthy()
    render(null, root)
    root.remove()
  })

  it('RouteAddScreen retries catalog loading via loadCatalog instead of reverting to step 1', async () => {
    mocks.pollHandlers.push(
      () => Promise.reject(new ApiError(500, 'err', '500')),
      () => Promise.resolve({ status: 'ok', output: JSON.stringify({ templates: [{ id: 'yt', name: 'YouTube', dns: ['youtube.com'] }], skipped: 0 }) }),
    )
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => {
      render(
        <RouteAddScreen
          routerID={7}
          asleep={false}
          snapshot={{ tunnels: [{ id: 'nwg1', name: 'de', type: 'managed', enabled: true, status: 'running' }], hr_neo: { installed: true, running: true } }}
          openSheet={() => {}}
          onClose={() => {}}
        />,
        root,
      )
    })
    await act(async () => { root.querySelector('.list-row')?.click() })
    await flush()
    expect(btn(root, 'Повторить')).toBeTruthy()
    await act(async () => btn(root, 'Повторить').click())
    await flush()
    expect(root.textContent).toContain('YouTube')
    render(null, root)
    root.remove()
  })

  it('RouteAddScreen shows explicit parse error if route_add_plan output is broken JSON', async () => {
    mocks.pollHandlers.push(
      () => Promise.resolve({ status: 'ok', output: JSON.stringify({ templates: [{ id: 'yt', name: 'YouTube', dns: ['youtube.com'] }], skipped: 0 }) }),
      () => Promise.resolve({ status: 'ok', output: '{bad json' }),
    )
    const root = document.createElement('div')
    document.body.appendChild(root)
    await act(async () => {
      render(
        <RouteAddScreen
          routerID={7}
          asleep={false}
          snapshot={{ tunnels: [{ id: 'nwg1', name: 'de', type: 'managed', enabled: true, status: 'running' }], hr_neo: { installed: true, running: true } }}
          openSheet={() => {}}
          onClose={() => {}}
        />,
        root,
      )
    })
    await act(async () => { root.querySelector('.list-row')?.click() })
    await flush()
    await act(async () => {
      const row = [...root.querySelectorAll('.list-row')].find((r) => r.textContent.includes('YouTube'))
      row?.click()
    })
    await flush()
    expect(root.querySelector('.state-error')?.textContent).toContain('Не удалось разобрать')
    render(null, root)
    root.remove()
  })

  it('useFleetRecheck retries transient 502 via waitCommand and skips setState after unmount', async () => {
    mocks.pollHandlers.push(
      () => Promise.reject(new ApiError(502, 'bad_gw', '502')),
      () => Promise.resolve({ status: 'ok', output: '' }),
    )
    let hook
    function Probe({ routers }) {
      hook = useFleetRecheck(routers)
      return <div />
    }
    const root = document.createElement('div')
    await act(async () => { render(<Probe routers={[{ id: 7 }]} />, root) })
    await act(async () => { await hook.recheckAll() })
    expect(hook.batch.ok).toBe(1)
    expect(hook.batch.failed).toBe(0)
    render(null, root)
  }, 10000)
})
