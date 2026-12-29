import { describe, it, expect } from 'vitest'
import { routingVerdict } from '../src/routes.js'
import { startErrorText } from '../src/replace.js'
import { incidentCopy } from '../src/labels.js'

describe('audit 2026-12-29 Package 4 regressions', () => {
  it('routingVerdict reports enabled-but-inactive awgm_route honestly', () => {
    const v = routingVerdict({ awgm_route: { enabled: true, active: false }, tunnels: [] })
    expect(v.mode).toBe('unknown')
    expect(v.title).toBe('AWGM Route включён, но не активен')
    expect(v.detail).toContain('firc')
  })

  it('startErrorText maps request_too_large to a user-facing Russian hint', () => {
    expect(startErrorText({ code: 'request_too_large', status: 413 })).toContain('50 КБ')
  })

  it('incidentCopy covers entware_space, bypass_leak, and awgm_unstick', () => {
    for (const check of ['entware_space', 'bypass_leak', 'awgm_unstick']) {
      const copy = incidentCopy(check)
      expect(copy.what.length).toBeGreaterThan(5)
      expect(copy.why.length).toBeGreaterThan(10)
    }
  })
})
