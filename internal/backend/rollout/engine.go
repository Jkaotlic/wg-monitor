package rollout

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sort"
	"time"

	"github.com/Jkaotlic/wg-monitor/internal/backend/db"
)

var (
	errDispatchUncertain = errors.New("rollout target dispatch is uncertain")
	ErrMaintenance       = errors.New("device maintenance active")
)

const ReportFreshness = 5 * time.Minute

type Candidate struct {
	RouterID      int64
	Fresh         bool
	HardIncidents int
	Arch          string
	Kind          string
	Busy          bool
	Preferred     bool
}

func SelectCanaries(candidates []Candidate) []int64 {
	ordered := append([]Candidate(nil), candidates...)
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if a.Preferred != b.Preferred {
			return a.Preferred
		}
		return a.RouterID < b.RouterID
	})
	selected := make([]int64, 0)
	groups := make(map[[2]string]bool)
	for _, c := range ordered {
		if !c.Fresh || c.HardIncidents != 0 || c.Busy {
			continue
		}
		group := [2]string{c.Arch, c.Kind}
		if groups[group] {
			continue
		}
		groups[group] = true
		selected = append(selected, c.RouterID)
	}
	return selected
}

func SelectCanary(candidates []Candidate) int64 {
	selected := SelectCanaries(candidates)
	if len(selected) == 0 {
		return 0
	}
	return selected[0]
}

type Probe struct {
	Fresh            bool
	Version          string
	NewHardIncidents int
	ReportGap        bool
	LastSeenAt       time.Time
	PendingVersion   string
	Unavailable      bool
	Maintenance      bool
	CriticalFailed   bool
	RouterName       string
	FailedCheck      string
}

type Engine struct {
	DB                *db.DB
	ObservationWindow time.Duration
	InstallTimeout    time.Duration
	RequiredReports   int
	WaveSize          int
	BackendVersion    string
	Now               func() time.Time
	Deploy            func(routerID int64, target string) (commandID string, err error)
	DeployOwned       func(jobID string, routerID int64, target string) (commandID string, err error)
	Probe             func(routerID int64, queuedAt time.Time) Probe
	OnStop            func(jobID string)
}

func (e Engine) now() time.Time {
	if e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}
func (e Engine) window() time.Duration {
	if e.ObservationWindow > 0 {
		return e.ObservationWindow
	}
	return 10 * time.Minute
}

func rolloutID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "rollout-0000000000000000"
	}
	return "rollout-" + hex.EncodeToString(b[:])
}

func (e Engine) Create(target string, actor int64, routerIDs []int64, replacePausedID string) (db.RolloutJob, error) {
	return e.CreateWithCanaries(target, actor, routerIDs, 1, replacePausedID)
}

func (e Engine) CreateWithCanaries(target string, actor int64, routerIDs []int64, canaries int, replacePausedID string) (db.RolloutJob, error) {
	if e.DB == nil || canaries < 1 || canaries > len(routerIDs) {
		return db.RolloutJob{}, errors.New("rollout has no targets")
	}
	now := e.now()
	job := db.RolloutJob{ID: rolloutID(), TargetVersion: target, State: "planned", CreatedBy: actor, CreatedAt: now, UpdatedAt: now, BackendVersion: e.BackendVersion}
	if err := e.DB.Rollouts().CreateWithCanaries(job, routerIDs, canaries, replacePausedID); err != nil {
		return db.RolloutJob{}, err
	}
	return job, nil
}

func (e Engine) Tick(id string) (db.RolloutJob, error) {
	job, targets, err := e.DB.Rollouts().Get(id)
	if err != nil {
		return job, err
	}
	now := e.now()
	switch job.State {
	case "planned":
		if len(targets) == 0 {
			return job, errors.New("rollout has no targets")
		}
		for _, target := range targets {
			if target.Role != "canary" {
				continue
			}
			if err := e.queue(job, target, now); err != nil {
				return e.pause(job, dispatchReason(err), e.probe(target).RouterName, "", now)
			}
		}
		if err := e.DB.Rollouts().Transition(id, "planned", "canary_pending", "", now); err != nil {
			return job, err
		}
	case "canary_pending", "observing", "rolling":
		canaryPhase := job.State != "rolling"
		pending, enoughSamples := false, true
		for _, target := range targets {
			if target.Status == "planned" || target.Status == "skipped" {
				continue
			}
			// Fleet targets dispatched just before a process restart are already
			// in flight even if the observing -> rolling transition did not run.
			if canaryPhase && target.Role == "fleet" {
				continue
			}
			probe := e.probe(target)
			reason, failedCheck := badGate(probe)
			if reason != "" {
				if reason == "report_gap" && target.Role == "fleet" && target.Status == "queued" &&
					target.QueuedAt != nil && target.DispatchedAt == nil && probe.PendingVersion == job.TargetVersion &&
					(target.Deferred || probe.LastSeenAt.IsZero() || probe.LastSeenAt.Before(target.QueuedAt.Add(-ReportFreshness))) {
					if err := e.DB.Rollouts().SetTargetDeferred(id, target.RouterID); err != nil {
						return job, err
					}
					continue
				}
				return e.pause(job, reason, probe.RouterName, failedCheck, now)
			}
			if !e.versionConfirmed(target, probe, job.TargetVersion) {
				if target.Status == "observed" && probe.Fresh {
					return e.pause(job, "canary_version_changed", probe.RouterName, "", now)
				}
				if reason := e.installFailure(target, probe, job.TargetVersion, now); reason != "" {
					if err := e.DB.Rollouts().FailWithDetail(id, reason, probe.RouterName, "", now); err != nil {
						return job, err
					}
					if e.OnStop != nil {
						e.OnStop(id)
					}
					return e.current(id)
				}
				pending = true
				continue
			}
			if err := e.DB.Rollouts().MarkTargetObserved(id, target.RouterID, now); err != nil {
				return e.currentWithError(id, err)
			}
			if err := e.recordSample(job, target, probe, now); err != nil {
				return job, err
			}
		}
		if pending {
			break
		}
		if job.State == "canary_pending" {
			if err := e.DB.Rollouts().Transition(id, job.State, "observing", "", now); err != nil {
				return job, err
			}
			break
		}
		_, targets, err = e.DB.Rollouts().Get(id)
		if err != nil {
			return job, err
		}
		for _, target := range targets {
			if target.Status == "observed" && target.HealthyReports < e.reportCount() {
				enoughSamples = false
				if target.QueuedAt != nil && now.Sub(*target.QueuedAt) >= e.installTimeout()+e.window() {
					if err := e.DB.Rollouts().FailWithDetail(id, "insufficient_reports", e.probe(target).RouterName, "", now); err != nil {
						return job, err
					}
					if e.OnStop != nil {
						e.OnStop(id)
					}
					return e.current(id)
				}
			}
		}
		if !enoughSamples || job.State == "observing" && (job.ObservationStartedAt == nil || now.Sub(*job.ObservationStartedAt) < e.window()) {
			break
		}
		// If a previous process dispatched part of the first wave before
		// dying, supervise that wave before reserving another.
		queued := false
		if job.State == "observing" {
			for _, target := range targets {
				if target.Role != "fleet" || target.Status != "queued" {
					continue
				}
				if target.CommandID == "dispatching" || target.CommandID == "" {
					return e.pause(job, "dispatch_uncertain", e.probe(target).RouterName, "", now)
				}
				queued = true
			}
		}
		var failedRouter string
		if !queued {
			queued, failedRouter, err = e.dispatchWave(job, targets, now)
		}
		if err != nil {
			return e.pause(job, dispatchReason(err), failedRouter, "", now)
		}
		if job.State == "observing" {
			if err := e.DB.Rollouts().Transition(id, job.State, "rolling", "", now); err != nil {
				return job, err
			}
		} else if !queued {
			if err := e.DB.Rollouts().Transition(id, job.State, "complete", "", now); err != nil {
				return job, err
			}
		}
	case "paused":
		switch job.PauseReason {
		case "report_gap", "maintenance_active", "probe_unavailable":
			if now.Sub(job.UpdatedAt) >= e.installTimeout() {
				if err := e.DB.Rollouts().FailWithDetail(id, "timed_out", job.PauseRouter, job.PauseCheck, now); err != nil {
					return job, err
				}
				if e.OnStop != nil {
					e.OnStop(id)
				}
			}
		}
	}
	return e.current(id)
}

func (e Engine) installTimeout() time.Duration {
	if e.InstallTimeout > 0 {
		return e.InstallTimeout
	}
	return 30 * time.Minute
}

func (e Engine) reportCount() int {
	return max(1, e.RequiredReports)
}

func (e Engine) versionConfirmed(target db.RolloutTarget, p Probe, version string) bool {
	return p.Fresh && p.Version == version && (target.QueuedAt == nil ||
		e.RequiredReports <= 1 || !p.LastSeenAt.Before(*target.QueuedAt))
}

func (e Engine) recordSample(job db.RolloutJob, target db.RolloutTarget, p Probe, now time.Time) error {
	seenAt := p.LastSeenAt
	if seenAt.IsZero() && e.RequiredReports <= 1 {
		seenAt = now
	}
	return e.DB.Rollouts().RecordHealthyReport(job.ID, target.RouterID, seenAt)
}

func (e Engine) installFailure(target db.RolloutTarget, p Probe, version string, now time.Time) string {
	if target.QueuedAt == nil {
		return ""
	}
	if p.Fresh && p.Version != "" && p.Version != version && p.PendingVersion != version &&
		p.LastSeenAt.After(*target.QueuedAt) {
		return "install_failed"
	}
	if now.Sub(*target.QueuedAt) >= e.installTimeout() {
		return "timed_out"
	}
	return ""
}

func (e Engine) dispatchWave(job db.RolloutJob, targets []db.RolloutTarget, now time.Time) (bool, string, error) {
	limit := e.WaveSize
	if limit <= 0 {
		limit = 2
	}
	var online, offline []db.RolloutTarget
	names := make(map[int64]string, len(targets))
	for _, target := range targets {
		if target.Status != "planned" {
			continue
		}
		probe := e.probe(target)
		names[target.RouterID] = probe.RouterName
		if probe.Fresh {
			online = append(online, target)
		} else {
			offline = append(offline, target)
		}
	}
	wave := online
	if len(wave) > limit {
		wave = wave[:limit]
	}
	offlineWave := false
	if len(wave) == 0 && len(offline) > 0 {
		// Offline routers are assigned last. Their first contact will pass
		// the same durable dispatch gate as online devices.
		wave = offline
		offlineWave = true
	}
	for _, target := range wave {
		if err := e.queue(job, target, now); err != nil {
			return false, names[target.RouterID], err
		}
		if offlineWave {
			if err := e.DB.Rollouts().SetTargetDeferred(job.ID, target.RouterID); err != nil {
				return false, names[target.RouterID], err
			}
		}
	}
	return len(wave) > 0, "", nil
}

func (e Engine) pause(job db.RolloutJob, reason, routerName, checkName string, now time.Time) (db.RolloutJob, error) {
	if err := e.DB.Rollouts().TransitionWithDetail(job.ID, job.State, "paused", reason, routerName, checkName, now); err != nil {
		return job, err
	}
	if e.OnStop != nil {
		e.OnStop(job.ID)
	}
	return e.current(job.ID)
}

func dispatchReason(err error) string {
	if errors.Is(err, errDispatchUncertain) {
		return "dispatch_uncertain"
	}
	if errors.Is(err, ErrMaintenance) {
		return "maintenance_active"
	}
	return "deploy_failed"
}

func (e Engine) current(id string) (db.RolloutJob, error) {
	job, _, err := e.DB.Rollouts().Get(id)
	return job, err
}

func (e Engine) currentWithError(id string, cause error) (db.RolloutJob, error) {
	job, err := e.current(id)
	return job, errors.Join(cause, err)
}
func (e Engine) probe(target db.RolloutTarget) Probe {
	if e.Probe == nil {
		return Probe{}
	}
	var queuedAt time.Time
	if target.QueuedAt != nil {
		queuedAt = *target.QueuedAt
	}
	return e.Probe(target.RouterID, queuedAt)
}
func badGate(p Probe) (string, string) {
	if p.Unavailable {
		return "probe_unavailable", ""
	}
	if p.NewHardIncidents > 0 {
		return "new_hard_incident", p.FailedCheck
	}
	if p.CriticalFailed {
		return "failed_post_update_check", p.FailedCheck
	}
	if p.Maintenance {
		return "maintenance_active", ""
	}
	if p.ReportGap {
		return "report_gap", ""
	}
	return "", ""
}

func (e Engine) queue(job db.RolloutJob, target db.RolloutTarget, now time.Time) error {
	// A non-planned target without a durable command ID is the crash window
	// between reserving it and recording the enqueue result. We cannot know
	// whether the external side effect happened, so fail closed for review.
	if target.Status != "planned" {
		if target.CommandID == "" || target.CommandID == "dispatching" {
			return errDispatchUncertain
		}
		return nil
	}
	reserved, err := e.DB.Rollouts().MarkTargetQueued(job.ID, target.RouterID, "dispatching", now)
	if err != nil {
		return err
	}
	if !reserved {
		return errDispatchUncertain
	}
	var cmd string
	switch {
	case e.DeployOwned != nil:
		cmd, err = e.DeployOwned(job.ID, target.RouterID, job.TargetVersion)
	case e.Deploy != nil:
		cmd, err = e.Deploy(target.RouterID, job.TargetVersion)
	default:
		return errors.New("deploy unavailable")
	}
	if err != nil {
		return err
	}
	if cmd == "existing-pending" {
		if target.Role == "canary" {
			return errors.New("canary already has an independent update")
		}
		return e.DB.Rollouts().SkipTarget(job.ID, target.RouterID)
	}
	return e.DB.Rollouts().SetTargetCommand(job.ID, target.RouterID, cmd)
}

func (e Engine) Cancel(id string) error { return e.DB.Rollouts().Cancel(id, e.now()) }
