import { useEffect, useState } from 'preact/hooks'
import { fetchTimeline, fetchRouterOperations, fetchRouterUnstick } from '../api.js'
import { groupByDay } from '../events.js'
import { incidentLine, groupIncidentsByDay, feedRows, dayTitle } from '../incidents.js'
import { OperationsSection } from '../components/OperationsSection.jsx'
import { ErrorLine } from '../ui/ErrorLine.jsx'
import { Quoted } from '../ui/Q.jsx'

const DAYS = 7

function time(ts) {
  return new Date(ts).toLocaleTimeString('ru-RU', { hour: '2-digit', minute: '2-digit' })
}

// Что было за неделю: происшествия, а не события.
//
// Событие -- это «проверка hydraroute вернула fail в 09:05:00»; таких строк за
// неделю десятки тысяч, и человеку они не говорят ничего. Происшествие --
// «обход блокировок не работал с 09:05 до 09:09» -- отвечает на вопрос, с
// которым сюда приходят: что я почувствовал и как долго это длилось.
//
// Свернул их бэкенд: он один видит всю неделю. Клиенту приезжают только
// пятьсот новейших строк -- полтора часа, -- и раньше экран показывал этот
// час под заголовком «7 дней».
export function EventsTab({ routerID, routerName }) {
  const [data, setData] = useState(null)
  const [operations, setOperations] = useState([])
  const [unstick, setUnstick] = useState(null)
  const [error, setError] = useState(null)
  const [raw, setRaw] = useState(false)
  const [retrySeq, setRetrySeq] = useState(0)

  useEffect(() => {
    let current = true
    setData(null)
    setError(null)
    fetchTimeline(routerID, DAYS, { raw })
      .then((next) => {
        if (current) setData(next)
      })
      // Человеку нужен ответ, а не путь и код: техническая строка вида
      // "/routers/1/timeline failed: 404" ничего ему не говорит.
      .catch(() => {
        if (current) setError('Не удалось загрузить события. Попробуйте ещё раз.')
      })
    return () => {
      current = false
    }
  }, [routerID, raw, retrySeq])

  useEffect(() => {
    if (raw) {
      setOperations([])
      setUnstick(null)
      return undefined
    }
    let current = true
    setOperations([])
    setUnstick(null)
    fetchRouterOperations(routerID)
      .then((ops) => {
        if (current) setOperations(ops?.operations ?? [])
      })
      .catch(() => {})
    fetchRouterUnstick(routerID, DAYS)
      .then((u) => {
        if (current) setUnstick(u ?? null)
      })
      .catch(() => {})
    return () => {
      current = false
    }
  }, [routerID, raw, retrySeq])

  if (error) {
    return (
      <div class="screen">
        <ErrorLine text={error} onRetry={() => setRetrySeq((n) => n + 1)} />
      </div>
    )
  }
  if (data == null) return <p class="state">Загрузка…</p>

  return (
    <div class="screen">
      <h1 class="screen-title">История</h1>
      <p class="router-lastseen">
        <Quoted text={routerName ? `Роутер «${routerName}» · ${DAYS} дней` : `За ${DAYS} дней`} />
      </p>

      <div class="filter-row">
        <button
          type="button"
          class={`filter-chip${raw ? '' : ' filter-chip-active'}`}
          aria-pressed={!raw}
          onClick={() => setRaw(false)}
        >
          Как было
        </button>
        <button
          type="button"
          class={`filter-chip${raw ? ' filter-chip-active' : ''}`}
          aria-pressed={raw}
          onClick={() => setRaw(true)}
        >
          Как есть
        </button>
      </div>

      {raw ? <RawFeed data={data} /> : <IncidentFeed data={data} operations={operations} unstick={unstick} />}
    </div>
  )
}

function IncidentFeed({ data, operations = [], unstick = null }) {
  const incidents = data.incidents ?? []
  const groups = groupIncidentsByDay(incidents, DAYS)

  return (
    <>
      {unstick?.total > 0 && (
        <section class="section">
          <h2 class="section-title">Сторож зависаний · {DAYS} дней</h2>
          <div class="card card-rows">
            <p class="card-foot">
              Срабатываний: {unstick.total} · перезапусков: {unstick.restarted} · не помогло: {unstick.gave_up}
            </p>
            {(unstick.top_tunnels ?? []).slice(0, 5).map((t) => (
              <p key={t.tunnel_id} class="card-foot">
                «{t.tunnel_name || t.tunnel_id}»: {t.total}
                {t.gave_up > 0 ? ` (не помогло: ${t.gave_up})` : ''}
                {t.last_error ? ` — ${t.last_error}` : ''}
              </p>
            ))}
          </div>
        </section>
      )}
      <OperationsSection operations={operations} />

      {data.truncated && (
        <p class="state">
          Событий за неделю оказалось больше, чем мы читаем за раз, — часть самого старого
          в этот список не попала.
        </p>
      )}

      {incidents.length === 0 && (
        <p class="hint">За неделю ничего не ломалось — это хорошая новость.</p>
      )}

      {feedRows(groups).map((row) =>
        row.kind === 'quiet' ? (
          <p key={row.days[0]} class="day-quiet">
            {row.text}
          </p>
        ) : (
          <section key={row.group.day} class="section">
            <h2 class="section-title">{dayTitle(row.group.day)}</h2>
            <ul class="card list-reset">
              {row.group.incidents.map((incident, i) => {
                const line = incidentLine(incident)
                return (
                  <li key={`${incident.check_name}-${incident.from}-${i}`} class="inc">
                    <span class={`inc-dot inc-dot-${line.tone}`} />
                    <span class="inc-main">
                      <b class="inc-title">{line.title}</b>
                      <span class="inc-detail">
                        <Quoted text={line.detail} />
                      </span>
                    </span>
                  </li>
                )
              })}
            </ul>
          </section>
        ),
      )}
    </>
  )
}

// «Как есть» -- сырая лента для того, кто полез разбираться: машинные имена
// проверок и их состояния. Окно она обязана называть словами: пятьсот строк
// это примерно час, а не неделя, и молчать об этом под заголовком «7 дней»
// значило бы врать ровно так, как врал прежний экран.
function RawFeed({ data }) {
  const events = data.events ?? []
  const groups = groupByDay(events)

  if (events.length === 0) {
    return (
      <>
        {data.truncated && (
          <p class="hint">
            Запрошенное окно оказалось слишком большим — часть самых старых записей сюда не попала.
          </p>
        )}
        <p class="state">За неделю событий не записано.</p>
      </>
    )
  }

  return (
    <>
      <p class="hint">
        Последние {events.length} записей — это примерно час, а не неделя.
        {data.truncated ? ' Более старые сюда не поместились.' : ''}
      </p>
      {groups.map((g) => (
        <section key={g.day} class="section">
          <h2 class="section-title">{dayTitle(g.day)}</h2>
          <ul class="card list-reset">
            {g.events.map((e, i) => (
              <li key={`${e.check_name}-${e.ts}-${i}`} class="ev">
                <time class="ev-time">{time(e.ts)}</time>
                <span class="ev-main">
                  {e.check_name}
                  <u class="ev-code">{e.status}</u>
                </span>
                <span class={`ev-dot ev-dot-${e.status === 'ok' ? 'sig' : e.status === 'unknown' ? 'muted' : 'bad'}`} />
              </li>
            ))}
          </ul>
        </section>
      ))}
    </>
  )
}
