import { TunnelsTab } from './TunnelsTab.jsx'
import { RoutesTab } from './RoutesTab.jsx'
import { DNSTab } from './DNSTab.jsx'
import { lazy } from 'preact/compat'
import { LazyScreen } from '../ui/LazyScreen.jsx'
import { PARK_TAB, TAB_LAYERS, layerFamily } from '../nav.js'
import { routerContext } from './OverlayHost.jsx'
import { routerPickMode, otherAlertRouter } from '../routerPick.js'

const ManageTab = lazy(() => import('./ManageTab.jsx').then((m) => ({ default: m.ManageTab })))
const ParkTab = lazy(() => import('./ParkTab.jsx').then((m) => ({ default: m.ParkTab })))

export function TabBody({ nav, dispatch, routers, isAdmin }) {
  // «Парк» от роутера не зависит: открывается и без него (админу).
  if (nav.tab === PARK_TAB && isAdmin) {
    return <LazyScreen key={PARK_TAB}>
      <ParkTab
        routers={routers}
        onPick={(id) => dispatch({ type: 'router', id })}
        openSheet={(sheet) => dispatch({ type: 'sheet', sheet })}
        openLayer={(overlay, extra = {}) => dispatch({ type: 'overlay', overlay, params: { ...extra, returnTo: PARK_TAB } })}
        onOpenConnection={(id) => {
          dispatch({ type: 'router', id })
          dispatch({ type: 'overlay', overlay: 'agentconn', params: { returnTo: PARK_TAB } })
        }}
      />
    </LazyScreen>
  }
  if (nav.routerID == null) return <p class="state">Выберите роутер в списке.</p>
  const { current, asleep } = routerContext(routers, nav.routerID)
  const openSheet = (sheet) => dispatch({ type: 'sheet', sheet })
  const openRebind = (tunnelID) =>
    dispatch({ type: 'overlay', overlay: 'routes', params: { rebindFrom: tunnelID, returnTo: 'tunnel', returnParams: { tunnelID } } })
  // key -- номер роутера: переход A→B пересоздаёт вкладку.
  const key = nav.routerID
  const ownedLayer = TAB_LAYERS[nav.overlay] === nav.tab ? nav.overlay : null
  const strip = routerPickMode({ count: routers.length, isAdmin: Boolean(isAdmin) }) === 'strip'

  switch (nav.tab) {
    case 'tunnels':
    default:
      return (
        <TunnelsTab
          key={key}
          routerID={nav.routerID}
          panelURL={current?.panel_url}
          reserveOnlyAlert={current?.reserve_only_alert}
          otherAlert={strip ? otherAlertRouter(routers, nav.routerID) : null}
          onOpenRouter={(id) => dispatch({ type: 'router', id })}
          asleep={asleep}
          isAdmin={Boolean(isAdmin)}
          layer={ownedLayer}
          layerParams={nav.overlayParams ?? {}}
          openLayer={(overlay, params) => dispatch({ type: 'overlay', overlay, params })}
          closeLayer={() => dispatch({ type: 'back' })}
          onOpenRoutes={() => dispatch({ type: 'tab', tab: 'routes' })}
          onOpenDNS={() => dispatch({ type: 'tab', tab: 'dns' })}
          onOpenService={() => dispatch({ type: 'manage', section: 'service' })}
          onOpenSpace={() => dispatch({ type: 'overlay', overlay: 'space', params: { returnTo: 'tunnels' } })}
          onOpenRebind={openRebind}
          cabinetOpen={layerFamily(nav.overlay) === 'cabinet'}
          routesOpen={nav.tab === 'routes'}
          repairOpen={nav.overlay === 'repair'}
          openSheet={openSheet}
        />
      )
    case 'routes':
      return (
        <RoutesTab
          key={key}
          routerID={nav.routerID}
          asleep={asleep}
          openSheet={openSheet}
          rebindFrom={nav.overlayParams?.rebindFrom ?? ''}
          layer={ownedLayer ?? 'routes'}
          layerParams={nav.overlayParams ?? {}}
          openLayer={(overlay, p) => dispatch({ type: 'overlay', overlay, params: p })}
          closeLayer={() => dispatch({ type: 'back' })}
        />
      )
    case 'dns':
      return (
        <DNSTab
          key={key}
          routerID={nav.routerID}
          routerName={current?.nickname}
          asleep={asleep}
          isAdmin={Boolean(isAdmin)}
          openSheet={openSheet}
          onOpenSites={() => dispatch({ type: 'tab', tab: 'routes' })}
        />
      )
    case 'manage':
      return <LazyScreen key={`manage:${key}`}>
        <ManageTab
          key={key}
          routerID={nav.routerID}
          routerName={current?.nickname}
          isAdmin={isAdmin}
          focusGroup={nav.manageFocus ?? null}
          focusNonce={nav.manageFocusSeq ?? 0}
          asleep={asleep}
          openSheet={openSheet}
          openLayer={(overlay, extra = {}) => dispatch({ type: 'overlay', overlay, params: { ...extra, returnTo: 'manage' } })}
          onOpenDiag={(view = 'now') => dispatch({ type: 'tab', tab: view === 'history' ? 'events' : 'diag' })}
          onOpenAgentConfig={() => dispatch({ type: 'overlay', overlay: 'agentcfg' })}
          onOpenAgentConnection={() => dispatch({ type: 'overlay', overlay: 'agentconn' })}
          onOpenDNSReset={() => dispatch({ type: 'tab', tab: 'dns' })}
          onOpenPackages={() => dispatch({ type: 'overlay', overlay: 'packages' })}
          onOpenPorthop={() => dispatch({ type: 'overlay', overlay: 'porthop' })}
          onOpenSpace={() => dispatch({ type: 'overlay', overlay: 'space' })}
        />
      </LazyScreen>
  }
}
