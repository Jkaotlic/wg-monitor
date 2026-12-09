import { useEffect, useLayoutEffect, useRef, useState } from 'preact/hooks'
import { issueVPNConfig, issueAwg3ToRouter, sendVPNConf } from '../api.js'
import { waitCommand, firstAgentLine } from '../commandWait.js'
import { localSheet } from '../sheet.js'
import { agentReplyText } from '../errorText.js'
import {
  CABINET_TEXTS,
  issueExplain,
  issueArgs,
  issueFailure,
  sendConfSheetText,
  sendConfErrorText,
  SEND_CONF_DONE,
} from '../cabinetKeys.js'
import { Section } from '../ui/Section.jsx'
import { DataRow } from '../ui/DataRow.jsx'
import { Quoted } from '../ui/Q.jsx'

// «Что произойдёт»: выпуск выбранного варианта и импорт на роутер. Конфиг
// скачивает сервер и сам кладёт его в команду агенту -- через приложение он
// не проходит. «Прислать .conf в личку» (админ и владелец) -- файл
// отправляет бот лично нажавшему; на листе сказано, что в файле приватный ключ.
export function CabinetIssue({ routerID, asleep, pending, perms, openSheet, onIssued, onBusy, onBackToList }) {
  const [phase, setPhase] = useState('idle')
  // Выпуск не удался: кнопка повтора говорит «попробовать», а не «выпустить ещё».
  const [failed, setFailed] = useState(false)
  const [pollLost, setPollLost] = useState(false)
  const [outcome, setOutcome] = useState('')
  const [offerRevoke, setOfferRevoke] = useState(false)
  const [sendNotice, setSendNotice] = useState('')
  const alive = useRef(true)
  useLayoutEffect(
    () => () => {
      alive.current = false
    },
    [],
  )
  // Экран кабинета гасит «назад», пока выпуск идёт; при размонтировании отпускаем «pin».
  useEffect(() => {
    onBusy?.(phase === 'running')
  }, [phase])
  useEffect(() => () => onBusy?.(false), [])

  async function issue() {
    setPhase('running')
    setOutcome('')
    setFailed(false)
    setPollLost(false)
    setOfferRevoke(false)
    setSendNotice('')
    const args = issueArgs(pending)
    let queued = false
    try {
      const { cmd_id: id, tunnel_name: name } =
        pending.provider === 'awg3panel'
          ? await issueAwg3ToRouter(routerID, args.instanceID, args.option)
          : await issueVPNConfig(routerID, args.provider, args.option, args.instanceID)
      queued = true
      const res = await waitCommand(routerID, id, {
        deadlineMs: asleep ? 6 * 60_000 : 90_000,
        waitSec: 10,
        alive: () => alive.current,
      })
      if (!alive.current) return
      if (res) {
        setPhase('done')
        // partial: туннель заведён, но не в политике HydraRoute. Это не
        // отказ -- повторный выпуск потратил бы ещё один конфиг.
        const imported = res.status === 'ok' || res.status === 'partial'
        setOutcome(
          res.status === 'ok'
            ? `Конфиг выпущен и импортирован как «${name}». Он появится в списке VPN-туннелей.`
            : res.status === 'partial'
              ? firstAgentLine(res.output) || `Конфиг импортирован как «${name}», но в правила HydraRoute Neo сам не встал — проверьте «Маршруты».`
              : agentReplyText(res, 'Роутер не принял конфиг — попробуйте ещё раз через минуту.'),
        )
        if (imported) onIssued?.()
        else setFailed(true)
        return
      }
      setPhase('done')
      setPollLost(true)
      setOutcome('Конфиг выпущен, но роутер пока не подтвердил импорт. Откройте вкладку «Туннели» позже.')
    } catch (err) {
      if (!alive.current) return
      if (queued) {
        setPhase('done')
        setPollLost(true)
        setOutcome('Конфиг выпущен, но ответ о проверке потерялся — загляните во вкладку «Туннели» позже.')
        return
      }
      const failure = issueFailure(err, perms, pending.provider)
      setPhase('done')
      setFailed(true)
      setOutcome(failure.text)
      setOfferRevoke(failure.offerRevoke)
    }
  }

  function sendConf() {
    const text = sendConfSheetText(pending)
    const args = issueArgs(pending)
    openSheet(
      localSheet({
        title: text.title,
        body: text.body,
        note: text.note,
        buttonLabel: 'Прислать',
        busyLabel: 'Отправляем…',
        errorText: sendConfErrorText,
        perform: () => sendVPNConf(routerID, { provider: args.provider, option: args.option, instanceID: args.instanceID }),
        onDone: () => {
          if (alive.current) setSendNotice(SEND_CONF_DONE)
        },
      }),
    )
  }

  const own = pending.provider === 'selfhosted' || pending.provider === 'awg3panel'

  return (
    <Section title="Что произойдёт">
      <div class="card card-rows">
        <DataRow title="Откуда" code={own ? undefined : pending.provider} value={pending.title} />
        <DataRow title="Выпускаем" code={own ? undefined : pending.option.id} value={pending.option.label} />
        <p class="card-foot">
          <Quoted text={issueExplain(pending)} />
        </p>
      </div>
      {phase === 'running' && <p class="state">{CABINET_TEXTS.issueRunning}</p>}
      {phase === 'done' && (
        <p class={`state cabinet-outcome${failed || offerRevoke ? ' state-error' : ''}`} role={failed || offerRevoke ? 'alert' : 'status'}>
          <Quoted text={outcome} />
        </p>
      )}
      {phase === 'done' && offerRevoke && (
        <button type="button" class="btn btn-ghost btn-wide" onClick={onBackToList}>
          {CABINET_TEXTS.backToList}
        </button>
      )}
      {phase !== 'running' && !pollLost && (
        <button type="button" class="btn btn-primary btn-wide" onClick={issue}>
          {phase !== 'done' ? 'Выпустить и положить на роутер' : failed ? 'Попробовать ещё раз' : 'Выпустить ещё раз'}
        </button>
      )}
      {perms.sendConf && pending.provider !== 'awg3panel' && phase !== 'running' && (
        <button type="button" class="btn btn-ghost btn-wide cabinet-send" onClick={sendConf}>
          Прислать .conf в личку
        </button>
      )}
      {sendNotice && (
        <p class="hint cabinet-notice" role="status">
          {sendNotice}
        </p>
      )}
    </Section>
  )
}
