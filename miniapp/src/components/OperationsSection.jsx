import { operationView } from '../operations.js'
import { whenText } from '../when.js'

/**
 * Список последних фоновых операций роутера для экранов статуса и событий.
 */
export function OperationsSection({ operations }) {
  if (!operations || operations.length === 0) return null

  return (
    <section class="section">
      <h2 class="section-title">Последние действия</h2>
      <ul class="card list-reset">
        {operations.map((operation) => {
          const view = operationView(operation)
          return (
            <li key={operation.operation_id} class="row checks-row">
              <span class="row-title">{view.title}</span>
              <span class={`checks-status checks-status-${view.tone}`}>{view.status}{view.at ? ` · ${whenText(view.at)}` : ''}</span>
            </li>
          )
        })}
      </ul>
    </section>
  )
}
