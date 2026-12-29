import { useTunnelFreshness } from '../useTunnelFreshness.js'
import { agentReplyText, errorText } from '../errorText.js'
import { useEffect, useRef, useState } from 'preact/hooks'
import { useCommand } from '../useCommand.js'
import {
  parseRouteSnapshot,
  rememberCommandSnapshot,
  snapshotState,
  routingVerdict,
  defaultDestination,
  policyRows,
  tunnelRows,
  rulesByBind,
  defaultRouteBadge,
  tunnelRuleSummary,
  withCheckVerdict,
  policyRuleSummary,
  ruleBackendLabel,
  visibleTunnelRows,
  rebindTargets,
  promoteTargets,
  canRebindTunnel,
  OTHER_SOURCE_ID,
  otherSourceRow,
  otherSourceSummary,
  rebindSheetText,
  rebindSubtitle,
} from '../routes.js'
import { fetchRouterSettings, fetchRouterChecksWithIncidents } from '../api.js'
import { tunnelTargetLabel } from '../labels.js'
import { HeadingGroup, Section } from '../ui/Section.jsx'
import { Chip } from '../ui/Chip.jsx'
import { ListRow } from '../ui/ListRow.jsx'
import { Overlay } from '../ui/Overlay.jsx'
import { confirmSheet } from '../sheet.js'
import { deletePlanSummary, migratePlanSummary, canMigrateRule } from '../routeAdd.js'
import { normalizeSiteInput, looksLikeSite, lookupAnswer, lookupRefusal, openAnswer, NOT_A_SITE } from '../routeLookup.js'
import { Quoted } from '../ui/Q.jsx'
import { RouteAddScreen } from './RouteAddScreen.jsx'
import { HrneoBlock } from './HrneoBlock.jsx'
import './RoutesTab.css'
import { ErrorLine } from '../ui/ErrorLine.jsx'

const KIND_LABEL = { dns: 'по имени сайта', static: 'по адресу сети' }
const POLICY_ROLE_LABEL = {
  active: 'активный',
  fallback: 'резерв',
  unavailable: 'недоступен',
}

function ruleTargets(rule) {
  const targets = rule.targets ?? []
  if (targets.length === 0) return rule.name || rule.id
  const shown = targets.slice(0, 3).map((t) => t.value).join(', ')
  return targets.length > 3 ? `${shown} и ещё ${targets.length - 3}` : shown
}

// Маршруты: раскладка и управление. Привязка правил берётся из политик
// доступа роутера, поэтому тому, что показано, можно верить, а тому, что
// меняется, -- тем более: каждая правка идёт через превью от агента и
// подтверждение в шите, и каждая обратима другой кнопкой этого же экрана.
// rebindFrom -- VPN-туннель, с экрана которого пришли переносить правила:
// выбор цели открывается сам, как только есть снимок.
export function mutateBlockReason(snapshot) {
  if (!snapshot) return ''
  if (snapshot.singbox_router?.active || snapshot.singbox_router?.enabled) {
    return 'Маршрут выбирает sing-box — изменение правил на этом экране недоступно.'
  }
  if (snapshot.awgm_route?.active || snapshot.awgm_route?.enabled) {
    return 'Маршрут выбирает AWGM Route (firc) — изменение правил на этом экране недоступно.'
  }
  if (snapshot.warnings?.length) {
    return 'Снимок неполный — менять маршруты по нему нельзя.'
  }
  return ''
}

export function RoutesTab({ routerID, asleep, openSheet, rebindFrom = '', layer = 'routes', layerParams = {}, openLayer, closeLayer }) {
  const { busy, result, error, run } = useCommand(routerID)
  // Роль -- для кнопок HydraRoute Neo: запуск и остановка у владельца и админа,
  // перезапуск -- тем же кругом, что в Настройках.
  const [role, setRole] = useState('')
  const [agentVersion, setAgentVersion] = useState('')
  const [selectingSource, setSelectingSource] = useState(false)
  useEffect(() => {
    setRole('')
    setAgentVersion('')
    let alive = true
    fetchRouterSettings(routerID)
      .then((s) => {
        if (alive) {
          setRole(s?.role ?? '')
          setAgentVersion(s?.agent_version ?? '')
        }
      })
      .catch(() => {})
    return () => {
      alive = false
    }
  }, [routerID])
  const [snapshot, setSnapshot] = useState(null)
  // Проверки VPN-туннелей -- для слов в списках выбора цели: проверка главнее
  // состояния роутера (A1.1). Не загрузились -- состояние поднятых неизвестно.
  const [checks, setChecks] = useState(null)
  const [checksFailed, setChecksFailed] = useState(false)
  // Спящий роутер отвечает минутами, и дедлайн у всех команд экрана один:
  // разные сроки на соседних кнопках -- это разное поведение без причины.
  const deadline = { deadlineMs: asleep ? 6 * 60_000 : 90_000 }
  const refresh = () => run('route_status', {}, deadline)

  useEffect(() => {
    setChecks(null)
    setChecksFailed(false)
    setSnapshot(null)
    setSelectingSource(false)
    run('route_status', {}, deadline)
    // Снимок запрашивается при каждой смене роутера; перезапрос -- кнопкой.
  }, [routerID])

  useEffect(() => {
    if (result?.status !== 'ok') return
    const snap = parseRouteSnapshot(result.output)
    if (rememberCommandSnapshot(routerID, result, snap)) setSnapshot(snap)
  }, [result])

  useEffect(() => {
    let alive = true
    fetchRouterChecksWithIncidents(routerID)
      .then((ev) => {
        if (!alive) return
        setChecks(ev)
        setChecksFailed(false)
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
  }, [routerID, result])

  // Удаление идёт в два шага: сначала агент считает план и говорит, что
  // именно исчезнет, и только потом человек подтверждает. Одношаговое
  // удаление правила, которого он не видит целиком, -- это удаление вслепую.
  const plan = useCommand(routerID)
  const [pendingRule, setPendingRule] = useState(null)
  // Перенос статики в HydraRoute Neo: своя команда превью, чтобы не путать
  // её ответ с превью удаления.
  const migrate = useCommand(routerID)
  const [pendingMigrate, setPendingMigrate] = useState(null)
  const [migrateFailed, setMigrateFailed] = useState(null)
  // План удаления не пришёл (MINI-04): правило, которое можно запросить заново.
  const [planFailed, setPlanFailed] = useState(null)

  // «Куда пойдёт сайт» -- свой канал команд: ответ на вопрос не должен
  // перетирать снимок экрана, а снимок -- ответ. Ответ показывается только
  // для роутера, которого спросили: после смены роутера чужой ответ врёт.
  const site = useCommand(routerID)
  const [siteInput, setSiteInput] = useState('')
  const [siteAskedFor, setSiteAskedFor] = useState(null)
  const [siteProblem, setSiteProblem] = useState(null)
  const siteCurrent = siteAskedFor === routerID
  const siteAnswer = siteCurrent && site.result?.status === 'ok' ? lookupAnswer(site.result.output) : null
  // «Откроется ли сайт» (dns_open) -- второй вопрос про то же имя, со своим
  // каналом: ответ «куда пойдёт» и ответ «откроется ли» -- разные ответы.
  // Показывается один, последний заданный: два ответа про разные имена рядом
  // читались бы как ответ про одно.
  const opener = useCommand(routerID)
  const [openAskedFor, setOpenAskedFor] = useState(null)
  const openCurrent = openAskedFor?.routerID === routerID
  const openResult = openCurrent && opener.result ? openAnswer(opener.result, openAskedFor.domain) : null
  const siteBusy = site.busy || opener.busy

  // askSite проверяет имя одинаково для обоих вопросов. То, что сервер отобьёт,
  // не отправляется: человек сразу слышит, что не так с введённым, а не «роутер
  // не ответил». Прежние ответы -- про другое имя, поэтому они прячутся.
  const askSite = () => {
    const domain = normalizeSiteInput(siteInput)
    if (!domain || siteBusy) return null
    setSiteAskedFor(null)
    setOpenAskedFor(null)
    if (!looksLikeSite(domain)) {
      setSiteProblem(NOT_A_SITE)
      return null
    }
    setSiteProblem(null)
    return domain
  }
  const checkSite = (e) => {
    e.preventDefault()
    const domain = askSite()
    if (!domain) return
    setSiteAskedFor(routerID)
    site.run('route_lookup', { domain }, deadline)
  }
  const openSite = () => {
    const domain = askSite()
    if (!domain) return
    setOpenAskedFor({ routerID, domain })
    opener.run('dns_open', { domain }, deadline)
  }

  useEffect(() => {
    if (!pendingRule) return
    // Роутер не показал план -- говорим это и не оставляем правило «в ожидании».
    if (plan.error || (plan.result && plan.result.status !== 'ok')) {
      setPlanFailed(pendingRule)
      setPendingRule(null)
      return
    }
    if (plan.result?.status !== 'ok') return
    const summary = deletePlanSummary(parseRouteSnapshot(plan.result.output))
    setPendingRule(null)
    openSheet?.(
      confirmSheet({
        routerID,
        title: `Убрать «${summary.title}»?`,
        body: summary.lines.length
          ? `Перестанет уходить в обход: ${summary.lines.join(' · ')}`
          : 'Правило исчезнет с роутера.',
        action: 'route_delete',
        args: { kind: pendingRule.kind, route_id: pendingRule.id, preview_hash: summary.hash },
        buttonLabel: 'Убрать',
        commandLabel: 'удаление правила',
        danger: true,
        asleep,
        onDone: refresh,
      }),
    )
  }, [plan.result, plan.error])

  const planProblem = planFailed
    ? plan.error
      ? errorText(plan.error)
      : agentReplyText(plan.result, 'Роутер не показал, что исчезнет, — правило не тронуто.')
    : ''

  useEffect(() => {
    if (!pendingMigrate) return
    if (migrate.error || (migrate.result && migrate.result.status !== 'ok')) {
      setMigrateFailed({ rule: pendingMigrate, text: '' })
      setPendingMigrate(null)
      return
    }
    if (migrate.result?.status !== 'ok') return
    const summary = migratePlanSummary(parseRouteSnapshot(migrate.result.output))
    const rule = pendingMigrate
    setPendingMigrate(null)
    // Спор с другим правилом -- переносить нельзя, и причина говорится здесь,
    // а не после похода на роутер.
    if (!summary.canApply) {
      setMigrateFailed({ rule, text: `Перенести «${summary.title}» нельзя. ${summary.notes.join(' ')}` })
      return
    }
    openSheet?.(
      confirmSheet({
        routerID,
        title: `Перенести «${summary.title}» в HydraRoute Neo?`,
        body: summary.body,
        action: 'route_migrate',
        args: { route_id: rule.id, preview_hash: summary.hash },
        buttonLabel: 'Перенести',
        commandLabel: 'перенос маршрута в HydraRoute Neo',
        asleep,
        onDone: refresh,
      }),
    )
  }, [migrate.result, migrate.error])

  const migrateProblem = migrateFailed
    ? migrateFailed.text ||
      (migrate.error
        ? errorText(migrate.error)
        : agentReplyText(migrate.result, 'Роутер не показал, что получится, — маршрут не тронут.'))
    : ''

  const askMigrate = (rule) => {
    setMigrateFailed(null)
    setPendingMigrate({ id: rule.id })
    migrate.run('route_migrate_plan', { route_id: rule.id }, deadline)
  }

  const askDelete = (rule) => {
    setPlanFailed(null)
    setPendingRule({ id: rule.id, kind: rule.kind })
    plan.run('route_delete_plan', { kind: rule.kind, route_id: rule.id }, deadline)
  }

  // Перенос и смена главного начинаются с выбора цели. Цель выбирается
  // отдельным слоем навигации (routepick), а не выпадающим списком: список
  // туннелей -- это строки с состоянием, и в 44 px выпадающего меню состояние
  // не поместится. Добавление сайта -- слой routeadd (v0.52).

  const phase = snapshotState({ busy, error, result, snapshot })

  const policies = policyRows(snapshot)
  const freshnessOptions = useTunnelFreshness(checks?.clockOffsetMs)
  const shown = withCheckVerdict(snapshot, checks, { failed: checksFailed, ...freshnessOptions })
  // Заголовок говорит то же, что плашки: по снимку с вердиктом проверок.
  // Несущий -- тем же правилом, что «Роутер» и «VPN-туннели» (B1).
  const verdict = shown ? routingVerdict(shown, checks?.traffic, checks?.incidents) : null
  const rows = tunnelRows(shown)
  const tunnels = visibleTunnelRows(rows)
  const groups = rulesByBind(snapshot)
  const other = otherSourceRow(snapshot)

  // Перенос забирает ВСЁ, что ведёт в туннель, -- и правила, и политику,
  // которую он несёт (RouteRebind, route_rebind.go). Поэтому и спрашивается
  // он на строке туннеля, а не на группе правил: группа -- это привязка,
  // а переносится VPN-туннель целиком.
  const srcRow = (id) => (id === OTHER_SOURCE_ID ? other : rows.find((r) => r.id === id))

  // Описание выбора цели -- из параметров слоя и снимка: в навигации живут
  // только «что выбираем» и «от кого», функции -- здесь.
  const rebindPicker = (src) => {
    const options = rebindTargets(rows, src.id)
    return {
      title: 'Куда перенести',
      subtitle: rebindSubtitle(src),
      options: options.map((dst) => {
        // Текст -- честный: обратный перенос унесёт и правила, уже стоявшие
        // на цели, а из «Напрямую (WAN)» обратной дороги в приложении нет.
        const text = rebindSheetText(src, dst)
        return {
          id: dst.id,
          title: dst.name,
          sub: `${tunnelTargetLabel(dst)} · ${tunnelRuleSummary(dst)}`,
          pick: () =>
            confirmSheet({
              routerID,
              title: text.title,
              body: text.body,
              action: 'route_rebind',
              args: { src_tunnel_id: src.id, dst_tunnel_id: dst.id },
              buttonLabel: 'Перенести',
              commandLabel: 'перенос правил',
              asleep,
              onDone: refresh,
            }),
        }
      }),
    }
  }

  // Главным делается звено, уже стоящее в цепочке политики. Выключенный
  // туннель повысить можно, и порядок сменится, но трафик пойдёт через него
  // не раньше, чем он поднимется -- об этом экран говорит до нажатия.
  const promotePicker = (src) => {
    const targets = promoteTargets(shown, src.id)
    const ruleText = (policyName) => {
      const p = policies.find((row) => row.name === policyName)
      return p ? ` (${policyRuleSummary(p)})` : ''
    }
    return {
      title: 'Кто станет главным',
      subtitle: `Сейчас правила общего набора идут через «${src.name}»`,
      options: targets.map((t) => ({
        id: `${t.policyName}:${t.tunnelID}`,
        title: t.tunnelName,
        sub: `общий набор «${t.policyName}» · ${tunnelTargetLabel(t)}`,
        pick: () =>
          confirmSheet({
            routerID,
            title: `Сделать «${t.tunnelName}» главным?`,
            body:
              `Правила общего набора «${t.policyName}»${ruleText(t.policyName)} пойдут через «${t.tunnelName}» вместо «${src.name}». Вернуть обратно можно этой же кнопкой.` +
              (t.switchedOff
                ? ` «${t.tunnelName}» сейчас выключен: порядок сменится сразу, а трафик пойдёт через него не раньше, чем он поднимется.`
                : t.live === 'down'
                  ? ` «${t.tunnelName}» сейчас не отвечает на проверку: порядок сменится сразу, а трафик пойдёт через него, как только связь восстановится.`
                  : ''),
            action: 'route_policy_promote',
            args: {
              policy_name: t.policyName,
              tunnel_id: t.tunnelID,
              ...(Array.isArray(t.expectedChain) && t.expectedChain.length ? { expected_chain: t.expectedChain } : {}),
            },
            buttonLabel: 'Сделать главным',
            commandLabel: 'смена главного VPN-туннеля',
            asleep,
            onDone: refresh,
          }),
      })),
    }
  }

  const askRebind = (src) => {
    if (rebindTargets(rows, src.id).length === 0) return
    openLayer?.('routepick', { pick: 'rebind', from: src.id })
  }
  const askPromote = (src) => {
    if (promoteTargets(snapshot, src.id).length === 0) return
    openLayer?.('routepick', { pick: 'promote', from: src.id })
  }

  const pickSrc = layer === 'routepick' ? srcRow(layerParams.from) : null
  const picker = pickSrc ? (layerParams.pick === 'promote' ? promotePicker(pickSrc) : rebindPicker(pickSrc)) : null

  // Менять маршруты по неполной картине нельзя. Серая неактивная кнопка тут
  // не годится: она не объясняет, почему нельзя, -- поэтому кнопок просто
  // нет, а причина сказана словами ниже.
  const blockReason = mutateBlockReason(snapshot)
  const canMutate = Boolean(openSheet) && snapshot != null && !blockReason

  const transferSources = tunnels.filter((t) => canRebindTunnel(t) && rebindTargets(rows, t.id).length > 0)
  if (other && rebindTargets(rows, other.id).length > 0) transferSources.push(other)
  const transferIDs = new Set(transferSources.map((source) => source.id))

  // Пришли с экрана VPN-туннеля «перенести правила»: открыть выбор цели один
  // раз, как только снимок позволяет менять. Правила только общего набора
  // переносятся сменой главного звена -- тогда открывается она.
  // Ни переноса, ни смены главного -- сказать словами, а не молчать.
  const focused = useRef('')
  const [rebindNone, setRebindNone] = useState('')
  const [expandedGroups, setExpandedGroups] = useState({})
  useEffect(() => {
    if (!rebindFrom) {
      focused.current = ''
      return
    }
    if (focused.current === rebindFrom || !canMutate) return
    focused.current = rebindFrom
    setRebindNone('')
    const row = rows.find((r) => r.id === rebindFrom)
    if (!row) return
    const targets = rebindTargets(rows, row.id)
    if (canRebindTunnel(row) && targets.length > 0) askRebind(row)
    else if (promoteTargets(snapshot, row.id).length > 0) askPromote(row)
    else if (targets.length === 0) setRebindNone('Переносить некуда — сначала добавьте другой VPN-туннель.')
    else setRebindNone(`На «${row.name}» нет своих правил — переносить нечего.`)
  }, [snapshot, rebindFrom])

  return (
    <div class="screen">
      <div class="router-header">
        <h1 class="screen-title">Маршруты</h1>
        <button type="button" class="btn btn-ghost" disabled={busy} onClick={refresh}>
          {busy ? 'Читаю…' : 'Обновить'}
        </button>
      </div>
      <p class="router-lastseen">Что отправлено в обход, а что идёт напрямую через провайдера.</p>

      {phase === 'loading' && <p class="state">Роутер отвечает не мгновенно — читаем снимок…</p>}
      {phase === 'refreshing' && <p class="snapshot-banner snapshot-banner-progress">Обновляем маршруты. Пока показан предыдущий снимок.</p>}
      {(phase === 'stale-error' || phase === 'stale-refused') && (
        <div class="snapshot-banner snapshot-banner-error">
          <strong>Маршруты не обновились. Показан предыдущий снимок.</strong>
          <ErrorLine text={error || agentReplyText(result, 'Роутер не отдал снимок.')} busy={busy} onRetry={refresh} />
        </div>
      )}
      {phase === 'error' && <ErrorLine text={error} busy={busy} onRetry={refresh} />}
      {phase === 'refused' && (
        <p class="state state-error">{agentReplyText(result, 'Роутер не отдал снимок маршрутизации — попробуйте ещё раз через минуту.')}</p>
      )}
      {phase === 'unreadable' && (
        <p class="state state-error">Не удалось прочитать снимок маршрутов. Нажмите «Обновить», чтобы запросить его ещё раз.</p>
      )}

      {verdict && (
        <Section title="Куда идёт трафик">
          <div class="card">
            <p class="traffic-title">
              <Quoted text={verdict.title} />
            </p>
            <p class="traffic-detail">
              <Quoted text={verdict.detail} />
            </p>
            {/* Вторая половина модели оператора: в туннель уходит только
                названное, а всё остальное -- сюда. Этой строки на экране не
                было вовсе, хотя без неё раскладка отвечает на половину
                вопроса. */}
            <p class="traffic-default">
              <Quoted text={defaultDestination(snapshot).text} />
            </p>
            {verdict.partial && (
              <p class="traffic-note">
                Снимок неполный: часть данных роутер не отдал ({snapshot.warnings.join('; ')}).
              </p>
            )}
          </div>
        </Section>
      )}

      {canMutate && (
        <Section title="Действия с правилами">
          <div class="routes-actions">
            <button type="button" class="btn btn-primary" onClick={() => openLayer?.('routeadd')}>
              Добавить сайт или адрес
            </button>
            {transferSources.length > 0 && (
              <button type="button" class="btn btn-ghost" aria-expanded={selectingSource}
                aria-controls="route-transfer-sources" onClick={() => setSelectingSource(!selectingSource)}>
                Перенести правила
              </button>
            )}
          </div>
          {transferSources.length > 0 && (
            <div id="route-transfer-sources" hidden={!selectingSource}>
              <h3 class="rules-bind">Откуда перенести правила?</h3>
              <ul class="card list-reset">
                {transferSources.map((source) => (
                  <ListRow key={source.id} title={source.name} sub={rebindSubtitle(source)}
                    onClick={() => askRebind(source)} />
                ))}
              </ul>
            </div>
          )}
        </Section>
      )}

      {blockReason && openSheet && (
        <p class="admin-note">{blockReason}</p>
      )}

      {/* Вопрос «а этот сайт куда?». Только чтение, поэтому виден и без
          права менять. */}
      <Section title="Куда пойдёт сайт">
        <form class="card site-lookup" onSubmit={checkSite}>
          <div class="field">
            <label for="route-lookup-site">Сайт</label>
            <input
              id="route-lookup-site"
              type="text"
              inputmode="url"
              autocomplete="off"
              autocapitalize="off"
              spellcheck={false}
              placeholder="например, example.com"
              value={siteInput}
              onInput={(e) => {
                setSiteInput(e.currentTarget.value)
                setSiteProblem(null)
              }}
            />
          </div>
          <div class="command-actions action-row">
            <button type="submit" class="btn btn-ghost" disabled={siteBusy || !normalizeSiteInput(siteInput)}>
              {site.busy ? 'Проверяю…' : 'Проверить'}
            </button>
            <button type="button" class="btn btn-ghost" disabled={siteBusy || !normalizeSiteInput(siteInput)} onClick={openSite}>
              {opener.busy ? 'Пробую…' : 'Откроется ли'}
            </button>
          </div>
          {siteProblem && <p class="state state-error">{siteProblem}</p>}
          {siteCurrent && site.error && <p class="state state-error">{lookupRefusal(site.error, site.errorCode)}</p>}
          {siteCurrent && site.result && site.result.status !== 'ok' && (
            <p class="state state-error">{lookupRefusal(site.result.output)}</p>
          )}
          {openCurrent && opener.error && <p class="state state-error">{lookupRefusal(opener.error, opener.errorCode)}</p>}
          {openResult && (
            <div class={openResult.tone === 'ok' ? 'site-answer' : 'site-answer traffic-note'}>
              <p class="traffic-title">
                <Quoted text={openResult.title} />
              </p>
              {openResult.lines.map((line) => (
                <p key={line} class="traffic-detail">
                  {line}
                </p>
              ))}
            </div>
          )}
          {siteAnswer && (
            <div class={siteAnswer.tone === 'ok' ? 'site-answer' : 'site-answer traffic-note'}>
              <p class="traffic-title">
                <Quoted text={siteAnswer.title} />
              </p>
              {siteAnswer.lines.map((line) => (
                <p key={line} class="traffic-detail">
                  <Quoted text={line} />
                </p>
              ))}
            </div>
          )}
        </form>
      </Section>

      {groups.length > 0 && (
        <Section title="Названные сайты и адреса">
          {planProblem && <ErrorLine text={planProblem} busy={plan.busy} onRetry={() => askDelete(planFailed)} />}
          {migrateProblem && (
            <ErrorLine text={migrateProblem} busy={migrate.busy} onRetry={() => askMigrate(migrateFailed.rule)} />
          )}
          {groups.map((g) => {
            const expanded = Boolean(expandedGroups[g.bind])
            const shownRules = expanded ? g.rules : g.rules.slice(0, 20)
            return (
            <details key={g.bind} class="rules-group checks-spoiler" open={groups.length <= 3}>
              <summary class="checks-spoiler-summary">{g.label} · {g.rules.length}</summary>
              <ul class="card list-reset">
                {shownRules.map((r) => (
                  <li key={r.id} class="row tunnel-row">
                    <span class="row-title rules-target">{ruleTargets(r)}</span>
                    {canMutate && !r.read_only && (
                      <button
                        type="button"
                        class="btn btn-ghost btn-row"
                        disabled={plan.busy}
                        onClick={() => askDelete(r)}
                      >
                        Убрать
                      </button>
                    )}
                    {canMutate && canMigrateRule(r, snapshot, agentVersion) && (
                      <button
                        type="button"
                        class="btn btn-ghost btn-row"
                        disabled={migrate.busy}
                        onClick={() => askMigrate(r)}
                      >
                        В HydraRoute
                      </button>
                    )}
                    <span class="tunnel-sub">
                      {KIND_LABEL[r.kind] ?? r.kind}
                      {r.backend ? ` · ${ruleBackendLabel(r.backend)}` : ''}
                      {r.enabled === false ? ' · выключено' : ''}
                      {r.read_only ? ' · управление в HRWeb' : ''}
                    </span>
                  </li>
                ))}
              </ul>
              {g.rules.length > 20 && (
                <button
                  type="button"
                  class="btn btn-ghost"
                  style="margin-top:6px"
                  onClick={() => setExpandedGroups((prev) => ({ ...prev, [g.bind]: !prev[g.bind] }))}
                >
                  {expanded ? 'Свернуть список' : `Показать все (${g.rules.length})`}
                </button>
              )}
            </details>
            )
          })}
        </Section>
      )}

      {snapshot && (
        <Section title="Распределение по туннелям">
          {rebindNone && (
            <p class="state routes-rebind-none" role="status">
              <Quoted text={rebindNone} />
            </p>
          )}
          {tunnels.length || other ? (
            <ul class="card list-reset">
              {tunnels.map((t) => {
                const badge = defaultRouteBadge(t)
                const canRebind = canMutate && transferIDs.has(t.id)
                const canPromote = canMutate && promoteTargets(snapshot, t.id).length > 0
                return (
                  <li key={t.id} class="row tunnel-row">
                    <span class="tunnel-name">
                      <span class="row-title">{t.name}</span>
                      {t.name !== t.id && <span class="tunnel-id">{t.id}</span>}
                    </span>
                    {badge && <Chip tone={badge.tone}>{badge.text}</Chip>}
                    <span class="tunnel-sub">{tunnelRuleSummary(t)}</span>
                    {(canRebind || canPromote) && (
                      <span class="row-actions action-row">
                        {canRebind && (
                          <button type="button" class="btn btn-ghost btn-row" onClick={() => askRebind(t)}>
                            Перенести всё
                          </button>
                        )}
                        {canPromote && (
                          <button type="button" class="btn btn-ghost btn-row" onClick={() => askPromote(t)}>
                            Сделать главным
                          </button>
                        )}
                      </span>
                    )}
                  </li>
                )
              })}
              {other && (
                <li key={OTHER_SOURCE_ID} class="row tunnel-row routes-other">
                  <span class="tunnel-name">
                    <span class="row-title">{other.name}</span>
                  </span>
                  <span class="tunnel-sub">{otherSourceSummary(other)}</span>
                  {canMutate && transferIDs.has(OTHER_SOURCE_ID) && (
                    <span class="row-actions action-row">
                      <button type="button" class="btn btn-ghost btn-row" onClick={() => askRebind(other)}>
                        Перенести всё
                      </button>
                    </span>
                  )}
                </li>
              )}
            </ul>
          ) : (
            <div class="card">
              <p class="traffic-detail">Роутер не сообщил ни одного VPN-туннеля.</p>
            </div>
          )}
        </Section>
      )}

      <details class="checks-spoiler routes-details" open>
        <summary class="checks-spoiler-summary">
          <h2 class="section-title">Порядок подхвата и HydraRoute Neo</h2>
        </summary>
        {policies.length > 0 && (
          <section>
            <h3 class="rules-bind">Порядок подхвата</h3>
            <ul class="card list-reset">
              {policies.map((p) => (
                <li key={p.name} class="row tunnel-row">
                  <span class="row-title">
                    {p.name}
                    {p.egress ? <span class="policy-egress">{p.egress}</span> : null}
                  </span>
                  <span class="tunnel-sub">{policyRuleSummary(p)}</span>
                  {p.chain.length > 0 ? (
                    <ol class="policy-chain list-reset">
                      {p.chain.map((i, idx) => (
                        <li key={i.bind} class={`policy-link policy-link-${i.role}`}>
                          <span class="policy-link-order">{idx + 1}</span>
                          <span class="policy-link-name">{i.label}</span>
                          <span class="policy-link-role">{POLICY_ROLE_LABEL[i.role] ?? i.role}</span>
                        </li>
                      ))}
                    </ol>
                  ) : (
                    <p class="policy-chain-empty">привязки нет</p>
                  )}
                </li>
              ))}
            </ul>
            <p class="admin-note">
              Первый работающий VPN-туннель в списке и несёт трафик, остальные ждут как резерв.
            </p>
          </section>
        )}

        <HeadingGroup>
          {(snapshot?.awgm_route?.active || snapshot?.awgm_route?.enabled) ? (
            <div class="card card-rows" style="margin-top:12px">
              <p class="traffic-title">AWGM Route (firc)</p>
              <p class="traffic-detail">
                {[
                  snapshot.awgm_route.active ? 'активен' : 'включён, но не активен',
                  snapshot.awgm_route.mode ? `режим: ${snapshot.awgm_route.mode}` : '',
                  snapshot.awgm_route.version ? `версия: ${snapshot.awgm_route.version}` : '',
                  Number.isFinite(snapshot.awgm_route.rule_count) ? `правил: ${snapshot.awgm_route.rule_count}` : '',
                ].filter(Boolean).join(' · ')}
              </p>
            </div>
          ) : (snapshot?.singbox_router?.active || snapshot?.singbox_router?.enabled) ? null : (
            <HrneoBlock routerID={routerID} asleep={asleep} snapshot={snapshot} role={role} openSheet={openSheet} onChanged={refresh} />
          )}
        </HeadingGroup>
      </details>

      {/* Выбор цели -- свой слой поверх экрана. Подтверждение он не заменяет:
          выбранное едет в тот же шит, что и всё остальное. */}
      {picker && (
        <Overlay title={picker.title} backLabel="Маршруты" onBack={closeLayer}>
          <div class="screen">
            <p class="router-lastseen">
              <Quoted text={picker.subtitle} />
            </p>
            <ul class="card list-reset">
              {picker.options.map((o) => (
                <ListRow
                  key={o.id}
                  title={o.title}
                  sub={o.sub}
                  onClick={() => {
                    closeLayer?.()
                    openSheet(o.pick())
                  }}
                />
              ))}
            </ul>
          </div>
        </Overlay>
      )}

      {layer === 'routeadd' && (
        <RouteAddScreen
          routerID={routerID}
          asleep={asleep}
          snapshot={shown}
          agentVersion={agentVersion}
          openSheet={openSheet}
          onClose={closeLayer}
          onApplied={refresh}
        />
      )}
    </div>
  )
}
