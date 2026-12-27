package metrics

import (
	"net/http"
	"strconv"
	"time"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/command"
)

// RunStatusChanged counts a run of repo entering status. repo is the
// repository's stored full name, as for every repo argument below.
func (r *Registry) RunStatusChanged(repo string, status v1.RunStatus, trigger v1.Trigger, mode v1.RunMode) {
	if r == nil {
		return
	}
	r.withRepo(repo, func(label string) {
		r.runs.WithLabelValues(label, string(status), string(trigger), string(mode)).Inc()
	})
}

// RunCreated counts one run row of repo created, by trigger and mode.
func (r *Registry) RunCreated(repo string, trigger v1.Trigger, mode v1.RunMode) {
	if r == nil {
		return
	}
	r.withRepo(repo, func(label string) {
		r.runsCreated.WithLabelValues(label, string(trigger), string(mode)).Inc()
	})
}

// StackFinished counts a stack of repo reaching a terminal status and
// observes how long its job took when d is positive.
func (r *Registry) StackFinished(repo string, mode v1.RunMode, status v1.StackStatus, d time.Duration) {
	if r == nil {
		return
	}
	r.withRepo(repo, func(label string) {
		r.stackFinished.WithLabelValues(label, string(mode), string(status)).Inc()
		if d > 0 {
			r.stackDuration.WithLabelValues(label, string(mode)).Observe(d.Seconds())
		}
	})
}

// Dispatched counts one workflow_dispatch call to repo and whether GitHub
// accepted it.
func (r *Registry) Dispatched(repo string, mode v1.RunMode, ok bool) {
	if r == nil {
		return
	}
	result := "ok"
	if !ok {
		result = "error"
	}
	r.withRepo(repo, func(label string) {
		r.dispatches.WithLabelValues(label, string(mode), result).Inc()
	})
}

// SetDriftedStacks sets, for each repository, the number of its stacks
// whose latest drift check found drift. byRepo lists every stored
// repository, read after RepoMark returned mark: a repository it leaves out
// stops being exported, by the drifted gauge and, unless recorded after
// mark, by the run, stack and dispatch metrics, until it is recorded again.
// It does nothing when a read that began later, with a later mark, was
// already set. Without the repo label it sets their sum.
func (r *Registry) SetDriftedStacks(byRepo map[string]int, mark uint64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if mark < r.driftMark {
		return
	}
	r.driftMark = mark
	if !r.repoLabel {
		total := 0
		for _, n := range byRepo {
			total += n
		}
		r.driftedStacks.WithLabelValues("").Set(float64(total))
		return
	}
	for repo := range r.driftedRepos {
		if _, ok := byRepo[repo]; !ok {
			r.driftedStacks.DeleteLabelValues(repo)
		}
	}
	r.driftedRepos = make(map[string]struct{}, len(byRepo))
	for repo, n := range byRepo {
		r.driftedStacks.WithLabelValues(repo).Set(float64(n))
		r.driftedRepos[repo] = struct{}{}
	}
	for repo, recorded := range r.repos {
		if _, ok := byRepo[repo]; !ok && recorded <= mark {
			r.retireRepo(repo)
		}
	}
}

// DriftCheckSkipped counts one drift check skipped, or one drift result
// not recorded, for reason.
func (r *Registry) DriftCheckSkipped(reason string) {
	if r == nil {
		return
	}
	r.driftSkipped.WithLabelValues(reason).Inc()
}

// LockMark returns a new mark, later than every mark returned before. A
// caller takes it before counting the locks held and passes it with the
// count to SetLocksHeld or SetBacklog, so that a count that began before
// one already set does not overwrite it.
func (r *Registry) LockMark() uint64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lockSeq++
	return r.lockSeq
}

// SetLocksHeld sets the number of orchestration locks held, counted after
// LockMark returned mark. It does nothing when a count that began later
// was already set.
func (r *Registry) SetLocksHeld(n int, mark uint64) {
	if r == nil {
		return
	}
	r.setLocksHeld(int64(n), mark)
}

func (r *Registry) setLocksHeld(n int64, mark uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if mark < r.locksSetMark {
		return
	}
	r.locksSetMark = mark
	r.locksHeld.Set(float64(n))
}

// Unfinished counts the work of one mode and status that has not finished
// and gives the age of the oldest.
type Unfinished struct {
	Mode   v1.RunMode
	Status string
	Count  int64
	Oldest time.Duration
}

// Backlog is the work that has not finished, as SetBacklog exports it:
// runs and run stacks by mode and status, dispatches by mode, and the
// orchestration locks.
type Backlog struct {
	Runs       []Unfinished
	Stacks     []Unfinished
	Dispatches []Unfinished
	Locks      Unfinished
}

type modeStatus struct {
	mode   v1.RunMode
	status string
}

// SetBacklog sets the open run, in-flight stack, open dispatch and lock
// gauges from one read of the unfinished work, begun after LockMark
// returned mark, and sets locks_held as SetLocksHeld does. Every mode and
// status the read can list is set, at 0 when it lists none.
func (r *Registry) SetBacklog(b Backlog, mark uint64) {
	if r == nil {
		return
	}
	runs, stacks, dispatches := index(b.Runs), index(b.Stacks), index(b.Dispatches)
	for _, mode := range runModes {
		statuses := make([]string, 0, len(openRunStates)+1)
		for _, st := range openRunStates {
			statuses = append(statuses, string(st))
		}
		if mode == v1.ModeApply {
			statuses = append(statuses, string(v1.RunPlanned))
		}
		for _, st := range statuses {
			u := runs[modeStatus{mode, st}]
			r.runsOpen.WithLabelValues(string(mode), st).Set(float64(u.Count))
			r.runOldest.WithLabelValues(string(mode), st).Set(u.Oldest.Seconds())
		}
		for _, st := range inFlightStates {
			u := stacks[modeStatus{mode, string(st)}]
			r.stacksInFlight.WithLabelValues(string(mode), string(st)).Set(float64(u.Count))
			r.stackOldest.WithLabelValues(string(mode), string(st)).Set(u.Oldest.Seconds())
		}
		u := dispatches[modeStatus{mode, ""}]
		r.dispatchesOpen.WithLabelValues(string(mode)).Set(float64(u.Count))
		r.dispatchOldest.WithLabelValues(string(mode)).Set(u.Oldest.Seconds())
	}
	r.setLocksHeld(b.Locks.Count, mark)
	r.lockOldest.Set(b.Locks.Oldest.Seconds())
}

func index(entries []Unfinished) map[modeStatus]Unfinished {
	out := make(map[modeStatus]Unfinished, len(entries))
	for _, u := range entries {
		out[modeStatus{u.Mode, u.Status}] = u
	}
	return out
}

// SetPendingObjectDeletions sets the number of plan objects waiting to be
// removed from the artifact store after the last prune.
func (r *Registry) SetPendingObjectDeletions(n int) {
	if r == nil {
		return
	}
	r.pendingDeletions.Set(float64(n))
}

// SetPendingRenders sets the number of finished runs whose GitHub checks
// and comments wait for a render of their final status.
func (r *Registry) SetPendingRenders(n int) {
	if r == nil {
		return
	}
	r.pendingRenders.Set(float64(n))
}

// SetRemovedWithResources sets the number of stacks flagged removed with
// resources left.
func (r *Registry) SetRemovedWithResources(n int) {
	if r == nil {
		return
	}
	r.removedStacks.Set(float64(n))
}

// SetFreezesActive sets the number of active repository freezes and
// whether a server-wide freeze is active.
func (r *Registry) SetFreezesActive(repository, server int) {
	if r == nil {
		return
	}
	r.freezesActive.WithLabelValues("repository").Set(float64(repository))
	r.freezesActive.WithLabelValues("server").Set(float64(server))
}

// CommandReceived counts a PR comment command and whether it was accepted.
// A verb that is not one of the known commands is counted as Other.
func (r *Registry) CommandReceived(verb string, accepted bool) {
	if r == nil {
		return
	}
	if !command.Verb(verb).Valid() {
		verb = Other
	}
	r.commands.WithLabelValues(verb, strconv.FormatBool(accepted)).Inc()
}

// BreakGlassApplied counts a break-glass apply of repo.
func (r *Registry) BreakGlassApplied(repo string) {
	if r == nil {
		return
	}
	r.breakGlass.WithLabelValues(repo).Inc()
}

// WebhookReceived counts a delivery of event whose signature verified.
func (r *Registry) WebhookReceived(event string) {
	if r == nil {
		return
	}
	r.webhookReceived.WithLabelValues(event).Inc()
}

// WebhookDuplicate counts a delivery whose id was already queued.
func (r *Registry) WebhookDuplicate() {
	if r == nil {
		return
	}
	r.webhookDuplicates.Inc()
}

// ObserveWebhookLag records the time between receiving a webhook and a
// worker first starting on it.
func (r *Registry) ObserveWebhookLag(d time.Duration) {
	if r == nil {
		return
	}
	r.webhookLag.Observe(max(d, 0).Seconds())
}

// EventProcessed counts one processing outcome of a queued event of kind;
// ResultDead also counts towards events_dead_total.
func (r *Registry) EventProcessed(kind string, result Result) {
	if r == nil {
		return
	}
	r.eventsProcessed.WithLabelValues(kind, string(result)).Inc()
	if result == ResultDead {
		r.eventsDead.WithLabelValues(kind).Inc()
	}
}

// JobProcessed counts one processing outcome of a queued job of kind.
func (r *Registry) JobProcessed(kind string, result Result) {
	if r == nil {
		return
	}
	r.jobsProcessed.WithLabelValues(kind, string(result)).Inc()
}

// SetQueueDepth sets the backlog of queue, QueueEvents or QueueJobs.
func (r *Registry) SetQueueDepth(queue string, n int64) {
	if r == nil {
		return
	}
	r.queueDepth.WithLabelValues(queue).Set(float64(n))
}

// SetSchedulerLeader records whether this instance leads the scheduler.
func (r *Registry) SetSchedulerLeader(leader bool) {
	if r == nil {
		return
	}
	v := 0.0
	if leader {
		v = 1
	}
	r.schedulerLeader.Set(v)
}

// ArtifactWrite counts one write to the artifact store and whether it
// succeeded. It implements runs.Metrics.
func (r *Registry) ArtifactWrite(ok bool) {
	if r == nil {
		return
	}
	r.artifactOps.WithLabelValues("write", artifactResult(ok)).Inc()
}

// ArtifactRead counts one read from the artifact store and whether it
// succeeded; a missing object counts as a successful read, as the store
// answered.
func (r *Registry) ArtifactRead(ok bool) {
	if r == nil {
		return
	}
	r.artifactOps.WithLabelValues("read", artifactResult(ok)).Inc()
}

func artifactResult(ok bool) string {
	if ok {
		return "ok"
	}
	return "error"
}

// ObserveRequest records one GitHub API attempt; it implements gh.Metrics.
// The route label is the method and the route template, such as
// "POST /repos/{owner}/{repo}/check-runs", matching the ServeMux pattern
// style used for the server's own routes.
func (r *Registry) ObserveRequest(method, route string, status int, d time.Duration) {
	if r == nil {
		return
	}
	label := normalizeMethod(method) + " " + route
	r.githubRequests.WithLabelValues(label, strconv.Itoa(status)).Inc()
	r.githubDuration.WithLabelValues(label).Observe(max(d, 0).Seconds())
}

// ObserveRateLimit records the remaining GitHub rate limit for one
// installation budget; it implements gh.Metrics. installation is the
// installation id, or "app" for the App JWT.
func (r *Registry) ObserveRateLimit(installation string, remaining int, _ time.Time) {
	if r == nil {
		return
	}
	r.githubRateLimit.WithLabelValues(installation).Set(float64(remaining))
}

func normalizeMethod(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodOptions, http.MethodConnect, http.MethodTrace:
		return m
	default:
		return "OTHER"
	}
}
