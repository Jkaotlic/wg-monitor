package actions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/releaseorigin"
	"github.com/Jkaotlic/wg-monitor/internal/releasesig"
	"github.com/Jkaotlic/wg-monitor/pkg/wire"
)

// SelfUpdateRepoBase is the GitHub Releases base URL the agent pulls from.
// Overridable for tests; kept as a var rather than a const so a future fork
// can rebuild with a different default. Tag is appended at call time.
var SelfUpdateRepoBase = "https://github.com/Jkaotlic/wg-monitor/releases/download"

// SelfUpdateExec runs the handful of external commands SelfUpdate's own
// preflight checks need (currently just `df -k /opt`). A package var (like
// SelfUpdateRepoBase above) rather than a Runner field, since SelfUpdate is a
// free function, not a Runner method; tests substitute a fake to avoid
// depending on a real df binary.
var SelfUpdateExec ExecFunc = DefaultExec

// selfUpdateDetectArch resolves the release asset suffix for this host. A
// package var wrapping detectAgentArch so tests running on a dev/CI
// machine's native GOARCH (never arm64 or mipsle in this project's release
// matrix) can fake a supported arch and exercise the rest of SelfUpdate's
// sequence instead of always failing at this first step.
var selfUpdateDetectArch = detectAgentArch

// selfUpdateValidateRepoBase indirects validateSelfUpdateRepoBase so tests
// can substitute a passthrough validator. releaseorigin's checks correctly
// hard-reject every loopback/private-IP origin (httptest.Server always binds
// to 127.0.0.1), which would otherwise make it impossible to drive
// SelfUpdate's real HTTP sequence against a local test server at all.
var selfUpdateValidateRepoBase = validateSelfUpdateRepoBase

// selfUpdateVerifyChecksumsSignature wraps releasesig.VerifyChecksumsSignature
// (see internal/backend/release_verify.go's identical verifyChecksumsSignature
// var for the full rationale): the production signing public key baked into
// internal/releasesig has no matching private key in this repo (the signing
// seed is a GitHub Actions secret), so an accept-path test cannot produce a
// signature the real key would verify without substituting this var for a
// verifier over a locally generated key pair. Production code never
// reassigns it.
var selfUpdateVerifyChecksumsSignature = releasesig.VerifyChecksumsSignature

// selfUpdateStateDir holds the update lock, swap script and its log. A var so
// tests point it at a t.TempDir()-backed sandbox instead of the real
// /opt/var/wg-monitor.
var selfUpdateStateDir = "/opt/var/wg-monitor"

// selfUpdateBinPath is the live agent binary SelfUpdate ultimately replaces —
// SelfUpdate itself only ever writes selfUpdateBinPath+".new"; the actual
// swap to this path happens later, inside the detached swap script. A var so
// tests write to a t.TempDir()-backed path instead of the real
// /opt/bin/wg-monitor, and can assert it stays byte-for-byte untouched when
// SelfUpdate fails before ever handing off to that script.
var selfUpdateBinPath = "/opt/bin/wg-monitor"

const (
	maxSelfUpdateChecksumsSize = 1 << 20
	maxSelfUpdateSignatureSize = 4 << 10
	maxSelfUpdateArtifactSize  = 64 << 20
	// selfUpdateEstimatedBinaryKB is the disk-space preflight's estimate of
	// the new binary's size — deliberately NOT maxSelfUpdateArtifactSize
	// (that constant is the HTTP download's hard safety cap, guarding
	// against a corrupted/oversized CDN response; it has never reflected an
	// actual release size). Real agent binaries are UPX-packed and land
	// around 2.1 MB (measured from the v0.14.3 release assets); 8 MB is
	// ~4x that, generous slack for the binary growing over future releases
	// without demanding space no real update will ever need. Routers with
	// small Entware /opt partitions (100-250 MB is typical on Keenetic)
	// were being refused updates over a 64 MB estimate ~32x too large — see
	// docs/superpowers/specs/2026-07-13-self-update-space-check-realistic-estimate-design.md.
	selfUpdateEstimatedBinaryKB = 8192
	// selfUpdateMinFreeRatioPct is the same "≥10% of the partition must
	// stay free post-write" floor OpkgRunner.SmartUpgrade's df -k /opt check
	// (opkg.go) uses, applied here to the estimated agent binary size
	// instead of an opkg package set.
	selfUpdateMinFreeRatioPct = 10
	// selfUpdateMaxHeadroomKB -- потолок запаса: 8 МБ хватает любому разделу,
	// чтобы пережить запись бинаря в пару мегабайт и не остаться без места.
	selfUpdateMaxHeadroomKB = 8192
	// selfUpdateMinHeadroomKB -- пол запаса: на совсем тесном /opt десять
	// процентов вырождаются в пару сотен килобайт, и защита перестаёт
	// защищать.
	selfUpdateMinHeadroomKB = 2048
)

// SelfUpdate downloads the agent binary for the given release tag, verifies
// its SHA-256 against checksums.txt from the same release, writes it to
// /opt/bin/wg-monitor.new, and spawns a detached shell script that swaps the
// binary and restarts the agent via S99wg-monitor. The current process
// returns "ok" BEFORE the swap occurs so the backend gets a CommandResult
// ack via /v1/cmd/result before the running agent is killed; the wizard
// then polls for the next heartbeat's agent_version to confirm the flip.
//
// currentVersion is the agent's own running version (e.g. main.Version),
// used only for the downgrade guard below; an empty value skips that guard
// (nothing to compare against). allowDowngrade overrides it.
//
// Before any of the above: version must not rank below currentVersion
// (isSelfUpdateDowngrade) unless allowDowngrade is set, and — after the
// small checksums.txt/signature fetch but before streaming the ≤64 MB
// binary — /opt must have enough free space (checkSelfUpdateFreeSpace).
// Both guards leave the installed binary and running agent untouched.
//
// On any failure prior to spawning the swap script, the running agent is
// left untouched on the old binary.
//
// Источник (v0.45). Выпуск качается с адреса команды -- обычно зеркала на
// нашем бэкенде. На 503 или 429 агент ждёт Retry-After с разбросом (до
// 5 минут на всё, с запасом до срока действия) и повторяет. Если бэкенд так и
// не отдал выпуск (занят, 5xx, 404, сеть -- уже после запасного IP), тот же
// выпуск берётся с GitHub (SelfUpdateRepoBase) с той же проверкой подписи и
// sha256. Вывод называет источник. Если не вышло и там, а бэкенд был занят,
// ошибка начинается с wire.SelfUpdateBusyMarker -- попытку бэкенд не засчитает.
func SelfUpdate(ctx context.Context, version, currentVersion string, allowDowngrade bool, repoBaseOpt ...string) (string, error) {
	validVersion, err := releaseorigin.ValidateReleaseTag(version)
	if err != nil {
		return "", fmt.Errorf("self_update: %w", err)
	}
	version = validVersion

	// AGENT-01: жёсткий пол. Версию из эпохи до подписи выпусков агент не
	// ставит никогда -- allow_downgrade приходит от бэкенда и этот пол не
	// снимает: иначе скомпрометированный бэкенд раздаёт парку бинарь без
	// подписи. Проверка до любой сети.
	if !releasesig.SignatureRequiredForVersion(version) {
		return "", fmt.Errorf("self_update: refusing %s: releases older than the signature floor are unsigned and never installed", version)
	}

	if !allowDowngrade && isSelfUpdateDowngrade(version, currentVersion) {
		return "", fmt.Errorf("self_update: target version %s is older than the running %s — pass allow_downgrade to override", version, currentVersion)
	}

	arch, err := selfUpdateDetectArch()
	if err != nil {
		return "", err
	}

	assetName := "wg-monitor-agent-linux-" + arch
	repoBase := SelfUpdateRepoBase
	if len(repoBaseOpt) > 0 && strings.TrimSpace(repoBaseOpt[0]) != "" {
		repoBase = strings.TrimSpace(repoBaseOpt[0])
	}
	trustedBackendURL := ""
	if len(repoBaseOpt) > 2 {
		trustedBackendURL = strings.TrimSpace(repoBaseOpt[2])
	}
	repoBase, err = selfUpdateValidateRepoBase(repoBase, trustedBackendURL)
	if err != nil {
		return "", fmt.Errorf("self_update: %w", err)
	}
	lock, err := lockSelfUpdate()
	if err != nil {
		return "", err
	}
	// The swap shell inherits this file description. Closing our descriptor
	// leaves the lock held until the shell finishes the health check.
	defer lock.Close()

	primary := &selfUpdateSource{
		name:   "backend",
		base:   repoBase,
		client: newSelfUpdateHTTPClient(),
	}
	if len(repoBaseOpt) > 1 && strings.TrimSpace(repoBaseOpt[1]) != "" {
		primary.fallback, primary.fallbackLabel = httpClientForPinnedRepoHost(repoBase, strings.TrimSpace(repoBaseOpt[1]), 60, nil)
	}
	github := strings.TrimRight(strings.TrimSpace(SelfUpdateRepoBase), "/")
	source := primary.name
	if strings.TrimRight(repoBase, "/") == github {
		// Команда и так ведёт на GitHub: запасного пути нет, ждать «занято»
		// у чужого CDN незачем.
		primary.name, source = "github", "github"
		if err := selfUpdateFrom(ctx, primary, version, assetName); err != nil {
			return "", err
		}
	} else {
		primary.busy = newSelfUpdateBusyWait(ctx)
		backendErr := selfUpdateFrom(ctx, primary, version, assetName)
		if backendErr != nil {
			if !selfUpdateShouldFallBack(ctx, backendErr) {
				return "", backendErr
			}
			// Наш бэкенд выпуск так и не отдал -- тот же выпуск с GitHub.
			// Проверка ровно та же: подпись checksums.txt и sha256 бинаря.
			gh := &selfUpdateSource{name: "github", base: github, client: newSelfUpdateHTTPClient()}
			if ghErr := selfUpdateFrom(ctx, gh, version, assetName); ghErr != nil {
				if selfUpdateIsBusy(backendErr) && selfUpdateIsFetchError(ghErr) {
					// Роутер не виноват: прокси занят, а GitHub отсюда не
					// достать. Маркер -- чтобы бэкенд не засчитал попытку.
					return "", fmt.Errorf("%s: backend: %v; github: %v", wire.SelfUpdateBusyMarker, backendErr, ghErr)
				}
				// GitHub первым: причина провала -- его, бэкенд лишь пояснение.
				return "", fmt.Errorf("github: %v; backend: %v", ghErr, backendErr)
			}
			source = "github (backend: " + truncateSelfUpdateReason(backendErr.Error()) + ")"
		}
	}

	binPath := selfUpdateBinPath
	tmpPath := binPath + ".new"
	scriptPath := selfUpdateSwapScriptPath()
	script := selfUpdateSwapScript(binPath, SelfUpdateReportOKPath(), SelfUpdateReportRejectedPath(), selfUpdateTargetWritesReportMarker(version))
	if err := writeSelfUpdateSwapScript(scriptPath, script); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("write %s: %w", scriptPath, err)
	}

	if err := launchSelfUpdateSwap(scriptPath, lock); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}

	return fmt.Sprintf("%s verified via %s, swap scheduled in ~3s", version, source), nil
}

// selfUpdateSource -- откуда качается выпуск: наше зеркало на бэкенде или
// GitHub. busy не nil -- на 503 или 429 ждать Retry-After и повторять.
type selfUpdateSource struct {
	name          string
	base          string
	client        *http.Client
	fallback      *http.Client
	fallbackLabel string
	busy          *selfUpdateBusyWait
}

// selfUpdateFrom качает checksums.txt (+ подпись), проверяет их, затем
// бинарь в selfUpdateBinPath+".new" и сверяет его sha256. Проверки одни и те
// же для любого источника: подписанный сумм-файл -- единственное, чему
// верим, откуда бы он ни пришёл. Неудачи скачивания обёрнуты
// selfUpdateFetchError -- только они дают право уйти на запасной источник.
func selfUpdateFrom(ctx context.Context, src *selfUpdateSource, version, assetName string) error {
	binURL, sumsURL := selfUpdateURLs(version, assetName, src.base)

	// Download checksums.txt first (small file, safe to buffer in memory).
	var sumsBody []byte
	err := src.retryBusy(ctx, func() error {
		var err error
		sumsBody, err = httpGetWithFallback(ctx, src.client, src.fallback, sumsURL, src.fallbackLabel, maxSelfUpdateChecksumsSize)
		return err
	})
	if err != nil {
		return &selfUpdateFetchError{fmt.Errorf("download checksums.txt: %w", err)}
	}
	if releasesig.SignatureRequiredForVersion(version) {
		var sigBody []byte
		err := src.retryBusy(ctx, func() error {
			var err error
			sigBody, err = httpGetWithFallback(ctx, src.client, src.fallback, sumsURL+".sig", src.fallbackLabel, maxSelfUpdateSignatureSize)
			return err
		})
		if err != nil {
			return &selfUpdateFetchError{fmt.Errorf("download checksums.txt.sig: %w", err)}
		}
		if err := selfUpdateVerifyChecksumsSignature(sumsBody, sigBody); err != nil {
			return fmt.Errorf("verify checksums.txt signature: %w", err)
		}
	}
	// AGENT-02: подписанный файл должен быть именно этого выпуска, а не
	// старого подписанного, выложенного под новым тегом.
	if err := releasesig.VerifyVersionBinding(sumsBody, version); err != nil {
		return err
	}
	wantSha, ok := parseChecksum(string(sumsBody), assetName)
	if !ok {
		return fmt.Errorf("checksums.txt: no entry for %s", assetName)
	}

	if err := checkSelfUpdateFreeSpace(ctx); err != nil {
		return err
	}

	// Stream the binary directly to disk — never load 64 MB into RAM.
	// Critical on MIPSLE routers where total RAM is ≤64 MB.
	tmpPath := selfUpdateBinPath + ".new"
	var gotSha string
	err = src.retryBusy(ctx, func() error {
		var err error
		gotSha, err = httpGetToFileWithFallback(ctx, src.client, src.fallback, binURL, src.fallbackLabel, tmpPath, maxSelfUpdateArtifactSize)
		return err
	})
	if err != nil {
		return &selfUpdateFetchError{fmt.Errorf("download %s: %w", assetName, err)}
	}
	if !strings.EqualFold(gotSha, wantSha) {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("sha256 mismatch: want %s got %s", shortSha(wantSha), shortSha(gotSha))
	}
	return nil
}

func shortSha(s string) string {
	if len(s) > 16 {
		return s[:16]
	}
	return s
}

// Ожидание «прокси занят». Бюджет -- 5 минут на все файлы вместе; запас
// selfUpdateFallbackReserve до срока действия остаётся на скачивание с
// GitHub. Всё -- переменные ради тестов.
var (
	selfUpdateBusyBudget      = 5 * time.Minute
	selfUpdateFallbackReserve = 2 * time.Minute
	selfUpdateSleep           = sleepCtx
)

const (
	selfUpdateDefaultRetryAfter = 15 * time.Second
	selfUpdateMaxRetryAfter     = 60 * time.Second
)

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// selfUpdateBusyWait -- сколько ещё можно прождать у занятого прокси.
type selfUpdateBusyWait struct {
	ctx   context.Context
	spent time.Duration
}

func newSelfUpdateBusyWait(ctx context.Context) *selfUpdateBusyWait {
	return &selfUpdateBusyWait{ctx: ctx}
}

// take резервирует паузу wait, если она влезает и в бюджет, и в срок
// действия с запасом на запасной путь.
func (b *selfUpdateBusyWait) take(wait time.Duration) bool {
	if b.spent+wait > selfUpdateBusyBudget {
		return false
	}
	if deadline, ok := b.ctx.Deadline(); ok && time.Until(deadline)-wait < selfUpdateFallbackReserve {
		return false
	}
	b.spent += wait
	return true
}

// retryBusy повторяет fn при 503 или 429, пока бюджет позволяет ждать.
// Пауза -- Retry-After с разбросом до половины сверху: повторы не идут толпой.
func (s *selfUpdateSource) retryBusy(ctx context.Context, fn func() error) error {
	for {
		err := fn()
		var he *selfUpdateHTTPError
		if err == nil || s.busy == nil || !errors.As(err, &he) || !he.proxyBusy() {
			return err
		}
		wait := parseSelfUpdateRetryAfter(he.RetryAfter)
		if half := int64(wait / 2); half > 0 {
			wait += time.Duration(mathrand.Int64N(half)) // #nosec G404 -- разброс повторов, не секрет
		}
		if !s.busy.take(wait) {
			return err
		}
		if selfUpdateSleep(ctx, wait) != nil {
			return err
		}
	}
}

// parseSelfUpdateRetryAfter понимает Retry-After в секундах (так отвечает
// наш прокси). Непонятное -- умолчание, слишком долгое -- потолок.
func parseSelfUpdateRetryAfter(v string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return selfUpdateDefaultRetryAfter
	}
	d := time.Duration(n) * time.Second
	if d < time.Second {
		return time.Second
	}
	if d > selfUpdateMaxRetryAfter {
		return selfUpdateMaxRetryAfter
	}
	return d
}

// selfUpdateHTTPError -- ответ не 200. Текст прежний («HTTP 503 for <url>»):
// его разбирает бэкенд (deployFailureText, признак «занято» у старых агентов).
type selfUpdateHTTPError struct {
	Status     int
	URL        string
	RetryAfter string
}

func (e *selfUpdateHTTPError) Error() string { return fmt.Sprintf("HTTP %d for %s", e.Status, e.URL) }

// selfUpdateFetchError -- файл выпуска не скачался (в отличие от «скачался,
// но не прошёл проверку»).
type selfUpdateFetchError struct{ err error }

func (e *selfUpdateFetchError) Error() string { return e.err.Error() }
func (e *selfUpdateFetchError) Unwrap() error { return e.err }

func selfUpdateIsFetchError(err error) bool {
	var fe *selfUpdateFetchError
	return errors.As(err, &fe)
}

// selfUpdateIsBusy -- наш прокси так и остался занят.
func selfUpdateIsBusy(err error) bool {
	var he *selfUpdateHTTPError
	return selfUpdateIsFetchError(err) && errors.As(err, &he) && he.proxyBusy()
}

func (e *selfUpdateHTTPError) proxyBusy() bool {
	return e.Status == http.StatusServiceUnavailable || e.Status == http.StatusTooManyRequests
}

// selfUpdateShouldFallBack -- можно ли после этой неудачи бэкенда идти на
// GitHub: занят после бюджета, 5xx, 404, 429 или сетевая ошибка (уже после
// запасного IP). Провал проверки подписи или sha256, нехватка места, лишний
// размер -- нет: это ответ по существу, и с другого источника он не станет
// лучше, а оператор должен его увидеть.
func selfUpdateShouldFallBack(ctx context.Context, err error) bool {
	if ctx.Err() != nil || !selfUpdateIsFetchError(err) {
		return false
	}
	if strings.Contains(err.Error(), "response too large") {
		return false
	}
	var he *selfUpdateHTTPError
	if errors.As(err, &he) {
		return he.Status == http.StatusNotFound || he.Status == http.StatusTooManyRequests || he.Status >= http.StatusInternalServerError
	}
	return true
}

func truncateSelfUpdateReason(s string) string {
	const maxLen = 300
	if len(s) <= maxLen {
		return s
	}
	return strings.ToValidUTF8(s[:maxLen], "") + "…"
}

func validateSelfUpdateRepoBase(repoBase, trustedBackendURL string) (string, error) {
	return releaseorigin.ValidateRepoBaseForBackendURL(repoBase, []string{
		SelfUpdateRepoBase,
		releaseorigin.DefaultBackendMirrorBase,
	}, trustedBackendURL)
}

func selfUpdateSwapScriptPath() string {
	return selfUpdateStateDir + "/self-update-swap.sh"
}

func writeSelfUpdateSwapScript(path, script string) error {
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		return err
	}
	_ = os.Chmod(path, 0o700)
	return nil
}

func launchSelfUpdateSwap(scriptPath string, lock *os.File) error {
	logPath := selfUpdateStateDir + "/self-update-swap.log"
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err == nil {
		defer logFile.Close()
	}

	cmd := selfUpdateSwapCommand(scriptPath)
	cmd.ExtraFiles = []*os.File{lock} // Go maps the first inherited file to fd 3.
	if logFile != nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("spawn swap script: %w", err)
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// selfUpdateSwapCommand builds the exec.Cmd that runs the swap script. A
// package var (default: `sh scriptPath`) so tests substitute a harmless,
// always-present process instead of depending on a POSIX shell being
// resolvable wherever `go test` runs — this test binary re-invoked with a
// no-op test filter (`-test.run=^$`) is the standard portable stand-in (see
// os/exec's own test suite for the same trick).
var selfUpdateSwapCommand = func(scriptPath string) *exec.Cmd {
	return exec.Command("sh", scriptPath)
}

func selfUpdateURLs(version, assetName, repoBase string) (binURL, sumsURL string) {
	base := strings.TrimRight(repoBase, "/")
	return base + "/" + version + "/" + assetName, base + "/" + version + "/checksums.txt"
}

// detectAgentArch maps GOARCH to the asset suffix produced by the release
// workflow (arm64, mipsle). Returns an error on any other arch so that a
// self_update command sent to a non-Keenetic target fails fast instead of
// downloading the wrong binary.
func detectAgentArch() (string, error) {
	switch runtime.GOARCH {
	case "arm64":
		return "arm64", nil
	case "mipsle":
		return "mipsle", nil
	default:
		return "", fmt.Errorf("self_update: unsupported GOARCH %q (expected arm64 or mipsle)", runtime.GOARCH)
	}
}

// isSelfUpdateDowngrade reports whether target ranks strictly below current
// in this project's release-tag order (major.minor.patch, then RC number).
// Delegates to releasesig.CompareReleaseTags — already an agent-side
// dependency for SignatureRequiredForVersion/VerifyChecksumsSignature —
// rather than adding a third local copy of the same rank/compare pair
// already duplicated in internal/backend/dashboard_handler.go
// (compareDashboardReleaseTags, used by the wizard deploy paths' own
// isVersionDowngrade). See CompareReleaseTags's doc comment for why
// golang.org/x/mod/semver is deliberately not used here either (it would
// rank "-rc9" after "-rc10").
//
// An empty target or current is never a downgrade: current is empty when
// the running binary's version wasn't wired in (defensive default — should
// not happen in practice, main.Version always has a value), and an
// unparseable tag on either side means "cannot determine" rather than
// "reject" — self_update must not refuse to run over a version string whose
// shape it doesn't recognize.
func isSelfUpdateDowngrade(target, current string) bool {
	target = strings.TrimSpace(target)
	current = strings.TrimSpace(current)
	if target == "" || current == "" {
		return false
	}
	cmp, ok := releasesig.CompareReleaseTags(target, current)
	return ok && cmp < 0
}

// checkSelfUpdateFreeSpace runs `df -k /opt` (via SelfUpdateExec, so tests
// can fake it) and refuses to proceed if writing another
// selfUpdateEstimatedBinaryKB-sized binary to /opt/bin/wg-monitor.new would
// leave less than selfUpdateMinFreeRatioPct of the partition free —
// mirroring OpkgRunner.SmartUpgrade's own df -k /opt safety check (opkg.go).
// Unlike SmartUpgrade's per-package Installed-Size estimate (opkg has no
// fixed upper bound on an upgrade's total size), the "needed" size here is a
// simple constant: real release binaries vary little in size release to
// release, so a fixed realistic estimate (see selfUpdateEstimatedBinaryKB's
// doc comment) serves just as well as a per-asset total, without needing to
// probe the actual release first.
func checkSelfUpdateFreeSpace(ctx context.Context) error {
	out, err := SelfUpdateExec(ctx, "df", "-k", "/opt")
	if err != nil {
		return fmt.Errorf("self_update: df /opt: %w", err)
	}
	freeKB, totalKB, err := parseDfOptOutput(out)
	if err != nil {
		return fmt.Errorf("self_update: df /opt: %w", err)
	}
	neededKB := int64(selfUpdateEstimatedBinaryKB)
	headroomKB := selfUpdateHeadroomKB(totalKB)
	if freeKB-neededKB < headroomKB {
		return fmt.Errorf("self_update: insufficient /opt space: %d KB free, need %d KB for the new binary plus %d KB headroom (%d KB total)",
			freeKB, neededKB, headroomKB, totalKB)
	}
	return nil
}

// selfUpdateHeadroomKB -- сколько места обязано остаться свободным ПОСЛЕ
// записи нового бинаря.
//
// Запас защищает раздел от заполнения под ноль: агенту нужно место под логи,
// базу и временные файлы. Причин расти вместе с размером раздела у него нет,
// а прежняя формула брала ровно 10% от него -- и получалась тем строже, чем
// больше /opt. На разделе в 250 МБ она требовала 25 МБ запаса плюс 8 МБ под
// бинарь, чтобы записать файл в два мегабайта: роутер с большим, но плотно
// занятым /opt не мог обновиться вовсе.
//
// Поэтому те же 10%, но с потолком: больше selfUpdateMaxHeadroomKB запаса не
// нужно никакому разделу, а меньше selfUpdateMinHeadroomKB не спасает от
// заполнения даже маленький.
func selfUpdateHeadroomKB(totalKB int64) int64 {
	h := totalKB * selfUpdateMinFreeRatioPct / 100
	if h > selfUpdateMaxHeadroomKB {
		return selfUpdateMaxHeadroomKB
	}
	if h < selfUpdateMinHeadroomKB {
		return selfUpdateMinHeadroomKB
	}
	return h
}

// AGENT-12: таймауты скачивания. Прежний http.Client{Timeout: 60s} был
// потолком на ВЕСЬ запрос: бинарь в десятки мегабайт по медленному LTE не
// успевал никогда. Теперь соединение, TLS и заголовки ответа ограничены
// каждый своим сроком, тело -- простоем (нет ни байта selfUpdateIdleTimeout),
// а общий потолок -- ctx команды (actionTimeoutOverrides["self_update"]).
var (
	selfUpdateIdleTimeout   = 60 * time.Second
	selfUpdateHeaderTimeout = 60 * time.Second
	selfUpdateDialTimeout   = 30 * time.Second
)

// errSelfUpdateStalled -- тело перестало идти. Текст содержит "timeout":
// isSelfUpdateTransportError считает это сетевой бедой (запасной IP/GitHub).
var errSelfUpdateStalled = errors.New("download stalled: no data within the idle timeout")

func newSelfUpdateHTTPClient() *http.Client {
	return &http.Client{Transport: newSelfUpdateTransport(nil)}
}

func newSelfUpdateTransport(dialContext func(ctx context.Context, network, addr string) (net.Conn, error)) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	if dialContext == nil {
		dialContext = (&net.Dialer{Timeout: selfUpdateDialTimeout, KeepAlive: 30 * time.Second}).DialContext
	}
	t.DialContext = dialContext
	t.TLSHandshakeTimeout = 30 * time.Second
	t.ResponseHeaderTimeout = selfUpdateHeaderTimeout
	return t
}

// idleBody -- тело ответа, каждое чтение которого продлевает срок простоя.
type idleBody struct {
	r     io.Reader
	timer *time.Timer
	idle  time.Duration
}

func (b *idleBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if n > 0 {
		b.timer.Reset(b.idle)
	}
	return n, err
}

// selfUpdateDo выполняет GET с отсечкой по простою тела. Вызывающий обязан
// вызвать done() после чтения; stalled(err) переводит ошибку чтения,
// вызванную простоем, в errSelfUpdateStalled.
func selfUpdateDo(ctx context.Context, c *http.Client, rawURL string) (resp *http.Response, body io.Reader, done func(), stalled func(error) error, err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	idle := selfUpdateIdleTimeout
	timer := time.AfterFunc(idle, func() { cancel(errSelfUpdateStalled) })
	done = func() { timer.Stop(); cancel(nil) }
	stalled = func(e error) error {
		if e != nil && errors.Is(context.Cause(ctx), errSelfUpdateStalled) {
			return fmt.Errorf("%w (i/o timeout)", errSelfUpdateStalled)
		}
		return e
	}
	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		done()
		return nil, nil, nil, nil, err
	}
	resp, err = c.Do(req)
	if err != nil {
		err = stalled(err)
		done()
		return nil, nil, nil, nil, err
	}
	timer.Reset(idle)
	return resp, &idleBody{r: resp.Body, timer: timer, idle: idle}, done, stalled, nil
}

func httpGet(ctx context.Context, c *http.Client, url string) ([]byte, error) {
	return httpGetLimited(ctx, c, url, maxSelfUpdateArtifactSize)
}

func httpGetLimited(ctx context.Context, c *http.Client, url string, maxBytes int64) ([]byte, error) {
	resp, rbody, done, stalled, err := selfUpdateDo(ctx, c, url)
	if err != nil {
		return nil, err
	}
	defer done()
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, &selfUpdateHTTPError{Status: resp.StatusCode, URL: url, RetryAfter: resp.Header.Get("Retry-After")}
	}
	body, err := io.ReadAll(io.LimitReader(rbody, maxBytes+1))
	if err != nil {
		return nil, stalled(err)
	}
	if int64(len(body)) > maxBytes {
		return nil, fmt.Errorf("response too large: exceeds %d bytes", maxBytes)
	}
	return body, nil
}

// httpGetToFile streams the response body to dst+".tmp", computing sha256 in
// the same pass, then atomically renames to dst. Returns the sha256 hex.
// Avoids loading large binaries into RAM — critical for 64 MB agents on
// MIPSLE routers with ≤64 MB total memory.
func httpGetToFile(ctx context.Context, c *http.Client, rawURL, dst string, maxBytes int64) (sha256hex string, err error) {
	resp, rbody, done, stalled, err := selfUpdateDo(ctx, c, rawURL)
	if err != nil {
		return "", err
	}
	defer done()
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", &selfUpdateHTTPError{Status: resp.StatusCode, URL: rawURL, RetryAfter: resp.Header.Get("Retry-After")}
	}

	tmp := dst + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return "", err
	}

	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, h), io.LimitReader(rbody, maxBytes+1))
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return "", stalled(copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return "", closeErr
	}
	if n > maxBytes {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("response too large: exceeds %d bytes", maxBytes)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func httpGetWithFallback(ctx context.Context, primary, fallback *http.Client, url, fallbackLabel string, maxBytes ...int64) ([]byte, error) {
	limit := int64(maxSelfUpdateArtifactSize)
	if len(maxBytes) > 0 && maxBytes[0] > 0 {
		limit = maxBytes[0]
	}
	body, err := httpGetLimited(ctx, primary, url, limit)
	if err == nil {
		return body, nil
	}
	if fallback == nil || strings.TrimSpace(fallbackLabel) == "" || !isSelfUpdateTransportError(err) {
		return nil, err
	}
	body, fallbackErr := httpGetLimited(ctx, fallback, url, limit)
	if fallbackErr != nil {
		return nil, fmt.Errorf("%w; retry via %s failed: %w", err, fallbackLabel, fallbackErr)
	}
	return body, nil
}

func httpGetToFileWithFallback(ctx context.Context, primary, fallback *http.Client, rawURL, fallbackLabel, dst string, maxBytes int64) (string, error) {
	sha, err := httpGetToFile(ctx, primary, rawURL, dst, maxBytes)
	if err == nil {
		return sha, nil
	}
	if fallback == nil || strings.TrimSpace(fallbackLabel) == "" || !isSelfUpdateTransportError(err) {
		return "", err
	}
	sha, fallbackErr := httpGetToFile(ctx, fallback, rawURL, dst, maxBytes)
	if fallbackErr != nil {
		return "", fmt.Errorf("%w; retry via %s failed: %w", err, fallbackLabel, fallbackErr)
	}
	return sha, nil
}

func isSelfUpdateTransportError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	for _, needle := range []string{
		"lookup ",
		"no such host",
		"server misbehaving",
		"temporary failure",
		"i/o timeout",
		"timeout",
		"deadline exceeded",
		"network is unreachable",
		"no route to host",
		"connection refused",
		"connection reset",
		"connection aborted",
		"tls handshake timeout",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func httpClientForPinnedRepoHost(repoBase, resolveIP string, timeoutSec int, dial func(network, addr string) (net.Conn, error)) (*http.Client, string) {
	ip := strings.TrimSpace(resolveIP)
	if net.ParseIP(ip) == nil {
		return nil, ""
	}
	u, err := url.Parse(strings.TrimSpace(repoBase))
	if err != nil || u.Hostname() == "" {
		return nil, ""
	}
	repoHost := strings.ToLower(u.Hostname())
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	dialer := &net.Dialer{Timeout: time.Duration(timeoutSec) * time.Second}
	transport := newSelfUpdateTransport(nil)
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil || !strings.EqualFold(host, repoHost) {
			return dialer.DialContext(ctx, network, addr)
		}
		pinnedAddr := net.JoinHostPort(ip, port)
		if dial == nil {
			return dialer.DialContext(ctx, network, pinnedAddr)
		}
		return dial(network, pinnedAddr)
	}
	// Без общего Timeout (AGENT-12): простой тела режет selfUpdateDo, всё
	// остальное -- транспорт и ctx команды.
	transport.ResponseHeaderTimeout = time.Duration(timeoutSec) * time.Second
	return &http.Client{Transport: transport}, ip
}

// parseChecksum picks the SHA-256 hex for asset `name` from a checksums.txt
// where every line is "<hex>  <filename>" (two spaces, GNU sha256sum
// format). Returns ("", false) if no line matches.
func parseChecksum(body, name string) (string, bool) {
	for _, line := range strings.Split(body, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if fields[len(fields)-1] == name {
			return fields[0], true
		}
	}
	return "", false
}

// selfUpdateReportMarkerFromVersion -- с этой версии агент кладёт метку
// первого успешного отчёта (AGENT-11). Цель старше метку не пишет: скрипт
// замены для неё проверяет только «процесс жив», иначе откат на старую
// версию всегда откатывался бы обратно.
const selfUpdateReportMarkerFromVersion = "v0.46.0-rc0"

// SelfUpdateReportOKPath -- метка «новый бинарь отчитался». Её стирает
// скрипт замены перед запуском, пишет репортёр после первого успешного
// отчёта процесса.
func SelfUpdateReportOKPath() string {
	return selfUpdateStateDir + "/report-ok"
}

// SelfUpdateReportRejectedPath -- метка «бэкенд явно отверг отчёт» (4xx:
// авторизация, проверка формы). Сеть и 5xx её не ставят.
func SelfUpdateReportRejectedPath() string {
	return selfUpdateStateDir + "/report-rejected"
}

func selfUpdateTargetWritesReportMarker(version string) bool {
	cmp, ok := releasesig.CompareReleaseTags(version, selfUpdateReportMarkerFromVersion)
	return ok && cmp >= 0
}

// selfUpdateSwapScript -- замена бинаря и откат (AGENT-11):
//   - .bak делается заново; не вышло -- новый бинарь не ставится (устаревший
//     .bak откатил бы на позапрошлую версию);
//   - откат, если новый процесс упал в первые 60 с;
//   - для целей с метками (>= v0.46) ещё откат, если бэкенд ЯВНО отверг
//     отчёты нового бинаря (метка report-rejected: 4xx) и успешного отчёта
//     (report-ok) так и не было за 5 минут. Нет меток -- бэкенд или сеть
//     недоступны, это не вина бинаря: он остаётся (иначе авария бэкенда
//     откатывала бы весь парк), а .bak сохраняется;
//   - после подтверждения работоспособности .bak удаляется.
func selfUpdateSwapScript(binPath, reportMarker, rejectedMarker string, requireReport bool) string {
	prepareReports := ""
	settled := `[ $_i -ge 12 ]`
	verdict := ""
	quote := func(path string) string { return "'" + strings.ReplaceAll(path, "'", "'\\''") + "'" }
	if requireReport {
		prepareReports = `report_ok=` + quote(reportMarker) + `
report_rejected=` + quote(rejectedMarker) + `
if ! rm -f "$report_ok" "$report_rejected"; then
	rm -f "$candidate"
	start_agent
	exit 1
fi
`
		settled = `[ $_i -ge 12 ] && [ -f "$report_ok" ]`
		verdict = `if [ ! -f "$report_ok" ] && [ -f "$report_rejected" ]; then
	rollback
fi
`
	}
	return `#!/bin/sh
export PATH="${SELF_UPDATE_PATH:-/opt/bin:/opt/sbin:/usr/sbin:/usr/bin:/sbin:/bin}"
bin=` + quote(binPath) + `
candidate="$bin.new"
backup="$bin.bak"

# The init script may fork the agent. Its children must not keep the lock.
start_agent() {
	/opt/etc/init.d/S99wg-monitor start 3>&-
}
stop_agent() {
	/opt/etc/init.d/S99wg-monitor stop 3>&- 2>/dev/null
	killall -9 wg-monitor 2>/dev/null
}
is_running() {
	# Check the installed executable inode, independent of argv and procps
	# applets. An old instance still running from the replaced inode differs.
	for exe in /proc/[0-9]*/exe; do
		if [ "$exe" -ef "$bin" ]; then
			return 0
		fi
	done
	return 1
}

sleep 3
if [ ! -f "$candidate" ] || ! chmod 755 "$candidate"; then
	echo "self-update: cannot prepare staged binary" >&2
	rm -f "$candidate"
	exit 1
fi
if [ -d "$backup" ] || ! cp -p "$bin" "$backup.tmp" || ! mv -f "$backup.tmp" "$backup"; then
	echo "self-update: cannot prepare fresh backup" >&2
	rm -f "$candidate" "$backup.tmp"
	exit 1
fi

stop_agent
sleep 1
` + prepareReports + `if ! mv -f "$candidate" "$bin"; then
	rm -f "$candidate"
	start_agent
	exit 1
fi
start_agent

rollback() {
	stop_agent
	if ! mv -f "$backup" "$bin"; then
		start_agent
		exit 1
	fi
	start_agent
}
# Poll every 5 s: crash within the first 60 s (12 ticks) rolls back; with
# report markers keep watching up to 300 s for report-ok / report-rejected.
_i=0
while [ $_i -lt 60 ]; do
	sleep 5
	_i=$((_i + 1))
	if [ $_i -le 12 ] && ! is_running; then
		rollback
		exit $?
	fi
	if ` + settled + ` && is_running; then
		rm -f "$backup"
		exit $?
	fi
done
` + verdict
}
