import { toChildArray } from 'preact'
import { HeadingGroup } from './Section.jsx'

// Открытый раздел вкладки «Настройки»: все настройки и действия видны сразу
// без свёрнутых аккордеонов; пустой по правам роли раздел не рисуется.
export function ManageGroup({ id, title, note, noteTone, children }) {
  if (toChildArray(children).length === 0) return null
  return (
    <div id={id} class="settings-panel manage-group">
      <div class="status-strip-head" style="margin-bottom:8px">
        <h2 class="manage-group-title">{title}</h2>
        {note && (
          <span class={`fold-note${noteTone ? ` fold-note-${noteTone}` : ''}`}>
            {note}
          </span>
        )}
      </div>
      <HeadingGroup>{children}</HeadingGroup>
    </div>
  )
}
