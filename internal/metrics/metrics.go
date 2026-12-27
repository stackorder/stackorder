// Package metrics owns the server's Prometheus registry and every metric
// name the server exports, all prefixed with stackorder_. A Registry is
// the one place that records run outcomes, dispatches, drift and lock
// gauges, comment commands, webhook deliveries, queue processing, GitHub
// API calls, scheduler leadership and HTTP requests; it implements the
// metrics interfaces that internal/runs and internal/gh accept.
//
// A nil *Registry discards every observation, so packages can take one as
// an optional dependency.
package metrics

import (
	"net/http"
	"strconv"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/command"
	"github.com/stackorder/stackorder/internal/version"
)

// Namespace prefixes every metric name.
const Namespace = "stackorder"

// Other is the label value that stands for every value outside a known
// set, such as an event name no handler is registered for, so input from
// outside never grows the number of series.
const Other = "other"

// Queue names reported by the queue_depth gauge.
const (
	QueueEvents = "events"
	QueueJobs   = "jobs"
)

// Result is the outcome of processing one queued event or job.
type Result string

const (
	// ResultOK means the handler succeeded and the row is done.
	ResultOK Result = "ok"
	// ResultError means the handler failed and the row will be retried.
	ResultError Result = "error"
	// ResultDead means the row ran out of attempts and was given up.
	ResultDead Result = "dead"
	// ResultIgnored means no handler is registered for the kind and the
	// row was completed without work.
	ResultIgnored Result = "ignored"
)

var (
	stackDurationBuckets = []float64{5, 10, 30, 60, 120, 300, 600, 1200, 1800, 3600, 7200}
	webhookLagBuckets    = []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600}
	githubBuckets        = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}

	runModes        = []v1.RunMode{v1.ModePlan, v1.ModeApply, v1.ModeDrift}
	runTriggers     = []v1.Trigger{v1.TriggerPullRequest, v1.TriggerComment, v1.TriggerPush, v1.TriggerSchedule, v1.TriggerRerequest, v1.TriggerManual}
	stackFinalState = []v1.StackStatus{v1.StackApplied, v1.StackPlanned, v1.StackFailed, v1.StackBlocked, v1.StackNoop, v1.StackUnconfirmed, v1.StackUnknown, v1.StackSkipped, v1.StackCancelled}
	okOrError       = []string{"ok", "error"}
	openRunStates   = []v1.RunStatus{v1.RunPending, v1.RunPlanning, v1.RunApplying}
	inFlightStates  = []v1.StackStatus{v1.StackPlanning, v1.StackApplying}
	handledResults  = []Result{ResultOK, ResultError, ResultDead}
)

// Registry is the server's Prometheus registry with every stackorder_
// metric registered on it, plus the Go runtime and process collectors.
// It is safe for concurrent use.
type Registry struct {
	reg *prometheus.Registry

	repoLabel    bool
	mu           sync.Mutex
	mark         uint64
	driftMark    uint64
	lockSeq      uint64
	locksSetMark uint64
	repos        map[string]uint64
	driftedRepos map[string]struct{}

	runs             *prometheus.CounterVec
	runsCreated      *prometheus.CounterVec
	stackFinished    *prometheus.CounterVec
	stackDuration    *prometheus.HistogramVec
	dispatches       *prometheus.CounterVec
	driftedStacks    *prometheus.GaugeVec
	driftSkipped     *prometheus.CounterVec
	locksHeld        prometheus.Gauge
	lockOldest       prometheus.Gauge
	runsOpen         *prometheus.GaugeVec
	runOldest        *prometheus.GaugeVec
	stacksInFlight   *prometheus.GaugeVec
	stackOldest      *prometheus.GaugeVec
	dispatchesOpen   *prometheus.GaugeVec
	dispatchOldest   *prometheus.GaugeVec
	pendingDeletions prometheus.Gauge
	pendingRenders   prometheus.Gauge
	removedStacks    prometheus.Gauge
	freezesActive    *prometheus.GaugeVec
	commands         *prometheus.CounterVec
	breakGlass       *prometheus.CounterVec

	webhookReceived   *prometheus.CounterVec
	webhookDuplicates prometheus.Counter
	webhookLag        prometheus.Histogram
	eventsProcessed   *prometheus.CounterVec
	eventsDead        *prometheus.CounterVec
	jobsProcessed     *prometheus.CounterVec
	queueDepth        *prometheus.GaugeVec
	schedulerLeader   prometheus.Gauge

	artifactOps *prometheus.CounterVec

	githubRequests  *prometheus.CounterVec
	githubDuration  *prometheus.HistogramVec
	githubRateLimit *prometheus.GaugeVec

	httpRequests *prometheus.CounterVec
	httpDuration *prometheus.HistogramVec

	buildInfo *prometheus.GaugeVec
}

// Option configures a Registry.
type Option func(*Registry)

// WithoutRepoLabel records the repo label of the run, stack, dispatch and
// drift metrics as the empty string, which Prometheus stores as no label,
// so the number of series does not grow with the repositories.
func WithoutRepoLabel() Option {
	return func(r *Registry) { r.repoLabel = false }
}

// New returns a Registry with every metric registered and build_info set
// from internal/version.
func New(opts ...Option) *Registry {
	r := &Registry{
		reg:          prometheus.NewRegistry(),
		repoLabel:    true,
		repos:        map[string]uint64{},
		driftedRepos: map[string]struct{}{},
		runs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: Namespace, Name: "runs_total",
			Help: "Runs entering each status, by repository, trigger and mode.",
		}, []string{"repo", "status", "trigger", "mode"}),
		runsCreated: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: Namespace, Name: "runs_created_total",
			Help: "Runs created, by repository, trigger and mode; one per run row, counted once.",
		}, []string{"repo", "trigger", "mode"}),
		stackFinished: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: Namespace, Name: "stack_finished_total",
			Help: "Stacks reaching a terminal status within a run, by repository and mode.",
		}, []string{"repo", "mode", "status"}),
		stackDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: Namespace, Name: "stack_duration_seconds",
			Help:    "Plan, apply and drift duration per stack as reported by the CLI, by repository and mode.",
			Buckets: stackDurationBuckets,
		}, []string{"repo", "mode"}),
		dispatches: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: Namespace, Name: "dispatches_total",
			Help: "workflow_dispatch calls to stackorder-run.yml, by repository, mode and result.",
		}, []string{"repo", "mode", "result"}),
		driftedStacks: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: Namespace, Name: "drifted_stacks",
			Help: "Stacks whose latest drift check found drift, by repository.",
		}, []string{"repo"}),
		driftSkipped: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: Namespace, Name: "drift_checks_skipped_total",
			Help: "Drift checks not dispatched, or drift results not recorded, because Stackorder applied the stack or a freeze stops drift checks, by reason.",
		}, []string{"reason"}),
		locksHeld: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: Namespace, Name: "locks_held",
			Help: "Orchestration locks currently held.",
		}),
		lockOldest: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: Namespace, Name: "lock_oldest_held_seconds",
			Help: "Age of the oldest orchestration lock held, from when it was taken; 0 when none is held.",
		}),
		runsOpen: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: Namespace, Name: "runs_open",
			Help: "Runs that have not finished, by mode and status: pending, planning or applying, and apply runs planned.",
		}, []string{"mode", "status"}),
		runOldest: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: Namespace, Name: "run_oldest_open_seconds",
			Help: "Age of the oldest run that has not finished, from its creation, by mode and status; 0 when there is none.",
		}, []string{"mode", "status"}),
		stacksInFlight: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: Namespace, Name: "stacks_in_flight",
			Help: "Run stacks planning or applying whose run still accepts their results, by mode and status.",
		}, []string{"mode", "status"}),
		stackOldest: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: Namespace, Name: "stack_oldest_in_flight_seconds",
			Help: "Age of the oldest run stack planning or applying, from its start, by mode and status; 0 when there is none.",
		}, []string{"mode", "status"}),
		dispatchesOpen: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: Namespace, Name: "dispatches_open",
			Help: "Dispatches whose workflow run has not been seen to complete, by mode.",
		}, []string{"mode"}),
		dispatchOldest: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: Namespace, Name: "dispatch_oldest_open_seconds",
			Help: "Age of the oldest dispatch whose workflow run has not been seen to complete, by mode; 0 when there is none.",
		}, []string{"mode"}),
		pendingDeletions: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: Namespace, Name: "pending_object_deletions",
			Help: "Plan objects waiting to be removed from the artifact store after the last prune.",
		}),
		pendingRenders: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: Namespace, Name: "pending_renders",
			Help: "Finished runs whose GitHub checks and comments wait for a render of their final status, after the last reconcile.",
		}),
		removedStacks: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: Namespace, Name: "stacks_removed_with_resources",
			Help: "Stacks removed from the default branch whose last recorded resource list was not empty, until their removal is acknowledged.",
		}),
		freezesActive: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: Namespace, Name: "freezes_active",
			Help: "Freezes stopping applies, by scope: repository or server, after the last change or reconcile.",
		}, []string{"scope"}),
		commands: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: Namespace, Name: "commands_total",
			Help: "PR comment commands received, by verb and whether they were accepted.",
		}, []string{"verb", "accepted"}),
		breakGlass: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: Namespace, Name: "break_glass_applies_total",
			Help: "Applies started with stackorder break-glass past apply gate failures, by repository.",
		}, []string{"repo"}),
		webhookReceived: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: Namespace, Name: "webhook_received_total",
			Help: "Webhook deliveries with a valid signature, by event.",
		}, []string{"event"}),
		webhookDuplicates: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: Namespace, Name: "webhook_duplicates_total",
			Help: "Webhook deliveries whose delivery id was already queued.",
		}),
		webhookLag: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: Namespace, Name: "webhook_lag_seconds",
			Help:    "Time from receiving a webhook to a worker first starting on it.",
			Buckets: webhookLagBuckets,
		}),
		eventsProcessed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: Namespace, Name: "events_processed_total",
			Help: "Queued webhook events processed, by kind and result.",
		}, []string{"kind", "result"}),
		eventsDead: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: Namespace, Name: "events_dead_total",
			Help: "Queued webhook events given up after their last attempt, by kind.",
		}, []string{"kind"}),
		jobsProcessed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: Namespace, Name: "jobs_processed_total",
			Help: "Queued jobs processed, by kind and result.",
		}, []string{"kind", "result"}),
		queueDepth: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: Namespace, Name: "queue_depth",
			Help: "Due rows no worker has claimed yet, by queue.",
		}, []string{"queue"}),
		schedulerLeader: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: Namespace, Name: "scheduler_leader",
			Help: "1 while this instance holds the scheduler's advisory lock.",
		}),
		artifactOps: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: Namespace, Name: "artifact_operations_total",
			Help: "Reads and writes against the optional artifact store, by operation and result.",
		}, []string{"operation", "result"}),
		githubRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: Namespace, Name: "github_requests_total",
			Help: "GitHub API request attempts, by route and HTTP status (0 when no response arrived).",
		}, []string{"route", "status"}),
		githubDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: Namespace, Name: "github_request_duration_seconds",
			Help:    "GitHub API request attempt latency, by route.",
			Buckets: githubBuckets,
		}, []string{"route"}),
		githubRateLimit: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: Namespace, Name: "github_rate_limit_remaining",
			Help: "Rate limit remaining on the last GitHub API response, by installation; the App JWT's budget is labelled \"app\".",
		}, []string{"installation"}),
		httpRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: Namespace, Name: "http_requests_total",
			Help: "HTTP requests served, by route, method and status.",
		}, []string{"route", "method", "status"}),
		httpDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: Namespace, Name: "http_request_duration_seconds",
			Help:    "HTTP request latency, by route and method.",
			Buckets: prometheus.DefBuckets,
		}, []string{"route", "method"}),
		buildInfo: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: Namespace, Name: "build_info",
			Help: "Always 1; labels carry the server's build version and commit.",
		}, []string{"version", "commit"}),
	}
	r.reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		r.runs, r.runsCreated, r.stackFinished, r.stackDuration, r.dispatches, r.driftedStacks, r.driftSkipped, r.locksHeld, r.pendingDeletions, r.pendingRenders, r.removedStacks, r.freezesActive, r.commands, r.breakGlass,
		r.runsOpen, r.runOldest, r.stacksInFlight, r.stackOldest, r.dispatchesOpen, r.dispatchOldest, r.lockOldest,
		r.webhookReceived, r.webhookDuplicates, r.webhookLag,
		r.eventsProcessed, r.eventsDead, r.jobsProcessed, r.queueDepth, r.schedulerLeader,
		r.artifactOps,
		r.githubRequests, r.githubDuration, r.githubRateLimit,
		r.httpRequests, r.httpDuration,
		r.buildInfo,
	)
	for _, opt := range opts {
		opt(r)
	}
	r.buildInfo.WithLabelValues(version.Version, version.Commit).Set(1)
	r.initFixedSeries()
	return r
}

// initFixedSeries exports closed label sets at 0 so increase() sees the first increment.
func (r *Registry) initFixedSeries() {
	if !r.repoLabel {
		r.initRepoSeries("")
		r.driftedStacks.WithLabelValues("")
	}
	verbs := make([]string, 0, 1+len(command.Verbs()))
	verbs = append(verbs, Other)
	for _, v := range command.Verbs() {
		verbs = append(verbs, string(v))
	}
	for _, verb := range verbs {
		for _, accepted := range []bool{true, false} {
			r.commands.WithLabelValues(verb, strconv.FormatBool(accepted))
		}
	}
	r.eventsProcessed.WithLabelValues(Other, string(ResultIgnored))
	r.SetFreezesActive(0, 0)
}

func (r *Registry) initRepoSeries(repo string) {
	for _, mode := range runModes {
		for _, result := range okOrError {
			r.dispatches.WithLabelValues(repo, string(mode), result)
		}
		for _, status := range stackFinalState {
			r.stackFinished.WithLabelValues(repo, string(mode), string(status))
		}
		for _, trigger := range runTriggers {
			r.runsCreated.WithLabelValues(repo, string(trigger), string(mode))
			r.runs.WithLabelValues(repo, string(v1.RunFailed), string(trigger), string(mode))
		}
	}
}

// InitRepos exports the closed label sets of each repository's run, stack
// and dispatch counters at 0, as New does for the other closed sets. The
// server calls it at start with the repositories it stores; a repository
// added later gets them when it is first recorded.
func (r *Registry) InitRepos(repos ...string) {
	if r == nil {
		return
	}
	for _, repo := range repos {
		r.withRepo(repo, func(string) {})
	}
}

// withRepo calls record under the lock SetDriftedStacks retires repositories under.
func (r *Registry) withRepo(name string, record func(label string)) {
	if !r.repoLabel {
		record("")
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.repos[name]; !ok {
		r.initRepoSeries(name)
	}
	r.mark++
	r.repos[name] = r.mark
	record(name)
}

// RepoMark returns a new mark, later than every repository recorded so far
// and every mark returned before. A caller takes it before reading the
// stored repositories and passes it with what it read to SetDriftedStacks,
// so that a repository recorded after the read began is not retired for
// being missing from it, and a read that began before one already set is
// discarded.
func (r *Registry) RepoMark() uint64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.mark++
	return r.mark
}

func (r *Registry) retireRepo(name string) {
	delete(r.repos, name)
	labels := prometheus.Labels{"repo": name}
	r.runs.DeletePartialMatch(labels)
	r.runsCreated.DeletePartialMatch(labels)
	r.stackFinished.DeletePartialMatch(labels)
	r.stackDuration.DeletePartialMatch(labels)
	r.dispatches.DeletePartialMatch(labels)
}

// InitEventKind exports the processing series of events of kind at 0. The
// worker pool calls it for each kind it registers a handler for.
func (r *Registry) InitEventKind(kind string) {
	if r == nil {
		return
	}
	for _, result := range handledResults {
		r.eventsProcessed.WithLabelValues(kind, string(result))
	}
	r.eventsDead.WithLabelValues(kind)
}

// InitJobKind exports the processing series of jobs of kind at 0. The
// worker pool calls it for each kind it registers a handler for.
func (r *Registry) InitJobKind(kind string) {
	if r == nil {
		return
	}
	for _, result := range handledResults {
		r.jobsProcessed.WithLabelValues(kind, string(result))
	}
}

// InitArtifactStore exports artifact_operations_total at 0 for every
// operation and result. The server calls it only when an artifact bucket is
// configured.
func (r *Registry) InitArtifactStore() {
	if r == nil {
		return
	}
	for _, operation := range []string{"write", "read"} {
		for _, result := range okOrError {
			r.artifactOps.WithLabelValues(operation, result)
		}
	}
}

// Registry returns the underlying Prometheus registry, for registering
// further collectors and for tests.
func (r *Registry) Registry() *prometheus.Registry {
	return r.reg
}

// Handler serves the registry in the Prometheus text exposition format.
func (r *Registry) Handler() http.Handler {
	return promhttp.HandlerFor(r.reg, promhttp.HandlerOpts{})
}
