// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render } from 'preact'
import { act } from 'preact/test-utils'

const mocks = vi.hoisted(() => ({
  fetchCalls: [],
}))

const origFetch = globalThis.fetch
beforeEach(() => {
  mocks.fetchCalls = []
  globalThis.fetch = vi.fn((url, opts = {}) => {
    mocks.fetchCalls.push([url, opts])
    return new Promise((resolve, reject) => {
      if (opts.signal) {
        if (opts.signal.aborted) {
          const e = new Error('aborted')
          e.name = 'AbortError'
          reject(e)
          return
        }
        opts.signal.addEventListener('abort', () => {
          const e = new Error('aborted')
          e.name = 'AbortError'
          reject(e)
        }, { once: true })
      }
      if (mocks.autoReply) {
        resolve({ ok: true, status: 200, json: async () => mocks.autoReply })
      }
    })
  })
})

const { isTransient, fetchCommandResult } = await import('../src/api.js')
const { waitCommand } = await import('../src/commandWait.js')
const { useCommand } = await import('../src/useCommand.js')

describe('P1 #3b: AbortController long-poll cancellation', () => {
  it('isTransient treats AbortError as non-transient', () => {
    const err = new Error('aborted')
    err.name = 'AbortError'
    expect(isTransient(err)).toBe(false)
  })

  it('fetchCommandResult forwards AbortSignal to fetch', () => {
    const ctrl = new AbortController()
    const p = fetchCommandResult(7, 'cmd-1', 10, { signal: ctrl.signal })
    ctrl.abort()
    expect(mocks.fetchCalls[0][1].signal).toBe(ctrl.signal)
    return expect(p).rejects.toThrow()
  })

  it('waitCommand stops immediately and returns null when signal aborts', async () => {
    const ctrl = new AbortController()
    const p = waitCommand(7, 'cmd-1', { deadlineMs: 30_000, signal: ctrl.signal })
    await Promise.resolve()
    ctrl.abort()
    const res = await p
    expect(res).toBeNull()
  })

  it('useCommand aborts in-flight waitCommand signal on unmount', async () => {
    mocks.autoReply = null
    // Resolve POST /commands cleanly, then hang on GET /commands/c1 until signal aborts
    globalThis.fetch = vi.fn((url, opts = {}) => {
      mocks.fetchCalls.push([url, opts])
      if (url.endsWith('/commands')) {
        return Promise.resolve({ ok: true, status: 202, json: async () => ({ cmd_id: 'c1' }) })
      }
      return new Promise((_resolve, reject) => {
        opts.signal?.addEventListener('abort', () => {
          const e = new Error('aborted')
          e.name = 'AbortError'
          reject(e)
        }, { once: true })
      })
    })
    let hookApi
    function Probe({ routerID }) {
      hookApi = useCommand(routerID)
      return <div />
    }
    const root = document.createElement('div')
    await act(async () => { render(<Probe routerID={7} />, root) })
    let runPromise
    await act(async () => {
      runPromise = hookApi.run('force_recheck')
      await Promise.resolve()
      await Promise.resolve()
    })
    const getCall = mocks.fetchCalls.find(([u]) => u.includes('/commands/c1'))
    expect(getCall?.[1]?.signal).toBeTruthy()
    expect(getCall[1].signal.aborted).toBe(false)
    await act(async () => { render(null, root) })
    expect(getCall[1].signal.aborted).toBe(true)
    await runPromise
    globalThis.fetch = origFetch
  })
})
