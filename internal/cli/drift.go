package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/tf"
)

type driftOptions struct {
	stack       string
	runID       string
	lockTimeout lockTimeoutFlag
}

func (a *app) driftCommand() *cobra.Command {
	var o driftOptions
	cmd := &cobra.Command{
		Use:   "drift --stack <key>",
		Short: "Check one stack for drift; exits 2 when it drifted",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			lockTimeout, err := o.lockTimeout.parse(cmd)
			if err != nil {
				return err
			}
			return a.runDrift(cmd.Context(), o, lockTimeout)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.stack, "stack", "", "stack key: path or path:instance")
	f.StringVar(&o.runID, "run-id", "", "server run id (env "+EnvRunID+")")
	o.lockTimeout.register(cmd)
	_ = cmd.MarkFlagRequired("stack")
	return cmd
}

func (a *app) runDrift(ctx context.Context, o driftOptions, lockTimeout *time.Duration) error {
	if err := a.requireFormat(false); err != nil {
		return err
	}
	s, err := a.newSession(ctx, o.stack, o.runID, v1.ModeDrift)
	if err != nil {
		return err
	}
	defer s.close()
	s.lockTimeout = lockTimeout
	res := v1.StackResult{Mode: v1.ModeDrift}
	driftErr := s.drift(ctx, &res)
	if driftErr != nil {
		s.fail(&res, driftErr)
	} else {
		res.Status = v1.ResultSuccess
	}
	s.finalize(&res)
	s.flush()

	unconfirmed, reason, repErr := s.report(ctx, &res)
	if unconfirmed && reason != "" && s.gh.CI {
		s.a.warn(fmt.Sprintf("the drift check of %s is unconfirmed: %s", s.key, reason))
	}
	summary := "null"
	if res.Summary != nil {
		summary = jsonLine(res.Summary)
	}
	drifted := driftErr == nil && res.HasChanges
	outErr := a.setOutputs(
		output{"drifted", strconv.FormatBool(drifted)},
		output{"summary", summary},
	)
	a.stepSummary(stackMarkdown(v1.ModeDrift, s.key, &res, "", s.toolVersionSource))
	line := "no drift"
	switch {
	case driftErr != nil:
		line = "drift check " + string(res.Status)
	case drifted:
		line = "drifted: " + summaryLine(res.Summary)
	}
	printErr := s.print(stackOutput{Unconfirmed: unconfirmed, Result: res}, line)
	switch {
	case driftErr != nil:
		if repErr != nil {
			a.warn(repErr.Error())
		}
		return &ExitError{Code: ExitFailure, Err: fmt.Errorf("drift check of %s failed: %w", s.key, driftErr)}
	case repErr != nil:
		return repErr
	case outErr != nil:
		return outErr
	case printErr != nil:
		return printErr
	case drifted:
		return &ExitError{Code: ExitChanges}
	}
	return nil
}

func (s *session) drift(ctx context.Context, res *v1.StackResult) error {
	if err := s.loadStack(ctx); err != nil {
		return err
	}
	varFiles, err := s.varFiles()
	if err != nil {
		return err
	}
	if err := s.detectTool(ctx); err != nil {
		return err
	}
	r := s.runner()
	if err := s.init(ctx, r); err != nil {
		return err
	}
	err = s.driftPlan(ctx, r, varFiles, res)
	res.Resources = s.readResources(ctx, r)
	return err
}

func (s *session) driftPlan(ctx context.Context, r *tf.Runner, varFiles []string, res *v1.StackResult) error {
	tmp, err := os.MkdirTemp("", "stackorder-drift-")
	if err != nil {
		return fmt.Errorf("creating a temporary directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	planFile := filepath.Join(tmp, "drift.tfplan")
	if res.NoRefresh = s.noRefreshMark(); res.WithoutRefresh() {
		s.a.warn(fmt.Sprintf("TF_CLI_ARGS or TF_CLI_ARGS_plan passes -refresh=false, so the drift check of %s compares the configuration with the stored state only and cannot find changes made outside Terraform or OpenTofu; "+
			"set refresh: false in stackorder.yaml or .stackorder.yaml instead, which drift checks ignore", s.key))
	}
	pr, err := r.Plan(ctx, s.planOptions(planFile, varFiles))
	if pr != nil {
		res.ExitCode, res.HasChanges = pr.ExitCode, pr.HasChanges
	}
	if err != nil {
		return err
	}
	p, err := s.writePlanJSON(ctx, r, planFile, planJSONPath(planFile))
	if err != nil {
		return err
	}
	summary := tf.Summarize(p)
	res.Summary = &summary
	res.PlanText, res.Truncated, err = s.planText(ctx, r, planFile)
	return err
}
