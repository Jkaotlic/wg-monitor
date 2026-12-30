package awgmgr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	DefaultBaseURL = "http://127.0.0.1:2222"
	DefaultTimeout = 5 * time.Second
)

type Client struct {
	BaseURL    string
	HTTP       *http.Client
	Login      string
	Password   string
	LocalHRNeo *LocalHRNeoFallback

	loginMu       sync.Mutex
	mu            sync.Mutex
	sessionCookie *http.Cookie
}

func newLoopbackTransport() *http.Transport {
	tr, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Transport{
			MaxIdleConnsPerHost: 8,
			IdleConnTimeout:     65 * time.Second,
		}
	}
	clone := tr.Clone()
	clone.Proxy = nil
	clone.MaxIdleConnsPerHost = 8
	clone.IdleConnTimeout = 65 * time.Second
	return clone
}

func New(baseURL string) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	return &Client{
		BaseURL: baseURL,
		HTTP: &http.Client{
			Timeout:   DefaultTimeout,
			Transport: newLoopbackTransport(),
		},
	}
}

func (c *Client) SetCredentials(login, password string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Login = login
	c.Password = password
	c.sessionCookie = nil
}

func (c *Client) do(ctx context.Context, method, path string, body io.Reader, contentType string) (*http.Response, error) {
	return c.doVia(ctx, c.HTTP, method, path, body, contentType)
}

// doVia -- do через заданный http.Client: долгим запросам (проверка связи)
// нужен клиент без общего короткого таймаута, срок им ставит ctx.
func (c *Client) doVia(ctx context.Context, hc *http.Client, method, path string, body io.Reader, contentType string) (*http.Response, error) {
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = io.ReadAll(body)
		if err != nil {
			return nil, err
		}
	}
	return c.authRetry(ctx, method+" "+path, func(ctx context.Context) (*http.Response, error) {
		reqBody := io.Reader(nil)
		if bodyBytes != nil {
			reqBody = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, reqBody)
		if err != nil {
			return nil, err
		}
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.Header.Set("Accept", "application/json")
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if ck := c.cookie(); ck != nil {
			req.AddCookie(ck)
		}
		return hc.Do(req)
	})
}

// authRetry runs send (which must build a fresh request using the current
// session cookie and issue it) up to twice, sharing the same
// login/expiry-retry contract every awgmgr call relies on: ensureSession is
// called before each attempt (a no-op once a cookie already exists), and if
// the first attempt's response is 401/403 with credentials configured, the
// stale session is cleared so the next ensureSession call logs in again
// before send rebuilds the request with the fresh cookie.
//
// desc is used only in the "both attempts failed" error message (e.g.
// "GET /api/tunnels/all" or "GET diagnostics/stream").
//
// do() and DiagFresh both go through this helper so a session expiring
// mid-stream self-heals exactly like every other awgmgr call, instead of
// leaving DiagFresh to reuse a stale cookie and fail diag_now forever.
func (c *Client) authRetry(ctx context.Context, desc string, send func(ctx context.Context) (*http.Response, error)) (*http.Response, error) {
	for attempt := 0; attempt < 2; attempt++ {
		if err := c.ensureSession(ctx); err != nil {
			return nil, err
		}
		usedCookie := c.cookie()
		resp, err := send(ctx)
		if err != nil {
			return nil, err
		}
		if attempt == 0 && awgmgrAuthExpiredStatus(resp.StatusCode) && c.credentialsConfigured() {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			_ = resp.Body.Close()
			c.clearSessionIf(usedCookie)
			continue
		}
		return resp, nil
	}
	return nil, fmt.Errorf("awgmgr %s: auth retry exhausted", desc)
}

func (c *Client) cookie() *http.Cookie {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessionCookie == nil {
		return nil
	}
	cp := *c.sessionCookie
	return &cp
}

func (c *Client) clearSessionIf(stale *http.Cookie) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessionCookie == nil {
		return
	}
	if stale == nil || c.sessionCookie.Value == stale.Value {
		c.sessionCookie = nil
	}
}

func (c *Client) credentialsConfigured() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Login != "" || c.Password != ""
}

func awgmgrAuthExpiredStatus(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden
}

func (c *Client) ensureSession(ctx context.Context) error {
	c.mu.Lock()
	needLogin := (c.Login != "" || c.Password != "") && c.sessionCookie == nil
	c.mu.Unlock()
	if !needLogin {
		return nil
	}
	c.loginMu.Lock()
	defer c.loginMu.Unlock()
	c.mu.Lock()
	needLogin = (c.Login != "" || c.Password != "") && c.sessionCookie == nil
	login := c.Login
	password := c.Password
	c.mu.Unlock()
	if !needLogin {
		return nil
	}
	body, err := json.Marshal(struct {
		Login    string `json:"login"`
		Password string `json:"password"`
	}{Login: login, Password: password})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/auth/login", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("awgmgr auth login: %w", err)
	}
	defer resp.Body.Close()
	rbody, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return fmt.Errorf("awgmgr auth login read: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("awgmgr auth login: HTTP %d: %s", resp.StatusCode, snippet(rbody))
	}
	var env Envelope[json.RawMessage]
	if len(rbody) > 0 {
		if err := json.Unmarshal(rbody, &env); err == nil && !env.Success {
			return fmt.Errorf("awgmgr auth login: success=false")
		}
	}
	for _, ck := range resp.Cookies() {
		if ck.Name == "awg_session" && ck.Value != "" {
			c.mu.Lock()
			cp := *ck
			c.sessionCookie = &cp
			c.mu.Unlock()
			return nil
		}
	}
	return fmt.Errorf("awgmgr auth login: missing awg_session cookie")
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	return c.getLimited(ctx, path, out, 1<<20)
}

// getLimited is get with an explicit body ceiling. A body cut at the ceiling
// fails to decode, so the ceiling must fit the largest honest answer of the
// endpoint -- geo-expand of a big category list is larger than 1 MiB.
func (c *Client) getLimited(ctx context.Context, path string, out any, limit int64) error {
	return c.getVia(ctx, c.HTTP, path, out, limit, slog.LevelWarn)
}

// getVia -- get через заданный http.Client. failLevel -- уровень записи о
// сорванном запросе: проверка связи у мёртвого туннеля срывается по сроку
// каждый обход, и Warn на каждый превратил бы журнал в шум.
func (c *Client) getVia(ctx context.Context, hc *http.Client, path string, out any, limit int64, failLevel slog.Level) error {
	if tc := tickCacheFromContext(ctx); tc != nil && hc == c.HTTP && tickCacheablePath(path) {
		return c.getViaCached(ctx, tc, hc, path, out, limit, failLevel)
	}
	start := time.Now()
	resp, err := c.doVia(ctx, hc, http.MethodGet, path, nil, "")
	if err != nil {
		slog.Log(ctx, failLevel, "awgmgr request failed", "method", "GET", "path", path, "err", err, "duration_ms", time.Since(start).Milliseconds())
		return fmt.Errorf("awgmgr GET %s: %w", path, err)
	}
	defer resp.Body.Close()
	slog.Debug("awgmgr", "method", "GET", "path", path, "status", resp.StatusCode, "duration_ms", time.Since(start).Milliseconds())
	// Байт сверх потолка читается, чтобы отличить «ответ больше потолка» от
	// битого JSON: обрезанное тело иначе выглядит как загадочное
	// «unexpected end of JSON input», и причина неделю не видна в отчёте.
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return fmt.Errorf("awgmgr read %s: %w", path, err)
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("awgmgr %s: HTTP %d: %s", path, resp.StatusCode, snippet(body))
	}
	if int64(len(body)) > limit {
		return fmt.Errorf("awgmgr %s: response larger than %d bytes", path, limit)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("awgmgr %s: decode: %w (body=%s)", path, err, snippet(body))
	}
	return nil
}

func (c *Client) post(ctx context.Context, path string, body io.Reader, out any) error {
	start := time.Now()
	resp, err := c.do(ctx, http.MethodPost, path, body, "")
	if err != nil {
		slog.Warn("awgmgr request failed", "method", "POST", "path", path, "err", err, "duration_ms", time.Since(start).Milliseconds())
		return fmt.Errorf("awgmgr POST %s: %w", path, err)
	}
	defer resp.Body.Close()
	slog.Debug("awgmgr", "method", "POST", "path", path, "status", resp.StatusCode, "duration_ms", time.Since(start).Milliseconds())
	rbody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("awgmgr read %s: %w", path, err)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("awgmgr %s: HTTP %d: %s", path, resp.StatusCode, snippet(rbody))
	}
	if err := rejectFailureEnvelope(path, rbody); err != nil {
		return err
	}
	if out != nil && len(rbody) > 0 {
		if err := json.Unmarshal(rbody, out); err != nil {
			return fmt.Errorf("awgmgr %s: decode: %w", path, err)
		}
	}
	return nil
}

func rejectFailureEnvelope(path string, body []byte) error {
	if len(body) == 0 {
		return nil
	}
	var env struct {
		Success *bool  `json:"success"`
		Message string `json:"message"`
		Error   any    `json:"error"`
		Code    string `json:"code"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return fmt.Errorf("awgmgr %s: decode response envelope: %w (body=%s)", path, err, snippet(body))
	}
	if env.Success == nil || *env.Success {
		return nil
	}
	detail := strings.TrimSpace(env.Message)
	if detail == "" && env.Code != "" {
		detail = strings.TrimSpace(env.Code)
	}
	if detail == "" && env.Error != nil {
		detail = fmt.Sprintf("%v", env.Error)
	}
	if detail == "" {
		detail = snippet(body)
	}
	return fmt.Errorf("awgmgr %s: success=false: %s", path, detail)
}

func snippet(b []byte) string {
	const n = 200
	if len(b) > n {
		return string(b[:n]) + "..."
	}
	return string(b)
}

// TunnelsAll returns /api/tunnels/all data.
func (c *Client) TunnelsAll(ctx context.Context) (*TunnelsAll, error) {
	var env Envelope[TunnelsAll]
	if err := c.get(ctx, "/api/tunnels/all", &env); err != nil {
		return nil, err
	}
	if !env.Success {
		return nil, fmt.Errorf("awgmgr tunnels/all: success=false")
	}
	if env.Data.Tunnels == nil {
		return nil, fmt.Errorf("awgmgr tunnels/all: missing tunnel inventory")
	}
	return &env.Data, nil
}

// ErrUnsupportedByRouter -- маршрута нет на этой сборке awg-manager. Флот
// разноверсионный: то, что есть у одного роутера, у другого может ещё не
// появиться, и это не поломка, а разница сборок. Отличать её от настоящей
// ошибки обязан вызывающий -- человеку надо сказать «эта сборка не умеет», а
// не показать HTTP-код.
var ErrUnsupportedByRouter = errors.New("этой сборке awg-manager такой запрос неизвестен")

// TunnelTraffic returns the router's own traffic series for one tunnel
// (/api/tunnels/traffic?id=&period=). Проверено вживую на awg11 за 24 часа
// (docs/operations/2026-08-19-awgm-r15-audit.md): ряд ведёт сам роутер, и
// считать байты агенту не нужно.
//
// period едет строкой как есть: словарь периодов принадлежит awg-manager, и
// перевод его в свои константы означал бы вторую версию чужого словаря,
// расходящуюся с оригиналом на первой же его правке.
func (c *Client) TunnelTraffic(ctx context.Context, tunnelID, period string) (*TunnelTraffic, error) {
	path := "/api/tunnels/traffic?id=" + url.QueryEscape(tunnelID)
	if period != "" {
		path += "&period=" + url.QueryEscape(period)
	}
	var env Envelope[TunnelTraffic]
	if err := c.get(ctx, path, &env); err != nil {
		if strings.Contains(err.Error(), "HTTP 404") {
			return nil, fmt.Errorf("%w: обмен по туннелю появился в awg-manager позже", ErrUnsupportedByRouter)
		}
		return nil, err
	}
	if !env.Success {
		return nil, fmt.Errorf("awgmgr tunnels/traffic: success=false")
	}
	return &env.Data, nil
}

// PingCheckStatus returns /api/pingcheck/status data.
func (c *Client) PingCheckStatus(ctx context.Context) (*PingCheckStatus, error) {
	var env Envelope[PingCheckStatus]
	if err := c.get(ctx, "/api/pingcheck/status", &env); err != nil {
		return nil, err
	}
	if !env.Success {
		return nil, fmt.Errorf("awgmgr pingcheck/status: success=false")
	}
	return &env.Data, nil
}

// SystemInfo returns /api/system/info data.
// MonitoringMatrix возвращает снимок задержек. Эндпоинт появился в
// awg-manager 2.18: на старых роутерах он отвечает 404, и вызывающий обязан
// считать это отсутствием данных, а не поломкой.
func (c *Client) MonitoringMatrix(ctx context.Context) (*MonitoringMatrix, error) {
	var env Envelope[MonitoringMatrix]
	if err := c.get(ctx, "/api/monitoring/matrix", &env); err != nil {
		return nil, err
	}
	if !env.Success {
		return nil, fmt.Errorf("awgmgr monitoring/matrix: success=false")
	}
	return &env.Data, nil
}

// TestConnectivity -- GET /api/test/connectivity?id=: та же проверка связи,
// по которой UI awg-manager пишет на карточке туннеля «Нет связи». Сборка без
// эндпоинта отвечает 404 -- это ErrUnsupportedByRouter: «не умеет» и «связи
// нет» человеку говорятся разными словами.
//
// У мёртвого туннеля awg-manager ждёт ответа дольше общего таймаута клиента
// (5 с), и обрезанная проверка выглядела бы как «не ответил» вместо «Нет
// связи». Поэтому запрос идёт без него: срок обязан задать ctx вызывающего.
func (c *Client) TestConnectivity(ctx context.Context, tunnelID string) (*Connectivity, error) {
	var env Envelope[struct {
		Connected *bool  `json:"connected"`
		Latency   *int   `json:"latency"`
		Reason    string `json:"reason"`
	}]
	if err := c.getVia(ctx, c.streamHTTPClient(), "/api/test/connectivity?id="+url.QueryEscape(tunnelID), &env, 1<<20, slog.LevelDebug); err != nil {
		if IsEndpointMissing(err) {
			return nil, fmt.Errorf("%w: проверка связи появилась в awg-manager позже", ErrUnsupportedByRouter)
		}
		return nil, err
	}
	if !env.Success {
		return nil, fmt.Errorf("awgmgr test/connectivity: success=false")
	}
	if env.Data.Connected == nil {
		return nil, fmt.Errorf("awgmgr test/connectivity: missing connected verdict")
	}
	return &Connectivity{Connected: *env.Data.Connected, Latency: env.Data.Latency, Reason: env.Data.Reason}, nil
}

func (c *Client) SystemInfo(ctx context.Context) (*SystemInfo, error) {
	var env Envelope[SystemInfo]
	if err := c.get(ctx, "/api/system/info", &env); err != nil {
		return nil, err
	}
	if !env.Success {
		return nil, fmt.Errorf("awgmgr system/info: success=false")
	}
	return &env.Data, nil
}

// UpdateCheck asks awg-manager whether a newer build of itself exists
// (GET /api/system/update/check). force=true makes it ask upstream now
// instead of answering from its cache.
func (c *Client) UpdateCheck(ctx context.Context, force bool) (*UpdateCheck, error) {
	path := "/api/system/update/check"
	if force {
		path += "?force=true"
	}
	var raw json.RawMessage
	if err := c.get(ctx, path, &raw); err != nil {
		return nil, err
	}
	var out UpdateCheck
	if err := decodeMaybeEnvelope(raw, &out); err != nil {
		return nil, fmt.Errorf("awgmgr %s: %w", path, err)
	}
	return &out, nil
}

// UpdateApply starts awg-manager's self-update (POST /api/system/update/apply
// → {status:"updating"}). The daemon restarts right after: connection errors
// on the next calls are expected, not failures.
func (c *Client) UpdateApply(ctx context.Context) error {
	return c.post(ctx, "/api/system/update/apply", nil, nil)
}

// decodeMaybeEnvelope decodes either {success,data} or a bare object into out.
// The /system/update/* responses are not described as enveloped in the
// openapi, and guessing one shape would break on the other.
func decodeMaybeEnvelope(body []byte, out any) error {
	var env struct {
		Success *bool           `json:"success"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	if env.Success != nil {
		if !*env.Success {
			return fmt.Errorf("success=false")
		}
		if len(env.Data) > 0 && string(env.Data) != "null" {
			return json.Unmarshal(env.Data, out)
		}
	}
	return json.Unmarshal(body, out)
}

// HydraRouteStatus returns /api/system/hydraroute-status data, falling back
// to LocalHRNeo when awg-manager (2.21.x+) removed the HydraRoute endpoint.
func (c *Client) HydraRouteStatus(ctx context.Context) (*HydraRouteStatus, error) {
	status, err := c.HydraRouteRulesAPIStatus(ctx)
	if errors.Is(err, ErrHRNeoRulesReadOnly) && c.LocalHRNeo != nil {
		return c.LocalHRNeo.Status(), nil
	}
	return status, err
}

// HydraRouteRulesAPIStatus checks the AWG Manager integration without falling
// back to the local daemon status. Rule mutations use this capability check.
func (c *Client) HydraRouteRulesAPIStatus(ctx context.Context) (*HydraRouteStatus, error) {
	var env Envelope[HydraRouteStatus]
	if err := c.get(ctx, "/api/system/hydraroute-status", &env); err != nil {
		if IsEndpointMissing(err) {
			return nil, fmt.Errorf("%w: %w", ErrHRNeoRulesReadOnly, err)
		}
		return nil, err
	}
	if !env.Success {
		return nil, fmt.Errorf("awgmgr hydraroute-status: success=false")
	}
	return &env.Data, nil
}

// Settings returns /api/settings/get data. Present on awg-manager builds that
// expose the settings JSON endpoint; older builds serve the SPA shell here and
// callers must treat the resulting decode error as non-fatal.
func (c *Client) Settings(ctx context.Context) (*Settings, error) {
	var env Envelope[Settings]
	if err := c.get(ctx, "/api/settings/get", &env); err != nil {
		return nil, err
	}
	if !env.Success {
		return nil, fmt.Errorf("awgmgr settings/get: success=false")
	}
	return &env.Data, nil
}

// RestartAll triggers /api/control/restart-all.
func (c *Client) RestartAll(ctx context.Context) error {
	return c.post(ctx, "/api/control/restart-all", nil, nil)
}

// PingCheckNow triggers /api/pingcheck/check-now.
func (c *Client) PingCheckNow(ctx context.Context) error {
	return c.post(ctx, "/api/pingcheck/check-now", nil, nil)
}

// TogglePingCheck enables or disables per-tunnel pingcheck via awg-manager
// using authenticated session handling.
func (c *Client) TogglePingCheck(ctx context.Context, tunnelID string, enable bool) error {
	path := "/api/tunnels/pingcheck"
	if !enable {
		path = "/api/tunnels/pingcheck/remove"
	}
	q := url.Values{"id": {tunnelID}}
	return c.post(ctx, path+"?"+q.Encode(), nil, nil)
}

// DiagResult returns the raw JSON body of /api/diagnostics/result. The exact
// shape is owned by awg-manager and may change between versions, so we pass
// it through unchanged for the TG side to render.
func (c *Client) DiagResult(ctx context.Context) (string, error) {
	start := time.Now()
	const path = "/api/diagnostics/result"
	resp, err := c.do(ctx, http.MethodGet, path, nil, "")
	if err != nil {
		slog.Warn("awgmgr request failed", "method", "GET", "path", path, "err", err, "duration_ms", time.Since(start).Milliseconds())
		return "", fmt.Errorf("awgmgr GET diagnostics/result: %w", err)
	}
	defer resp.Body.Close()
	slog.Debug("awgmgr", "method", "GET", "path", path, "status", resp.StatusCode, "duration_ms", time.Since(start).Milliseconds())
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return "", fmt.Errorf("awgmgr read diagnostics/result: %w", err)
	}
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("HTTP_%d: awgmgr diagnostics/result: %s", resp.StatusCode, snippet(body))
	}
	return string(body), nil
}

// ImportConf calls POST /api/import/conf — passes raw .conf text, awg-manager
// does its own parsing. Returns the created Tunnel (enabled=false by default).
// backend may be "" to let awg-manager use its active backend.
func (c *Client) ImportConf(ctx context.Context, rawConf, name, backend string) (*Tunnel, error) {
	start := time.Now()
	const path = "/api/import/conf"
	body, err := json.Marshal(struct {
		Content string `json:"content"`
		Name    string `json:"name"`
		Backend string `json:"backend,omitempty"`
	}{Content: rawConf, Name: name, Backend: backend})
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, http.MethodPost, path, bytes.NewReader(body), "application/json")
	if err != nil {
		slog.Warn("awgmgr request failed", "method", "POST", "path", path, "err", err, "duration_ms", time.Since(start).Milliseconds())
		return nil, fmt.Errorf("awgmgr POST /api/import/conf: %w", err)
	}
	defer resp.Body.Close()
	slog.Debug("awgmgr", "method", "POST", "path", path, "status", resp.StatusCode, "duration_ms", time.Since(start).Milliseconds())
	rb, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("awgmgr read import/conf: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("awgmgr import/conf: HTTP %d: %s", resp.StatusCode, snippet(rb))
	}
	var env Envelope[Tunnel]
	if err := json.Unmarshal(rb, &env); err != nil {
		return nil, fmt.Errorf("awgmgr import/conf: decode: %w", err)
	}
	if !env.Success {
		return nil, fmt.Errorf("awgmgr import/conf: success=false")
	}
	return &env.Data, nil
}

// StartTunnel calls POST /api/control/start?id=<tunnelID>.
func (c *Client) StartTunnel(ctx context.Context, tunnelID string) error {
	return c.post(ctx, "/api/control/start?id="+url.QueryEscape(tunnelID), nil, nil)
}

// StopTunnel calls POST /api/control/stop?id=<tunnelID>.
func (c *Client) StopTunnel(ctx context.Context, tunnelID string) error {
	return c.post(ctx, "/api/control/stop?id="+url.QueryEscape(tunnelID), nil, nil)
}

// ToggleEnabled calls POST /api/control/toggle-enabled?id=<tunnelID>.
func (c *Client) ToggleEnabled(ctx context.Context, tunnelID string) error {
	return c.post(ctx, "/api/control/toggle-enabled?id="+url.QueryEscape(tunnelID), nil, nil)
}

// ToggleDefaultRoute calls POST /api/control/toggle-default-route?id=<tunnelID>.
func (c *Client) ToggleDefaultRoute(ctx context.Context, tunnelID string) error {
	return c.post(ctx, "/api/control/toggle-default-route?id="+url.QueryEscape(tunnelID), nil, nil)
}

// UpdateDownloadRoute switches awg-manager's active default egress
// (`download.routeKind` / `download.routeTag`) via POST /api/settings/update.
func (c *Client) UpdateDownloadRoute(ctx context.Context, routeKind, target string) error {
	kind := strings.ToLower(strings.TrimSpace(routeKind))
	if kind == "" {
		kind = "awg"
	}
	id := strings.TrimSpace(target)
	if kind != "direct" && id == "" {
		return fmt.Errorf("awgmgr update download route: empty target")
	}
	routeTag := kind + "-" + id
	switch kind {
	case "iface":
		routeTag = id
	case "direct":
		routeTag = "direct"
	}
	const path = "/api/settings/update"
	body, err := json.Marshal(map[string]any{
		"download": map[string]string{
			"routeKind": kind,
			"routeTag":  routeTag,
		},
	})
	if err != nil {
		return err
	}
	start := time.Now()
	resp, err := c.do(ctx, http.MethodPost, path, bytes.NewReader(body), "application/json")
	if err != nil {
		slog.Warn("awgmgr request failed", "method", "POST", "path", path, "err", err, "duration_ms", time.Since(start).Milliseconds())
		return fmt.Errorf("awgmgr POST %s: %w", path, err)
	}
	defer resp.Body.Close()
	slog.Debug("awgmgr", "method", "POST", "path", path, "status", resp.StatusCode, "duration_ms", time.Since(start).Milliseconds())
	rbody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("awgmgr read %s: %w", path, err)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("awgmgr %s: HTTP %d: %s", path, resp.StatusCode, snippet(rbody))
	}
	return rejectFailureEnvelope(path, rbody)
}

// RestartTunnel calls POST /api/control/restart?id=<tunnelID>.
//
// Works for every backend awg-manager manages, including opkg tunnels that
// have no ndmsName and therefore cannot be restarted through ndmc at all.
// Builds older than the endpoint answer 404 — callers detect that with
// IsEndpointMissing and fall back to ndmc.
func (c *Client) RestartTunnel(ctx context.Context, tunnelID string) error {
	return c.post(ctx, "/api/control/restart?id="+url.QueryEscape(tunnelID), nil, nil)
}

// IsEndpointMissing reports whether err came from an awg-manager build that
// does not serve the requested endpoint, as opposed to a real failure. Only
// 404 qualifies: a 400 means the endpoint exists and rejected the input.
//
// Exported because the only caller lives in package actions: the agent falls
// back to ndmc exactly when awg-manager has no /api/control/restart.
func IsEndpointMissing(err error) bool {
	return err != nil && strings.Contains(err.Error(), "HTTP 404")
}

// ReplaceConf calls POST /api/tunnels/replace?id=<tunnelID> — replaces an
// existing tunnel's config in-place. Returns the updated Tunnel.
func (c *Client) ReplaceConf(ctx context.Context, tunnelID, rawConf, name, backend string) (*Tunnel, error) {
	return c.confPost(ctx, "/api/tunnels/replace?id="+url.QueryEscape(tunnelID), rawConf, name, backend)
}

// DeleteTunnel calls POST /api/tunnels/delete?id=<tunnelID>.
func (c *Client) DeleteTunnel(ctx context.Context, tunnelID string) error {
	return c.post(ctx, "/api/tunnels/delete?id="+url.QueryEscape(tunnelID), nil, nil)
}

// ExportConf fetches the raw WireGuard/AmneziaWG config via
// GET /api/tunnels/export?id=<tunnelID> (text/plain). Response bodies are
// never included in error strings so private keys cannot leak into logs.
func (c *Client) ExportConf(ctx context.Context, tunnelID string) (string, error) {
	path := "/api/tunnels/export?id=" + url.QueryEscape(tunnelID)
	resp, err := c.do(ctx, http.MethodGet, path, nil, "")
	if err != nil {
		return "", fmt.Errorf("awgmgr GET /api/tunnels/export: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return "", fmt.Errorf("awgmgr read /api/tunnels/export: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("%w: экспорт конфига не поддерживается этой сборкой awg-manager", ErrUnsupportedByRouter)
	}
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("awgmgr /api/tunnels/export: HTTP %d", resp.StatusCode)
	}
	conf := strings.TrimSpace(string(body))
	if conf == "" {
		return "", fmt.Errorf("awgmgr /api/tunnels/export: empty config")
	}
	return conf, nil
}

// GetEnv is a public version of the lowercase get helper. Used by callers in
// other packages (internal/agent/actions) that need to issue typed GETs
// against awg-manager without duplicating the HTTP plumbing.
func (c *Client) GetEnv(ctx context.Context, path string, out any) error {
	return c.get(ctx, path, out)
}

func (c *Client) confPost(ctx context.Context, path, rawConf, name, backend string) (*Tunnel, error) {
	start := time.Now()
	body, err := json.Marshal(struct {
		Content string `json:"content"`
		Name    string `json:"name"`
		Backend string `json:"backend,omitempty"`
	}{Content: rawConf, Name: name, Backend: backend})
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, http.MethodPost, path, bytes.NewReader(body), "application/json")
	if err != nil {
		slog.Warn("awgmgr request failed", "method", "POST", "path", path, "err", err, "duration_ms", time.Since(start).Milliseconds())
		return nil, fmt.Errorf("awgmgr POST %s: %w", path, err)
	}
	defer resp.Body.Close()
	slog.Debug("awgmgr", "method", "POST", "path", path, "status", resp.StatusCode, "duration_ms", time.Since(start).Milliseconds())
	rb, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("awgmgr read %s: %w", path, err)
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("awgmgr %s: HTTP %d: %s", path, resp.StatusCode, snippet(rb))
	}
	var env Envelope[Tunnel]
	if err := json.Unmarshal(rb, &env); err != nil {
		return nil, fmt.Errorf("awgmgr %s: decode: %w", path, err)
	}
	if !env.Success {
		return nil, fmt.Errorf("awgmgr %s: success=false", path)
	}
	return &env.Data, nil
}
