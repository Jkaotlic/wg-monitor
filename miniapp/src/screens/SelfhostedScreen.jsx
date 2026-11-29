import { useEffect, useRef, useState } from 'preact/hooks'
import { fetchSelfhosted, fetchAwg3Panels } from '../api.js'
import { instanceRows, SELFHOSTED_TEXTS } from '../selfhostedForm.js'
import { AWG3_TEXTS, panelRows } from '../awg3Panel.js'
import { Overlay } from '../ui/Overlay.jsx'
import { ListRow } from '../ui/ListRow.jsx'
import { Section } from '../ui/Section.jsx'

// «Серверы» Парка («Свои VPS» и «Панели VPN-серверов») -- только админ. Серверы общие для всех роутеров:
// слой всего парка, в адрес пишется (?open=selfhosted). Ниже -- awg3-панели
// отдельной группой (v0.49); группа есть, только когда экран умеет их
// открывать (onOpenAwg3), и только тогда панели спрашиваются.
export function SelfhostedScreen({ part = 'all', backLabel = 'Назад', onClose, onOpenInstance, onOpenAwg3, onAddAwg3 }) {
  const [rows, setRows] = useState(null)
  const [error, setError] = useState('')
  const [panels, setPanels] = useState(null)
  const [panelsError, setPanelsError] = useState('')
  const alive = useRef(true)
  const showVps = part !== 'awg3'
  const showPanels = Boolean(onOpenAwg3) && part !== 'vps'
  const title = part === 'vps' ? 'Свои VPS' : part === 'awg3' ? AWG3_TEXTS.group : SELFHOSTED_TEXTS.title
  useEffect(() => {
    let cancelled = false
    if (showVps) {
      fetchSelfhosted()
        .then((resp) => {
          if (!cancelled && alive.current) setRows(instanceRows(resp?.instances))
        })
        .catch(() => {
          if (!cancelled && alive.current) setError(SELFHOSTED_TEXTS.loadError)
        })
    }
    if (showPanels) {
      fetchAwg3Panels()
        .then((resp) => {
          if (!cancelled && alive.current) setPanels(panelRows(resp?.panels))
        })
        .catch((err) => {
          if (!cancelled && alive.current) setPanelsError(err?.code === 'awg3_not_configured' ? AWG3_TEXTS.notConfigured : AWG3_TEXTS.loadError)
        })
    }
    return () => {
      cancelled = true
    }
  }, [showVps, showPanels])
  useEffect(() => {
    alive.current = true
    return () => {
      alive.current = false
    }
  }, [])

  return (
    <Overlay title={title} backLabel={backLabel} onBack={onClose}>
      <div class="screen selfhosted">
        <h1 class="screen-title">{title}</h1>
        {showVps && <p class="hint">{SELFHOSTED_TEXTS.intro}</p>}
        {showVps && (error ? (
          <p class="state state-error">{error}</p>
        ) : rows == null ? (
          <p class="state">{SELFHOSTED_TEXTS.loading}</p>
        ) : rows.length === 0 ? (
          <p class="state">{SELFHOSTED_TEXTS.empty}</p>
        ) : (
          <ul class="card list-reset settings-card selfhosted-list">
            {rows.map((r) => (
              <ListRow key={r.id} title={r.title} sub={r.sub} onClick={() => onOpenInstance(r.id)} />
            ))}
          </ul>
        ))}
        {showVps && (
          <button type="button" class="btn btn-primary btn-wide selfhosted-add" onClick={() => onOpenInstance('')}>
            {SELFHOSTED_TEXTS.add}
          </button>
        )}
        {showPanels && (
          <Section title={part === 'awg3' ? undefined : AWG3_TEXTS.group}>
            <p class="hint">{AWG3_TEXTS.groupIntro}</p>
            {panelsError ? (
              <p class="state state-error">{panelsError}</p>
            ) : panels == null ? (
              <p class="state">{AWG3_TEXTS.loading}</p>
            ) : panels.length === 0 ? (
              <p class="state">{AWG3_TEXTS.empty}</p>
            ) : (
              <ul class="card list-reset settings-card awg3-list">
                {panels.map((p) => (
                  <ListRow key={p.id} title={p.title} sub={p.sub} tone={p.tone} onClick={() => onOpenAwg3(p.id)} />
                ))}
              </ul>
            )}
            {!panelsError && (
              <button type="button" class="btn btn-ghost btn-wide awg3-add" onClick={() => onAddAwg3?.()}>
                {AWG3_TEXTS.add}
              </button>
            )}
          </Section>
        )}
      </div>
    </Overlay>
  )
}
