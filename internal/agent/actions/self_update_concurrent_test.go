//go:build linux || darwin

package actions

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestSelfUpdateSerializesDownloadAndDetachedSwap(t *testing.T) {
	fixture := newFallbackFixture(t)
	firstRequest, releaseDownload := make(chan struct{}), make(chan struct{})
	server, hits := releaseServer(t, fixture.good, func(n int32, _ string) bool {
		if n == 1 {
			close(firstRequest)
			<-releaseDownload
		}
		return false
	})
	useGitHubStub(t, server.URL)
	// The separate process waits on a pipe so the second request races
	// against the swap after the original SelfUpdate call has returned.
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	selfUpdateSwapCommand = func(_ string) *exec.Cmd {
		cmd := exec.Command("sh", "-c", "read -r ignored")
		cmd.Stdin = reader
		return cmd
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	update := func() error {
		_, err := SelfUpdate(ctx, fallbackTestVersion, "", false, server.URL)
		return err
	}
	firstUpdate := make(chan error, 1)
	go func() { firstUpdate <- update() }()
	select {
	case <-firstRequest:
	case err := <-firstUpdate:
		close(releaseDownload)
		t.Fatalf("first update finished before requesting the release: %v", err)
	case <-ctx.Done():
		close(releaseDownload)
		err := <-firstUpdate
		t.Fatalf("first update never requested the release: %v", err)
	}
	duringDownload := update()
	downloadHits := hits.Load()
	close(releaseDownload)
	if err := <-firstUpdate; err != nil {
		t.Fatalf("first update: %v", err)
	}

	duringSwap := update()
	swapHits := hits.Load()
	writer.Close()
	for _, outcome := range []struct {
		phase string
		got   error
		hits  int32
		want  int32
	}{
		{"download", duringDownload, downloadHits, 1},
		{"detached swap", duringSwap, swapHits, 3},
	} {
		if outcome.got == nil || !strings.Contains(outcome.got.Error(), "already in progress") || outcome.hits != outcome.want {
			t.Errorf("during %s: update error=%v, release requests=%d, want busy error and %d requests", outcome.phase, outcome.got, outcome.hits, outcome.want)
		}
	}
	if t.Failed() {
		return
	}
	for {
		err := update()
		if err == nil {
			break
		}
		if !strings.Contains(err.Error(), "already in progress") {
			t.Fatalf("retry after swap exit: %v", err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("new update still blocked after the swap process exited")
		case <-time.After(10 * time.Millisecond):
		}
	}
}
