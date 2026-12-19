package runs

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/command"
	"github.com/stackorder/stackorder/internal/config"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/store"
)

// DispatchWave dispatches stackorder-run.yml for one wave of a run: once
// per environment for an apply, chunked to apply.max_parallel stacks per
// dispatch, and once under the default environment for every pending stack
// of a plan or drift run, which only has wave 0. Calling it again for a
// wave already dispatched, for a wave behind the run, or before the wave
// before it finished cleanly does nothing. A wave with nothing to dispatch
// advances the run at once.
func (s *Service) DispatchWave(ctx context.Context, runID string, wave int) error {
	id, err := parseRunID(runID)
	if err != nil {
		return err
	}
	return s.dispatchWave(ctx, id, wave)
}

func (s *Service) dispatchWave(ctx context.Context, id uuid.UUID, wave int) error {
	run, err := s.st.GetRun(ctx, id)
	if err != nil {
		return storeErr(err, "run %s", id)
	}
	if run.Status.Terminal() || wave < 0 {
		return nil
	}
	rows, err := s.st.GetRunStacks(ctx, id)
	if err != nil {
		return storeErr(err, "stacks of run %s", id)
	}
	if run.Mode != v1.ModeApply {
		if wave != 0 {
			return nil
		}
		return s.dispatchStacks(ctx, run, 0, pendingPlans(rows))
	}
	if wave < run.CurrentWave {
		return nil
	}
	if stoppedByClose(run) {
		return s.advance(ctx, id)
	}
	if wave > run.CurrentWave {
		for w := run.CurrentWave; w < wave; w++ {
			if !waveDone(rows, w) {
				return nil
			}
		}
		if applyBroken(rows) {
			return nil
		}
	}
	if stopped, err := s.closedBeforeWave(ctx, run, rows, wave); err != nil || stopped {
		return err
	}
	if wave > run.CurrentWave {
		err := s.st.InTx(ctx, func(tx *store.Store) error {
			if err := tx.LockKey(ctx, dispatchKey(id)); err != nil {
				return err
			}
			current, err := tx.GetRun(ctx, id)
			if err != nil {
				return storeErr(err, "run %s", id)
			}
			if stoppedByClose(current) {
				return errStoppedAlready
			}
			if _, err := tx.AdvanceRunWave(ctx, id, wave); err != nil {
				return storeErr(err, "advance run %s to wave %d", id, wave)
			}
			return nil
		})
		if errors.Is(err, errStoppedAlready) {
			return s.advance(ctx, id)
		}
		if err != nil {
			return err
		}
		run.CurrentWave = wave
	}
	var targets []store.RunStack
	for _, rs := range rows {
		if rs.Wave == wave && rs.Status == v1.StackPlanned {
			targets = append(targets, rs)
		}
	}
	return s.dispatchStacks(ctx, run, wave, targets)
}

func pendingPlans(rows []store.RunStack) []store.RunStack {
	var out []store.RunStack
	for _, rs := range rows {
		if rs.Status == v1.StackPending {
			out = append(out, rs)
		}
	}
	return out
}

func (s *Service) dispatchStacks(ctx context.Context, run store.Run, wave int, targets []store.RunStack) error {
	started := v1.RunApplying
	if run.Mode != v1.ModeApply {
		started = v1.RunPlanning
	}
	if len(targets) == 0 {
		if run.Mode == v1.ModeApply {
			if _, err := s.transition(ctx, run, started, v1.RunPending, v1.RunPlanned); err != nil {
				return err
			}
		}
		if err := s.advance(ctx, run.ID); err != nil {
			return err
		}
		s.renderQuiet(ctx, run.ID, renderOpts{})
		return nil
	}
	moved, err := s.transition(ctx, run, started, v1.RunPending, v1.RunPlanned)
	if err != nil {
		return err
	}
	if !moved {
		current, err := s.st.GetRun(ctx, run.ID)
		if err != nil {
			return storeErr(err, "run %s", run.ID)
		}
		if current.Status.Terminal() {
			return nil
		}
	}
	repo, err := s.st.GetRepo(ctx, run.RepoID)
	if err != nil {
		return storeErr(err, "repository of run %s", run.ID)
	}
	nodes, err := s.graphNodes(ctx, run)
	if err != nil {
		return err
	}
	cfg := repoConfig(repo)
	type pendingSend struct {
		d    store.Dispatch
		rows []store.RunStack
	}
	var pending []pendingSend
	err = s.st.InTx(ctx, func(tx *store.Store) error {
		if run.Mode == v1.ModeApply {
			if err := tx.LockKey(ctx, dispatchKey(run.ID)); err != nil {
				return err
			}
			current, err := tx.GetRun(ctx, run.ID)
			if err != nil {
				return storeErr(err, "run %s", run.ID)
			}
			if stoppedByClose(current) {
				return errStoppedAlready
			}
		}
		for _, g := range dispatchGroups(run.Mode, targets, cfg.Apply.MaxParallel) {
			d, created, err := tx.CreateDispatchChunk(ctx, run.ID, wave, g.env, run.Mode, g.chunk)
			if err != nil {
				return storeErr(err, "record dispatch of run %s", run.ID)
			}
			if !created {
				continue
			}
			for _, rs := range g.rows {
				if _, err := tx.UpdateRunStack(ctx, run.ID, rs.StackID, store.RunStackPatch{DispatchID: &d.ID}); err != nil {
					return storeErr(err, "record dispatch of %s", rs.Key)
				}
			}
			pending = append(pending, pendingSend{d: d, rows: g.rows})
		}
		return nil
	})
	if errors.Is(err, errStoppedAlready) {
		return s.advance(ctx, run.ID)
	}
	if err != nil {
		return err
	}
	var sent []uuid.UUID
	var sendErr error
	for _, p := range pending {
		if run.Mode == v1.ModeDrift {
			if p.rows, err = s.skipLockedDrift(ctx, repo, run, p.d, p.rows); err != nil {
				sendErr = cmp.Or(sendErr, err)
				continue
			}
			if len(p.rows) == 0 {
				continue
			}
		}
		if err := s.send(ctx, repo, run, p.d, p.rows, nodes, cfg); err != nil {
			if permanentGitHubError(err) {
				return s.failDispatch(ctx, repo, run, &p.d, err)
			}
			sendErr = cmp.Or(sendErr, err)
			continue
		}
		for _, rs := range p.rows {
			sent = append(sent, rs.StackID)
		}
	}
	s.renderQuiet(ctx, run.ID, renderOpts{stacks: sent, allStacks: wave == 0})
	return sendErr
}

type dispatchGroup struct {
	env   string
	chunk int
	rows  []store.RunStack
}

func dispatchGroups(mode v1.RunMode, rows []store.RunStack, maxParallel int) []dispatchGroup {
	sorted := slices.Clone(rows)
	slices.SortFunc(sorted, func(a, b store.RunStack) int { return strings.Compare(a.Key, b.Key) })
	if mode != v1.ModeApply {
		return []dispatchGroup{{env: v1.DefaultEnvironment, rows: sorted}}
	}
	byEnv := map[string][]store.RunStack{}
	for _, rs := range sorted {
		env := firstNonEmpty(rs.Environment, v1.DefaultEnvironment)
		byEnv[env] = append(byEnv[env], rs)
	}
	envs := make([]string, 0, len(byEnv))
	for env := range byEnv {
		envs = append(envs, env)
	}
	slices.Sort(envs)
	var out []dispatchGroup
	for _, env := range envs {
		for i, part := range chunk(byEnv[env], maxParallel) {
			out = append(out, dispatchGroup{env: env, chunk: i, rows: part})
		}
	}
	return out
}

func (s *Service) graphNodes(ctx context.Context, run store.Run) (map[string]v1.Stack, error) {
	out := map[string]v1.Stack{}
	if run.GraphID == nil {
		return out, nil
	}
	g, err := s.st.GetGraphByID(ctx, *run.GraphID)
	if err != nil {
		return nil, storeErr(err, "graph of run %s", run.ID)
	}
	for _, st := range g.Stacks {
		out[st.Key] = st
	}
	return out, nil
}

func matrixEntries(run store.Run, rows []store.RunStack, nodes map[string]v1.Stack, cfg *v1.RepoConfig) []v1.MatrixEntry {
	out := make([]v1.MatrixEntry, 0, len(rows))
	for _, rs := range rows {
		node := nodes[rs.Key]
		sc := node.Config
		if sc == nil {
			sc = &v1.StackConfig{}
		}
		path, instance := rs.Path, rs.Instance()
		if path == "" {
			path = strings.TrimSuffix(rs.Key, ":"+instance)
		}
		env := v1.DefaultEnvironment
		if run.Mode == v1.ModeApply {
			env = firstNonEmpty(rs.Environment, v1.DefaultEnvironment)
		}
		e := v1.MatrixEntry{
			Stack:       path,
			Key:         rs.Key,
			Instance:    instance,
			Workspace:   rs.Workspace,
			Environment: env,
			Wave:        rs.Wave,
			Tool:        v1.Tool(firstNonEmpty(string(node.Tool), string(sc.Tool), string(cfg.Tool))),
			ToolVersion: firstNonEmpty(node.ToolVersion, sc.ToolVersion, cfg.ToolVersion),
			PlanOutput:  firstNonEmpty(rs.PlanOutput, node.PlanOutput, resolvedPlanOutput(cfg, path, node.Config, instance)),
			SHA:         run.SHA,
		}
		if run.Mode == v1.ModeApply {
			e.PlanRunID, e.Artifact = rs.PlanRunID, rs.PlanArtifact
		}
		out = append(out, e)
	}
	return out
}

func resolvedPlanOutput(cfg *v1.RepoConfig, path string, sc *v1.StackConfig, instance string) string {
	eff, err := config.Resolve(cfg, path, sc, instance)
	if err != nil {
		return string(v1.PlanOutputSummary)
	}
	return string(eff.PlanOutput)
}

func (s *Service) send(ctx context.Context, repo store.Repo, run store.Run, d store.Dispatch, rows []store.RunStack, nodes map[string]v1.Stack, cfg *v1.RepoConfig) error {
	entries, err := json.Marshal(matrixEntries(run, rows, nodes, cfg))
	if err != nil {
		return fmt.Errorf("runs: encode stacks of run %s: %w", run.ID, err)
	}
	c, err := s.client(ctx, repo)
	if err != nil {
		return err
	}
	inputs := map[string]string{
		"run_id": run.ID.String(),
		"mode":   string(run.Mode),
		"wave":   strconv.Itoa(d.Wave),
		"sha":    run.SHA,
		"stacks": string(entries),
	}
	err = c.DispatchWorkflow(ctx, repo.FullName, s.cfg.WorkflowFile, repo.DefaultBranch, inputs)
	s.m.Dispatched(run.Mode, err == nil)
	if err != nil {
		return fmt.Errorf("runs: dispatch %s wave %d of run %s: %w", run.Mode, d.Wave, run.ID, err)
	}
	if _, err := s.st.MarkDispatchSent(ctx, d.ID); err != nil {
		return storeErr(err, "mark dispatch %s sent", d.ID)
	}
	return nil
}

func (s *Service) resend(ctx context.Context, d store.Dispatch) error {
	run, err := s.st.GetRun(ctx, d.RunID)
	if err != nil {
		return storeErr(err, "run %s", d.RunID)
	}
	if run.Status.Terminal() || stoppedByClose(run) {
		return nil
	}
	repo, err := s.st.GetRepo(ctx, run.RepoID)
	if err != nil {
		return storeErr(err, "repository of run %s", run.ID)
	}
	rows, err := s.st.GetRunStacks(ctx, run.ID)
	if err != nil {
		return storeErr(err, "stacks of run %s", run.ID)
	}
	var carried []store.RunStack
	for _, rs := range rows {
		if rs.DispatchID != nil && *rs.DispatchID == d.ID {
			carried = append(carried, rs)
		}
	}
	if len(carried) == 0 {
		return nil
	}
	if stopped, err := s.stopIfClosed(ctx, repo, run, ""); err != nil || stopped {
		return err
	}
	if run.Mode == v1.ModeDrift {
		if carried, err = s.skipLockedDrift(ctx, repo, run, d, carried); err != nil || len(carried) == 0 {
			return err
		}
	}
	nodes, err := s.graphNodes(ctx, run)
	if err != nil {
		return err
	}
	if err := s.send(ctx, repo, run, d, carried, nodes, repoConfig(repo)); err != nil {
		if permanentGitHubError(err) {
			return s.failDispatch(ctx, repo, run, nil, err)
		}
		return err
	}
	return nil
}

func (s *Service) dropArchivedDispatch(ctx context.Context, repo store.Repo, d store.Dispatch) error {
	var run store.Run
	var changed []store.RunStack
	dropped := false
	err := s.st.InTx(ctx, func(tx *store.Store) error {
		if err := tx.LockKey(ctx, fmt.Sprintf("repo-archival:%d", repo.ID)); err != nil {
			return err
		}
		current, err := tx.GetRepo(ctx, repo.ID)
		if err != nil {
			return storeErr(err, "repository %s", repo.FullName)
		}
		if !current.Archived {
			return nil
		}
		_, err = tx.AbandonUnsentDispatch(ctx, d.ID, "archived")
		if errors.Is(err, store.ErrConflict) {
			return nil
		}
		if err != nil {
			return storeErr(err, "complete dispatch %s", d.ID)
		}
		run, changed, err = markCarriedUnknown(ctx, tx, d)
		dropped = err == nil
		return err
	})
	if err != nil || !dropped {
		return err
	}
	s.log.InfoContext(ctx, "drop unsent dispatch of archived repository", "repo", repo.FullName, "run_id", d.RunID, "wave", d.Wave)
	for range changed {
		s.m.StackFinished(run.Mode, v1.StackUnknown, 0)
	}
	return s.settleUnknown(ctx, run, changed, "workflow run not found: "+repo.FullName+" was archived before the failed dispatch could be sent again")
}

func dispatchWarning(workflow string, err error) string {
	return fmt.Sprintf("workflow dispatch failed: %v; check that .github/workflows/%s exists on the default branch and declares the inputs run_id, mode, wave, sha and stacks", err, workflow)
}

// failDispatch takes refused only for a first send, since GitHub may have accepted an earlier send of a resent dispatch.
func (s *Service) failDispatch(ctx context.Context, repo store.Repo, run store.Run, refused *store.Dispatch, cause error) error {
	s.log.WarnContext(ctx, "dispatch refused by github", "run_id", run.ID, "error", cause)
	warning := dispatchWarning(s.cfg.WorkflowFile, cause)
	stopped, moved := false, false
	err := s.st.InTx(ctx, func(tx *store.Store) error {
		if run.Mode == v1.ModeApply {
			if err := tx.LockKey(ctx, dispatchKey(run.ID)); err != nil {
				return err
			}
			current, err := tx.GetRun(ctx, run.ID)
			if err != nil {
				return storeErr(err, "run %s", run.ID)
			}
			stopped = stoppedByClose(current)
		}
		if err := tx.AddRunWarning(ctx, run.ID, warning); err != nil {
			return storeErr(err, "record warning on run %s", run.ID)
		}
		if stopped {
			return nil
		}
		_, err := tx.UpdateRunStatus(ctx, run.ID, v1.RunFailed, nonTerminalRunStatuses...)
		switch {
		case errors.Is(err, store.ErrConflict):
			return nil
		case err != nil:
			return storeErr(err, "move run %s to %s", run.ID, v1.RunFailed)
		}
		moved = true
		return nil
	})
	if err != nil {
		return err
	}
	if stopped && refused != nil {
		abandoned, err := s.abandonStopped(ctx, repo, *refused)
		if err != nil || abandoned {
			return err
		}
	}
	if stopped {
		return s.settleStopped(ctx, run.ID)
	}
	if moved {
		s.m.RunStatusChanged(v1.RunFailed, run.Trigger, run.Mode)
		s.onFinished(ctx, repo, run, v1.RunFailed)
		if run.PRNumber > 0 {
			var apiErr *gh.APIError
			reason := cause.Error()
			if errors.As(cause, &apiErr) {
				reason = apiErr.Error()
			}
			body := "**Stackorder could not start the " + string(run.Mode) + ".** GitHub refused to dispatch `.github/workflows/" +
				s.cfg.WorkflowFile + "` on `" + repo.DefaultBranch + "`: " + reason + "\n\n" +
				"Check that the workflow exists on the default branch and declares the inputs `run_id`, `mode`, `wave`, `sha` and `stacks`, then comment `" + s.retryCommand(ctx, run) + "` again.\n"
			s.comment(ctx, repo, run.PRNumber, body)
		}
	}
	s.renderQuiet(ctx, run.ID, renderOpts{allStacks: true})
	return nil
}

func (s *Service) retryCommand(ctx context.Context, run store.Run) string {
	retry := command.Command{Verb: command.Verb(run.Mode)}
	if run.Mode != v1.ModeApply {
		return retry.String()
	}
	rows, err := s.st.GetRunStacks(ctx, run.ID)
	if err != nil {
		s.log.WarnContext(ctx, "read stacks to retry", "run_id", run.ID, "error", err)
		return retry.String()
	}
	for _, rs := range rows {
		if rs.Status != v1.StackSkipped && rs.Status != v1.StackApplied && rs.Status != v1.StackNoop {
			retry.Stacks = append(retry.Stacks, rs.Key)
		}
	}
	if !retry.RoundTrips() {
		return command.Command{Verb: retry.Verb}.String()
	}
	return retry.String()
}

func (s *Service) comment(ctx context.Context, repo store.Repo, pr int, body string) {
	c, err := s.client(ctx, repo)
	if err == nil {
		_, err = c.CreateIssueComment(ctx, repo.FullName, pr, body)
	}
	if err != nil {
		s.log.WarnContext(ctx, "post comment", "repo", repo.FullName, "pr", pr, "error", err)
	}
}
