import { agentReplyText, agentOwnText, errorText } from '../errorText.js'
import { useEffect, useLayoutEffect, useRef, useState } from 'preact/hooks'
import { fetchRouter, fetchRouterChecks, fetchRouterSettings } from '../api.js'
import { serverClockOffset } from '../serverClock.js'
import { placeText } from '../places.js'
import { agentGateNote } from '../agentConfig.js'
import { useCommand } from '../useCommand.js'
// Помощник копирования части 2 (тот же, что у экрана токена).
import { copyText } from '../clipboard.js'
import { confirmSheet } from '../sheet.js'
import { Overlay } from '../ui/Overlay.jsx'
import { Section } from '../ui/Section.jsx'
import { DataRow } from '../ui/DataRow.jsx'
import {
  dnsResetAvailable,
  dnsPlansAvailable,
  dnsOverrideActive,
  dnsOverrideText,
  DNS_ADD_MODE,
  DNS_REPLACE_MODE,
  dnsResetConfirmBody,
  dnsResetScreenTexts,
  doneText,
  parseDNSPlan,
  parsePreview,
  parseProbes,
  parseReset,
  snapshotResetAt,
  serverAwareResetAt,
  probeRows,
  referenceUnreachable,
  skippedServersText,
  postconditionRows,
  previewText,
  resetEnabled,
} from '../dnsReset.js'

const T = dnsResetScreenTexts()

function DNSPlanPreview({ plan }) {
  const sections = [
    ['Добавим', '+', plan.add],
    ['Оставим', '=', plan.keep],
    ['Уберём', '−', plan.remove],
  ]
  return (
    <div class="card">
      <p class="traffic-title">Профиль {plan.profile}</p>
      {sections.map(([title, mark, lines]) => lines.length > 0 && (
        <div key={title}>
          <p class="hint">{title}</p>
          <pre class="raw-dump">{lines.map((line) => `${mark} ${line}`).join('\n')}</pre>
        </div>
      ))}
      {plan.skipped.length > 0 && (
        <div>
          <p class="hint">Пропустим</p>
          <pre class="raw-dump">{plan.skipped.map(({ line, reason }) => `${line} · ${reason}`).join('\n')}</pre>
        </div>
      )}
      {plan.add.length + plan.remove.length === 0 && (
        <p class="hint">
          {plan.mode === DNS_ADD_MODE ? 'Резервный DNS уже настроен и отвечает.' : 'Эталонный DNS уже настроен — менять нечего.'}
        </p>
      )}
    </div>
  )
}

// Пробы эталона (агент v0.57+): кто отвечает, кого агент не ставит. Ответ
// старого агента проб не несёт -- строка «с агента v0.57».
function ProbeList({ probes }) {
  if (!probes) return <p class="hint dns-probes-none">{T.noProbes}</p>
  const skipped = skippedServersText(probes)
  return (
    <div class="dns-probes">
      <p class="access-subtitle v057-subtitle">{T.probesTitle}</p>
      <div class="card card-rows">
        {probeRows(probes).map((r) => (
          <DataRow key={r.key} dot={r.tone} title={r.title} value={r.value} valueSub={r.detail} valueTone={r.tone === 'ok' ? undefined : r.tone} />
        ))}
      </div>
      {skipped && <p class="hint dns-probes-skipped">{skipped}</p>}
    </div>
  )
}

// «Эталонный DNS» (до v0.57 -- «Сброс DNS») -- экран, перенесённый из операторского дашборда (решение
// оператора № 5). Порядок экрана и есть его защита:
//
//   1. Роутеру с агентом ниже пола версии экран не рисует ни одной кнопки --
//      вторая преграда, независимая от отказа бэкенда.
//   2. Первая кнопка -- «посмотреть», а не «сбросить». Сброс открывается
//      только после предпросмотра и закрывается снова после каждого сброса.
//   3. Ответ, который не похож на предпросмотр, -- громкое предупреждение:
//      на «посмотреть» роутер ответил сбросом, значит что-то уже случилось.
//   4. После сброса -- путь к снимку «до» и три постусловия по свежему отчёту.
export function DNSResetBody({ routerID, routerName, asleep, openSheet, showTitle = true, onApplied }) {
  const deadline = { deadlineMs: asleep ? 6 * 60_000 : 90_000 }
  const [settings, setSettings] = useState(null)
  const [loadError, setLoadError] = useState(null)
  const [before, setBefore] = useState([])
  const [after, setAfter] = useState(null)
  const [mode, setMode] = useState(DNS_ADD_MODE)
  const [previewState, setPreviewState] = useState(null)
  const [prepared, setPrepared] = useState(null)
  const [expired, setExpired] = useState(false)
  const [reset, setReset] = useState(null)
  // Момент сброса по часам роутера (из имени снимка): отчёты не новее него -- про состояние до сброса.
  const [resetAt, setResetAt] = useState(null)
  // '' -- ещё не копировали, 'ok' / 'fail' -- итог последнего нажатия.
  const [copyState, setCopyState] = useState('')
  // Поздний ответ про роутер не должен трогать закрытый экран или перебивать новый сброс.
  const aliveRef = useRef(true)
  const resetSeq = useRef(0)
  const previewSeq = useRef(0)
  useLayoutEffect(() => () => { aliveRef.current = false }, [])

  function copyCommands() {
    if (!prepared?.commands || Date.now() >= prepared.expiresAt) return
    copyText(prepared.commands).then((ok) => setCopyState(ok ? 'ok' : 'fail'))
  }
  const preview = useCommand(routerID)
  const recheck = useCommand(routerID)

  useEffect(() => {
    previewSeq.current++
    resetSeq.current++
    setPreviewState(null)
    setPrepared(null)
    setExpired(false)
    setReset(null)
    setAfter(null)
    setResetAt(null)
    setCopyState('')
    Promise.all([fetchRouterSettings(routerID), fetchRouterChecks(routerID)])
      .then(([s, c]) => {
        setSettings(s)
        setBefore(c?.checks ?? [])
        setLoadError(null)
      })
      .catch(() => setLoadError('Не удалось прочитать настройки роутера.'))
  }, [routerID])

  useEffect(() => {
    if (!prepared) return undefined
    const timer = setTimeout(() => setExpired(true), Math.max(0, prepared.expiresAt - Date.now()))
    return () => clearTimeout(timer)
  }, [prepared])

  const available = dnsResetAvailable(settings)
  const planned = dnsPlansAvailable(settings)
  const additive = planned && mode === DNS_ADD_MODE
  const applyLabel = additive ? 'Добавить резервный DNS' : T.resetButton
  const currentPreview = previewState?.routerID === routerID ? previewState.result : null
  const parsed = !planned && currentPreview?.status === 'ok' ? parsePreview(currentPreview.output) : null
  const plan = parseDNSPlan(currentPreview, mode)
  const hasChanges = (plan?.add.length ?? 0) + (plan?.remove.length ?? 0) > 0
  const notAPreview = currentPreview?.status === 'ok' && !parsed && !plan
  const previewUnreachable = referenceUnreachable(currentPreview)
  const previewOverride = dnsOverrideActive(currentPreview)
  const canApply = Boolean(planned && prepared?.routerID === routerID && prepared.mode === mode && hasChanges && !expired)

  function selectMode(next) {
    if (next === mode) return
    previewSeq.current++
    setMode(next)
    setPreviewState(null)
    setPrepared(null)
    setExpired(false)
    setCopyState('')
  }

  function askPreview() {
    const seq = ++previewSeq.current
    setPreviewState(null)
    setPrepared(null)
    setExpired(false)
    setCopyState('')
    const args = planned ? { dry_run: true, mode } : { dry_run: true }
    preview.run('dns_reset', args, deadline).then((res) => {
      if (!aliveRef.current || seq !== previewSeq.current) return
      setPreviewState({ routerID, result: res })
      const checked = parseDNSPlan(res, mode)
      if (planned && checked) setPrepared({ ...checked, routerID, expiresAt: Date.now() + checked.validFor * 1000 })
    })
  }

  function loadAfter() {
    recheck.run('force_recheck', {}, deadline).then((res) => {
      // Отказ роутера (MINI-05): отчёт не обновился, перечитывать нечего.
      if (res?.status !== 'ok') return
      return fetchRouterChecks(routerID)
        .then((c) => setAfter(c?.checks ?? []))
        .catch(() => {})
    })
  }

  const recheckProblem = recheck.busy
    ? ''
    : recheck.error
      ? errorText(recheck.error)
      : recheck.result && recheck.result.status !== 'ok'
        ? agentOwnText(recheck.result, 'Роутер не выполнил повторную проверку — отчёт не обновлён.')
        : ''

  function askReset() {
    if (!routerName || !canApply || Date.now() >= prepared.expiresAt) return
    // Кнопка закрывается в момент отправки, а не по приходу ответа: ответа
    // может не быть вовсе (таймаут, спящий роутер), а команда уже в очереди.
    // Отмена в шите тоже потребует нового предпросмотра -- для самого опасного
    // действия цикла это правильная цена.
    setPrepared(null)
    openSheet(
      confirmSheet({
        routerID,
        title: `${applyLabel} на «${routerName}»?`,
        body: additive ? `Наберите имя роутера «${routerName}». Его текущие DNS-серверы сохранятся.` : dnsResetConfirmBody(routerName),
        action: 'dns_reset',
        args: { dry_run: false, mode, plan_id: prepared.id },
        buttonLabel: applyLabel,
        commandLabel: additive ? 'добавление резервного DNS' : 'сброс DNS',
        danger: true,
        asleep,
        confirmPhrase: routerName || '',
        onResult: (res) => {
          const parsedReset = { ...parseReset(res), additive }
          setReset(parsedReset)
          const seq = ++resetSeq.current
          const snapMs = snapshotResetAt(parsedReset.snapshot)
          setResetAt(snapMs)
          // Часы роутера могли уйти вперёд сервера: метки отчётов тогда
          // серверные. Оценка серверного времени на момент ответа -- по
          // ответу сервера про роутер.
          const replyMs = Date.now()
          if (snapMs != null) {
            Promise.resolve()
              .then(() => fetchRouter(routerID))
              .then((r) => {
                if (!aliveRef.current || seq !== resetSeq.current) return
                const offset = serverClockOffset(r?.router, Date.now())
                setResetAt(serverAwareResetAt(snapMs, replyMs, offset))
              })
              .catch(() => {})
          }
          setAfter(null)
          if (res?.status !== 'err') {
            loadAfter()
            onApplied?.()
          }
        },
      }),
    )
  }

  return (
    <div class={showTitle ? 'screen dns-reset-screen' : 'dns-reset-screen'}>
      {showTitle && <h1 class="screen-title">{T.title}</h1>}
      {showTitle && routerName && <p class="router-lastseen">{routerName}</p>}
        {loadError && <p class="state state-error">{loadError}</p>}
        {settings && settings.role !== 'admin' && <p class="hint">{T.adminOnly}</p>}
        {settings && settings.role === 'admin' && !available && (
          <p class="hint">
            {agentGateNote(settings.agent_version, T.tooOld)}
          </p>
        )}

        {available && (
          <>
            {planned && (
              <Section title="Режим DNS">
                <button type="button" class="btn btn-ghost" aria-pressed={additive} disabled={preview.busy} onClick={() => selectMode(DNS_ADD_MODE)}>Добавить резерв</button>
                <button type="button" class="btn btn-ghost" aria-pressed={!additive} disabled={preview.busy} onClick={() => selectMode(DNS_REPLACE_MODE)}>Заменить на эталон</button>
              </Section>
            )}
            <Section title="Что изменится">
              <p class="hint">{additive ? 'Роутер проверит резервный DNS Cloudflare (1.0.0.1) и сохранит все действующие серверы.' : T.intro}</p>
              <button type="button" class="btn btn-ghost btn-wide" disabled={preview.busy} onClick={askPreview}>
                {preview.busy ? 'Спрашиваем роутер…' : T.previewButton}
              </button>
              {preview.error && <p class="state state-error">{preview.error}</p>}
              {previewUnreachable && (
                <>
                  <p class="state state-error dns-unreachable">{T.unreachable}</p>
                  <ProbeList probes={parseProbes(currentPreview)} />
                </>
              )}
              {previewOverride && (
                <p class="state state-error dns-override-refused">{dnsOverrideText(currentPreview)}</p>
              )}
              {currentPreview && currentPreview.status !== 'ok' && !previewUnreachable && !previewOverride && (
                <p class="state state-error">{agentReplyText(currentPreview, 'Роутер не показал предпросмотр — попробуйте ещё раз через минуту.')}</p>
              )}
              {notAPreview && (
                <p class="state state-error">
                  {`Роутер ответил не предпросмотром — возможно, настройки DNS уже изменены. Сбрасывать не нужно: откройте ${placeText('dnsSplit')}.`}
                </p>
              )}
              {parsed && (
                <div class="card">
                  <p class="traffic-title">{previewText(parsed)}</p>
                  {parsed.remove.length > 0 && <pre class="raw-dump">{parsed.remove.map((l) => `− ${l}`).join('\n')}</pre>}
                  {parsed.keep.length > 0 && <pre class="raw-dump">{parsed.keep.map((l) => `= ${l}`).join('\n')}</pre>}
                </div>
              )}
              {plan && <DNSPlanPreview plan={plan} />}
              {(plan || parsed) && <ProbeList probes={parseProbes(currentPreview)} />}
            </Section>

            <Section title="Применение">
              <button
                type="button"
                class="btn btn-danger btn-wide"
                disabled={!routerName || !resetEnabled({ previewed: canApply })}
                onClick={askReset}
              >
                {applyLabel}
              </button>
              {!planned && <p class="hint">Обновите агент, чтобы применять проверенный план DNS.</p>}
              {planned && expired && <p class="hint">План истёк. Запросите новый предпросмотр.</p>}
              {planned && !expired && !canApply && !previewOverride && !previewUnreachable && (!plan || hasChanges) && <p class="hint">{T.previewFirst}</p>}
            </Section>

            {reset && (
              <Section title={reset.additive ? 'После добавления резерва' : 'После сброса'}>
                <p class={`state${reset.status === 'ok' && reset.snapshot ? '' : ' state-error'}`}>{doneText(reset, { additive: Boolean(reset.additive) })}</p>
                {(reset.status !== 'err' || reset.unreachable) && <ProbeList probes={reset.probes} />}
                {reset.status !== 'err' && (
                  <div class="card card-rows">
                    {postconditionRows({ before, after: after ?? before, resetAt }).map((r) => (
                      <DataRow
                        key={r.key}
                        dot={r.tone === 'muted' ? undefined : r.tone}
                        title={r.title}
                        value={r.value}
                        valueTone={r.tone === 'ok' ? undefined : r.tone}
                      />
                    ))}
                  </div>
                )}
                {reset.status !== 'err' && (
                  <button type="button" class="btn btn-ghost btn-wide" disabled={recheck.busy} onClick={loadAfter}>
                    {recheck.busy ? 'Спрашиваем роутер…' : T.checkAgain}
                  </button>
                )}
                {recheckProblem && <p class="state state-error">{recheckProblem}</p>}
              </Section>
            )}
          </>
        )}
        {canApply && prepared.commands && (
          <Section title={T.manualTitle}>
            <p class="hint">{T.manualIntro}</p>
            <pre class="raw-dump dns-commands">{prepared.commands}</pre>
            <button type="button" class="btn btn-ghost btn-wide dns-copy" onClick={copyCommands}>
              {T.copyButton}
            </button>
        {copyState === 'ok' && <p class="result-note">{T.copied}</p>}
        {copyState === 'fail' && <p class="result-note result-note-error">{T.copyFailed}</p>}
      </Section>
    )}
    </div>
  )
}

export function DNSResetScreen(props) {
  return (
    <Overlay title={T.title} backLabel="Настройки" onBack={props.onClose}>
      <DNSResetBody {...props} />
    </Overlay>
  )
}
