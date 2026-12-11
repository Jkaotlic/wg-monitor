package rollout

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
)

func rolloutDB(t *testing.T) (*db.DB, []int64) {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "rollout.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	a, _ := d.Users().Insert("a", "rollout-a", "", "")
	b, _ := d.Users().Insert("b", "rollout-b", "", "")
	return d, []int64{a, b}
}

func TestSelectCanaryPrefersFreshHealthyRouter(t *testing.T) {
	got := SelectCanary([]Candidate{
		{RouterID: 3, Fresh: true, HardIncidents: 1},
		{RouterID: 2, Fresh: false},
		{RouterID: 4, Fresh: true},
	})
	if got != 4 {
		t.Fatalf("canary=%d", got)
	}
}

func TestEngineCanaryObservationThenFleetAndCompletion(t *testing.T) {
	d, ids := rolloutDB(t)
	now := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	probes := map[int64]Probe{}
	deploys := map[int64]int{}
	e := Engine{DB: d, ObservationWindow: 10 * time.Minute, Now: func() time.Time { return now }, Deploy: func(id int64, target string) (string, error) {
		deploys[id]++
		return "cmd-" + string(rune('0'+id)), nil
	}, Probe: func(id int64, _ time.Time) Probe { return probes[id] }}
	job, err := e.Create("v1.2.3", 77, ids, "")
	if err != nil {
		t.Fatal(err)
	}

	job, err = e.Tick(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != "canary_pending" || deploys[ids[0]] != 1 || deploys[ids[1]] != 0 {
		t.Fatalf("job=%+v deploys=%v", job, deploys)
	}
	probes[ids[0]] = Probe{Fresh: true, Version: "v1.2.3"}
	now = now.Add(time.Minute)
	job, _ = e.Tick(job.ID)
	if job.State != "observing" {
		t.Fatalf("job=%+v", job)
	}
	now = now.Add(10 * time.Minute)
	job, err = e.Tick(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != "rolling" || deploys[ids[1]] != 1 {
		t.Fatalf("job=%+v deploys=%v", job, deploys)
	}
	probes[ids[1]] = Probe{Fresh: true, Version: "v1.2.3"}
	now = now.Add(time.Minute)
	job, err = e.Tick(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != "complete" {
		t.Fatalf("job=%+v", job)
	}
}

func TestEngineDoesNotAdvanceWhenObservationWriteFails(t *testing.T) {
	d, ids := rolloutDB(t)
	now := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	e := Engine{
		DB:  d,
		Now: func() time.Time { return now },
		Deploy: func(int64, string) (string, error) {
			return "cmd", nil
		},
		Probe: func(int64, time.Time) Probe {
			return Probe{Fresh: true, Version: "v1"}
		},
	}
	job, err := e.Create("v1", 1, ids, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Tick(job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SQL().Exec(`CREATE TRIGGER fail_observed BEFORE UPDATE OF status ON rollout_targets
		WHEN NEW.status = 'observed' BEGIN SELECT RAISE(FAIL, 'observed write failed'); END`); err != nil {
		t.Fatal(err)
	}
	job, err = e.Tick(job.ID)
	if err == nil {
		t.Fatal("expected observed write failure")
	}
	if job.State != "canary_pending" {
		t.Fatalf("rollout advanced despite failed target write: %+v", job)
	}
	_, targets, getErr := d.Rollouts().Get(job.ID)
	if getErr != nil {
		t.Fatal(getErr)
	}
	if targets[0].Status != "queued" {
		t.Fatalf("target status=%q, want queued", targets[0].Status)
	}
}

func TestEnginePausesOnCanaryIncidentAndDoesNotDoubleEnqueueAfterRestart(t *testing.T) {
	d, ids := rolloutDB(t)
	now := time.Now().UTC()
	deploys := 0
	probe := Probe{}
	makeEngine := func() Engine {
		return Engine{DB: d, Now: func() time.Time { return now }, Deploy: func(int64, string) (string, error) { deploys++; return "cmd", nil }, Probe: func(int64, time.Time) Probe { return probe }}
	}
	e := makeEngine()
	job, err := e.Create("v1", 1, ids, "")
	if err != nil {
		t.Fatal(err)
	}
	job, err = e.Tick(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if deploys != 1 {
		t.Fatalf("deploys=%d", deploys)
	}
	// A fresh Engine simulates process restart; persisted state must prevent a second enqueue.
	e = makeEngine()
	job, err = e.Tick(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if deploys != 1 {
		t.Fatalf("double enqueue after restart: %d", deploys)
	}
	probe = Probe{Fresh: true, Version: "v1", NewHardIncidents: 1}
	job, err = e.Tick(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != "paused" || job.PauseReason != "new_hard_incident" {
		t.Fatalf("job=%+v", job)
	}
}

func TestEnginePausesWhenRestartFindsUncertainDispatch(t *testing.T) {
	d, ids := rolloutDB(t)
	now := time.Now().UTC()
	deploys := 0
	e := Engine{DB: d, Now: func() time.Time { return now }, Deploy: func(int64, string) (string, error) {
		deploys++
		return "cmd", nil
	}}
	job, err := e.Create("v1", 1, ids, "")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := d.Rollouts().MarkTargetQueued(job.ID, ids[0], "dispatching", now); err != nil || !ok {
		t.Fatalf("seed uncertain dispatch: ok=%v err=%v", ok, err)
	}
	job, err = e.Tick(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != "paused" || job.PauseReason != "dispatch_uncertain" || deploys != 0 {
		t.Fatalf("unsafe restart handling: job=%+v deploys=%d", job, deploys)
	}
}

func TestEnginePausesWhenCanaryRevertsDuringObservation(t *testing.T) {
	d, ids := rolloutDB(t)
	now := time.Now().UTC()
	deploys := 0
	probe := Probe{Fresh: true, Version: "v1.2.3"}
	e := Engine{
		DB: d, ObservationWindow: time.Minute, Now: func() time.Time { return now },
		Deploy: func(int64, string) (string, error) { deploys++; return "cmd", nil },
		Probe:  func(int64, time.Time) Probe { return probe },
	}
	job, err := e.Create("v1.2.3", 1, ids, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"canary_pending", "observing"} {
		got, err := e.Tick(job.ID)
		if err != nil || got.State != want {
			t.Fatalf("job=%+v err=%v, want %s", got, err, want)
		}
	}
	probe.Version = "v1.2.2"
	now = now.Add(time.Minute)
	got, err := e.Tick(job.ID)
	if err != nil || got.State != "paused" || got.PauseReason != "canary_version_changed" || deploys != 1 {
		t.Fatalf("job=%+v err=%v deploys=%d", got, err, deploys)
	}
}

func TestEngineCancelIsPersistent(t *testing.T) {
	d, ids := rolloutDB(t)
	e := Engine{DB: d, Deploy: func(int64, string) (string, error) { return "cmd", nil }, Probe: func(int64, time.Time) Probe { return Probe{} }}
	job, err := e.Create("v1", 1, ids, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Cancel(job.ID); err != nil {
		t.Fatal(err)
	}
	got, _, err := d.Rollouts().Get(job.ID)
	if err != nil || got.State != "cancelled" {
		t.Fatalf("job=%+v err=%v", got, err)
	}
}

func TestEngineFailedCanaryStopsAndReleasesActiveSlot(t *testing.T) {
	d, ids := rolloutDB(t)
	now := time.Now().UTC()
	e := Engine{
		DB: d, Now: func() time.Time { return now },
		Deploy: func(int64, string) (string, error) { return "cmd", nil },
		Probe: func(int64, time.Time) Probe {
			return Probe{Fresh: true, Version: "v1.2.2", LastSeenAt: now}
		},
	}
	job, err := e.Create("v1.2.3", 1, ids, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Tick(job.ID); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	job, err = e.Tick(job.ID)
	if err != nil || job.State != "failed" || job.PauseReason != "install_failed" {
		t.Fatalf("job=%+v err=%v", job, err)
	}
	if _, err := e.Create("v1.2.3", 1, ids, ""); err != nil {
		t.Fatalf("could not start fresh campaign: %v", err)
	}
}

func TestEngineControlsWaveSizeUntilPreviousRoutersReport(t *testing.T) {
	d, ids := rolloutDB(t)
	for _, name := range []string{"c", "d", "e"} {
		id, err := d.Users().Insert(name, "rollout-"+name, "", "")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	target := "v1.2.3"
	now := time.Now().UTC()
	upgraded := map[int64]bool{}
	var sent []int64
	e := Engine{DB: d, ObservationWindow: time.Minute, Now: func() time.Time { return now },
		Deploy: func(id int64, _ string) (string, error) {
			sent = append(sent, id)
			return "command", nil
		},
		Probe: func(id int64, _ time.Time) Probe {
			version := "v1.2.2"
			if upgraded[id] {
				version = target
			}
			return Probe{Fresh: true, Version: version, LastSeenAt: now, PendingVersion: target}
		},
	}
	job, err := e.Create(target, 1, ids, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Tick(job.ID); err != nil {
		t.Fatal(err)
	}
	upgraded[ids[0]] = true
	if _, err := e.Tick(job.ID); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := e.Tick(job.ID); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 3 {
		t.Fatalf("first wave dispatched %v, want canary plus two devices", sent)
	}
	if _, err := e.Tick(job.ID); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 3 {
		t.Fatalf("sent another wave before fresh confirmations: %v", sent)
	}
	upgraded[ids[1]], upgraded[ids[2]] = true, true
	now = now.Add(time.Minute)
	if _, err := e.Tick(job.ID); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 5 {
		t.Fatalf("second wave not sent after fresh confirmations: %v", sent)
	}
}

func TestEngineCountsDistinctFreshCanaryReports(t *testing.T) {
	d, ids := rolloutDB(t)
	now := time.Now().UTC()
	reported := now.Add(time.Second)
	var deployed int
	e := Engine{
		DB: d, RequiredReports: 3, ObservationWindow: time.Minute, Now: func() time.Time { return now },
		Deploy: func(int64, string) (string, error) { deployed++; return "command", nil },
		Probe: func(int64, time.Time) Probe {
			return Probe{Fresh: true, Version: "v1.2.3", LastSeenAt: reported}
		},
	}
	job, err := e.Create("v1.2.3", 1, ids, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, delta := range []time.Duration{0, time.Second, time.Minute, time.Second} {
		now = now.Add(delta)
		if _, err := e.Tick(job.ID); err != nil {
			t.Fatal(err)
		}
	}
	if deployed != 1 {
		t.Fatalf("polling the same report released fleet, dispatches=%d", deployed)
	}
	for range 2 {
		now = now.Add(time.Second)
		reported = now
		if _, err := e.Tick(job.ID); err != nil {
			t.Fatal(err)
		}
	}
	if deployed != 2 {
		t.Fatalf("distinct confirmations did not release fleet, dispatches=%d", deployed)
	}
}

func TestEngineDistinguishesOfflineFleetTargetFromLostReports(t *testing.T) {
	for _, tc := range []struct {
		name       string
		seenBefore time.Duration
		hard       int
		wantState  string
		wantReason string
	}{
		{name: "already offline", seenBefore: time.Hour, wantState: "complete"},
		{name: "lost reports after dispatch", seenBefore: time.Minute, wantState: "paused", wantReason: "report_gap"},
		{name: "hard incident", seenBefore: time.Hour, hard: 1, wantState: "paused", wantReason: "new_hard_incident"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, ids := rolloutDB(t)
			queuedAt := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
			now := queuedAt.Add(6 * time.Minute)
			job := db.RolloutJob{ID: "r", TargetVersion: "v1.2.3", State: "rolling", CreatedAt: queuedAt, UpdatedAt: queuedAt}
			if err := d.Rollouts().Create(job, ids, ""); err != nil {
				t.Fatal(err)
			}
			for _, id := range ids {
				if ok, err := d.Rollouts().MarkTargetQueued(job.ID, id, "cmd", queuedAt); err != nil || !ok {
					t.Fatalf("seed queued target: ok=%v err=%v", ok, err)
				}
			}
			if err := d.Rollouts().MarkTargetObserved(job.ID, ids[0], queuedAt); err != nil {
				t.Fatal(err)
			}
			e := Engine{DB: d, Now: func() time.Time { return now }, Probe: func(id int64, _ time.Time) Probe {
				if id == ids[0] {
					return Probe{Fresh: true, Version: job.TargetVersion}
				}
				return Probe{ReportGap: true, LastSeenAt: queuedAt.Add(-tc.seenBefore), PendingVersion: job.TargetVersion, NewHardIncidents: tc.hard}
			}}
			got, err := e.Tick(job.ID)
			if err != nil || got.State != tc.wantState || got.PauseReason != tc.wantReason {
				t.Fatalf("job=%+v err=%v, want state=%s reason=%s", got, err, tc.wantState, tc.wantReason)
			}
		})
	}
}

func TestEngineOnStopCalledOnPauseAndFail(t *testing.T) {
	t.Run("pause", func(t *testing.T) {
		d, ids := rolloutDB(t)
		now := time.Now().UTC()
		var stopped []string
		e := Engine{
			DB: d, Now: func() time.Time { return now },
			Deploy: func(int64, string) (string, error) { return "cmd", nil },
			Probe:  func(int64, time.Time) Probe { return Probe{Fresh: true, Version: "v1.0.0", NewHardIncidents: 1} },
			OnStop: func(jobID string) { stopped = append(stopped, jobID) },
		}
		job, err := e.Create("v1.0.1", 1, ids, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.Tick(job.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Tick(job.ID); err != nil {
			t.Fatal(err)
		}
		if len(stopped) != 1 || stopped[0] != job.ID {
			t.Fatalf("stopped=%v, want [%s]", stopped, job.ID)
		}
	})

	t.Run("fail", func(t *testing.T) {
		d, ids := rolloutDB(t)
		now := time.Now().UTC()
		var stopped []string
		e := Engine{
			DB: d, Now: func() time.Time { return now },
			Deploy: func(int64, string) (string, error) { return "cmd", nil },
			Probe: func(int64, time.Time) Probe {
				return Probe{Fresh: true, Version: "v1.0.0", LastSeenAt: now}
			},
			OnStop: func(jobID string) { stopped = append(stopped, jobID) },
		}
		job, err := e.Create("v1.0.1", 1, ids, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.Tick(job.ID); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Hour)
		if _, err := e.Tick(job.ID); err != nil {
			t.Fatal(err)
		}
		if len(stopped) != 1 || stopped[0] != job.ID {
			t.Fatalf("stopped=%v, want [%s]", stopped, job.ID)
		}
	})
}

func TestEngineDefersOfflineFleetWaveImmediatelyIncludingZeroLastSeen(t *testing.T) {
	d, ids := rolloutDB(t)
	now := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	probes := map[int64]Probe{
		ids[0]: {Fresh: true, Version: "v1.0.0", LastSeenAt: now},
		ids[1]: {Fresh: false, ReportGap: true, LastSeenAt: time.Time{}, PendingVersion: "v1.0.0"},
	}
	e := Engine{
		DB: d, ObservationWindow: time.Minute, Now: func() time.Time { return now },
		Deploy: func(id int64, target string) (string, error) {
			p := probes[id]
			p.PendingVersion = target
			probes[id] = p
			return "cmd", nil
		},
		Probe: func(id int64, _ time.Time) Probe { return probes[id] },
	}
	job, err := e.Create("v1.0.1", 1, ids, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Tick(job.ID); err != nil {
		t.Fatal(err)
	}
	probes[ids[0]] = Probe{Fresh: true, Version: "v1.0.1", LastSeenAt: now}
	for _, want := range []string{"observing", "rolling"} {
		now = now.Add(time.Minute)
		got, err := e.Tick(job.ID)
		if err != nil || got.State != want {
			t.Fatalf("job=%+v err=%v, want %s", got, err, want)
		}
	}
	_, targets, err := d.Rollouts().Get(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !targets[1].Deferred {
		t.Fatalf("expected offline fleet target to be marked deferred immediately: %+v", targets[1])
	}
	now = now.Add(time.Minute)
	got, err := e.Tick(job.ID)
	if err != nil || got.State != "complete" {
		t.Fatalf("job=%+v err=%v, want complete without report_gap pause", got, err)
	}
}

func TestEngineRecordsRouterAndCheckOnPauseAndTimeout(t *testing.T) {
	d, ids := rolloutDB(t)
	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	probes := map[int64]Probe{
		ids[0]: {Fresh: true, Version: "v1.0.0", LastSeenAt: now, RouterName: "snekhaev"},
		ids[1]: {Fresh: true, Version: "v1.0.0", LastSeenAt: now, RouterName: "alyaba"},
	}
	e := Engine{
		DB: d, ObservationWindow: time.Minute, InstallTimeout: 10 * time.Minute,
		Now:    func() time.Time { return now },
		Deploy: func(int64, string) (string, error) { return "cmd", nil },
		Probe:  func(id int64, _ time.Time) Probe { return probes[id] },
	}
	job, err := e.Create("v1.0.1", 1, ids, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Tick(job.ID); err != nil {
		t.Fatal(err)
	}
	probes[ids[0]] = Probe{
		Fresh: true, Version: "v1.0.1", LastSeenAt: now,
		CriticalFailed: true, RouterName: "snekhaev", FailedCheck: "dns",
	}
	now = now.Add(time.Minute)
	got, err := e.Tick(job.ID)
	if err != nil || got.State != "paused" || got.PauseReason != "failed_post_update_check" ||
		got.PauseRouter != "snekhaev" || got.PauseCheck != "dns" {
		t.Fatalf("paused job=%+v err=%v", got, err)
	}

	// Verify report_gap timeout retains PauseRouter.
	d2, ids2 := rolloutDB(t)
	probes2 := map[int64]Probe{
		ids2[0]: {Fresh: true, Version: "v1.0.0", LastSeenAt: now, RouterName: "testkeen"},
		ids2[1]: {Fresh: true, Version: "v1.0.0", LastSeenAt: now, RouterName: "de4ddy"},
	}
	e2 := Engine{
		DB: d2, InstallTimeout: 10 * time.Minute,
		Now:    func() time.Time { return now },
		Deploy: func(int64, string) (string, error) { return "cmd", nil },
		Probe:  func(id int64, _ time.Time) Probe { return probes2[id] },
	}
	job2, err := e2.Create("v1.0.1", 1, ids2, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e2.Tick(job2.ID); err != nil {
		t.Fatal(err)
	}
	probes2[ids2[0]] = Probe{Fresh: false, ReportGap: true, Version: "v1.0.0", LastSeenAt: now, RouterName: "testkeen"}
	now = now.Add(time.Minute)
	got2, err := e2.Tick(job2.ID)
	if err != nil || got2.State != "paused" || got2.PauseReason != "report_gap" || got2.PauseRouter != "testkeen" {
		t.Fatalf("paused2=%+v err=%v", got2, err)
	}
	now = now.Add(15 * time.Minute)
	got2, err = e2.Tick(job2.ID)
	if err != nil || got2.State != "failed" || got2.PauseReason != "timed_out" || got2.PauseRouter != "testkeen" {
		t.Fatalf("timed_out2=%+v err=%v", got2, err)
	}
}
