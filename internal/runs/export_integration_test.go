//go:build integration

package runs

import (
	"context"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

// StartApplyAfter reads the plans of pull request pr at sha, as the apply
// gate does, runs between, and then starts the apply of every planned
// stack from the plans it read.
func (s *Service) StartApplyAfter(ctx context.Context, repo store.Repo, pr int, sha, requester string, between func()) (store.Run, []report.GateFailure, error) {
	view, err := planViewAt(ctx, s.st, repo.ID, pr, sha)
	if err != nil {
		return store.Run{}, nil, err
	}
	between()
	return s.startApply(ctx, applyRequest{
		repo: repo, pr: pr, sha: sha, view: view, keys: view.keys(), trigger: v1.TriggerComment, requester: requester,
	})
}

// HandleWorkflowJobAfter finds the stack of ev's job, as HandleWorkflowJob
// does, runs between, and then records the job from the stack it read.
func (s *Service) HandleWorkflowJobAfter(ctx context.Context, ev *gh.WorkflowJobEvent, between func()) error {
	run, rs, ok, err := s.workflowJobStack(ctx, ev)
	if err != nil || !ok {
		return err
	}
	between()
	return s.recordJob(ctx, run, rs, ev.WorkflowJob)
}
