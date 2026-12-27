package runs

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/config"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/gh/codeowners"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

const (
	stackFileAtCommitTTL = 24 * time.Hour
	stackFileAtBranchTTL = time.Minute
	stackFileFound       = "+"
	stackFileMissing     = "-"
)

type gateLayers uint8

const (
	layerAuthorization gateLayers = 1 << iota
	layerApprovals
	layerPlans
	layerChecks
	layerLocks

	layersAll = layerAuthorization | layerApprovals | layerPlans | layerChecks | layerLocks
)

type gateInput struct {
	repo       store.Repo
	client     *gh.Client
	pr         int
	requester  string
	keys       []string
	layers     gateLayers
	reviewSHA  string
	mergeSHA   string
	preMerge   *v1.Graph
	pull       *gh.PullRequest
	stacks     []store.RunStack
	unapplied  bool
	breakGlass bool
	recorded   bool
}

type gateResult struct {
	failures   []report.GateFailure
	overridden []report.GateFailure
	pull       *gh.PullRequest
	view       planView
	keys       []string
	allApplied bool
}

// EvaluateApplyGate checks the apply gate for stackKeys of the pull
// request run belongs to, or for every stack its head commit planned when
// stackKeys is empty, and returns every failure at once. Policy is read
// from the default branch configuration stored for the repository, never
// from the pull request.
func (s *Service) EvaluateApplyGate(ctx context.Context, run *store.Run, requester string, stackKeys []string) ([]report.GateFailure, error) {
	if run == nil {
		return nil, errors.New("runs: apply gate: nil run")
	}
	repo, err := s.st.GetRepo(ctx, run.RepoID)
	if err != nil {
		return nil, storeErr(err, "repository of run %s", run.ID)
	}
	c, err := s.client(ctx, repo)
	if err != nil {
		return nil, err
	}
	res, err := s.gate(ctx, gateInput{repo: repo, client: c, pr: run.PRNumber, requester: requester, keys: stackKeys, layers: layersAll})
	if err != nil {
		return nil, err
	}
	return res.failures, nil
}

func (s *Service) gate(ctx context.Context, in gateInput) (gateResult, error) {
	var res gateResult
	cfg := repoConfig(in.repo)
	pull := in.pull
	if pull == nil && in.pr > 0 {
		p, err := in.client.GetPull(ctx, in.repo.FullName, in.pr)
		if err != nil {
			return res, fmt.Errorf("runs: pull request %s#%d: %w", in.repo.FullName, in.pr, err)
		}
		pull = p
	}
	res.pull = pull
	var (
		stacks  []store.RunStack
		applied *applyView
	)
	if in.stacks != nil {
		stacks = in.stacks
		for _, rs := range stacks {
			res.keys = append(res.keys, rs.Key)
		}
	} else if pull != nil {
		view, err := planViewAt(ctx, s.st, in.repo.ID, in.pr, pull.HeadSHA)
		if err != nil {
			return res, err
		}
		res.view = view
		res.keys = in.keys
		if len(res.keys) == 0 {
			res.keys = view.keys()
			if in.unapplied {
				v, err := applyViewAt(ctx, s.st, view, in.repo.ID, in.pr, pull.HeadSHA)
				if err != nil {
					return res, err
				}
				applied = &v
				res.keys = v.unapplied()
				res.allApplied = len(view.rows) > 0 && len(res.keys) == 0 && len(view.unplanned()) == 0
			}
		}
	}
	defaults, err := s.defaultStackConfigs(ctx, in.repo, res.keys)
	if err != nil {
		return res, err
	}
	if in.layers&layerAuthorization != 0 {
		if !in.skipsOverridable() {
			f, err := s.gateAuthorization(ctx, in, cfg, defaults, res.keys)
			if err != nil {
				return res, err
			}
			res.overridable(in, f)
		}
		if in.breakGlass {
			f, err := s.gateBreakGlass(ctx, in, cfg)
			if err != nil {
				return res, err
			}
			res.failures = append(res.failures, f...)
		}
	}
	if in.layers&layerApprovals != 0 && pull != nil {
		for _, reason := range pullStateRefusals(pull) {
			res.failures = append(res.failures, report.GateFailure{Layer: report.LayerApprovals, Reason: reason})
		}
		if !in.skipsOverridable() {
			f, err := s.gateReviews(ctx, in, cfg, pull, res.keys)
			if err != nil {
				return res, err
			}
			res.overridable(in, f)
		}
	}
	if in.layers&layerPlans != 0 && pull != nil {
		overtaken, err := res.view.overtaken(ctx, s.st, in.pr)
		if err != nil {
			return res, err
		}
		res.failures = append(res.failures, gatePlans(res.view, pull.HeadSHA, pull.Merged, res.keys, cfg, overtaken)...)
		if refusal := res.view.removalRefusal(); refusal != "" {
			res.failures = append(res.failures, report.GateFailure{Layer: report.LayerPlans, Stacks: res.keys, Reason: refusal})
		}
		if in.stacks == nil && len(in.keys) == 0 {
			if unplanned := res.view.unplanned(); len(unplanned) > 0 {
				res.failures = append(res.failures, report.GateFailure{Layer: report.LayerPlans, Stacks: unplanned,
					Reason: fmt.Sprintf("a plan of the head commit %s failed before it planned these stacks; comment `stackorder plan` to plan them", shortSHA(pull.HeadSHA))})
			}
		}
		stale, err := staleAppliedNoops(ctx, s.st, res.view, in.pr, res.keys, pull.Merged)
		if err != nil {
			return res, err
		}
		res.failures = append(res.failures, stale...)
		jobs, err := gatePlanJobs(ctx, in, res.view, res.keys)
		if err != nil {
			return res, err
		}
		res.failures = append(res.failures, jobs...)
		if cfg.Apply.FromPlanEnabled() {
			f, err := gateArtifacts(ctx, in, res.view, withoutRefused(res.keys, jobs))
			if err != nil {
				return res, err
			}
			res.failures = append(res.failures, f...)
		}
		if in.stacks == nil {
			f, err := s.gateDependencyOrder(ctx, in, pull, res.view, res.keys, applied)
			if err != nil {
				return res, err
			}
			res.failures = append(res.failures, f...)
		}
		if cfg.Apply.RequireCurrentBaseEnabled() {
			f, err := s.gateBase(ctx, in, pull, res.view, res.keys)
			if err != nil {
				return res, err
			}
			res.failures = append(res.failures, f...)
		}
	}
	if in.layers&layerChecks != 0 && !in.skipsOverridable() {
		res.overridable(in, gateChecks(res.view, res.keys))
	}
	if in.layers&layerLocks != 0 {
		keys, err := s.lockedAtApply(ctx, in, res, applied)
		if err != nil {
			return res, err
		}
		f, err := s.gateLocks(ctx, in, keys)
		if err != nil {
			return res, err
		}
		res.failures = append(res.failures, f...)
	}
	return res, nil
}

func (in gateInput) skipsOverridable() bool { return in.breakGlass && in.recorded }

func (r *gateResult) overridable(in gateInput, f []report.GateFailure) {
	if in.breakGlass {
		r.overridden = append(r.overridden, f...)
		return
	}
	r.failures = append(r.failures, f...)
}

func (s *Service) defaultStackConfigs(ctx context.Context, repo store.Repo, keys []string) (map[string]*v1.StackConfig, error) {
	out := map[string]*v1.StackConfig{}
	g, _, err := s.st.GetDefaultGraph(ctx, repo.ID)
	switch {
	case err == nil:
		for _, st := range g.Stacks {
			if !st.External && st.Config != nil {
				out[stackDir(st)] = st.Config
			}
		}
		return out, nil
	case !errors.Is(err, store.ErrNotFound):
		return nil, storeErr(err, "default graph of %s", repo.FullName)
	}
	if len(keys) == 0 {
		return out, nil
	}
	c, err := s.client(ctx, repo)
	if err != nil {
		return nil, err
	}
	read := map[string]bool{}
	for _, key := range keys {
		dir, _ := v1.SplitStackKey(key)
		if strings.Contains(dir, "//") || read[dir] {
			continue
		}
		read[dir] = true
		sc, err := s.readStackConfig(ctx, c, repo, dir)
		if err != nil {
			return nil, err
		}
		if sc != nil {
			out[dir] = sc
		}
	}
	return out, nil
}

func (s *Service) readStackConfig(ctx context.Context, c *gh.Client, repo store.Repo, dir string) (*v1.StackConfig, error) {
	return s.readStackConfigAt(ctx, c, repo, dir, repo.DefaultBranch)
}

func (s *Service) readStackConfigAt(ctx context.Context, c *gh.Client, repo store.Repo, dir, ref string) (*v1.StackConfig, error) {
	data, found, err := stackFileAt(ctx, c, repo, dir, ref)
	if err != nil || !found {
		return nil, err
	}
	sc, err := config.ParseStack(data)
	if err != nil {
		return nil, fmt.Errorf("runs: %s of %s on %s: %w", stackFilePath(dir), repo.FullName, ref, err)
	}
	return sc, nil
}

func stackFilePath(dir string) string { return strings.Trim(dir, "/") + "/" + config.StackFile }

func stackFileAt(ctx context.Context, c *gh.Client, repo store.Repo, dir, ref string) ([]byte, bool, error) {
	path := stackFilePath(dir)
	data, err := c.GetContents(ctx, repo.FullName, path, ref)
	switch {
	case errors.Is(err, gh.ErrNotFound):
		return nil, false, nil
	case err != nil:
		return nil, false, fmt.Errorf("runs: %s of %s on %s: %w", path, repo.FullName, ref, err)
	}
	return data, true, nil
}

func defaultRef(repo store.Repo) (string, time.Duration) {
	if repo.ConfigSHA == "" {
		return repo.DefaultBranch, stackFileAtBranchTTL
	}
	return repo.ConfigSHA, stackFileAtCommitTTL
}

func (s *Service) defaultStackFile(ctx context.Context, c *gh.Client, repo store.Repo, dir string) ([]byte, bool, error) {
	ref, ttl := defaultRef(repo)
	key := "stackfile:" + strconv.FormatInt(repo.ID, 10) + ":" + ref + ":" + dir
	if v, ok := s.cache.get(key, ttl, s.now()); ok {
		data, found := strings.CutPrefix(v, stackFileFound)
		if !found {
			return nil, false, nil
		}
		return []byte(data), true, nil
	}
	data, found, err := stackFileAt(ctx, c, repo, dir, ref)
	if err != nil {
		return nil, false, err
	}
	v := stackFileMissing
	if found {
		v = stackFileFound + string(data)
	}
	s.cache.put(key, v, s.now())
	return data, found, nil
}

func keyDir(key, path string) (string, string) {
	if path == "" {
		return v1.SplitStackKey(key)
	}
	return path, store.KeyInstance(key, path)
}

func defaultEffective(cfg *v1.RepoConfig, defaults map[string]*v1.StackConfig, key, path string) (config.Effective, error) {
	dir, instance := keyDir(key, path)
	return config.Resolve(cfg, dir, defaults[dir], instance)
}

func allowedTeams(cfg *v1.RepoConfig, defaults map[string]*v1.StackConfig, key string) ([]string, error) {
	eff, err := defaultEffective(cfg, defaults, key, "")
	return eff.AllowedTeams, err
}

func splitTeam(owner, team string) (string, string) {
	team = strings.TrimPrefix(team, "@")
	if org, slug, ok := strings.Cut(team, "/"); ok {
		return org, slug
	}
	return owner, team
}

func (s *Service) gateAuthorization(ctx context.Context, in gateInput, cfg *v1.RepoConfig, defaults map[string]*v1.StackConfig, keys []string) ([]report.GateFailure, error) {
	switch {
	case strings.HasPrefix(in.requester, "apikey:"):
		return nil, nil
	case in.requester == "":
		return []report.GateFailure{{Layer: report.LayerAuthorization, Stacks: keys,
			Reason: "the apply has no requester, so nobody can be authorized to run it"}}, nil
	}
	return s.authorizeStacks(ctx, in.client, in.repo, cfg, defaults, in.requester, keys)
}

func (s *Service) authorizeStacks(ctx context.Context, c *gh.Client, repo store.Repo, cfg *v1.RepoConfig, defaults map[string]*v1.StackConfig, login string, keys []string) ([]report.GateFailure, error) {
	owner, _, _ := strings.Cut(repo.FullName, "/")
	groups := map[string][]string{}
	var order []string
	add := func(teams []string, key string) {
		teams = slices.Sorted(slices.Values(teams))
		id := strings.Join(teams, ",")
		if _, ok := groups[id]; !ok {
			order = append(order, id)
			groups[id] = nil
		}
		if key != "" {
			groups[id] = append(groups[id], key)
		}
	}
	if len(keys) == 0 {
		add(cfg.Apply.AllowedTeams, "")
	}
	var out []report.GateFailure
	for _, key := range keys {
		teams, err := allowedTeams(cfg, defaults, key)
		if err != nil {
			out = append(out, report.GateFailure{Layer: report.LayerAuthorization, Stacks: []string{key},
				Reason: fmt.Sprintf("apply.allowed_teams is unknown because the default-branch configuration does not render: %v", err)})
			continue
		}
		add(teams, key)
	}
	for _, id := range order {
		stacks := groups[id]
		if id == "" {
			perm, err := s.permission(ctx, c, repo, login)
			if err != nil {
				return nil, err
			}
			if !gh.HasPushPermission(perm) {
				out = append(out, report.GateFailure{Layer: report.LayerAuthorization, Stacks: stacks,
					Reason: fmt.Sprintf("%s has %s permission on %s; applying needs write access", login, perm, repo.FullName)})
			}
			continue
		}
		teams := strings.Split(id, ",")
		member, err := s.inAnyTeam(ctx, c, owner, teams, login)
		if err != nil {
			var apiErr *gh.APIError
			if errors.As(err, &apiErr) && apiErr.Status == http.StatusForbidden && !apiErr.RateLimited() {
				out = append(out, report.GateFailure{Layer: report.LayerAuthorization, Stacks: stacks, Reason: membershipRefusal(apiErr, "apply.allowed_teams")})
				continue
			}
			return nil, err
		}
		if !member {
			out = append(out, report.GateFailure{Layer: report.LayerAuthorization, Stacks: stacks,
				Reason: fmt.Sprintf("%s is not an active member of %s, which apply.allowed_teams requires", login, teamNames(owner, teams))})
		}
	}
	return out, nil
}

func teamNames(owner string, teams []string) string {
	names := make([]string, len(teams))
	for i, t := range teams {
		org, slug := splitTeam(owner, t)
		names[i] = "`" + org + "/" + slug + "`"
	}
	return strings.Join(names, " or ")
}

func (s *Service) gateBreakGlass(ctx context.Context, in gateInput, cfg *v1.RepoConfig) ([]report.GateFailure, error) {
	refuse := func(reason string) []report.GateFailure {
		return []report.GateFailure{{Layer: report.LayerAuthorization, Name: "break glass", Reason: reason}}
	}
	if cfg.Apply.BreakGlass == nil || len(cfg.Apply.BreakGlass.Teams) == 0 {
		return refuse("the default-branch configuration sets no apply.break_glass, so nobody may break glass"), nil
	}
	if in.requester == "" || strings.HasPrefix(in.requester, "apikey:") {
		return refuse("only a person's pull request comment can break glass"), nil
	}
	perm, err := s.permission(ctx, in.client, in.repo, in.requester)
	if err != nil {
		return nil, err
	}
	if !gh.HasPushPermission(perm) {
		return refuse(fmt.Sprintf("%s has %s permission on %s; breaking glass needs write access", in.requester, perm, in.repo.FullName)), nil
	}
	owner, _, _ := strings.Cut(in.repo.FullName, "/")
	teams := cfg.Apply.BreakGlass.Teams
	member, err := s.inAnyTeam(ctx, in.client, owner, teams, in.requester)
	if err != nil {
		var apiErr *gh.APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusForbidden && !apiErr.RateLimited() {
			return refuse(membershipRefusal(apiErr, "apply.break_glass.teams")), nil
		}
		return nil, err
	}
	if !member {
		return refuse(fmt.Sprintf("%s is not an active member of %s, which apply.break_glass.teams requires", in.requester, teamNames(owner, teams))), nil
	}
	return nil, nil
}

func membershipRefusal(apiErr *gh.APIError, key string) string {
	reason := "team membership could not be checked"
	if msg := strings.TrimSpace(apiErr.Message); msg != "" {
		reason += " (GitHub: \"" + report.Escape(msg) + "\")"
	}
	return reason + "; the App needs the Members: Read permission for " + key
}

func (s *Service) inAnyTeam(ctx context.Context, c *gh.Client, owner string, teams []string, login string) (bool, error) {
	for _, t := range teams {
		org, slug := splitTeam(owner, t)
		ok, err := s.teamMember(ctx, c, org, slug, login)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

func (s *Service) gateReviews(ctx context.Context, in gateInput, cfg *v1.RepoConfig, pull *gh.PullRequest, keys []string) ([]report.GateFailure, error) {
	var out []report.GateFailure
	sha := firstNonEmpty(in.reviewSHA, pull.HeadSHA)
	reviews, err := in.client.ListReviews(ctx, in.repo.FullName, pull.Number)
	if err != nil {
		return nil, fmt.Errorf("runs: reviews of %s#%d: %w", in.repo.FullName, pull.Number, err)
	}
	approved, err := s.withPushPermission(ctx, in.client, in.repo, approvers(reviews, sha, pull.User.Login))
	if err != nil {
		return nil, err
	}
	if len(approved) < cfg.Apply.RequireApprovals {
		out = append(out, report.GateFailure{Layer: report.LayerApprovals,
			Reason: fmt.Sprintf("%d of %d required approvals on the head commit %s", len(approved), cfg.Apply.RequireApprovals, shortSHA(sha))})
	}
	if cfg.Apply.FourEyes && in.requester != "" && strings.EqualFold(in.requester, pull.User.Login) {
		out = append(out, report.GateFailure{Layer: report.LayerApprovals, Name: "four eyes",
			Reason: fmt.Sprintf("%s opened this pull request, and apply.four_eyes requires someone else to apply it", in.requester)})
	}
	if cfg.Apply.RequireCodeownerReview {
		f, err := s.gateCodeowners(ctx, in, approved, keys)
		if err != nil {
			return nil, err
		}
		out = append(out, f...)
	}
	return out, nil
}

func pullStateRefusals(pull *gh.PullRequest) []string {
	switch {
	case pull.Merged || pull.MergedAt != nil:
		return []string{"the pull request is already merged"}
	case pull.State != gh.IssueOpen:
		return []string{"the pull request is closed; reopen it before applying"}
	}
	var out []string
	if pull.Draft || pull.MergeableState == "draft" {
		out = append(out, "the pull request is a draft; mark it ready for review before applying")
	}
	if pull.Mergeable != nil && !*pull.Mergeable || pull.MergeableState == "dirty" {
		out = append(out, "the pull request is not mergeable; resolve the conflicts with the base branch first")
	}
	return out
}

func (s *Service) withPushPermission(ctx context.Context, c *gh.Client, repo store.Repo, logins []string) ([]string, error) {
	out := make([]string, 0, len(logins))
	for _, login := range logins {
		perm, err := s.permission(ctx, c, repo, login)
		if err != nil {
			return nil, err
		}
		if gh.HasPushPermission(perm) {
			out = append(out, login)
		}
	}
	return out, nil
}

func (s *Service) gateCodeowners(ctx context.Context, in gateInput, approved []string, keys []string) ([]report.GateFailure, error) {
	file, err := in.client.CodeownersFor(ctx, in.repo.FullName, in.repo.DefaultBranch)
	if errors.Is(err, gh.ErrNotFound) {
		return []report.GateFailure{{Layer: report.LayerApprovals, Name: "code owner review",
			Reason: "apply.require_codeowner_review is set but the default branch has no CODEOWNERS file"}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("runs: CODEOWNERS of %s: %w", in.repo.FullName, err)
	}
	var out []report.GateFailure
	for _, key := range keys {
		dir, _ := v1.SplitStackKey(key)
		owners := stackCodeowners(file.File, dir)
		if len(owners) == 0 {
			continue
		}
		ok, err := s.ownerApproved(ctx, in.client, owners, approved)
		if err != nil {
			return nil, err
		}
		if !ok {
			out = append(out, report.GateFailure{Layer: report.LayerApprovals, Name: "code owner review", Stacks: []string{key},
				Reason: "needs an approving review on the head commit from a code owner: " + strings.Join(owners, ", ")})
		}
	}
	return out, nil
}

func (s *Service) ownerApproved(ctx context.Context, c *gh.Client, owners, approved []string) (bool, error) {
	for _, owner := range owners {
		if org, team, ok := codeowners.TeamOwner(owner); ok {
			for _, login := range approved {
				member, err := s.teamMember(ctx, c, org, team, login)
				if err != nil {
					return false, err
				}
				if member {
					return true, nil
				}
			}
			continue
		}
		if login, ok := strings.CutPrefix(owner, "@"); ok && slices.Contains(approved, strings.ToLower(login)) {
			return true, nil
		}
	}
	return false, nil
}

func gatePlans(view planView, head string, merged bool, keys []string, cfg *v1.RepoConfig, overtaken map[string]store.StackApply) []report.GateFailure {
	if len(view.runs) == 0 {
		return []report.GateFailure{{Layer: report.LayerPlans,
			Reason: fmt.Sprintf("no plan exists for the head commit %s; push a commit or comment `stackorder plan`", shortSHA(head))}}
	}
	var missing, failed, running, planned []string
	for _, key := range keys {
		rs, ok := view.row(key)
		switch {
		case !ok:
			missing = append(missing, key)
		case rs.Status == v1.StackPending || rs.Status == v1.StackPlanning:
			running = append(running, key)
		case rs.Status != v1.StackPlanned:
			failed = append(failed, key)
		case cfg.Apply.FromPlanEnabled() && rs.PlanArtifact == "":
			missing = append(missing, key)
		default:
			planned = append(planned, key)
		}
	}
	var out []report.GateFailure
	if len(missing) > 0 {
		out = append(out, report.GateFailure{Layer: report.LayerPlans, Stacks: missing,
			Reason: fmt.Sprintf("no successful plan with an artifact for the head commit %s", shortSHA(head))})
	}
	if len(running) > 0 {
		out = append(out, report.GateFailure{Layer: report.LayerPlans, Stacks: running, Reason: "the plan is still running"})
	}
	if len(failed) > 0 {
		out = append(out, report.GateFailure{Layer: report.LayerPlans, Stacks: failed, Reason: "the plan did not succeed; fix it and plan again"})
	}
	return append(out, overtakenFailures(planned, overtaken, merged)...)
}

func gatePlanJobs(ctx context.Context, in gateInput, view planView, keys []string) ([]report.GateFailure, error) {
	type attempt struct {
		run int64
		n   int
	}
	var attempts []attempt
	gated := map[attempt]map[string]bool{}
	for _, key := range keys {
		rs, ok := view.row(key)
		stored := view.stored[key]
		if !ok || rs.Status != v1.StackPlanned || stored.PlanRunID <= 0 || stored.PlanRunAttempt <= 0 {
			continue
		}
		a := attempt{stored.PlanRunID, stored.PlanRunAttempt}
		if gated[a] == nil {
			attempts = append(attempts, a)
			gated[a] = map[string]bool{}
		}
		gated[a][key] = true
	}
	all := make([]store.RunStack, 0, len(view.stored))
	for _, rs := range view.stored {
		all = append(all, rs)
	}
	refused := map[string]string{}
	for _, a := range attempts {
		jobs, err := in.client.ListWorkflowRunAttemptJobs(ctx, in.repo.FullName, a.run, a.n)
		switch {
		case errors.Is(err, gh.ErrNotFound):
			continue
		case err != nil:
			return nil, fmt.Errorf("runs: jobs of attempt %d of workflow run %d: %w", a.n, a.run, err)
		}
		var unsettled *gh.WorkflowJob
		for i, job := range jobs {
			rs, ok := matchJobStack(job.Name, all)
			if !ok {
				if unsettled == nil && !jobSucceeded(job) {
					unsettled = &jobs[i]
				}
				continue
			}
			if !gated[a][rs.Key] || refused[rs.Key] != "" {
				continue
			}
			switch {
			case job.Status != gh.RunStatusCompleted:
				refused[rs.Key] = fmt.Sprintf("the plan job in workflow run %d has not finished; wait for it to succeed and try again", a.run)
			case !jobSucceeded(job):
				refused[rs.Key] = fmt.Sprintf("the plan job in workflow run %d ended (%s) after it reported the plan; comment `stackorder plan` to plan again", a.run, job.Conclusion)
			}
		}
		if unsettled == nil {
			continue
		}
		reason := fmt.Sprintf("job `%s` of workflow run %d is named after no stack, so it may be the plan job, and it ended (%s); comment `stackorder plan` to plan again",
			unsettled.Name, a.run, unsettled.Conclusion)
		if unsettled.Status != gh.RunStatusCompleted {
			reason = fmt.Sprintf("job `%s` of workflow run %d is named after no stack, so it may be the plan job, and it has not finished; wait for it to succeed and try again",
				unsettled.Name, a.run)
		}
		for key := range gated[a] {
			if refused[key] == "" {
				refused[key] = reason
			}
		}
	}
	var out []report.GateFailure
	at := map[string]int{}
	for _, key := range keys {
		reason, ok := refused[key]
		if !ok {
			continue
		}
		i, seen := at[reason]
		if !seen {
			i = len(out)
			at[reason] = i
			out = append(out, report.GateFailure{Layer: report.LayerPlans, Reason: reason})
		}
		out[i].Stacks = append(out[i].Stacks, key)
	}
	return out, nil
}

func jobSucceeded(job gh.WorkflowJob) bool {
	return job.Status == gh.RunStatusCompleted && (job.Conclusion == gh.ConclusionSuccess || job.Conclusion == gh.ConclusionSkipped)
}

func withoutRefused(keys []string, failures []report.GateFailure) []string {
	refused := map[string]bool{}
	for _, f := range failures {
		for _, key := range f.Stacks {
			refused[key] = true
		}
	}
	return slices.DeleteFunc(slices.Clone(keys), func(key string) bool { return refused[key] })
}

func gateArtifacts(ctx context.Context, in gateInput, view planView, keys []string) ([]report.GateFailure, error) {
	var runs []int64
	byRun := map[int64][]v1.RunStack{}
	for _, key := range keys {
		rs, ok := view.row(key)
		id := view.stored[key].PlanRunID
		if !ok || rs.Status != v1.StackPlanned || rs.PlanArtifact == "" || id <= 0 {
			continue
		}
		if _, seen := byRun[id]; !seen {
			runs = append(runs, id)
		}
		byRun[id] = append(byRun[id], rs)
	}
	var out []report.GateFailure
	for _, id := range runs {
		arts, err := in.client.ListArtifacts(ctx, in.repo.FullName, id)
		gone := errors.Is(err, gh.ErrNotFound)
		if err != nil && !gone {
			return nil, fmt.Errorf("runs: artifacts of workflow run %d: %w", id, err)
		}
		listed := map[string]bool{}
		for _, a := range arts {
			listed[a.Name] = true
		}
		var missing []string
		for _, rs := range byRun[id] {
			if !listed[rs.PlanArtifact] {
				missing = append(missing, rs.Key)
			}
		}
		reason := fmt.Sprintf("the plan artifact is missing from workflow run %d: the plan job has not uploaded it, or it was deleted; comment `stackorder plan` to plan again", id)
		if gone {
			reason = fmt.Sprintf("workflow run %d that made the plan no longer exists, and its plan artifact went with it; comment `stackorder plan` to plan again", id)
		}
		if len(missing) > 0 {
			out = append(out, report.GateFailure{Layer: report.LayerPlans, Stacks: missing, Reason: reason})
		}
	}
	return out, nil
}

func (s *Service) gateDependencyOrder(ctx context.Context, in gateInput, pull *gh.PullRequest, view planView, keys []string, applied *applyView) ([]report.GateFailure, error) {
	if namedSubset(view.keys(), keys) == nil {
		return nil, nil
	}
	graphID, ok := view.graphID()
	if !ok {
		return nil, nil
	}
	g, err := s.st.GetGraphByID(ctx, graphID)
	if err != nil {
		return nil, storeErr(err, "graph %s", graphID)
	}
	preds := waitingPredecessors(g, view.keys(), keys)
	if preds == nil {
		return nil, nil
	}
	var v applyView
	if applied != nil {
		v = *applied
	} else if v, err = applyViewAt(ctx, s.st, view, in.repo.ID, in.pr, pull.HeadSHA); err != nil {
		return nil, err
	}
	if err := v.loadHistory(ctx, s.st); err != nil {
		return nil, err
	}
	stale, err := staleNoopKeys(ctx, s.st, view, in.pr, unselectedPredecessors(preds))
	if err != nil {
		return nil, err
	}
	return dependencyOrderFailures(g, view, v, preds, stale, pull.HeadSHA), nil
}

func namedSubset(all, keys []string) []string {
	var named []string
	for _, key := range all {
		if slices.Contains(keys, key) {
			named = append(named, key)
		}
	}
	if len(named) == len(all) {
		return nil
	}
	return named
}

func waitingPredecessors(g *v1.Graph, all, keys []string) map[string]subsetPreds {
	named := namedSubset(all, keys)
	if named == nil {
		return nil
	}
	preds := subsetPredecessors(g, all, named)
	for _, p := range preds {
		if len(p.unselected) > 0 {
			return preds
		}
	}
	return nil
}

func unselectedPredecessors(preds map[string]subsetPreds) []string {
	var out []string
	for _, p := range preds {
		for _, key := range p.unselected {
			if !slices.Contains(out, key) {
				out = append(out, key)
			}
		}
	}
	slices.Sort(out)
	return out
}

func dependencyOrderFailures(g *v1.Graph, view planView, applied applyView, preds map[string]subsetPreds, stale []string, head string) []report.GateFailure {
	done := map[string]bool{}
	attempted := map[string]store.RunStack{}
	for _, rs := range applied.rows {
		if rs.Status == v1.StackApplied || rs.Status == v1.StackNoop {
			done[rs.Key] = true
		} else if rs.Status != v1.StackSkipped {
			attempted[rs.Key] = rs
		}
	}
	reached := slices.Concat(slices.Collect(maps.Keys(view.stored)), applied.withStatus(v1.StackApplied),
		applied.withStatus(v1.StackNoop), slices.Collect(maps.Keys(preds)))
	for key, rs := range view.stored {
		if done[key] || !view.plannedNoop(rs) || slices.Contains(stale, key) {
			continue
		}
		plannedAt, _ := view.plannedAt(key)
		if a, ok := attempted[key]; ok && (a.FinishedAt == nil || !plannedAt.After(*a.FinishedAt)) {
			continue
		}
		summaries := map[string]*v1.PlanSummary{}
		for p := range preds {
			if s := view.stored[p].Summary; changesOutputs(s) {
				summaries[p] = s
			}
		}
		for _, rs := range slices.Concat(applied.rows, applied.history) {
			if rs.Status == v1.StackApplied && changesOutputs(rs.Summary) && (rs.FinishedAt == nil || !plannedAt.After(*rs.FinishedAt)) {
				summaries[rs.Key] = rs.Summary
			}
		}
		if len(replanAfter(g, []string{key}, reached, summaries)[key]) == 0 {
			done[key] = true
		}
	}
	var out []report.GateFailure
	for _, key := range slices.Sorted(maps.Keys(preds)) {
		var behind []string
		for _, p := range preds[key].unselected {
			if !done[p] {
				behind = append(behind, "`"+p+"`")
			}
		}
		if len(behind) == 0 {
			continue
		}
		verb, pronoun := "is", "it"
		if len(behind) > 1 {
			verb, pronoun = "are", "them"
		}
		out = append(out, report.GateFailure{Layer: report.LayerPlans, Name: "dependency order", Stacks: []string{key},
			Reason: fmt.Sprintf("depends on %s, which this pull request affects and which %s not applied at %s; name %s in the same comment or apply %s first",
				strings.Join(behind, ", "), verb, shortSHA(head), pronoun, pronoun)})
	}
	return out
}

func changesOutputs(s *v1.PlanSummary) bool {
	return s != nil && s.OutputChanges > 0
}

func gateChecks(view planView, keys []string) []report.GateFailure {
	var out []report.GateFailure
	for _, key := range keys {
		rs, ok := view.row(key)
		if !ok {
			continue
		}
		for _, c := range rs.Checks {
			if c.Status == v1.CheckFail && c.Waiver == nil {
				reason := fmt.Sprintf("check `%s` failed", c.Name)
				if c.Summary != "" {
					reason += ": " + report.Escape(c.Summary)
				}
				out = append(out, report.GateFailure{Layer: report.LayerChecks, Stacks: []string{key}, Reason: reason})
			}
		}
	}
	return out
}

func (s *Service) lockedAtApply(ctx context.Context, in gateInput, res gateResult, applied *applyView) ([]string, error) {
	view := res.view
	noop := func(key string) bool {
		rs, ok := view.stored[key]
		return ok && view.plannedNoop(rs)
	}
	graphID, ok := view.graphID()
	if res.pull == nil || !ok || !slices.ContainsFunc(res.keys, noop) {
		return res.keys, nil
	}
	g, err := s.st.GetGraphByID(ctx, graphID)
	if err != nil {
		return nil, storeErr(err, "graph %s", graphID)
	}
	var prior applyView
	if applied != nil {
		prior = *applied
	} else if prior, err = applyViewAt(ctx, s.st, view, in.repo.ID, in.pr, res.pull.HeadSHA); err != nil {
		return nil, err
	}
	replan := replansAt(view, g, prior, res.keys)
	return slices.DeleteFunc(slices.Clone(res.keys), func(key string) bool {
		return noop(key) && len(replan[key]) == 0
	}), nil
}

func (s *Service) gateLocks(ctx context.Context, in gateInput, keys []string) ([]report.GateFailure, error) {
	locks, err := s.st.ListLocks(ctx, in.repo.ID)
	if err != nil {
		return nil, storeErr(err, "locks of %s", in.repo.FullName)
	}
	var out []report.GateFailure
	for _, l := range locks {
		if !slices.Contains(keys, l.StackKey) || in.pr > 0 && l.PRNumber == in.pr {
			continue
		}
		holder := "a manual run"
		if l.PRNumber > 0 {
			holder = fmt.Sprintf("#%d", l.PRNumber)
		}
		out = append(out, report.GateFailure{Layer: report.LayerLocks, Stacks: []string{l.StackKey},
			Reason: fmt.Sprintf("locked by %s since %s; release it there with `stackorder unlock`", holder, l.TakenAt.UTC().Format("2006-01-02 15:04 UTC"))})
	}
	return out, nil
}
