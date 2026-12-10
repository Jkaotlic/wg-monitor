// Шапка главного экрана: одна строка состояния и один вывод под ней.
//
// Во главе -- работа туннелей. Службы роутера (DNS, панель, агент) объясняют
// картину, но не они её задают: человек открывает приложение, чтобы узнать,
// идёт ли трафик, а не какая из пяти проверок моргнула.
//
// Порядок веток здесь -- это порядок важности новостей, и он не случайный.
// Молчащий роутер перебивает всё: в этот момент любое другое показание на
// экране -- вчерашнее, и выдать его за текущее было бы той самой ложью,
// против которой написана половина этого приложения.
import { humanAge, incidentCopy } from './labels.js'
import { agoText } from './when.js'
import { carrierAlive, carrierID, carrierState, carrierLine, isAlive, lineVia, reserveLine } from './trafficPath.js'
import { statusEvidenceCopy } from './statusEvidence.js'
import { isStale } from './staleness.js'

// reserveOnlyAlert -- признак строки /v1/miniapp/routers (reserve_only_alert):
// все активные тревоги -- по запасным звеньям политики несущего. Знает это
// только сервер (он видит политики целиком); экран «всё работает» без его
// слова не говорит: на роутере с двумя политиками мёртвый туннель другой
// политики -- не запасной, и то, что идёт через него, не открывается.
export function routerHeadline({ router, traffic, incidents = [], tunnels = [], reserveOnlyAlert, evidence, freshness } = {}) {
  const only = reserveOnlyAlert ?? router?.reserve_only_alert ?? false
  const age = router?.last_seen_age_sec
  // Молчащий роутер делает УСТАРЕВШИМИ все показания на экране, а не только
  // шапку: число поднятых VPN-туннелей, адрес выхода, состояние служб -- всё это
  // данные на момент последнего отчёта, и показать их как текущие значит
  // соврать. Отличается от cold: холодной шапка бывает и у живого роутера с
  // тревогой, а его показания как раз свежие. Молчащий роутер с открытой
  // тревогой -- тоже молчащий (staleness.js): тревога не делает его живым.
  const stale = isStale(router)

  // Роутер, который ещё ни разу не выходил на связь. Это не авария (чинить
  // нечего) и не норма -- отдельное состояние со своими словами.
  if (age == null && stale) {
    return {
      tone: 'off',
      cold: true,
      stale,
      tag: 'роутер ещё ни разу не отвечал',
      verdict: 'Агент установлен, но ни одного отчёта от него не приходило.',
    }
  }

  if (stale) {
    return {
      tone: 'danger',
      cold: true,
      stale,
      tag: `роутер не отвечает · ${humanAge(age)}`,
      verdict: `Последний отчёт ${humanAge(age)} назад. Всё, что показано ниже, — данные на тот момент, а не сейчас.`,
    }
  }

  if (evidence?.state && evidence.state !== 'healthy') {
    const service = incidents.find((incident) => !incident.check_name.startsWith('tunnel_'))
    if (service) return plainHeadline(service.check_name, stale)
    if (incidents.length > 0 && evidence.state !== 'failed') {
      const t = tunnelHeadline({ name: incidents[0].check_name, traffic, incidents, tunnels, stale, only, freshness })
      if (t.tone === 'danger') return t
    }
    const copy = statusEvidenceCopy(evidence)
    const cid = carrierID(traffic)
    const carrierCheck = cid ? `tunnel_${cid}` : incidents.find((i) => i.check_name.startsWith('tunnel_'))?.check_name
    const out = {
      tone: evidence.state === 'failed' ? 'danger' : 'warn',
      cold: true,
      stale,
      tag: copy?.title ?? 'Связь требует проверки',
      verdict: evidence.state === 'failed'
        ? 'Последняя проверка подтвердила сбой.'
        : traffic?.reason === 'rules_unreadable'
          ? 'Правила обхода не удалось прочитать целиком, поэтому по ним сейчас не понять, что идёт через VPN.'
          : 'Доступность обхода пока не подтверждена.',
    }
    if ((evidence.reason_code === 'carrier_failed' || evidence.state === 'failed') && carrierCheck) {
      out.check = carrierCheck
    }
    return out
  }

  // Живой роутер с открытой тревогой: называем поломку, а не её номер.
  // Первая тревога в списке -- та, которую бэкенд счёл главной. Но смягчённый
  // (warn) вывод по упавшему туннелю не имеет права спрятать тревогу службы:
  // [запасной туннель, dns] -- это сломанный DNS, а не «всё работает».
  if (incidents.length > 0) {
    const first = incidents[0].check_name
    if (first.startsWith('tunnel_')) {
      const t = tunnelHeadline({ name: first, traffic, incidents, tunnels, stale, only, freshness })
      const plain = incidents.find((i) => !i.check_name.startsWith('tunnel_'))
      if (t.tone !== 'warn' || !plain) return t
      return plainHeadline(plain.check_name, stale)
    }
    return plainHeadline(first, stale)
  }

  // Несущего называет сервер (traffic.carrier_tunnel_id, B1) -- тот же, что
  // схема и вкладка «VPN-туннели». Несущий есть, но не отвечает (проверка
  // провалена, тревога ещё не набрала порог) -- «всё работает» было бы
  // неправдой: заблокированное роутер ведёт в него.
  const carrier = carrierLine({ traffic, tunnels })
  // Бэкенд старше v0.56 (без carrier_basis) и экран без списка туннелей --
  // имя главного выхода, которое дал сервер.
  const via = carrier ? lineVia(carrier, traffic) : traffic?.carrier_basis ? '' : traffic?.egress_tunnel_name || ''
  // Режим тут не важен: и при «напрямую» по главному выходу, и при
  // неизвестном главном выходе политика ведёт заблокированное в несущего
  // (ревью B1). На sing-box несущего нет вовсе.
  if (traffic?.mode !== 'singbox' && traffic?.mode !== 'awgm_route' && carrier && !carrierAlive({ traffic, tunnels, incidents, freshness })) {
    if (carrierState({ traffic, tunnels, incidents, freshness }) === 'unknown') {
      return { tone: 'warn', cold: true, stale, tag: 'VPN-туннель обхода не проверен', verdict: `Для обхода назначен «${via}». Доступность через него пока неизвестна.` }
    }
    return {
      tone: 'warn',
      cold: true,
      stale,
      tag: 'VPN-туннель обхода не отвечает',
      verdict: `Заблокированное роутер ведёт через «${via}», но он не отвечает — такие сайты могут не открываться. Остальные сайты могут идти напрямую.`,
    }
  }

  if (traffic?.mode === 'vpn' && via) {
    return {
      tone: 'sig',
      cold: false,
      stale,
      tag: 'всё работает',
      // Единого ответа «весь трафик идёт через X» не существует: внутри
      // всегда умная маршрутизация. Заблокированное идёт через туннель,
      // российское и незаблокированное -- напрямую. Обещать общий маршрут
      // значит врать человеку о том, как устроен его собственный интернет.
      verdict: `Заблокированное открывается через «${via}». Остальные сайты могут идти напрямую.`,
    }
  }

  // Главный выход напрямую, а заблокированное уводят правила -- обычная
  // раздельная маршрутизация, а не поломка. Несущего называет сервер; не
  // назвал -- выбирают правила, и назвать любой VPN-туннель -- угадать.
  if (traffic?.mode === 'split' || traffic?.mode === 'vpn') {
    return {
      tone: 'sig',
      cold: false,
      stale,
      tag: 'всё работает',
      verdict: via
        ? `Заблокированное открывается через «${via}». Остальные сайты могут идти напрямую.`
        : 'Заблокированное открывается через VPN-туннели обхода, какой взять — решают правила. Остальные сайты могут идти напрямую.',
    }
  }

  // Главный выход роутер не назвал, но несущего обхода знают (сводка
  // политик или снимок маршрутов): «роутер не сообщил» было бы неправдой
  // (ревью B1). Про остальной трафик молчим -- его маршрут и неизвестен.
  if ((traffic?.mode === 'unknown' || !traffic?.mode) && carrier) {
    return {
      tone: 'sig',
      cold: false,
      stale,
      tag: 'всё работает',
      verdict: `Заблокированное открывается через «${via}».`,
    }
  }

  // Не авария, но и не норма: обход блокировок сейчас не действует, и сказать
  // это надо словом, а не отсутствием слова.
  if (traffic?.mode === 'direct') {
    return {
      tone: 'warn',
      cold: true,
      stale,
      tag: 'трафик идёт напрямую',
      verdict: 'Ни одно правило не ведёт в работающий VPN-туннель: всё идёт напрямую через провайдера, и заблокированное не откроется.',
    }
  }

  if (traffic?.mode === 'singbox' || traffic?.mode === 'awgm_route') {
    return {
      tone: 'sig',
      cold: false,
      stale,
      // Имя движка маршрутизации человеку не нужно: он спрашивает «работает
      // ли», а не «чем именно считается маршрут». Суть та же, что и в обычном
      // режиме -- заблокированное через туннель, остальное напрямую, — только
      // выбор идёт для каждого адреса, и единого VPN-туннеля выхода нет.
      tag: 'всё работает',
      verdict: 'Заблокированное открывается через VPN-туннель обхода, остальное идёт напрямую. Маршрут выбирается для каждого адреса отдельно.',
    }
  }

  return {
    tone: 'off',
    cold: false,
    stale,
    tag: age != null ? `роутер на связи · ответ ${agoText(age)}` : 'роутер на связи',
    // Правила не прочитались (список перерос то, что агент читает): туннель
    // роутер назвал, а повтор проверки упрётся в тот же список -- звать
    // «соберите заново» значит гонять человека по кругу.
    verdict: traffic?.reason === 'rules_unreadable'
      ? 'Правила обхода не удалось прочитать целиком, поэтому по ним сейчас не понять, что идёт через VPN.'
      : 'Роутер не сообщил, какой VPN-туннель основной. Соберите отчёт заново.',
  }
}

function plainHeadline(name, stale) {
  const copy = incidentCopy(name)
  return {
    tone: 'danger',
    cold: true,
    stale,
    check: name,
    // Только первая буква: целиком в нижний регистр ушло бы и «VPN».
    tag: copy.what.charAt(0).toLowerCase() + copy.what.slice(1),
    verdict: copy.why || 'Подробности — в карточке тревоги ниже.',
  }
}

// Тревога по VPN-туннелю. У туннеля из тревоги человеческого имени нет:
// «awg12» -- идентификатор, который человек нигде не видел. В шапке называем
// ПОСЛЕДСТВИЕ, а сам туннель и его имя остаются в карточке тревоги.
function tunnelHeadline({ name, traffic, incidents, tunnels, stale, only, freshness }) {
  const lineName = (t) => t?.name || t?.tunnel_id
  const base = { cold: true, stale, check: name }
  // Несущего назвал сам роутер (агент v0.41+): схема и заголовок обязаны
  // говорить про ОДИН и тот же туннель. 18.09 workrouter: обход шёл через
  // живой hipvps, а заголовок писал «работает на запасном» -- угадывал.
  const carrier = carrierLine({ traffic, tunnels })
  if (carrier) {
    const via = lineVia(carrier, traffic)
    if (carrierState({ traffic, tunnels, incidents, freshness }) === 'unknown') {
      return { ...base, tone: 'warn', tag: 'Доступность обхода не подтверждена',
        verdict: `Для обхода назначен «${via}». Свежего подтверждения связи нет.` }
    }
    if (carrierAlive({ traffic, tunnels, incidents, freshness })) {
      const dead = tunnels.find((t) => `tunnel_${t.tunnel_id}` === name)
      const deadName = lineName(dead) || name.slice('tunnel_'.length)
      if (!only) {
        // Сервер не подтвердил, что упал запасной: это может быть туннель
        // другой политики, и то, что идёт через него, не открывается.
        return {
          ...base,
          tone: 'danger',
          tag: 'VPN-туннель не отвечает',
          verdict: `«${deadName}» не отвечает: то, что роутер ведёт через него, не откроется. Обход через «${via}» работает.`,
        }
      }
      const reserve = reserveLine({ traffic, tunnels, incidents, via, freshness })
      if (!reserve) {
        return {
          ...base,
          tone: 'warn',
          // Запасной настроен, но не отвечает -- это не «резерва нет» (ревью):
          // «нет» -- когда туннеля в списке вовсе нет.
          tag: dead ? 'всё работает, запасной упал' : 'всё работает, резерва нет',
          verdict: `Обход идёт через «${via}». Запасной «${deadName}» не отвечает — если основной ляжет, подхватить некому.`,
        }
      }
      return {
        ...base,
        tone: 'warn',
        tag: 'всё работает, один запасной упал',
        verdict: `Обход идёт через «${via}». Запасной «${deadName}» не отвечает, другой запасной наготове.`,
      }
    }
    // Несущий мёртв: трафик обхода идёт в него, пока правила его не сменят.
  } else {
    // Упавший VPN-туннель -- ещё не потерянный обход. Пока жив другой, трафик
    // идёт через него, и кричать «не открывается» значит гнать человека
    // чинить то, что у него работает. Тревога остаётся -- VPN-туннель поднимать
    // надо, — но заголовок обязан говорить правду о последствиях.
    //
    // Несущего сервер не назвал (sing-box выбирает маршрут для каждого
    // адреса, старый агент молчит): назвать живой VPN-туннель -- угадать.
    // В песочнице sandbox-broken так «Роутер» называл vpn-de, а вкладка --
    // vpn-nl.
    // Тег нейтральный: упасть мог и запасной, и несущий -- «работает на
    // запасном» было бы догадкой (ревью B1). Что упал именно запасной,
    // подтверждает только сервер (reserve_only_alert).
    const alive = tunnels.find((t) => isAlive(t, incidents) && `tunnel_${t.tunnel_id}` !== name)
    if (alive) {
      const dead = tunnels.find((t) => `tunnel_${t.tunnel_id}` === name)
      const deadName = lineName(dead) || name.slice('tunnel_'.length)
      return {
        ...base,
        tone: 'warn',
        tag: 'один VPN-туннель упал',
        verdict: only
          ? 'Один VPN-туннель упал, обход идёт через оставшиеся. Починить упавший всё равно стоит: запаса стало меньше.'
          : `«${deadName}» не отвечает: то, что роутер ведёт через него, может не открываться.`,
      }
    }
  }
  return {
    ...base,
    tone: 'danger',
    tag: 'заблокированное не открывается',
    verdict: 'VPN-туннель обхода не отвечает. Доступность сайтов через прямое соединение отдельно не проверялась.',
  }
}
