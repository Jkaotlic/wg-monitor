import { useEffect, useLayoutEffect, useRef, useState } from 'preact/hooks'
import { fetchVPNAccounts, fetchAwg3Issuable, fetchSelfhosted, fetchRouterSettings, fetchReplaceStatus, startReplace } from '../api.js'
import { accountSummary, optionRows } from '../cabinet.js'
import { errorText } from '../errorText.js'
import { replaceView, startErrorText, stepValue, replaceLeftover } from '../replace.js'
import { Overlay } from '../ui/Overlay.jsx'
import { Section } from '../ui/Section.jsx'
import { ListRow } from '../ui/ListRow.jsx'
import { DataRow } from '../ui/DataRow.jsx'
import { Q, Quoted } from '../ui/Q.jsx'

// Мастер замены конфига VPN-туннеля.
//
// Экран не владеет операцией: она идёт в бэкенде и переживает его закрытие.
// Поэтому при открытии он первым делом спрашивает, не идёт ли замена уже --
// её могли запустить с другого устройства, — и показывает шаги вместо формы.
//
// Прежний туннель остаётся на роутере всегда. Об этом сказано до нажатия, а
// не после: именно это свойство делает операцию обратимой.
const POLL_MS = 3000

export function ReplaceScreen(props) {
  return <RouterReplaceScreen key={props.routerID} {...props} />
}

function RouterReplaceScreen({ routerID, tunnel, policyName, canStart = true, onClose, onDone, onOpenCabinet, onOpenTunnel, backLabel = 'Туннели' }) {
  const [job, setJob] = useState(null)
  const [accounts, setAccounts] = useState(null)
  const [awg3Panels, setAwg3Panels] = useState([])
  const [selfhosted, setSelfhosted] = useState([])
  const [pick, setPick] = useState(null)
  const [rebindRules, setRebindRules] = useState(true)
  const [confText, setConfText] = useState('')
  const [confName, setConfName] = useState('')
  const [error, setError] = useState('')
  const [pollError, setPollError] = useState('')
  const [starting, setStarting] = useState(false)
  const alive = useRef(true)
  const startInFlight = useRef(false)
  const pollGeneration = useRef(0)

  useLayoutEffect(() => () => { alive.current = false }, [])

  useEffect(() => {
    const controller = new AbortController()
    const { signal } = controller
    let timer = null
    let wake = null
    const wait = () => new Promise((resolve) => {
      wake = () => {
        clearTimeout(timer)
        wake = null
        resolve()
      }
      timer = setTimeout(wake, POLL_MS)
    })
    const pollOnce = async () => {
      const generation = pollGeneration.current
      try {
        const status = await fetchReplaceStatus(routerID, { signal })
        if (!signal.aborted && generation === pollGeneration.current) {
          setJob(status)
          setPollError('')
        }
      } catch (e) {
        if (!signal.aborted && generation === pollGeneration.current) setPollError(errorText(e))
      }
    }
    const loop = async () => {
      while (!signal.aborted) {
        if (document.visibilityState === 'visible' && !startInFlight.current) await pollOnce()
        if (!signal.aborted) await wait()
      }
    }
    // Возврат на вкладку прерывает паузу. Пока идёт запрос, будить нечего.
    const onVisibilityChange = () => {
      if (document.visibilityState === 'visible') wake?.()
    }
    document.addEventListener('visibilitychange', onVisibilityChange)
    loop()
    fetchVPNAccounts(routerID)
      .then((data) => {
        if (alive.current) setAccounts((data.accounts ?? []).filter((account) => account.provider !== 'amnezia'))
      })
      .catch(() => {
        if (alive.current) setAccounts([])
      })
    fetchAwg3Issuable(routerID)
      .then((data) => {
        if (alive.current) setAwg3Panels((data?.panels ?? []).filter((p) => !p.unavailable && (p.ifaces ?? []).length > 0))
      })
      .catch(() => {})
    fetchRouterSettings(routerID)
      .then((s) => {
        if (!alive.current || s?.role !== 'admin') return
        return fetchSelfhosted()
          .then((data) => {
            if (alive.current) setSelfhosted((data?.instances ?? []).filter((i) => i.enabled !== false))
          })
          .catch(() => {})
      })
      .catch(() => {})
    return () => {
      document.removeEventListener('visibilitychange', onVisibilityChange)
      controller.abort()
      wake?.()
    }
  }, [routerID])

  const view = replaceView(job)
  const leftover = onOpenTunnel ? replaceLeftover(view, tunnel) : null
  const hasPolicy = Boolean(String(policyName ?? '').trim())
  const effectiveRebind = hasPolicy ? rebindRules : true

  function start() {
    if (!pick || !canStart || startInFlight.current) return
    startInFlight.current = true
    // Запрос, уже ушедший до запуска, тоже мог увидеть прежнее состояние.
    pollGeneration.current++
    setStarting(true)
    setError('')
    const payload = {
      provider: pick.provider,
      option_id: pick.option.id,
      old_tunnel_id: tunnel.id,
      policy_name: policyName || '',
      rebind_rules: effectiveRebind,
    }
    if (pick.instanceID) payload.instance_id = pick.instanceID
    if (pick.conf) payload.conf = pick.conf
    if (pick.tunnelName) payload.tunnel_name = pick.tunnelName
    startReplace(routerID, payload)
      .then((j) => {
        if (alive.current) {
          setJob({ ...j, steps: j.steps ?? [] })
          setPollError('')
        }
      })
      .catch((err) => {
        if (alive.current) setError(startErrorText(err))
      })
      .finally(() => {
        startInFlight.current = false
        if (alive.current) setStarting(false)
      })
  }

  function handleConfFile(e) {
    const file = e.currentTarget.files?.[0]
    if (!file) return
    if (file.size > 50 * 1024) {
      setError('Файл конфига больше 50 КиБ — выберите текстовый файл .conf.')
      return
    }
    if (!confName && file.name) {
      const stem = file.name.replace(/\.conf$/i, '').toLowerCase().replace(/[^a-z0-9_-]+/g, '_').replace(/^[^a-z]+/, '')
      if (stem.length >= 2) setConfName(stem.slice(0, 32))
    }
    const reader = new FileReader()
    reader.onload = () => {
      if (alive.current && typeof reader.result === 'string') setConfText(reader.result)
    }
    reader.readAsText(file)
  }

  function pickCustomConf() {
    const trimmed = confText.trim()
    if (!trimmed) {
      setError('Вставьте содержимое файла .conf или выберите файл.')
      return
    }
    setError('')
    const tName = confName.trim() || 'conf_replace'
    setPick({
      provider: 'conf',
      option: { id: tName, label: `Свой .conf (${tName})` },
      conf: trimmed,
      tunnelName: confName.trim(),
    })
  }

  const showForm = view.idle && !starting

  return (
    <Overlay title="Заменить конфиг" backLabel={backLabel} onBack={onClose}>
      <div class="screen">
        <h1 class="screen-title">
          Заменить конфиг <Q>{tunnel.name || tunnel.title || tunnel.id}</Q>
        </h1>
        <p class="router-lastseen">
          {hasPolicy
            ? <>Новый VPN-туннель встанет рядом, и только когда он заработает, правила <Q>{policyName}</Q> и привязанные домены/IP перейдут на него. Прежний останется на роутере выключенным.</>
            : <>Новый VPN-туннель встанет рядом, и только когда он заработает, правила маршрутизации с прежнего туннеля перейдут на него. Прежний останется на роутере выключенным.</>}
        </p>

        {error && <p class="state state-error">{error}</p>}
        {pollError && <p class="state state-error" role="status">Не удалось обновить состояние замены. {pollError}</p>}

        {!view.idle && (
          <Section title={view.running ? 'Идёт замена' : 'Чем кончилось'}>
            <div class="card card-rows">
              {view.steps.map((s) => (
                <DataRow
                  key={s.name}
                  dot={s.tone === 'off' ? undefined : s.tone === 'sig' ? 'sig' : s.tone}
                  title={s.title}
                  code={s.detail}
                  value={stepValue(s.status, view.running)}
                  valueTone={s.tone === 'off' ? undefined : s.tone === 'sig' ? undefined : s.tone}
                />
              ))}
              {view.headline && (
                <p class={`card-foot${view.tone === 'danger' ? ' card-foot-bad' : ''}`}>{view.headline}</p>
              )}
              {view.rollback && <p class="card-foot">Откат: {view.rollback}</p>}
            </div>
            {leftover && (
              <div class="card replace-leftover">
                <p class="traffic-detail">
                  <Quoted text={leftover.text} />
                </p>
                <button
                  type="button"
                  class="btn btn-ghost btn-wide"
                  onClick={() => {
                    onDone?.()
                    onOpenTunnel(leftover.tunnelID)
                  }}
                >
                  <Quoted text={leftover.button} />
                </button>
              </div>
            )}
            {view.running ? (
              <p class="hint">
                Можно закрыть приложение: замена идёт на сервере и договорит сама. Бот напишет в
                личку, чем кончилось.
              </p>
            ) : (
              <button type="button" class="btn btn-primary btn-wide" onClick={() => { onDone?.(); onClose() }}>
                Понятно
              </button>
            )}
          </Section>
        )}

        {showForm && pick && (
          <Section title="Что произойдёт">
            <div class="card card-rows">
              <DataRow title="Заменяем" code={tunnel.id} value={tunnel.name || tunnel.title || tunnel.id} />
              <DataRow title="Новый конфиг" code={pick.provider} value={pick.option.label} />
              {/* В code стоит то, что оператор может сверить с роутером:
                  идентификатор туннеля, имя кабинета. Здесь раньше стояло
                  «route_policy_promote» -- имя внутренней команды бэкенда,
                  которого нет ни в одном экране роутера и которое человеку
                  сверять не с чем. У политики опознаётся она сама -- по имени. */}
              {hasPolicy && <DataRow title="Набор правил" value={policyName} />}
              <DataRow title="Правила доменов/IP" value={effectiveRebind ? 'перенести на новый' : 'не трогать'} />
              <p class="card-foot">
                {pick.provider === 'conf'
                  ? 'Семь шагов: подготовить переданный .conf, проверить его на роутере, поднять новый VPN-туннель рядом, дождаться обмена ключами, перевести правила, проверить адрес выхода и только потом выключить прежний. Не сработает любой шаг — откат вернёт всё как было, а прежний VPN-туннель никуда не денется.'
                  : 'Семь шагов: выпустить настройки, проверить совместимость на роутере, поднять новый VPN-туннель рядом, дождаться обмена ключами, перевести правила, проверить адрес выхода и только потом выключить прежний. Не сработает любой шаг — откат вернёт всё как было, а прежний VPN-туннель никуда не денется.'}
              </p>
            </div>
            {hasPolicy && (
              <div class="card">
                <label class="field-check">
                  <input type="checkbox" checked={rebindRules} onInput={(e) => setRebindRules(e.currentTarget.checked)} />
                  {' '}Перенести также индивидуальные правила (DNS и статика) с прежнего туннеля
                </label>
              </div>
            )}
            {!canStart && <p class="state" role="status">Исходный VPN-туннель отсутствует в последних проверках.</p>}
            <div class="action-row">
              <button type="button" class="btn btn-primary" disabled={starting || !canStart} onClick={start}>
                {starting ? 'Запускаем…' : 'Заменить конфиг'}
              </button>
              <button type="button" class="btn btn-ghost" onClick={() => setPick(null)}>
                Выбрать другой
              </button>
            </div>
          </Section>
        )}

        {showForm && !pick && (
          <>
            {onOpenCabinet && (
              <Section title="Кабинеты провайдеров">
                <button type="button" class="btn btn-ghost btn-wide" onClick={() => onOpenCabinet('amnezia')}>Кабинет Amnezia Premium</button>
                <button type="button" class="btn btn-ghost btn-wide" onClick={() => onOpenCabinet('hidemy')}>Кабинет HideMy.name</button>
              </Section>
            )}
            {accounts == null && !error && <p class="state">Спрашиваем кабинеты…</p>}
            {(accounts ?? []).map((acc) => {
              const summary = accountSummary(acc)
              const options = optionRows(acc).filter((o) => o.available)
              return (
                <Section key={acc.provider} title={summary.title}>
                  {summary.full && <p class="hint">{summary.fullNote}</p>}
                  {summary.canIssue ? (
                    <ul class="card list-reset">
                      {options.map((o) => (
                        <ListRow
                          key={o.id}
                          title={o.label}
                          sub={o.note}
                          onClick={() => setPick({ provider: acc.provider, option: o })}
                        />
                      ))}
                    </ul>
                  ) : (
                    !summary.full && (
                      <div class="card">
                        <p class="traffic-detail">
                          <Quoted text={summary.reason} />
                        </p>
                      </div>
                    )
                  )}
                </Section>
              )
            })}
            {awg3Panels.map((p) => (
              <Section key={`awg3-${p.id}`} title={`Панель VPN-сервера: ${p.label || p.id}`}>
                <ul class="card list-reset">
                  {(p.ifaces ?? []).map((ifc) => (
                    <ListRow
                      key={ifc.id}
                      title={ifc.title || ifc.id}
                      sub={`новый пир на ${ifc.id}`}
                      onClick={() => setPick({
                        provider: 'awg3panel',
                        instanceID: p.id,
                        option: { id: ifc.id, label: `${p.label || p.id} (${ifc.title || ifc.id})` },
                      })}
                    />
                  ))}
                </ul>
              </Section>
            ))}
            {selfhosted.length > 0 && (
              <Section title="Свои VPN-серверы (Self-Hosted)">
                <ul class="card list-reset">
                  {selfhosted.map((inst) => (
                    <ListRow
                      key={inst.id}
                      title={inst.label || inst.endpoint_host || inst.id}
                      sub={inst.endpoint_host ? `${inst.endpoint_host}:${inst.endpoint_port}` : inst.id}
                      onClick={() => setPick({
                        provider: 'selfhosted',
                        instanceID: inst.id,
                        option: { id: inst.id, label: inst.label || inst.id },
                      })}
                    />
                  ))}
                </ul>
              </Section>
            )}
            <Section title="Свой файл .conf">
              <div class="card">
                <div class="field">
                  <label for="replace-conf-file">Файл конфигурации (.conf)</label>
                  <input id="replace-conf-file" type="file" onChange={handleConfFile} />
                </div>
                <div class="field">
                  <label for="replace-conf-name">Имя нового VPN-туннеля (необязательно)</label>
                  <input
                    id="replace-conf-name"
                    type="text"
                    placeholder="conf_replace"
                    value={confName}
                    onInput={(e) => setConfName(e.currentTarget.value)}
                  />
                </div>
                <div class="field">
                  <label for="replace-conf-text">Или вставьте текст .conf</label>
                  <textarea
                    id="replace-conf-text"
                    rows={4}
                    placeholder="[Interface]&#10;PrivateKey = ...&#10;[Peer]&#10;PublicKey = ..."
                    value={confText}
                    onInput={(e) => setConfText(e.currentTarget.value)}
                  />
                </div>
                <button type="button" class="btn btn-ghost btn-wide" onClick={pickCustomConf}>
                  Использовать свой .conf
                </button>
              </div>
            </Section>
          </>
        )}
      </div>
    </Overlay>
  )
}
