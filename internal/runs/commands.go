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
	"github.com/stackorder/stackorder/internal/command"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/graph"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

const (
	sourceComment       = "comment"
	sourceReview        = "review"
	sourceReviewComment = "review_comment"
)

type commandSource struct {
	kind string
	id   int64
}

func (src commandSource) claimTarget(repo store.Repo) string {
	return src.kind + ":" + strconv.FormatInt(repo.ID, 10) + ":" + strconv.FormatInt(src.id, 10)
}

func (src commandSource) idDetail() string {
	return src.kind + "_id"
}

type commandRequest struct {
	ev     *gh.EventCommon
	pr     int
	body   string
	author gh.User
	source commandSource
	commit string
	review int64
}

// HandleIssueComment executes a "stackorder …" command posted on a pull
// request. Commands from users without write access and from GitHub App
// accounts are ignored and audited, each pull request may issue
// CommentRateLimit commands per minute, every command is audited, and every
// refusal of a person's command is answered with a comment naming the
// reason. The server's own comments are never treated as commands. A
// comment is executed at most once, however often it is delivered, so a
// command that fails part way is answered with a comment asking for it to
// be posted again instead of being retried. Comments on an archived
// repository are ignored, except unlock, which starts no run.
func (s *Service) HandleIssueComment(ctx context.Context, ev *gh.IssueCommentEvent) error {
	if ev.Action != "created" || !ev.IsPullRequest() {
		return nil
	}
	return s.runCommand(ctx, commandRequest{
		ev: &ev.EventCommon, pr: ev.Issue.Number, body: ev.Comment.Body, author: ev.Comment.User,
		source: commandSource{kind: sourceComment, id: ev.Comment.ID},
	})
}

// HandlePullRequestReview executes a command in the body of a submitted
// review exactly as HandleIssueComment executes one in a comment. A review
// has no reactions, so its command gets none; its replies are posted on the
// pull request as for a comment. Edited and dismissed reviews run nothing.
// The apply gate reads reviews from GitHub when it runs, so an approving
// review that asks for an apply counts towards its own gate. An apply asked
// for in a review of a commit other than the pull request's head is refused,
// and so is a waiver.
func (s *Service) HandlePullRequestReview(ctx context.Context, ev *gh.PullRequestReviewEvent) error {
	if ev.Action != "submitted" {
		return nil
	}
	return s.runCommand(ctx, commandRequest{
		ev: &ev.EventCommon, pr: ev.PullRequest.Number, body: ev.Review.Body, author: ev.Review.User,
		source: commandSource{kind: sourceReview, id: ev.Review.ID}, commit: ev.Review.CommitID,
	})
}

// HandlePullRequestReviewComment executes a command in a comment created on
// a pull request's diff exactly as HandleIssueComment executes one in a
// conversation comment. An apply or waiver asked for on the diff of a commit
// other than the pull request's head is refused, judged by the commit the
// comment was written on, since GitHub can move a pending comment forward
// to a newer commit when its review is submitted. A reply in a thread
// carries the commit the thread started on, so it is judged by the commit
// of its own review instead.
func (s *Service) HandlePullRequestReviewComment(ctx context.Context, ev *gh.PullRequestReviewCommentEvent) error {
	if ev.Action != "created" {
		return nil
	}
	req := commandRequest{
		ev: &ev.EventCommon, pr: ev.PullRequest.Number, body: ev.Comment.Body, author: ev.Comment.User,
		source: commandSource{kind: sourceReviewComment, id: ev.Comment.ID}, commit: firstNonEmpty(ev.Comment.OriginalCommitID, ev.Comment.CommitID),
	}
	if ev.Comment.InReplyToID != 0 {
		req.review = ev.Comment.PullRequestReviewID
	}
	return s.runCommand(ctx, req)
}

func (s *Service) runCommand(ctx context.Context, req commandRequest) error {
	ev, src := req.ev, req.source
	bot := isBot(req.author) || isBot(ev.Sender)
	cmd, ok := command.Parse(req.body)
	if !ok {
		if bot || !unknownCommand(req.body) {
			return nil
		}
		cmd = &command.Command{Verb: command.Help, Raw: "stackorder help"}
	}
	repo, ok, err := s.eventRepo(ctx, ev)
	if err != nil || !ok {
		return err
	}
	if repo.Archived && cmd.Verb != command.Unlock {
		return nil
	}
	c, err := s.client(ctx, repo)
	if err != nil {
		return err
	}
	login := firstNonEmpty(req.author.Login, ev.Sender.Login)
	pr := req.pr
	target := repo.FullName
	prDetail := strconv.Itoa(pr)
	details := map[string]any{"repo": repo.FullName, "pr": pr, "verb": string(cmd.Verb), "stacks": cmd.Stacks, "source": src.kind, src.idDetail(): src.id}
	if len(cmd.Replace) > 0 {
		details["replace"] = cmd.Replace
	}
	if cmd.RefreshOnly {
		details["refresh_only"] = true
	}
	if cmd.Check != "" {
		details["check"] = cmd.Check
	}
	if bot {
		self, err := c.Login(ctx)
		if err != nil {
			return fmt.Errorf("runs: own login on %s: %w", repo.FullName, err)
		}
		if strings.EqualFold(req.author.Login, self) || strings.EqualFold(ev.Sender.Login, self) {
			return nil
		}
		s.m.CommandReceived(string(cmd.Verb), false)
		s.audit(ctx, login, "command_ignored", target, withDetail(details, "reason", "bot sender"))
		return nil
	}
	perm, err := s.permission(ctx, c, repo, login)
	if err != nil {
		return err
	}
	if !gh.HasPushPermission(perm) {
		s.m.CommandReceived(string(cmd.Verb), false)
		s.audit(ctx, login, "command_ignored", target, withDetail(details, "reason", "no write permission"))
		return nil
	}
	since := s.now().Add(-commentWindow)
	n, err := s.st.CountAuditDetail(ctx, "command", target, "pr", prDetail, since)
	if err != nil {
		return storeErr(err, "count commands on %s#%d", target, pr)
	}
	limited := n >= s.cfg.CommentRateLimit
	warned := 0
	if limited {
		if warned, err = s.st.CountAuditDetail(ctx, "command_rate_limited", target, "pr", prDetail, since); err != nil {
			return storeErr(err, "count rate limit notices on %s#%d", target, pr)
		}
	}
	first, err := s.claimCommand(ctx, repo, src)
	if err != nil || !first {
		return err
	}
	if limited {
		s.m.CommandReceived(string(cmd.Verb), false)
		s.audit(ctx, login, "command", target, withDetail(withDetail(details, "accepted", false), "reason", "rate limited"))
		if warned == 0 {
			s.audit(ctx, login, "command_rate_limited", target, map[string]any{"repo": repo.FullName, "pr": pr})
			s.comment(ctx, repo, pr, fmt.Sprintf("**`%s` was refused.** This pull request sent more than %d Stackorder commands in the last minute; wait a minute and comment again.\n",
				cmd.String(), s.cfg.CommentRateLimit))
		}
		return nil
	}
	s.react(ctx, c, repo, src, gh.ReactionEyes)
	var out commandOutcome
	commit, err := s.commandCommit(ctx, c, repo, req, cmd)
	switch {
	case err != nil:
	case cmd.Invalid != "":
		s.comment(ctx, repo, pr, refusalText(strings.ReplaceAll(cmd.Raw, "`", ""), cmd.Invalid+" Comment `stackorder help` for the list of commands."))
		out = commandOutcome{reason: cmd.Invalid}
	case cmd.Verb == command.Help:
		cfg := repoConfig(repo)
		s.comment(ctx, repo, pr, command.HelpText(helpOffer(cfg)))
		out = commandOutcome{accepted: true}
	case cmd.Verb == command.Plan:
		out, err = s.commandPlan(ctx, repo, c, pr, cmd, login, v1.TriggerComment)
	case cmd.Verb == command.Apply, cmd.Verb == command.BreakGlass:
		out, err = s.commandApply(ctx, repo, c, pr, cmd, login, commit)
	case cmd.Verb == command.Waive:
		out, err = s.commandWaive(ctx, repo, c, pr, cmd, login, commit)
	case cmd.Verb == command.Cancel:
		out, err = s.commandCancel(ctx, repo, pr, cmd, login)
	case cmd.Verb == command.Unlock:
		out, err = s.commandUnlock(ctx, repo, pr, cmd, login)
	}
	if err != nil {
		s.log.ErrorContext(ctx, "comment command failed", "repo", repo.FullName, "pr", pr, "command", cmd.String(), "error", err)
		s.m.CommandReceived(string(cmd.Verb), false)
		s.audit(ctx, login, "command", target, withDetail(withDetail(details, "accepted", false), "reason", "error: "+err.Error()))
		s.comment(ctx, repo, pr, commandFailure(cmd.String(), err))
		return nil
	}
	if out.dispatched {
		s.react(ctx, c, repo, src, gh.ReactionRocket)
	}
	s.m.CommandReceived(string(cmd.Verb), out.accepted)
	details = withDetail(details, "accepted", out.accepted)
	if out.reason != "" {
		details = withDetail(details, "reason", out.reason)
	}
	if out.runID != uuid.Nil {
		details = withDetail(details, "run_id", out.runID.String())
	}
	s.audit(ctx, login, "command", target, details)
	return nil
}

func (s *Service) commandCommit(ctx context.Context, c *gh.Client, repo store.Repo, req commandRequest, cmd *command.Command) (string, error) {
	if req.review == 0 || cmd.Invalid != "" || (cmd.Verb != command.Apply && cmd.Verb != command.BreakGlass && cmd.Verb != command.Waive) {
		return req.commit, nil
	}
	reviews, err := c.ListReviews(ctx, repo.FullName, req.pr)
	if err != nil {
		return "", fmt.Errorf("runs: reviews of %s#%d: %w", repo.FullName, req.pr, err)
	}
	for _, r := range reviews {
		if r.ID == req.review && r.CommitID != "" {
			return r.CommitID, nil
		}
	}
	return req.commit, nil
}

func commandFailure(cmd string, err error) string {
	if errors.Is(err, gh.ErrRateLimited) {
		return "**`" + cmd + "` failed.** GitHub rate limited the App's installation while Stackorder ran it, and Stackorder will not retry it; " +
			"comment the command again once the rate limit resets.\n"
	}
	return "**`" + cmd + "` failed.** Stackorder hit an error while running it and will not retry it; " +
		"the server log has the details. Comment the command again.\n"
}

type commandOutcome struct {
	accepted   bool
	dispatched bool
	reason     string
	runID      uuid.UUID
}

func withDetail(d map[string]any, k string, v any) map[string]any {
	out := make(map[string]any, len(d)+1)
	for key, val := range d {
		out[key] = val
	}
	out[k] = v
	return out
}

func isBot(u gh.User) bool {
	return strings.EqualFold(u.Type, "Bot") || strings.HasSuffix(u.Login, "[bot]")
}

func unknownCommand(body string) bool {
	fenced := false
	for _, line := range strings.Split(body, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced || strings.HasPrefix(t, ">") || strings.HasPrefix(line, "    ") || strings.HasPrefix(line, "\t") {
			continue
		}
		f := strings.Fields(t)
		if len(f) >= 2 && strings.EqualFold(f[0], command.Prefix) && !command.Verb(strings.ToLower(f[1])).Valid() {
			return true
		}
	}
	return false
}

func (s *Service) claimCommand(ctx context.Context, repo store.Repo, src commandSource) (bool, error) {
	target := src.claimTarget(repo)
	first := false
	err := s.st.InTx(ctx, func(tx *store.Store) error {
		if err := tx.LockKey(ctx, target); err != nil {
			return err
		}
		n, err := tx.CountAudit(ctx, "command_received", target, s.now().AddDate(-1, 0, 0))
		if err != nil || n > 0 {
			return err
		}
		first = true
		_, err = tx.RecordAudit(ctx, store.AuditEntry{Actor: schedulerActor, Action: "command_received", Target: target})
		return err
	})
	if err != nil {
		return false, storeErr(err, "claim %s %d", src.kind, src.id)
	}
	return first, nil
}

func (s *Service) react(ctx context.Context, c *gh.Client, repo store.Repo, src commandSource, content string) {
	var err error
	switch src.kind {
	case sourceComment:
		err = c.CreateReaction(ctx, repo.FullName, src.id, content)
	case sourceReviewComment:
		err = c.CreateReviewCommentReaction(ctx, repo.FullName, src.id, content)
	default:
		return
	}
	if err != nil {
		s.log.WarnContext(ctx, "react to command", "repo", repo.FullName, "source", src.kind, "id", src.id, "error", err)
	}
}

func refusalText(cmd, reason string) string {
	return "**`" + cmd + "` was refused.** " + reason + "\n"
}

func (s *Service) commandPlan(ctx context.Context, repo store.Repo, c *gh.Client, pr int, cmd *command.Command, login string, trigger v1.Trigger) (commandOutcome, error) {
	var variant *v1.PlanVariant
	if cmd.Variant() {
		variant = &v1.PlanVariant{Replace: cmd.Replace, RefreshOnly: cmd.RefreshOnly, RequestedBy: login}
	}
	run, refusal, err := s.planPullRequest(ctx, repo, c, pr, cmd.Stacks, variant, trigger, login)
	if err != nil {
		return commandOutcome{}, err
	}
	if refusal != "" {
		s.comment(ctx, repo, pr, refusalText(cmd.String(), refusal))
		return commandOutcome{reason: refusal}, nil
	}
	return commandOutcome{accepted: true, dispatched: true, runID: run.ID}, nil
}

func (s *Service) planPullRequest(ctx context.Context, repo store.Repo, c *gh.Client, pr int, keys []string, variant *v1.PlanVariant, trigger v1.Trigger, login string) (store.Run, string, error) {
	pull, err := c.GetPull(ctx, repo.FullName, pr)
	if err != nil {
		return store.Run{}, "", fmt.Errorf("runs: pull request %s#%d: %w", repo.FullName, pr, err)
	}
	if pull.State != gh.IssueOpen {
		return store.Run{}, "The pull request is closed.", nil
	}
	if pull.IsFork() {
		title, _ := report.ForkNotice()
		return store.Run{}, title + ".", nil
	}
	view, err := planViewAt(ctx, s.st, repo.ID, pr, pull.HeadSHA)
	if err != nil {
		return store.Run{}, "", err
	}
	if refusal := view.removalRefusal(); refusal != "" {
		return store.Run{}, refusal, nil
	}
	g, graphID, err := s.headGraph(ctx, repo, view, pull.HeadSHA)
	if errors.Is(err, store.ErrNotFound) {
		return store.Run{}, fmt.Sprintf("No graph was uploaded for the head commit %s yet; the stackorder plan workflow uploads it when it runs on a push.", shortSHA(pull.HeadSHA)), nil
	}
	if err != nil {
		return store.Run{}, "", err
	}
	req := serverPlan{
		repo: repo, pr: pr, sha: pull.HeadSHA, baseSHA: pull.BaseSHA, graph: g, graphID: graphID,
		keys: keys, prior: view.stored, ordinary: view.ordinary, unplanned: view.unplanned(), variant: variant, trigger: trigger, requester: login,
	}
	if len(req.keys) == 0 {
		req.keys = append(view.keys(), view.unplanned()...)
	}
	if variant != nil && variant.RefreshOnly {
		var listed int
		if req.pullFiles, listed, err = c.ListPullFiles(ctx, repo.FullName, pr); err != nil {
			return store.Run{}, "", fmt.Errorf("runs: files of %s#%d: %w", repo.FullName, pr, err)
		}
		if listed < pull.ChangedFiles {
			return store.Run{}, fmt.Sprintf("This pull request changes %d files, but GitHub's API lists only %d of them, so the server cannot tell whether it changes the named stacks. "+
				"Accept the drift in a pull request of its own.", pull.ChangedFiles, listed), nil
		}
	}
	if len(req.keys) == 0 {
		var listed int
		if req.changed, listed, err = c.ListPullFiles(ctx, repo.FullName, pr); err != nil {
			return store.Run{}, "", fmt.Errorf("runs: files of %s#%d: %w", repo.FullName, pr, err)
		}
		if listed < pull.ChangedFiles {
			return store.Run{}, truncatedFilesRefusal(pull.ChangedFiles, listed), nil
		}
	}
	return s.startServerPlan(ctx, req)
}

func truncatedFilesRefusal(changed, listed int) string {
	return fmt.Sprintf("This pull request changes %d files, but GitHub's API lists only %d of them, so the server cannot work out which stacks it affects. "+
		"Push a commit to plan it in the workflow, which reads the changes with git, or name the stacks to plan: `stackorder plan <key>…`.", changed, listed)
}

func (s *Service) headGraph(ctx context.Context, repo store.Repo, view planView, sha string) (*v1.Graph, uuid.UUID, error) {
	if id, ok := view.graphID(); ok {
		g, err := s.st.GetGraphByID(ctx, id)
		if err == nil {
			return g, id, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return nil, uuid.Nil, storeErr(err, "graph %s", id)
		}
	}
	g, id, err := s.st.GetGraph(ctx, repo.ID, sha)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, uuid.Nil, storeErr(err, "graph of %s", shortSHA(sha))
	}
	return g, id, err
}

type serverPlan struct {
	repo      store.Repo
	pr        int
	sha       string
	baseSHA   string
	graph     *v1.Graph
	graphID   uuid.UUID
	keys      []string
	changed   []string
	prior     map[string]store.RunStack
	ordinary  map[string]store.RunStack
	trigger   v1.Trigger
	requester string
	warnings  []string
	claim     func(ctx context.Context, tx *store.Store) (bool, error)
	// variant is the plan variant requested for every stack of the plan.
	variant *v1.PlanVariant
	// unplanned lists the affected stacks no plan of the head commit planned.
	unplanned []string
	// pullFiles lists the files the pull request changes, read for a
	// refresh-only plan only.
	pullFiles []string
}

var errPlanClaimed = errors.New("runs: plan already started")

func (s *Service) startServerPlan(ctx context.Context, req serverPlan) (store.Run, string, error) {
	for attempt := 1; ; attempt++ {
		run, refusal, err := s.startServerPlanOnce(ctx, req)
		if !errors.Is(err, errPlanRaced) || attempt == serverPlanAttempts {
			return run, refusal, err
		}
	}
}

func (s *Service) startServerPlanOnce(ctx context.Context, req serverPlan) (store.Run, string, error) {
	busy, err := plansInFlight(ctx, s.st, req)
	if err != nil {
		return store.Run{}, "", err
	}
	locks, err := s.lockMap(ctx, req.repo.ID, req.pr)
	if err != nil {
		return store.Run{}, "", err
	}
	applied, err := deployedStacks(ctx, s.st, req.repo.ID, req.pr)
	if err != nil {
		return store.Run{}, "", err
	}
	g := s.withExternalDependents(ctx, req.repo, req.graph)
	in := graph.Input{ChangedPaths: req.changed, Config: repoConfig(req.repo), Requested: req.keys, Locks: locks, Applied: applied}
	resp, rerr := graph.Resolve(g, in)
	if refusal := planRefusal(resp, rerr, req); refusal != "" {
		return store.Run{}, refusal, nil
	}
	resp, refusal := withoutInFlight(g, in, resp, busy, req)
	if refusal != "" {
		return store.Run{}, refusal, nil
	}
	if refusal := variantRefusal(req, resp.Affected); refusal != "" {
		return store.Run{}, refusal, nil
	}
	if err := s.enforcePlanOutput(ctx, req.repo, resp.Affected); err != nil {
		return store.Run{}, "", err
	}
	var rows []store.RunStack
	for _, a := range resp.Affected {
		st, err := s.st.GetStackByKey(ctx, req.repo.ID, a.Key)
		if err != nil {
			return store.Run{}, "", storeErr(err, "stack %s", a.Key)
		}
		row := store.RunStack{StackID: st.ID, Wave: a.Wave, Status: v1.StackPending, Mode: v1.ModePlan,
			Reasons: a.Reasons, Via: a.Via, Environment: a.Environment, PlanOutput: a.PlanOutput, Variant: req.variant}
		if prior, ok := req.prior[a.Key]; ok {
			row.Reasons, row.Via, row.Environment = replannedReasons(prior.Reasons, a.Reasons), prior.Via, firstNonEmpty(prior.Environment, a.Environment)
		}
		rows = append(rows, row)
	}
	warnings := slices.Concat(req.warnings, resp.Warnings)
	var run store.Run
	err = s.st.InTx(ctx, func(tx *store.Store) error {
		if req.claim != nil {
			first, err := req.claim(ctx, tx)
			if err != nil {
				return err
			}
			if !first {
				return errPlanClaimed
			}
		}
		if err := stillFree(ctx, tx, req, resp.Affected); err != nil {
			return err
		}
		if err := variantStillAccepted(ctx, tx, req, resp.Affected); err != nil {
			return err
		}
		var err error
		run, err = tx.CreateRun(ctx, store.CreateRunParams{
			RepoID: req.repo.ID, SHA: req.sha, BaseSHA: req.baseSHA, PRNumber: req.pr,
			Trigger: req.trigger, Mode: v1.ModePlan, Status: v1.RunPending, RequestedBy: req.requester,
		})
		if err != nil {
			return err
		}
		if err := tx.UpsertRunStacks(ctx, run.ID, rows); err != nil {
			return err
		}
		return tx.SetRunGraph(ctx, run.ID, req.graphID, len(resp.Waves), warnings)
	})
	if errors.Is(err, errPlanClaimed) {
		return store.Run{}, "", nil
	}
	var refused removalRefused
	if errors.As(err, &refused) {
		return store.Run{}, string(refused), nil
	}
	if err != nil {
		return store.Run{}, "", storeErr(err, "plan run on %s", req.repo.FullName)
	}
	s.m.RunCreated(run.Repo, run.Trigger, run.Mode)
	s.m.RunStatusChanged(run.Repo, run.Status, run.Trigger, run.Mode)
	if err := s.dispatchWave(ctx, run.ID, 0); err != nil {
		return store.Run{}, "", err
	}
	return run, "", nil
}

func planRefusal(resp *v1.ResolveResponse, rerr error, req serverPlan) string {
	switch {
	case errors.Is(rerr, graph.ErrCycle):
		spelled := make([]string, len(resp.Cycles))
		for i, cyc := range resp.Cycles {
			spelled[i] = "`" + report.SpellCycle(cyc) + "`"
		}
		return "The graph has a dependency cycle: " + strings.Join(spelled, ", ") + "."
	case rerr != nil:
		return "The graph could not be resolved: " + rerr.Error() + "."
	case len(resp.Affected) == 0 && len(req.keys) > 0:
		named := make([]string, len(req.keys))
		for i, k := range req.keys {
			named[i] = "`" + k + "`"
		}
		return "None of " + strings.Join(named, ", ") + " is a stack of the graph for " + shortSHA(req.sha) + "."
	case len(resp.Affected) == 0:
		return "No stack is affected by this pull request, so there is nothing to plan."
	}
	return ""
}

func (s *Service) commandApply(ctx context.Context, repo store.Repo, c *gh.Client, pr int, cmd *command.Command, login, commit string) (commandOutcome, error) {
	cfg := repoConfig(repo)
	if cfg.Apply.Mode == v1.ApplyOnMerge {
		reason := "This repository applies on merge (`apply.mode: on_merge`), so the apply starts when the pull request is merged."
		s.comment(ctx, repo, pr, refusalText(cmd.String(), reason))
		return commandOutcome{reason: reason}, nil
	}
	breakGlass := cmd.Verb == command.BreakGlass
	if breakGlass {
		if refusal := breakGlassRefusal(cfg, cmd); refusal != "" {
			s.comment(ctx, repo, pr, refusalText(cmd.String(), refusal))
			return commandOutcome{reason: refusal}, nil
		}
	}
	if f, err := s.activeFreeze(ctx, s.st, repo.ID); err != nil || f != nil {
		return s.frozenOutcome(ctx, repo, pr, cmd.String(), f, err)
	}
	opts, err := s.reportOptions(ctx, s.st, repo, pr)
	if err != nil {
		return commandOutcome{}, err
	}
	res, err := s.gate(ctx, gateInput{repo: repo, client: c, pr: pr, requester: login, keys: cmd.Stacks, layers: layersAll, unapplied: true, breakGlass: breakGlass})
	if err != nil {
		return commandOutcome{}, err
	}
	if commit != "" && commit != res.pull.HeadSHA {
		reason := "It was given on " + shortSHA(commit) + ", but the head of the pull request is now " + shortSHA(res.pull.HeadSHA) + ". Review the head commit and ask for the apply again."
		s.comment(ctx, repo, pr, refusalText(cmd.String(), reason))
		return commandOutcome{reason: reason}, nil
	}
	if res.allApplied {
		reason := "Every stack planned at " + shortSHA(res.pull.HeadSHA) + " is already applied, so there is nothing to apply. Name a stack to apply it again."
		s.comment(ctx, repo, pr, refusalText(cmd.String(), reason))
		return commandOutcome{reason: reason}, nil
	}
	if nothingToApply(res) {
		reason := "No stack is affected by this pull request, so there is nothing to apply."
		s.comment(ctx, repo, pr, refusalText(cmd.String(), reason))
		return commandOutcome{reason: reason}, nil
	}
	if emptyPlansGate(res) {
		reason := "Every affected stack plans no changes at " + shortSHA(res.pull.HeadSHA) + ", so there is nothing to apply (`apply.skip_empty_plans`)."
		s.comment(ctx, repo, pr, refusalText(cmd.String(), reason))
		s.renderQuiet(ctx, res.view.runs[0].ID, renderOpts{})
		return commandOutcome{reason: reason}, nil
	}
	if len(res.failures) > 0 {
		s.comment(ctx, repo, pr, report.RefusalComment(cmd.String(), res.failures, opts))
		return commandOutcome{reason: gateSummary(res.failures)}, nil
	}
	req := applyRequest{
		repo: repo, pr: pr, sha: res.pull.HeadSHA, baseSHA: res.pull.BaseSHA, view: res.view,
		keys: res.keys, trigger: v1.TriggerComment, requester: login,
	}
	if len(res.overridden) > 0 {
		req.breakGlass = &v1.BreakGlass{Reason: cmd.Reason, Overridden: v1Failures(res.overridden)}
	}
	run, failures, err := s.startApply(ctx, req)
	var frozen *frozenError
	if errors.As(err, &frozen) {
		return s.frozenOutcome(ctx, repo, pr, cmd.String(), &frozen.freeze, nil)
	}
	if err != nil {
		return commandOutcome{}, err
	}
	if len(failures) > 0 {
		s.comment(ctx, repo, pr, report.RefusalComment(cmd.String(), failures, opts))
		return commandOutcome{reason: gateSummary(failures)}, nil
	}
	return commandOutcome{accepted: true, dispatched: true, runID: run.ID}, nil
}

func (s *Service) frozenOutcome(ctx context.Context, repo store.Repo, pr int, cmd string, f *store.Freeze, err error) (commandOutcome, error) {
	if err != nil {
		return commandOutcome{}, err
	}
	s.comment(ctx, repo, pr, report.FrozenRefusal(cmd, *reportFreeze(f), false))
	return commandOutcome{reason: "frozen"}, nil
}

func nothingToApply(res gateResult) bool {
	return len(res.view.runs) > 0 && len(res.keys) == 0 && len(res.view.unplanned()) == 0
}

func gateSummary(failures []report.GateFailure) string {
	parts := make([]string, len(failures))
	for i, f := range failures {
		parts[i] = fmt.Sprintf("layer %d: %s", f.Layer, f.Reason)
	}
	return strings.Join(parts, "; ")
}

type applyRequest struct {
	repo       store.Repo
	pr         int
	sha        string
	baseSHA    string
	view       planView
	keys       []string
	trigger    v1.Trigger
	requester  string
	breakGlass *v1.BreakGlass
}

func replansAt(view planView, g *v1.Graph, prior applyView, keys []string) map[string][]string {
	applied := prior.withStatus(v1.StackApplied)
	summaries := make(map[string]*v1.PlanSummary, len(keys)+len(applied))
	for _, key := range slices.Concat(keys, applied) {
		summaries[key] = view.stored[key].Summary
	}
	return replanAfter(g, keys, slices.Concat(applied, prior.withStatus(v1.StackNoop)), summaries)
}

func markReplans(req applyRequest, g *v1.Graph, prior applyView, rows []store.RunStack) {
	replan := replansAt(req.view, g, prior, req.keys)
	for i, key := range req.view.keys() {
		if !slices.Contains(req.keys, key) {
			continue
		}
		src := req.view.stored[key]
		rows[i].ReplanAfter = replan[key]
		if len(rows[i].ReplanAfter) == 0 && noopCandidate(src.Reasons, src.Summary, src.HasChanges, req.view.skipEmpty) {
			rows[i].Status = v1.StackNoop
		}
	}
}

func (s *Service) startApply(ctx context.Context, req applyRequest) (store.Run, []report.GateFailure, error) {
	graphID, ok := req.view.graphID()
	if !ok {
		return store.Run{}, []report.GateFailure{{Layer: report.LayerPlans, Reason: "the plans of the head commit have no graph"}}, nil
	}
	g, err := s.st.GetGraphByID(ctx, graphID)
	if err != nil {
		return store.Run{}, nil, storeErr(err, "graph %s", graphID)
	}
	cfg := repoConfig(req.repo)
	defaults, err := s.defaultStackConfigs(ctx, req.repo, req.view.keys())
	if err != nil {
		return store.Run{}, nil, err
	}
	waves := subsetWaves(g, req.view.keys(), req.keys)
	var (
		rows []store.RunStack
		last int
	)
	for _, key := range req.view.keys() {
		src := req.view.stored[key]
		env, err := applyEnvironment(cfg, defaults, src)
		if err != nil {
			return store.Run{}, nil, err
		}
		row := store.RunStack{
			StackID: src.StackID, Mode: v1.ModeApply, Status: v1.StackSkipped, Reasons: src.Reasons, Via: src.Via,
			Environment: env, PlanOutput: src.PlanOutput,
			Summary: src.Summary, Adds: src.Adds, Changes: src.Changes, Destroys: src.Destroys, Replaces: src.Replaces,
			HasChanges: src.HasChanges, PlanArtifact: src.PlanArtifact, PlanRunID: src.PlanRunID, SourceRunID: &src.RunID,
			Tool: src.Tool, ToolVersion: src.ToolVersion, NoRefresh: src.NoRefresh, Variant: src.Variant,
		}
		if slices.Contains(req.keys, key) {
			row.Wave = waves[key]
			last = max(last, row.Wave)
			row.Status = v1.StackPlanned
		}
		rows = append(rows, row)
	}
	var (
		run       store.Run
		conflicts []store.Lock
		running   store.Run
		order     []report.GateFailure
		frozenBy  *store.Freeze
	)
	preds := waitingPredecessors(g, req.view.keys(), req.keys)
	head := req.view.runs[0].SHA
	err = s.st.InTx(ctx, func(tx *store.Store) error {
		if err := tx.LockKey(ctx, fmt.Sprintf("apply:%d:%d", req.repo.ID, req.pr)); err != nil {
			return err
		}
		if err := tx.LockKey(ctx, planRunKey(req.repo.ID, head, req.pr, v1.ModePlan)); err != nil {
			return err
		}
		refusal, err := removalRefusedAt(ctx, tx, req.repo.ID, req.pr, head)
		if err != nil {
			return err
		}
		if refusal != "" {
			return removalRefused(refusal)
		}
		if err := tx.HoldFreezes(ctx); err != nil {
			return err
		}
		if frozenBy, err = s.activeFreeze(ctx, tx, req.repo.ID); err != nil {
			return err
		}
		if frozenBy != nil {
			return errFrozen
		}
		active, found, err := activeApply(ctx, tx, req.repo.ID, req.pr, s.now())
		if err != nil {
			return err
		}
		if found {
			running = active
			return errApplyRunning
		}
		prior, err := applyViewAt(ctx, tx, req.view, req.repo.ID, req.pr, req.sha)
		if err != nil {
			return err
		}
		if preds != nil {
			if err := prior.loadHistory(ctx, tx); err != nil {
				return err
			}
			stale, err := staleNoopKeys(ctx, tx, req.view, req.pr, unselectedPredecessors(preds))
			if err != nil {
				return err
			}
			if order = dependencyOrderFailures(g, req.view, prior, preds, stale, req.sha); len(order) > 0 {
				return errDependencyOrder
			}
		}
		markReplans(req, g, prior, rows)
		var locked []uuid.UUID
		for _, rs := range rows {
			if rs.Status == v1.StackPlanned {
				locked = append(locked, rs.StackID)
			}
		}
		params := store.CreateRunParams{
			RepoID: req.repo.ID, SHA: req.sha, BaseSHA: req.baseSHA, PRNumber: req.pr,
			Trigger: req.trigger, Mode: v1.ModeApply, Status: v1.RunPending, RequestedBy: req.requester,
			BreakGlass: req.breakGlass,
		}
		run, err = tx.CreateRun(ctx, params)
		if err != nil {
			return err
		}
		if err := auditBreakGlass(ctx, tx, req, run); err != nil {
			return err
		}
		reason := fmt.Sprintf("apply of #%d by %s", req.pr, req.requester)
		if conflicts, err = tx.TryLockStacks(ctx, locked, run.ID, req.pr, reason); err != nil {
			return err
		}
		if len(conflicts) > 0 {
			return errLockConflict
		}
		if err := tx.UpsertRunStacks(ctx, run.ID, rows); err != nil {
			return err
		}
		return tx.SetRunGraph(ctx, run.ID, graphID, last+1, nil)
	})
	if errors.Is(err, errFrozen) {
		return store.Run{}, nil, &frozenError{freeze: *frozenBy}
	}
	if errors.Is(err, errApplyRunning) {
		reason := fmt.Sprintf("apply run %s of this pull request is still %s; wait for it to finish before applying again", running.ID, running.Status)
		if running.Status == v1.RunCancelled {
			reason = fmt.Sprintf("apply run %s of this pull request was cancelled, but stacks it started are still applying; wait for them to finish before applying again", running.ID)
		}
		return store.Run{}, []report.GateFailure{{Layer: report.LayerLocks, Reason: reason}}, nil
	}
	if errors.Is(err, errDependencyOrder) {
		return store.Run{}, order, nil
	}
	var refused removalRefused
	if errors.As(err, &refused) {
		return store.Run{}, []report.GateFailure{{Layer: report.LayerPlans, Stacks: req.keys, Reason: string(refused)}}, nil
	}
	if errors.Is(err, errLockConflict) {
		failures := make([]report.GateFailure, 0, len(conflicts))
		for _, l := range conflicts {
			holder := "a manual run"
			if l.PRNumber > 0 {
				holder = fmt.Sprintf("#%d", l.PRNumber)
			}
			failures = append(failures, report.GateFailure{Layer: report.LayerLocks, Stacks: []string{l.StackKey},
				Reason: "locked by " + holder + " while this apply was starting; release it there with `stackorder unlock`"})
		}
		return store.Run{}, failures, nil
	}
	if err != nil {
		return store.Run{}, nil, storeErr(err, "apply run on %s", req.repo.FullName)
	}
	s.m.RunCreated(run.Repo, run.Trigger, run.Mode)
	s.m.RunStatusChanged(run.Repo, run.Status, run.Trigger, run.Mode)
	s.refreshLocksGauge(ctx)
	if req.breakGlass != nil {
		s.m.BreakGlassApplied(req.repo.FullName)
	}
	if err := s.dispatchWave(ctx, run.ID, 0); err != nil {
		return store.Run{}, nil, err
	}
	return run, nil, nil
}

var (
	errApplyRunning    = errors.New("runs: an apply of the pull request is running")
	errDependencyOrder = errors.New("runs: an affected stack the apply depends on is not applied")
)

func activeApply(ctx context.Context, db *store.Store, repoID int64, pr int, now time.Time) (store.Run, bool, error) {
	if pr <= 0 {
		return store.Run{}, false, nil
	}
	runs, _, err := db.ListRuns(ctx, store.RunFilter{RepoID: repoID, PRNumber: pr, Mode: v1.ModeApply, Limit: 20})
	if err != nil {
		return store.Run{}, false, err
	}
	for _, r := range runs {
		switch {
		case r.Status == v1.RunApplying, r.Status == v1.RunPlanned:
			return r, true, nil
		case r.Status == v1.RunCancelled && r.CancelSettledAt == nil:
			rows, err := db.GetRunStacks(ctx, r.ID)
			if err != nil {
				return store.Run{}, false, err
			}
			if len(runningKeys(r, rows)) > 0 {
				return r, true, nil
			}
		case r.Status == v1.RunPending && now.Sub(r.CreatedAt) < unboundGrace:
			return r, true, nil
		}
	}
	return store.Run{}, false, nil
}

func applyEnvironment(cfg *v1.RepoConfig, defaults map[string]*v1.StackConfig, src store.RunStack) (string, error) {
	eff, err := defaultEffective(cfg, defaults, src.Key, src.Path)
	if err != nil {
		return "", fmt.Errorf("runs: environment of %s: %w", src.Key, err)
	}
	return eff.Environment, nil
}

func (s *Service) commandUnlock(ctx context.Context, repo store.Repo, pr int, cmd *command.Command, login string) (commandOutcome, error) {
	held, err := s.pullLocks(ctx, repo.ID, pr, cmd.Stacks)
	if err != nil {
		return commandOutcome{}, err
	}
	var refused []report.GateFailure
	if len(held) > 0 {
		keys := make([]string, len(held))
		for i, l := range held {
			keys[i] = l.StackKey
		}
		if refused, err = s.authorizeUnlock(ctx, repo, login, keys); err != nil {
			return commandOutcome{}, err
		}
	}
	denied := map[string]bool{}
	for _, f := range refused {
		for _, key := range f.Stacks {
			denied[key] = true
		}
	}
	var (
		released []store.Lock
		plan     uuid.UUID
	)
	err = s.st.InTx(ctx, func(tx *store.Store) error {
		for _, l := range held {
			if denied[l.StackKey] {
				continue
			}
			got, err := tx.ReleaseLockOfPR(ctx, l.StackID, pr)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return storeErr(err, "release lock of %s", l.StackKey)
			}
			released = append(released, got)
		}
		if len(released) == 0 {
			return nil
		}
		var err error
		plan, err = markPlanRenderDue(ctx, tx, repo.ID, pr)
		return err
	})
	if err != nil {
		return commandOutcome{}, err
	}
	for _, l := range released {
		s.audit(ctx, login, "unlock", v1.QualifiedStackKey(repo.FullName, l.StackKey), map[string]any{
			"repo": repo.FullName, "stack": l.StackKey, "stack_id": l.StackID.String(), "pr": l.PRNumber,
			"run_id": l.RunID.String(), "via": "comment",
		})
	}
	s.refreshLocksGauge(ctx)
	s.comment(ctx, repo, pr, report.UnlockReplyComment(lockInfos(released), refused, login))
	if plan != uuid.Nil {
		s.renderQuiet(ctx, plan, renderOpts{})
	}
	if len(refused) > 0 {
		return commandOutcome{reason: unlockSummary(refused)}, nil
	}
	return commandOutcome{accepted: true}, nil
}

func (s *Service) pullLocks(ctx context.Context, repoID int64, pr int, keys []string) ([]store.Lock, error) {
	if pr <= 0 {
		return nil, nil
	}
	locks, err := s.st.ListLocks(ctx, repoID)
	if err != nil {
		return nil, storeErr(err, "locks of #%d", pr)
	}
	var out []store.Lock
	for _, l := range locks {
		if l.PRNumber == pr && (len(keys) == 0 || slices.Contains(keys, l.StackKey)) {
			out = append(out, l)
		}
	}
	return out, nil
}

func unlockSummary(refused []report.GateFailure) string {
	parts := make([]string, len(refused))
	for i, f := range refused {
		parts[i] = "kept " + strings.Join(f.Stacks, ", ") + ": " + f.Reason
	}
	return strings.Join(parts, "; ")
}

func variantRefusal(req serverPlan, affected []v1.AffectedStack) string {
	switch {
	case !req.variant.Active():
		return ""
	case len(req.variant.Replace) > 0 && len(affected) != 1:
		keys := make([]string, len(affected))
		for i, a := range affected {
			keys[i] = "`" + a.Key + "`"
		}
		return "`--replace` needs exactly one stack, since resource addresses are relative to a stack, but the plan covers " + strings.Join(keys, ", ") + "; name one instance as `<path>:<instance>`."
	case !req.variant.RefreshOnly:
		return ""
	}
	keys := make([]string, len(affected))
	for i, a := range affected {
		keys[i] = a.Key
	}
	changed := affectedByPull(req.graph, repoConfig(req.repo), req.pullFiles, keys)
	var unplanned, unplannedKeys, changing []string
	for _, a := range affected {
		prior, ordinary := req.ordinary[a.Key]
		byPull := slices.Contains(changed, a.Key)
		switch {
		case slices.Contains(req.unplanned, a.Key) || byPull && !ordinary:
			unplanned, unplannedKeys = append(unplanned, "`"+a.Key+"`"), append(unplannedKeys, a.Key)
		case ordinary && (byPull || slices.ContainsFunc(prior.Reasons, func(r v1.Reason) bool { return r != v1.ReasonRequested })) && planProposesChanges(prior):
			changing = append(changing, "`"+a.Key+"`")
		}
	}
	if len(unplanned) > 0 {
		return "This pull request affects " + strings.Join(unplanned, ", ") + ", which has no plan of " + shortSHA(req.sha) + " yet, so a refresh-only plan could leave its changes unapplied. " +
			"Comment `" + command.Command{Verb: command.Plan, Stacks: unplannedKeys}.String() + "` first; a refresh-only plan is accepted once the stack's plan has no changes."
	}
	if len(changing) > 0 {
		return "The current plan of " + strings.Join(changing, ", ") + " at " + shortSHA(req.sha) + " proposes resource changes that this pull request makes, and one apply never mixes them with a refresh-only plan. " +
			"Apply them first and comment `stackorder plan` again, or split the pull request and accept the drift in a pull request of its own."
	}
	return ""
}

func variantStillAccepted(ctx context.Context, tx *store.Store, req serverPlan, affected []v1.AffectedStack) error {
	if !req.holdsInFlight() || req.variant == nil || !req.variant.RefreshOnly {
		return nil
	}
	view, err := planViewAt(ctx, tx, req.repo.ID, req.pr, req.sha)
	if err != nil {
		return err
	}
	req.prior, req.ordinary, req.unplanned = view.stored, view.ordinary, view.unplanned()
	if refusal := variantRefusal(req, affected); refusal != "" {
		return removalRefused(refusal)
	}
	return nil
}

// planProposesChanges reports whether a plan row proposes changes, or failed to say.
func planProposesChanges(rs store.RunStack) bool {
	return rs.Status != v1.StackPlanned || rs.HasChanges || rs.Summary == nil || !rs.Summary.Empty()
}

func helpOffer(cfg *v1.RepoConfig) command.Offer {
	return command.Offer{OnMerge: cfg.Apply.Mode == v1.ApplyOnMerge, BreakGlass: cfg.Apply.BreakGlass != nil, Waive: len(cfg.Apply.CheckOwners) > 0}
}
