import { useLayoutEffect, useRef, useState } from 'preact/hooks'
import { barLabel } from '../nav.js'
import { GearIcon } from './GearIcon.jsx'

// Нижняя навигация (v0.52): четыре вкладки по задаче человека -- «Роутер»,
// «VPN-туннели», «Проверки», «Настройки»; админу первой добавляется «Парк».
// Списка роутеров в панели нет: выбор роутера -- в шапке или полосе.
// Значки вкладок -- общие с колонкой широкой раскладки (Sidebar).
export const TAB_ICONS = {
  park: (
    <svg viewBox="0 0 22 22" width="20" height="20" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
      <rect x="2.5" y="3" width="7" height="7" rx="1.6" />
      <rect x="12.5" y="3" width="7" height="7" rx="1.6" />
      <rect x="2.5" y="12" width="7" height="7" rx="1.6" />
      <rect x="12.5" y="12" width="7" height="7" rx="1.6" />
    </svg>
  ),
  tunnels: (
    <svg viewBox="0 0 22 22" width="20" height="20" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
      <rect x="2.5" y="7" width="17" height="9" rx="2.5" />
      <path d="M 6 11.5 h 0.01 M 9.5 11.5 h 0.01 M 13 11.5 h 0.01" />
      <path d="M 6 7 L 4 3.5 M 16 7 L 18 3.5" />
    </svg>
  ),
  routes: (
    <svg viewBox="0 0 22 22" width="20" height="20" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
      <path d="M 3 5.5 h 6 c 3 0 3 11 6 11 h 4" />
      <path d="M 3 16.5 h 5" />
      <path d="M 16 13.5 L 19 16.5 L 16 19.5" />
    </svg>
  ),
  dns: (
    <svg viewBox="0 0 22 22" width="20" height="20" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
      <circle cx="11" cy="11" r="8" />
      <path d="M 3.5 11 h 15 M 11 3 a 11 11 0 0 1 0 16 M 11 3 a 11 11 0 0 0 0 16" />
    </svg>
  ),
  manage: <GearIcon size={20} />,
}

export function TabBar({ tab, onTab, tabs }) {
  const navRef = useRef(null)
  const [indicator, setIndicator] = useState({ left: 0, width: 0, visible: false })

  useLayoutEffect(() => {
    const nav = navRef.current
    if (!nav) return undefined
    let alive = true
    const measure = () => {
      if (!alive) return
      const active = nav.querySelector('.tabbar-item-active')
      if (!active || active.offsetWidth === 0) {
        setIndicator((prev) => (prev.visible ? { ...prev, visible: false } : prev))
        return
      }
      setIndicator({ left: active.offsetLeft, width: active.offsetWidth, visible: true })
    }
    measure()
    const ro = typeof ResizeObserver === 'function' ? new ResizeObserver(measure) : null
    ro?.observe(nav)
    const activeEl = nav.querySelector('.tabbar-item-active')
    if (activeEl) ro?.observe(activeEl)
    if (typeof document !== 'undefined' && document.fonts?.ready) {
      document.fonts.ready.then(measure).catch(() => {})
    }
    window.addEventListener('resize', measure)
    return () => {
      alive = false
      ro?.disconnect()
      window.removeEventListener('resize', measure)
    }
  }, [tab, tabs.join(',')])

  return (
    <nav ref={navRef} class="tabbar" aria-label="Навигация">
      <span
        class="tabbar-indicator"
        aria-hidden="true"
        style={{
          transform: `translateX(${indicator.left}px)`,
          width: `${indicator.width}px`,
          opacity: indicator.visible ? 1 : 0,
        }}
      />
      {tabs.map((key) => (
        <button
          key={key}
          type="button"
          class={`tabbar-item${key === tab ? ' tabbar-item-active' : ''}`}
          aria-current={key === tab ? 'page' : undefined}
          onClick={() => onTab(key)}
        >
          {TAB_ICONS[key]}
          {barLabel(key)}
        </button>
      ))}
    </nav>
  )
}
