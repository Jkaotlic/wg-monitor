import { useLayoutEffect, useRef, useState } from 'preact/hooks'
import { sendCommand } from './api.js'
import { waitCommand } from './commandWait.js'

// Групповой опрос -- это N обычных force_recheck, а не новая власть над
// флотом: каждая команда идёт по своему роутеру через тот же allowlist и
// ту же проверку доступа. Поэтому здесь нет ни своего эндпоинта, ни своих
// прав -- только цикл и честный счёт ответивших. Общий для списка роутеров
// (телефон) и сводки парка (широкий экран).
//
// Хуки на роутер завести нельзя (их число менялось бы между рендерами),
// поэтому команды идут прямо через api и складываются в одно состояние.
export function useFleetRecheck(routers) {
  const [batch, setBatch] = useState(null)
  const aliveRef = useRef(true)
  const runningRef = useRef(false)
  useLayoutEffect(
    () => () => {
      aliveRef.current = false
    },
    [],
  )

  async function recheckAll() {
    const list = routers ?? []
    if (list.length === 0 || runningRef.current) return
    runningRef.current = true
    setBatch({ total: list.length, ok: 0, failed: 0, done: 0, running: true })
    try {
      await Promise.all(
        list.map(async (r) => {
          let good = false
          try {
            const { cmd_id: id } = await sendCommand(r.id, 'force_recheck', {})
            const res = await waitCommand(r.id, id, { deadlineMs: 90_000, waitSec: 10, alive: () => aliveRef.current })
            good = res?.status === 'ok'
          } catch {
            good = false
          }
          if (!aliveRef.current) return
          setBatch((prev) => ({
            ...prev,
            ok: prev.ok + (good ? 1 : 0),
            failed: prev.failed + (good ? 0 : 1),
            done: prev.done + 1,
            running: prev.done + 1 < prev.total,
          }))
        }),
      )
    } finally {
      runningRef.current = false
    }
  }

  return { batch, recheckAll }
}
