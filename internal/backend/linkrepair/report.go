package linkrepair

import "strings"

// Тексты лесенки для людей. Всё здесь читает владелец (и операторы) --
// в личке бота и на экране починки, поэтому правила те же, что у тревог:
// «VPN-туннель» полной формой, имена в ёлочках, латиница -- только в ёлочках
// (названия кабинетов тоже), никаких имён команд и советов, куда человек
// пойти не может. Сторожит report_test.go.

const (
	textRestarted     = "перезапустил"
	textRestartNoHelp = "перезапуск не помог"
	textReissueNoHelp = "конфиг заново не помог"
)

func textMovedTo(backup string) string {
	return "увёл трафик на запасной VPN-туннель «" + backup + "»"
}

// textCarrier -- упал резерв: трафик и так идёт через живое звено цепочки.
// Живого нет -- так и сказать: назвать лежащее звено было бы неправдой.
func textCarrier(carrier string) string {
	if carrier == "" {
		return "это запасной VPN-туннель, а у трафика сейчас нет рабочего VPN-туннеля"
	}
	return "трафик и так идёт через «" + carrier + "»"
}

// sourceLabel -- откуда выпускается конфиг, в родительном падеже после «из».
func sourceLabel(provider string) string {
	switch provider {
	case "amnezia":
		return "«Amnezia Premium»"
	case "hidemyname":
		return "«HideMy.name»"
	case "awg3":
		return "своего сервера"
	default:
		return "источника"
	}
}

func textReissued(provider string) string {
	return "выпустил конфиг заново из " + sourceLabel(provider)
}

// textRecreated -- что сделала ступень «пересоздать»: на своём сервере --
// новое подключение, у кабинета -- другая локация.
func textRecreated(provider, option string) string {
	if provider == "awg3" {
		return "завёл новое подключение на своём сервере"
	}
	return "сменил локацию на «" + option + "»"
}

func joinLog(log []string) string { return strings.Join(log, " · ") }

// progressText -- правка по ходу: что уже сделано и что сейчас.
// «Чиню: увёл трафик на запасной VPN-туннель «B» · перезапуск не помог ·
// сейчас: выпускаю конфиг заново из «Amnezia Premium»…»
func progressText(_ lineNames, log []string, now string) string {
	if len(log) == 0 {
		return "Чиню: " + now + "…"
	}
	return "Чиню: " + joinLog(log) + " · сейчас: " + now + "…"
}

// doneText -- итог удачи: сначала результат, потом шаги. Шаги первыми
// («увёл трафик на запасной…») читались как то, что сейчас.
func doneText(n lineNames, log []string) string {
	text := "Починил сам — VPN-туннель «" + n.broken + "» снова работает"
	switch {
	case n.returnDisabled:
		text += ". Автоматический возврат трафика отключён."
	case n.returnUnknown && n.failbackFailed && n.backup != "":
		text += ", вернуть на него трафик не вышло. Выход через запасной VPN-туннель «" + n.backup + "» после попытки возврата требует подтверждения."
	case n.returnUnknown:
		text += ". Возврат трафика требует подтверждения."
	case n.backup != "" && n.backupHeld:
		text += ", после повторного сбоя трафик остаётся на проверенном запасном VPN-туннеле «" + n.backup + "»."
	case n.backup != "" && n.failbackFailed:
		text += ", но вернуть на него трафик не вышло — он идёт через запасной VPN-туннель «" + n.backup + "»."
	case n.backup != "":
		text += ", трафик вернул на него."
	default:
		text += "."
	}
	if len(log) > 0 {
		text += " Что сделал: " + joinLog(log) + "."
	}
	return text
}

// failText -- итог провала: что пробовал и где сейчас идёт трафик.
func failText(n lineNames, log []string) string {
	if n.notInSet {
		// Через такой VPN-туннель правила не идут: пугать владельца
		// «заблокированное не открывается» -- врать.
		return "VPN-туннель «" + n.broken + "» упал, но чинить нечего: он не входит ни в один общий набор правил, и через него ничего не идёт."
	}
	text := "Починить VPN-туннель «" + n.broken + "» сам не смог"
	if len(log) > 0 {
		text += " (" + joinLog(log) + ")"
	}
	return text + "." + trafficText(n)
}

// lateText -- итог, когда роутер вовремя не ответил на команду лесенки: это
// не провал починки, а «неизвестно» -- так и сказать.
func lateText(n lineNames, log []string) string {
	text := "Роутер не ответил вовремя — починку VPN-туннеля «" + n.broken + "» не довёл"
	if len(log) > 0 {
		text += " (" + joinLog(log) + ")"
	}
	return text + "." + trafficText(n)
}

// trafficText -- где сейчас идёт трафик, фразой с пробелом впереди.
func trafficText(n lineNames) string {
	text := ""
	switch {
	case n.reserve && n.carrier != "":
		text += " Трафик и так идёт через «" + n.carrier + "»."
	case n.reserve:
		text += " Сейчас у трафика нет рабочего VPN-туннеля — заблокированное не открывается."
	case n.noSnapshot:
		// Снимка нет -- неизвестно, подхватил ли трафик запасной VPN-туннель.
		text += " Подхватил ли трафик запасной VPN-туннель, роутер не сообщил — это видно в приложении."
	case n.backup != "":
		text += " Обход блокировок работает через запасной VPN-туннель «" + n.backup + "»."
	default:
		text += " Заблокированное сейчас не открывается."
	}
	return text
}
