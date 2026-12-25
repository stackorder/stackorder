package report

import (
	"fmt"
	"slices"
	"strings"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func variantTitle(v *v1.PlanVariant) string {
	switch {
	case v != nil && v.RefreshOnly:
		return " (refresh-only)"
	case v.Active():
		return " (replacement requested)"
	}
	return ""
}

func requested(v *v1.PlanVariant) string {
	if v.RequestedBy == "" {
		return "(requested)"
	}
	return "(requested by " + mention(v.RequestedBy) + ")"
}

// VariantNote renders the paragraph that marks a plan made with a variant a
// person requested, naming the requested replacements the plan does not
// replace; empty for an ordinary plan.
func VariantNote(v *v1.PlanVariant, s *v1.PlanSummary) string {
	switch {
	case v != nil && v.RefreshOnly:
		return "**Refresh-only plan " + requested(v) + ":** applying it writes the changes made outside Terraform or OpenTofu into state and changes no infrastructure. " +
			"The next plan of the stack, after a push or a `stackorder plan` without the option, is an ordinary one."
	case !v.Active():
		return ""
	}
	note := "**Replace " + requested(v) + ":** " + codeList(v.Replace, maxListItems) + ". " +
		"The plan forces these resources to be replaced (`-replace`), whatever the configuration says; the next plan of the stack, after a push or a `stackorder plan` without the option, is an ordinary one."
	if s == nil {
		return note
	}
	var missing []string
	for _, a := range v.Replace {
		if !slices.Contains(s.Replaced, a) {
			missing = append(missing, a)
		}
	}
	if len(missing) > 0 {
		note += " The plan does not replace " + codeList(missing, maxListItems) + "; Terraform replaces no instance that the configuration destroys or that the state does not hold."
	}
	return note
}

func variantSection(run v1.Run, stacks []v1.RunStack) string {
	if run.Status == v1.RunSuperseded || phaseOf(run) == phaseDrift {
		return ""
	}
	var parts []string
	more := 0
	for _, rs := range stacks {
		if !rs.Variant.Active() {
			continue
		}
		if len(parts) == maxListItems {
			more++
			continue
		}
		if v := rs.Variant; v.RefreshOnly {
			parts = append(parts, code(rs.Key)+": refresh-only "+requested(v))
		} else {
			parts = append(parts, code(rs.Key)+": replace "+requested(v)+": "+codeList(v.Replace, maxListItems))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	if more > 0 {
		parts = append(parts, fmt.Sprintf("and %d more", more))
	}
	return "**Requested plans:** " + strings.Join(parts, "; ") + ". A requested replacement forces those resources to be replaced; " +
		"applying a refresh-only plan writes the changes made outside Terraform or OpenTofu into state and changes no infrastructure. " +
		"Neither carries over to the next plan.\n\n"
}
