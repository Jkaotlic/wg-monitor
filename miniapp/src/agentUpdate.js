// Обновление агента с экрана «Парк»: что сказать в строке роутера, на листе
// подтверждения и в итоге. Здесь только чистые функции -- экран собирает из
// них строки.
//
// Решение оператора: «три необновлённых роутера выключены — нужно иметь
// возможность обновлять … в пендинг». Выключенный роутер -- не ошибка, а
// очередь: намерение живёт на сервере и поставится при выходе на связь.
// Поэтому ни одна фраза здесь не говорит «не удалось» про роутер, который
// просто спит.
//
// Отстаёт ли агент и какая оговорка у его версии, решает сервер
// (agent_behind, agent_update_warning): второе сравнение версий в клиенте
// разошлось бы с первым.
import { checkLabel, pluralRu } from './labels.js'
import { isStale } from './staleness.js'

export const FLEET_UPDATE_PHRASE = 'обновить'

// Пре-флайт 15.09: статус alert перекрывает offline (dashboard_handler.go) --
// у gachimikhail «тревога» при молчании 12 суток. Не на связи = спит/офлайн,
// либо тревога, за которой на деле молчание дольше 10 минут. Для остальных
// статусов (online) возраст отчёта не проверяем: у настоящего «на связи»
// роутера он и так свежий, а проверка задним числом увела бы «онлайн» в
// «ждёт включения» на одном лишь устаревшем last_seen_age_sec.
const AWAY_STATUSES = new Set(['offline', 'sleeping'])
const AWAY_AFTER_SEC = 600

export function isAway(router) {
  // Сервер (/fleet) отдаёт away тем же правилом, по которому откладывает
  // обновление (final review M1). Порог ниже -- только для ответа без поля.
  if (typeof router?.away === 'boolean') return router.away
  if (isStale(router)) return true
  if (AWAY_STATUSES.has(router?.status)) return true
  if (router?.status !== 'alert') return false
  const age = router?.last_seen_age_sec
  return typeof age === 'number' && age > AWAY_AFTER_SEC
}

function attempts(n) {
  return `${n} ${pluralRu(n, 'попытка', 'попытки', 'попыток')}`
}

export function agentUpdateState(router) {
  const pending = router?.pending_version ?? ''
  const tries = router?.pending_attempts ?? 0
  const lastError = String(router?.pending_last_error_text ?? '').trim()
  if (pending) {
    const tail = tries > 0 ? ` · ${attempts(tries)}` : ''
    // Выключенный роутер проверяется ДО причины неудачи: отметка жива, сервер
    // повторит при выходе на связь, и красное «не ставится» было бы неправдой.
    if (isAway(router)) {
      const last = lastError ? ` · прошлая попытка: ${lastError}` : ''
      return {
        tone: 'warn',
        text: `назначено ${pending} · ждём связи с роутером${last}`,
        canUpdate: false,
        canCancel: true,
      }
    }
    if (lastError) {
      return { tone: 'warn', text: `назначено ${pending} · прошлая попытка: ${lastError}${tail}`, canUpdate: false, canCancel: true }
    }
    return { tone: 'muted', text: `назначено обновление до ${pending}${tail}`, canUpdate: false, canCancel: true }
  }
  if (router?.agent_behind) {
    // Отметку сервер снимает после исчерпанных попыток, а причина остаётся:
    // строка обязана её помнить, иначе роутер молча выглядит «просто
    // отстающим» и его обновляют в четвёртый раз тем же путём.
    return {
      tone: 'warn',
      text: lastError ? `не поставилось: ${lastError}` : 'агент отстаёт от бэкенда',
      canUpdate: true,
      canCancel: false,
    }
  }
  // Слишком старый агент (B6) никогда не «отстаёт» -- agent_behind у него
  // всегда false, self_update ему недоступен вовсе (см. row.warning с
  // «нужна переустановка», fleetAdmin.js). Ветку выше это обходит стороной,
  // и без этой строки прошлая (уже неактивная) попытка молча терялась бы,
  // хотя сервер её отдаёт (miniapp_fleet.go verdict.TooOld).
  if (lastError) {
    return { tone: 'warn', text: `прошлая попытка: ${lastError}`, canUpdate: false, canCancel: false }
  }
  return { tone: 'ok', text: '', canUpdate: false, canCancel: false }
}

// Коды отказа -- из ядра деплоя бэкенда. Своя фраза -- только там, где код
// однозначен. not_configured прикрывает три разные причины на сервере
// (miniapp_agent_update.go: не настроена БД, не настроена очередь, не задан
// публичный адрес) -- одна фраза здесь стёрла бы это различие, поэтому для
// него (как для bad_request и internal) используется message сервера: он
// уже по-русски и уже различает причины.
const ERROR_TEXT = {
  confirm_mismatch: 'Имя роутера набрано неверно — обновление не поставлено.',
  agent_too_old: 'Агент слишком старый, чтобы обновиться из приложения, — его нужно переустановить на роутере.',
  deploy_pending: 'Обновление этого роутера уже ждёт своей очереди — сначала отмените его.',
  // Своя версия, в том числе откат, -- отдельной кнопкой «Другая версия…».
  downgrade_rejected: 'На роутере агент новее — поставьте версию через «Другая версия…».',
  no_release: 'Не нашлось выпуска агента этой версии — обновлять не на что.',
  not_found: 'Роутер не найден — закройте экран и откройте заново.',
}

// serverMessage доверяем как есть -- только для кодов, которые пишут
// хендлеры обновления агента (miniapp_agent_update.go:63-93): их message
// всегда по-русски. Отказ может прийти и раньше, из общей middleware --
// например 401 "sign in required" на истёкшей сессии (miniapp_auth.go:198,
// review-minors-miniapp.md Important #2) -- её message английский, и без
// allowlist он утекал бы на лист как есть.
const SERVER_MESSAGE_CODES = new Set(['not_configured', 'bad_request', 'internal'])

function errorText(err) {
  const known = ERROR_TEXT[err?.code]
  if (known) return known
  if (err?.status === 401) return 'Сессия истекла — откройте приложение заново.'
  if (SERVER_MESSAGE_CODES.has(err?.code)) return String(err?.serverMessage ?? '').trim()
  return ''
}

export function agentUpdateErrorText(err) {
  return errorText(err)
}

export function agentUpdateDoneText(resp, nickname) {
  const to = resp?.target_version ?? ''
  if (resp?.deferred) return `Обновление «${nickname}» до ${to} назначено. Ждём связи с роутером.`
  return `Обновление «${nickname}» до ${to} поставлено в очередь. Установку подтвердит отчёт роутера.`
}

export function agentCancelDoneText(resp, nickname) {
  if (resp?.cleared) return `Обновление «${nickname}» отменено.`
  return `Отменять было нечего: обновление «${nickname}» уже поставилось или снято.`
}

export function agentUpdateSheetText(router, backendVersion) {
  const name = router?.nickname ?? ''
  const from = router?.agent_version ?? ''
  const parts = [
    from
      ? `Агент на «${name}» обновится с ${from} до ${backendVersion}.`
      : `Агент на «${name}» обновится до ${backendVersion}.`,
  ]
  if (isAway(router)) {
    parts.push('Роутер сейчас не на связи — сервер сохранит назначение до следующего контакта.')
  }
  // Точку в конце фразы сервера срезаем: иначе вышло бы «…бэкенда..».
  const warning = String(router?.agent_update_warning ?? '').trim().replace(/[.\s]+$/, '')
  if (warning) parts.push(`Что может помешать: ${warning}.`)
  parts.push('Агент перезапустится, проверки на минуту замолчат.')
  return { title: `Обновить агент на «${name}»?`, body: parts.join(' ') }
}

export function fleetUpdateTargets(fleet) {
  return (fleet?.routers ?? []).filter((r) => r?.agent_behind && !r?.pending_version)
}

export function fleetUpdateSheetText(fleet) {
  const targets = fleetUpdateTargets(fleet)
  const n = targets.length
  const names = targets.map((r) => `«${r.nickname}»`).join(', ')
  const verb = pluralRu(n, 'Отстаёт', 'Отстают', 'Отстают')
  const word = pluralRu(n, 'роутер', 'роутера', 'роутеров')
  return {
    title: 'Обновить агент на всех отставших?',
    body: `${verb} ${n} ${word}: ${names}. Сначала сервер обновит тестовые роутеры, затем продолжит небольшими группами по подтверждённым отчётам. Выключенные и спящие получат назначение после проверки устройств на связи.`,
  }
}

export function fleetUpdateErrorText(err) {
  if (err?.code === 'confirm_mismatch') return `Слово «${FLEET_UPDATE_PHRASE}» набрано неверно — ничего не поставлено.`
  if (['no_online_canary', 'release_channel_mismatch', 'no_targets', 'rollout_exists'].includes(err?.code)) return String(err.serverMessage ?? '').trim()
  return errorText(err)
}

export function fleetUpdateSummary(results) {
  const list = results ?? []
  if (list.length === 0) return { headline: 'Отставших нет — обновлять некого.', lines: [] }
  const count = { queued: 0, deferred: 0, skipped: 0, error: 0 }
  // id -- router_id, не текст: у двух роутеров бывает одинаковый исход,
  // и ключ строки в JSX не должен от этого схлопнуться.
  const lines = []
  for (const r of list) {
    if (count[r?.outcome] != null) count[r.outcome]++
    const name = `«${r?.nickname ?? ''}»`
    const id = r?.router_id
    if (r?.outcome === 'deferred') lines.push({ id, text: `${name}: обновление назначено, ждём связи с роутером` })
    if (r?.outcome === 'skipped') lines.push({ id, text: `${name}: пропущен — ${r.reason_text || 'причина не названа'}` })
    if (r?.outcome === 'error') lines.push({ id, text: `${name}: не получилось — ${r.reason_text || 'ошибка на сервере'}` })
  }
  const parts = []
  if (count.queued) parts.push(`поставлено ${count.queued}`)
  if (count.deferred) parts.push(`${pluralRu(count.deferred, 'ждёт', 'ждут', 'ждут')} включения ${count.deferred}`)
  if (count.skipped) parts.push(`${pluralRu(count.skipped, 'пропущен', 'пропущено', 'пропущено')} ${count.skipped}`)
  if (count.error) parts.push(`не получилось ${count.error}`)
  return { headline: `Обновление: ${parts.join(', ')}.`, lines }
}

const ROLLOUT_PAUSE = {
  new_hard_incident: 'после обновления появилась новая тревога',
  failed_post_update_check: 'после назначения провалилась проверка DNS, связи или VPN',
  report_gap: 'от роутера перестали приходить свежие отчёты',
  deploy_failed: 'не удалось поставить обновление на следующий роутер',
  canary_version_changed: 'тестовый роутер перестал сообщать целевую версию',
  probe_unavailable: 'сервер не смог проверить состояние роутера',
  dispatch_uncertain: 'результат назначения после перезапуска неизвестен',
  maintenance_active: 'роутер занят обслуживанием',
  install_failed: 'целевую версию не подтвердил роутер на связи, назначение снято',
  timed_out: 'истекло время ожидания подтверждения',
  insufficient_reports: 'слишком мало свежих отчётов с целевой версией',
  backend_changed: 'версия сервера сменилась, выберите выпуск для новой кампании',
}

export function rolloutSummary(resp) {
  // Compatibility with an older backend during a rolling backend/frontend
  // deploy: it returned the all-at-once result array.
  if (!resp?.job?.id) return Array.isArray(resp?.results) ? fleetUpdateSummary(resp.results) : null
  const state = resp.job.state
  const targets = resp.targets ?? []
  const observed = targets.filter((t) => t.status === 'observed').length
  const deferred = targets.filter((t) => t.deferred && t.pending && !t.revoked_at).length
  const issued = targets.filter((t) => t.dispatched_at && t.status !== 'observed').length
  const installing = targets.filter((t) => t.install_reported_at && t.status !== 'observed').length
  const revoked = targets.filter((t) => t.revoked_at).length
  const skipped = targets.filter((t) => t.status === 'skipped').length
  const total = targets.length
  const completeText = deferred
    ? observed + deferred === total
      ? `Раскатка завершена: все роутеры на связи обновились (${observed} из ${total}). Не на связи: ${deferred} — обновятся при выходе в сеть.`
      : `Раскатка завершена. Обновились ${observed} из ${total}, не на связи: ${deferred} (обновятся при выходе в сеть).`
    : `Раскатка завершена. Новую версию подтвердили ${observed} из ${total}.`
  const byState = {
    planned: 'Готовим безопасную раскатку.',
    canary_pending: 'Обновляются тестовые роутеры.',
    observing: 'Тестовые роутеры прислали новую версию. Ждём свежих отчётов за 10 минут наблюдения.',
    rolling: `Тестовые роутеры прошли проверку · обновляем группами (${observed} из ${total} подтвердили версию).`,
    complete: completeText,
    failed: `Раскатка остановлена: ${ROLLOUT_PAUSE[resp.job.pause_reason] ?? 'обновление завершилось с ошибкой'}.`,
    cancelled: 'Раскатка отменена.',
  }
  const headline = state === 'paused'
    ? `Раскатка на паузе: ${ROLLOUT_PAUSE[resp.job.pause_reason] ?? 'защитная проверка не пройдена'}.`
    : (byState[state] ?? 'Состояние раскатки уточняется.')
  const active = !['complete', 'failed', 'cancelled'].includes(state)
  const lines = []
  if (state === 'paused' || state === 'failed') {
    const pauseRouter = String(resp.job.pause_router ?? '').trim()
    const pauseCheck = String(resp.job.pause_check ?? '').trim()
    if (pauseRouter && pauseCheck) {
      lines.push({ id: 'pause-detail', text: `Роутер «${pauseRouter}» · проверка «${checkLabel(pauseCheck)}».` })
    } else if (pauseRouter) {
      lines.push({ id: 'pause-detail', text: `Роутер «${pauseRouter}».` })
    } else if (pauseCheck) {
      lines.push({ id: 'pause-detail', text: `Проверка «${checkLabel(pauseCheck)}».` })
    }
  }
  if (issued) lines.push({ id: 'issued', text: `Выдача начата, версия ещё не подтверждена: ${issued}.` })
  if (installing) lines.push({ id: 'installing', text: `Агент сообщил о начале установки: ${installing}.` })
  if (revoked) lines.push({ id: 'revoked', text: `Отозвано до выдачи: ${revoked}.` })
  if (skipped) lines.push({ id: 'skipped', text: `Пропущены с ручным откатом или более новой версией: ${skipped}.` })
  return { headline, lines, active, canStop: active || state === 'complete' && targets.some((t) => t.pending) }
}
