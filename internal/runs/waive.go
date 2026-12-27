package runs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/command"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

const maxWaiverReason = 500

type waiveTarget struct {
	key    string
	row    store.RunStack
	check  v1.Check
	waived bool
}

func (s *Service) commandWaive(ctx context.Context, repo store.Repo, c *gh.Client, pr int, cmd *command.Command, login, commit string) (commandOutcome, error) {
	refuse := func(reason string) (commandOutcome, error) {
		s.comment(ctx, repo, pr, refusalText(cmd.String(), reason))
		return commandOutcome{reason: reason}, nil
	}
	teams := repoConfig(repo).Apply.CheckOwners[cmd.Check]
	if len(teams) == 0 {
		return refuse("This repository's default-branch `stackorder.yaml` names no owners of the `" + cmd.Check + "` check in `apply.check_owners`, so nobody can waive it.")
	}
	switch n := utf8.RuneCountInString(cmd.Reason); {
	case n == 0:
		return refuse("A waiver needs a reason: write it after `--` or on the lines below `" + cmd.String() + "`, in the same comment.")
	case n > maxWaiverReason:
		return refuse(fmt.Sprintf("The reason is %d characters long; keep it to %d.", n, maxWaiverReason))
	}
	pull, err := c.GetPull(ctx, repo.FullName, pr)
	if err != nil {
		return commandOutcome{}, fmt.Errorf("runs: pull request %s#%d: %w", repo.FullName, pr, err)
	}
	switch {
	case pull.Merged || pull.MergedAt != nil:
		return refuse("The pull request is already merged, so a waiver would change nothing.")
	case pull.State != gh.IssueOpen:
		return refuse("The pull request is closed; reopen it before waiving a check.")
	case strings.EqualFold(login, pull.User.Login):
		return refuse(login + " opened this pull request, and nobody may waive a check on their own pull request.")
	case commit != "" && commit != pull.HeadSHA:
		return refuse("It was given on " + shortSHA(commit) + ", but the head of the pull request is now " + shortSHA(pull.HeadSHA) + ". Review the head commit and waive the check again.")
	}
	owner, _, _ := strings.Cut(repo.FullName, "/")
	member, err := s.inAnyTeam(ctx, c, owner, teams, login)
	if err != nil {
		var apiErr *gh.APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusForbidden && !apiErr.RateLimited() {
			return refuse(membershipRefusal(apiErr, "apply.check_owners") + ".")
		}
		return commandOutcome{}, err
	}
	if !member {
		return refuse(fmt.Sprintf("%s is not an active member of %s, which `apply.check_owners` names as the owners of the `%s` check.",
			login, teamNames(owner, teams), cmd.Check))
	}
	view, err := planViewAt(ctx, s.st, repo.ID, pr, pull.HeadSHA)
	if err != nil {
		return commandOutcome{}, err
	}
	targets, refusal := waiveTargets(view, cmd, pull.HeadSHA)
	if refusal != "" {
		return refuse(refusal)
	}
	var res report.WaiveResult
	var failure error
	rendered := map[uuid.UUID][]uuid.UUID{}
	for _, t := range targets {
		if !t.waived {
			err := s.waiveTarget(ctx, repo, pr, pull.HeadSHA, login, cmd, t)
			if errors.Is(err, store.ErrConflict) {
				var meanwhile bool
				if meanwhile, err = s.waivedMeanwhile(ctx, t, cmd.Check); err != nil {
					s.log.WarnContext(ctx, "read a waived check", "repo", repo.FullName, "pr", pr, "stack", t.key, "check", cmd.Check, "error", err)
					res.Unconfirmed = append(res.Unconfirmed, t.key)
					continue
				}
				if !meanwhile {
					res.Changed = append(res.Changed, t.key)
					continue
				}
				t.waived = true
			}
			if err != nil {
				err = storeErr(err, "waive %s on %s", cmd.Check, t.key)
				s.log.ErrorContext(ctx, "waive check", "repo", repo.FullName, "pr", pr, "stack", t.key, "check", cmd.Check, "error", err)
				res.Failed = append(res.Failed, t.key)
				if failure == nil {
					failure = err
				}
				continue
			}
		}
		if t.waived {
			res.Already = append(res.Already, t.key)
		} else {
			res.Waived = append(res.Waived, t.key)
		}
		rendered[t.row.RunID] = append(rendered[t.row.RunID], t.row.StackID)
		if !s.showWaiver(ctx, view, repo, t, cmd.Check) {
			res.Unshown = append(res.Unshown, t.key)
		}
	}
	if failure != nil && len(res.Waived)+len(res.Already)+len(res.Changed)+len(res.Unconfirmed) == 0 {
		return commandOutcome{}, failure
	}
	renderCtx, cancelRender := context.WithTimeout(context.WithoutCancel(ctx), renderSettleTimeout)
	for _, r := range view.runs {
		if ids, ok := rendered[r.ID]; ok {
			s.renderQuiet(renderCtx, r.ID, renderOpts{stacks: ids})
		}
	}
	cancelRender()
	replyCtx, cancelReply := context.WithTimeout(context.WithoutCancel(ctx), renderSettleTimeout)
	defer cancelReply()
	s.comment(replyCtx, repo, pr, report.WaiveReply(cmd.Check, shortSHA(pull.HeadSHA), login, res))
	switch {
	case len(res.Waived) > 0:
		return commandOutcome{accepted: true}, nil
	case len(res.Failed) > 0:
		return commandOutcome{reason: "the waivers could not be recorded: " + strings.Join(res.Failed, ", ")}, nil
	case len(res.Unconfirmed) > 0:
		return commandOutcome{reason: "the waivers could not be confirmed: " + strings.Join(res.Unconfirmed, ", ")}, nil
	case len(res.Changed) > 0:
		return commandOutcome{reason: "the verdicts changed while they were waived: " + strings.Join(res.Changed, ", ")}, nil
	}
	return commandOutcome{accepted: true}, nil
}

func (s *Service) waiveTarget(ctx context.Context, repo store.Repo, pr int, sha, login string, cmd *command.Command, t waiveTarget) error {
	return s.st.InTx(ctx, func(tx *store.Store) error {
		if _, err := tx.WaiveCheck(ctx, store.CheckWaiver{RunID: t.row.RunID, StackID: t.row.StackID, Name: cmd.Check,
			WaivedBy: login, Reason: cmd.Reason, VerdictAt: t.check.UpdatedAt}); err != nil {
			return err
		}
		_, err := tx.RecordAudit(ctx, store.AuditEntry{Actor: login, Action: "waive_check", Target: v1.QualifiedStackKey(repo.FullName, t.key), Details: map[string]any{
			"repo": repo.FullName, "pr": pr, "sha": sha, "stack": t.key, "stack_id": t.row.StackID.String(),
			"run_id": t.row.RunID.String(), "check": cmd.Check, "reason": cmd.Reason, "summary": t.check.Summary,
		}})
		return err
	})
}

func (s *Service) waivedMeanwhile(ctx context.Context, t waiveTarget, check string) (bool, error) {
	c, err := s.st.GetCheck(ctx, t.row.RunID, t.row.StackID, check)
	if err != nil {
		return false, storeErr(err, "read %s on %s", check, t.key)
	}
	return c.Waived() && c.UpdatedAt.Equal(t.check.UpdatedAt), nil
}

func (s *Service) showWaiver(ctx context.Context, view planView, repo store.Repo, t waiveTarget, check string) bool {
	run, ok := viewRun(view, t.row.RunID)
	return !ok || s.renderPolicyCheck(ctx, run, repo, t.row.StackID, check) == nil
}

func waiveTargets(view planView, cmd *command.Command, head string) (targets []waiveTarget, refusal string) {
	at := "the plan of the head commit " + shortSHA(head)
	if len(view.runs) == 0 {
		return nil, "No plan exists for the head commit " + shortSHA(head) + ", so it has no verdict to waive; push a commit or comment `stackorder plan`."
	}
	keys := cmd.Stacks
	if len(keys) == 0 {
		keys = view.keys()
	}
	var missing []string
	for _, key := range keys {
		rs, ok := view.row(key)
		i := slices.IndexFunc(rs.Checks, func(c v1.Check) bool { return c.Name == cmd.Check && c.Status == v1.CheckFail })
		switch {
		case !ok || i < 0:
			missing = append(missing, "`"+key+"`")
		default:
			targets = append(targets, waiveTarget{key: key, row: view.stored[key], check: rs.Checks[i], waived: rs.Checks[i].Waiver != nil})
		}
	}
	switch {
	case len(cmd.Stacks) > 0 && len(missing) > 0:
		return nil, strings.Join(missing, ", ") + " has no failed `" + cmd.Check + "` verdict in " + at + ", so there is nothing to waive."
	case len(targets) == 0:
		return nil, "No stack has a failed `" + cmd.Check + "` verdict in " + at + ", so there is nothing to waive."
	}
	return targets, ""
}

func viewRun(view planView, id uuid.UUID) (store.Run, bool) {
	for _, r := range view.runs {
		if r.ID == id {
			return r, true
		}
	}
	return store.Run{}, false
}
