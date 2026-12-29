package actions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// cronInitScript is the init script the Entware `cron` package drops in. Its
// presence is our proxy for "crond + crontab are installed and runnable".
const cronInitScript = "/opt/etc/init.d/S10cron"

// ensureCronInstalled makes sure the Entware `cron` package (crond +
// /opt/etc/init.d/S10cron) exists before a managed schedule is written.
//
// Returns installedNow=true only when this call installed the package.
func ensureCronInstalled(ctx context.Context, exec ExecFunc) (installedNow bool, err error) {
	return ensureCronInstalledLocked(ctx, exec, "")
}

// ensureCronInstalledLocked acquires lockDir (when non-empty) around
// `opkg install cron` / `opkg update` so installing cron never races with a
// concurrent opkg upgrade (AGENT-14).
func ensureCronInstalledLocked(ctx context.Context, exec ExecFunc, lockDir string) (installedNow bool, err error) {
	if exec == nil {
		return false, fmt.Errorf("ensure cron: exec not configured")
	}
	if cronPackagePresent(ctx, exec) {
		return false, nil
	}
	if lockDir != "" {
		if err := os.Mkdir(lockDir, 0o755); err != nil {
			if errors.Is(err, os.ErrExist) {
				switch MkdirLockState(lockDir, time.Now(), opkgSharedLockStale) {
				case LockHeld:
					return false, fmt.Errorf("install cron package: %w", errOpkgCronBusy)
				case LockHeldUnknownOwner:
					return false, fmt.Errorf("install cron package: %w", errOpkgLockUnknownOwner)
				case LockAbandoned:
					_ = os.RemoveAll(lockDir)
				}
				err = os.Mkdir(lockDir, 0o755)
			}
			if err != nil {
				return false, fmt.Errorf("install cron package: acquire opkg lock: %w", err)
			}
		}
		_ = os.WriteFile(filepath.Join(lockDir, "pid"), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o644)
		defer os.RemoveAll(lockDir)
	}
	if _, installErr := exec(ctx, "opkg", "install", "cron"); installErr != nil {
		// A fresh Entware install often has no package lists yet, so the first
		// `opkg install` fails with "unknown package". Refresh once and retry.
		if _, updateErr := exec(ctx, "opkg", "update"); updateErr != nil {
			return false, fmt.Errorf("install cron package: opkg install failed (%v) and opkg update failed (%v)", installErr, updateErr)
		}
		if out, retryErr := exec(ctx, "opkg", "install", "cron"); retryErr != nil {
			return false, fmt.Errorf("install cron package: %v\n%s", retryErr, strings.TrimSpace(string(out)))
		}
	}
	if !cronPackagePresent(ctx, exec) {
		return false, fmt.Errorf("install cron package: %s still missing after opkg install cron", cronInitScript)
	}
	return true, nil
}

// cronPackagePresent reports whether the cron init script is installed and
// executable. `test -x` keeps the check to a single, cheap exec.
func cronPackagePresent(ctx context.Context, exec ExecFunc) bool {
	_, err := exec(ctx, "sh", "-c", "test -x "+cronInitScript)
	return err == nil
}
