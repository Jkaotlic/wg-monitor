import { describe, it, expect } from 'vitest'
import { dnsPlansAvailable, parseDNSPlan } from '../src/dnsReset.js'

describe('структурированный план DNS', () => {
  it('использует команды, режим и причины пропуска из ответа агента', () => {
    const id = '1795669250-' + 'a'.repeat(64)
    const plan = {
      id, mode: 'replace_reference_plan', profile: 'profile-v2', valid_for_sec: 220,
      add: ['tls upstream 198.51.100.53'], keep: ['tls upstream private.example.com'],
      remove: ['tls upstream old.example.com'],
      skipped: [{ line: 'tls upstream unreachable.example.com', reason: 'unreachable' }],
      commands: "ndmc -c 'dns-proxy tls upstream 198.51.100.53'",
    }
    const result = { status: 'ok', payload: JSON.stringify({ plan }) }
    const parsed = parseDNSPlan(result, 'replace_reference_plan')
    expect(parsed).toMatchObject({
      id, profile: 'profile-v2', add: ['tls upstream 198.51.100.53'],
      skipped: [{ line: 'tls upstream unreachable.example.com', reason: 'сервер не ответил' }],
      commands: plan.commands,
    })
    expect(parseDNSPlan(result, 'add_secondary_plan')).toBeNull()
    expect(parseDNSPlan({ ...result, status: 'err' }, 'replace_reference_plan')).toBeNull()
  })

  it('открывает применение только агентам с поддержкой планов', () => {
    expect(dnsPlansAvailable({ role: 'admin', agent_version: 'v0.66.10-rc3' })).toBe(false)
    expect(dnsPlansAvailable({ role: 'admin', agent_version: 'v0.66.10-rc10' })).toBe(true)
    expect(dnsPlansAvailable({ role: 'owner', agent_version: 'v0.66.10' })).toBe(false)
  })
})

describe('предпросмотр при лимите KeenOS', () => {
  it('называет строки, которые не поместятся', async () => {
    const { parsePreview, previewText } = await import('../src/dnsReset.js')
    const out = [
      'Предпросмотр сброса DNS — ничего не изменено', '', 'Уберём (0):', '',
      'Оставим как есть (1):', '  = tls upstream 198.51.100.53 sni resolver.example.com', '',
      'Заменим на эталонные (7):', '  + tls upstream 9.9.9.9 sni dns.quad9.net', '',
      'не поместилось в лимит KeenOS (8 адресов), не ставим (1):', '  · tls upstream common.dot.dns.yandex.net domain xn--p1acf',
    ].join('\n')
    const p = parsePreview(out)
    expect(p.addCount).toBe(7)
    expect(p.skippedCount).toBe(1)
    expect(previewText(p)).toContain('1 строка эталона не поместится')
  })
})
