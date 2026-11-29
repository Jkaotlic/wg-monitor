// Вкладки внутри экрана («Откуда взять конфиг»: Amnezia · HideMy · Свой сервер). Не путать
// с TabBar -- нижней навигацией приложения: там место, здесь -- вид данных
// одного экрана, и в адрес выбор не пишется.
export function SegmentTabs({ label, tabs = [], value, onChange }) {
  function onKeyDown(e, idx) {
    if (e.key !== 'ArrowRight' && e.key !== 'ArrowLeft') return
    if (tabs.length < 2) return
    e.preventDefault()
    const nextIdx = (idx + (e.key === 'ArrowRight' ? 1 : -1) + tabs.length) % tabs.length
    onChange(tabs[nextIdx].id)
    const buttons = e.currentTarget.parentElement?.querySelectorAll('[role="tab"]')
    buttons?.[nextIdx]?.focus()
  }

  return (
    <div class="segment-tabs" role="tablist" aria-label={label}>
      {tabs.map((t, idx) => {
        const on = t.id === value
        return (
          <button
            key={t.id}
            type="button"
            role="tab"
            tabIndex={on ? 0 : -1}
            aria-selected={on ? 'true' : 'false'}
            class={`segment-tab${on ? ' segment-tab-on' : ''}`}
            onKeyDown={(e) => onKeyDown(e, idx)}
            onClick={() => onChange(t.id)}
          >
            {t.title}
          </button>
        )
      })}
    </div>
  )
}
