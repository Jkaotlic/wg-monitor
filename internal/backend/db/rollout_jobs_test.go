package db

import (
	"path/filepath"
	"testing"
	"time"
)

func TestRolloutJobsPersistTargetsAndResumeState(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "rollout.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	first, _ := d.Users().Insert("canary", "token-rollout-1", "", "")
	second, _ := d.Users().Insert("rest", "token-rollout-2", "", "")
	now := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	job := RolloutJob{ID: "rollout-1", TargetVersion: "v1.2.3", State: "planned", CreatedBy: 77, CreatedAt: now, UpdatedAt: now}
	if err := d.Rollouts().Create(job, []int64{first, second}, ""); err != nil {
		t.Fatal(err)
	}
	if err := d.Rollouts().Transition("rollout-1", "planned", "canary_pending", "", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	got, targets, err := d.Rollouts().Get("rollout-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "canary_pending" || len(targets) != 2 || targets[0].RouterID != first || targets[0].Role != "canary" || targets[1].Role != "fleet" {
		t.Fatalf("job=%+v targets=%+v", got, targets)
	}
	// Re-open proves the state is not process memory.
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d, err = Open(filepath.Join(filepath.Dir(d.Path()), "rollout.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	got, _, err = d.Rollouts().Get("rollout-1")
	if err != nil || got.State != "canary_pending" {
		t.Fatalf("resumed job=%+v err=%v", got, err)
	}
}

func TestRolloutTargetCanOnlyQueueOnce(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "rollout.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	uid, _ := d.Users().Insert("canary", "token-rollout-once", "", "")
	now := time.Now().UTC()
	if err := d.Rollouts().Create(RolloutJob{ID: "r", TargetVersion: "v1", State: "planned", CreatedAt: now, UpdatedAt: now}, []int64{uid}, ""); err != nil {
		t.Fatal(err)
	}
	queued, err := d.Rollouts().MarkTargetQueued("r", uid, "cmd-1", now)
	if err != nil || !queued {
		t.Fatalf("first queued=%v err=%v", queued, err)
	}
	queued, err = d.Rollouts().MarkTargetQueued("r", uid, "cmd-2", now)
	if err != nil || queued {
		t.Fatalf("second queued=%v err=%v", queued, err)
	}
}

func TestRolloutReplacementRollsBackIfTargetsCannotBeSaved(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "rollout.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	id, err := d.Users().Insert("canary", "token-rollout-replace", "", "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	old := RolloutJob{ID: "old", TargetVersion: "v1.2.3", State: "paused", CreatedAt: now, UpdatedAt: now}
	if err := d.Rollouts().Create(old, []int64{id}, ""); err != nil {
		t.Fatal(err)
	}
	next := RolloutJob{ID: "next", TargetVersion: "v1.2.4", State: "planned", CreatedAt: now, UpdatedAt: now}
	if err := d.Rollouts().Create(next, []int64{id, id}, old.ID); err == nil {
		t.Fatal("replacement unexpectedly accepted duplicate targets")
	}
	active, _, err := d.Rollouts().Active()
	if err != nil || active.ID != old.ID || active.State != "paused" {
		t.Fatalf("lost previous rollout: job=%+v err=%v", active, err)
	}
}

func TestStopAndAgentDeliveryHaveOneDurableOrdering(t *testing.T) {
	for _, first := range []string{"stop", "delivery"} {
		t.Run(first, func(t *testing.T) {
			d, err := Open(filepath.Join(t.TempDir(), "rollout.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			uid, _ := d.Users().Insert("canary", "rollout-token", "", "")
			now := time.Now().UTC()
			job := RolloutJob{ID: "job", TargetVersion: "v1.2.3", State: "planned", CreatedAt: now, UpdatedAt: now}
			if err := d.Rollouts().Create(job, []int64{uid}, ""); err != nil {
				t.Fatal(err)
			}
			if queued, err := d.Rollouts().MarkTargetQueued(job.ID, uid, "queued-command", now); err != nil || !queued {
				t.Fatalf("queue target: %v %v", queued, err)
			}
			if err := d.Users().MarkPendingDeployAssignment(uid, PendingDeployState{Version: job.TargetVersion, Since: now.Format(time.RFC3339Nano), RolloutID: job.ID}); err != nil {
				t.Fatal(err)
			}
			if err := d.Rollouts().Transition(job.ID, "planned", "canary_pending", "", now); err != nil {
				t.Fatal(err)
			}
			stop := func() {
				t.Helper()
				if err := d.Rollouts().Cancel(job.ID, now.Add(time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			if first == "stop" {
				stop()
			}
			claimed, err := d.Rollouts().ClaimCommand(job.ID, uid, job.TargetVersion, now.Add(time.Second), "")
			if err != nil || claimed != (first == "delivery") {
				t.Fatalf("claimed=%v first=%s err=%v", claimed, first, err)
			}
			if first == "delivery" {
				stop()
			}
			_, targets, err := d.Rollouts().Get(job.ID)
			if err != nil || len(targets) != 1 {
				t.Fatalf("stopped targets=%v err=%v", targets, err)
			}
			r := targets[0]
			if r.Pending || (r.DispatchedAt != nil) != claimed || (r.RevokedAt != nil) == claimed {
				t.Fatalf("stop must distinguish claimed and revoked: %+v", r)
			}
		})
	}
}

func TestBackendVersionChangeRetiresSleepingCampaignAssignments(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "rollout.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	uid, _ := d.Users().Insert("sleeping", "rollout-sleeping", "", "")
	now := time.Now().UTC()
	job := RolloutJob{ID: "job", TargetVersion: "v1.2.2", BackendVersion: "v1.2.3-rc1", State: "rolling", CreatedAt: now, UpdatedAt: now}
	if err := d.Rollouts().Create(job, []int64{uid}, ""); err != nil {
		t.Fatal(err)
	}
	if queued, err := d.Rollouts().MarkTargetQueued(job.ID, uid, "queued-command", now); err != nil || !queued {
		t.Fatalf("queue target: %v %v", queued, err)
	}
	if err := d.Users().MarkPendingDeployAssignment(uid, PendingDeployState{Version: job.TargetVersion, Since: now.Format(time.RFC3339Nano), RolloutID: job.ID}); err != nil {
		t.Fatal(err)
	}
	if err := d.Rollouts().Transition(job.ID, "rolling", "complete", "", now); err != nil {
		t.Fatal(err)
	}
	if allowed, err := d.Rollouts().DispatchAllowed(job.ID, job.BackendVersion); err != nil || !allowed {
		t.Fatalf("explicit stable release not deliverable under its original backend: %v %v", allowed, err)
	}
	if allowed, err := d.Rollouts().DispatchAllowed(job.ID, "v1.2.3"); err != nil || allowed {
		t.Fatalf("old campaign allowed by new backend: %v %v", allowed, err)
	}
	if err := d.Rollouts().FailStaleCampaigns("v1.2.3", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, targets, err := d.Rollouts().Get(job.ID)
	if err != nil || got.State != "failed" || got.PauseReason != "backend_changed" ||
		len(targets) != 1 || targets[0].Pending || targets[0].RevokedAt == nil {
		t.Fatalf("campaign retained stale target: %+v %+v %v", got, targets, err)
	}
}

func TestRolloutPauseAndFailPersistRouterAndCheck(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "rollout.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	uid, _ := d.Users().Insert("snekhaev", "rollout-detail", "", "")
	now := time.Now().UTC()
	job := RolloutJob{ID: "job-detail", TargetVersion: "v1.0.1", State: "observing", CreatedAt: now, UpdatedAt: now}
	if err := d.Rollouts().Create(job, []int64{uid}, ""); err != nil {
		t.Fatal(err)
	}
	if err := d.Rollouts().TransitionWithDetail(job.ID, "observing", "paused", "failed_post_update_check", "snekhaev", "dns", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	got, _, err := d.Rollouts().Get(job.ID)
	if err != nil || got.State != "paused" || got.PauseReason != "failed_post_update_check" || got.PauseRouter != "snekhaev" || got.PauseCheck != "dns" {
		t.Fatalf("after pause: got=%+v err=%v", got, err)
	}
	if err := d.Rollouts().FailWithDetail(job.ID, "timed_out", got.PauseRouter, got.PauseCheck, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, _, err = d.Rollouts().Get(job.ID)
	if err != nil || got.State != "failed" || got.PauseReason != "timed_out" || got.PauseRouter != "snekhaev" || got.PauseCheck != "dns" {
		t.Fatalf("after fail: got=%+v err=%v", got, err)
	}
}
