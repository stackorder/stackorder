package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/command"
)

// variantFlags holds the --replace and --refresh-only flags of plan and apply --local.
type variantFlags struct {
	replace     []string
	refreshOnly bool
}

func (f *variantFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringArrayVar(&f.replace, "replace", nil, "plan with -replace=<address> for this resource address; repeat for more")
	cmd.Flags().BoolVar(&f.refreshOnly, "refresh-only", false, "plan with -refresh-only, so the apply writes the changes made outside Terraform or OpenTofu into state")
}

func (f *variantFlags) set() bool { return len(f.replace) > 0 || f.refreshOnly }

// check refuses invalid flags and rewrites each --replace address as plans write it.
func (f *variantFlags) check() error {
	if len(f.replace) > 0 && f.refreshOnly {
		return failed("--replace and --refresh-only cannot be combined")
	}
	for i, a := range f.replace {
		addr, ok := command.CanonicalAddress(a)
		if !ok {
			return failed("--replace %q: not the address of a managed resource, such as aws_instance.web or module.app.aws_instance.web[0]", a)
		}
		f.replace[i] = addr
	}
	return nil
}

func (f *variantFlags) variant() *v1.PlanVariant {
	if !f.set() {
		return nil
	}
	var replace []string
	for _, a := range f.replace {
		if !slices.Contains(replace, a) {
			replace = append(replace, a)
		}
	}
	return &v1.PlanVariant{Replace: replace, RefreshOnly: f.refreshOnly}
}

// readVariant takes the plan variant of the stack's row in the run the
// server dispatched the job for. A run that cannot be read leaves the plan
// ordinary, which the server records as failed if the row has a variant.
func (s *session) readVariant(ctx context.Context) error {
	if s.gh.DispatchRunID == "" || s.runID == "" || s.a.server == "" {
		return nil
	}
	cl, err := s.a.newClient(s.gh, !s.gh.CI)
	if err != nil {
		return failed("%w", err)
	}
	run, err := cl.GetRun(ctx, s.runID)
	if err != nil {
		s.a.warn(fmt.Sprintf("reading run %s failed, so %s is planned as an ordinary plan, which the server refuses if the run requested a plan variant for it: %v", s.runID, s.key, err))
		return nil
	}
	idx := slices.IndexFunc(run.Stacks, func(rs v1.RunStack) bool { return rs.Key == s.key })
	if idx < 0 {
		return nil
	}
	requested := run.Stacks[idx].Variant
	switch {
	case !requested.Active():
	case s.variant.Active() && !s.variant.SamePlan(requested):
		return failed("run %s requested %s for %s, not the plan --replace and --refresh-only ask for", s.runID, describeVariant(requested), s.key)
	default:
		s.variant = requested
		s.a.log.Info("planning the requested variant", "stack", s.key, "variant", describeVariant(requested), "requested_by", requested.RequestedBy)
	}
	return nil
}

func describeVariant(v *v1.PlanVariant) string {
	switch {
	case v != nil && v.RefreshOnly:
		return "a refresh-only plan"
	case v.Active():
		return "a plan with -replace=" + strings.Join(v.Replace, " -replace=")
	}
	return "an ordinary plan"
}
