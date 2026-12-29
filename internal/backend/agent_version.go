package backend

import (
	"strings"

	"golang.org/x/mod/semver"
)

// Гейт по версии агента для опасных действий мини-аппа.
//
// agentAtLeast -- ВСТРЕЧНАЯ к replace.MinAgentVersion логика: там пустая и
// нечитаемая версия ПРОПУСКАЕТСЯ (мастер и без того умеет падать с откатом),
// а здесь она ЗАПРЕЩАЕТ действие. Причина в цене ошибки: старый агент не
// знает про новые поля и сделает не то, что показано на экране, -- перепишет
// config.yaml по своим правилам и перезапустит себя. Отказ по умолчанию.
//
// Версия -- та, о которой роутер сообщил сам в последнем отчёте
// (users.last_seen_agent_version, см. miniapp_replace.go:117-119). Пол
// сравнивается целиком: «v0.31» без patch-части не разбираем намеренно --
// такую версию парк не сообщает, а догадка о patch-уровне и есть то, что
// отказ по умолчанию запрещает.
func agentAtLeast(version, floor string) bool {
	v, ok := agentSemver(version)
	if !ok {
		return false
	}
	f, ok := agentSemver(floor)
	if !ok {
		return false
	}
	return semver.Compare(v, f) >= 0
}

// agentSemver приводит версию агента к каноничному для x/mod/semver виду и
// говорит, разобралась ли она вообще. Требование трёх числовых частей --
// часть отказа по умолчанию: x/mod/semver считает «v0.31» годной и дополняет
// её нулями, то есть решает за нас то, чего мы не знаем.
func agentSemver(s string) (string, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "v"), "V")
	if s == "" {
		return "", false
	}
	s = "v" + s
	if !semver.IsValid(s) {
		return "", false
	}
	core := s
	if i := strings.IndexAny(core, "-+"); i >= 0 {
		core = core[:i]
	}
	if strings.Count(core, ".") != 2 {
		return "", false
	}
	return s, true
}

// miniappActionMinAgentVersion -- пол версии агента для опасных действий
// мини-аппа. Бэкенд отказывается ставить команду в очередь агенту ниже него:
// это ПЕРВАЯ из двух независимых преград (решение оператора п. 10), вторая --
// экран, который для таких роутеров не рисуется вовсе.
//
// Пол стоит только у записи. Чтение конфига (agent_config_get) агент умеет с
// давних версий, и пол на нём закрыл бы экран исправным роутерам.
//
// dns_reset стоит здесь целиком, вместе с предпросмотром: его радиус
// router-global, а старый агент не знает про dry_run и на «посмотреть, что
// изменится» сделал бы настоящий сброс.
var miniappActionMinAgentVersion = map[string]string{
	"opkg_busybox_hold":   "v0.66.3",
	"opkg_busybox_unhold": "v0.70.7",
	"update_agent_config": "v0.31.0",
	"dns_reset":           "v0.31.0",
	// Действия цикла 1: старый агент ответил бы «unknown action», а экран
	// обещал бы обновление, которого не будет.
	"awgm_update":  "v0.32.0",
	"hrneo_update": "v0.32.0",
	// v0.47: старый агент ответил бы «unknown action».
	"exit_ip_probe": "v0.47.0",
	"awgm_logs":     "v0.47.0",
	// v0.57: смена порта при блокировке и отчёт о месте. Старый агент ответил
	// бы «unknown action», а экран обещал бы сервис, которого нет.
	"porthop_status":         "v0.57.0",
	"porthop_install":        "v0.57.0",
	"porthop_remove":         "v0.57.0",
	"porthop_logs":           "v0.57.0",
	"space_report":           "v0.57.0",
	"route_geo_tags":         "v0.63.0",
	"route_migrate_plan":     "v0.63.0",
	"route_migrate":          "v0.63.0",
	"opkg_inventory_install": "v0.68.0",
	"opkg_upgrade_selected":  "v0.68.0",
	"tunnel_migrate_backend": "v0.74.0",
}

// miniappAdminOnlyActions -- действия, чей радиус router-global: их видит и
// нажимает только админ бота. Расширение круга на владельцев и операторов --
// отдельный пункт бэклога (п. 5), и до него отказ приходит как 404
// not_found, а не 403: владельцу роутера незачем узнавать по коду ответа,
// что действие вообще существует.
//
// Рядом с miniappOwnerOnlyActions намеренно: «кто нажимает» и «что это
// выполнит на роутере» -- два разных вопроса, и списки у них разные.
var miniappAdminOnlyActions = map[string]bool{
	"opkg_busybox_hold":   true,
	"opkg_busybox_unhold": true,
	"agent_config_get":    true,
	"update_agent_config": true,
	"dns_reset":           true,
	// Пакеты по расписанию (цикл 2, п. 9).
	"opkg_cron_status":       true,
	"opkg_cron_install":      true,
	"opkg_inventory_install": true,
	"opkg_cron_logs":         true,
	"opkg_cron_remove":       true,
	"entware_clean_status":   true,
	"entware_clean_install":  true,
	"entware_clean_run":      true,
	"entware_clean_logs":     true,
	"entware_clean_remove":   true,
	// v0.57: смена порта при блокировке -- сервис на роутере со своим
	// init-скриптом и переносом ручной копии оператора, и отчёт о месте на /opt.
	"porthop_status":  true,
	"porthop_install": true,
	"porthop_remove":  true,
	"porthop_logs":    true,
	"space_report":    true,
}
