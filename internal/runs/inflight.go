package runs

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/graph"
	"github.com/stackorder/stackorder/internal/principal"
	"github.com/stackorder/stackorder/internal/store"
)

var errPlanRaced = fmt.Errorf("%w: another plan of the same stacks started at the same time; ask for the plan again", principal.ErrConflict)

const serverPlanAttempts = 3

func (r serverPlan) holdsInFlight() bool {
	return r.pr > 0 && r.claim == nil
}

type runningPlans struct {
	stacks    map[string]uuid.UUID
	resolving uuid.UUID
}

func plansInFlight(ctx context.Context, db *store.Store, req serverPlan) (runningPlans, error) {
	out := runningPlans{stacks: map[string]uuid.UUID{}}
	if !req.holdsInFlight() {
		return out, nil
	}
	f := store.RunFilter{RepoID: req.repo.ID, PRNumber: req.pr, SHA: req.sha, Mode: v1.ModePlan, Limit: 500}
	for {
		runs, next, err := db.ListRuns(ctx, f)
		if err != nil {
			return runningPlans{}, storeErr(err, "plan runs of pull request %d", req.pr)
		}
		for _, r := range runs {
			if r.Status != v1.RunPending && r.Status != v1.RunPlanning {
				continue
			}
			if openPullPlan(r) && r.GraphID == nil {
				out.resolving = r.ID
				return out, nil
			}
			rows, err := db.GetRunStacks(ctx, r.ID)
			if err != nil {
				return runningPlans{}, storeErr(err, "stacks of run %s", r.ID)
			}
			for _, rs := range rows {
				if _, seen := out.stacks[rs.Key]; !seen && (rs.Status == v1.StackPending || rs.Status == v1.StackPlanning) {
					out.stacks[rs.Key] = r.ID
				}
			}
		}
		if next == "" {
			return out, nil
		}
		f.Cursor = next
	}
}

func withoutInFlight(g *v1.Graph, in graph.Input, resp *v1.ResolveResponse, inflight runningPlans, req serverPlan) (*v1.ResolveResponse, string) {
	if inflight.resolving != uuid.Nil {
		return nil, "A plan of " + shortSHA(req.sha) + " is already running (run `" + inflight.resolving.String() + "`) and has not resolved its stacks yet; wait for it to finish, or push a new commit."
	}
	busy := inflight.stacks
	var keep, held []string
	for _, a := range resp.Affected {
		if _, ok := busy[a.Key]; ok {
			held = append(held, a.Key)
		} else {
			keep = append(keep, a.Key)
		}
	}
	if len(held) == 0 {
		return resp, ""
	}
	if len(keep) == 0 {
		return nil, inFlightRefusal(held, busy, req.sha)
	}
	in.Requested = keep
	narrowed, err := graph.Resolve(g, in)
	if refusal := planRefusal(narrowed, err, req); refusal != "" {
		return nil, refusal
	}
	warnings := slices.Clone(resp.Warnings)
	for _, w := range narrowed.Warnings {
		if !slices.Contains(warnings, w) {
			warnings = append(warnings, w)
		}
	}
	for _, k := range held {
		warnings = append(warnings, fmt.Sprintf("%s was not planned again: its plan for %s is still running in run %s", k, shortSHA(req.sha), busy[k]))
	}
	narrowed.Warnings = warnings
	return narrowed, ""
}

func inFlightRefusal(held []string, busy map[string]uuid.UUID, sha string) string {
	named := make([]string, len(held))
	var ids []string
	for i, k := range held {
		named[i] = "`" + k + "`"
		ids = append(ids, "`"+busy[k].String()+"`")
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	runs := "run " + ids[0]
	if len(ids) > 1 {
		runs = "runs " + strings.Join(ids, ", ")
	}
	if len(named) == 1 {
		return "A plan of " + named[0] + " for " + shortSHA(sha) + " is already running (" + runs + "); wait for it to finish, or push a new commit."
	}
	return "Plans of " + strings.Join(named, ", ") + " for " + shortSHA(sha) + " are already running (" + runs + "); wait for them to finish, or push a new commit."
}

func stillFree(ctx context.Context, tx *store.Store, req serverPlan, affected []v1.AffectedStack) error {
	if !req.holdsInFlight() {
		return nil
	}
	if err := tx.LockKey(ctx, planRunKey(req.repo.ID, req.sha, req.pr, v1.ModePlan)); err != nil {
		return err
	}
	refusal, err := removalRefusedAt(ctx, tx, req.repo.ID, req.pr, req.sha)
	if err != nil {
		return err
	}
	if refusal != "" {
		return removalRefused(refusal)
	}
	busy, err := plansInFlight(ctx, tx, req)
	if err != nil {
		return err
	}
	if busy.resolving != uuid.Nil {
		return errPlanRaced
	}
	for _, a := range affected {
		if _, ok := busy.stacks[a.Key]; ok {
			return errPlanRaced
		}
	}
	return nil
}
