import { useEffect, useLayoutEffect, useRef, useState } from 'preact/hooks'
import { fetchRouter, fetchRouterChecks } from '../api.js'
import { dnsSplitView, dnsWarningsView } from '../dnsSplit.js'
import { isStale } from '../staleness.js'
import { agoText } from '../when.js'
import { recentRouteSnapshot } from '../routes.js'
import { Section } from '../ui/Section.jsx'
import { DataRow } from '../ui/DataRow.jsx'
import { StateTag } from '../ui/StateTag.jsx'
import { ErrorLine } from '../ui/ErrorLine.jsx'
import { Quoted } from '../ui/Q.jsx'
import { guardVerdict, incidentCopy } from '../labels.js'
import { NativeDNSSection } from './SignalSections.jsx'
import { DNSResetBody } from './DNSResetScreen.jsx'

const RKN_LABEL = {
  clean: 'чист',
  suspect: 'подмена DNS',
  'n/a': 'не проверено',
}

const GUARD_LABEL = {
  ok: 'следит',
  idle: 'не следит',
  unread: 'ещё не прочитал настройки',
  fallback: 'на запасных',
  leftover: 'запасные рядом',
  down: 'не работает',
  unknown: 'не проверено',
}

function dnsOverallState({ silent, dnsCheck, ruCheck, guardCheck, split, warnings = [] }) {
  if (silent) return { tone: 'warn', label: 'Роутер молчит — данные устарели' }
  const guardState = guardCheck ? guardVerdict(guardCheck) : null
  const rknSuspect = (dnsCheck?.facts?.rkn_suspect ?? 0) > 0
  if (
    dnsCheck?.status === 'fail' ||
    ruCheck?.status === 'fail' ||
    guardState === 'down' ||
    split.resolves?.tone === 'warn' ||
    split.engine?.tone === 'danger' ||
    rknSuspect
  ) {
    return { tone: 'danger', label: 'Есть проблемы с DNS' }
  }
  const hasSplitWarn =
    split.rows?.some((r) => r.tone === 'warn') ||
    split.distribution?.some((r) => r.tone === 'warn') ||
    split.route?.tone === 'warn'
  const hasFactFail = (dnsCheck?.facts?.resolvers_failed ?? 0) > 0
  if (
    warnings.length > 0 ||
    hasSplitWarn ||
    hasFactFail ||
    guardState === 'fallback' ||
    guardState === 'leftover' ||
    dnsCheck?.status === 'unknown' ||
    ruCheck?.status === 'unknown' ||
    dnsCheck?.details?.unverified ||
    ruCheck?.details?.unverified
  ) {
    return { tone: 'warn', label: warnings.length > 0 ? 'Настройки DNS требуют внимания' : 'Раздельный DNS требует внимания' }
  }
  const allRowsMuted = (split.rows?.length ?? 0) > 0 && split.rows.every((r) => r.tone === 'muted')
  const allDistMuted = !split.distribution?.length || split.distribution.every((r) => r.tone === 'muted')
  if ((!dnsCheck && split.missing) || (allRowsMuted && allDistMuted)) {
    return { tone: 'warn', label: 'Данных по DNS ещё нет' }
  }
  return { tone: 'ok', label: 'Раздельный DNS работает' }
}

function endpointRow(ep, idx) {
  const proto = String(ep.type ?? '').toUpperCase()
  const title = ep.target || ep.host || 'DNS-сервер'
  if (ep.skipped) {
    return {
      key: `${title}:${idx}`,
      dot: undefined,
      title,
      code: proto,
      value: 'пропущен',
      sub: ep.skip_reason || 'интерфейс не активен',
      tone: undefined,
    }
  }
  if (!ep.reachable) {
    return {
      key: `${title}:${idx}`,
      dot: 'danger',
      title,
      code: proto,
      value: 'не отвечает',
      sub: ep.err || undefined,
      tone: 'danger',
    }
  }
  const rkn = ep.rkn_status || 'n/a'
  const tone = rkn === 'suspect' ? 'danger' : rkn === 'clean' ? undefined : 'warn'
  return {
    key: `${title}:${idx}`,
    dot: rkn === 'suspect' ? 'danger' : rkn === 'clean' ? 'ok' : 'warn',
    title,
    code: proto,
    value: RKN_LABEL[rkn] ?? 'отвечает',
    tone,
  }
}

function summaryFactRows(facts) {
  if (!facts || facts.resolvers == null) return []
  const total = facts.resolvers
  if (total === 0) {
    return [
      {
        key: 'resolvers-alive',
        dot: 'warn',
        title: 'Отвечают серверы DNS',
        value: 'не проверено',
        tone: 'warn',
      },
    ]
  }
  const failed = facts.resolvers_failed ?? 0
  const alive = Math.max(0, total - failed)
  const rows = [
    {
      key: 'resolvers-alive',
      dot: failed === 0 ? 'ok' : alive > 0 ? 'warn' : 'danger',
      title: 'Отвечают серверы DNS',
      value: `${alive} из ${total}`,
      tone: failed === 0 ? undefined : alive > 0 ? 'warn' : 'danger',
    },
  ]
  if ((facts.rkn_probed ?? 0) > 0) {
    const suspect = facts.rkn_suspect ?? 0
    rows.push({
      key: 'rkn-probe',
      dot: suspect > 0 ? 'danger' : 'ok',
      title: 'Проверка на подмену ответов',
      value: suspect > 0 ? `подозрение у ${suspect}` : 'чисто',
      tone: suspect > 0 ? 'danger' : undefined,
    })
  }
  return rows
}

export function DNSTab({ routerID, routerName = '', asleep = false, isAdmin = false, openSheet, onOpenSites }) {
  const [data, setData] = useState(null)
  const [error, setError] = useState(null)
  const [busy, setBusy] = useState(false)
  const aliveRef = useRef(true)
  const seqRef = useRef(0)

  useLayoutEffect(
    () => () => {
      aliveRef.current = false
      seqRef.current++
    },
    [],
  )

  function load() {
    const seq = ++seqRef.current
    setBusy(true)
    return Promise.all([fetchRouter(routerID), fetchRouterChecks(routerID)])
      .then(([r, c]) => {
        if (!aliveRef.current || seq !== seqRef.current) return
        setData({ router: r?.router ?? null, checks: c?.checks ?? [], tunnels: c?.tunnels ?? [] })
        setError(null)
      })
      .catch(() => {
        if (aliveRef.current && seq === seqRef.current) setError('Не удалось прочитать состояние DNS.')
      })
      .finally(() => {
        if (aliveRef.current && seq === seqRef.current) setBusy(false)
      })
  }

  useEffect(() => {
    setData(null)
    setError(null)
    load()
    return () => {
      seqRef.current++
    }
  }, [routerID])

  if (data == null) {
    return error ? <div class="screen"><ErrorLine text={error} onRetry={load} /></div> : <p class="state">Загрузка…</p>
  }

  const checks = data.checks
  const silent = isStale(data.router)
  const age = data.router?.last_seen_age_sec
  const dnsCheck = checks.find((c) => c.check_name === 'dns')
  const ruCheck = checks.find((c) => c.check_name === 'dns_ru')
  const splitCheck = checks.find((c) => c.check_name === 'dns_split')
  const guardCheck = checks.find((c) => c.check_name === 'resolver_guard')
  const split = dnsSplitView(checks, { silent, agentVersion: data.router?.agent_version })
  const dnsWarnings = dnsWarningsView(dnsCheck, ruCheck, splitCheck)
  const overall = dnsOverallState({ silent, dnsCheck, ruCheck, guardCheck, split, warnings: dnsWarnings })
  const guardState = guardCheck ? guardVerdict(guardCheck) : null
  const endpoints = Array.isArray(dnsCheck?.details?.endpoints_detail) ? dnsCheck.details.endpoints_detail : []
  const factRows = endpoints.length === 0 ? summaryFactRows(dnsCheck?.facts) : []
  const snapshot = recentRouteSnapshot(routerID)
  const overrideEngine = split.engine?.key === 'hrdns' || split.engine?.key === 'override_other'
  const resetRef = useRef(null)

  function scrollToReset() {
    resetRef.current?.scrollIntoView?.({ behavior: 'smooth', block: 'start' })
  }

  return (
    <div class="screen dns-tab">
      <div class="router-header">
        <h1 class="screen-title">DNS</h1>
        <button type="button" class="btn btn-ghost" disabled={busy} onClick={load}>
          {busy ? 'Обновляем…' : 'Обновить'}
        </button>
      </div>
      <ErrorLine text={error ? 'Не удалось обновить DNS — показано то, что было.' : ''} onRetry={load} />

      <div class={`status-strip${overall.tone === 'danger' ? ' status-strip-bad' : overall.tone === 'warn' ? ' status-strip-warn' : ''}`}>
        <div class="status-strip-head">
          <StateTag tone={overall.tone === 'ok' ? 'ok' : overall.tone}>{overall.label}</StateTag>
          {age != null && <span class="status-strip-nums">{agoText(age)}</span>}
        </div>
        {split.engine && (
          <p class="status-strip-sub">
            Служба DNS: {split.engine.label}
          </p>
        )}
        {guardCheck && (
          <p class="status-strip-sub">
            Сторож DNS: {GUARD_LABEL[guardState] ?? 'не проверено'}
          </p>
        )}
      </div>

      {dnsWarnings.length > 0 && (
        <Section title="Замечания к настройкам DNS">
          <div class="card card-rows">
            {dnsWarnings.map((w) => (
              <p key={w.code} class="card-foot card-foot-bad">{w.text}</p>
            ))}
          </div>
          {isAdmin && !overrideEngine && (
            <button type="button" class="btn btn-ghost btn-wide" style="margin-top:8px" onClick={scrollToReset}>
              Перейти к эталонному DNS
            </button>
          )}
        </Section>
      )}

      {!split.missing && split.distribution?.length > 0 && (
        <Section title="Что куда идёт">
          <div class="card card-rows">
            {split.distribution.map((r) => (
              <DataRow
                key={r.key}
                dot={r.tone === 'muted' ? undefined : r.tone}
                title={r.title}
                value={r.value}
                valueSub={r.sub}
                valueTone={r.tone === 'ok' ? undefined : r.tone}
              />
            ))}
            {split.engine?.note && (
              <p class={`card-foot${split.engine.tone === 'danger' ? ' card-foot-bad' : ''}`}>{split.engine.note}</p>
            )}
          </div>
        </Section>
      )}

      <Section title="Раздельный DNS по доменным зонам">
        <div class="card dns-split-card">
          {split.missing && <p class="card-foot">{split.note}</p>}
          {split.rows.map((r) => (
            <div key={r.key} class="dns-zone-row">
              <div class="dns-zone-label">
                {r.tone !== 'muted' && <span class={`dot dot-${r.tone === 'warn' ? 'warn' : 'ok'}`} aria-hidden="true" />}
                <span>{r.lead}</span>
              </div>
              <span class="dns-zone-target">{r.zones}</span>
            </div>
          ))}
          {split.route && (
            <p class={`card-foot${split.route.tone === 'warn' ? ' card-foot-bad' : ''}`}>
              <Quoted text={split.route.text} />
            </p>
          )}
          {ruCheck?.details?.error && (
            <p class="card-foot card-foot-bad">Русские DNS-апстримы: {ruCheck.details.error}</p>
          )}
          {ruCheck?.status === 'fail' && !ruCheck?.details?.error && (
            <p class="card-foot card-foot-bad">{incidentCopy('dns_ru').why || 'Не отвечают серверы DNS для русских зон.'}</p>
          )}
          {split.resolves && <p class="card-foot card-foot-bad">{split.resolves.text}</p>}
          {split.foot?.map((line) => (
            <p key={line} class="card-foot">{line}</p>
          ))}
        </div>
        {onOpenSites && (
          <button type="button" class="btn btn-ghost btn-wide" style="margin-top:8px" onClick={onOpenSites}>
            Проверить конкретный сайт в Маршрутах
          </button>
        )}
      </Section>

      {(endpoints.length > 0 || factRows.length > 0 || dnsCheck?.details?.error) && (
        <Section title="Серверы DNS на роутере">
          <div class="card card-rows">
            {(endpoints.length > 0 ? endpoints.map(endpointRow) : factRows).map((r) => (
              <DataRow key={r.key} dot={r.dot} title={r.title} code={r.code} value={r.value} valueSub={r.sub} valueTone={r.tone} />
            ))}
            {dnsCheck?.details?.error && <p class="card-foot card-foot-bad">{dnsCheck.details.error}</p>}
          </div>
        </Section>
      )}

      <NativeDNSSection routerID={routerID} tunnels={snapshot?.tunnels ?? data.tunnels ?? []} />

      {isAdmin && (
        <div ref={resetRef}>
          <Section title="Эталонный и резервный DNS">
          {overrideEngine ? (
            <div class="card">
              <p class="hint" style="margin:0">
                {split.engine.key === 'hrdns'
                  ? 'На этом роутере включён HydraRoute DNS: встроенный DNS роутера отключён, распределение серверов настраивается в HRweb.'
                  : 'На этом роутере включён сторонний DNS в Entware: встроенный DNS роутера отключён.'}
              </p>
            </div>
          ) : (
            <DNSResetBody routerID={routerID} routerName={routerName} asleep={asleep} openSheet={openSheet} showTitle={false} onApplied={load} />
          )}
          </Section>
        </div>
      )}
    </div>
  )
}
