import { describe, expect, it } from 'vitest'
import { routerHeadline } from '../src/routerHeadline.js'

const withReserveIncident = {
  router: { reach: 'online', last_seen_age_sec: 10 },
  traffic: { mode: 'split', carrier_basis: 'policy', carrier_tunnel_id: 'wg0', carrier_alive: true },
  tunnels: [
    { tunnel_id: 'wg0', run_state: 'running', status: 'ok', enabled: true },
    { tunnel_id: 'wg1', run_state: 'running', status: 'fail', enabled: true },
  ],
  incidents: [{ check_name: 'tunnel_wg1' }],
  reserveOnlyAlert: true,
}

describe('тревога запасного при проблеме с маршрутизацией', () => {
  it.each([
    ['failed', 'route_control_failed', 'danger', 'Правила маршрутизации не работают'],
    ['stale', 'routing_evidence_stale', 'warn', 'Проверка маршрутизации устарела'],
  ])('%s: заголовок учитывает проверку маршрута', (state, reason_code, tone, tag) => {
    const headline = routerHeadline({ ...withReserveIncident, evidence: { state, reason_code } })
    expect(headline).toMatchObject({ tone, tag })
  })

  it('не скрывает тревогу DNS за устаревшей проверкой маршрутизации', () => {
    const headline = routerHeadline({
      ...withReserveIncident,
      incidents: [...withReserveIncident.incidents, { check_name: 'dns' }],
      evidence: { state: 'stale', reason_code: 'routing_evidence_stale' },
    })
    expect(headline).toMatchObject({ tone: 'danger', check: 'dns' })
  })

  it('не понижает неподтверждённую резервом тревогу туннеля до мягкого evidence', () => {
    const headline = routerHeadline({
      ...withReserveIncident,
      reserveOnlyAlert: false,
      evidence: { state: 'stale', reason_code: 'routing_evidence_stale' },
    })
    expect(headline).toMatchObject({ tone: 'danger', check: 'tunnel_wg1' })
  })

  it('пробрасывает check несущего при carrier_failed', () => {
    const headline = routerHeadline({
      ...withReserveIncident,
      incidents: [{ check_name: 'tunnel_wg0' }],
      reserveOnlyAlert: false,
      evidence: { state: 'failed', reason_code: 'carrier_failed' },
    })
    expect(headline).toMatchObject({ tone: 'danger', check: 'tunnel_wg0', tag: 'Несущий VPN-туннель не отвечает' })
  })

  it('сохраняет честный verdict при rules_unreadable и unknown evidence', () => {
    const headline = routerHeadline({
      router: { reach: 'online', last_seen_age_sec: 10 },
      traffic: { mode: 'unknown', reason: 'rules_unreadable' },
      incidents: [],
      tunnels: [],
      evidence: { state: 'unknown', reason_code: 'route_control_unknown' },
    })
    expect(headline.verdict).toContain('Правила обхода не удалось прочитать целиком')
  })
})
