import { useEffect, useRef, useState } from 'preact/hooks'
import { fetchRepairStatus, startRepair } from '../api.js'
import { repairView } from '../repair.js'
import { Overlay } from '../ui/Overlay.jsx'
import { Quoted } from '../ui/Q.jsx'
import { errorText } from '../errorText.js'

// Экран починки VPN-туннеля.
//
// Операцией владеет бэкенд, а не экран: её мог запустить сторож сам, пока
// приложение было закрыто. Поэтому экран сначала спрашивает состояние и
// только потом решает, показывать кнопку или ход работ.
const POLL_MS = 2000

function StepMark({ state, index }) {
  if (state === 'done') {
    return (
      <span class="repair-mark repair-mark-done" aria-hidden="true">
        <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="3" stroke-linecap="round" stroke-linejoin="round">
          <path d="m20 6-11 11-5-5" />
        </svg>
      </span>
    )
  }
  if (state === 'failed') {
    return (
      <span class="repair-mark repair-mark-failed" aria-hidden="true">
        <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="3" stroke-linecap="round">
          <path d="M18 6 6 18M6 6l12 12" />
        </svg>
      </span>
    )
  }
  if (state === 'active') {
    return <span class="repair-mark repair-mark-active" aria-hidden="true"><span class="repair-dot" /></span>
  }
  return <span class="repair-mark repair-mark-idle" aria-hidden="true">{index + 1}</span>
}

export function RepairScreen({ routerID, checkName, lineName, onClose }) {
  const [job, setJob] = useState(null)
  const [starting, setStarting] = useState(false)
  const [error, setError] = useState('')
  // Задание, запущенное отсюда: только его ход -- ход ЭТОГО туннеля.
  const [ownJobID, setOwnJobID] = useState('')
  // Сбой опроса больше не глотается (MINI-05): застывшие шаги без слова о
  // сбое читались бы как «починка стоит».
  const [pollError, setPollError] = useState('')

  // Поколение ответов: «Починить» открывает новое. Ответ на опрос, ушедший
  // раньше последнего запуска, про состояние ДО него -- его отбрасываем,
  // иначе кнопка «Починить» вернулась бы поверх идущей починки (MINI-08).
  const epoch = useRef(0)

  const aliveRef = useRef(true)

  // Последовательный цикл (await → пауза), а не setInterval: медленный ответ
  // не наслаивается на следующий запрос.
  useEffect(() => {
    aliveRef.current = true
    let alive = true
    let timer = null
    let wake = null
    const pollOnce = async () => {
      const asked = epoch.current
      try {
        const j = await fetchRepairStatus(routerID)
        if (alive && asked === epoch.current) {
          setJob(j)
          setPollError('')
        }
      } catch (e) {
        if (alive && asked === epoch.current) setPollError(errorText(e))
      }
    }
    const loop = async () => {
      while (alive) {
        if (typeof document !== 'undefined' && document.visibilityState === 'visible') await pollOnce()
        if (!alive) return
        await new Promise((resolve) => {
          wake = resolve
          timer = setTimeout(() => {
            wake = null
            resolve()
          }, POLL_MS)
        })
      }
    }
    const onVis = () => {
      if (typeof document !== 'undefined' && document.visibilityState === 'visible' && wake) {
        clearTimeout(timer)
        const fn = wake
        wake = null
        fn()
      }
    }
    if (typeof document !== 'undefined') document.addEventListener('visibilitychange', onVis)
    loop()
    return () => {
      alive = false
      aliveRef.current = false
      clearTimeout(timer)
      if (typeof document !== 'undefined') document.removeEventListener('visibilitychange', onVis)
      if (wake) {
        const fn = wake
        wake = null
        fn()
      }
    }
  }, [routerID])

  const view = repairView(job, { checkName, ownJobID, pollFailed: Boolean(pollError) })
  const running = Boolean(job?.running)

  function start() {
    setStarting(true)
    setError('')
    epoch.current++
    startRepair(routerID, checkName)
      .then((j) => {
        if (!aliveRef.current) return
        // Опрос, ушедший во время запуска, мог не увидеть новое задание.
        epoch.current++
        setJob(j)
        setOwnJobID(j?.job_id ?? '')
      })
      .catch((e) => {
        if (aliveRef.current) {
          setError(errorText(e, { already_running: 'На этом роутере уже идёт починка — дождитесь её окончания.' }) || 'Починку начать не удалось.')
        }
      })
      .finally(() => {
        if (aliveRef.current) setStarting(false)
      })
  }

  return (
    <Overlay title="Починка" onBack={onClose}>
      <div class="repair">
        <p class="repair-title">{view.title}</p>
        {running ? (
          <p class="repair-lead">Можно закрыть приложение — я допишу в чат, когда закончу.</p>
        ) : null}

        <ol class="repair-steps">
          {view.steps.map((s, i) => (
            <li key={s.key} class={`repair-step repair-step-${s.state}`}>
              <StepMark state={s.state} index={i} />
              <span class="repair-step-label">
                {s.label}
                {s.sub ? (
                  <span class="repair-step-sub">
                    <Quoted text={s.sub} />
                  </span>
                ) : null}
              </span>
            </li>
          ))}
        </ol>

        {view.note ? (
          <p class="repair-note">
            <Quoted text={view.note} />
          </p>
        ) : null}
        {view.action ? (
          <p class="repair-action">
            <Quoted text={`Что делать: ${view.action}.`} />
          </p>
        ) : null}

        {/* Текст идёт за состоянием: «пока чиню» на законченной починке --
            неправда, а экран, который врёт в мелочи, не верят и в крупном. */}
        {!view.idle && !view.loading && (
          <div class="repair-calm">
            <p class="repair-calm-title">
              {running ? 'Пока чиню, интернет работает' : 'Интернет работал всё это время'}
            </p>
            <p class="repair-calm-text">
              {running
                ? 'Банки, госуслуги и обычные сайты идут напрямую и починки не ждут.'
                : 'Банки, госуслуги и обычные сайты идут напрямую — их починка не касалась.'}
            </p>
          </div>
        )}

        {error ? <p class="repair-error">{error}</p> : null}
        {pollError ? <p class="repair-error">Не удалось узнать ход починки: {pollError}</p> : null}

        {!running && !view.loading ? (
          <button class="btn btn-primary btn-wide repair-start" onClick={start} disabled={starting}>
            <Quoted text={starting ? 'Начинаю…' : view.done && view.scope === 'this' ? 'Починить ещё раз' : `Починить «${lineName || checkName}»`} />
          </button>
        ) : null}
      </div>
    </Overlay>
  )
}
