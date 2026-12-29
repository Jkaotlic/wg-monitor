package awgmgr

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

type tickCacheKey struct{}

type tickEntry struct {
	done chan struct{}
	body []byte
	err  error
}

type tickCache struct {
	mu      sync.Mutex
	entries map[string]*tickEntry
}

// WithTickCache attaches a per-tick singleflight GET cache to ctx so
// concurrent checks inside one Reporter.runAll tick share read-only
// awg-manager responses instead of issuing duplicate HTTP calls.
func WithTickCache(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, tickCacheKey{}, &tickCache{entries: make(map[string]*tickEntry)})
}

func tickCacheFromContext(ctx context.Context) *tickCache {
	if ctx == nil {
		return nil
	}
	tc, _ := ctx.Value(tickCacheKey{}).(*tickCache)
	return tc
}

// tickCacheablePath restricts singleflight caching strictly to idempotent
// read-only GET endpoints used by periodic checks; refresh queries, logs,
// diagnostics, and mutations are never cached.
func tickCacheablePath(path string) bool {
	switch path {
	case "/api/tunnels/all",
		"/api/pingcheck/status",
		"/api/monitoring/matrix",
		"/api/routing/access-policies",
		"/api/routing/policy-interfaces",
		"/api/routing/tunnels",
		"/api/dns-routes/list",
		"/api/static-routes/list",
		"/api/client-routes",
		"/api/singbox/router/status",
		"/api/autolist/status",
		"/api/firc/status",
		"/api/awgm-route/status",
		"/api/firc/groups",
		"/api/settings/get",
		"/api/system/info",
		"/api/system/hydraroute-status",
		"/api/presets",
		"/api/wan/status":
		return true
	default:
		return false
	}
}

func (c *Client) getViaCached(ctx context.Context, tc *tickCache, hc *http.Client, path string, out any, limit int64, failLevel slog.Level) error {
	key := fmt.Sprintf("%s#%d", path, limit)
	tc.mu.Lock()
	if e, ok := tc.entries[key]; ok {
		tc.mu.Unlock()
		select {
		case <-e.done:
		case <-ctx.Done():
			return fmt.Errorf("awgmgr GET %s: %w", path, ctx.Err())
		}
		if e.err != nil {
			return e.err
		}
		if err := json.Unmarshal(e.body, out); err != nil {
			return fmt.Errorf("awgmgr %s: decode: %w (body=%s)", path, err, snippet(e.body))
		}
		return nil
	}
	e := &tickEntry{done: make(chan struct{})}
	tc.entries[key] = e
	tc.mu.Unlock()

	// Preserve non-cancel values (if any), but give the shared fetch its own
	// bounded lifetime so cancelling one sibling check does not abort others.
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if deadline, ok := ctx.Deadline(); ok {
		if d := time.Until(deadline); d > 15*time.Second {
			fetchCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), d)
			defer cancel()
		}
	}

	start := time.Now()
	resp, err := c.doVia(fetchCtx, hc, http.MethodGet, path, nil, "")
	if err != nil {
		slog.Log(fetchCtx, failLevel, "awgmgr request failed", "method", "GET", "path", path, "err", err, "duration_ms", time.Since(start).Milliseconds())
		e.err = fmt.Errorf("awgmgr GET %s: %w", path, err)
		close(e.done)
		return e.err
	}
	defer resp.Body.Close()
	slog.Debug("awgmgr", "method", "GET", "path", path, "status", resp.StatusCode, "duration_ms", time.Since(start).Milliseconds())

	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		e.err = fmt.Errorf("awgmgr read %s: %w", path, err)
		close(e.done)
		return e.err
	}
	if resp.StatusCode != 200 {
		e.err = fmt.Errorf("awgmgr %s: HTTP %d: %s", path, resp.StatusCode, snippet(body))
		close(e.done)
		return e.err
	}
	if int64(len(body)) > limit {
		e.err = fmt.Errorf("awgmgr %s: response larger than %d bytes", path, limit)
		close(e.done)
		return e.err
	}
	e.body = body
	close(e.done)

	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("awgmgr %s: decode: %w (body=%s)", path, err, snippet(body))
	}
	return nil
}
