import { useState } from 'preact/hooks'
import { fetchIncidentHistory, silenceIncident, ackIncident, muteIncident } from '../api.js'
import { incidentStoryView } from '../incidentStory.js'
import { whenText, sinceText, untilText } from '../when.js'
import { errorText } from '../errorText.js'
import { ErrorLine } from '../ui/ErrorLine.jsx'
import { Quoted } from '../ui/Q.jsx'
import { useCommand } from '../useCommand.js'
import { confirmSheet, localSheet } from '../sheet.js'
import { ACTION_LABELS, checkLabel, tunnelOf, commandOutcomeLabel, incidentCopy } from '../labels.js'

const SILENCE_OPTIONS = [
  { ttl: '1h', labelKey: 'silence1h' },
  { ttl: '4h', labelKey: 'silence4h' },
  { ttl: '24h', labelKey: 'silence24h' },
]

export function silenceChoices() {
  return [
    ...SILENCE_OPTIONS.map((o) => ({ value: o.ttl, label: ACTION_LABELS[o.labelKey] })),
    { value: 'ack', label: ACTION_LABELS.ack },
    { value: 'mute', label: ACTION_LABELS.mute, danger: true },
  ]
}

function isSuppressed(incident) {
  return incident.acked || (incident.silenced_until != null && new Date(incident.silenced_until) > new Date())
}

function CommandButton({ routerID, action, args = {}, label, busyLabel, mutatingText, asleep, wrapClass, btnClass = 'btn btn-primary', onDone, openSheet, sheetTitle }) {
  const { busy, result, error, run } = useCommand(routerID)

  function handleClick() {
    if ((mutatingText || asleep) && openSheet) {
      openSheet(
        confirmSheet({
          routerID,
          title: sheetTitle ?? label,
          body: mutatingText ?? 'Роутер сейчас не на связи. Команда встанет в очередь и выполнится, когда он проснётся.',
          action,
          args,
          buttonLabel: mutatingText ? 'Да, выполнить' : 'Поставить в очередь',
          danger: Boolean(mutatingText),
          asleep,
          onDone,
        }),
      )
      return
    }
    run(action, args, { deadlineMs: asleep ? 6 * 60_000 : 90_000 }).then((res) => {
      if (res?.status === 'ok' && onDone) onDone()
    })
  }

  return (
    <div class={wrapClass}>
      <button type="button" class={btnClass} disabled={busy} onClick={handleClick}>
        {busy ? (busyLabel ?? 'Выполняю…') : label}
      </button>
      {busy && <p class="state">Ждём ответа от роутера…</p>}
      {result && (
        <p class={`state${result.status === 'ok' ? '' : ' state-error'}`}>
          <Quoted text={commandOutcomeLabel(action, result)} />
        </p>
      )}
      {error && <p class="state state-error">{error}</p>}
    </div>
  )
}

export function IncidentCard({ routerID, incident, onUpdate, asleep, onDone, openSheet, whySuppressed = false, tunnels = [], primary = false, onRepair }) {
  const [expanded, setExpanded] = useState(false)
  const [history, setHistory] = useState(null)
  const [historyTruncated, setHistoryTruncated] = useState(false)
  const [historyError, setHistoryError] = useState(null)

  function loadHistory() {
    setHistoryError(null)
    fetchIncidentHistory(routerID, incident.check_name)
      .then((data) => {
        setHistory(incidentStoryView(data))
        setHistoryTruncated(!!data.truncated)
      })
      .catch((err) => setHistoryError(errorText(err)))
  }

  function toggleHistory() {
    const next = !expanded
    setExpanded(next)
    if (next && history == null) loadHistory()
  }

  const suppressed = isSuppressed(incident)
  const { what, why, code } = incidentCopy(incident.check_name, tunnels)
  const lineName = tunnelOf(incident.check_name, tunnels)?.name || null

  function askSilence() {
    if (!openSheet) return
    openSheet(
      localSheet({
        title: ACTION_LABELS.silenceGroup,
        body: `«${what}» — когда напомнить снова? Роутер это не меняет: только уведомления.`,
        choices: silenceChoices(),
        perform: (_typed, _values, choice) => {
          if (choice === 'ack') return ackIncident(routerID, incident.check_name)
          if (choice === 'mute') return muteIncident(routerID, incident.check_name)
          return silenceIncident(routerID, incident.check_name, choice)
        },
        onDone: (data) => {
          if (data?.incident) onUpdate(data.incident)
        },
      }),
    )
  }

  const tunnelID = incident.check_name.startsWith('tunnel_') ? incident.check_name.slice('tunnel_'.length) : null

  return (
    <li class="card incident-card">
      <div class="incident-head">
        <span class="row-title">
          <Quoted text={what} />
        </span>
        {code && <u class="data-row-code">{code}</u>}
        {incident.hard_since && <span class="incident-since">{sinceText(incident.hard_since)}</span>}
      </div>

      {why && !whySuppressed && <p class="incident-why">{why}</p>}

      {tunnelID && (
        <button type="button" class={`btn ${primary ? 'btn-primary' : 'btn-ghost'} btn-wide repair-open`} onClick={() => onRepair?.({ checkName: incident.check_name, lineName: lineName || tunnelID })}>
          Починить
        </button>
      )}
      {(tunnelID || !suppressed) && (
        <div class="action-row action-row-pair incident-actions-row">
          {tunnelID && (
            <CommandButton
              routerID={routerID}
              action="tunnel_restart"
              args={{ tunnel_id: tunnelID }}
              label={ACTION_LABELS.restartTunnel}
              busyLabel="Перезапускаю…"
              mutatingText={`Перезапустить ${checkLabel(incident.check_name, tunnels)}? Связь через него на несколько секунд прервётся.`}
              asleep={asleep}
              wrapClass="restart-block"
              btnClass="btn btn-ghost"
              onDone={onDone}
              openSheet={openSheet}
              sheetTitle={ACTION_LABELS.restartTunnel}
            />
          )}
          {!suppressed && (
            <button type="button" class="btn btn-ghost" onClick={askSilence}>
              {ACTION_LABELS.silenceGroup}…
            </button>
          )}
        </div>
      )}

      {suppressed && (
        <span class="badge badge-offline incident-quiet">
          {incident.acked
            ? 'Вижу проблему — напомним после восстановления'
            : `Уведомления скрыты до ${untilText(incident.silenced_until)}`}
        </span>
      )}

      <button type="button" class="link-quiet incident-history-toggle" onClick={toggleHistory}>
        {expanded ? 'Скрыть историю' : 'История за 24ч'}
      </button>

      {expanded && (
        <div class="incident-history">
          <ErrorLine text={historyError} onRetry={loadHistory} />
          {historyError == null && history == null && <p class="state">Загрузка…</p>}
          {history != null && history.length === 0 && <p class="state">Нет событий за 24ч</p>}
          {history != null && history.length > 0 && (
            <>
              {historyTruncated && <p class="state">показаны только последние события</p>}
              <ul class="list-reset history-list">
                {history.map((t, i) => (
                  <li key={`${t.at}-${t.kind}-${i}`} class={`history-entry history-entry-${t.tone}`}>
                    <span>{whenText(t.at)} · {t.title}</span>
                    {t.detail && <small>{t.detail}</small>}
                  </li>
                ))}
              </ul>
            </>
          )}
        </div>
      )}
    </li>
  )
}
