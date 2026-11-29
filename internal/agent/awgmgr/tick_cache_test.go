package awgmgr

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

func TestTickCacheDeduplicatesConcurrentCacheableGETs(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tunnels/all" {
			hits.Add(1)
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[{"id":"awg10","name":"nl","run_state":"running","enabled":true}]}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := New(srv.URL)
	ctx := WithTickCache(context.Background())

	const callers = 5
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := c.TunnelsAll(ctx)
			if err != nil {
				errs <- err
				return
			}
			if len(res.Tunnels) != 1 || res.Tunnels[0].ID != "awg10" {
				errs <- context.DeadlineExceeded
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("GET /api/tunnels/all hits = %d, want 1", got)
	}
}

func TestTickCacheSkipsFreshAndNonTickRequests(t *testing.T) {
	var hits atomic.Int32
	var freshHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RequestURI() {
		case "/api/tunnels/all":
			hits.Add(1)
			_, _ = w.Write([]byte(`{"success":true,"data":{"tunnels":[]}}`))
		case "/api/access-policies?refresh=true":
			freshHits.Add(1)
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(srv.URL)
	tickCtx := WithTickCache(context.Background())

	// Non-whitelisted fresh query must hit every time even inside tickCtx.
	if _, err := c.AccessPoliciesFresh(tickCtx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.AccessPoliciesFresh(tickCtx); err != nil {
		t.Fatal(err)
	}
	if got := freshHits.Load(); got != 2 {
		t.Fatalf("AccessPoliciesFresh hits = %d, want 2", got)
	}

	// Calls without WithTickCache must never reuse cache.
	if _, err := c.TunnelsAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.TunnelsAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("uncached TunnelsAll hits = %d, want 2", got)
	}
}
