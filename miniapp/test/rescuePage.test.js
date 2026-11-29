// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const here = dirname(fileURLToPath(import.meta.url))
const htmlSrc = readFileSync(join(here, '../../internal/backend/rescue_static/index.html'), 'utf8')
const jsSrc = readFileSync(join(here, '../../internal/backend/rescue_static/rescue.js'), 'utf8')

function mountRescue(fetchImpl) {
  document.documentElement.innerHTML = htmlSrc
  const reloads = []
  const win = {
    location: { reload: () => reloads.push(true) },
    fetch: fetchImpl,
    AbortController: globalThis.AbortController,
    AbortSignal: globalThis.AbortSignal,
  }
  const body = jsSrc.replace(/window\.location\.reload\(\)/g, '__reload()')
  const fn = new Function(
    'document',
    'window',
    'fetch',
    '__reload',
    'AbortController',
    'setTimeout',
    'clearTimeout',
    body,
  )
  fn(
    document,
    win,
    fetchImpl,
    () => reloads.push(true),
    globalThis.AbortController,
    globalThis.setTimeout,
    globalThis.clearTimeout,
  )
  return { reloads }
}

function deferred() {
  let resolve, reject
  const promise = new Promise((res, rej) => { resolve = res; reject = rej })
  return { promise, resolve, reject }
}

describe('FE-BUG-05: rescue_static/rescue.js & index.html', () => {
  beforeEach(() => { vi.useFakeTimers() })
  afterEach(() => { vi.useRealTimers() })

  it('has a refresh button wired to load()', async () => {
    let calls = 0
    const fetchMock = vi.fn(async (url) => {
      if (url === '/v1/dashboard/summary') {
        calls++
        return { ok: true, status: 200, json: async () => ({ version: 'v0.66.10', latest_version: 'v0.66.10', totals: { agents: 1 } }) }
      }
      return { ok: true, status: 200, json: async () => ({}) }
    })
    mountRescue(fetchMock)
    await vi.runAllTimersAsync()
    const refreshBtn = document.getElementById('refresh')
    expect(refreshBtn).toBeTruthy()
    const before = calls
    refreshBtn.click()
    await vi.runAllTimersAsync()
    expect(calls).toBeGreaterThan(before)
  })

  it('strips leading v in version comparison so v0.66.10 == 0.66.10', async () => {
    const fetchMock = vi.fn(async (url) => {
      if (url === '/v1/dashboard/summary') {
        return { ok: true, status: 200, json: async () => ({ version: 'v0.66.10', latest_version: 'v0.66.10', totals: {} }) }
      }
      if (url === '/healthz') {
        return { ok: true, status: 200, json: async () => ({ version: 'v0.66.10' }) }
      }
      return { ok: true, status: 202, json: async () => ({}) }
    })
    mountRescue(fetchMock)
    await vi.advanceTimersByTimeAsync(10)
    document.getElementById('d-version').value = '0.66.10'
    document.getElementById('d-confirm').value = '0.66.10'
    document.getElementById('deploy-form').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }))
    await vi.advanceTimersByTimeAsync(10)
    expect(document.getElementById('d-status').textContent).toContain('уже работает')
    expect(fetchMock.mock.calls.some(([u]) => u === '/v1/dashboard/backend/deploy')).toBe(false)
  })

  it('guards initial load() against stale 401 overwriting newer post-login load(true)', async () => {
    const firstSummary = deferred()
    let summaryCall = 0
    const fetchMock = vi.fn((url) => {
      if (url === '/v1/dashboard/summary') {
        summaryCall++
        if (summaryCall === 1) return firstSummary.promise
        return Promise.resolve({ ok: true, status: 200, json: async () => ({ version: 'v0.66.10', totals: { agents: 2 } }) })
      }
      if (url === '/v1/dashboard/login') {
        return Promise.resolve({ ok: true, status: 200, json: async () => ({ ok: true }) })
      }
      return Promise.resolve({ ok: true, status: 200, json: async () => ({}) })
    })
    mountRescue(fetchMock)
    // User submits login while initial load() is still pending
    document.getElementById('token').value = 'secret-token'
    document.getElementById('login-form').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }))
    await vi.advanceTimersByTimeAsync(10)
    expect(document.getElementById('app').hidden).toBe(false)

    // Now the stale initial load() returns 401 — must NOT flip back to login!
    firstSummary.resolve({ ok: false, status: 401, json: async () => ({}) })
    await vi.advanceTimersByTimeAsync(10)
    expect(document.getElementById('app').hidden).toBe(false)
    expect(document.getElementById('login').hidden).toBe(true)
  })

  it('cancels active waitFor and passes AbortSignal timeout to /healthz on logout', async () => {
    const fetchMock = vi.fn(async (url, opts) => {
      if (url === '/v1/dashboard/summary') {
        return { ok: true, status: 200, json: async () => ({ version: 'v0.66.9', latest_version: 'v0.66.10', totals: {} }) }
      }
      if (url === '/healthz') {
        expect(opts?.signal).toBeTruthy()
        return { ok: true, status: 200, json: async () => ({ version: 'v0.66.9' }) }
      }
      if (url === '/v1/dashboard/backend/deploy') {
        return { ok: true, status: 202, json: async () => ({}) }
      }
      return { ok: true, status: 200, json: async () => ({}) }
    })
    mountRescue(fetchMock)
    await vi.advanceTimersByTimeAsync(10)
    document.getElementById('d-version').value = 'v0.66.10'
    document.getElementById('d-confirm').value = 'v0.66.10'
    document.getElementById('deploy-form').dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }))
    await vi.advanceTimersByTimeAsync(10)
    document.getElementById('logout').click()
    await vi.advanceTimersByTimeAsync(10)
    const callsBeforeWait = fetchMock.mock.calls.filter(([u]) => u === '/healthz').length
    await vi.advanceTimersByTimeAsync(15000)
    const callsAfterWait = fetchMock.mock.calls.filter(([u]) => u === '/healthz').length
    expect(callsAfterWait).toBe(callsBeforeWait)
    expect(document.getElementById('state').textContent).toBe('')
  })
})
