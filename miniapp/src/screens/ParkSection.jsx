import { useContext, useEffect, useLayoutEffect, useRef, useState } from 'preact/hooks'
import { Section } from '../ui/Section.jsx'
import { DataRow } from '../ui/DataRow.jsx'
import { Quoted } from '../ui/Q.jsx'
import { Fold } from '../ui/Fold.jsx'
import { NavCard } from '../ui/NavCard.jsx'
import { ListRow } from '../ui/ListRow.jsx'
import { Chip } from '../ui/Chip.jsx'
import {
  fetchFleet,
  createWebLink,
  updateRouterAgent,
  cancelRouterAgentUpdate,
  reviveRouterAgent,
  cancelRouterAgentRevive,
  forgetRouterCredentials,
  reinstallRouterAgent,
  updateFleetAgents,
  fetchFleetAgentRollout,
  cancelFleetAgentRollout,
  sendCommand,
  fetchCommandResult,
  setRouterNotify,
  deployBackend,
} from '../api.js'
import { openExternal } from '../telegram.js'
import { localSheet } from '../sheet.js'
import { AppContext } from '../appContext.js'
import { batchProgress } from '../fleet.js'
import { useFleetRecheck } from '../useFleetRecheck.js'
import {
  backendRow,
  cardWarning,
  EMPTY_PARK,
  parkCardLine,
  parkCardTone,
  warningFoldTitle,
  fleetWarningNotes,
  fleetRouterRows,
  notifyGapLines,
  notifyMuteSheetText,
  webLinkLines,
  withNotifyMuted,
} from '../fleetAdmin.js'
import {
  FLEET_UPDATE_PHRASE,
  isAway,
  agentUpdateSheetText,
  agentUpdateErrorText,
  agentUpdateDoneText,
  agentCancelDoneText,
  fleetUpdateTargets,
  fleetUpdateSheetText,
  rolloutSummary,
  fleetUpdateErrorText,
} from '../agentUpdate.js'
import {
  REVIVE_SECRET_NOTE,
  panelAddressUnsafeForRevive,
  reviveState,
  reviveNotConfiguredLine,
  reviveSheetText,
  reviveFields,
  reviveReady,
  reviveRequestBody,
  reviveErrorText,
  reviveDoneText,
  reviveCancelSheetText,
  reviveCancelDoneText,
  savedPasswordLine,
  autoReviveBlockedLine,
  forgetPasswordSheetText,
  forgetPasswordDoneText,
} from '../revive.js'
import { BATCH, runFleetBatch, batchProgressLine, batchSummary } from '../fleetBatch.js'
import { backendDeployOffer, backendDeploySheetText, backendDeployErrorText } from '../backendDeploy.js'
import { watchdogLine, routerDelayLines } from '../watchdogLine.js'
import { backupLine, backupKeyLines } from '../backupLine.js'
import { placeText } from '../places.js'
import {
  canPickVersion,
  otherVersionSheetText,
  otherVersionFields,
  otherVersionReady,
  otherVersionRequest,
  otherVersionErrorText,
} from '../agentVersionPick.js'
import {
  REINSTALL_SECRET_NOTE,
  reinstallAllowed,
  reinstallNeedsPanel,
  PANEL_ADDRESS_MISSING,
  reinstallSheetText,
  reinstallFields,
  reinstallReady,
  reinstallRequestBody,
  reinstallJobTitle,
  jobStartErrorText,
} from '../agentJobs.js'

// «Парк» -- админский экран всего парка: состояние, версии и обслуживание
// агентов. Раньше экран был читающим, а обновление агента жило в боте и
// дашборде; теперь кнопки здесь, и каждая либо делает дело, либо её нет.
//
// Решение оператора: «три необновлённых роутера выключены — нужно иметь
// возможность обновлять … в пендинг». Поэтому «Обновить агент» у выключенного
// роутера не гаснет: намерение ставится на сервере и доживает до включения.
//
// Оживление агента (цикл 2б) -- тот же случай, шаг дальше: агент на
// выключенном роутере мёртв, и сервер переустановит его сам, когда роутер
// появится. Решение оператора: «Полный автомат: пароль root или вход в
// панель awg-manager вводится один раз при постановке, хранится на Pi
// зашифрованным до успеха, отмены или срока, затем стирается.» Пароль
// вводится на листе и в состояние экрана не попадает (Sheet.jsx).
//
// v0.45 (решение оператора 18.09): пароль root ещё и сохраняется на сервере
// зашифрованным -- давно не обновлявшиеся роутеры сервер оживляет сам. В
// строке -- только признак «сохранён», «Забыть пароль» и пометка
// «поставлено автоматически»; самого пароля экран не получает никогда.
//
// Парк видит только админ: сервер отвечает 404 всем остальным, и этот признак
// в клиенте -- подсказка интерфейсу, а не граница доступа.
// Карточки Парка -- парами: на широком экране пара -- один ряд сетки, и
// раскрытое «Ещё» одной карточки не тянет соседа (style.css, .park-pair).
function cardPairs(rows) {
  const out = []
  for (let i = 0; i < rows.length; i += 2) out.push(rows.slice(i, i + 2))
  return out
}

export function ParkSection({ routers = [], openSheet, onOpenRouter, currentID, openLayer, onOpenConnection }) {
  const { mode } = useContext(AppContext)
  const recheck = useFleetRecheck(routers)
  const [fleet, setFleet] = useState(null)
  const [fleetError, setFleetError] = useState(null)
  // Итог последнего действия с одним роутером -- одна строка над списком:
  // лист к этому моменту уже закрыт, а человек должен увидеть, чем кончилось.
  const [notice, setNotice] = useState('')
  const [fleetResult, setFleetResult] = useState(null)
  const [rolloutResp, setRolloutResp] = useState(null)
  const [rolloutError, setRolloutError] = useState('')
  const rolloutID = useRef(null)
  // «Ещё ▸» на карточке -- по роутеру: раскрытие одной не трогает другие.
  const [moreOpen, setMoreOpen] = useState(() => new Set())
  const toggleMore = (id) =>
    setMoreOpen((prev) => {
      const next = new Set(prev)
      if (next.has(id)) next.delete(id)
      else next.add(id)
      return next
    })

  // Массовая проверка -- одна на экран: две одновременно смешали бы счёт
  // ответивших, а роутеру пришли бы две команды подряд.
  const [batch, setBatch] = useState(null)

  // По роутеру (Map), не одним значением на экран: переключение одной строки
  // не должно гасить занятость или ошибку другой, чей запрос к серверу ещё
  // не вернулся.
  const [notifyBusy, setNotifyBusy] = useState(() => new Set())
  const [notifyError, setNotifyError] = useState(() => new Map())

  const [linkBusy, setLinkBusy] = useState(false)
  const [linkLines, setLinkLines] = useState([])
  const [linkError, setLinkError] = useState(null)

  // aliveRef -- экран мог уйти, пока fetchFleet ещё в пути: setState на
  // размонтированном экране здесь не ошибка (Preact не ругается, в отличие
  // от React), но и обещать честной не становится -- проверяем перед каждым
  // применением ответа.
  const aliveRef = useRef(true)
  // Синхронный флаг занятости пачки: batch?.running -- state, он меняется
  // только на следующем кадре, и второй тап до перерисовки прошёл бы мимо
  // проверки. batchCancelRef.current.cancelled рвёт цикл при уходе с экрана
  // -- runFleetBatch видит его в while-опросе и в очереди пула.
  const batchRunningRef = useRef(false)
  const batchCancelRef = useRef({ cancelled: false })

  useLayoutEffect(() => {
    aliveRef.current = true
    return () => {
      aliveRef.current = false
      batchCancelRef.current.cancelled = true
    }
  }, [])

  function load() {
    return fetchFleet()
      .then((data) => {
        if (!aliveRef.current) return
        setFleet(data)
        setFleetError(null)
      })
      .catch(() => {
        if (aliveRef.current) setFleetError('Не удалось прочитать сводку парка.')
      })
  }

  const rolloutSeq = useRef(0)

  useEffect(() => {
    load()
    const refreshRollout = () => {
      const seq = ++rolloutSeq.current
      return fetchFleetAgentRollout(rolloutID.current)
        .then((resp) => {
          if (!aliveRef.current || seq !== rolloutSeq.current) return
          setRolloutError('')
          const result = rolloutSummary(resp)
          if (!result) {
            rolloutID.current = null
            setRolloutResp(null)
            setFleetResult((previous) => previous?.canStop ? null : previous)
            return
          }
          const wasTracking = Boolean(rolloutID.current)
          rolloutID.current = result.canStop ? resp.job?.id ?? null : null
          setRolloutResp(resp)
          setFleetResult(result)
          if (wasTracking && !result.canStop) load()
        })
        .catch(() => {
          if (aliveRef.current && seq === rolloutSeq.current) setRolloutError('Не удалось прочитать состояние раскатки.')
        })
    }
    refreshRollout()
    const timer = setInterval(() => {
      if (typeof document !== 'undefined' && document.visibilityState === 'visible') refreshRollout()
    }, 10_000)
    const onVis = () => {
      if (typeof document !== 'undefined' && document.visibilityState === 'visible') refreshRollout()
    }
    if (typeof document !== 'undefined') document.addEventListener('visibilitychange', onVis)
    return () => {
      clearInterval(timer)
      if (typeof document !== 'undefined') document.removeEventListener('visibilitychange', onVis)
    }
  }, [])

  // Ссылку выдаёт сервер, он же говорит словами про срок и лимит: своих
  // текстов про «12 часов» приложение не сочиняет.
  function openInBrowser() {
    setLinkBusy(true)
    setLinkError(null)
    createWebLink()
      .then((grant) => {
        // Не только setState: открывать ссылку в браузере на экране, который
        // уже покинули, тоже не дело -- побочный эффект, не только строка.
        if (!aliveRef.current) return
        setLinkLines(webLinkLines(grant))
        openExternal(grant.url)
      })
      .catch((err) => {
        if (aliveRef.current) setLinkError(err?.serverMessage || 'Не удалось выдать ссылку.')
      })
      .finally(() => {
        if (aliveRef.current) setLinkBusy(false)
      })
  }

  function acceptRollout(resp) {
    rolloutSeq.current++
    setRolloutError('')
    rolloutID.current = resp?.job?.id ?? null
    setRolloutResp(resp)
    setFleetResult(rolloutSummary(resp))
    load()
  }

  function askUpdate(router) {
    const text = agentUpdateSheetText(router, fleet?.backend?.version ?? '')
    openSheet(
      localSheet({
        title: text.title,
        body: text.body,
        buttonLabel: 'Обновить',
        busyLabel: 'Ставим…',
        confirmPhrase: router.nickname,
        errorText: agentUpdateErrorText,
        // Набранное имя уходит серверу: он сверяет его сам, проверка на листе --
        // только пауза для человека. Цель версии не отправляем: по умолчанию
        // сервер ставит свою собственную.
        perform: (typed) => updateRouterAgent(router.id, typed),
        onDone: (resp) => {
          setFleetResult(null)
          setNotice(agentUpdateDoneText(resp, router.nickname))
          load()
        },
      }),
    )
  }

  function askCancel(router) {
    openSheet(
      localSheet({
        title: `Отменить обновление агента на «${router.nickname}»?`,
        body: `Роутер не получит ${router.pending_version}, даже когда выйдет на связь. Поставить обновление можно будет заново.`,
        buttonLabel: 'Отменить обновление',
        perform: () => cancelRouterAgentUpdate(router.id),
        onDone: (resp) => {
          setFleetResult(null)
          setNotice(agentCancelDoneText(resp, router.nickname))
          load()
        },
      }),
    )
  }

  // «Другая версия…» -- своя цель, в том числе откат (спека, п. 6). Откат
  // разрешается переключателем на листе; решает всё равно сервер.
  function askOtherVersion(router) {
    const backendVersion = fleet?.backend?.version ?? ''
    const text = otherVersionSheetText(router, backendVersion)
    // Общее состояние листа: отказ downgrade_rejected открывает переключатель.
    const memo = {}
    openSheet(
      localSheet({
        title: text.title,
        body: text.body,
        buttonLabel: 'Поставить',
        busyLabel: 'Ставим…',
        danger: true,
        confirmPhrase: router.nickname,
        fields: otherVersionFields(router, backendVersion, memo),
        fieldsReady: otherVersionReady(router, backendVersion, memo),
        errorText: otherVersionErrorText(memo),
        perform: (typed, values) => {
          const req = otherVersionRequest(values, router, backendVersion, memo)
          return updateRouterAgent(router.id, typed, req.targetVersion, req.allowDowngrade)
        },
        onDone: (resp) => {
          setFleetResult(null)
          setNotice(agentUpdateDoneText(resp, router.nickname))
          load()
        },
      }),
    )
  }

  function askRevive(router) {
    const text = reviveSheetText(router)
    openSheet(
      localSheet({
        title: text.title,
        body: text.body,
        buttonLabel: 'Оживить',
        busyLabel: 'Ставим…',
        confirmPhrase: router.nickname,
        fields: reviveFields(router),
        fieldsReady: reviveReady(router),
        note: REVIVE_SECRET_NOTE,
        errorText: reviveErrorText,
        // values -- снимок полей листа; тело собирает revive.js, и дальше
        // этого вызова пароль в экране не живёт.
        perform: (typed, values) => reviveRouterAgent(router.id, reviveRequestBody(values, typed, router)),
        onDone: (resp) => {
          setFleetResult(null)
          setNotice(reviveDoneText(resp, router.nickname))
          load()
        },
      }),
    )
  }

  function askReviveCancel(router) {
    const text = reviveCancelSheetText(router)
    openSheet(
      localSheet({
        title: text.title,
        body: text.body,
        buttonLabel: 'Отменить оживление',
        errorText: reviveErrorText,
        perform: () => cancelRouterAgentRevive(router.id),
        onDone: (resp) => {
          setFleetResult(null)
          setNotice(reviveCancelDoneText(resp, router.nickname))
          load()
        },
      }),
    )
  }

  // «Забыть пароль» (v0.45): сохранённый пароль root стирается, ждущее
  // авто-оживление снимается вместе с ним. Набора имени нет: действие только
  // убирает возможность, вернуть её -- ввести пароль снова.
  function askForgetPassword(router) {
    const text = forgetPasswordSheetText(router)
    openSheet(
      localSheet({
        title: text.title,
        body: text.body,
        buttonLabel: 'Забыть пароль',
        errorText: reviveErrorText,
        perform: () => forgetRouterCredentials(router.id),
        onDone: (resp) => {
          setFleetResult(null)
          setNotice(forgetPasswordDoneText(resp, router.nickname))
          load()
        },
      }),
    )
  }

  // Переустановка сейчас (спека, п. 7) -- только роутеру на связи; спящему
  // есть «Оживить агент». Сервер отвечает {job_id}, и человек сразу
  // переходит на «Ход работы»: итог установки живёт там, а не в строке.
  function askReinstall(router) {
    const text = reinstallSheetText(router)
    openSheet(
      localSheet({
        title: text.title,
        body: text.body,
        buttonLabel: 'Переустановить',
        busyLabel: 'Запускаем…',
        danger: true,
        confirmPhrase: router.nickname,
        fields: reinstallFields(),
        fieldsReady: reinstallReady,
        note: REINSTALL_SECRET_NOTE,
        errorText: jobStartErrorText,
        perform: (typed, values) => reinstallRouterAgent(router.id, reinstallRequestBody(values, typed)),
        onDone: (resp) => {
          // «Ход работы» части 2: openLayer сам знает, куда вернуть «назад».
          if (resp?.job_id && openLayer) {
            openLayer('job', { jobId: resp.job_id, title: reinstallJobTitle(router) })
            return
          }
          setFleetResult(null)
          setNotice(`Переустановка агента на «${router.nickname}» запущена.`)
        },
      }),
    )
  }

  function askUpdateAll(retry) {
    const text = fleetUpdateSheetText(fleet)
    const targetVersion = retry?.target_version ?? fleet?.backend?.version ?? ''
    const releaseChannel = targetVersion.includes('-rc') ? 'rc' : 'stable'
    const channelText = releaseChannel === 'rc' ? 'пробный выпуск' : 'стабильный выпуск'
    const versionText = targetVersion ? `Целевая версия ${targetVersion} (${channelText}).` : ''
    const body = retry ? 'Предыдущая кампания будет закрыта, выдача снова начнётся с тестовых роутеров.' : text.body
    const needsChannel = !retry && releaseChannel === 'rc'
    const fields = needsChannel ? [
      {
        name: 'channel', label: 'Канал выпуска', type: 'select', keep: true,
        options: [
          { value: '', label: 'Выберите канал' },
          { value: 'stable', label: 'Стабильный' },
          { value: 'rc', label: `Пробный (${targetVersion})` },
        ],
      },
      {
        name: 'stableTarget', label: 'Тег стабильного выпуска', placeholder: 'vX.Y.Z', keep: true,
        showIf: (values) => values.channel === 'stable',
      },
    ] : []
    openSheet(
      localSheet({
        title: retry ? 'Повторить раскатку?' : text.title,
        body: needsChannel ? body : `${versionText} ${body}`.trim(),
        buttonLabel: 'Начать с тестовых роутеров',
        busyLabel: 'Запускаем…',
        confirmPhrase: FLEET_UPDATE_PHRASE,
        errorText: fleetUpdateErrorText,
        fields,
        fieldsReady: (values) => !needsChannel || values.channel === 'rc' ||
          values.channel === 'stable' && /^v\d+\.\d+\.\d+$/.test(values.stableTarget.trim()),
        perform: (typed, values) => {
          const channel = needsChannel ? values.channel : releaseChannel
          const version = needsChannel && channel === 'stable' ? values.stableTarget.trim() : targetVersion
          return updateFleetAgents(typed, { targetVersion: version, releaseChannel: channel, retryJobID: retry?.id })
        },
        onDone: (resp) => {
          setNotice('')
          acceptRollout(resp)
        },
      }),
    )
  }

  function askStopRollout(job) {
    openSheet(localSheet({
      title: 'Остановить раскатку?',
      body: 'Сервер снимет назначения этой кампании. Роутеры, которым уже начали передавать команду, могут завершить обновление.',
      buttonLabel: 'Остановить раскатку',
      danger: true,
      perform: () => cancelFleetAgentRollout(job.id),
      onDone: acceptRollout,
    }))
  }

  // Раскатка бэкенда: подтверждение набором версии, дальше -- полноэкранное
  // ожидание (слой backenddeploy). Сервер перезапустится, и приложению на это
  // время некуда вернуться; отката отсюда нет.
  function askBackendDeploy() {
    const offer = backendDeployOffer(fleet)
    if (!offer || !openLayer) return
    const text = backendDeploySheetText(offer.target)
    openSheet(
      localSheet({
        title: text.title,
        body: text.body,
        buttonLabel: 'Обновить бэкенд',
        busyLabel: 'Отправляем…',
        confirmPhrase: offer.target,
        confirmStrict: true,
        errorText: backendDeployErrorText,
        perform: (typed) => deployBackend(offer.target, typed),
        onDone: (resp) => openLayer('backenddeploy', { targetVersion: resp?.target_version || offer.target }),
      }),
    )
  }

  async function runBatch(kind) {
    if (!fleet || batchRunningRef.current) return
    batchRunningRef.current = true
    const signal = { cancelled: false }
    batchCancelRef.current = signal
    try {
      await runFleetBatch({
        kind,
        routers: fleet.routers ?? [],
        send: sendCommand,
        poll: fetchCommandResult,
        onProgress: (s) => { if (aliveRef.current) setBatch(s) },
        signal,
      })
      // Аудит обновляет снимок версий на сервере -- строки парка читают его
      // же, но только если экран ещё здесь: на размонтированном перечитывать нечего.
      if (aliveRef.current && kind === 'audit') load()
    } finally {
      batchRunningRef.current = false
    }
  }

  // Решение оператора: «отключить уведомления в личку от определённого
  // роутера, но и одновременно при желании зайти глянуть, что не так».
  // Выключение спрашивает «точно?» (как на экране настроек), включение
  // обратно -- сразу: вернуть сообщения нельзя сделать по ошибке во вред.
  function saveNotify(router, muted) {
    setNotifyBusy((prev) => new Set(prev).add(router.id))
    setNotifyError((prev) => {
      if (!prev.has(router.id)) return prev
      const next = new Map(prev)
      next.delete(router.id)
      return next
    })
    return setRouterNotify(router.id, muted)
      .then((resp) => {
        if (aliveRef.current) setFleet((prev) => withNotifyMuted(prev, router.id, resp?.muted ?? muted))
      })
      .catch((err) => {
        if (aliveRef.current) setNotifyError((prev) => new Map(prev).set(router.id, 'Не удалось сохранить. Попробуйте ещё раз.'))
        throw err
      })
      .finally(() => {
        if (aliveRef.current) {
          setNotifyBusy((prev) => {
            const next = new Set(prev)
            next.delete(router.id)
            return next
          })
        }
      })
  }

  function toggleNotify(router) {
    if (router.notify_muted) {
      saveNotify(router, false).catch(() => {})
      return
    }
    const text = notifyMuteSheetText(router)
    openSheet(
      localSheet({
        title: text.title,
        body: text.body,
        buttonLabel: 'Не уведомлять',
        perform: () => saveNotify(router, true),
      }),
    )
  }

  const rows = fleet ? fleetRouterRows(fleet, routers) : []
  const gaps = fleet ? notifyGapLines(fleet) : []
  const watchdog = fleet ? watchdogLine(fleet) : null
  const backupRow = fleet ? backupLine(fleet) : null
  const backupKeys = fleet ? backupKeyLines(fleet) : []
  const backend = fleet ? backendRow(fleet) : null
  const deployOffer = fleet ? backendDeployOffer(fleet) : null
  const behind = fleet ? fleetUpdateTargets(fleet).length : 0
  const revives = new Map(rows.map((row) => [row.id, reviveState(row.router, fleet)]))
  const reviveOff = fleet ? reviveNotConfiguredLine(fleet) : ''
  const warningNotes = fleetWarningNotes(rows)

  return (
    <div class="park">
      {/* Отказ первого чтения -- когда rows ещё нет вовсе, показывать нечего,
          кроме ошибки. Отказ ПОВТОРНОГО чтения (после действия) не должен
          стирать уже показанный список -- ошибка тогда идёт отдельной
          строкой рядом с ним, а не вместо него. */}
      {fleetError && !fleet ? (
        <p class="state state-error">{fleetError}</p>
      ) : !fleet ? (
        <p class="state">Загрузка…</p>
      ) : (
        <>
          {fleetError && <p class="state state-error">{fleetError}</p>}

          <div class="card card-rows park-backend">
            <DataRow title="Бэкенд" value={backend.value} valueSub={backend.sub} />
            {backend.secretsWarning && <p class="park-callout-danger">{backend.secretsWarning}</p>}
            {watchdog && (
              <div class={`park-watchdog park-watchdog-${watchdog.tone}`}>
                <p class="park-watchdog-line">{watchdog.title}: {watchdog.text}</p>
                {watchdog.alarm && <p class="state state-error">{watchdog.alarm}</p>}
                {watchdog.sub && <p class="hint">{watchdog.sub}</p>}
              </div>
            )}
            {backupRow && (
              <div class={`park-backup park-backup-${backupRow.tone}`}>
                <p class="park-backup-line">{backupRow.text}</p>
              </div>
            )}
            {backupKeys.map((k) => (
              <p key={k.text} class={k.tone === 'danger' ? 'park-backup-key state state-error' : 'park-backup-key hint'}>
                {k.text}
              </p>
            ))}
            {fleet.unstick_7d?.total > 0 && (
              <div class="park-backup">
                <p class="park-backup-line">
                  Сторож зависаний (7 дней): {fleet.unstick_7d.total} · перезапусков: {fleet.unstick_7d.restarted} · не помогло: {fleet.unstick_7d.gave_up}
                </p>
              </div>
            )}
            {deployOffer && openLayer && (
              <div class="park-backend-actions">
                <button type="button" class="btn btn-ghost btn-row" onClick={askBackendDeploy}>
                  {deployOffer.label}
                </button>
              </div>
            )}
          </div>

          {/* Входы наверх (v0.50, спека п. 2.1): новый роутер (с v0.52 свои серверы
              -- в разделе «Серверы») --
              под сводкой, а не в хвосте экрана. Нейтральные плитки: лайм
              остаётся у «Обновить всех отставших». */}
          {openLayer && (
            <div class="park-entries">
              <NavCard quiet title="Добавить роутер" onClick={() => openLayer('provision')} />
            </div>
          )}

          {/* Массовые действия -- сеткой 2×2 одной высоты (спека п. 2.5). */}
          <Section title="Все роутеры сразу">
            <div class="action-row action-row-pair park-batch">
              {behind > 0 && (
                <button type="button" class="btn btn-primary" onClick={() => askUpdateAll()}>
                  Обновить всех отставших ({behind})
                </button>
              )}
              {routers.length > 1 && (
                <button type="button" class="btn btn-ghost" disabled={recheck.batch?.running} onClick={recheck.recheckAll}>
                  {recheck.batch?.running ? 'Проверяем…' : 'Проверить заново все'}
                </button>
              )}
              {['doctor', 'audit'].map((kind) => (
                <button key={kind} type="button" class="btn btn-ghost" disabled={Boolean(batch?.running)} onClick={() => runBatch(kind)}>
                  {batch?.running && batch.kind === kind ? BATCH[kind].busy : BATCH[kind].idle}
                </button>
              ))}
            </div>
            <p class="hint">
              {batchProgress(recheck.batch) ||
                (batch?.running
                  ? batchProgressLine(batch)
                  : 'Опрос, осмотр и сверка версий ничего не меняют; выключенные и спящие пропускаются.')}
            </p>
            {batch && !batch.running && (() => {
              const summary = batchSummary(batch)
              return (
                <div class="park-result">
                  <p class="hint">
                    <b>{summary.headline}</b>
                  </p>
                  {summary.lines.map((line) => (
                    <p class="hint" key={line.id}>
                      <Quoted text={line.text} />
                    </p>
                  ))}
                </div>
              )
            })()}
            {rolloutError && <p class="state state-error" role="alert">{rolloutError}</p>}
            {fleetResult && (
              <div class="park-result">
                <p class="hint">
                  <b>{fleetResult.headline}</b>
                </p>
                {fleetResult.lines.map((line) => (
                  <p class="hint" key={line.id}>
                    <Quoted text={line.text} />
                  </p>
                ))}
                {fleetResult.canStop && rolloutResp?.job?.id && (
                  <button type="button" class="btn btn-ghost btn-row" onClick={() => askStopRollout(rolloutResp.job)}>
                    Остановить раскатку
                  </button>
                )}
                {rolloutResp?.job?.state === 'paused' && (
                  <button type="button" class="btn btn-ghost btn-row" onClick={() => askUpdateAll(rolloutResp.job)}>
                    Повторить раскатку
                  </button>
                )}
              </div>
            )}
            {notice && (
              <p class="hint">
                <Quoted text={notice} />
              </p>
            )}
          </Section>

          <Section title={`Роутеры · ${rows.length}`}>
            {reviveOff && <p class="hint">{reviveOff}</p>}
            {/* Оговорки к обновлению -- одной свёрнутой строкой над списком
                (спека п. 2.4); метки на карточках больше нет. */}
            {warningNotes.length > 0 && (
              <Fold class="park-warnings" title={warningFoldTitle(warningNotes.length)}>
                <div class="park-notes">
                  {warningNotes.map((n) => (
                    <p class="hint" key={n.text}>
                      {n.text}. Касается: {n.names.join(', ')}.
                    </p>
                  ))}
                </div>
              </Fold>
            )}
            {rows.length === 0 && <p class="state">{EMPTY_PARK}</p>}
            {rows.length > 0 && (
              <div class="park-cards">
                {/* Карточки -- парами: на широком экране пара -- ряд из двух. */}
                {cardPairs(rows).map((pair) => (
                  <div class="park-pair" key={pair[0].id}>
                {pair.map((row) => {
                  const rv = revives.get(row.id)
                  const saved = savedPasswordLine(row.router)
                  const blocked = autoReviveBlockedLine(row.router)
                  const warn = cardWarning(row)
                  const open = moreOpen.has(row.id)
                  const canOpen = Boolean(onOpenRouter) && row.id !== currentID
                  return (
                    <div class={`card park-row${open ? ' park-row-open' : ''}`} key={row.id}>
                      <div class="park-card-head">
                      {/* Имя и та же пилюля, что в «Мои роутеры» (спека п. 2.4). */}
                      <DataRow title={row.name} value={<Chip tone={row.pill.tone}>{row.pill.text}</Chip>} />
                      <p class={`park-card-line${parkCardTone(row, rv) ? ` park-update-${parkCardTone(row, rv)}` : ''}`}>
                        <Quoted text={parkCardLine(row, rv)} />
                      </p>
                      <div class="action-row action-row-pair park-card-actions">
                        {canOpen && (
                          <button type="button" class="btn btn-ghost park-open" onClick={() => onOpenRouter(row.id)}>
                            Открыть роутер
                          </button>
                        )}
                        <button type="button" class="btn btn-ghost park-more" aria-expanded={open ? 'true' : 'false'} onClick={() => toggleMore(row.id)}>
                          {open ? 'Скрыть ▾' : 'Ещё ▸'}
                        </button>
                      </div>
                      </div>
                      {/* Всё остальное -- по «Ещё ▸». В DOM всегда (hidden), чтобы
                          состояние листов и занятость переключателя не терялись. */}
                      <div class="park-more-body" hidden={!open}>
                        <div class="park-row-controls">
                          <button
                            type="button"
                            role="switch"
                            aria-checked={row.notify.on ? 'true' : 'false'}
                            class="park-switch"
                            disabled={notifyBusy.has(row.id)}
                            onClick={() => toggleNotify(row.router)}
                          >
                            <span class="park-switch-track" aria-hidden="true">
                              <span class="park-switch-thumb" />
                            </span>
                            <span>уведомлять меня</span>
                          </button>
                        </div>
                        {row.notify.note && <p class="hint">{row.notify.note}</p>}
                        {notifyError.has(row.id) && <p class="state state-error">{notifyError.get(row.id)}</p>}
                        {(row.versions || row.hint) && <p class="hint">{[row.versions, row.hint].filter(Boolean).join(' · ')}</p>}
                        {reinstallNeedsPanel(row.router) && <p class="hint">{PANEL_ADDRESS_MISSING}</p>}
                        {fleet?.revive_enabled && isAway(row.router) && panelAddressUnsafeForRevive(row.router) && (
                          <p class="hint">{`Для оживления нужен внешний HTTPS-адрес панели — поменяйте его в ${placeText('agentConn')}.`}</p>
                        )}
                        {routerDelayLines(row.router).map((line) => (
                          <p key={line.key} class={`park-update park-delay park-update-${line.tone}`}>
                            {line.text}
                          </p>
                        ))}
                        {warn.text && <p class="hint">Что может помешать обновлению: {warn.text}</p>}
                        {rv.text && <p class={`park-update park-update-${rv.tone}`}>оживление: {rv.text}</p>}
                        {blocked && <p class="hint">{blocked}</p>}
                        {saved && <p class="hint">{saved.text}</p>}
                        {(row.update.canUpdate || row.update.canCancel || rv.canRevive || rv.canCancel || rv.lastJobId || saved?.canForget || canPickVersion(row.router) || reinstallAllowed(row.router) || (reinstallNeedsPanel(row.router) && onOpenConnection)) && (
                          <div class="action-row park-actions">
                            {row.update.canUpdate && (
                              <button type="button" class="btn btn-ghost" onClick={() => askUpdate(row.router)}>
                                Обновить агент
                              </button>
                            )}
                            {canPickVersion(row.router) && (
                              <button type="button" class="btn btn-ghost" onClick={() => askOtherVersion(row.router)}>
                                Другая версия…
                              </button>
                            )}
                            {row.update.canCancel && (
                              <button type="button" class="btn btn-ghost" onClick={() => askCancel(row.router)}>
                                Отменить обновление
                              </button>
                            )}
                            {reinstallNeedsPanel(row.router) && onOpenConnection && (
                              <button type="button" class="btn btn-ghost" onClick={() => onOpenConnection(row.id)}>
                                Подключение агента
                              </button>
                            )}
                            {reinstallAllowed(row.router) && (
                              <button type="button" class="btn btn-ghost" onClick={() => askReinstall(row.router)}>
                                Переустановить агент
                              </button>
                            )}
                            {rv.canRevive && (
                              <button type="button" class="btn btn-ghost" onClick={() => askRevive(row.router)}>
                                Оживить агент
                              </button>
                            )}
                            {rv.canCancel && (
                              <button type="button" class="btn btn-ghost" onClick={() => askReviveCancel(row.router)}>
                                Отменить оживление
                              </button>
                            )}
                            {rv.lastJobId && openLayer && (
                              <button type="button" class="btn btn-ghost" onClick={() => openLayer('job', { jobId: rv.lastJobId, title: `Оживление агента на «${row.name}»` })}>
                                Ход оживления
                              </button>
                            )}
                            {saved?.canForget && (
                              <button type="button" class="btn btn-ghost" onClick={() => askForgetPassword(row.router)}>
                                Забыть пароль
                              </button>
                            )}
                          </div>
                        )}
                      </div>
                    </div>
                  )
                })}
                  </div>
                ))}
              </div>
            )}

            {gaps.length > 0 && (
              <>
                <h3 class="row-title">Уведомления</h3>
                {gaps.map((line) => (
                  <p class="hint" key={line}>
                    {line}
                  </p>
                ))}
              </>
            )}
          </Section>

          {/* «Серверы» (v0.52, спека §2): свои VPS, панели VPN-серверов, вход
              из браузера, аварийная страница. Входа в свои серверы из
              кабинетов роутера нет -- там только выпуск. */}
          <Section title="Серверы">
            <ul class="card list-reset">
              {openLayer && <ListRow title="Свои VPS" sub="список и экран сервера" onClick={() => openLayer('selfhosted', { part: 'vps' })} />}
              {openLayer && <ListRow title="Панели VPN-серверов" sub="панель, настройки, кто может выпускать конфиги" onClick={() => openLayer('selfhosted', { part: 'awg3' })} />}
              {mode !== 'web' && <ListRow title={linkBusy ? 'Выдаём ссылку…' : 'Открыть в браузере'} sub="временный вход в браузере (12 ч)" onClick={linkBusy ? undefined : openInBrowser} />}
              {mode === 'web' && (
                <li class="list-row-item">
                  <a class="row list-row list-row-btn" href="/dashboard/rescue/">
                    <span class="list-row-main">
                      <span class="row-title">Аварийная страница</span>
                    </span>
                  </a>
                </li>
              )}
            </ul>
            {linkLines.map((line) => (
              <p class="hint" key={line}>
                {line}
              </p>
            ))}
            {linkError && <p class="state state-error">{linkError}</p>}
          </Section>
        </>
      )}
    </div>
  )
}
