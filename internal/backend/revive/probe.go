package revive

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/awgmstate"
)

// ProbeTimeout -- сколько ждём ответа панели за один опрос.
const ProbeTimeout = 15 * time.Second

// Исходы опроса, которые не являются состоянием панели (awgmstate.*) и
// нужны воркеру (Task 5+), чтобы не путать их с молчанием роутера.
const (
	// ProbeCancelled -- опрос прерван контекстом ВЫЗЫВАЮЩЕГО (остановка
	// бэкенда: ctx.Done()/дедлайн ctx), а не собственным таймаутом Prober и
	// не ответом панели. RecordProbe для такого исхода звать нельзя: иначе
	// выключение процесса обнуляло бы серию "панель отвечает" точно так же,
	// как настоящий сон роутера (fix round 1, Minor #2).
	ProbeCancelled = "probe_cancelled"
	// ProbeInvalidURL -- awgm_url не разбирается, без допустимой схемы
	// или разрешается в адрес, непригодный для опроса с бэкенда.
	ProbeInvalidURL = "probe_invalid_url"
)

var errNonPublicProbeAddress = errors.New("panel probe requires a public destination")

// Special-use ranges beyond those rejected by IsGlobalUnicast and IsPrivate.
// The probe requires an Internet destination, including for transition ranges
// whose addresses can translate to a different IP.
var nonPublicProbePrefixes = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // this network
	netip.MustParsePrefix("100.64.0.0/10"),   // shared address space
	netip.MustParsePrefix("192.0.0.0/24"),    // protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // documentation
	netip.MustParsePrefix("192.88.99.0/24"),  // deprecated 6to4 relay
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // documentation
	netip.MustParsePrefix("203.0.113.0/24"),  // documentation
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved
	netip.MustParsePrefix("2001::/23"),       // protocol assignments, including Teredo
	netip.MustParsePrefix("2001:db8::/32"),   // documentation
	netip.MustParsePrefix("2002::/16"),       // 6to4
	netip.MustParsePrefix("3fff::/20"),       // documentation
}

var probeGlobalIPv6 = netip.MustParsePrefix("2000::/3")

// checkProbeAddress runs after DNS resolution, before connect, for each
// destination the dialer tries. TLS and HTTP still use the original hostname.
func checkProbeAddress(_, address string, _ syscall.RawConn) error {
	target, err := netip.ParseAddrPort(address)
	if err != nil || target.Addr().Zone() != "" {
		return errNonPublicProbeAddress
	}
	ip := target.Addr().Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || (ip.Is6() && !probeGlobalIPv6.Contains(ip)) {
		return errNonPublicProbeAddress
	}
	for _, prefix := range nonPublicProbePrefixes {
		if prefix.Contains(ip) {
			return errNonPublicProbeAddress
		}
	}
	return nil
}

// Prober опрашивает панель роутера без учётных данных. Учётные данные сюда
// не передаются вовсе: опрос отвечает только на «роутер появился?».
type Prober struct {
	Client *http.Client
}

func NewProber(timeout time.Duration) *Prober {
	if timeout <= 0 {
		timeout = ProbeTimeout
	}
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: checkProbeAddress}
	return &Prober{Client: &http.Client{
		// Только прямое соединение: прокси мог бы разрешить имя сам,
		// и dialer увидел бы лишь адрес прокси.
		Transport: &http.Transport{
			DialContext:           dialer.DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: time.Second,
		},
		Timeout: timeout,
		// Любой ответ панели -- уже «роутер жив»; переход по редиректу на
		// страницу входа только удлинил бы опрос.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Probe -- GET <awgm_url>/api/system/info. 502/503/504 -- роутер спит за
// облачным релеем (offline); любой другой HTTP-ответ -- reachable; недопустимый
// адрес -- ProbeInvalidURL; отмена/дедлайн ctx ВЫЗЫВАЮЩЕГО --
// ProbeCancelled (не offline: это решение бэкенда, а не роутера); остальные
// ошибки транспорта -- по типу, затем по awgmstate.Classify; неопознанное --
// offline.
func (p *Prober) Probe(ctx context.Context, awgmURL string) string {
	target := strings.TrimRight(strings.TrimSpace(awgmURL), "/") + "/api/system/info"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return ProbeInvalidURL
	}
	// Пароль/логин в самом awgm_url (https://u:p@host) иначе ушёл бы Basic
	// auth-заголовком -- опрос обязан быть без учётных данных безусловно
	// (fix round 1, Minor #3), в том числе при вызове с URL с userinfo.
	req.URL.User = nil
	resp, err := p.Client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			// Свой Client.Timeout Prober'а срабатывает через ВНУТРЕННИЙ,
			// производный контекст -- исходный ctx (переданный сюда
			// вызывающим) при этом остаётся неотменённым. Ненулевой
			// ctx.Err() здесь может значить только то, что ctx отменил или
			// довёл до дедлайна сам вызывающий (например, остановка
			// бэкенда), а не сам Probe.
			return ProbeCancelled
		}
		return classifyTransport(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 500 {
		return awgmstate.Offline
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNotFound) && strings.Contains(ct, "text/html") {
		return awgmstate.Offline
	}
	return awgmstate.Reachable
}

func classifyTransport(err error) string {
	if errors.Is(err, errNonPublicProbeAddress) || isUnsupportedScheme(err) {
		return ProbeInvalidURL
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		if dnsErr.IsTimeout {
			return awgmstate.Offline
		}
		return awgmstate.DNSError
	}
	var (
		verifyErr  *tls.CertificateVerificationError
		hostErr    x509.HostnameError
		authErr    x509.UnknownAuthorityError
		invalidErr x509.CertificateInvalidError
	)
	if errors.As(err, &verifyErr) || errors.As(err, &hostErr) || errors.As(err, &authErr) || errors.As(err, &invalidErr) {
		return awgmstate.TLSError
	}

	msg := err.Error()
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		msg = ue.Err.Error() // без адреса: имя хоста не должно влиять на вывод
		if ue.Timeout() {
			msg += " timeout"
		}
	}
	switch st := awgmstate.Classify(msg); st {
	case awgmstate.TLSError, awgmstate.DNSError, awgmstate.Offline:
		return st
	}
	return awgmstate.Offline
}

// isUnsupportedScheme -- awgm_url без http(s):// или с неизвестной схемой:
// транспорт отказывает раньше, чем успевает набрать номер, и это конфиг
// роутера, а не "спит" (fix round 1, Minor #2).
func isUnsupportedScheme(err error) bool {
	var ue *url.Error
	if !errors.As(err, &ue) || ue.Err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(ue.Err.Error()), "unsupported protocol scheme")
}
