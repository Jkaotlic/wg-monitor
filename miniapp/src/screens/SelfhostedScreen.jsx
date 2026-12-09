import { useEffect, useRef, useState } from 'preact/hooks'
import { fetchSelfhosted, fetchAwg3Panels } from '../api.js'
import { isRussianText, SESSION_TEXT } from '../errorText.js'
import { instanceRows, SELFHOSTED_TEXTS } from '../selfhostedForm.js'
import { AWG3_TEXTS, panelRows } from '../awg3Panel.js'
import { Overlay } from '../ui/Overlay.jsx'
import { ListRow } from '../ui/ListRow.jsx'
import { Section } from '../ui/Section.jsx'
import { ErrorLine } from '../ui/ErrorLine.jsx'

// «Серверы» Парка («Свои VPS» и «Панели VPN-серверов») -- только админ. Серверы общие для всех роутеров:
// слой всего парка, в адрес пишется (?open=selfhosted). Ниже -- awg3-панели
// отдельной группой (v0.49); группа есть, только когда экран умеет их
// открывать (onOpenAwg3), и только тогда панели спрашиваются.
export function SelfhostedScreen({ part = 'all', backLabel = 'Назад', onClose, onOpenInstance, onOpenAwg3, onAddAwg3 }) {
  const [rows, setRows] = useState(null)
  const [error, setError] = useState('')
  const [vpsNotConfigured, setVpsNotConfigured] = useState(false)
  const [panels, setPanels] = useState(null)
  const [panelsError, setPanelsError] = useState('')
  const alive = useRef(true)
  const showVps = part !== 'awg3'
  const showPanels = Boolean(onOpenAwg3) && part !== 'vps'
  const title = part === 'vps' ? 'Свои VPS' : part === 'awg3' ? AWG3_TEXTS.group : SELFHOSTED_TEXTS.title

  const loadVps = () => {
    setError('')
    setVpsNotConfigured(false)
    fetchSelfhosted()
      .then((resp) => {
        if (alive.current) setRows(instanceRows(resp?.instances))
      })
      .catch((err) => {
        if (!alive.current) return
        if (err?.status === 401) {
          setError(SESSION_TEXT)
          return
        }
        const unconfigured = err?.code === 'selfhosted_not_configured' || err?.code === 'cabinet_key_missing' || err?.code === 'cabinet_key_wrong'
        if (err?.code === 'selfhosted_not_configured') setVpsNotConfigured(true)
        setError(unconfigured && isRussianText(err?.serverMessage) ? err.serverMessage : SELFHOSTED_TEXTS.loadError)
      })
  }

  const loadPanels = () => {
    setPanelsError('')
    fetchAwg3Panels()
      .then((resp) => {
        if (alive.current) setPanels(panelRows(resp?.panels))
      })
      .catch((err) => {
        if (!alive.current) return
        if (err?.status === 401) {
          setPanelsError(SESSION_TEXT)
          return
        }
        if (err?.code === 'awg3_not_configured') {
          setPanelsError(AWG3_TEXTS.notConfigured)
          return
        }
        const keyErr = err?.code === 'cabinet_key_missing' || err?.code === 'cabinet_key_wrong'
        setPanelsError(keyErr && isRussianText(err?.serverMessage) ? err.serverMessage : AWG3_TEXTS.loadError)
      })
  }

  useEffect(() => {
    if (showVps) loadVps()
    if (showPanels) loadPanels()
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
          <ErrorLine text={error} onRetry={vpsNotConfigured ? undefined : loadVps} />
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
        {showVps && !vpsNotConfigured && (
          <button type="button" class="btn btn-primary btn-wide selfhosted-add" onClick={() => onOpenInstance('')}>
            {SELFHOSTED_TEXTS.add}
          </button>
        )}
        {showPanels && (
          <Section title={part === 'awg3' ? undefined : AWG3_TEXTS.group}>
            <p class="hint">{AWG3_TEXTS.groupIntro}</p>
            {panelsError ? (
              <ErrorLine text={panelsError} onRetry={panelsError === AWG3_TEXTS.notConfigured ? undefined : loadPanels} />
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
              <button type="button" class={`btn ${part === 'awg3' ? 'btn-primary' : 'btn-ghost'} btn-wide awg3-add`} onClick={() => onAddAwg3?.()}>
                {AWG3_TEXTS.add}
              </button>
            )}
          </Section>
        )}
      </div>
    </Overlay>
  )
}
