import { useContext, useEffect, useLayoutEffect, useRef, useState } from 'preact/hooks'
import { fetchRouter, fetchRouterChecks, fetchRouterOperations, fetchRouterVersions } from '../api.js'
import { orderChecks } from '../checksOrder.js'
import { maintenanceNotice } from '../maintenanceNotice.js'
import { TrafficPath } from '../components/TrafficPath.jsx'
import { pathState, reserveLine, backupCopy, deadReserveLine, heroCoversReserve, withSnapshotCarrier } from '../trafficPath.js'
import { currentStatusEvidence } from '../statusEvidence.js'
import { EvidenceSummary } from '../components/EvidenceSummary.jsx'
import { IncidentCard, silenceChoices } from '../components/IncidentCard.jsx'
import { OperationsSection } from '../components/OperationsSection.jsx'
import { useTunnelFreshness } from '../useTunnelFreshness.js'
import { serverClockOffset } from '../serverClock.js'
import { routerTunnelCounts } from '../tunnelDelete.js'
import { recentRouteSnapshot } from '../routes.js'
import { whenText } from '../when.js'
import { errorText } from '../errorText.js'
import { ErrorLine } from '../ui/ErrorLine.jsx'
import { routerHeadline } from '../routerHeadline.js'
import { isStale } from '../staleness.js'
import { Hero } from '../ui/Hero.jsx'
import { Quoted } from '../ui/Q.jsx'
import { StateTag } from '../ui/StateTag.jsx'
import { Stat } from '../ui/Stat.jsx'
import { NavCard } from '../ui/NavCard.jsx'
import { PanelLine } from '../ui/PanelLine.jsx'
import { shouldPulse, freshnessLabel, PULSE_MS } from '../pulse.js'
import { useOnClose } from '../useOnClose.js'
import { AppContext } from '../appContext.js'
import {
  checkLabel,
  checkState as checkStateOf,
  workingTunnelNote,
  legendLabel,
  pingLabel,
  statusLabel,
} from '../labels.js'
import { placeText } from '../places.js'

export { IncidentCard, silenceChoices }

function formatDateTime(iso) {
  if (!iso) return ''
  return whenText(iso)
}

export function RouterDetail({ id, panelURL, reserveOnlyAlert, openSheet, onTab, openLayer, repairOpen = false, otherAlert = null, onOpenRouter, onOpenService, onOpenRoutes, onOpenReplace, isAdmin = false, onOpenDNSReset, onOpenSpace }) {
  const { wide } = useContext(AppContext)
  const [clockOffsetMs, setClockOffsetMs] = useState(null)
  const freshness = useTunnelFreshness(clockOffsetMs)
  const [router, setRouter] = useState(null)
  const [incidents, setIncidents] = useState([])
  const [checks, setChecks] = useState(null)
  const [tunnels, setTunnels] = useState([])
  const [serverTraffic, setTraffic] = useState(null)
  const [reportedEvidence, setEvidence] = useState(null)
  const evidence = currentStatusEvidence(reportedEvidence, freshness.nowMs)
  const [operations, setOperations] = useState([])
  // Сервер несущего не знает -- активное звено из недавнего снимка маршрутов
  // роутера (его снимали вкладки «VPN-туннели» и «Маршруты»): шапка и схема
  // называют того же, что вкладка (B1). Команду роутеру отсюда не шлём.
  const inventory = recentRouteSnapshot(id)
  const traffic = withSnapshotCarrier(serverTraffic, inventory)
  const [error, setError] = useState(null)
  const loadSeq = useRef(0)
  // Версии -- один раз на роутер, не с пульсом: сервер отмечает новости
  // показанными, и дёргать его каждые 10 с незачем -- версии меняются раз в дни.
  const [versions, setVersions] = useState(null)
  useEffect(() => {
    let alive = true
    setVersions(null)
    fetchRouterVersions(id)
      .then((v) => {
        if (alive) setVersions(v)
      })
      .catch(() => {})
    return () => {
      alive = false
    }
  }, [id])

  // Named rather than inlined so a completed command can call it again:
  // an "ok" force_recheck or tunnel_restart changes state that lives in
  // this same fetch (checks/tunnels/traffic, and possibly the incident
  // list), and the screen otherwise never refetches after the initial load.
  // Not guaranteed to show the change immediately -- the agent's own next
  // heartbeat is still the real source of truth -- but it costs one cheap
  // request and shows whatever is currently true rather than leaving stale
  // data on screen indefinitely after a button says "done".
  //
  // MINI-04: каждый ответ помечен номером запроса, и рисуется только самый
  // свежий -- поздний ответ по прошлому роутеру (или прошлому такту) не
  // ложится поверх нового. Удача снимает прошлую ошибку: раньше одна ошибка
  // навсегда подменяла экран своим текстом.
  function loadData() {
    const my = ++loadSeq.current
    return Promise.all([fetchRouter(id), fetchRouterChecks(id), fetchRouterOperations(id).catch(() => null)])
      .then(([r, c, ops]) => {
        if (my !== loadSeq.current) return
        setError(null)
        setRouter(r.router)
        setClockOffsetMs(serverClockOffset(r.router))
        setIncidents(r.incidents ?? [])
        setChecks(c.checks ?? [])
        setTunnels(c.tunnels ?? [])
        // A backend older than this phase sends no `traffic` at all; the
        // headline and the traffic path both read a missing one as "unknown",
        // which is the honest answer rather than a defaulted-away one.
        setTraffic(c.traffic ?? null)
        setEvidence(c.evidence ?? null)
        if (ops) setOperations(ops.operations ?? [])
      })
      .catch((err) => {
        if (my !== loadSeq.current) return
        setError(errorText(err))
      })
  }

  // Починка -- слой навигации: после её закрытия тревоги читаются заново.
  useOnClose(repairOpen, () => loadData())

  // Экран живёт сам. Раньше данные грузились ровно один раз при входе, и
  // строка «41 сек назад» через пять минут врала: человек смотрел на прошлое,
  // поданное как настоящее. Опрос идёт только пока вкладка открыта -- Telegram
  // держит мини-апп живым дольше, чем на него смотрят.
  useLayoutEffect(() => {
    // Новый роутер -- чистый экран: показания прошлого под чужим именем
    // были бы той же ложью, что и поздний ответ.
    setRouter(null)
    setIncidents([])
    setChecks(null)
    setTunnels([])
    setTraffic(null)
    setEvidence(null)
    setOperations([])
    setError(null)
    loadData()
    if (!shouldPulse({ visible: true, routerID: id })) return undefined
    const timer = setInterval(() => {
      if (typeof document !== 'undefined' && document.visibilityState === 'visible') loadData()
    }, PULSE_MS)
    // Возврат к вкладке -- повод обновиться немедленно, а не ждать такта.
    const onVisibility = () => {
      if (typeof document !== 'undefined' && document.visibilityState === 'visible') loadData()
    }
    if (typeof document !== 'undefined') document.addEventListener('visibilitychange', onVisibility)
    return () => {
      loadSeq.current++
      clearInterval(timer)
      if (typeof document !== 'undefined') document.removeEventListener('visibilitychange', onVisibility)
    }
  }, [id])

  function updateIncident(updated) {
    setIncidents((prev) => prev.map((inc) => (inc.check_name === updated.check_name ? updated : inc)))
  }

  // Служебные проверки в общем порядке (checksOrder владеет им). Строки
  // `tunnel_*` отфильтрованы там же -- они уже есть на схеме и во вкладке
  // «VPN-туннели», и третий раз их здесь не показываем.
  //
  // v0.41 (спека C1): проваленные проверки -- отдельным списком над
  // спойлером, всегда на виду; в спойлере остаются только исправные. Раньше
  // сломанное пряталось в спойлере вместе с исправным, и спойлер приходилось
  // насильно раскрывать при каждой новой поломке.
  const otherChecks = orderChecks(checks ?? [])
  // Молчащий роутер: подписи проверок -- в прошедшем (MINI-02).
  const checksStale = isStale(router)
  const checkState = (c) => checkStateOf(c, { stale: checksStale })
  // Над спойлером -- только красное и жёлтое. Серое («сторож не следит»,
  // незнакомый статус) -- не поломка и остаётся внутри вместе с исправным.
  const isFailing = (c) => ['danger', 'warn'].includes(checkState(c).tone)
  const failingChecks = otherChecks.filter(isFailing)

  if (router == null) {
    return error ? (
      <div class="screen">
        <ErrorLine text={error} onRetry={loadData} />
      </div>
    ) : (
      <p class="state">Загрузка…</p>
    )
  }

  // Say it before dispatching, not after a timeout: router.status already
  // distinguishes reachability from alerting (dashboard_handler.go:780-796),
  // so a spinner that runs 90 seconds to reach the same conclusion the header
  // already states would teach the operator nothing. Keyed on offline/sleeping
  // ONLY -- `alert` means an open incident, and an incident does not imply
  // unreachability: a router can be fully reachable and mid-alert (e.g. an
  // external_reach failure) at the same time, in which case its commands
  // dispatch and answer normally. Warning "may take a while" on a router that
  // is actually sitting there answering would be the same false-confidence
  // failure this whole phase exists to avoid, just pointed the other way.
  // v0.46: плюс молчащая тревога (stale от сервера) -- staleness.js.
  const asleep = isStale(router)

  // Шапка -- главная новость экрана, и порядок её веток задан в
  // routerHeadline: молчащий роутер перебивает любое другое показание.
  // reserveOnlyAlert -- из строки списка роутеров: «всё работает, резерва
  // нет» говорим только по слову сервера (он видит политики целиком).
  const headline = routerHeadline({ router, traffic, incidents, tunnels, reserveOnlyAlert, evidence, freshness })
  const path = pathState({ traffic, incidents, tunnels, stale: headline.stale, evidence, freshness })
  // Резерв -- живые запасные звенья политики несущего (reserve_tunnel_ids от
  // бэкенда), а у старых агентов -- любой живой VPN-туннель, кроме несущего.
  // Правила -- в trafficPath.reserveLine, рядом со схемой: они обязаны
  // говорить про тот же несущий туннель, что и она.
  const backupLine = reserveLine({ traffic, tunnels, incidents, via: path.via, freshness })
  // Запасной есть, но упал -- это не «запасного нет» (v0.50, спека п. 1.3).
  // Когда шапка уже говорит о тревоге по VPN-туннелю, плитка молчит.
  const deadReserve = backupLine ? null : deadReserveLine({ traffic, tunnels, incidents, via: path.via, freshness, reserveOnlyAlert: reserveOnlyAlert ?? router.reserve_only_alert })
  const heroCovers = heroCoversReserve(deadReserve, headline.check)
  // Работающий -- поднятый интерфейс, чья проверка не провалена и по кому нет
  // тревоги. Одного «поднят» мало: на workrouter 18.09 интерфейс nl2 стоял
  // running с мёртвой удалённой стороной, и плитка писала «2 из 2».
  // Один счёт на экран: свои / работают / не проверено -- одним вызовом.
  const counts = routerTunnelCounts(inventory, tunnels, incidents, { ...freshness, enforceFreshness: clockOffsetMs != null })
  const liveCount = counts.working
  const ownTotal = counts.total
  // «Не проверено» -- ни работающий, ни упавший (unknown, v0.46).
  const uncheckedCount = counts.unchecked

  // Схема живёт внутри шапки: рисунок и вывод под ним -- одно высказывание,
  // а не картинка и подпись к ней. Холодная подсветка включается тем же
  // признаком, что и тон метки. На широком экране имя роутера уже стоит в
  // шапке основной области, и второй раз его не пишем.
  const heroBlock = (
    <Hero cold={headline.cold}>
      <StateTag tone={headline.tone}>{headline.tag}</StateTag>
      {!wide && <h1 class="screen-title" style="margin:8px 0 0">{router.nickname}</h1>}
      {/* Адрес панели awg-manager (владельцу и админу): нажатие открывает её
          во внешнем браузере. На широком экране он стоит в шапке. */}
      {!wide && <PanelLine url={panelURL} />}
      <p class="traffic-detail" style="margin-top:6px">
        <Quoted text={headline.verdict} />
      </p>
      <TrafficPath traffic={traffic} incidents={incidents} tunnels={tunnels} stale={headline.stale} evidence={evidence} freshness={freshness} />
      <EvidenceSummary evidence={evidence} />
      {/* Число туннелей -- только в плитке «VPN-туннели» ниже (спека C1):
          здесь оно повторяло плитку. Остаётся лишь оговорка про устаревшие
          показания молчащего роутера. */}
      {headline.stale && (
        <div class="hero-bar">
          <span>показания на момент последнего отчёта</span>
        </div>
      )}
      {/* Обновление не удалось, а прошлые данные есть: экран остаётся, но
          говорит, что он не свежий (MINI-04). */}
      <ErrorLine text={error ? `Не удалось обновить: ${error}` : ''} onRetry={loadData} />
    </Hero>
  )

  // Два показания, ради которых экран открывают чаще всего.
  const statsBlock = (
    <div class="stat-grid" style="margin-top:12px">
      {/* На молчащем роутере число поднятых VPN-туннелей -- это данные на момент
          последнего отчёта, а не сейчас. Показать их как текущее показание
          значило бы соврать ровно тем способом, против которого написана
          половина этого приложения: цифра выглядит достоверной именно
          потому, что она цифра. */}
      {/* Задержка -- та, что меряется ЧЕРЕЗ туннель (матрица awg-manager),
          а не ping-check роутера: у того цель достижима и мимо туннеля.
          Её нет у роутеров с awg-manager старше 2.18, и тогда плитка честно
          говорит «роутер не сказал», а не рисует ноль. */}
      <Stat
        label="задержка"
        value={path.latencyMs != null && !headline.stale ? path.latencyMs : null}
        unit="мс"
        note={
          headline.stale
            ? 'данные устарели'
            : path.latencyMs == null
              ? 'роутер не сказал'
              : path.latencyMs < 150
                ? 'быстро'
                : 'медленно'
        }
        tone={path.latencyMs != null && path.latencyMs >= 300 ? 'warn' : undefined}
      />
      <Stat
        label="VPN-туннели"
        value={headline.stale || !ownTotal ? null : liveCount}
        note={
          headline.stale
            ? 'роутер молчит — данные устарели'
            : ownTotal
              ? workingTunnelNote(liveCount, ownTotal, uncheckedCount, inventory ? 'настроенных' : 'в отчёте')
              : 'роутер не сообщил ни одного'
        }
        tone={!headline.stale && ownTotal && liveCount === 0 && uncheckedCount === 0 ? 'danger' : undefined}
      />
    </div>
  )

  // Резерв -- ответ на вопрос «а если этот VPN-туннель ляжет». Раньше его не
  // было нигде, и человек узнавал ответ в момент падения.
  const backup = backupCopy({ backupLine, carrierDown: path.tunnel === 'down', deadReserve, heroCovers })
  const backupBlock = backup && (
    <div class="card row" style="margin-top:12px">
      <div>
        <div class="row-title">
          <Quoted text={backup.title} />
        </div>
        <div class="row-note">
          <Quoted text={backup.note} />
        </div>
      </div>
      <span class={backup.tone === 'ok' ? 'dot dot-ok' : 'dot dot-warn'} />
    </div>
  )


  // Перезагрузка или обновление -- видно всем, кто открыл роутер (оператор
  // 18.09), а не только дошедшему до «Управления». Нажатие ведёт туда.
  const notice = maintenanceNotice(versions)
  const maintBlock = notice && (
    <button type="button" class={`card maint-notice maint-notice-${notice.tone}`} onClick={() => onOpenService?.()}>
      <span class="maint-notice-title">{notice.title}</span>
      {notice.note && <span class="maint-notice-note">{notice.note}</span>}
      {notice.lines.map((l) => (
        <span key={l} class="maint-notice-line">
          {l}
        </span>
      ))}
      <span class="maint-notice-go">Открыть {placeText('service')}</span>
    </button>
  )

  const primaryCheck = incidents.find((i) => i.check_name.startsWith('tunnel_'))?.check_name
  const incidentsBlock =
    incidents.length > 0 ? (
      <section class="section">
        <h2 class="section-title">Активные тревоги</h2>
        <ul class="list-reset card-stack">
          {incidents.map((inc, i) => (
            <IncidentCard
              key={inc.check_name}
              routerID={id}
              incident={inc}
              whySuppressed={inc.check_name === headline.check}
              onUpdate={updateIncident}
              asleep={asleep}
              onDone={loadData}
              onRepair={(p) => openLayer?.('repair', p)}
              openSheet={openSheet}
              tunnels={tunnels}
              primary={inc.check_name === primaryCheck}
            />
          ))}
        </ul>
      </section>
    ) : null

  const spaceCheck = (checks ?? []).find((c) => c.check_name === 'entware_space')
  const spaceLow = Boolean(isAdmin && onOpenSpace && spaceCheck && (spaceCheck.status === 'fail' || spaceCheck.details?.low === true))
  const dnsCheckList = checks ?? []
  const dnsSplitRow = dnsCheckList.find((c) => c.check_name === 'dns_split')
  const dnsBad = Boolean(
    isAdmin &&
      onOpenDNSReset &&
      (dnsCheckList.some((c) => (c.check_name === 'dns' || c.check_name === 'dns_ru' || c.check_name === 'resolver_guard') && c.status === 'fail') ||
        dnsSplitRow?.details?.hrdns_running === false ||
        dnsSplitRow?.details?.resolves === 'fail'),
  )

  const quickFixBlock =
    spaceLow || dnsBad ? (
      <div class="card card-stack" style="margin-top:12px">
        {spaceLow && (
          <button type="button" class="btn btn-ghost btn-wide" onClick={onOpenSpace}>
            Мало места на накопителе Entware — проверить и очистить
          </button>
        )}
        {dnsBad && (
          <button type="button" class="btn btn-ghost btn-wide" onClick={onOpenDNSReset}>
            Проблема с DNS — открыть эталонный DNS
          </button>
        )}
      </div>
    ) : null

  const vpnActions = (
    <nav class="router-actions" aria-label="Управление VPN">
      {onOpenRoutes && <NavCard title="Маршруты" onClick={onOpenRoutes} />}
      {onOpenReplace && <NavCard quiet title="Перевыпустить туннель" onClick={onOpenReplace} />}
      <NavCard quiet title="Туннели и резерв" onClick={() => onTab?.('tunnels')} />
    </nav>
  )

  const otherAlertBlock = otherAlert ? (
    <button type="button" class="card other-alert" onClick={() => onOpenRouter?.(otherAlert.id)}>
      {`На «${otherAlert.nickname}» тревога — открыть`}
    </button>
  ) : null

  const checkRow = (c) => {
    const st = checkState(c)
    return (
      <li key={c.check_name} class="row checks-row">
        <span class="row-title">{checkLabel(c.check_name)}</span>
        <span class={`checks-status checks-status-${st.tone}`}>
          {st.label} · {formatDateTime(c.ts)}
        </span>
      </li>
    )
  }

  // Спойлер «Проверки» ушёл (v0.52): он дублировал вкладку «Проверки». Здесь
  // остаётся только сломанное -- оно часть ответа «что не так».
  const checksBlock =
    failingChecks.length > 0 ? (
      <section class="section">
        <h2 class="section-title">Проверки не в порядке</h2>
        <ul class="card list-reset checks-failing">{failingChecks.map(checkRow)}</ul>
      </section>
    ) : null

  const operationsBlock = operations.length > 0 ? <OperationsSection operations={operations} /> : null

  if (!wide) {
    return (
      <div class="screen">
        {otherAlertBlock}
        {heroBlock}
        {incidentsBlock}
        {backupBlock}
        {vpnActions}
        {quickFixBlock}
        {maintBlock}
        {checksBlock}
        {statsBlock}
        {operationsBlock}
      </div>
    )
  }

  return (
    <div class="screen now-grid">
      <div class="now-main">
        {otherAlertBlock}
        {heroBlock}
        {backupBlock}
        {vpnActions}
        {quickFixBlock}
        {maintBlock}
        {checksBlock}
        {statsBlock}
      </div>
      <div class="now-side">
        {incidentsBlock}
        {operationsBlock}
      </div>
    </div>
  )
}
