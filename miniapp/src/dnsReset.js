// Сброс DNS: чистые функции экрана отдельно от вёрстки.
//
// Самое опасное действие цикла v0.31, поэтому запреты здесь важнее вёрстки:
//
//   1. Экран для роутера с агентом ниже пола версии не рисуется вовсе -- это
//      ВТОРАЯ преграда, независимая от гейта бэкенда
//      (miniappActionMinAgentVersion). Старый агент не знает dry_run и на
//      «посмотреть, что изменится» сделал бы настоящий сброс.
//   2. Кнопка сброса неактивна, пока не отработал предпросмотр.
//   3. Экран не обещает того, чего нет: снимок «до» -- файл на роутере, по
//      которому настройки возвращают руками. Кнопки «вернуть» нет, и слов о
//      ней тоже.
//   4. Постусловия читаются только из СВЕЖЕГО отчёта: пока роутер не прислал
//      новый, ответ «ждём», а не прежнее «да».

import { agentAtLeast } from './agentConfig.js'
import { compareVersions } from './agentVersionPick.js'
import { guardVerdict } from './labels.js'

export const DNS_RESET_MIN_VERSION = 'v0.31.0'
export const DNS_PLAN_MIN_VERSION = 'v0.66.10-rc4'
export const DNS_ADD_MODE = 'add_secondary_plan'
export const DNS_REPLACE_MODE = 'replace_reference_plan'

export function dnsPlansAvailable(settings) {
  if (!dnsResetAvailable(settings) || !/^v?\d+\.\d+\.\d+(?:-rc\d+)?$/.test(settings.agent_version.trim())) return false
  const comparison = compareVersions(settings.agent_version, DNS_PLAN_MIN_VERSION)
  return comparison === 0 || comparison === 1
}

const TEXTS = {
  title: 'Эталонный DNS',
  unreachable:
    'Ни один заграничный DNS-сервер эталона не ответил, поэтому ничего не изменено. Так бывает, когда у роутера нет интернета: проверьте связь и попробуйте ещё раз.',
  noProbes: 'Проверка доступности — с агента v0.57.',
  probesTitle: 'Доступность серверов эталона',
  intro:
    'Сброс настроит раздельный DNS роутера: русские зоны — Яндексу с резервом Google, остальное — Cloudflare (1.1.1.1 и 1.0.0.1). Свой DNS-сервер останется.',
  previewButton: 'Посмотреть, что изменится',
  resetButton: 'Сбросить DNS',
  previewFirst: 'Сначала посмотрите, что изменится: без этого сбросить нельзя.',
  tooOld: 'Сброс DNS появится после обновления агента на роутере.',
  adminOnly: 'DNS роутера сбрасывает админ бота.',
  confirmTail: 'Роутер заменит свои DNS-серверы эталонными и сохранит настройки.',
  waiting: 'ждём отчёта',
  checkAgain: 'Проверить ещё раз',
  manualTitle: 'Команды для ручного прогона',
  manualIntro:
    'Команды из текущего предпросмотра. Для автоматической проверки, сохранения и отката применяйте план через приложение.',
  copyButton: 'Скопировать команды',
  copied: 'Команды скопированы.',
  copyFailed: 'Не удалось скопировать — выделите текст вручную.',
}

const PLAN_ID = /^\d{1,12}-[a-f0-9]{64}$/
const SKIP_REASON = { unreachable: 'сервер не ответил', dot_limit: 'достигнут лимит DoT', protected: 'действующий DNS-сервер защищён от замены' }

export function parseDNSPlan(result, expectedMode) {
  if (result?.status !== 'ok') return null
  const plan = dnsPayload(result)?.plan
  if (!plan || plan.mode !== expectedMode || typeof plan.id !== 'string' || !PLAN_ID.test(plan.id)) return null
  if (typeof plan.profile !== 'string' || !plan.profile || !Number.isInteger(plan.valid_for_sec)
      || plan.valid_for_sec < 1 || plan.valid_for_sec > 240) return null

  const lines = (value) => Array.isArray(value) ? value.filter((line) => typeof line === 'string' && line) : []
  const skipped = Array.isArray(plan.skipped) ? plan.skipped : []
  return {
    id: plan.id, mode: plan.mode, profile: plan.profile, validFor: plan.valid_for_sec,
    keep: lines(plan.keep), remove: lines(plan.remove), add: lines(plan.add),
    skipped: skipped.filter((row) => typeof row?.line === 'string' && row.line)
      .map((row) => ({ line: row.line, reason: SKIP_REASON[row.reason] ?? 'исключено из плана' })),
    commands: typeof plan.commands === 'string' ? plan.commands : '',
  }
}

export function dnsResetScreenTexts() {
  return { ...TEXTS }
}

// Кому экран доступен: только админ бота и только агент от пола версии.
// Отказ по умолчанию: пустая, нечитаемая и предрелизная версия ЗАПРЕЩАЮТ.
export function dnsResetAvailable(settings) {
  if (!settings || settings.role !== 'admin') return false
  return agentAtLeast(settings.agent_version, DNS_RESET_MIN_VERSION)
}

export function resetEnabled({ previewed } = {}) {
  return previewed === true
}

export function dnsResetConfirmBody(routerName) {
  return `Наберите имя роутера «${routerName}», чтобы подтвердить сброс DNS. ${TEXTS.confirmTail}`
}

// parsePreview разбирает ответ агента на dry_run. Не предпросмотр -- null:
// ответ настоящего сброса за предпросмотр не выдаётся ни при каком разборе.
export function parsePreview(output) {
  const text = String(output ?? '')
  if (!text.startsWith('Предпросмотр')) return null
  const out = { remove: [], keep: [], addCount: 0, skippedCount: 0 }
  let section = ''
  for (const raw of text.split('\n')) {
    const add = /^Заменим на эталонные \((\d+)\)/.exec(raw)
    if (add) out.addCount = Number(add[1])
    // Агент урезает эталон под лимит KeenOS (8 DoT-серверов), если рядом
    // оставлен свой DNS-сервер: предпросмотр называет, что не встанет.
    const skipped = /^не поместилось.*\((\d+)\):/.exec(raw)
    if (skipped) {
      out.skippedCount = Number(skipped[1])
      section = 'skipped'
    }
    if (raw.startsWith('Уберём')) section = 'remove'
    else if (raw.startsWith('Оставим')) section = 'keep'
    else if (raw.startsWith('Заменим')) section = 'add'
    const line = /^\s+[−=+]\s+(.+)$/.exec(raw)
    if (line && (section === 'remove' || section === 'keep')) out[section].push(line[1])
  }
  return out
}

function plural(n, one, few, many) {
  const m10 = n % 10
  const m100 = n % 100
  if (m10 === 1 && m100 !== 11) return one
  if (m10 >= 2 && m10 <= 4 && (m100 < 12 || m100 > 14)) return few
  return many
}

export function previewText(p) {
  const now = p.remove.length + p.keep.length
  let text = `Сейчас на роутере ${now} ${plural(now, 'строка', 'строки', 'строк')} DNS. Заменим на эталонные: ${p.addCount}.`
  if (p.keep.length > 0) text += ' Свой DNS-сервер не тронем.'
  if (p.skippedCount > 0) {
    text += ` ${p.skippedCount} ${plural(p.skippedCount, 'строка', 'строки', 'строк')} эталона не ${p.skippedCount === 1 ? 'поместится' : 'поместятся'}: роутер держит не больше 8 DoT-серверов (DoH слоты не занимает).`
  }
  return text
}

const SNAPSHOT = /снимок «до»: (\S+)/
const SNAPSHOT_FAILED = /снимок «до» не записан/

// Момент сброса по часам роутера: агент пишет снимок «до» в
// dns-before-<unix>.txt ровно перед применением. Нет снимка -- null, и
// отсечки по времени нет (часы телефона с метками роутера не сравниваем).
export function snapshotResetAt(snapshotPath) {
  const m = /dns-before-(\d+)(?:\.(\d{9})-\d+)?\.txt$/.exec(String(snapshotPath ?? ''))
  return m ? Number(m[1]) * 1000 + Number(m[2] ?? 0) / 1_000_000 : null
}

// Момент сброса для сравнения с метками отчётов. Бэкенд зажимает метку отчёта
// до серверного времени, когда часы роутера уходят вперёд больше чем на 2
// минуты, - тогда метки проверок серверные, а снимок «до» по часам роутера, и
// строки застряли бы в «ждём отчёта». Поэтому resetAt = min(снимок, серверное
// время на момент ответа о сбросе). replyMs - часы телефона при ответе о
// сбросе; offsetMs - сдвиг сервера от телефона (serverClockOffset). Нет оценки -
// остаётся снимок.
// Бэкенд зажимает метку отчёта, только когда часы роутера впереди больше
// чем на 2 минуты; меньшее расхождение метки не меняет - они по часам роутера.
const CLAMP_AHEAD_MS = 2 * 60_000

export function serverAwareResetAt(snapshotMs, replyMs, offsetMs) {
  if (snapshotMs == null) return null
  if (typeof offsetMs !== 'number' || !Number.isFinite(replyMs)) return snapshotMs
  const estimate = replyMs + offsetMs
  return snapshotMs - estimate > CLAMP_AHEAD_MS ? estimate : snapshotMs
}

export function parseReset(result) {
  const output = String(result?.output ?? '')
  const m = SNAPSHOT.exec(output)
  return {
    status: result?.status ?? '',
    output,
    snapshot: m ? m[1] : '',
    snapshotFailed: SNAPSHOT_FAILED.test(output),
    unreachable: referenceUnreachable(result),
    overrideActive: dnsOverrideActive(result),
    detail: dnsOverrideActive(result)
      ? output.replace(/^dns_override_active:\s*/, '')
      : output.startsWith('План DNS истёк')
        ? output
        : '',
    probes: parseProbes(result),
    ...(dnsPayload(result)?.rollback ? { rollback: dnsPayload(result).rollback } : {}),
  }
}

// v0.57: агент пробует каждый сервер эталона настоящим DoT-запросом перед
// применением (и в предпросмотре). Пробы -- в Payload ответа
// (wire.DNSResetResult); агент старше v0.57 Payload не шлёт -- тогда null, и
// экран говорит «проверка доступности — с агента v0.57».
function dnsPayload(result) {
  let payload = result?.payload
  if (typeof payload === 'string') {
    try {
      payload = JSON.parse(payload)
    } catch {
      return null
    }
  }
  return payload
}

export function parseProbes(result) {
  const payload = dnsPayload(result)
  const raw = Array.isArray(payload?.probes) ? payload.probes : []
  const probes = raw
    .filter((p) => p && typeof p.server === 'string' && p.server !== '')
    .map((p) => ({ server: p.server, purpose: p.purpose === 'ru' ? 'ru' : 'foreign', ok: p.ok === true, error: typeof p.error === 'string' ? p.error : '' }))
  return probes.length > 0 ? probes : null
}

function probePurposeLabel(p) {
  if (p.purpose === 'ru') {
    const s = String(p.server ?? '')
    return s.includes('dns.google') || s === '8.8.8.8' || s === '8.8.4.4' ? 'Google, русские зоны' : 'Яндекс, русские зоны'
  }
  return 'заграничный'
}

export function probeRows(probes) {
  return (probes ?? []).map((p) => {
    const row = { key: p.server, title: `${p.server} · ${probePurposeLabel(p)}`, value: p.ok ? 'отвечает' : 'не отвечает', tone: p.ok ? 'ok' : 'danger' }
    if (!p.ok && p.error) row.detail = p.error
    return row
  })
}

// Мёртвые серверы агент в роутер не пишет (у Яндекса -- все его строки).
export function skippedServersText(probes) {
  const list = probes ?? []
  const dead = list.filter((p) => !p.ok)
  if (dead.length === 0) return ''
  const many = dead.length > 1
  let text = `${many ? 'Не отвечают и в роутер не ставятся' : 'Не отвечает и в роутер не ставится'}: ${dead.map((p) => p.server).join(', ')}.`
  if (dead.some((p) => p.purpose === 'ru')) {
    const ruProbes = list.filter((p) => p.purpose === 'ru')
    const allRUDead = ruProbes.length > 0 && ruProbes.every((p) => !p.ok)
    text += allRUDead
      ? ' Русские зоны пойдут через заграничные серверы — это работает.'
      : ' Русские зоны останутся на ответившем сервере.'
  }
  return text
}

// Отказ «не ответил ни один заграничный» (actions.DNSReferenceUnreachableCode):
// ничего не изменено.
export function referenceUnreachable(result) {
  return result?.status === 'err' && String(result.output ?? '').startsWith('reference_unreachable')
}

export function dnsOverrideActive(result) {
  return result?.status === 'err' && String(result.output ?? '').startsWith('dns_override_active:')
}

export function dnsOverrideText(result) {
  return String(result?.output ?? '').replace(/^dns_override_active:\s*/, '')
}

export function doneText(r, { additive = false } = {}) {
  if (r.unreachable) return TEXTS.unreachable
  if (r.overrideActive) return r.detail
  if (r.detail) return r.detail
  if (r.status === 'err') {
    const out = String(r.output ?? '').trim()
    if (/DoT upstream limit/i.test(out)) return 'На роутере уже заняты все 8 слотов защищённого DNS — выберите замену на эталон.'
    if (/already has different DNS settings/i.test(out)) return 'DNS не изменён: на роутере уже настроены другие серверы.'
    if (/secondary DNS probe failed/i.test(out)) return 'Резервный DNS-сервер Cloudflare (1.0.0.1) не ответил на проверку — настройки не изменены.'
    return additive
      ? 'Роутер не добавил резервный DNS: не смог прочитать свои настройки. Ничего не изменилось.'
      : 'Роутер не сбросил DNS: не смог прочитать свои настройки. Ничего не изменилось.'
  }
  const saved = r.snapshot
    ? `Прежние настройки DNS сохранены на роутере в файле ${r.snapshot} — по нему их можно вернуть руками.`
    : ''
  if (r.status === 'partial') {
    if (r.rollback === 'restored') return 'План не применён. Прежние DNS-настройки восстановлены и проверены.'
    if (r.rollback === 'restored_dns_unverified') return 'Прежние DNS-настройки восстановлены. Проверка ответа DNS не прошла.'
    if (r.rollback === 'unverified') return `Откат DNS не подтверждён. Проверьте состояние роутера.${saved ? ' ' + saved : ''}`
    return `${additive ? 'Добавление резерва прошло не целиком' : 'Сброс прошёл не целиком'}: часть команд роутер не принял.${saved ? ' ' + saved : ''}`
  }
  if (!saved) return 'Готово, но прежние настройки сохранить не удалось — вернуть их будет не по чему.'
  return `Готово. ${saved}`
}

function find(checks, name) {
  return (checks ?? []).find((c) => c.check_name === name) ?? null
}

// Свежесть -- по меткам самого роутера до и после: часы роутера и телефона
// вправе расходиться, а сравнение двух меток одного источника от этого не
// зависит.
//
// MINI-06: сверх этого проверка свежая, только если её метка позже момента
// сброса (resetAt, мс, ЧАСЫ РОУТЕРА -- см. snapshotResetAt): отчёт, пришедший
// между «до» и сбросом, отличается от прежнего, но про состояние ДО сброса.
// resetAt == null -- момента нет, остаётся только сравнение «до» и «после».
function fresh(beforeCheck, afterCheck, stamp, resetAt) {
  if (!afterCheck) return false
  if (resetAt != null) {
    const at = Date.parse(stamp(afterCheck))
    if (!Number.isFinite(at) || at <= resetAt) return false
  }
  if (!beforeCheck) return true
  return stamp(afterCheck) !== stamp(beforeCheck)
}

// postconditionRows -- три вопроса после сброса: резолвит ли роутер, остался
// ли свой DNS-сервер у сторожа, у Яндекса ли русские зоны.
export function postconditionRows({ before, after, resetAt = null }) {
  const splitStamp = (c) => c.details?.checked_at ?? c.ts
  const splitBefore = find(before, 'dns_split')
  const split = find(after, 'dns_split')
  const splitFresh = fresh(splitBefore, split, splitStamp, resetAt)

  const rows = []
  const d = split?.details ?? {}
  rows.push({
    key: 'resolves',
    title: 'Роутер отвечает на запросы имён сайтов',
    ...(!splitFresh
      ? { value: TEXTS.waiting, tone: 'muted' }
      : d.resolves === 'ok'
        ? { value: 'да', tone: 'ok' }
        : { value: 'нет', tone: 'danger' }),
  })

  const guardBefore = find(before, 'resolver_guard')
  const guard = find(after, 'resolver_guard')
  let guardRow
  // Нет строки resolver_guard в свежем отчёте -- сторож выключен. Было ли что
  // до сброса, не важно: после Fix 2 «мини-апп не показывает последнюю строку
  // остановленного сторожа» у выключенного сторожа строки просто не будет,
  // и это тот же самый «выключен», а не поломка.
  if (!guard) guardRow = { value: 'сторож выключен', tone: 'muted' }
  else if (!fresh(guardBefore, guard, (c) => c.ts, resetAt)) guardRow = { value: TEXTS.waiting, tone: 'muted' }
  else {
    // Один словарь исходов сторожа на всё приложение (guardVerdict,
    // labels.js) -- раньше idle/ready читались здесь отдельной копией
    // правила и разошлись бы с экраном диагностики при первой же правке.
    switch (guardVerdict(guard)) {
      case 'ok':
        guardRow = { value: 'да', tone: 'ok' }
        break
      case 'idle':
        guardRow = { value: 'нет — сторож его потерял', tone: 'danger' }
        break
      case 'unread':
        guardRow = { value: 'ещё не прочитал настройки', tone: 'muted' }
        break
      case 'fallback':
        guardRow = { value: 'на запасных', tone: 'warn' }
        break
      case 'leftover':
        guardRow = { value: 'запасные рядом', tone: 'warn' }
        break
      case 'down':
        guardRow = { value: 'нет', tone: 'danger' }
        break
      default:
        guardRow = { value: TEXTS.waiting, tone: 'muted' }
    }
  }
  rows.push({ key: 'guard', title: 'Свой DNS-сервер остался на месте', ...guardRow })

  const zones = Object.values(d.zones ?? {})
  const hasGoogleRU = zones.some((v) => v === 'yandex_google' || v === 'google')
  const hasYandexRU = zones.some((v) => v === 'yandex_dot' || v === 'yandex_doh' || v === 'yandex_google')
  const zonesTitle = hasGoogleRU && hasYandexRU
    ? 'Русские зоны (Яндекс и Google)'
    : hasGoogleRU
      ? 'Русские зоны у Google'
      : 'Русские зоны у Яндекса'
  let zonesRow
  if (!splitFresh) zonesRow = { value: TEXTS.waiting, tone: 'muted' }
  else if (zones.length === 0 || zones.every((v) => v === 'unknown')) zonesRow = { value: 'неизвестно по всем зонам', tone: 'warn' }
  else {
    const onRU = zones.filter((v) => v === 'yandex_dot' || v === 'yandex_google' || v === 'google').length
    zonesRow = { value: `${onRU} из ${zones.length}`, tone: onRU === zones.length ? 'ok' : 'warn' }
  }
  rows.push({ key: 'zones', title: zonesTitle, ...zonesRow })
  return rows
}
