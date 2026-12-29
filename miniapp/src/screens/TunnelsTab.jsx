import { useTunnelFreshness } from '../useTunnelFreshness.js'
import { agentReplyText } from '../errorText.js'
import { useContext, useEffect, useLayoutEffect, useRef, useState } from 'preact/hooks'
import { useCommand } from '../useCommand.js'
import { AppContext } from '../appContext.js'
import { fetchRouter, fetchRouterSettings, fetchRouterChecksWithIncidents, fetchAwg3Issuable, fetchRouterVersions, listAutorepair } from '../api.js'
import { autorepairBadge } from '../autorepair.js'
import { routerHeadline } from '../routerHeadline.js'
import { maintenanceNotice } from '../maintenanceNotice.js'
import { pathState, backupCopy, reserveLine, deadReserveLine, withSnapshotCarrier, heroCoversReserve } from '../trafficPath.js'
import { TrafficPath } from '../components/TrafficPath.jsx'
import { IncidentCard } from '../components/IncidentCard.jsx'
import { PanelLine } from '../ui/PanelLine.jsx'
import { Pill } from '../ui/Pill.jsx'
import { parseRouteSnapshot, rememberCommandSnapshot, snapshotState, tunnelRuleSummary, tunnelTypeLabel, withCheckVerdict, withOpenAlarms } from '../routes.js'
import { confirmSheet, localSheet } from '../sheet.js'
import { tunnelOverviewRows, tunnelsView } from '../tunnelsView.js'
import { tunnelList, tunnelsTabSummary, ALARM_OPEN_LABEL } from '../tunnelDelete.js'
import { cabinetPerms } from '../cabinetKeys.js'
import { CONFIG_SOURCES_TITLE, configSourceChoices, configSourceTarget } from '../configSources.js'
import { trafficSummary, trafficView } from '../traffic.js'
import { humanAge, pluralRu, rulesCount } from '../labels.js'
import { Section } from '../ui/Section.jsx'
import { Overlay } from '../ui/Overlay.jsx'
import { Hero } from '../ui/Hero.jsx'
import { StateTag } from '../ui/StateTag.jsx'
import { Stat } from '../ui/Stat.jsx'
import { useOnClose } from '../useOnClose.js'
import { ListRow } from '../ui/ListRow.jsx'
import { ReplaceScreen } from './ReplaceScreen.jsx'
import { TunnelScreen } from './TunnelScreen.jsx'
import { ConfImportScreen } from './ConfImportScreen.jsx'
import { ErrorLine } from '../ui/ErrorLine.jsx'
import { AwgmLine } from '../ui/AwgmLine.jsx'
import { Quoted } from '../ui/Q.jsx'
import { PULSE_MS, shouldPulse } from '../pulse.js'
import { currentStatusEvidence, statusEvidenceCopy } from '../statusEvidence.js'
import { EvidenceSummary } from '../components/EvidenceSummary.jsx'

// VPN-туннели: какой из них несёт трафик, кто подхватит, если он замолчит, и что
// не используется. Порядок блоков -- порядок вопросов оператора, а не порядок
// полей в снимке.
//
// Маршруты уехали отсюда на свой экран: сначала человек спрашивает "какой
// VPN-туннель поднят", и только потом -- "что через него идёт".
// Заголовок строки в цепочке. «Выключен вручную» на упавшем звене был
// докладом о чужом решении там, где случилась поломка -- а это два разных
// вывода и два разных действия.
const CHAIN_TITLE = {
  active: 'Работает сейчас',
  activeDown: 'Назначен несущим, но не отвечает',
  ready: 'Готов подхватить',
  unconfirmedReserve: 'Готовность к подхвату не подтверждена',
  down: 'Не отвечает',
  off: 'Выключен вручную',
  unknown: 'Состояние неизвестно',
  activeUnknown: 'Назначен несущим, проверка неизвестна',
  checkUnknown: 'Проверка неизвестна',
  activeStale: 'Назначен несущим, проверка устарела',
  checkStale: 'Проверка устарела',
  unusedUp: 'Не используется',
}

const SOURCES_WAIT_MS = 8000
const TUNNEL_STATUS_ACTION = 'tunnels_status'

export async function requestTunnelStatus(run, deadline) {
  const result = await run(TUNNEL_STATUS_ACTION, {}, deadline)
  if (result?.status !== 'ok' && /^unknown action:\s*tunnels_status\b/i.test(String(result?.output ?? '').trim())) {
    return run('route_status', {}, deadline)
  }
  return result
}

// Кабинет -- слой навигации (cabinet), а не внутреннее состояние вкладки:
// его адрес переживает обновление страницы, и «назад» Telegram закрывает его.
// onOpenRebind(tunnelID) -- «Маршруты» с выбором цели переноса для этого
// VPN-туннеля.
export function TunnelsTab({
  routerID,
  panelURL,
  reserveOnlyAlert,
  otherAlert = null,
  onOpenRouter,
  asleep,
  onOpenRoutes,
  onOpenDNS,
  onOpenRebind,
  onOpenService,
  onOpenSpace,
  openSheet,
  isAdmin = false,
  layer = null,
  layerParams = {},
  openLayer,
  closeLayer,
  cabinetOpen = false,
  repairOpen = false,
}) {
  // Роль решает, рисовать ли удаление и загрузку конфига; не узнали -- кнопок
  // нет, граница всё равно на сервере.
  // roleStatus: loading | ok | error -- сбой чтения роли не должен молча
  // убирать «Загрузить .conf» из листа (финальное ревью v0.52, п. 4).
  const { wide } = useContext(AppContext) ?? {}
  const [role, setRole] = useState('')
  const [roleStatus, setRoleStatus] = useState('loading')
  const { busy, result, error, run } = useCommand(routerID)
  const [snapshot, setSnapshot] = useState(null)
  const [snapshotAt, setSnapshotAt] = useState(null)
  // Вердикт проверок tunnel_* -- чтобы туннель с поднятым интерфейсом и мёртвой
  // удалённой стороной не звался «работает» (см. withCheckVerdict).
  const [checks, setChecks] = useState(null)

  const deadline = { deadlineMs: asleep ? 6 * 60_000 : 90_000 }

  // «Новый VPN-туннель» (v0.52): лист «Откуда взять конфиг». Панели VPN-сервера
  // грузятся заранее; сбой списка -- пункт с повтором, а не тишина.
  const [awg3, setAwg3] = useState({ status: 'loading', panels: [] })
  // Ответ чтения, пришедший после смены роутера, ничего не пишет: иначе роль
  // и панели прежнего роутера переехали бы на новый (финальное ревью, п. 6).
  const routerRef = useRef(routerID)
  routerRef.current = routerID
  const aliveRef = useRef(true)
  const retryTimerRef = useRef(null)
  useLayoutEffect(
    () => () => {
      aliveRef.current = false
      if (retryTimerRef.current) clearTimeout(retryTimerRef.current)
    },
    [],
  )
  const loads = useRef({ awg3: null, role: null })
  const loadAwg3 = () => {
    const rid = routerID
    const p = fetchAwg3Issuable(rid)
      .then((r) => ({ status: 'ok', panels: r?.panels ?? [] }))
      .catch(() => ({ status: 'error', panels: [] }))
      .then((next) => {
        if (routerRef.current === rid) setAwg3(next)
        return next
      })
    loads.current.awg3 = p
    return p
  }
  useEffect(() => {
    setAwg3({ status: 'loading', panels: [] })
    loadAwg3()
  }, [routerID])

  const loadRole = () => {
    const rid = routerID
    const p = fetchRouterSettings(rid)
      .then((st) => ({ status: 'ok', role: st?.role ?? '' }))
      .catch(() => ({ status: 'error', role: '' }))
      .then((next) => {
        if (routerRef.current === rid) {
          setRole(next.role)
          setRoleStatus(next.status)
        }
        return next
      })
    loads.current.role = p
    return p
  }

  // Лист закрывается после onDone, поэтому повторное открытие -- следующим
  // тиком, с уже перечитанным. Загрузка .conf -- всем, кто управляет
  // туннелями (админ, владелец, оператор: решение 01.10). Последнее известное
  // читается через ref: onDone приходит из замыкания старого рендера.
  const latest = useRef({})
  latest.current = { awg3, role, roleStatus }
  const askSource = (over = {}) => {
    const cur = { ...latest.current, ...over }
    const rid = routerID
    openSheet(
      localSheet({
        title: CONFIG_SOURCES_TITLE,
        body: 'Конфиг встанет на роутер новым VPN-туннелем рядом с остальными.',
        choices: configSourceChoices({ isAdmin, canImport: cabinetPerms(cur.role).manage, roleStatus: cur.roleStatus, awg3: cur.awg3 }),
        perform: (_typed, _values, value) => {
          if (value === 'awg3-retry') return loadAwg3().then((next) => ({ retried: true, rid, over: { awg3: next } }))
          if (value === 'conf-retry') return loadRole().then((next) => ({ retried: true, rid, over: { role: next.role, roleStatus: next.status } }))
          const target = configSourceTarget(value)
          if (target) openLayer?.(target.overlay, target.params)
          return null
        },
        onDone: (resp) => {
          if (resp?.retried && aliveRef.current && routerRef.current === resp.rid) {
            if (retryTimerRef.current) clearTimeout(retryTimerRef.current)
            retryTimerRef.current = setTimeout(() => {
              if (aliveRef.current) askSource(resp.over)
            }, 0)
          }
        },
      }),
    )
  }

  // Лист считает варианты при открытии и сам уже не обновится, поэтому кнопка
  // дожидается чтения панелей и роли (занятая, пока ждёт) и открывает лист с
  // итоговыми вариантами. Зависшее чтение -- через SOURCES_WAIT_MS как сбой:
  // пункт с повтором, а не вечная «загрузка» (финальное ревью, п. 5).
  const [opening, setOpening] = useState(false)
  const openSources = async () => {
    if (opening) return
    const cur = latest.current
    if (cur.awg3.status !== 'loading' && cur.roleStatus !== 'loading') return askSource()
    const rid = routerID
    setOpening(true)
    let timer
    const gave = await Promise.race([
      Promise.all([loads.current.awg3, loads.current.role]),
      new Promise((resolve) => {
        timer = setTimeout(() => resolve(null), SOURCES_WAIT_MS)
      }),
    ])
    clearTimeout(timer)
    if (!aliveRef.current) return
    setOpening(false)
    if (routerRef.current !== rid) return
    const now = latest.current
    if (gave) return askSource({ awg3: gave[0], role: gave[1].role, roleStatus: gave[1].status })
    askSource({
      awg3: now.awg3.status === 'loading' ? { status: 'error', panels: [] } : now.awg3,
      roleStatus: now.roleStatus === 'loading' ? 'error' : now.roleStatus,
    })
  }

  // Метки автопочинки: один запрос на вкладку -- при открытии и при возврате с
  // экрана VPN-туннеля (там её могли включить или выключить). Сбой чтения --
  // без меток: она подсказка, а не данные для решения.
  const [autoStates, setAutoStates] = useState({})
  const [autoReasons, setAutoReasons] = useState({})
  const loadAutorepair = () => {
    const rid = routerID
    listAutorepair(rid)
      .then((r) => {
        if (routerRef.current !== rid) return
        setAutoStates(r?.tunnels ?? {})
        setAutoReasons(r?.reasons ?? {})
      })
      .catch(() => {})
  }
  useEffect(() => {
    let alive = true
    setAutoStates({})
    setAutoReasons({})
    listAutorepair(routerID)
      .then((r) => {
        if (!alive || routerRef.current !== routerID) return
        setAutoStates(r?.tunnels ?? {})
        setAutoReasons(r?.reasons ?? {})
      })
      .catch(() => {})
    return () => {
      alive = false
    }
  }, [routerID])
  useOnClose(layer === 'tunnel', loadAutorepair)

  // Кабинет закрыт -- в нём мог появиться новый VPN-туннель: переспросить.
  useOnClose(cabinetOpen, () => requestTunnelStatus(run, deadline))
  useOnClose(repairOpen, () => refreshStatusAndChecks())

  useEffect(() => {
    setChecks(null)
    setChecksFailed(false)
    setSnapshot(null)
    setSnapshotAt(null)
    setRole('')
    setRoleStatus('loading')
    requestTunnelStatus(run, deadline)
    loadRole()
  }, [routerID])

  useEffect(() => {
    if (result?.status !== 'ok') return
    const snap = parseRouteSnapshot(result.output)
    if (rememberCommandSnapshot(routerID, result, snap)) {
      setSnapshot(snap)
      setSnapshotAt(snap ? Date.now() : null)
    }
  }, [result])

  // Проверки перечитываются вместе со снимком: оба -- про одно и то же «сейчас».
  // Сбой загрузки не глотается (MINI-06): без вердикта проверок поднятый
  // интерфейс -- «состояние неизвестно», а не «работает».
  const [routerMeta, setRouterMeta] = useState(null)
  const [incidents, setIncidents] = useState([])
  const [versions, setVersions] = useState(null)
  const loadMeta = () => {
    const rid = routerID
    Promise.resolve(fetchRouterVersions(rid))
      .then((v) => {
        if (routerRef.current !== rid || !v) return
        setVersions(v)
      })
      .catch(() => {})
  }
  useEffect(() => {
    let alive = true
    setRouterMeta(null)
    setIncidents([])
    setVersions(null)
    Promise.resolve(fetchRouterVersions(routerID))
      .then((v) => {
        if (!alive || routerRef.current !== routerID || !v) return
        setVersions(v)
      })
      .catch(() => {})
    return () => {
      alive = false
    }
  }, [routerID])

  const [checksFailed, setChecksFailed] = useState(false)
  const [checksRefreshSeq, setChecksRefreshSeq] = useState(0)
  const checksTimerRef = useRef(null)
  useLayoutEffect(() => () => { clearTimeout(checksTimerRef.current) }, [])
  function refreshStatusAndChecks() {
    requestTunnelStatus(run, deadline)
    loadMeta()
    clearTimeout(checksTimerRef.current)
    setChecksRefreshSeq((n) => n + 1)
    checksTimerRef.current = setTimeout(() => { setChecksRefreshSeq((n) => n + 1) }, 1500)
  }
  const busyRef = useRef(busy)
  busyRef.current = busy
  useEffect(() => {
    const timer = setInterval(() => {
      if (busyRef.current) return
      if (!shouldPulse({ visible: typeof document === 'undefined' || document.visibilityState !== 'hidden', routerID })) return
      setChecksRefreshSeq((n) => n + 1)
    }, PULSE_MS)
    return () => clearInterval(timer)
  }, [routerID])
  useEffect(() => {
    let alive = true
    fetchRouterChecksWithIncidents(routerID)
      .then((ev) => {
        if (!alive) return
        setChecks(ev)
        setChecksFailed(false)
        if (ev?.router) {
          setRouterMeta(ev.router)
          setIncidents(ev.incidents ?? [])
        } else {
          Promise.resolve(fetchRouter(routerID))
            .then((r) => {
              if (!alive || routerRef.current !== routerID || !r) return
              if (r.router) setRouterMeta(r.router)
              setIncidents(r.incidents ?? [])
            })
            .catch(() => {})
        }
      })
      .catch(() => {
        if (alive) {
          setChecks(null)
          setChecksFailed(true)
        }
      })
    return () => {
      alive = false
    }
  }, [routerID, result, checksRefreshSeq])

  const activeIncidents = checks?.incidents ?? incidents
  const updateIncident = (updated) => {
    setIncidents((prev) => prev.map((x) => (x.check_name === updated.check_name ? updated : x)))
    setChecks((prev) => (prev?.incidents ? { ...prev, incidents: prev.incidents.map((x) => (x.check_name === updated.check_name ? updated : x)) } : prev))
  }
  const freshnessOptions = useTunnelFreshness(checks?.clockOffsetMs)
  const shown = withOpenAlarms(
    withCheckVerdict(snapshot, checks, { failed: checksFailed, ...freshnessOptions }),
    activeIncidents,
  )
  // Несущего называет сервер тем же правилом, что экран «Роутер» (B1):
  // traffic из того же ответа /events, что и проверки.
  // Слово awg-manager (v0.65) -- из проекции проверки того же ответа, не из
  // снимка с вердиктом: там у мёртвого VPN-туннеля уже «dead» бота.
  const view = tunnelsView(shown, checks?.traffic, checks?.tunnels, freshnessOptions)
  const freshnessText = checksFailed
    ? 'Проверки не загрузились — состояние удалённой стороны неизвестно.'
    : view.freshness?.stale
      ? view.freshness.ageSec != null
        ? `Проверки устарели · самый давний ответ ${humanAge(view.freshness.ageSec)} назад`
        : 'Проверки устарели · время последнего ответа неизвестно'
      : view.freshness?.known
        ? `Проверено ${humanAge(view.freshness.ageSec)} назад`
        : checks
          ? 'Время последней проверки неизвестно'
          : ''
  const evidence = currentStatusEvidence(checks?.evidence, freshnessOptions.nowMs)
  const evidenceCopy = statusEvidenceCopy(evidence)
  const evidenceUncertain = ['degraded', 'stale', 'unknown'].includes(evidence?.state)
  // Тревоги -- в подпись строк: строка говорит то же, что считает счёт (Fix 2).
  const list = tunnelList(shown, activeIncidents)
  const listByID = new Map(list.map((t) => [t.id, t]))
  const typeByID = new Map((checks?.tunnels ?? []).map((row) => [row?.tunnel_id, row?.tunnel_type]))
  const overviewRows = tunnelOverviewRows(view).filter((t) => listByID.has(t.id))
  // Счёт, заголовок и подпись -- одной функцией, с тревогами (I1, M2).
  const summary = tunnelsTabSummary(list, checks, freshnessOptions)
  const phase = snapshotState({ busy, error, result, snapshot })
  const effectiveTraffic = withSnapshotCarrier(checks?.traffic ?? null, shown)
  const headline = routerMeta
    ? routerHeadline({
        router: routerMeta,
        traffic: effectiveTraffic,
        incidents: activeIncidents,
        tunnels: checks?.tunnels ?? [],
        reserveOnlyAlert: reserveOnlyAlert ?? routerMeta.reserve_only_alert,
        evidence,
        freshness: freshnessOptions,
      })
    : null
  const routerPath = pathState({
    traffic: effectiveTraffic,
    incidents: activeIncidents,
    tunnels: checks?.tunnels ?? [],
    stale: headline?.stale ?? false,
    evidence,
    freshness: freshnessOptions,
  })
  const backupLine = reserveLine({ traffic: effectiveTraffic, tunnels: checks?.tunnels ?? [], incidents: activeIncidents, via: routerPath.via, freshness: freshnessOptions })
  const deadReserve = backupLine ? null : deadReserveLine({
    traffic: effectiveTraffic,
    tunnels: checks?.tunnels ?? [],
    incidents: activeIncidents,
    via: routerPath.via,
    freshness: freshnessOptions,
    reserveOnlyAlert: reserveOnlyAlert ?? routerMeta?.reserve_only_alert,
  })
  const noReserveModes = ['singbox', 'awgm_route', 'direct']
  const backupInfo =
    routerMeta && !headline?.stale && !noReserveModes.includes(effectiveTraffic?.mode)
      ? backupCopy({
          backupLine,
          carrierDown: routerPath.tunnel === 'down',
          deadReserve,
          heroCovers: heroCoversReserve(deadReserve, headline?.check),
        })
      : null
  const primaryIncidentCheck = activeIncidents.find((i) => i.check_name.startsWith('tunnel_'))?.check_name
  const maint = maintenanceNotice(versions)
  const spaceCheck = (checks?.checks ?? []).find((c) => c.check_name === 'entware_space')
  const spaceLow = Boolean(isAdmin && onOpenSpace && spaceCheck && (spaceCheck.status === 'fail' || spaceCheck.details?.low === true))
  const dnsCheckList = checks?.checks ?? []
  const dnsSplitRow = dnsCheckList.find((c) => c.check_name === 'dns_split')
  const dnsBad = Boolean(
    onOpenDNS &&
      (dnsCheckList.some((c) => (c.check_name === 'dns' || c.check_name === 'dns_ru' || c.check_name === 'resolver_guard') && c.status === 'fail') ||
        dnsSplitRow?.details?.hrdns_running === false ||
        dnsSplitRow?.details?.resolves === 'fail'),
  )
  // Обмен подтягивается сам, как только известен активный VPN-туннель. Раньше он
  // ждал кнопки, и карточка держала «неизвестно» -- то есть экран просил у
  // человека работу, которую мог сделать сам. Ряд роутер ведёт всё равно;
  // кнопка осталась способом пересчитать принудительно.
  const traffic = useCommand(routerID)
  const [trafficFor, setTrafficFor] = useState('')
  const trafficKeyRef = useRef('')
  const trafficRunRef = useRef(0)

  // Заменить можно только то, что сервер найдёт: старт замены сверяет
  // old_tunnel_id с событиями tunnel_<id> этого роутера. Событие видно в checks.tunnels.
  const hasTunnelCheck = (id) => Boolean(id && checks?.tunnels?.some((check) => check.tunnel_id === id))
  const resolvable = hasTunnelCheck(view.active?.id)
  const replaceFromHero = Boolean(openLayer && resolvable && view.policyName && !list.some((t) => t.id === view.active.id))

  // Политику переносим только с её активного звена. Если снимок изменился
  // после открытия мастера, проверяем ту же политику перед запуском.
  const replacementPolicy = (id, name) => {
    if (!id) return ''
    const policy = (snapshot?.policies ?? []).find(
      (p) => p.active_tunnel_id === id && p.name && (name == null || p.name === name),
    )
    return policy?.name ?? ''
  }
  const detailID = layerParams.tunnelID
  const detailTunnel = listByID.get(detailID) ?? (view.active?.id === detailID ? view.active : null)
  const replaceTunnel = layerParams.tunnel ?? (resolvable ? view.active : null)
  const replaceBack = layerParams.returnTo === 'router' ? 'Роутер' : layerParams.returnTo === 'tunnel' ? 'VPN-туннель' : 'VPN-туннели'
  const openReplaceCabinet = (tab) => openLayer('cabinet', { tab, returnTo: 'replace', returnParams: layerParams })
  const readingTarget = ['idle', 'loading'].includes(phase) || (snapshot && !checks && !checksFailed)
  const activeTunnelID = view.active?.id
  const activeTrafficKey = activeTunnelID ? `${routerID}:${activeTunnelID}` : ''
  trafficKeyRef.current = activeTrafficKey
  const trafficOut = trafficFor === activeTrafficKey && traffic.result?.status === 'ok' ? trafficSummary(traffic.result.output) : null
  useEffect(() => {
    let alive = true
    const runID = ++trafficRunRef.current
    setTrafficFor('')
    if (!activeTunnelID) {
      return () => {
        alive = false
        trafficRunRef.current++
      }
    }
    const key = `${routerID}:${activeTunnelID}`
    Promise.resolve(traffic.run('tunnel_traffic', { tunnel_id: activeTunnelID, period: '24h' }, deadline)).then(() => {
      if (alive && routerRef.current === routerID && trafficKeyRef.current === key && trafficRunRef.current === runID) {
        setTrafficFor(key)
      }
    })
    return () => {
      alive = false
      trafficRunRef.current++
    }
  }, [routerID, activeTunnelID])

  // Включение и выключение идёт по идентификатору туннеля (tunnel_power,
  // awg-manager control/start|stop). Прежняя пара ndmc-действий умела только
  // NDMS-интерфейсы, и у opkg-туннеля кнопки не было вовсе -- хотя половина
  // туннелей живого роутера именно такие.
  //
  // Активный VPN-туннель отсюда не выключают: он несёт трафик прямо сейчас, и
  // «выключить» на ней -- не переключатель, а обрыв. Для неё на главном
  // экране есть перезапуск.
  const toggleButton = (t) => {
    if (!openSheet || t.live === 'unknown') return null
    const up = t.live === 'up'
    return (
      <button
        type="button"
        class="btn btn-ghost btn-row"
        onClick={() =>
          openSheet(
            confirmSheet({
              routerID,
              title: up ? `Выключить «${t.title ?? t.name}»?` : `Включить «${t.title ?? t.name}»?`,
              body: up
                ? `Роутер выключит VPN-туннель. Трафик, который шёл через «${t.title ?? t.name}», пойдёт по следующему звену цепочки или напрямую. Включить обратно — этой же кнопкой.`
                : `Роутер включит VPN-туннель. Если он стоит в цепочке выше работающего, трафик перейдёт на него.`,
              action: 'tunnel_power',
              args: { tunnel_id: t.tunnelID ?? t.id, on: !up },
              buttonLabel: up ? 'Выключить' : 'Включить',
              danger: up,
              asleep,
              onDone: refreshStatusAndChecks,
            }),
          )
        }
      >
        {up ? 'Выключить' : 'Включить'}
      </button>
    )
  }

  // Упавшему звену кнопка «Включить» не помогает: оно и так включено, роутер
  // просто не смог его поднять. Единственное осмысленное действие здесь --
  // перезапуск, и предлагать надо именно его.
  const restartButton = (t) => {
    if (!openSheet) return null
    return (
      <button
        type="button"
        class="btn btn-ghost btn-row"
        onClick={() =>
          openSheet(
            confirmSheet({
              routerID,
              title: `Перезапустить «${t.title ?? t.name}»?`,
              body: `VPN-туннель включён, но не поднялся. Роутер выключит и снова включит его — если дело в зависшем соединении, это его чинит. Трафик по цепочке идёт мимо него и сейчас.`,
              action: 'tunnel_restart',
              args: { tunnel_id: t.tunnelID ?? t.id },
              buttonLabel: 'Перезапустить',
              asleep,
              onDone: refreshStatusAndChecks,
            }),
          )
        }
      >
        Перезапустить
      </button>
    )
  }

  // Что предложить звену цепочки. Активное трогать нечем -- оно несёт трафик
  // прямо сейчас, и «выключить» на нём не переключатель, а обрыв.
  const chainAction = (c) => {
    if (['active', 'unknown', 'unconfirmedReserve', 'activeUnknown', 'checkUnknown', 'activeStale', 'checkStale'].includes(c.role)) return null
    if (c.role === 'down' || c.role === 'activeDown') return restartButton(c)
    return toggleButton(c)
  }

  // Метка только тем VPN-туннелям, что есть в нынешнем снимке: бэкенд хранит
  // настройки и для давно удалённых.
  const autoBadge = (id) => {
    const b = autorepairBadge(autoStates[id], autoReasons[id])
    return b ? (
      <Pill tone={b.tone === 'neutral' ? 'muted' : b.tone}>{b.text}</Pill>
    ) : null
  }

  const heroTone = headline
    ? headline.tone
    : evidence?.state === 'failed' || view.active?.live === 'down'
      ? 'danger'
      : evidenceUncertain || view.active?.unverified || view.active?.checkUnknown || view.active?.checkStale || view.active?.live === 'unknown'
        ? 'warn'
        : view.active
          ? 'ok'
          : 'off'
  const heroTag = headline
    ? headline.tag
    : evidence?.state === 'failed'
      ? 'VPN-туннель не отвечает'
      : evidenceUncertain
        ? (evidenceCopy?.title ?? 'состояние требует проверки')
        : view.active?.live === 'down'
          ? (view.active.alarmOpen ? ALARM_OPEN_LABEL : 'VPN-туннель не отвечает')
          : view.active?.checkUnknown
            ? 'поднят, проверка не пришла: сервер не ответил'
            : view.active?.checkStale
              ? 'поднят, проверка устарела'
              : view.active?.live === 'unknown'
                ? 'Состояние VPN-туннеля неизвестно'
                : view.active?.unverified
                  ? 'поднят, не проверено'
                  : view.active
                    ? 'VPN-туннель поднят'
                    : 'Туннели'
  const heroCold = Boolean(headline?.cold || evidence?.state === 'failed' || view.active?.live === 'down')
  const reserveDotTone =
    backupInfo?.tone === 'danger'
      ? 'danger'
      : backupInfo?.tone === 'warn'
        ? 'warn'
        : backupInfo?.tone === 'ok'
          ? 'ok'
          : 'muted'
  const activeTypeLabel = view.active ? tunnelTypeLabel(typeByID.get(view.active.id)) : null

  return (
    <div class="screen tunnels-screen">
      {otherAlert && (
        <button type="button" class="card other-alert" style="margin-bottom:12px" onClick={() => onOpenRouter?.(otherAlert.id)}>
          {`На «${otherAlert.nickname}» тревога — открыть`}
        </button>
      )}

      <Hero cold={heroCold} className="tactile-hero">
        <div class="tactile-hero-head">
          <StateTag tone={heroTone}>{heroTag}</StateTag>
          <button type="button" class="btn-pill-sig" disabled={busy} onClick={refreshStatusAndChecks}>
            {busy ? 'Читаю…' : 'Обновить'}
          </button>
        </div>
        {wide ? (
          <h2 class="screen-title tactile-hero-title">Туннели</h2>
        ) : (
          <h1 class="screen-title tactile-hero-title">{routerMeta?.nickname || 'Туннели'}</h1>
        )}
        {!wide && panelURL && <PanelLine url={panelURL} />}
        {headline?.verdict && <p class="tactile-hero-verdict"><Quoted text={headline.verdict} /></p>}
        {view.active?.awgm && <AwgmLine badge={view.active.awgm} />}
        {(routerMeta || snapshot || checks) && (
          <TrafficPath
            traffic={effectiveTraffic}
            incidents={activeIncidents}
            tunnels={checks?.tunnels ?? []}
            stale={headline?.stale ?? false}
            evidence={evidence}
            freshness={freshnessOptions}
            latencyMs={headline?.stale ? null : routerPath.latencyMs}
            freshnessLabel={freshnessText}
            freshnessWarn={Boolean(checksFailed || view.freshness?.stale || !view.freshness?.known)}
            tunnelNoteOverride={checksFailed ? 'проверки не загрузились' : ''}
          />
        )}
      </Hero>

      {activeIncidents.length > 0 && (
        <section class="section" style="margin-top:16px;margin-bottom:12px">
          <h2 class="section-title">Активные тревоги</h2>
          <ul class="list-reset card-stack">
            {activeIncidents.map((inc) => (
              <IncidentCard
                key={inc.check_name}
                routerID={routerID}
                incident={inc}
                whySuppressed={inc.check_name === headline?.check}
                onUpdate={updateIncident}
                asleep={asleep}
                onDone={refreshStatusAndChecks}
                onRepair={(p) => openLayer?.('repair', p)}
                openSheet={openSheet}
                tunnels={checks?.tunnels ?? []}
                primary={inc.check_name === primaryIncidentCheck}
              />
            ))}
          </ul>
        </section>
      )}

      {(spaceLow || dnsBad || maint) && (
        <div class="card card-stack" style="margin-top:12px;margin-bottom:12px">
          {spaceLow && (
            <button type="button" class="btn btn-ghost btn-wide" onClick={onOpenSpace}>
              Мало места на накопителе Entware — проверить и очистить
            </button>
          )}
          {dnsBad && (
            <button type="button" class="btn btn-ghost btn-wide" onClick={onOpenDNS}>
              Проблема с DNS — открыть вкладку DNS
            </button>
          )}
          {maint && onOpenService && (
            <button type="button" class="btn btn-ghost btn-wide" onClick={onOpenService}>
              {maint.title} — открыть Настройки
            </button>
          )}
        </div>
      )}

      {phase === 'loading' && <p class="state">Роутер отвечает не мгновенно — читаем снимок…</p>}
      {phase === 'refreshing' && (
        <p class="snapshot-banner snapshot-banner-progress">Обновляем состояние. Пока показан предыдущий снимок.</p>
      )}
      {phase === 'error' && <ErrorLine text={error} busy={busy} onRetry={() => requestTunnelStatus(run, deadline)} />}
      {phase === 'stale-error' && (
        <div class="snapshot-banner snapshot-banner-error">
          <strong>Состояние не обновилось.</strong>
          <span>{error || 'Роутер не ответил.'} Ниже показан предыдущий снимок{snapshotAt ? `, полученный ${humanAge(Math.max(0, Math.floor((Date.now() - snapshotAt) / 1000)))} назад` : ''}.</span>
          <button type="button" class="btn btn-ghost btn-row" disabled={busy} onClick={() => requestTunnelStatus(run, deadline)}>Повторить</button>
        </div>
      )}
      {phase === 'refused' && (
        <p class="state state-error">{agentReplyText(result, 'Роутер не отдал снимок — попробуйте ещё раз через минуту.')}</p>
      )}
      {phase === 'stale-refused' && (
        <div class="snapshot-banner snapshot-banner-error">
          <strong>Роутер не отдал новое состояние.</strong>
          <span>{agentReplyText(result, 'Ниже показан предыдущий снимок.')}</span>
          <button type="button" class="btn btn-ghost btn-row" disabled={busy} onClick={() => requestTunnelStatus(run, deadline)}>Повторить</button>
        </div>
      )}
      {/* Ответ пришёл, а снимка в нём нет. Молчать здесь нельзя: пустой экран
          неотличим от «туннелей нет», и человек будет искать поломку в
          роутере, а не в том, что приложение не поняло ответ. */}
      {phase === 'unreadable' && (
        <p class="state state-error">
          Роутер ответил, но снимок не разобрать. Так отвечает старый агент — обновите его на этом роутере.
        </p>
      )}

      <section class="section tactile-telemetry">
        <div class="card card-rows tactile-group">
          {view.active && (
            <div class="tactile-group-section tactile-active-tunnel">
              <div class="tactile-active-head">
                <h3 class="traffic-title">{view.active.title}</h3>
                <p class="data-row-code">
                  {view.active.code}
                  {view.active.iface ? ` · интерфейс ${view.active.iface}` : ''}
                </p>
                {view.active.sourceConflict && <p class={`source-conflict source-conflict-${view.active.sourceConflict.tone}`}>{view.active.sourceConflict.text}</p>}
              </div>
              <div class="tactile-metrics">
                {activeTypeLabel ? (
                  <Stat
                    label="протокол"
                    value={activeTypeLabel}
                    note={
                      view.active.alarmOpen
                        ? 'тревога ещё открыта'
                        : view.active.live === 'down'
                          ? 'трафик не проходит'
                          : view.active.checkUnknown
                            ? 'проверка не пришла'
                            : 'подключён'
                    }
                  />
                ) : (
                  <Stat
                    label="обмен ключами"
                    value={view.active.handshakeAgeSec != null ? humanAge(view.active.handshakeAgeSec) : null}
                    note={
                      view.active.handshakeAgeSec == null
                        ? 'роутер не сообщил'
                        : view.active.alarmOpen
                          ? 'назад, тревога ещё открыта'
                          : view.active.live === 'down'
                            ? 'назад, но трафик не проходит'
                            : view.active.checkUnknown
                              ? 'назад, проверка не пришла'
                              : 'назад'
                    }
                  />
                )}
                <Stat label="несёт" value={view.active.rules} unit={pluralRu(view.active.rules, 'правило', 'правила', 'правил')} note={view.active.rulesNote || undefined} />
              </div>
              {replaceFromHero && (
                <button type="button" class="btn btn-ghost btn-wide hero-replace" onClick={() => openLayer('replace', { tunnel: view.active, policyName: replacementPolicy(view.active.id) })}>
                  Заменить конфиг
                </button>
              )}
            </div>
          )}

          {snapshot && view.state === 'singbox' && (
            <div class="tactile-group-section">
              <StateTag>настроено, маршрут выбирается по адресу</StateTag>
              <p class="traffic-detail">
                Роутер выбирает VPN-туннель для каждого адреса отдельно, поэтому одного, который несёт весь обход, здесь нет.
              </p>
            </div>
          )}

          {snapshot && view.state === 'unknown' && (
            <div class="tactile-group-section">
              <StateTag tone="warn">роутер не сообщил, какой несёт трафик</StateTag>
              <p class="traffic-detail">
                Какой VPN-туннель несёт обход, роутер не сообщил — гадать не будем. Их состояние — ниже.
              </p>
            </div>
          )}

          {snapshot && view.state === 'none' && (
            <div class="tactile-group-section">
              <StateTag tone="warn">Несущий VPN-туннель не определён</StateTag>
              <p class="traffic-detail">
                Снимок роутера не указывает активный VPN-туннель. По этим данным нельзя определить путь трафика.
              </p>
            </div>
          )}

          {snapshot && view.state === 'direct' && (
            <div class="tactile-group-section">
              <StateTag>напрямую через провайдера</StateTag>
              <p class="traffic-detail">
                VPN-туннель сейчас не назначен несущим. Это совпадает с режимом прямого доступа, который сообщил роутер.
              </p>
            </div>
          )}

          {backupInfo && (
            <div class="tactile-reserve-row">
              <div class="tactile-reserve-copy">
                <span class="tactile-reserve-title"><Quoted text={backupInfo.title} /></span>
                <span class="tactile-reserve-note"><Quoted text={backupInfo.note} /></span>
              </div>
              <span class={`tactile-dot tactile-dot-${reserveDotTone}`} aria-hidden="true" />
            </div>
          )}

          <ul class="list-reset tunnels-more">
            <ListRow title="Маршруты: куда идёт трафик" sub={view.active ? rulesCount(view.active.rules) : undefined} onClick={onOpenRoutes} />
          </ul>

          {snapshot && (
            <div class="tactile-evidence-slot">
              <EvidenceSummary evidence={evidence} />
            </div>
          )}
        </div>
      </section>

      {overviewRows.length > 0 && (
        <Section title={summary.title}>
          <div class="tunnel-overview-head">
            <p class="state">{summary.note}</p>
            {view.state === 'singbox' ? <span>Роутер выбирает маршрут для каждого адреса.</span> : view.chain.length > 0 && <span>Сначала звенья цепочки по приоритету, затем остальные VPN-туннели.</span>}
          </div>
          <div class="card tunnel-overview">
            {overviewRows.map((t) => {
              const meta = listByID.get(t.id)
              const typeLabel = tunnelTypeLabel(typeByID.get(t.id))
              return (
                <div key={t.id} class={`tunnel-overview-row chain-link settings-row tunnel-overview-${t.role}`}>
                  <button type="button" class="tunnel-overview-main list-row list-row-btn" onClick={() => openLayer?.('tunnel', { tunnelID: t.id })}>
                    <span class="tunnel-overview-rail" aria-hidden="true" />
                    <span class="tunnel-overview-copy">
                      <span class="tunnel-overview-role">{CHAIN_TITLE[t.role] ?? 'Состояние неизвестно'}</span>
                      <span class="row-title tunnel-overview-name">{t.title ?? meta?.name}</span>
                      <span class="tunnel-overview-meta">{typeLabel ? `${typeLabel} · ` : ''}{meta?.stateLabel} · {tunnelRuleSummary(meta)}</span>
                      <AwgmLine badge={t.awgm} />
                      {t.sourceConflict && <span class={`source-conflict source-conflict-${t.sourceConflict.tone}`}>{t.sourceConflict.text}</span>}
                    </span>
                    <svg class="tunnel-overview-chevron" viewBox="0 0 16 16" width="16" height="16" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                      <path d="M 6 3 L 11 8 L 6 13" />
                    </svg>
                  </button>
                  <div class="tunnel-overview-actions">
                    {autoBadge(t.id)}
                    {chainAction(t)}
                  </div>
                </div>
              )
            })}
          </div>
        </Section>
      )}

      {openLayer && openSheet && (
        <button type="button" class="btn btn-primary btn-wide new-tunnel" disabled={opening} onClick={openSources}>
          {opening ? 'Читаю…' : 'Новый VPN-туннель'}
        </button>
      )}

      {view.active && (() => {
        const failText = trafficFor === activeTrafficKey
          ? (traffic.error || (traffic.result && traffic.result.status !== 'ok' ? 'Роутер не отдал обмен за сутки — попробуйте ещё раз.' : ''))
          : ''
        const tv = trafficView(trafficOut, { busy: traffic.busy, error: failText })
        const again = () => {
          const key = activeTrafficKey
          const runID = ++trafficRunRef.current
          setTrafficFor('')
          Promise.resolve(traffic.run('tunnel_traffic', { tunnel_id: view.active.id, period: '24h' }, deadline)).then(() => {
            if (routerRef.current === routerID && trafficKeyRef.current === key && trafficRunRef.current === runID) {
              setTrafficFor(key)
            }
          })
        }
        return (
          <Section title="Обмен за сутки">
            <div class={tv.invite ? 'card card-rows tactile-group traffic-invite' : 'card card-rows tactile-group tactile-traffic'}>
              {tv.invite ? (
                <p class={tv.error ? 'state state-error traffic-detail tactile-group-section' : 'traffic-detail tactile-group-section'}>{tv.text}</p>
              ) : (
                <div class="tactile-metrics">
                  <Stat label="принято" value={tv.rx} note={tv.note} />
                  <Stat label="отдано" value={tv.tx} />
                </div>
              )}
              <div class="tactile-group-foot">
                <button type="button" class="btn btn-ghost btn-wide" disabled={traffic.busy} onClick={again}>
                  {tv.button}
                </button>
              </div>
            </div>
          </Section>
        )
      })()}

      {layer === 'tunnel' && (
        <TunnelScreen
          key={detailID}
          routerID={routerID}
          agentVersion={checks?.router?.agent_version ?? ''}
          asleep={asleep}
          snapshot={snapshot}
          verdictSnapshot={shown}
          eventTunnels={checks?.tunnels}
          freshnessOptions={freshnessOptions}
          tunnelID={detailID}
          role={role}
          openSheet={openSheet}
          onClose={closeLayer}
          onChanged={refreshStatusAndChecks}
          onOpenRebind={onOpenRebind}
          onRestart={refreshStatusAndChecks}
          canReplace={Boolean(openLayer && detailTunnel && hasTunnelCheck(detailID))}
          onReplace={() => openLayer('replace', {
            tunnel: detailTunnel, policyName: replacementPolicy(detailID), returnTo: 'tunnel', returnParams: { tunnelID: detailID },
          })}
        />
      )}

      {layer === 'replace' && !replaceTunnel && (
        <Overlay title="Перевыпустить туннель" backLabel={replaceBack} onBack={closeLayer}>
          <div class="screen">
            <p class="state" role="status">
              {readingTarget ? 'Проверяем, какой туннель несёт трафик…'
                : !snapshot || checksFailed ? 'Не удалось загрузить данные для перевыпуска.'
                : view.state === 'direct' ? 'Трафик идёт напрямую. Активного VPN-туннеля для перевыпуска нет.'
                : 'Для перевыпуска нужен активный VPN-туннель с подтверждённым идентификатором и назначенными правилами.'}
            </p>
            {!readingTarget && <button type="button" class="btn btn-ghost btn-wide" disabled={busy} onClick={() => requestTunnelStatus(run, deadline)}>Обновить состояние</button>}
            <button type="button" class="btn btn-ghost btn-wide" onClick={() => openReplaceCabinet('amnezia')}>Кабинет Amnezia Premium</button>
            <button type="button" class="btn btn-ghost btn-wide" onClick={() => openReplaceCabinet('hidemy')}>Кабинет HideMy.name</button>
          </div>
        </Overlay>
      )}

      {layer === 'replace' && replaceTunnel && (
        <ReplaceScreen
          routerID={routerID}
          tunnel={replaceTunnel}
          policyName={replacementPolicy(replaceTunnel.id, layerParams.policyName)}
          canStart={hasTunnelCheck(replaceTunnel.id)}
          backLabel={replaceBack}
          onClose={closeLayer}
          onDone={refreshStatusAndChecks}
          onOpenCabinet={openReplaceCabinet}
          onOpenTunnel={(tunnelID) => (tunnelID ? openLayer('tunnel', { tunnelID }) : closeLayer())}
        />
      )}

      {layer === 'confimport' && (
        <ConfImportScreen
          routerID={routerID}
          asleep={asleep}
          snapshot={snapshot}
          onClose={closeLayer}
          backLabel={layerParams.returnTo === 'cabinet' ? 'Откуда взять конфиг' : 'Туннели'}
          onImported={refreshStatusAndChecks}
        />
      )}
    </div>
  )
}
