package runs

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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

// DispatchWave dispatches stackorder-run.yml for one wave of a run: per
// environment for an apply, and under the default environment for every
// pending stack of a plan or drift run, which only has wave 0. Each is
// split into chunks of at most v1.MaxMatrixJobs stacks, apply.max_parallel
// for an apply, whose stacks input stays within maxStacksInput characters.
// Calling it again for a wave already dispatched, for a wave behind the
// run, or before the wave before it finished cleanly does nothing: a stack
// a dispatch already carries is never packed again, even when the packing
// would now cut its chunk differently. A wave
// with nothing to dispatch advances the run at once.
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
	if held, err := s.holdFrozenWave(ctx, s.st, run, wave, s.now()); err != nil || held {
		return err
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
	if len(targets) > 0 {
		targets = slices.DeleteFunc(slices.Clone(targets), func(rs store.RunStack) bool { return rs.DispatchID != nil })
		if len(targets) == 0 {
			return nil
		}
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
		live, err := unsettled(ctx, tx, run, targets)
		if err != nil {
			return err
		}
		if run.Mode == v1.ModeApply {
			current, err := tx.GetRun(ctx, run.ID)
			if err != nil {
				return storeErr(err, "run %s", run.ID)
			}
			if stoppedByClose(current) {
				return errStoppedAlready
			}
			if held, err := s.holdFrozenWave(ctx, tx, run, wave, s.now()); err != nil || held {
				return cmp.Or(err, errFrozen)
			}
		}
		size := func(rs store.RunStack) int { return entrySize(run, rs, nodes, cfg) }
		for _, g := range dispatchGroups(run.Mode, live, cfg.Apply.MaxParallel, size) {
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
	if errors.Is(err, errFrozen) {
		return nil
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
			if errors.Is(err, errNotSent) {
				continue
			}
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

func unsettled(ctx context.Context, tx *store.Store, run store.Run, targets []store.RunStack) ([]store.RunStack, error) {
	if err := tx.LockKey(ctx, dispatchKey(run.ID)); err != nil {
		return nil, err
	}
	rows, err := tx.GetRunStacks(ctx, run.ID)
	if err != nil {
		return nil, storeErr(err, "stacks of run %s", run.ID)
	}
	settled := map[uuid.UUID]bool{}
	for _, rs := range rows {
		settled[rs.StackID] = finishedFor(run.Mode, rs.Status)
	}
	return slices.DeleteFunc(slices.Clone(targets), func(rs store.RunStack) bool { return settled[rs.StackID] }), nil
}

type dispatchGroup struct {
	env   string
	chunk int
	rows  []store.RunStack
}

// Leaves room under maxDispatchInputs for run_id, mode, wave and sha.
const maxStacksInput = 60000

func dispatchGroups(mode v1.RunMode, rows []store.RunStack, maxParallel int, size func(store.RunStack) int) []dispatchGroup {
	sorted := slices.Clone(rows)
	slices.SortFunc(sorted, func(a, b store.RunStack) int { return strings.Compare(a.Key, b.Key) })
	limit := v1.MaxMatrixJobs
	byEnv := map[string][]store.RunStack{}
	if mode == v1.ModeApply {
		if maxParallel > 0 {
			limit = min(limit, maxParallel)
		}
		for _, rs := range sorted {
			env := firstNonEmpty(rs.Environment, v1.DefaultEnvironment)
			byEnv[env] = append(byEnv[env], rs)
		}
	} else if len(sorted) > 0 {
		byEnv[v1.DefaultEnvironment] = sorted
	}
	var out []dispatchGroup
	for _, env := range slices.Sorted(maps.Keys(byEnv)) {
		for i, part := range packStacks(byEnv[env], limit, size) {
			out = append(out, dispatchGroup{env: env, chunk: i, rows: part})
		}
	}
	return out
}

func packStacks(rows []store.RunStack, limit int, size func(store.RunStack) int) [][]store.RunStack {
	var out [][]store.RunStack
	start, used := 0, len("[]")
	for i, rs := range rows {
		n := size(rs)
		if i > start {
			if i-start >= limit || used+len(",")+n > maxStacksInput {
				out = append(out, rows[start:i])
				start, used = i, len("[]")
			} else {
				n += len(",")
			}
		}
		used += n
	}
	if start < len(rows) {
		out = append(out, rows[start:])
	}
	return out
}

func entrySize(run store.Run, rs store.RunStack, nodes map[string]v1.Stack, cfg *v1.RepoConfig) int {
	b, err := json.Marshal(matrixEntries(run, []store.RunStack{rs}, nodes, cfg)[0])
	if err != nil {
		return maxStacksInput
	}
	return len(b)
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
		tool, version := v1.Tool(firstNonEmpty(string(node.Tool), string(sc.Tool), string(cfg.Tool))), firstNonEmpty(node.ToolVersion, sc.ToolVersion, cfg.ToolVersion)
		if run.Mode == v1.ModeApply {
			env = firstNonEmpty(rs.Environment, v1.DefaultEnvironment)
			if rs.ToolVersion != "" {
				tool, version = v1.Tool(firstNonEmpty(string(rs.Tool), string(tool))), rs.ToolVersion
			}
		}
		e := v1.MatrixEntry{
			Stack:       path,
			Key:         rs.Key,
			Instance:    instance,
			Workspace:   rs.Workspace,
			Environment: env,
			Wave:        rs.Wave,
			Tool:        tool,
			ToolVersion: version,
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
	if stoppable(run) {
		hold, err := s.holdSend(ctx, run.ID, d.ID)
		if err != nil {
			return err
		}
		defer hold.Release()
	} else if err := s.stillSendable(ctx, run.ID); err != nil {
		return err
	}
	if frozen, err := s.dispatchFrozen(ctx, run, d.Wave, s.now()); err != nil || frozen {
		return cmp.Or(err, errNotSent)
	}
	ctx = gh.WithRetryCheck(ctx, func(ctx context.Context) error {
		if err := s.stillSendable(ctx, run.ID); err != nil {
			return err
		}
		if frozen, err := s.dispatchFrozen(ctx, run, d.Wave, s.now()); err != nil || frozen {
			return cmp.Or(err, errNotSent)
		}
		return nil
	})
	inputs := map[string]string{
		"run_id": run.ID.String(),
		"mode":   string(run.Mode),
		"wave":   strconv.Itoa(d.Wave),
		"sha":    run.SHA,
		"stacks": string(entries),
	}
	err = c.DispatchWorkflow(ctx, repo.FullName, s.cfg.WorkflowFile, repo.DefaultBranch, inputs)
	if errors.Is(err, errNotSent) {
		return errNotSent
	}
	s.m.Dispatched(run.Repo, run.Mode, err == nil)
	if err != nil {
		return &dispatchError{mode: run.Mode, wave: d.Wave, runID: run.ID, stacks: len(rows), size: inputsSize(inputs), err: err}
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
		if errors.Is(err, errNotSent) {
			return nil
		}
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
		run, changed, err = markCarriedUnknown(ctx, tx, d, nil)
		dropped = err == nil
		return err
	})
	if err != nil || !dropped {
		return err
	}
	s.log.InfoContext(ctx, "drop unsent dispatch of archived repository", "repo", repo.FullName, "run_id", d.RunID, "wave", d.Wave)
	for range changed {
		s.m.StackFinished(run.Repo, run.Mode, v1.StackUnknown, 0)
	}
	return s.settleUnknown(ctx, run, changed, "workflow run not found: "+repo.FullName+" was archived before the failed dispatch could be sent again")
}

// GitHub's limit on the characters of all the inputs of one workflow_dispatch.
const maxDispatchInputs = 65535

type dispatchError struct {
	mode   v1.RunMode
	wave   int
	runID  uuid.UUID
	stacks int
	size   int
	err    error
}

func (e *dispatchError) Error() string {
	return fmt.Sprintf("runs: dispatch %s wave %d of run %s (%s, %d characters of inputs): %v", e.mode, e.wave, e.runID, stackCount(e.stacks), e.size, e.err)
}

func stackCount(n int) string {
	if n == 1 {
		return "1 stack"
	}
	return strconv.Itoa(n) + " stacks"
}

func (e *dispatchError) Unwrap() error { return e.err }

func inputsSize(inputs map[string]string) int {
	n := 0
	for k, v := range inputs {
		n += len(k) + len(v)
	}
	return n
}

func oversizedDispatch(err error) (*dispatchError, bool) {
	var de *dispatchError
	if errors.As(err, &de) && de.size > maxDispatchInputs {
		return de, true
	}
	return nil, false
}

func dispatchWarning(workflow string, err error) string {
	if de, ok := oversizedDispatch(err); ok {
		return fmt.Sprintf("workflow dispatch failed: %v; its inputs take %d characters, more than the %d GitHub accepts in one dispatch", err, de.size, maxDispatchInputs)
	}
	return fmt.Sprintf("workflow dispatch failed: %v; check that .github/workflows/%s exists on the default branch and declares the inputs run_id, mode, wave, sha and stacks", err, workflow)
}

func dispatchAdvice(err error, retry string) string {
	if de, ok := oversizedDispatch(err); ok {
		return fmt.Sprintf("The dispatch carried %s in %d characters of inputs, more than the %d GitHub accepts in one dispatch, so commenting again would fail the same way. "+
			"See [Large repositories](%s).\n", stackCount(de.stacks), de.size, maxDispatchInputs, largeRepositoriesURL)
	}
	return "Check that the workflow exists on the default branch and declares the inputs `run_id`, `mode`, `wave`, `sha` and `stacks`, then comment `" + retry + "` again.\n"
}

const largeRepositoriesURL = "https://docs.stackorder.io/configuration/workflows#large-repositories"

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
		s.m.RunStatusChanged(run.Repo, v1.RunFailed, run.Trigger, run.Mode)
		s.onFinished(ctx, repo, run, v1.RunFailed)
		if run.PRNumber > 0 {
			var apiErr *gh.APIError
			reason := cause.Error()
			if errors.As(cause, &apiErr) {
				reason = apiErr.Error()
			}
			body := "**Stackorder could not start the " + string(run.Mode) + ".** GitHub refused to dispatch `.github/workflows/" +
				s.cfg.WorkflowFile + "` on `" + repo.DefaultBranch + "`: " + reason + "\n\n" + dispatchAdvice(cause, s.retryCommand(ctx, run))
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
