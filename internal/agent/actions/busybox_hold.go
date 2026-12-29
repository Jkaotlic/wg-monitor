package actions

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

func parseBusyboxStatus(out string) (version string, held, installed bool) {
	for _, record := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n\n") {
		pkg, ver, h, inst := "", "", false, false
		for _, line := range strings.Split(record, "\n") {
			if value, ok := strings.CutPrefix(line, "Package:"); ok {
				pkg = strings.TrimSpace(value)
			}
			if value, ok := strings.CutPrefix(line, "Version:"); ok {
				ver = strings.TrimSpace(value)
			}
			if value, ok := strings.CutPrefix(line, "Status:"); ok {
				fields := strings.Fields(value)
				h = len(fields) == 3 && slices.Contains(strings.Split(fields[1], ","), "hold")
				inst = len(fields) == 3 && fields[0] == "install" && fields[2] == "installed"
			}
		}
		if pkg == "busybox" {
			return ver, h, inst
		}
	}
	return "", false, false
}

func (o *OpkgRunner) acquireOpkgLocks() (string, string, bool) {
	if _, _, ok := o.lockHeldFresh(); ok {
		return "locked", opkgLockHeldText, false
	}
	if err := o.releaseStaleLock(); err != nil {
		return "err", "clear stale lock: " + err.Error(), false
	}
	if err := o.takeLock(); err != nil {
		if text, busy := opkgLockBusyText(err); busy {
			return "locked", text, false
		}
		return "err", "acquire lock: " + err.Error(), false
	}
	return "", "", true
}

// HoldBusybox changes only the package hold flag; it never updates package feeds
// or installs packages. Use the same locks as upgrades, including cron.
func (o *OpkgRunner) HoldBusybox(ctx context.Context) (status, output string) {
	if st, msg, ok := o.acquireOpkgLocks(); !ok {
		return st, msg
	}
	defer o.releaseLock()
	out, err := o.Exec(ctx, "opkg", "flag", "hold", "busybox")
	if err != nil {
		return "err", "Не удалось установить hold BusyBox: " + err.Error() + "\n" + string(out)
	}
	out, err = o.Exec(ctx, "opkg", "status", "busybox")
	if err != nil {
		return "err", "Не удалось проверить hold BusyBox: " + err.Error() + "\n" + string(out)
	}
	if _, held, installed := parseBusyboxStatus(string(out)); held && installed {
		return "ok", "BusyBox: hold подтверждён. Обновление пакета заблокировано; остальные пакеты не изменены."
	}
	return "err", "Hold BusyBox НЕ подтверждён: пакет отсутствует, не установлен или флаг не записан. Защита не подтверждена."
}

// UnholdBusybox clears the hold flag on busybox, upgrades busybox alone under the
// opkg lock, and verifies both package status and /opt/bin/sh execution.
func (o *OpkgRunner) UnholdBusybox(ctx context.Context) (status, output string) {
	if st, msg, ok := o.acquireOpkgLocks(); !ok {
		return st, msg
	}
	defer o.releaseLock()

	out, err := o.Exec(ctx, "opkg", "flag", "user", "busybox")
	if err != nil {
		return "err", "Не удалось снять hold BusyBox: " + err.Error() + "\n" + string(out)
	}
	out, err = o.Exec(ctx, "opkg", "status", "busybox")
	if err != nil {
		return "err", "Не удалось проверить статус BusyBox после снятия hold: " + err.Error() + "\n" + string(out)
	}
	if _, held, installed := parseBusyboxStatus(string(out)); !installed || held {
		return "err", "Снятие hold BusyBox НЕ подтверждено: пакет отсутствует или флаг hold сохранился."
	}

	updateOut, updateErr := o.Exec(ctx, "opkg", "update")
	upd := parseOpkgUpdate(string(updateOut))
	if updateErr != nil && upd.feedsUpdated == 0 {
		return "err", "Hold BusyBox снят, но не удалось обновить списки Entware: " + updateErr.Error() + "\n" + string(updateOut)
	}

	freeKB, totalKB, dfErr := o.dfOpt(ctx)
	if dfErr != nil {
		return "err", "Hold BusyBox снят, но не удалось проверить свободное место на /opt: " + dfErr.Error()
	}
	neededKB := o.estimateInstallSizeKB(ctx, []string{"busybox"})
	if ok, headroomKB := spaceVerdict(freeKB, totalKB, neededKB); !ok {
		return "err", fmt.Sprintf("Hold BusyBox снят, но не хватит места на /opt для обновления BusyBox: нужно %s, свободно %s из %s (порог headroom %s = 10%%).",
			humanKB(neededKB), humanKB(freeKB), humanKB(totalKB), humanKB(headroomKB))
	}

	upCtx, cancelUp := context.WithTimeout(context.WithoutCancel(ctx), opkgUpgradeHardCap)
	upOut, upErr := o.Exec(upCtx, "opkg", "upgrade", "busybox")
	cancelUp()
	if upErr != nil {
		return "err", "Hold BusyBox снят, но обновление BusyBox завершилось с ошибкой: " + upErr.Error() + "\n" + string(upOut)
	}

	out, err = o.Exec(ctx, "opkg", "status", "busybox")
	if err != nil {
		return "err", "Не удалось проверить статус BusyBox после обновления: " + err.Error() + "\n" + string(out)
	}
	ver, held, installed := parseBusyboxStatus(string(out))
	if !installed || held {
		return "err", "Обновление BusyBox не подтверждено: пакет отсутствует или остался на hold."
	}
	if ver == "" {
		ver = "актуальная"
	}

	shOut, shErr := o.Exec(ctx, "/opt/bin/sh", "-c", "echo ok")
	if shErr != nil || !strings.Contains(string(shOut), "ok") {
		errText := "неверный вывод"
		if shErr != nil {
			errText = shErr.Error()
		}
		return "err", "BusyBox обновлён до " + ver + ", но проверка /opt/bin/sh не прошла (" + errText + "): " + string(shOut)
	}

	report := "BusyBox: hold снят, версия " + ver + " подтверждена, /opt/bin/sh работает. Можно обновлять остальные пакеты Entware."
	report = appendFailedFeedsBlock(report, upd.failedFeeds)
	return "ok", report
}
