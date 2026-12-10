package checks

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestEntwareSpaceCheckThresholdsAndCache(t *testing.T) {
	now := time.Unix(1700000000, 0)
	calls := 0
	dfOut := "Filesystem           1K-blocks      Used Available Use% Mounted on\n/dev/sda1              1000000    970000     30000  97% /opt\n"
	chk := &EntwareSpaceCheck{
		MinInterval: 5 * time.Minute,
		Now:         func() time.Time { return now },
		Exec: func(_ context.Context, name string, args ...string) ([]byte, error) {
			calls++
			return []byte(dfOut), nil
		},
	}

	got := chk.Run(context.Background(), Deps{})
	if got.Name != "entware_space" || got.Status != "fail" || got.Details["free_pct"] != int64(3) || got.Details["low"] != true {
		t.Fatalf("unexpected critical check: %+v", got)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}

	// Second call within MinInterval reuses cached result without spawning df.
	now = now.Add(time.Minute)
	dfOut = "Filesystem           1K-blocks      Used Available Use% Mounted on\n/dev/sda1              1000000    500000    500000  50% /opt\n"
	got2 := chk.Run(context.Background(), Deps{})
	if calls != 1 || got2.Status != "fail" {
		t.Fatalf("expected cached fail without exec: calls=%d got=%+v", calls, got2)
	}

	// Invalidate forces immediate re-probe.
	chk.Invalidate()
	got3 := chk.Run(context.Background(), Deps{})
	if calls != 2 || got3.Status != "ok" || got3.Details["low"] != false {
		t.Fatalf("expected ok after Invalidate: calls=%d got=%+v", calls, got3)
	}
}

func TestEntwareSpaceCheckLowWarningAndUnavailable(t *testing.T) {
	chk := &EntwareSpaceCheck{
		Exec: func(context.Context, string, ...string) ([]byte, error) {
			return []byte("Filesystem 1K-blocks Used Available Use% Mounted on\n/dev/sda1 1000000 920000 80000 92% /opt\n"), nil
		},
	}
	got := chk.Run(context.Background(), Deps{})
	if got.Status != "ok" || got.Details["low"] != true || got.Details["free_pct"] != int64(8) {
		t.Fatalf("expected ok+low for 8%% free: %+v", got)
	}

	now := time.Unix(1700000000, 0)
	failNext := true
	execCalls := 0
	unavail := &EntwareSpaceCheck{
		MinInterval: 5 * time.Minute,
		Now:         func() time.Time { return now },
		Exec: func(context.Context, string, ...string) ([]byte, error) {
			execCalls++
			if failNext {
				return nil, errors.New("df: /opt: No such file or directory")
			}
			return []byte("Filesystem 1K-blocks Used Available Use% Mounted on\n/dev/sda1 1000000 500000 500000 50% /opt\n"), nil
		},
	}
	gotU := unavail.Run(context.Background(), Deps{})
	if gotU.Status != "ok" || gotU.Details["unverified"] != true || gotU.Details["unavailable"] != true {
		t.Fatalf("missing /opt should be ok+unverified+unavailable: %+v", gotU)
	}

	// Error must NOT be cached for 5 minutes: next call probes immediately.
	failNext = false
	now = now.Add(time.Second)
	gotRecovered := unavail.Run(context.Background(), Deps{})
	if execCalls != 2 || gotRecovered.Status != "ok" || gotRecovered.Details["unverified"] == true {
		t.Fatalf("expected immediate retry after df error without waiting MinInterval: calls=%d got=%+v", execCalls, gotRecovered)
	}
}
