package actions

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/agent/dnsref"
)

// replayDNSExec отдаёт РАЗНЫЕ конфиги на последовательные `show running-config`:
// первый -- состояние до правки, второй -- после. Существующий fakeDNSExec для
// этого не годится, он всегда возвращает одно и то же, и проверка «строка
// действительно появилась» на нём зеленела бы всегда — то есть была бы фикцией.
type replayDNSExec struct {
	configs []string // по одному на каждый последующий read
	reads   int
	calls   []string
	failOn  map[string]bool
}

func (f *replayDNSExec) exec(_ context.Context, name string, args ...string) ([]byte, error) {
	if name != "ndmc" || len(args) != 2 || args[0] != "-c" {
		return nil, fmt.Errorf("unexpected exec: %s %v", name, args)
	}
	cmd := args[1]
	if cmd == "show running-config" {
		i := f.reads
		if i >= len(f.configs) {
			i = len(f.configs) - 1
		}
		f.reads++
		return []byte(f.configs[i]), nil
	}
	f.calls = append(f.calls, cmd)
	if f.failOn[cmd] {
		return []byte("ndmc: rejected"), fmt.Errorf("command rejected")
	}
	return nil, nil
}

// Конфиг «после» в форме, отличной от той, которой мы просили: KeenOS дописал
// порт :853. Решение оператора 13.09 («делаем по факту») требует, чтобы такую
// строку проверка УЗНАЛА, а не сочла пропажей.
func configAfterApplyWithPorts(omit ...string) string {
	var b strings.Builder
	b.WriteString("! configuration\ndns-proxy\n")
	for _, line := range dnsref.ReferenceDoTLines() {
		if slices.Contains(omit, dnsServerID(line)) {
			continue
		}
		f := strings.Fields(line)
		// "tls upstream <host> ..." -> "tls upstream <host>:853 ..."
		if f[0] == "tls" {
			f[2] += ":853"
		}
		b.WriteString("    " + strings.Join(f, " ") + "\n")
	}
	b.WriteString("!\n")
	return b.String()
}

// Предпросмотр обязан не менять НИЧЕГО: ни одной мутирующей команды, ни файла
// снимка. Человек нажал «посмотреть», а не «сделать».
func TestDNSResetDryRunChangesNothing(t *testing.T) {
	dir := t.TempDir()
	f := &replayDNSExec{configs: []string{sampleRunningConfig}}
	status, out := DNSReset(context.Background(), f.exec, DNSResetOpts{DryRun: true, SnapshotDir: dir})

	if status != "ok" {
		t.Fatalf("status = %q, хотим ok\n%s", status, out)
	}
	if len(f.calls) != 0 {
		t.Errorf("предпросмотр выполнил мутации: %v", f.calls)
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "*")); len(files) != 0 {
		t.Errorf("предпросмотр написал файлы: %v", files)
	}
	if !strings.Contains(out, "Заменим на эталонные") {
		t.Errorf("предпросмотр не сказал, что изменится:\n%s", out)
	}
}

// Свой резолвер оператора сбросом не снимается. Иначе «починить DNS» кнопкой
// уводило бы сторожа в idle ровно тем действием, которым человек чинит DNS.
func TestDNSResetKeepsOwnResolver(t *testing.T) {
	const cfg = `dns-proxy
    https upstream https://dns.example.com/dns-query
    tls upstream 9.9.9.9:853 sni dns.quad9.net
!
`
	f := &replayDNSExec{configs: []string{cfg, configAfterApplyWithPorts()}}
	_, out := DNSReset(context.Background(), f.exec, DNSResetOpts{SnapshotDir: t.TempDir(), KeepHosts: []string{"dns.example.com"}})
	for _, c := range f.calls {
		if strings.Contains(c, "no https upstream") && strings.Contains(c, "dns.example.com") {
			t.Errorf("сброс снёс свой резолвер оператора: %q\n%s", c, out)
		}
	}
	var removedQuad bool
	for _, c := range f.calls {
		if c == "dns-proxy no tls upstream 9.9.9.9" {
			removedQuad = true
		}
	}
	if !removedQuad {
		t.Errorf("сброс не тронул чужой апстрим — KeepHosts защитил лишнее: %v", f.calls)
	}
}

// Транскрипт живёт час и архивом прежних настроек не годится, поэтому снимок
// «до» ложится файлом на роутер, и путь к нему назван человеку.
func TestDNSResetWritesSnapshotFileAndNamesIt(t *testing.T) {
	dir := t.TempDir()
	f := &replayDNSExec{configs: []string{sampleRunningConfig, configAfterApplyWithPorts()}}
	_, out := DNSReset(context.Background(), f.exec, DNSResetOpts{SnapshotDir: dir})

	files, _ := filepath.Glob(filepath.Join(dir, "dns-before-*.txt"))
	if len(files) != 1 {
		t.Fatalf("снимков %d, хотим 1", len(files))
	}
	if !strings.Contains(out, filepath.Base(files[0])) {
		t.Errorf("путь к снимку не назван в результате:\n%s", out)
	}
}

// Решение оператора 13.09: успехом считается СТРОКА, найденная в конфиге после
// применения, а не отсутствие ошибки у команды. Форма в коде не закрепляется:
// роутер вправе записать строку иначе (здесь -- с портом :853), и это то же
// самое по смыслу.
func TestDNSResetConfirmsByFactAcceptingOtherForm(t *testing.T) {
	f := &replayDNSExec{configs: []string{sampleRunningConfig, configAfterApplyWithPorts()}}
	status, out := DNSReset(context.Background(), f.exec, DNSResetOpts{SnapshotDir: t.TempDir()})
	if status != "ok" {
		t.Fatalf("status = %q, хотим ok: роутер записал строки в другой форме, это не отказ\n%s", status, out)
	}
	if !strings.Contains(out, "подтверждено") {
		t.Errorf("результат не говорит, что применение подтверждено чтением:\n%s", out)
	}
}

// Обратный случай: строки после применения в конфиге нет. Это ОТКАЗ, о котором
// сказано человеку, а не молчаливый успех.
func TestDNSResetSaysWhatDidNotApply(t *testing.T) {
	const after = `dns-proxy
    tls upstream 9.9.9.9:853 sni dns.quad9.net
!
`
	f := &replayDNSExec{configs: []string{sampleRunningConfig, after}}
	status, out := DNSReset(context.Background(), f.exec, DNSResetOpts{SnapshotDir: t.TempDir()})
	if status == "ok" {
		t.Fatalf("применение не подтвердилось, а статус ok — молчаливый успех\n%s", out)
	}
	if !strings.Contains(out, "domain ru") {
		t.Errorf("не сказано, какая именно строка не применилась:\n%s", out)
	}
}

// AGENT-05: секретный путь DoH (свой резолвер, приватный NextDNS/AdGuard) не
// уходит на бэкенд в выводе сброса -- ни в предпросмотре, ни в транскрипте
// боевого прохода. Хост остаётся: человеку надо видеть, что оставлено/снято.
func TestDNSResetMasksSecretDoHPaths(t *testing.T) {
	dohEndpoint := (&url.URL{
		Scheme:   "https",
		Host:     "dns.example.com",
		User:     url.UserPassword("fakeuser", "fakepassword"),
		Path:     "/dns-query",
		RawQuery: "key=fake-query",
		Fragment: "fake-fragment",
	}).String()
	cfg := fmt.Sprintf(`dns-proxy
    https upstream https://own.example.com/s3cr3t-own-path dnsm
    https upstream https://private.example.net/abc123-private-id
    https upstream %s
    https upstream https://other.example.com?key=fake-root-query
    tls upstream 9.9.9.9:853 sni dns.quad9.net
!
`, dohEndpoint)
	for _, dry := range []bool{true, false} {
		f := &replayDNSExec{configs: []string{cfg, configAfterApplyWithPorts()}}
		_, out := DNSReset(context.Background(), f.exec, DNSResetOpts{SnapshotDir: t.TempDir(), DryRun: dry, KeepHosts: []string{"own.example.com"}})
		for _, secret := range []string{"s3cr3t-own-path", "abc123-private-id", "fakeuser", "fakepassword", "fake-query", "fake-fragment", "fake-root-query"} {
			if strings.Contains(out, secret) {
				t.Errorf("dry=%v: секрет %q утёк в вывод:\n%s", dry, secret, out)
			}
		}
		for _, host := range []string{"own.example.com", "private.example.net"} {
			if !strings.Contains(out, host) {
				t.Errorf("dry=%v: хост %q пропал из вывода:\n%s", dry, host, out)
			}
		}
		if !strings.Contains(out, "https://dns.example.com/dns-query") {
			t.Errorf("dry=%v: публичный путь /dns-query незачем прятать:\n%s", dry, out)
		}
	}
}

// AGENT-03: эталон не подтвердился -- конфиг НЕ сохраняется. Иначе старые
// серверы сняты, новые не встали, и это переживает перезагрузку: роутер
// остаётся без DNS насовсем. Без сохранения перезагрузка вернёт прежнее.
func TestDNSResetDoesNotSaveWhenReferenceNotApplied(t *testing.T) {
	ref := dnsref.ReferenceDoTLines()
	f := &replayDNSExec{
		configs: []string{sampleRunningConfig, "! configuration\ndns-proxy\n!\n"},
		failOn:  map[string]bool{"dns-proxy " + ref[0]: true},
	}
	status, out := DNSReset(context.Background(), f.exec, DNSResetOpts{SnapshotDir: t.TempDir()})
	for _, c := range f.calls {
		if c == "system configuration save" {
			t.Fatalf("сохранил конфиг, хотя эталон не встал:\n%s", out)
		}
	}
	if status == "ok" {
		t.Fatalf("status = ok при несостоявшемся сбросе:\n%s", out)
	}
	if !strings.Contains(out, "не сохранён") {
		t.Fatalf("человеку не сказано, что конфиг не сохранён:\n%s", out)
	}
}

// Удачный сброс по-прежнему сохраняется.
func TestDNSResetSavesWhenReferenceConfirmed(t *testing.T) {
	f := &replayDNSExec{configs: []string{sampleRunningConfig, configAfterApplyWithPorts()}}
	_, out := DNSReset(context.Background(), f.exec, DNSResetOpts{SnapshotDir: t.TempDir()})
	saved := false
	for _, c := range f.calls {
		saved = saved || c == "system configuration save"
	}
	if !saved {
		t.Fatalf("подтверждённый сброс не сохранён:\n%s", out)
	}
}

// AGENT-03: сброс -- десятки вызовов ndmc подряд плюс два чтения конфига;
// 45 с по умолчанию на медленном роутере обрывают его посередине.
func TestDNSResetHasLongerActionTimeout(t *testing.T) {
	if d := actionTimeoutOverrides["dns_reset"]; d < 90*time.Second {
		t.Fatalf("dns_reset timeout = %v, want >= 90s", d)
	}
}
