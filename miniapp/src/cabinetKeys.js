// Кабинеты роутера: вкладки, ключи Amnezia Premium и коды HideMy.name, права,
// тексты листов и отказов. Секрет здесь не хранится: значение поля живёт в
// Sheet.jsx, а сюда приходит снимок -- только чтобы собрать тело запроса.
import { awg3IssueErrorText } from './awg3Panel.js'
import { isRussianText, OFFLINE_ERROR_TEXT, SESSION_TEXT } from './errorText.js'

export const CABINET_KINDS = ['amnezia', 'hidemy']

// Провайдер в /vpn и /vpn/issue назван иначе, чем кабинет в /cabinets
// (hidemyname против hidemy): так сложилось раньше, и переименование
// сломало бы уже открытые у людей приложения.
export const VPN_PROVIDER = { amnezia: 'amnezia', hidemy: 'hidemyname', selfhosted: 'selfhosted' }

export function cabinetTabs(cabinets, awg3Panels = [], { awg3Failed = false } = {}) {
  const tabs = [
    { id: 'amnezia', title: 'Amnezia' },
    { id: 'hidemy', title: 'HideMy' },
  ]
  // Свой сервер -- только админу, и решает это сервер: available приходит
  // true только ему. Любое другое значение -- вкладки нет.
  if (cabinets?.selfhosted?.available === true) tabs.push({ id: 'selfhosted', title: 'Свой сервер' })
  // Панель VPN-сервера -- тем, кому сервер её отдал (админ или допущенный);
  // список не загрузился -- вкладка с повтором, а не тишина (хвост v0.51).
  if ((awg3Panels ?? []).length > 0 || awg3Failed) tabs.push({ id: 'awg3', title: 'Панель VPN-сервера' })
  return tabs
}

export function pickTab(tabs, want) {
  return (tabs ?? []).some((t) => t.id === want) ? want : tabs?.[0]?.id ?? 'amnezia'
}

const FULL = new Set(['admin', 'owner'])
const MANAGE = new Set(['admin', 'owner', 'operator'])

// Права (v0.52, спека §7): смотреть, добавить, выбрать активный, отозвать
// страну, прислать .conf -- все трое; удалить ключ -- админ и владелец.
// admin -- какие тексты ошибок панели показывать (задача 16). Граница
// доступа -- сервер; здесь только то, какие кнопки рисовать.
export function cabinetPerms(role) {
  const any = MANAGE.has(role)
  return { manage: any, remove: FULL.has(role), revoke: any, sendConf: any, admin: role === 'admin' }
}

const KIND = {
  amnezia: {
    noun: 'ключ',
    listKey: 'keys',
    sectionTitle: 'Ключи кабинета',
    addButton: 'Добавить ключ',
    addTitle: 'Добавить ключ Amnezia Premium',
    addBody: 'Скопируйте ключ Amnezia Premium (строка начинается с vpn://) и вставьте сюда. Сервер проверит его входом в аккаунт Amnezia и сохранит только при успехе.',
    fieldLabel: 'Ключ vpn://',
    placeholder: 'vpn://…',
    empty: 'Ключ кабинета Amnezia Premium ещё не добавлен. Добавьте его — и здесь появятся страны, которые можно выпустить.',
  },
  hidemy: {
    noun: 'код',
    listKey: 'codes',
    sectionTitle: 'Коды доступа',
    addButton: 'Добавить код',
    addTitle: 'Добавить код HideMy.name',
    addBody: 'Вставьте код доступа HideMy.name. Сервер проверит его запросом списка серверов и сохранит только при успехе.',
    fieldLabel: 'Код доступа',
    placeholder: '',
    empty: 'Код доступа HideMy.name ещё не добавлен. Добавьте его — и здесь появятся серверы, которые можно выпустить.',
  },
}

export function kindText(kind) {
  return KIND[kind]
}

function capital(s) {
  return s ? s[0].toUpperCase() + s.slice(1) : s
}

// Маска -- последние знаки секрета. Сервер может прислать их голыми или со
// своими звёздочками; показываем одинаково: «…a1b2».
export function maskText(mask) {
  const tail = String(mask ?? '').replace(/^[\s*•.…]+/, '')
  return tail ? `…${tail}` : ''
}

export function secretRows(cabinets, kind) {
  const k = KIND[kind]
  const list = k ? cabinets?.[kind]?.[k.listKey] : null
  const rows = (Array.isArray(list) ? list : []).map((item) => {
    const mask = maskText(item?.mask)
    return {
      id: String(item?.id ?? ''),
      title: item?.label || `${capital(k.noun)} без подписи`,
      sub: [mask ? `${k.noun} ${mask}` : '', item?.active === true ? 'активный' : ''].filter(Boolean).join(' · '),
      active: item?.active === true,
    }
  })
  // Активный -- первым: это тот, из которого выпускается VPN-туннель.
  return rows.sort((a, b) => Number(b.active) - Number(a.active))
}

// Поле секрета -- пароль: Sheet.jsx рисует его type=password и
// autocomplete=new-password и стирает при отправке. Подпись секретом не
// является и переживает отказ сервера (keep), секрет -- нет.
export function addSecretFields(kind) {
  const k = KIND[kind]
  return [
    { name: 'secret', label: k.fieldLabel, type: 'password', placeholder: k.placeholder },
    { name: 'label', label: 'Подпись (необязательно)', placeholder: 'например, основной', keep: true },
  ]
}

export function addSecretReady(kind) {
  return (values) => {
    const v = String(values?.secret ?? '').trim()
    if (kind === 'amnezia') return v.startsWith('vpn://') && v.length > 'vpn://'.length
    return v.length > 0
  }
}

export function addSecretRequest(values) {
  return { secret: String(values?.secret ?? '').trim(), label: String(values?.label ?? '').trim() }
}

const GENERIC = 'Не получилось. Попробуйте ещё раз.'

const SECRET_ERRORS = {
  amnezia: {
    invalid_key: 'Это не ключ Amnezia Premium: ключ начинается с vpn:// и копируется целиком.',
    cabinet_rejected: 'Кабинет Amnezia Premium не принял ключ. Проверьте, что он скопирован целиком и подписка активна.',
  },
  hidemy: {
    invalid_code: 'Это не похоже на код доступа HideMy.name.',
    cabinet_rejected: 'HideMy.name не принял код. Проверьте, что он скопирован целиком и подписка не закончилась.',
  },
}

export function cabinetErrorText(kind, err) {
  if (err?.status === 401) return SESSION_TEXT
  if (isRussianText(err?.serverMessage)) return err.serverMessage
  if (err?.code === 'not_found') return 'Этого уже нет — откройте экран заново.'
  return SECRET_ERRORS[kind]?.[err?.code] || GENERIC
}

export function addDoneText(kind) {
  return `${capital(KIND[kind].noun)} сохранён.`
}

export function deleteDoneText(kind) {
  return `${capital(KIND[kind].noun)} удалён.`
}

export function activeDoneText(kind, row) {
  return `Активный ${KIND[kind].noun} — «${row.title}».`
}

export function deleteSecretSheetText(kind, row) {
  const k = KIND[kind]
  return {
    title: `Удалить ${k.noun} «${row.title}»?`,
    body: row.active
      ? `Это активный ${k.noun}: пока не выберете другой, выпускать новые VPN-туннели не получится. Уже выпущенные VPN-туннели на роутере продолжат работать.`
      : `${capital(k.noun)} удалится с сервера. Уже выпущенные VPN-туннели на роутере продолжат работать.`,
  }
}

export function revokeSheetText(option, routerName) {
  return {
    title: `Отозвать «${option.label}»?`,
    body: `Выпущенный конфиг этой страны перестанет работать везде, где он стоит, и в подписке освободится место. VPN-туннель на роутере «${routerName}» останется, но трафик через него не пойдёт.`,
  }
}

export function revokeDoneText(option) {
  return `Конфиг «${option.label}» отозван, место в подписке свободно.`
}

export function revokeErrorText(err) {
  if (err?.code === 'confirm_mismatch') return 'Имя роутера набрано не так.'
  if (err?.status === 401) return SESSION_TEXT
  if (isRussianText(err?.serverMessage)) return err.serverMessage
  return GENERIC
}

const ISSUE_BASE = 'через приложение он не проходит. На роутере появится новый VPN-туннель; прежние остаются на месте.'

export function issueExplain(pending) {
  if (pending?.provider === 'awg3panel') {
    return `Панель выдаст конфиг этого роутера (один на роутер: повторный выпуск отдаёт тот же) и сервер сразу положит его на роутер — ${ISSUE_BASE}`
  }
  const base =
    pending?.provider === 'selfhosted'
      ? `Сервер создаст на «${pending.option.label}» нового клиента и сразу отдаст конфиг роутеру — ${ISSUE_BASE}`
      : `Конфиг скачает сервер и сразу отдаст его роутеру — ${ISSUE_BASE}`
  return pending?.option?.note ? `${base} Эта страна уже выпускалась: конфиг будет скачан заново.` : base
}

// Свой сервер выбирается целиком -- «варианта» внутри него нет, поэтому и
// option, и instance -- id сервера (сверка С7/С8 с частью 1).
export function issueArgs(pending) {
  if (pending?.provider === 'awg3panel') {
    return { provider: 'awg3panel', option: String(pending.option.id), instanceID: String(pending.instanceID) }
  }
  const own = pending?.provider === 'selfhosted'
  return {
    provider: pending?.provider ?? '',
    option: own ? String(pending.instanceID ?? '') : String(pending?.option?.id ?? ''),
    instanceID: own ? String(pending.instanceID ?? '') : '',
  }
}

// Слова сервера показываются только у кодов, которые точно говорят
// по-русски (таблица miniappCabinetTexts). Общие отказы (not_found, internal,
// request_too_large…) приходят из старых обработчиков по-английски --
// им своя фраза.
// amnezia_disabled (v0.61.3) -- кабинет Amnezia Premium отключён: фраза
// сервера объясняет почему и где брать конфиги.
const ISSUE_RU_CODES = new Set([
  'slot_busy',
  'cabinet_failed',
  'code_rejected',
  'dm_unreachable',
  'missing_instance',
  'invalid_field',
  'amnezia_disabled',
  'cabinet_key_missing',
  'cabinet_key_wrong',
  'missing_iface',
])

function issueCodeSpeaksRussian(code) {
  return typeof code === 'string' && (ISSUE_RU_CODES.has(code) || code.startsWith('selfhosted_') || code.startsWith('instance_'))
}

// provider -- откуда выпуск: отзыв страны есть только у Amnezia.
export function issueFailure(err, perms, provider = 'amnezia') {
  if (provider === 'awg3panel' && typeof err?.code === 'string' && err.code.startsWith('awg3_')) {
    return { text: awg3IssueErrorText(err, { admin: Boolean(perms?.admin) }), offerRevoke: false }
  }
  if (err?.code === 'slot_busy') {
    if (provider !== 'amnezia') return { text: 'Свободных мест в подписке нет.', offerRevoke: false }
    const canRevoke = Boolean(perms?.revoke) && provider === 'amnezia'
    return {
      text: canRevoke
        ? 'Свободных мест в подписке нет. Отзовите одну из выпущенных стран — и выпуск пройдёт.'
        : 'Свободных мест в подписке нет. Отозвать выпущенную страну может владелец роутера, оператор или администратор.',
      offerRevoke: canRevoke,
    }
  }
  if (err?.status === 401) return { text: SESSION_TEXT, offerRevoke: false }
  if (err instanceof TypeError) return { text: OFFLINE_ERROR_TEXT, offerRevoke: false }
  const generic = 'Не получилось выпустить конфиг. Попробуйте ещё раз.'
  return { text: isRussianText(err?.serverMessage) && issueCodeSpeaksRussian(err?.code) ? err.serverMessage : generic, offerRevoke: false }
}

export function sendConfSheetText(pending) {
  const own = pending?.provider === 'selfhosted'
  return {
    title: 'Прислать .conf в личку?',
    body: `Бот пришлёт файл конфига «${pending.option.label}» вам в личные сообщения.${own ? ' На сервере для этого будет создан ещё один клиент.' : ''}`,
    note: 'В файле приватный ключ: у кого файл, у того и доступ к VPN. Не пересылайте его и не храните в общих чатах.',
  }
}

export const SEND_CONF_DONE = 'Файл отправлен вам в личку.'

export function sendConfErrorText(err) {
  if (err?.status === 401) return SESSION_TEXT
  if (err?.code === 'dm_unreachable') {
    return isRussianText(err?.serverMessage)
      ? err.serverMessage
      : 'Бот не может написать вам — откройте бота, нажмите /start и повторите.'
  }
  return isRussianText(err?.serverMessage) ? err.serverMessage : GENERIC
}

export const CABINET_TEXTS = {
  title: 'Откуда взять конфиг',
  loading: 'Читаем кабинеты…',
  loadError: 'Не удалось прочитать кабинеты. Откройте экран заново.',
  accountLoading: 'Спрашиваем кабинет…',
  accountError: 'Кабинет не ответил. Откройте экран заново.',
  instancesLoading: 'Читаем список серверов…',
  instancesError: 'Не удалось прочитать список своих серверов.',
  backToList: 'Выбрать, что отозвать',
  issueRunning: 'Выпускаем конфиг, роутер его принимает…',
  roleError: 'Не удалось узнать ваши права.',
  awg3LoadError: 'Список панелей VPN-серверов не загрузился.',
  // Кабинет выключен, а сервер не назвал причину (старый ответ) -- своя фраза.
  disabled: 'Этот кабинет отключён: выпускать из него конфиги и добавлять ключи нельзя.',
}
