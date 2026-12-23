import { useEffect, useLayoutEffect, useRef, useState } from 'preact/hooks'
import { useCommand } from '../useCommand.js'
import { sheetPhase, confirmReady, initialFieldValues, fieldsReady, keptFieldValues } from '../sheet.js'
import { commandOutcomeLabel, commandRefreshesList } from '../labels.js'
import { maintenanceOutcomeLabel, commandFailText, commandDeadlineMs, commandName } from '../maintenance.js'
import { Q, Quoted } from './Q.jsx'
import { plainHyphens } from '../text.js'
import { Chip } from './Chip.jsx'

// Нижний шит -- единственное место, где приложение спрашивает "точно?" и
// показывает ход выполнения. Команду он и запускает сам: раньше это жило
// внутри кнопки, и каждая кнопка изобретала своё подтверждение заново.
//
// asleep приходит от экрана: роутер, который сейчас спит, отвечает не сразу,
// и обещать быстрый ответ было бы враньём -- поэтому и текст другой, и
// дедлайн ожидания шире.
// onBusy(locked) -- лист занят или освободился: оболочка не даёт «назад»
// Telegram закрыть его, пока ответ в пути.
export function Sheet({ sheet, asleep, onClose, onBusy }) {
  const dialogRef = useRef(null)
  const openerRef = useRef(null)
  const { busy, result, error, errorCode, sleepNote, sent, run } = useCommand(sheet.routerID)
  // Локальное действие (sheet.perform) выполняет сам бэкенд, а не роутер:
  // ходу выполнения там неоткуда взяться, поэтому фаза остаётся «спросить»,
  // а кнопка на время запроса гаснет.
  const local = typeof sheet.perform === 'function'
  const [localBusy, setLocalBusy] = useState(false)
  const [localError, setLocalError] = useState(null)
  const phase = local ? 'confirm' : sheetPhase({ busy, result, error })
  // Набранное подтверждение живёт здесь, а не в описании шита: описание --
  // это то, что задумал экран, а набранное -- то, что делает человек прямо
  // сейчас, и смешивать их значило бы переписывать намерение вводом.
  const [typed, setTyped] = useState('')
  const [query, setQuery] = useState('')
  // Поля формы (оживление агента: пароль, логин, срок). Значения -- здесь, а
  // не в описании листа: описание лежит в состоянии App, и пароль не должен
  // туда попасть. Стираются при отправке (до ответа) и при закрытии.
  const fields = local && Array.isArray(sheet.fields) ? sheet.fields : []
  const [values, setValues] = useState(() => initialFieldValues(fields))
  const ready = confirmReady(sheet, typed) && fieldsReady(sheet, values)
  // Уход листа со страницы (закрытие, смена другим листом, уход экрана) --
  // введённое стирается и здесь: ссылка на объект значений могла пережить
  // компонент в замыкании.
  const valuesRef = useRef(values)
  valuesRef.current = values
  useLayoutEffect(
    () => () => {
      const live = valuesRef.current
      for (const k of Object.keys(live ?? {})) live[k] = ''
    },
    [],
  )

  function setField(name, value) {
    setValues((prev) => ({ ...prev, [name]: value }))
  }

  // Смонтирован ли лист. Ответ локального действия может прийти, когда лист
  // уже ушёл, а на его месте открыт другой: закрыть тогда -- значит закрыть
  // чужой лист.
  const alive = useRef(true)
  useLayoutEffect(() => {
    alive.current = true
    return () => {
      alive.current = false
    }
  }, [])

  // Лист занят: команда ушла на роутер или локальное действие ждёт ответа
  // сервера (пароль root оживления уже отправлен). Закрыть его в это время --
  // оставить человека без ответа на то, что он уже сделал.
  const locked = phase === 'running' || localBusy
  const busyRef = useRef(onBusy)
  busyRef.current = onBusy
  const wasLocked = useRef(false)
  useEffect(() => {
    if (locked === wasLocked.current) return
    wasLocked.current = locked
    busyRef.current?.(locked)
  }, [locked])

  function close() {
    if (fields.length) setValues(initialFieldValues(fields))
    onClose()
  }

  function dismiss() {
    if (!locked) close()
  }

  // Свайп-закрытие за ручку шторки на телефоне. Пока команда выполняется
  // (locked), жест игнорируется; вверх работает резиновое сопротивление.
  const dragRef = useRef(null)
  const [dragY, setDragY] = useState(0)
  const [dragging, setDragging] = useState(false)

  function onGripPointerDown(e) {
    if (locked) return
    dragRef.current = { pointerId: e.pointerId, startY: e.clientY, dy: 0 }
    setDragging(true)
    e.currentTarget.setPointerCapture?.(e.pointerId)
  }

  function onGripPointerMove(e) {
    const drag = dragRef.current
    if (!drag || (e.pointerId != null && e.pointerId !== drag.pointerId)) return
    const raw = e.clientY - drag.startY
    const dy = raw >= 0 ? raw : Math.max(-16, raw * 0.18)
    drag.dy = dy
    setDragY(dy)
  }

  function onGripPointerEnd(e) {
    const drag = dragRef.current
    if (!drag || (e.pointerId != null && e.pointerId !== drag.pointerId)) return
    dragRef.current = null
    setDragging(false)
    setDragY(0)
    if (drag.dy > 72 && !locked) dismiss()
  }

  function onGripPointerCancel(e) {
    const drag = dragRef.current
    if (!drag || (e.pointerId != null && e.pointerId !== drag.pointerId)) return
    dragRef.current = null
    setDragging(false)
    setDragY(0)
  }

  // Esc -- то же, что клик по затемнению и «Отмена»: пока лист не занят,
  // закрывает, во время выполнения молчит. Tab остаётся внутри модального
  // листа, а после закрытия фокус возвращается к кнопке, которая его открыла.
  const escRef = useRef(null)
  escRef.current = dismiss
  useLayoutEffect(() => {
    openerRef.current = document.activeElement
    const dialog = dialogRef.current
    const focusable = () => [...(dialog?.querySelectorAll(
      'button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), a[href], [tabindex]:not([tabindex="-1"])',
    ) ?? [])]
    const first = focusable()[0]
    if (first) first.focus()
    else dialog?.focus()
    const onKey = (e) => {
      if (e.key === 'Escape') {
        escRef.current?.()
        return
      }
      if (e.key !== 'Tab') return
      const nodes = focusable()
      if (nodes.length === 0) {
        e.preventDefault()
        dialog?.focus()
        return
      }
      const active = document.activeElement
      const firstNode = nodes[0]
      const lastNode = nodes[nodes.length - 1]
      if (!dialog?.contains(active) || (e.shiftKey && active === firstNode)) {
        e.preventDefault()
        ;(e.shiftKey ? lastNode : firstNode).focus()
      } else if (!e.shiftKey && active === lastNode) {
        e.preventDefault()
        firstNode.focus()
      }
    }
    window.addEventListener('keydown', onKey)
    return () => {
      window.removeEventListener('keydown', onKey)
      if (openerRef.current?.isConnected) openerRef.current.focus()
    }
  }, [])

  function start(choice) {
    if (local) {
      setLocalBusy(true)
      setLocalError(null)
      const typedNow = sheet.confirmPhrase ? typed : ''
      const submitted = fields.length ? values : {}
      if (fields.length) {
        // Ссылка -- сразу на чистые значения: стирание при уходе листа не
        // должно задеть снимок, который ещё не дошёл до perform.
        const fresh = keptFieldValues(fields, values)
        valuesRef.current = fresh
        setValues(fresh)
      }
      Promise.resolve()
        // Выбор листа вариантов -- третьим аргументом; у обычного листа его нет.
        .then(() => (choice === undefined ? sheet.perform(typedNow, submitted) : sheet.perform(typedNow, submitted, choice)))
        .then((resp) => {
          if (alive.current) close()
          if (sheet.onDone) sheet.onDone(resp)
        })
        .catch((err) => {
          if (!alive.current) return
          const text = typeof sheet.errorText === 'function' ? sheet.errorText(err) : ''
          setLocalError(text || 'Не получилось. Попробуйте ещё раз.')
        })
        .finally(() => {
          if (alive.current) setLocalBusy(false)
        })
      return
    }
    // Набранное имя уходит серверу: для прошивки и перезагрузки он сверяет
    // его сам, и проверка на экране -- только пауза для человека.
    const confirm = sheet.confirmPhrase ? typed : ''
    run(sheet.action, sheet.args, { deadlineMs: commandDeadlineMs(sheet.action, asleep), confirm }).then((res) => {
      // onResult -- любой исход, для экранов, которым нужен сам ответ роутера
      // (сброс DNS: путь снимка, частичный успех). onDone -- только успех.
      if (res && sheet.onResult) sheet.onResult(res)
      if (commandRefreshesList(sheet.action, res?.status) && sheet.onDone) sheet.onDone()
    })
  }

  // Поиск по вариантам (выбор роутера при > 6): без регистра и вида дефиса.
  const needle = plainHyphens(query).trim().toLowerCase()
  const shownChoices = (sheet.choices ?? []).filter((c) => !needle || plainHyphens(String(c.label)).toLowerCase().includes(needle))

  return (
    <div class="sheet-layer">
      {/* Подложка закрывает шит только до запуска: обрывать наблюдение за
          уже ушедшей на роутер командой случайным тапом мимо -- плохая идея. */}
      <div class="sheet-scrim" aria-hidden="true" onClick={locked ? undefined : dismiss} />
      <div
        ref={dialogRef}
        class={`sheet${dragging ? ' sheet-dragging' : ''}`}
        style={dragging || dragY !== 0 ? { transform: `translateY(${dragY}px)` } : undefined}
        role="dialog"
        aria-modal="true"
        aria-labelledby="sheet-title"
        aria-describedby="sheet-body"
        tabIndex="-1"
      >
        <div
          class="sheet-grip-zone"
          aria-hidden="true"
          onPointerDown={onGripPointerDown}
          onPointerMove={onGripPointerMove}
          onPointerUp={onGripPointerEnd}
          onPointerCancel={onGripPointerCancel}
        >
          <div class="sheet-grip" />
        </div>
        {/* Заголовок и текст шита собирают экраны готовыми строками с
            именами внутри; имена ложатся в <Q> здесь, в одном месте. */}
        <p id="sheet-title" class="sheet-title">
          <Quoted text={sheet.title} />
        </p>
        <p id="sheet-body" class="sheet-body">
          <Quoted text={sheet.body} />
        </p>

        {phase === 'confirm' && (
          <>
            {asleep && !local && (
              <p class="sheet-note">Роутер сейчас не на связи. Команда подождёт его несколько минут и отменится, если он не проснётся.</p>
            )}
            {/* Локальное действие роутеру не уходит -- показывать имя команды
                нечего, и строка «команда: undefined» была бы враньём. */}
            {!local && (
              <div class="sheet-command">
                <span class="sheet-command-label">команда</span>
                <span class="sheet-command-value">{sheet.commandLabel || commandName(sheet.action)}</span>
              </div>
            )}
            {fields.length > 0 && (
              <div class="sheet-fields">
                {fields
                  .filter((f) => typeof f.showIf !== 'function' || f.showIf(values))
                  .map((f) =>
                  f.type === 'toggle' ? (
                  <div class="field sheet-toggle" key={f.name}>
                    <label class="sheet-toggle-label" for={`sheet-field-${f.name}`}>
                      <input
                        id={`sheet-field-${f.name}`}
                        type="checkbox"
                        autocomplete="off"
                        checked={values[f.name] === true}
                        onChange={(e) => setField(f.name, e.currentTarget.checked)}
                      />
                      <span>{f.label}</span>
                    </label>
                  </div>
                  ) : (
                  <div class="field" key={f.name}>
                    <label for={`sheet-field-${f.name}`}>{f.label}</label>
                    {f.type === 'select' ? (
                      <select
                        id={`sheet-field-${f.name}`}
                        value={values[f.name] ?? ''}
                        onChange={(e) => setField(f.name, e.currentTarget.value)}
                      >
                        {(f.options ?? []).map((o) => (
                          <option key={o.value} value={o.value}>{o.label}</option>
                        ))}
                      </select>
                    ) : (
                      <input
                        id={`sheet-field-${f.name}`}
                        type={f.type === 'password' ? 'password' : 'text'}
                        autocomplete={f.type === 'password' ? 'new-password' : 'off'}
                        autocapitalize="off"
                        spellcheck={false}
                        placeholder={f.placeholder ?? ''}
                        value={values[f.name] ?? ''}
                        onInput={(e) => setField(f.name, e.currentTarget.value)}
                      />
                    )}
                    {typeof f.hint === 'function' && f.hint(values) && (
                      <p class="hint sheet-field-hint">{f.hint(values)}</p>
                    )}
                  </div>
                  ),
                )}
              </div>
            )}
            {local && sheet.note && <p class="sheet-note">{sheet.note}</p>}
            {localError && <p class="state state-error">{localError}</p>}
            {sheet.confirmPhrase && (
              <div class="field sheet-confirm">
                <label for="sheet-confirm-input">
                  Наберите <Q>{sheet.confirmPhrase}</Q>, чтобы подтвердить
                </label>
                <input
                  id="sheet-confirm-input"
                  type="text"
                  autocomplete="off"
                  value={typed}
                  onInput={(e) => setTyped(e.currentTarget.value)}
                />
              </div>
            )}
            {local && sheet.choices?.length > 0 ? (
              // Лист выбора: варианты столбиком, каждый выполняется сразу.
              <div class="sheet-choices">
                {sheet.search && (
                  <input
                    class="sheet-search"
                    type="search"
                    aria-label="Найти"
                    placeholder="Найти по имени"
                    autocomplete="off"
                    autocapitalize="off"
                    spellcheck={false}
                    value={query}
                    onInput={(e) => setQuery(e.currentTarget.value)}
                  />
                )}
                {shownChoices.map((c) => (
                  <button
                    key={c.value}
                    type="button"
                    class={`btn btn-wide sheet-choice ${c.danger ? 'btn-danger' : 'btn-ghost'}${c.current ? ' sheet-choice-current' : ''}`}
                    aria-current={c.current ? 'true' : undefined}
                    disabled={localBusy || c.disabled === true}
                    onClick={() => start(c.value)}
                  >
                    <span class="sheet-choice-label">{c.label}</span>
                    {c.pill && <Chip tone={c.pill.tone}>{c.pill.text}</Chip>}
                  </button>
                ))}
                {shownChoices.length === 0 && <p class="hint">Ничего не нашлось.</p>}
                <button type="button" class="btn btn-ghost btn-wide sheet-choices-cancel" disabled={localBusy} onClick={dismiss}>
                  Отмена
                </button>
              </div>
            ) : (
              <div class="sheet-actions">
                <button type="button" class="btn btn-ghost" disabled={localBusy} onClick={dismiss}>Отмена</button>
                <button
                  type="button"
                  class={`btn ${sheet.danger ? 'btn-danger' : 'btn-primary'}`}
                  disabled={!ready || localBusy}
                  onClick={() => start()}
                >
                  {localBusy ? (sheet.busyLabel || 'Сохраняем…') : sheet.buttonLabel}
                </button>
              </div>
            )}
          </>
        )}

        {phase === 'running' && (
          <>
            <div class="sheet-running">
              <svg class="spin" viewBox="0 0 20 20" width="20" height="20" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" aria-hidden="true">
                <circle cx="10" cy="10" r="8" opacity="0.2" />
                <path d="M 10 2 a 8 8 0 0 1 8 8" />
              </svg>
              <span>выполняем на роутере…</span>
            </div>
            {sleepNote && <p class="sheet-note">{sleepNote}</p>}
          </>
        )}

        {phase === 'done' && (
          <div class="sheet-result">
            <p class={`state${result.status === 'ok' ? '' : ' state-error'}`}>
              <Quoted text={maintenanceOutcomeLabel(sheet.action, result, sheet.args) || commandOutcomeLabel(sheet.action, result)} />
            </p>
            <button type="button" class="btn btn-primary" onClick={onClose}>Закрыть</button>
          </div>
        )}

        {phase === 'error' && (
          <div class="sheet-result">
            {/* errorCode приходит только от ApiError (api.js): сервер отказал
                по коду, но для него ещё нет своей русской фразы. error там --
                `${path} failed: ${status}`, инженерный текст для сети, не для
                человека. Без кода (например таймаут ожидания) error уже несёт
                готовую русскую фразу -- её и показываем. */}
            <p class="state state-error">{commandFailText({ sent, errorCode, error })}</p>
            <button type="button" class="btn btn-primary" onClick={onClose}>Закрыть</button>
          </div>
        )}
      </div>
    </div>
  )
}

// SheetHost -- лист поверх экрана, как его ставит App.jsx. key -- номер
// экземпляра из navReducer: новый лист монтируется с чистыми полями, даже
// если прежний не закрывали.
export function SheetHost({ nav, dispatch }) {
  if (!nav?.sheet) return null
  return (
    <Sheet
      key={nav.sheetSeq ?? 0}
      sheet={nav.sheet}
      asleep={nav.sheet.asleep}
      onClose={() => dispatch({ type: 'sheet', sheet: null })}
      onBusy={(busy) => dispatch({ type: 'sheetBusy', busy })}
    />
  )
}
