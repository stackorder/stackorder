package report

import v1 "github.com/stackorder/stackorder/api/v1"

const noRefreshTitle = " (without refresh)"

func noRefreshNote(p phase) string {
	if p == phaseDrift {
		return "**Checked without refresh:** a `-refresh=false` in `TF_CLI_ARGS` or `TF_CLI_ARGS_plan` made this check compare the configuration with the stored state only, " +
			"so it cannot find changes made outside Terraform or OpenTofu. Drift checks need refresh; `refresh: false` in `stackorder.yaml` skips it for plans only."
	}
	return "**Planned without refresh:** the plan was computed against the stored state (`refresh: false`, or `-refresh=false` in `TF_CLI_ARGS`), " +
		"so changes made outside Terraform or OpenTofu since the last refresh are neither shown nor corrected by the apply."
}

// NoRefreshNote renders the paragraph that marks a result of mode whose plan
// skipped refreshing state.
func NoRefreshNote(mode v1.RunMode) string { return noRefreshNote(modePhase(mode)) }

func noRefreshSection(run v1.Run, stacks []v1.RunStack) string {
	if run.Status == v1.RunSuperseded || phaseOf(run) == phaseDrift {
		return ""
	}
	var keys []string
	for _, rs := range stacks {
		if rs.NoRefresh {
			keys = append(keys, rs.Key)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	return "**Planned without refresh:** " + codeList(keys, maxListItems) + ". These plans were computed against the stored state (`refresh: false`, or `-refresh=false` in `TF_CLI_ARGS`), " +
		"so changes made outside Terraform or OpenTofu since the last refresh are neither shown nor corrected by the apply.\n\n"
}
