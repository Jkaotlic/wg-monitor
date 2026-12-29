import { pathState } from '../trafficPath.js'

// Схема пути трафика: устройства → роутер → развилка.
//
// Заменяет прибор с портами DNS/EXT/HR/AWGM/AGEN. Тот рисовал внутренние
// проверки как разъёмы железки и требовал легенду под собой — если картинке
// нужна инструкция, она не работает. Эта показывает то, ради чего сервис
// существует: заблокированное идёт через туннель, остальное напрямую.
//
// Ветки живут порознь. Упавший туннель рвётся пунктиром, а прямая ветка
// остаётся целой — человек видит, что банки и госуслуги у него работают, и не
// решает, что интернет пропал целиком.
//
// v0.52: подписи -- обычный текст страницы, а не текст внутри масштабируемого
// SVG. Прежняя схема рисовалась под 342 px и сжималась вместе с карточкой: на
// 360 px «ЧЕРЕЗ VPN-ТУННЕЛЬ» выходил в 8,6 px. Теперь размер шрифта -- из шкалы
// приложения (не мельче 12 px на любой ширине), длинное имя VPN-туннеля
// переносится, а SVG рисует только развилку (линии тянутся, толщина -- нет).
const TUNNEL_CAPTION = {
  up: 'то, что заблокировано',
  down: 'не отвечает',
  unknown: 'роутер не сказал',
}

// Подпись схемы для скринридера -- словами то же состояние, что видно глазами.
// Прежняя была одна на все случаи («заблокированное идёт через VPN-туннель»)
// и вместе с role="img" прятала текст веток: упавший VPN-туннель читался как
// работающий.
export function pathLabel(s, stale) {
  const name = s.via ? `VPN-туннель «${s.via}»` : 'VPN-туннель'
  const tunnel = s.tunnel === 'down' ? `${name} не отвечает` : s.tunnel === 'unknown' ? 'про VPN-туннель роутер не сказал' : `заблокированное идёт через ${name}`
  const direct = stale ? 'прямой путь — неизвестно, роутер молчит' : 'прямой доступ отдельно не проверен'
  return `Путь трафика: ${tunnel}; ${direct}`
}

export function TrafficPath({
  traffic,
  incidents,
  tunnels,
  stale,
  evidence = null,
  freshness,
  latencyMs = null,
  freshnessLabel = '',
  freshnessWarn = false,
  tunnelNoteOverride = '',
}) {
  const s = pathState({ traffic, incidents, tunnels, stale, evidence, freshness })
  const viaLabel = s.via || 'VPN-туннель'
  const tunnelNote =
    tunnelNoteOverride && s.tunnel === 'unknown'
      ? tunnelNoteOverride
      : s.tunnel === 'up' && latencyMs != null && !stale
        ? `${latencyMs} мс · заблокированное`
        : TUNNEL_CAPTION[s.tunnel]

  return (
    <div
      class="traffic-path"
      role="group"
      aria-label={pathLabel(s, stale)}
    >
      <div class="tp-head">
        <span class="tp-head-route">
          <span class={`tp-dot${stale || s.tunnel === 'unknown' ? ' tp-dot-stale' : s.tunnel === 'down' ? ' tp-dot-bad' : ''}`} />
          <span>Устройства → Роутер</span>
        </span>
        {freshnessLabel ? (
          <span class={`tp-head-fresh tunnel-freshness${freshnessWarn ? ' tunnel-freshness-warn' : ''}${stale || s.tunnel === 'down' || s.tunnel === 'unknown' ? ' tp-head-fresh-muted' : ''}`}>
            {freshnessLabel}
          </span>
        ) : null}
      </div>

      {/* Развилка в стиле «Тактильного пульта»: верхний узел и две плавные
          кривые к карточкам веток. По живой ветке VPN-туннеля бежит мягкий
          световой импульс. */}
      <div class="tp-fork-wrap" aria-hidden="true">
        <span class={`tp-fork-dot tp-fork-node-${s.tunnel}`} />
        <svg class="tp-fork" viewBox="0 0 320 52" preserveAspectRatio="none" fill="none" aria-hidden="true">
          <path class={`tp-line tp-line-${s.tunnel}`} d="M160 11v9c0 7-8 9-16 9H92c-8 0-12 4-12 12v11" />
          {s.tunnel === 'up' && (
            <path class="tp-line tp-line-flow tp-line-flow-sig" d="M160 11v9c0 7-8 9-16 9H92c-8 0-12 4-12 12v11" />
          )}
          <path class={`tp-line tp-line-${s.direct}`} d="M160 11v9c0 7 8 9 16 9h52c8 0 12 4 12 12v11" />
        </svg>
      </div>

      <div class="tp-branches">
        <div class={`tp-branch tp-branch-${s.tunnel}`}>
          <span class="tp-kicker">{s.tunnel === 'down' ? 'VPN-ТУННЕЛЬ МОЛЧИТ' : 'ЧЕРЕЗ VPN-ТУННЕЛЬ'}</span>
          <span class="tp-title">{viaLabel}</span>
          <span class="tp-note">{tunnelNote}</span>
        </div>
        <div class={`tp-branch tp-branch-direct${stale ? ' tp-branch-stale' : ''}`}>
          <span class="tp-kicker">{stale ? 'НЕИЗВЕСТНО' : 'НАПРЯМУЮ'}</span>
          <span class="tp-title">Без VPN-туннеля</span>
          <span class="tp-note">доступность отдельно не проверена</span>
        </div>
      </div>
    </div>
  )
}
