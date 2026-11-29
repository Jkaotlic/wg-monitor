package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type SSH struct {
	client *ssh.Client
	host   string
}

// remoteExec -- то, чем шаги мастера пользуются на сервере: команды и
// загрузка файла. *SSH его реализует, тесты подставляют фейк и видят все
// команды по порядку, не трогая живых машин.
type remoteExec interface {
	Run(cmd string) (stdout, stderr string, rc int, err error)
	MustRun(cmd string) (string, error)
	UploadSFTPMode(remotePath string, data []byte, mode string) error
}

// remoteSession -- remoteExec, которое надо закрыть по окончании.
type remoteSession interface {
	remoteExec
	Close() error
}

var _ remoteSession = (*SSH)(nil)

const defaultSSHCommandTimeout = 10 * time.Minute

// ConnectSSH dials host:port. alias is used as the known_hosts lookup key
// instead of the real address — pass the agent's nickname (or "backend",
// "vps", etc.) so two different routers reachable through the SAME LAN IP
// (e.g. 192.168.0.1 over rotating SSTP tunnels) don't collide. Empty alias
// falls back to host:port for backward compatibility.
func ConnectSSH(host string, port int, user, password string, kh *KnownHosts, alias string) (*SSH, error) {
	return ConnectSSHWithAuth(host, port, user, []ssh.AuthMethod{ssh.Password(password)}, kh, alias)
}

func ConnectSSHWithAuth(host string, port int, user string, auth []ssh.AuthMethod, kh *KnownHosts, alias string) (*SSH, error) {
	return ConnectSSHWithAuthSource(host, port, user, auth, kh, alias, "")
}

func ConnectSSHWithAuthSource(host string, port int, user string, auth []ssh.AuthMethod, kh *KnownHosts, alias, sourceBind string) (*SSH, error) {
	addr := fmt.Sprintf("%s:%d", host, port)
	hkcb := kh.HostKeyCallback
	if alias != "" {
		hkcb = kh.HostKeyCallbackFor(alias)
	}
	cfg := &ssh.ClientConfig{
		User:            user,
		Auth:            auth,
		HostKeyCallback: hkcb,
		Timeout:         10 * time.Second,
	}
	c, err := dialSSH("tcp", addr, cfg, sourceBind)
	if err != nil {
		return nil, diagnoseSSHErr(addr, err)
	}
	return &SSH{client: c, host: addr}, nil
}

func dialSSH(network, addr string, cfg *ssh.ClientConfig, sourceBind string) (*ssh.Client, error) {
	sourceBind = strings.TrimSpace(sourceBind)
	if sourceBind == "" {
		return ssh.Dial(network, addr, cfg)
	}
	ip := net.ParseIP(sourceBind)
	if ip == nil {
		return nil, fmt.Errorf("invalid source_bind %q", sourceBind)
	}
	d := net.Dialer{
		Timeout:   cfg.Timeout,
		LocalAddr: &net.TCPAddr{IP: ip},
	}
	conn, err := d.Dial(network, addr)
	if err != nil {
		return nil, err
	}
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		conn.Close()
		return nil, err
	}
	return ssh.NewClient(c, chans, reqs), nil
}

func loadPrivateKeySigner(path, passphrase string) (ssh.Signer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read private key %s: %w", path, err)
	}
	if passphrase != "" {
		signer, err := ssh.ParsePrivateKeyWithPassphrase(data, []byte(passphrase))
		if err != nil {
			return nil, fmt.Errorf("parse private key %s: %w", path, err)
		}
		return signer, nil
	}
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return nil, fmt.Errorf("parse private key %s: %w", path, err)
	}
	return signer, nil
}

// errHostKeyCaptured -- сторожевая ошибка: ключ сервера снят, рукопожатие
// прервано до любой аутентификации.
var errHostKeyCaptured = errors.New("ssh: host key captured, handshake aborted before authentication")

// CaptureHostKey снимает открытый ключ сервера, не отправляя никаких
// учётных данных: список методов входа пуст, а проверка ключа сохраняет его
// и возвращает сторожевую ошибку, так что рукопожатие обрывается раньше, чем
// клиент дойдёт до аутентификации. Пароль неподтверждённому ключу не уходит.
func CaptureHostKey(host string, port int) (ssh.PublicKey, error) {
	addr := fmt.Sprintf("%s:%d", host, port)
	var seen ssh.PublicKey
	cfg := &ssh.ClientConfig{
		User: "probe",
		Auth: nil,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			seen = key
			return errHostKeyCaptured
		},
		Timeout: 10 * time.Second,
	}
	c, err := ssh.Dial("tcp", addr, cfg)
	if c != nil {
		c.Close()
	}
	if seen != nil {
		return seen, nil
	}
	if err == nil {
		err = errors.New("сервер не предъявил ключ")
	}
	return nil, diagnoseSSHErr(addr, err)
}

// SavedHostKey возвращает ключ, записанный в known_hosts под alias (nil, если
// записи нет). Нужен, чтобы показать оператору старый отпечаток рядом с новым.
func (k *KnownHosts) SavedHostKey(alias string) ssh.PublicKey {
	k.mu.Lock()
	defer k.mu.Unlock()
	hostKey := normaliseHostKey(alias)
	cb, err := knownhosts.New(k.path)
	if err != nil {
		return nil
	}
	// Заведомо чужой ключ вызывает KeyError, в котором лежит сохранённый.
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil
	}
	probe, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil
	}
	err = cb(hostKey, fakeAddr(hostKey), probe.PublicKey())
	var keyErr *knownhosts.KeyError
	if errors.As(err, &keyErr) && len(keyErr.Want) > 0 {
		return keyErr.Want[0].Key
	}
	return nil
}

// Snapshot читает known_hosts целиком, чтобы потом вернуть как было.
func (k *KnownHosts) Snapshot() ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return os.ReadFile(k.path)
}

// Restore возвращает known_hosts к снимку.
func (k *KnownHosts) Restore(data []byte) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	tmpFile, err := os.CreateTemp(filepath.Dir(k.path), ".known_hosts-*.tmp")
	if err != nil {
		return err
	}
	tmp := tmpFile.Name()
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmp)
		return err
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, k.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func isHostKeyChangedErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "HOST KEY CHANGED")
}

// diagnoseSSHErr wraps a transport-level SSH error with a Russian operator
// hint matched against well-known failure substrings. The original err is
// preserved via %w so callers can still errors.As / errors.Is on it.
//
// HOST KEY CHANGED messages from our own KnownHosts already carry an
// actionable explanation, so we pass them through verbatim (still wrapped
// for the addr prefix) without adding a redundant hint.
func diagnoseSSHErr(addr string, err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	lower := strings.ToLower(msg)

	// Our own MITM message is self-explanatory — don't double-annotate.
	if strings.Contains(msg, "HOST KEY CHANGED") {
		return fmt.Errorf("ssh %s: %w", addr, err)
	}

	var hint string
	switch {
	case strings.Contains(lower, "unable to authenticate"):
		hint = "пароль не подошёл — проверь WG_VPS_PASS / WG_KEENETIC_PASS_<NICK> или disk-кэш"
	case strings.Contains(lower, "no route to host"), strings.Contains(lower, "connect: network"):
		hint = "хост недоступен — SSTP/VPN не подключён? проверь host:port в wizard.toml"
	case strings.Contains(lower, "i/o timeout"), strings.Contains(lower, "deadline exceeded"):
		hint = "таймаут SSH-handshake — медленный канал или роутер занят, попробуй ещё раз"
	case strings.Contains(lower, "connection refused"):
		hint = "порт закрыт — на роутере dropbear/sshd не слушает <port> или firewall"
	}

	if hint == "" {
		return fmt.Errorf("ssh %s: %w", addr, err)
	}
	return fmt.Errorf("ssh %s: %s: %w", addr, hint, err)
}

func isTransientSSHTimeout(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "i/o timeout") || strings.Contains(lower, "deadline exceeded")
}

func (s *SSH) Close() error {
	return s.client.Close()
}

// Run executes a command, returning stdout, stderr, exit code.
// Does NOT fail on non-zero exit — caller decides.
func (s *SSH) Run(cmd string) (string, string, int, error) {
	return s.RunWithStdin(cmd, nil)
}

// RunWithStdin runs cmd on the remote host, feeding stdin to the session.
// Use this when secrets must not appear in the shell command string and are
// instead piped in (e.g. auth headers that would otherwise be visible in
// /proc/<pid>/cmdline for the full duration of a curl request).
func (s *SSH) RunWithStdin(cmd string, stdin io.Reader) (string, string, int, error) {
	return s.runWithStdinTimeout(cmd, stdin, defaultSSHCommandTimeout)
}

func (s *SSH) runWithStdinTimeout(cmd string, stdin io.Reader, timeout time.Duration) (string, string, int, error) {
	sess, err := s.client.NewSession()
	if err != nil {
		return "", "", -1, err
	}
	defer sess.Close()

	var sout, serr safeBuf
	sess.Stdout = &sout
	sess.Stderr = &serr
	if stdin != nil {
		sess.Stdin = stdin
	}

	if err := sess.Start(cmd); err != nil {
		return sout.String(), serr.String(), -1, err
	}
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- sess.Wait()
	}()

	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case err = <-waitCh:
		case <-timer.C:
			_ = sess.Close()
			return sout.String(), serr.String(), -1,
				fmt.Errorf("ssh command %q timed out after %s: %w", cmd, timeout, context.DeadlineExceeded)
		}
	} else {
		err = <-waitCh
	}
	rc := 0
	if err != nil {
		var ee *ssh.ExitError
		if errors.As(err, &ee) {
			rc = ee.ExitStatus()
			err = nil
		} else {
			rc = -1
		}
	}
	return sout.String(), serr.String(), rc, err
}

// MustRun runs a command and returns an error if rc != 0 or the SSH layer failed.
func (s *SSH) MustRun(cmd string) (string, error) {
	out, errS, rc, err := s.Run(cmd)
	if err != nil {
		return out, fmt.Errorf("ssh transport: %w", err)
	}
	if rc != 0 {
		return out, fmt.Errorf("cmd %q exit %d: %s", cmd, rc, errS)
	}
	return out, nil
}

// UploadStdin streams raw bytes via `cat > path` (works on dropbear without SFTP).
func (s *SSH) UploadStdin(remotePath string, data []byte) error {
	sess, err := s.client.NewSession()
	if err != nil {
		return err
	}
	defer sess.Close()

	stdin, err := sess.StdinPipe()
	if err != nil {
		return err
	}
	if err := sess.Start(uploadStdinCommand(remotePath)); err != nil {
		return err
	}
	prog := newProgressDots(len(data), os.Stderr)
	view := data
	for len(view) > 0 {
		chunk := view
		if len(chunk) > 32768 {
			chunk = chunk[:32768]
		}
		if _, err := stdin.Write(chunk); err != nil {
			prog.finish()
			return err
		}
		prog.add(len(chunk))
		view = view[len(chunk):]
	}
	prog.finish()
	stdin.Close()
	return sess.Wait()
}

// UploadSFTP uploads via SFTP. Use on systems with full openssh (e.g. VPS).
// Falls back to UploadStdin on dropbear (caller decides which to use).
func (s *SSH) UploadSFTP(remotePath string, data []byte) error {
	return s.UploadSFTPMode(remotePath, data, "")
}

// UploadSFTPMode — как UploadSFTP, но для файла с секретным режимом (без прав
// «для прочих») создаёт его сразу закрытым: до chmod он не читается всеми.
func (s *SSH) UploadSFTPMode(remotePath string, data []byte, mode string) error {
	return s.UploadSFTPReader(remotePath, bytesReader(data), int64(len(data)), mode)
}

// UploadSFTPReader streams r into a remote file via dd, capturing bounded stderr
// without buffering multi-gigabyte files in RAM.
func (s *SSH) UploadSFTPReader(remotePath string, r io.Reader, totalBytes int64, mode string) error {
	sess, err := s.client.NewSession()
	if err != nil {
		return err
	}
	defer sess.Close()

	stdin, err := sess.StdinPipe()
	if err != nil {
		return err
	}
	var errBuf cappedBuffer
	errBuf.limit = 4096
	sess.Stderr = &errBuf
	if err := sess.Start(uploadSFTPCommandMode(remotePath, mode)); err != nil {
		return err
	}
	dotTotal := 0
	if totalBytes > 0 {
		if totalBytes > int64(^uint(0)>>1) {
			dotTotal = int(^uint(0) >> 1)
		} else {
			dotTotal = int(totalBytes)
		}
	}
	prog := newProgressDots(dotTotal, os.Stderr)
	w := io.MultiWriter(stdin, prog)
	if _, err := io.Copy(w, r); err != nil {
		prog.finish()
		_ = stdin.Close()
		_ = sess.Wait()
		return err
	}
	prog.finish()
	if err := stdin.Close(); err != nil {
		return err
	}
	if err := sess.Wait(); err != nil {
		if msg := strings.TrimSpace(errBuf.String()); msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

type cappedBuffer struct {
	limit int
	buf   strings.Builder
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len() < b.limit {
		rem := b.limit - b.buf.Len()
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string { return b.buf.String() }

func uploadStdinCommand(remotePath string) string {
	return "cat > " + shellSingleQuote(remotePath)
}

func uploadSFTPCommand(remotePath string) string {
	return "dd of=" + shellSingleQuote(remotePath) + " bs=1M status=none"
}

// isSecretMode: у режима нет прав для «прочих» (600, 640, 660...). Пустой или
// непонятный режим секретным не считается.
func isSecretMode(mode string) bool {
	m, err := strconv.ParseUint(strings.TrimSpace(mode), 8, 32)
	return err == nil && m&0o007 == 0
}

// uploadSFTPCommandMode: для секретных режимов файл создаётся под umask 077,
// чтобы между загрузкой и chmod его не читал никто посторонний.
func uploadSFTPCommandMode(remotePath, mode string) string {
	if isSecretMode(mode) {
		return "umask 077; " + uploadSFTPCommand(remotePath)
	}
	return uploadSFTPCommand(remotePath)
}

// chmodUploadedCommand: если chmod секретного файла не удался, файл, которого
// до загрузки не было, удаляется, а не остаётся с неверными правами. Файл,
// который был (existed), не трогаем: dd перезаписал его на месте с прежними
// правами, а rm унёс бы живой /etc/wg-monitor/backend.yaml.
func chmodUploadedCommand(remotePath, mode string, existed bool) string {
	q := shellSingleQuote(remotePath)
	cmd := "chmod " + mode + " " + q
	if !isSecretMode(mode) {
		return cmd
	}
	if existed {
		return cmd + " || exit 1"
	}
	return cmd + " || { rm -f " + q + "; exit 1; }"
}

// existsBeforeUploadCommand -- проверка до загрузки: был ли файл на месте.
// Код выхода 0 -- был.
func existsBeforeUploadCommand(remotePath string) string {
	return "test -e " + shellSingleQuote(remotePath)
}

// progressDots prints one '.' to its writer per 1 MiB consumed, and a
// trailing '\n' on finish. It is silent for payloads under 256 KiB to
// avoid noise on small config uploads. The writer is intended to be
// stderr — never wire it into the SSH stdin pipe.
type progressDots struct {
	w        io.Writer
	total    int
	step     int
	written  int
	emitted  int
	enabled  bool
	finished bool
}

const (
	progressDotStep      = 1 << 20 // 1 MiB
	progressMinThreshold = 256 << 10
)

func newProgressDots(total int, w io.Writer) *progressDots {
	return &progressDots{
		w:       w,
		total:   total,
		step:    progressDotStep,
		enabled: total >= progressMinThreshold && w != nil,
	}
}

// add records n more bytes consumed and prints any newly-crossed dot
// boundaries. Safe to call with n == 0.
func (p *progressDots) add(n int) {
	if !p.enabled || n <= 0 {
		return
	}
	p.written += n
	target := p.written / p.step
	for p.emitted < target {
		_, _ = p.w.Write([]byte{'.'})
		p.emitted++
	}
}

// Write satisfies io.Writer so progressDots can be plugged into io.MultiWriter.
// It only counts bytes; it never echoes payload data.
func (p *progressDots) Write(b []byte) (int, error) {
	p.add(len(b))
	return len(b), nil
}

// finish prints the trailing newline (once) so subsequent log lines start
// on a fresh line. Safe to call multiple times.
func (p *progressDots) finish() {
	if !p.enabled || p.finished {
		return
	}
	p.finished = true
	if p.emitted > 0 {
		_, _ = p.w.Write([]byte{'\n'})
	}
}

// safeBuf is a thread-safe bytes.Buffer (ssh stdout/stderr writes can race).
type safeBuf struct {
	mu sync.Mutex
	b  []byte
}

func (s *safeBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b = append(s.b, p...)
	return len(p), nil
}
func (s *safeBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.b)
}

func bytesReader(b []byte) io.Reader {
	return &byteReader{b: b}
}

type byteReader struct {
	b   []byte
	pos int
}

func (r *byteReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.b) {
		return 0, io.EOF
	}
	n := copy(p, r.b[r.pos:])
	r.pos += n
	return n, nil
}

// ----- Known hosts (TOFU) -----

type KnownHosts struct {
	path string
	mu   sync.Mutex
}

func NewKnownHosts(path string) (*KnownHosts, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		f.Close()
	}
	return &KnownHosts{path: path}, nil
}

// fakeAddr wraps a string as a net.Addr so we can pass a nil-safe address to knownhosts callbacks.
type fakeAddr string

func (a fakeAddr) Network() string { return "tcp" }
func (a fakeAddr) String() string  { return string(a) }

// HostKeyCallback implements ssh.HostKeyCallback with TOFU semantics keyed
// by the real hostname:port. Suitable for stable endpoints (a public VPS,
// a static LAN IP) where the address itself uniquely identifies the host.
//
// For LAN IPs that may resolve to different physical hosts depending on
// which VPN is active (e.g. several Keenetic routers all on 192.168.0.1
// reachable through rotating SSTP tunnels), use HostKeyCallbackFor with a
// stable alias (the agent nickname).
func (k *KnownHosts) HostKeyCallback(hostname string, remote net.Addr, key ssh.PublicKey) error {
	return k.checkOrAppend(hostname, remote, key)
}

// HostKeyCallbackFor returns an ssh.HostKeyCallback that ignores the dialed
// hostname and looks up / records the fingerprint under the supplied alias
// instead. This decouples the TOFU record from the network address so
// reused IPs across different physical machines do not collide.
func (k *KnownHosts) HostKeyCallbackFor(alias string) ssh.HostKeyCallback {
	return func(_ string, remote net.Addr, key ssh.PublicKey) error {
		return k.checkOrAppend(alias, remote, key)
	}
}

func (k *KnownHosts) ReplaceHostKey(alias string, pub ssh.PublicKey) error {
	k.mu.Lock()
	defer k.mu.Unlock()

	hostKey := normaliseHostKey(alias)
	// Убрать старую строку и записать новую -- одной атомарной записью: файл
	// ни в какой момент не остаётся без ключа хоста (Fix 3 v0.56).
	_, err := rewriteKnownHosts(k.path, stripPort(hostKey), knownhosts.Line([]string{hostKey}, pub))
	return err
}

// checkOrAppend is the shared TOFU body:
//   - first sighting under `key` → append fingerprint, accept
//   - subsequent sightings → must match
//   - mismatch → return error with the file path so the operator can inspect
func (k *KnownHosts) checkOrAppend(hostKey string, remote net.Addr, pub ssh.PublicKey) error {
	k.mu.Lock()
	defer k.mu.Unlock()

	// knownhosts.New uses net.SplitHostPort on the lookup key, which fails
	// for bare aliases without a port (e.g. "router_alice"). Normalise to a
	// dummy ":22" — this is purely an internal lookup token; it never
	// touches the network. Real "host:port" keys pass through unchanged.
	hostKey = normaliseHostKey(hostKey)

	// knownhosts callbacks dereference remote.String(); provide a fallback when nil.
	if remote == nil {
		remote = fakeAddr(hostKey)
	}

	cb, err := knownhosts.New(k.path)
	if err != nil {
		return err
	}
	err = cb(hostKey, remote, pub)
	if err == nil {
		return nil
	}
	var keyErr *knownhosts.KeyError
	if errors.As(err, &keyErr) {
		if len(keyErr.Want) == 0 {
			// First time seeing this alias. Cross-check fingerprint against
			// every other entry in known_hosts BEFORE appending: if this
			// fingerprint is already saved under a different alias we are
			// almost certainly talking to a router that was added before —
			// classic "forgot to switch on VPN, cabled into the same LAN
			// router on 192.168.0.1" scenario. Refusing here prevents the
			// caller (install-agent / add-router) from clobbering /opt/bin
			// /wg-monitor on a host that already has a different agent.
			if other := k.aliasForFingerprint(pub); other != "" && other != hostKey {
				return fmt.Errorf(
					"SSH host key fingerprint совпадает с уже сохранённым под alias %q. "+
						"Скорее всего ты цепляешься к ФИЗИЧЕСКИ ТОМУ ЖЕ роутеру под новым nickname'ом "+
						"— проверь, поднят ли VPN/SSTP. Если правда хочешь добавить тот же роутер "+
						"под двумя именами, удали строку для %q из %s",
					other, other, k.path)
			}
			line := knownhosts.Line([]string{hostKey}, pub)
			f, ferr := os.OpenFile(k.path, os.O_APPEND|os.O_WRONLY, 0o600)
			if ferr != nil {
				return ferr
			}
			defer f.Close()
			if _, werr := f.WriteString(line + "\n"); werr != nil {
				return werr
			}
			return nil
		}
		return fmt.Errorf("HOST KEY CHANGED for %s — possible MITM attack. "+
			"Inspect %s and remove the offending line if you trust the new key",
			hostKey, k.path)
	}
	return err
}

// aliasForFingerprint scans known_hosts for an entry whose public key has
// the same SHA256 fingerprint as `pub` and returns the alias (first host
// field) of that entry. Returns "" if nothing matches or the file can't be
// read. Used by checkOrAppend to detect alias collisions on the same
// physical SSH endpoint (typically: forgotten VPN / multiple nicknames
// resolving to one box on 192.168.0.1).
func (k *KnownHosts) aliasForFingerprint(pub ssh.PublicKey) string {
	f, err := os.Open(k.path)
	if err != nil {
		return ""
	}
	defer f.Close()
	target := ssh.FingerprintSHA256(pub)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Each known_hosts line: "<hosts> <keytype> <base64-key> [comment]".
		// Reconstruct authorized_keys form ("<keytype> <base64>") and parse.
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		host, keytype, b64 := fields[0], fields[1], fields[2]
		pk, _, _, _, perr := ssh.ParseAuthorizedKey([]byte(keytype + " " + b64))
		if perr != nil {
			continue
		}
		if ssh.FingerprintSHA256(pk) == target {
			return host
		}
	}
	return ""
}

func normaliseHostKey(s string) string {
	if strings.Contains(s, ":") {
		return s
	}
	return s + ":22"
}

// generateEd25519Signer is exported for tests.
func generateEd25519Signer() (ssh.Signer, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return ssh.NewSignerFromKey(priv)
}
