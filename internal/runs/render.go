package runs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

type renderOpts struct {
	stacks       []uuid.UUID
	allStacks    bool
	resolve      *v1.ResolveResponse
	resolveErr   error
	supersededBy string
	heldOnly     bool
}

func renderKey(run store.Run) string {
	if run.PRNumber > 0 {
		return "render:pr:" + strconv.FormatInt(run.RepoID, 10) + ":" + strconv.Itoa(run.PRNumber)
	}
	return "render:run:" + run.ID.String()
}

func (s *Service) renderQuiet(ctx context.Context, id uuid.UUID, o renderOpts) {
	if err := s.render(ctx, id, o); err != nil {
		s.log.WarnContext(ctx, "update github for run", "run_id", id, "error", err)
	}
}

func (s *Service) render(ctx context.Context, id uuid.UUID, o renderOpts) error {
	run, err := s.st.GetRun(ctx, id)
	if err != nil {
		return storeErr(err, "run %s", id)
	}
	if run.Trigger == v1.TriggerManual || run.Mode == v1.ModeDrift && run.PRNumber == 0 {
		return settleRenderDue(ctx, s.st, run, false)
	}
	repo, err := s.st.GetRepo(ctx, run.RepoID)
	if err != nil {
		return storeErr(err, "repository of run %s", id)
	}
	c, err := s.client(ctx, repo)
	if err != nil {
		return errors.Join(err, settleRenderDue(ctx, s.st, run, true))
	}
	var ghErrs []error
	err = s.st.InTx(ctx, func(tx *store.Store) error {
		if err := tx.LockKey(ctx, renderKey(run)); err != nil {
			return err
		}
		run, err := tx.GetRun(ctx, id)
		if err != nil {
			return storeErr(err, "run %s", id)
		}
		if !o.heldOnly && run.RenderDueAt != nil {
			o.allStacks = true
			if o.resolve == nil && o.resolveErr == nil {
				if o.resolveErr, err = retriedResolveFailure(ctx, tx, run); err != nil {
					return err
				}
			}
		}
		if ghErrs, err = s.renderLocked(ctx, tx, c, run, o); err != nil {
			return err
		}
		if len(ghErrs) == 0 && o.heldOnly {
			return nil
		}
		return settleRenderDue(ctx, tx, run, len(ghErrs) > 0)
	})
	if err != nil {
		return err
	}
	return errors.Join(ghErrs...)
}

func settleRenderDue(ctx context.Context, db *store.Store, run store.Run, failed bool) error {
	var err error
	switch {
	case failed:
		err = db.MarkRunRenderDue(ctx, run.ID)
	case run.RenderDueAt != nil:
		err = db.ClearRunRenderDue(ctx, run.ID, *run.RenderDueAt)
	}
	if err != nil {
		return storeErr(err, "render due of run %s", run.ID)
	}
	return nil
}

func (s *Service) renderLocked(ctx context.Context, tx *store.Store, c *gh.Client, run store.Run, o renderOpts) ([]error, error) {
	repo, err := tx.GetRepo(ctx, run.RepoID)
	if err != nil {
		return nil, storeErr(err, "repository of run %s", run.ID)
	}
	w := &checkWriter{s: s, tx: tx, c: c, repo: repo}
	if run.Status == v1.RunSuperseded {
		if o.supersededBy != "" {
			w.superseded(ctx, &run, o.supersededBy)
		}
		return w.errs, nil
	}
	if o.heldOnly {
		if o.stacks, err = heldPlanStacks(ctx, tx, run, o.stacks); err != nil || len(o.stacks) == 0 {
			return w.errs, err
		}
	}
	opts, err := s.reportOptions(ctx, tx, repo, run.PRNumber)
	if err != nil {
		return nil, err
	}
	opts.BaseMoved = s.planBaseMoved(ctx, w, run)
	detail, err := runView(ctx, tx, run.ID)
	if err != nil {
		return nil, err
	}
	if o.resolve != nil || o.resolveErr != nil {
		resolveOpts := opts
		resolveOpts.Removed = run.Removed
		w.write(ctx, &run, report.CheckResolve, report.ResolveCheck(o.resolve, o.resolveErr, resolveOpts))
	}
	if run.Mode != v1.ModeDrift {
		rollup := rollupName(run.Mode)
		stackOpts, err := runOvertaken(ctx, tx, run, repoConfig(repo).Apply.SkipEmptyPlans, opts)
		if err != nil {
			return w.errs, err
		}
		for _, rs := range detail.Stacks {
			if o.allStacks || slices.Contains(o.stacks, uuid.MustParse(rs.StackID)) {
				w.write(ctx, &run, report.StackCheckName(rollup, rs.Key), report.StackCheck(detail, rs, stackOpts))
			}
		}
		if err := s.renderRollup(ctx, w, run, detail, opts); err != nil {
			return w.errs, err
		}
	}
	if run.Mode == v1.ModeApply && run.PRNumber > 0 {
		s.renderRunComment(ctx, w, &run, detail, opts)
	}
	if run.PRNumber > 0 {
		if err := s.renderSticky(ctx, w, repo, run, opts); err != nil {
			return w.errs, err
		}
	}
	return w.errs, nil
}

func rollupName(mode v1.RunMode) string {
	if mode == v1.ModeApply {
		return report.CheckApply
	}
	return report.CheckPlan
}

func (s *Service) renderRollup(ctx context.Context, w *checkWriter, run store.Run, detail v1.Run, opts report.Options) error {
	if run.Mode == v1.ModeApply && run.PRNumber > 0 && run.Trigger == v1.TriggerComment {
		plan, err := planViewAt(ctx, w.tx, run.RepoID, run.PRNumber, run.SHA)
		if err != nil {
			return err
		}
		return s.renderApplyRollup(ctx, w, plan, run, detail, opts)
	}
	if run.Mode != v1.ModePlan || run.PRNumber == 0 {
		w.write(ctx, &run, rollupName(run.Mode), report.RollupCheck(detail, opts))
		return nil
	}
	view, err := planViewAt(ctx, w.tx, run.RepoID, run.PRNumber, run.SHA)
	if err != nil {
		return err
	}
	owner := run
	if len(view.runs) > 0 {
		owner = view.runs[0]
	}
	overtaken, err := view.overtaken(ctx, w.tx, run.PRNumber)
	if err != nil {
		return err
	}
	opts.Overtaken = overtakenReport(overtaken)
	rollup := report.RollupCheck(view.v1(), opts)
	w.write(ctx, &owner, report.CheckPlan, rollup)
	if repoConfig(w.repo).Apply.Mode == v1.ApplyOnMerge {
		return s.refreshApplyRollup(ctx, w, view, run, opts)
	}
	if !view.nothingAffected() {
		empty, err := emptyPlansOnly(ctx, w.tx, view, run.PRNumber)
		if err != nil {
			return err
		}
		if !empty {
			return s.refreshApplyRollup(ctx, w, view, run, opts)
		}
		rollup = report.EmptyPlansCheck(rollup)
	}
	if opts.AppliedNotPlanned, err = unplannedDeployed(ctx, w.tx, view); err != nil {
		return err
	}
	w.write(ctx, &owner, report.CheckApply, report.AppliedNotPlannedCheck(rollup, opts))
	return nil
}

func (s *Service) refreshApplyRollup(ctx context.Context, w *checkWriter, plan planView, run store.Run, opts report.Options) error {
	applies, _, err := w.tx.ListRuns(ctx, store.RunFilter{RepoID: run.RepoID, PRNumber: run.PRNumber, SHA: run.SHA, Mode: v1.ModeApply, Limit: 1})
	if err != nil {
		return storeErr(err, "apply runs of pull request %d", run.PRNumber)
	}
	if len(applies) == 0 || applies[0].Trigger != v1.TriggerComment || applies[0].Status == v1.RunSuperseded {
		return nil
	}
	detail, err := w.tx.RunDetail(ctx, applies[0].ID)
	if err != nil {
		return storeErr(err, "run %s", applies[0].ID)
	}
	return s.renderApplyRollup(ctx, w, plan, applies[0], detail, opts)
}

func (s *Service) renderApplyRollup(ctx context.Context, w *checkWriter, plan planView, run store.Run, detail v1.Run, opts report.Options) error {
	view, err := applyViewAt(ctx, w.tx, plan, run.RepoID, run.PRNumber, run.SHA)
	if err != nil {
		return err
	}
	owner := run
	if len(view.runs) > 0 && view.runs[0].ID != run.ID {
		owner = view.runs[0]
		if detail, err = w.tx.RunDetail(ctx, owner.ID); err != nil {
			return storeErr(err, "run %s", owner.ID)
		}
	}
	detail.Stacks = view.v1Rows()
	detail.Waves, detail.CurrentWave = view.waves()
	if opts.AppliedNotPlanned, err = unplannedDeployed(ctx, w.tx, plan); err != nil {
		return err
	}
	w.write(ctx, &owner, report.CheckApply, report.AppliedNotPlannedCheck(report.RollupCheck(detail, opts), opts))
	return nil
}

func (s *Service) renderSticky(ctx context.Context, w *checkWriter, repo store.Repo, run store.Run, opts report.Options) error {
	pr := run.PRNumber
	plan, ok, err := latestPlanRun(ctx, w.tx, repo.ID, pr)
	if err != nil || !ok {
		return err
	}
	opts.BaseMoved = s.stickyBaseMoved(ctx, w, run, plan, opts.BaseMoved)
	view, pv, overtaken, err := stickyPlan(ctx, w.tx, plan)
	if err != nil {
		return err
	}
	opts.Overtaken = overtaken
	opts.Removed = pv.removed()
	if opts.AppliedNotPlanned, err = unplannedDeployed(ctx, w.tx, pv); err != nil {
		return err
	}
	applies, err := pullApplies(ctx, w.tx, repo.ID, pr)
	if err != nil {
		return err
	}
	for _, a := range applies {
		opts.Applies = append(opts.Applies, report.ApplyRef{Run: a.ToV1(), CommentURL: commentURL(repo, pr, a.CommentID)})
	}
	if opts.Replanned, opts.ReplannedOnMerge, err = refusedReplans(ctx, w.tx, plan, pv, applies); err != nil {
		return err
	}
	body := report.StickyComment(view, opts)
	if _, err := w.c.UpsertStickyComment(ctx, repo.FullName, pr, report.Marker, body); err != nil {
		w.errs = append(w.errs, fmt.Errorf("runs: sticky comment on %s#%d: %w", repo.FullName, pr, err))
	}
	return nil
}

func (s *Service) renderRunComment(ctx context.Context, w *checkWriter, run *store.Run, detail v1.Run, opts report.Options) {
	if run.Status == v1.RunApplying {
		opts.PendingApprovals = s.pendingApprovals(ctx, w, *run)
	}
	if err := w.runComment(ctx, run, report.RunComment(detail, opts)); err != nil {
		w.errs = append(w.errs, fmt.Errorf("runs: comment of run %s: %w", run.ID, err))
	}
}

func (s *Service) pendingApprovals(ctx context.Context, w *checkWriter, run store.Run) []report.Approval {
	dispatches, err := w.tx.ListDispatches(ctx, run.ID)
	if err != nil {
		s.log.WarnContext(ctx, "list dispatches", "run_id", run.ID, "error", err)
		return nil
	}
	var out []report.Approval
	for _, d := range dispatches {
		if d.WorkflowRunID == nil || d.CompletedAt != nil || d.Environment == v1.DefaultEnvironment {
			continue
		}
		pending, err := w.c.ListPendingDeployments(ctx, w.repo.FullName, *d.WorkflowRunID)
		if err != nil {
			s.log.WarnContext(ctx, "list pending deployments", "run_id", run.ID, "error", err)
			continue
		}
		for _, p := range pending {
			out = append(out, report.Approval{
				Environment: p.Environment.Name,
				URL:         strings.TrimRight(repoWebURL(w.repo), "/") + "/actions/runs/" + strconv.FormatInt(*d.WorkflowRunID, 10),
			})
		}
	}
	return out
}

func runView(ctx context.Context, db *store.Store, id uuid.UUID) (v1.Run, error) {
	detail, err := db.RunDetail(ctx, id)
	if err != nil {
		return v1.Run{}, storeErr(err, "run %s", id)
	}
	rows, err := db.GetRunStacksWithText(ctx, id)
	if err != nil {
		return v1.Run{}, storeErr(err, "plan text of run %s", id)
	}
	text := make(map[string]string, len(rows))
	for _, rs := range rows {
		text[rs.Key] = rs.PlanText
	}
	for i := range detail.Stacks {
		detail.Stacks[i].PlanText = text[detail.Stacks[i].Key]
	}
	return detail, nil
}

func repoWebURL(repo store.Repo) string { return "https://github.com/" + repo.FullName }

func commentURL(repo store.Repo, pr int, id *int64) string {
	if id == nil || *id <= 0 {
		return ""
	}
	return repoWebURL(repo) + "/pull/" + strconv.Itoa(pr) + "#issuecomment-" + strconv.FormatInt(*id, 10)
}

func latestPlanRun(ctx context.Context, db *store.Store, repoID int64, pr int) (store.Run, bool, error) {
	runs, _, err := db.ListRuns(ctx, store.RunFilter{RepoID: repoID, PRNumber: pr, Mode: v1.ModePlan, Limit: 50})
	if err != nil {
		return store.Run{}, false, storeErr(err, "plan runs of pull request %d", pr)
	}
	for _, r := range runs {
		if r.Status != v1.RunSuperseded {
			return r, true, nil
		}
	}
	if len(runs) > 0 {
		return runs[0], true, nil
	}
	return store.Run{}, false, nil
}

func pullApplies(ctx context.Context, db *store.Store, repoID int64, pr int) ([]store.Run, error) {
	f := store.RunFilter{RepoID: repoID, PRNumber: pr, Mode: v1.ModeApply, Limit: 500}
	var out []store.Run
	for {
		page, next, err := db.ListRuns(ctx, f)
		if err != nil {
			return nil, storeErr(err, "apply runs of pull request %d", pr)
		}
		out = append(out, page...)
		if next == "" {
			return out, nil
		}
		f.Cursor = next
	}
}

func refusedReplans(ctx context.Context, db *store.Store, plan store.Run, pv planView, applies []store.Run) ([]v1.RunStack, bool, error) {
	plannedAt := func(key string) time.Time {
		if t, ok := pv.plannedAt(key); ok {
			return t
		}
		return plan.CreatedAt
	}
	oldest := plan.CreatedAt
	for _, r := range pv.runs {
		if r.CreatedAt.Before(oldest) {
			oldest = r.CreatedAt
		}
	}
	decided := map[string]bool{}
	var (
		out     []v1.RunStack
		onMerge bool
	)
	for _, a := range applies {
		if a.Status == v1.RunSuperseded {
			continue
		}
		if !a.CreatedAt.After(oldest) {
			break
		}
		rows, err := db.GetRunStacksWithText(ctx, a.ID)
		if err != nil {
			return nil, false, storeErr(err, "stacks of run %s", a.ID)
		}
		for _, rs := range rows {
			if decided[rs.Key] || rs.Status == v1.StackSkipped {
				continue
			}
			decided[rs.Key] = true
			if len(rs.ReplanAfter) > 0 && rs.Status == v1.StackFailed && rs.ReplanRefused && a.CreatedAt.After(plannedAt(rs.Key)) {
				out = append(out, rs.ToV1())
				onMerge = onMerge || a.Trigger == v1.TriggerPullRequest
			}
		}
	}
	return out, onMerge, nil
}

func stickyPlan(ctx context.Context, db *store.Store, plan store.Run) (v1.Run, planView, []report.Overtaken, error) {
	if plan.Status == v1.RunSuperseded {
		view, err := runView(ctx, db, plan.ID)
		return view, planView{}, nil, err
	}
	pv, err := planViewAt(ctx, db, plan.RepoID, plan.PRNumber, plan.SHA)
	if err != nil {
		return v1.Run{}, planView{}, nil, err
	}
	overtaken, err := pv.overtaken(ctx, db, plan.PRNumber)
	if err != nil {
		return v1.Run{}, planView{}, nil, err
	}
	return pv.v1(), pv, overtakenReport(overtaken), nil
}

func runOvertaken(ctx context.Context, db *store.Store, run store.Run, skipEmpty bool, opts report.Options) (report.Options, error) {
	if run.Mode != v1.ModePlan || run.PRNumber == 0 || run.Status == v1.RunSuperseded {
		return opts, nil
	}
	rows, err := db.GetRunStacks(ctx, run.ID)
	if err != nil {
		return opts, storeErr(err, "stacks of run %s", run.ID)
	}
	overtaken, err := overtakenPlans(ctx, db, run.PRNumber, []store.Run{run}, rows, skipEmpty)
	if err != nil {
		return opts, err
	}
	opts.Overtaken = overtakenReport(overtaken)
	return opts, nil
}

func (s *Service) reportOptions(ctx context.Context, db *store.Store, repo store.Repo, pr int) (report.Options, error) {
	locks, err := db.ListLocks(ctx, repo.ID)
	if err != nil {
		return report.Options{}, storeErr(err, "locks of %s", repo.FullName)
	}
	o := report.Options{BaseURL: s.cfg.BaseURL, RepoURL: repoWebURL(repo), ApplyOnMerge: repoConfig(repo).Apply.Mode == v1.ApplyOnMerge}
	for _, l := range locks {
		if pr == 0 || l.PRNumber != pr {
			o.Locks = append(o.Locks, l.ToV1())
		}
	}
	f, err := s.activeFreeze(ctx, db, repo.ID)
	if err != nil {
		return report.Options{}, err
	}
	o.Freeze = reportFreeze(f)
	return o, nil
}

type checkWriter struct {
	s    *Service
	tx   *store.Store
	c    *gh.Client
	repo store.Repo
	errs []error
}

func (w *checkWriter) params(run *store.Run, name string, out report.CheckOutput) gh.CheckRunParams {
	p := gh.CheckRunParams{
		Name:       name,
		HeadSHA:    run.SHA,
		Status:     out.Status,
		DetailsURL: w.s.runURL(run.ID),
		ExternalID: run.ID.String(),
		Output:     gh.CheckRunOutput{Title: out.Title, Summary: out.Summary, Text: out.Text},
	}
	if p.Output.Summary == "" {
		p.Output.Summary = out.Title
	}
	if out.Status == report.StatusCompleted {
		p.Conclusion = out.Conclusion
		p.CompletedAt = w.s.now()
	}
	return p
}

func (w *checkWriter) write(ctx context.Context, run *store.Run, name string, out report.CheckOutput) {
	if err := w.upsert(ctx, run, name, w.params(run, name, out)); err != nil {
		w.errs = append(w.errs, err)
	}
}

func (w *checkWriter) upsert(ctx context.Context, run *store.Run, name string, p gh.CheckRunParams) error {
	if id, ok := run.CheckRuns[name]; ok {
		_, err := w.c.UpdateCheckRun(ctx, w.repo.FullName, id, p)
		if err == nil || !errors.Is(err, gh.ErrEditRefused) {
			return wrapCheck(name, err)
		}
	}
	cr, err := w.c.CreateCheckRun(ctx, w.repo.FullName, p)
	if err != nil {
		id := w.adoptCheckRun(ctx, run, name, err)
		if id == 0 {
			return wrapCheck(name, err)
		}
		cr = &gh.CheckRun{ID: id}
	}
	if err := w.tx.SetRunCheckRun(ctx, run.ID, name, cr.ID); err != nil {
		return err
	}
	if run.CheckRuns == nil {
		run.CheckRuns = map[string]int64{}
	}
	run.CheckRuns[name] = cr.ID
	return nil
}

func (w *checkWriter) adoptCheckRun(ctx context.Context, run *store.Run, name string, createErr error) int64 {
	if !errors.Is(createErr, gh.ErrUnknownOutcome) {
		return 0
	}
	existing, err := w.c.ListCheckRunsForRef(ctx, w.repo.FullName, run.SHA, name)
	if err != nil {
		w.s.log.WarnContext(ctx, "adopt check run after unknown create", "run_id", run.ID, "name", name, "error", err)
		return 0
	}
	for _, cr := range existing {
		if cr.ExternalID == run.ID.String() {
			return cr.ID
		}
	}
	return 0
}

func (w *checkWriter) runComment(ctx context.Context, run *store.Run, body string) error {
	if run.CommentID != nil && *run.CommentID > 0 {
		_, err := w.c.UpdateIssueComment(ctx, w.repo.FullName, *run.CommentID, body)
		if !errors.Is(err, gh.ErrEditRefused) {
			return err
		}
	}
	found, err := w.c.OwnComments(ctx, w.repo.FullName, run.PRNumber, report.RunMarker(run.ID.String()))
	if err != nil {
		return err
	}
	var id int64
	switch {
	case len(found) > 0:
		id = found[0].ID
		for _, dup := range found[1:] {
			if err := w.c.DeleteIssueComment(ctx, w.repo.FullName, dup.ID); err != nil && !errors.Is(err, gh.ErrNotFound) {
				return err
			}
		}
		if found[0].Body != body {
			if _, err := w.c.UpdateIssueComment(ctx, w.repo.FullName, id, body); err != nil {
				return err
			}
		}
	case !run.Status.Terminal() || run.BreakGlass != nil:
		created, err := w.c.CreateIssueComment(ctx, w.repo.FullName, run.PRNumber, body)
		if err != nil {
			return err
		}
		id = created.ID
	}
	return w.setRunComment(ctx, run, id)
}

func (w *checkWriter) setRunComment(ctx context.Context, run *store.Run, id int64) error {
	if err := w.tx.SetRunComment(ctx, run.ID, id); err != nil {
		return err
	}
	run.CommentID = &id
	return nil
}

func wrapCheck(name string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("runs: check run %q: %w", name, err)
}

func (w *checkWriter) superseded(ctx context.Context, run *store.Run, by string) {
	names := make([]string, 0, len(run.CheckRuns))
	for name := range run.CheckRuns {
		if strings.HasPrefix(name, report.CheckPlan) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	out := report.CheckOutput{
		Title:      "Superseded by " + shortSHA(by),
		Summary:    "Commit `" + by + "` is now the head of this pull request, so the results of `" + shortSHA(run.SHA) + "` are informational only.",
		Status:     report.StatusCompleted,
		Conclusion: report.ConclusionNeutral,
	}
	for _, name := range names {
		p := w.params(run, name, out)
		if _, err := w.c.UpdateCheckRun(ctx, w.repo.FullName, run.CheckRuns[name], p); err != nil && !errors.Is(err, gh.ErrEditRefused) {
			w.errs = append(w.errs, wrapCheck(name, err))
		}
	}
}

type planView struct {
	runs        []store.Run
	rows        []v1.RunStack
	stored      map[string]store.RunStack
	newestEmpty bool
	dropped     []string
	skipEmpty   bool
}

func planViewAt(ctx context.Context, db *store.Store, repoID int64, pr int, sha string) (planView, error) {
	runs, _, err := db.ListRuns(ctx, store.RunFilter{RepoID: repoID, PRNumber: pr, SHA: sha, Mode: v1.ModePlan, Limit: 50})
	if err != nil {
		return planView{}, storeErr(err, "plan runs of pull request %d", pr)
	}
	repo, err := db.GetRepo(ctx, repoID)
	if err != nil {
		return planView{}, storeErr(err, "repository %d", repoID)
	}
	v := planView{stored: map[string]store.RunStack{}, skipEmpty: repoConfig(repo).Apply.SkipEmptyPlans}
	seen := map[string]bool{}
	for _, r := range runs {
		if r.Status == v1.RunSuperseded {
			continue
		}
		v.runs = append(v.runs, r)
		detail, err := db.RunDetail(ctx, r.ID)
		if err != nil {
			return planView{}, storeErr(err, "run %s", r.ID)
		}
		if len(v.runs) == 1 {
			v.newestEmpty = len(detail.Stacks) == 0
		}
		for _, rs := range detail.Stacks {
			if neverPlanned(r, rs.Status) {
				v.dropped = append(v.dropped, rs.Key)
			}
		}
		rows, err := db.GetRunStacksWithText(ctx, r.ID)
		if err != nil {
			return planView{}, storeErr(err, "stacks of run %s", r.ID)
		}
		for _, rs := range rows {
			if _, ok := v.stored[rs.Key]; !ok && !neverPlanned(r, rs.Status) {
				v.stored[rs.Key] = rs
			}
		}
		for _, rs := range detail.Stacks {
			if !seen[rs.Key] && !neverPlanned(r, rs.Status) {
				seen[rs.Key] = true
				rs.PlanText = v.stored[rs.Key].PlanText
				v.rows = append(v.rows, rs)
			}
		}
	}
	slices.SortStableFunc(v.rows, func(a, b v1.RunStack) int {
		if a.Wave != b.Wave {
			return a.Wave - b.Wave
		}
		return strings.Compare(a.Key, b.Key)
	})
	return v, nil
}

func neverPlanned(r store.Run, st v1.StackStatus) bool {
	return r.Status == v1.RunFailed && st == v1.StackPending || st == v1.StackCancelled
}

func (v planView) row(key string) (v1.RunStack, bool) {
	for _, rs := range v.rows {
		if rs.Key == key {
			return rs, true
		}
	}
	return v1.RunStack{}, false
}

func (v planView) graphID() (uuid.UUID, bool) {
	for _, r := range v.runs {
		if r.GraphID != nil {
			return *r.GraphID, true
		}
	}
	return uuid.Nil, false
}

func (v planView) nothingAffected() bool {
	return len(v.runs) > 0 && len(v.rows) == 0 && v.status() == v1.RunPlanned
}

func (v planView) plannedAt(key string) (time.Time, bool) {
	rs, ok := v.stored[key]
	if !ok {
		return time.Time{}, false
	}
	for _, r := range v.runs {
		if r.ID == rs.RunID {
			return r.CreatedAt, true
		}
	}
	return time.Time{}, false
}

func (v planView) keys() []string {
	out := make([]string, 0, len(v.rows))
	for _, rs := range v.rows {
		out = append(out, rs.Key)
	}
	return out
}

func (v planView) unplanned() []string {
	var out []string
	for _, key := range v.dropped {
		if _, ok := v.row(key); !ok && !slices.Contains(out, key) {
			out = append(out, key)
		}
	}
	return out
}

func (v planView) status() v1.RunStatus {
	switch {
	case len(v.runs) == 0:
		return v1.RunPending
	case len(v.unplanned()) > 0 && v.runs[0].Status == v1.RunCancelled:
		return v1.RunCancelled
	case len(v.unplanned()) > 0:
		return v1.RunFailed
	case len(v.rows) == 0 || v.newestEmpty && v.runs[0].Status == v1.RunFailed:
		return v.runs[0].Status
	}
	rows := make([]store.RunStack, len(v.rows))
	for i, rs := range v.rows {
		rows[i] = store.RunStack{Status: rs.Status}
	}
	return planTarget(rows)
}

func (v planView) v1() v1.Run {
	if len(v.runs) == 0 {
		return v1.Run{Mode: v1.ModePlan, Status: v1.RunPending}
	}
	out := v.runs[0].ToV1()
	out.Stacks = slices.Clone(v.rows)
	out.Status = v.status()
	waves := 0
	for _, rs := range v.rows {
		waves = max(waves, rs.Wave+1)
	}
	out.Waves = max(out.Waves, waves)
	var warnings []string
	for _, r := range v.runs {
		warnings = append(warnings, r.Warnings...)
	}
	slices.Sort(warnings)
	out.Warnings = slices.Compact(warnings)
	if len(out.Warnings) == 0 {
		out.Warnings = nil
	}
	return out
}
