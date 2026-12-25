package runs

import (
	"context"
	"fmt"
	"unicode/utf8"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/command"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

const maxBreakGlassReason = 1000

type breakGlassApply struct {
	command  string
	record   v1.BreakGlass
	failures []report.GateFailure
}

func breakGlassRefusal(cfg *v1.RepoConfig, cmd *command.Command) string {
	switch n := utf8.RuneCountInString(cmd.Reason); {
	case cfg.Apply.BreakGlass == nil:
		return "This repository's default-branch `stackorder.yaml` sets no `apply.break_glass`, so nobody can break glass; comment `stackorder apply` instead."
	case n == 0:
		return "A break-glass apply needs a reason: write it on the lines below `" + cmd.String() + "`, in the same comment."
	case n > maxBreakGlassReason:
		return fmt.Sprintf("The reason is %d characters long; keep it to %d.", n, maxBreakGlassReason)
	}
	return ""
}

func v1Failures(failures []report.GateFailure) []v1.GateFailure {
	out := make([]v1.GateFailure, len(failures))
	for i, f := range failures {
		out[i] = v1.GateFailure{Layer: f.Layer, Name: f.Name, Reason: f.Reason, Stacks: f.Stacks}
	}
	return out
}

func auditBreakGlass(ctx context.Context, tx *store.Store, req applyRequest, run store.Run) error {
	if req.breakGlass == nil {
		return nil
	}
	_, err := tx.RecordAudit(ctx, store.AuditEntry{Actor: req.requester, Action: "break_glass_apply", Target: req.repo.FullName, Details: map[string]any{
		"repo": req.repo.FullName, "pr": req.pr, "sha": req.sha, "stacks": req.keys, "run_id": run.ID.String(),
		"reason": req.breakGlass.record.Reason, "overridden": req.breakGlass.record.Overridden,
	}})
	return err
}

func (s *Service) announceBreakGlass(ctx context.Context, req applyRequest, run store.Run) {
	if req.breakGlass == nil {
		return
	}
	s.m.BreakGlassApplied(req.repo.FullName)
	s.comment(ctx, req.repo, req.pr, report.BreakGlassComment(report.BreakGlassApply{
		Command: req.breakGlass.command, Requester: req.requester, Reason: req.breakGlass.record.Reason,
		Overridden: req.breakGlass.failures, Run: run.ToV1(),
	}, report.Options{BaseURL: s.cfg.BaseURL, RepoURL: repoWebURL(req.repo)}))
}
