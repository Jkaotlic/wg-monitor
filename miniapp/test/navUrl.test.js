import { describe, it, expect } from 'vitest'
import { navFromURL, urlFromNav } from '../src/navUrl.js'
import { TABS, OPEN_OVERLAYS } from '../src/nav.js'

const IDS = [3, 7, 12, 14, 15, 16]
const pick = (s) => ({ routerID: s.routerID, tab: s.tab, overlay: s.overlay, sheet: s.sheet ?? null })

describe('urlFromNav', () => {
  it('роутер не выбран -- пустой адрес', () => {
    expect(urlFromNav({ routerID: null, tab: 'router', overlay: 'fleet', sheet: null })).toBe('')
  })

  it('вкладка «Туннели» (по умолчанию) не пишется, остальные пишутся', () => {
    expect(urlFromNav({ routerID: 7, tab: 'tunnels', overlay: null, sheet: null })).toBe('?router=7')
    expect(urlFromNav({ routerID: 7, tab: 'routes', overlay: null, sheet: null })).toBe('?router=7&tab=routes')
  })

  it('оверлей роутера пишется, лист и список роутеров -- нет', () => {
    expect(urlFromNav({ routerID: 7, tab: 'dns', overlay: 'agentcfg', sheet: { title: 'Точно?' } })).toBe('?router=7&tab=dns&open=agentcfg')
    expect(urlFromNav({ routerID: 7, tab: 'tunnels', overlay: 'fleet', sheet: null })).toBe('?router=7')
  })
})

describe('navFromURL', () => {
  it('пустой адрес при нескольких роутерах -- список', () => {
    expect(pick(navFromURL('', IDS))).toEqual({ routerID: null, tab: 'tunnels', overlay: 'fleet', sheet: null })
  })

  it('чужой роутер не открывается, вкладка и open при этом игнорируются', () => {
    expect(pick(navFromURL('?router=99&tab=diag&open=admin', IDS))).toEqual({ routerID: null, tab: 'tunnels', overlay: 'fleet', sheet: null })
  })

  it('неизвестные tab и open игнорируются', () => {
    expect(pick(navFromURL('?router=7&tab=hack&open=evil', IDS))).toEqual({ routerID: 7, tab: 'tunnels', overlay: null, sheet: null })
  })

  it('вкладка routes и старый псевдоним tab=router работают', () => {
    expect(navFromURL('?router=7&tab=routes', IDS).tab).toBe('routes')
    expect(navFromURL('?router=7&tab=router', IDS).tab).toBe('tunnels')
  })

  it('единственный роутер открывается и без router=; старый events открывает diag оверлей', () => {
    expect(pick(navFromURL('?tab=events', [5]))).toEqual({ routerID: 5, tab: 'manage', overlay: 'diag', sheet: null })
    expect(navFromURL('?tab=events', [5]).diagView).toBe('history')
  })

  it('мусор в router= -- как без него', () => {
    expect(navFromURL('?router=abc', IDS).routerID).toBe(null)
  })

  it('лист из адреса не открывается никогда', () => {
    expect(navFromURL('?router=7&sheet=reboot', IDS).sheet).toBe(null)
  })
})

describe('круговое свойство', () => {
  it('адрес -> навигация -> адрес сохраняет роутер, вкладку и оверлей', () => {
    const states = [{ routerID: null, tab: 'tunnels', overlay: 'fleet', sheet: null }]
    for (const routerID of IDS) {
      for (const tab of TABS) {
        for (const overlay of [null, ...OPEN_OVERLAYS]) {
          // diag-оверлей живёт на вкладке Настроек и в URL пишется как ?tab=diag.
          if (overlay === 'diag' && tab !== 'manage') continue
          states.push({ routerID, tab, overlay, sheet: null })
        }
      }
    }
    for (const s of states) {
      expect(pick(navFromURL(urlFromNav(s), IDS)), JSON.stringify(s)).toEqual(s)
      expect(urlFromNav(navFromURL(urlFromNav(s), IDS))).toBe(urlFromNav(s))
    }
  })

  it('открытый лист теряется при круге -- обновление страницы не повторяет подтверждение', () => {
    const s = { routerID: 7, tab: 'manage', overlay: null, sheet: { title: 'Перезагрузить?' } }
    expect(navFromURL(urlFromNav(s), IDS).sheet).toBe(null)
  })
})

describe('слои без адреса', () => {
  it('мастер и ход работы в адрес не пишутся -- пишется слой, откуда их открыли', () => {
    expect(urlFromNav({ routerID: 7, tab: 'tunnels', overlay: 'provision', overlayParams: { returnTo: 'selfhosted' }, sheet: null })).toBe('?router=7&open=selfhosted')
    expect(urlFromNav({ routerID: 7, tab: 'tunnels', overlay: 'provision', overlayParams: { returnTo: 'fleet' }, sheet: null })).toBe('?router=7')
    expect(urlFromNav({ routerID: 7, tab: 'tunnels', overlay: 'job', overlayParams: { jobId: 'secret-job', title: 'x', returnTo: null }, sheet: null })).toBe('?router=7')
    expect(urlFromNav({ routerID: null, tab: 'tunnels', overlay: 'backenddeploy', overlayParams: { targetVersion: 'v0.36.0' }, sheet: null })).toBe('')
  })

  it('returnTo не из списка адресов не пишется', () => {
    expect(urlFromNav({ routerID: 7, tab: 'tunnels', overlay: 'job', overlayParams: { returnTo: 'provision' }, sheet: null })).toBe('?router=7')
  })

  it('подключение агента -- в адресе и открывается по нему', () => {
    expect(urlFromNav({ routerID: 7, tab: 'tunnels', overlay: 'agentconn', sheet: null })).toBe('?router=7&open=agentconn')
    expect(navFromURL('?router=7&open=agentconn', IDS).overlay).toBe('agentconn')
    expect(navFromURL('?router=7&open=provision', IDS).overlay).toBe(null)
  })
})

describe('кабинет и свои серверы в адресе', () => {
  const ADMIN = { isAdmin: true }

  // Не-админу список своих серверов не открывается и по адресу: сервер ответит
  // 404, а на широкой раскладке без роутера слой встал бы вместо сводки.
  it('не-админ: ?open=selfhosted не открывает слой', () => {
    expect(pick(navFromURL('?open=selfhosted', IDS))).toEqual({ routerID: null, tab: 'tunnels', overlay: 'fleet', sheet: null })
    expect(pick(navFromURL('?open=selfhosted', IDS, { isAdmin: false }))).toEqual({ routerID: null, tab: 'tunnels', overlay: 'fleet', sheet: null })
    expect(pick(navFromURL('?router=7&open=selfhosted', IDS))).toEqual({ routerID: 7, tab: 'tunnels', overlay: null, sheet: null })
    expect(pick(navFromURL('?open=selfhosted', [5]))).toEqual({ routerID: 5, tab: 'tunnels', overlay: null, sheet: null })
  })

  it('кабинет роутера пишется и читается', () => {
    expect(urlFromNav({ routerID: 7, tab: 'tunnels', overlay: 'cabinet', sheet: null })).toBe('?router=7&open=cabinet')
    const s = navFromURL('?router=7&open=cabinet', IDS)
    expect(pick(s)).toEqual({ routerID: 7, tab: 'tunnels', overlay: 'cabinet', sheet: null })
  })

  it('свои серверы без роутера -- ?open=selfhosted, возврат в Парк', () => {
    expect(urlFromNav({ routerID: null, tab: 'tunnels', overlay: 'selfhosted', overlayParams: { returnTo: null }, sheet: null })).toBe('?open=selfhosted')
    const s = navFromURL('?open=selfhosted', IDS, ADMIN)
    expect(pick(s)).toEqual({ routerID: null, tab: 'park', overlay: 'selfhosted', sheet: null })
    expect(s.overlayParams).toEqual({ returnTo: 'park' })
  })

  it('свои серверы с роутером -- возврат к списку роутеров (там Парк)', () => {
    expect(urlFromNav({ routerID: 7, tab: 'tunnels', overlay: 'selfhosted', overlayParams: { returnTo: 'admin' }, sheet: null })).toBe('?router=7&open=selfhosted')
    const s = navFromURL('?router=7&open=selfhosted', IDS, ADMIN)
    expect(pick(s)).toEqual({ routerID: 7, tab: 'tunnels', overlay: 'selfhosted', sheet: null })
    expect(s.overlayParams).toEqual({ returnTo: 'fleet' })
  })

  it('экран сервера в адрес не пишется -- остаётся список; id сервера в адресе нет', () => {
    const inst = { routerID: null, tab: 'tunnels', overlay: 'selfhostedinst', overlayParams: { instanceId: 'ams', returnTo: 'selfhosted', returnParams: { returnTo: null } }, sheet: null }
    expect(urlFromNav(inst)).toBe('?open=selfhosted')
    expect(urlFromNav({ ...inst, routerID: 7 })).toBe('?router=7&open=selfhosted')
    expect(navFromURL('?open=selfhostedinst', IDS, ADMIN).overlay).toBe(null)
  })

  it('один роутер: ?open=selfhosted открывает список поверх него', () => {
    const s = navFromURL('?open=selfhosted', [5], ADMIN)
    expect(pick(s)).toEqual({ routerID: 5, tab: 'tunnels', overlay: 'selfhosted', sheet: null })
    expect(s.overlayParams).toEqual({ returnTo: 'fleet' })
  })

  it('круг для своих серверов', () => {
    for (const s of [
      // Админ без роутера живёт на вкладке Парка (v0.52): слой возвращает туда.
      { routerID: null, tab: 'park', overlay: 'selfhosted', overlayParams: { returnTo: 'park' }, sheet: null },
      { routerID: 7, tab: 'manage', overlay: 'selfhosted', overlayParams: { returnTo: 'admin' }, sheet: null },
    ]) {
      expect(urlFromNav(navFromURL(urlFromNav(s), IDS, ADMIN))).toBe(urlFromNav(s))
    }
  })
})

// Старые уведомления в личке несут ?open=settings и ?open=admin: настройки и
// «Обслуживание» стали вкладкой «Управление», и ссылка обязана вести туда.
describe('старые ссылки на настройки', () => {
  it('open=settings и open=admin открывают вкладку «Управление»', () => {
    for (const o of ['settings', 'admin']) {
      expect(pick(navFromURL(`?router=7&open=${o}`, IDS))).toEqual({ routerID: 7, tab: 'manage', overlay: null, sheet: null })
      expect(pick(navFromURL(`?router=7&tab=diag&open=${o}`, IDS))).toEqual({ routerID: 7, tab: 'manage', overlay: null, sheet: null })
    }
  })

  it('вкладка пишется в адрес и читается обратно', () => {
    expect(urlFromNav({ routerID: 7, tab: 'manage', overlay: null, sheet: null })).toBe('?router=7&tab=manage')
    expect(pick(navFromURL('?router=7&tab=manage', IDS))).toEqual({ routerID: 7, tab: 'manage', overlay: null, sheet: null })
  })
})
