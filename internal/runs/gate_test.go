package runs

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

func TestPullStateRefusals(t *testing.T) {
	yes, no := true, false
	merged := time.Unix(1700000000, 0)
	const (
		isMerged = "the pull request is already merged"
		isClosed = "the pull request is closed; reopen it before applying"
		isDraft  = "the pull request is a draft; mark it ready for review before applying"
		conflict = "the pull request is not mergeable; resolve the conflicts with the base branch first"
	)
	tests := []struct {
		name string
		pull gh.PullRequest
		want []string
	}{
		{"open and clean", gh.PullRequest{State: gh.IssueOpen, Mergeable: &yes, MergeableState: "clean"}, nil},
		{"open and blocked by required checks", gh.PullRequest{State: gh.IssueOpen, Mergeable: &yes, MergeableState: "blocked"}, nil},
		{"open with mergeability not computed yet", gh.PullRequest{State: gh.IssueOpen, MergeableState: "unknown"}, nil},
		{"a draft", gh.PullRequest{State: gh.IssueOpen, Draft: true, Mergeable: &yes, MergeableState: "draft"}, []string{isDraft}},
		{"a draft by its flag alone", gh.PullRequest{State: gh.IssueOpen, Draft: true, Mergeable: &yes, MergeableState: "clean"}, []string{isDraft}},
		{"a draft by its merge state alone", gh.PullRequest{State: gh.IssueOpen, MergeableState: "draft"}, []string{isDraft}},
		{"a draft with conflicts", gh.PullRequest{State: gh.IssueOpen, Draft: true, Mergeable: &no, MergeableState: "draft"}, []string{isDraft, conflict}},
		{"conflicts", gh.PullRequest{State: gh.IssueOpen, Mergeable: &no, MergeableState: "dirty"}, []string{conflict}},
		{"a dirty merge state", gh.PullRequest{State: gh.IssueOpen, MergeableState: "dirty"}, []string{conflict}},
		{"closed", gh.PullRequest{State: gh.IssueClosed, Mergeable: &yes, MergeableState: "clean"}, []string{isClosed}},
		{"a closed draft", gh.PullRequest{State: gh.IssueClosed, Draft: true, MergeableState: "draft"}, []string{isClosed}},
		{"merged", gh.PullRequest{State: gh.IssueClosed, Merged: true}, []string{isMerged}},
		{"merged by its timestamp alone", gh.PullRequest{State: gh.IssueClosed, MergedAt: &merged}, []string{isMerged}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, pullStateRefusals(&tt.pull))
		})
	}
}

func TestDependencyOrderFailures(t *testing.T) {
	const head = "abc1234def"
	g := chainGraph()
	all := []string{"vpc", "eks", "apps", "dns", "cdn"}
	changed := &v1.PlanSummary{Adds: 1}
	outputs := &v1.PlanSummary{Changes: 1, OutputChanges: 1}
	planned := func(summary *v1.PlanSummary, reasons ...v1.Reason) store.RunStack {
		return store.RunStack{Status: v1.StackPlanned, Reasons: reasons, Summary: summary, HasChanges: !summary.Empty()}
	}
	view := func(rows map[string]store.RunStack) planView {
		v := planView{stored: map[string]store.RunStack{}}
		for _, key := range all {
			rs, ok := rows[key]
			if !ok {
				rs = planned(changed, v1.ReasonChanged)
			}
			rs.Key = key
			v.stored[key] = rs
		}
		return v
	}
	applied := func(plans planView, statuses map[string]v1.StackStatus) applyView {
		var v applyView
		for _, key := range all {
			st, ok := statuses[key]
			if !ok {
				st = v1.StackSkipped
			}
			v.rows = append(v.rows, store.RunStack{Key: key, Status: st, Summary: plans.stored[key].Summary})
		}
		return v
	}
	failure := func(key, reason string) report.GateFailure {
		return report.GateFailure{Layer: report.LayerPlans, Name: "dependency order", Stacks: []string{key}, Reason: reason}
	}
	run := func(v planView, a applyView, selected ...string) []report.GateFailure {
		return dependencyOrderFailures(g, v, a, subsetPredecessors(g, all, selected), nil, head)
	}

	assert.Equal(t, []report.GateFailure{
		failure("apps", "depends on `eks`, `vpc`, which this pull request affects and which are not applied at abc1234; name them in the same comment or apply them first"),
		failure("cdn", "depends on `dns`, which this pull request affects and which is not applied at abc1234; name it in the same comment or apply it first"),
	}, run(view(nil), applied(view(nil), nil), "apps", "cdn"))
	assert.Empty(t, run(view(nil), applied(view(nil), nil), "vpc", "dns"), "a stack with no affected predecessor is applied on its own")
	assert.Empty(t, run(view(nil), applied(view(nil), map[string]v1.StackStatus{"vpc": v1.StackApplied}), "eks"),
		"a predecessor an earlier apply of this head applied")
	assert.Empty(t, run(view(nil), applied(view(nil), map[string]v1.StackStatus{"dns": v1.StackNoop}), "cdn"),
		"a predecessor an earlier apply of this head found nothing to apply for")
	assert.Equal(t, []report.GateFailure{
		failure("eks", "depends on `vpc`, which this pull request affects and which is not applied at abc1234; name it in the same comment or apply it first"),
	}, run(view(nil), applied(view(nil), map[string]v1.StackStatus{"vpc": v1.StackFailed}), "eks"), "a predecessor whose apply failed")

	noop := view(map[string]store.RunStack{"eks": planned(&v1.PlanSummary{}, v1.ReasonDependent)})
	assert.Empty(t, run(noop, applied(noop, map[string]v1.StackStatus{"vpc": v1.StackApplied}), "apps"),
		"a predecessor whose plan is a no-op")
	assert.Equal(t, []report.GateFailure{
		failure("apps", "depends on `vpc`, which this pull request affects and which is not applied at abc1234; name it in the same comment or apply it first"),
	}, run(noop, applied(noop, nil), "apps"), "a no-op predecessor is walked through")

	appliedNoop := view(map[string]store.RunStack{"vpc": planned(&v1.PlanSummary{}, v1.ReasonApplied)})
	assert.Empty(t, run(appliedNoop, applied(appliedNoop, nil), "eks"), "a predecessor kept only because it was applied, with an empty plan")
	assert.Equal(t, []report.GateFailure{
		failure("eks", "depends on `vpc`, which this pull request affects and which is not applied at abc1234; name it in the same comment or apply it first"),
	}, dependencyOrderFailures(g, appliedNoop, applied(appliedNoop, nil), subsetPredecessors(g, all, []string{"eks"}), []string{"vpc"}, head),
		"a predecessor whose empty plan an overlapping apply made stale")

	stale := view(map[string]store.RunStack{
		"vpc": planned(outputs, v1.ReasonChanged),
		"eks": planned(&v1.PlanSummary{}, v1.ReasonDependent),
	})
	assert.Equal(t, []report.GateFailure{
		failure("apps", "depends on `eks`, which this pull request affects and which is not applied at abc1234; name it in the same comment or apply it first"),
	}, run(stale, applied(stale, map[string]v1.StackStatus{"vpc": v1.StackApplied}), "apps"),
		"a no-op plan made before a predecessor changed its outputs has to be planned again")
	assert.Equal(t, []report.GateFailure{
		failure("apps", "depends on `eks`, which this pull request affects and which is not applied at abc1234; name it in the same comment or apply it first"),
	}, run(stale, applied(stale, nil), "vpc", "apps"),
		"a no-op plan that a predecessor named in the same comment changes the outputs of has to be planned again")
	assert.Empty(t, run(stale, applied(stale, nil), "vpc", "eks", "apps"), "naming the no-op stack too replans it in the same apply")
	assert.Empty(t, run(noop, applied(noop, nil), "vpc", "apps"), "a no-op plan that a predecessor named in the same comment leaves the outputs of")

	deep := chainGraph()
	deep.Edges = append(deep.Edges, v1.Edge{From: v1.StackRef("dns"), To: v1.StackRef("apps"), Type: v1.EdgeDependsOn})
	replanned := view(map[string]store.RunStack{
		"vpc":  planned(outputs, v1.ReasonChanged),
		"eks":  planned(&v1.PlanSummary{}, v1.ReasonDependent),
		"apps": planned(&v1.PlanSummary{}, v1.ReasonDependent),
	})
	assert.Equal(t, []report.GateFailure{
		failure("dns", "depends on `apps`, which this pull request affects and which is not applied at abc1234; name it in the same comment or apply it first"),
	}, dependencyOrderFailures(deep, replanned, applied(replanned, map[string]v1.StackStatus{"vpc": v1.StackApplied, "eks": v1.StackNoop}),
		subsetPredecessors(deep, all, []string{"dns"}), nil, head),
		"a no-op plan made before a predecessor changed its outputs through a stack replanned to a no-op")

	failedPlan := view(map[string]store.RunStack{"eks": {Status: v1.StackFailed, Reasons: []v1.Reason{v1.ReasonDependent}}})
	assert.Equal(t, []report.GateFailure{
		failure("apps", "depends on `eks`, which this pull request affects and which is not applied at abc1234; name it in the same comment or apply it first"),
	}, run(failedPlan, applied(failedPlan, map[string]v1.StackStatus{"vpc": v1.StackApplied}), "apps"),
		"a predecessor whose plan failed is not a no-op")

	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	first, second := uuid.New(), uuid.New()
	replannedLater := func(v planView, late ...string) planView {
		v.runs = []store.Run{{ID: second, CreatedAt: at.Add(2 * time.Hour)}, {ID: first, CreatedAt: at}}
		for key, rs := range v.stored {
			rs.RunID = first
			if slices.Contains(late, key) {
				rs.RunID = second
			}
			v.stored[key] = rs
		}
		return v
	}
	refreshed := replannedLater(view(map[string]store.RunStack{
		"vpc": planned(outputs, v1.ReasonChanged),
		"eks": planned(&v1.PlanSummary{}, v1.ReasonDependent),
	}), "eks")
	vpcFinished := func(finished time.Time) applyView {
		v := applied(refreshed, map[string]v1.StackStatus{"vpc": v1.StackApplied})
		for i := range v.rows {
			if v.rows[i].Key == "vpc" {
				v.rows[i].FinishedAt = &finished
			}
		}
		return v
	}
	assert.Empty(t, run(refreshed, vpcFinished(at.Add(time.Hour)), "apps"),
		"a no-op plan made after a predecessor changed its outputs")
	assert.Equal(t, []report.GateFailure{
		failure("apps", "depends on `eks`, which this pull request affects and which is not applied at abc1234; name it in the same comment or apply it first"),
	}, run(refreshed, vpcFinished(at.Add(3*time.Hour)), "apps"),
		"a no-op plan made before a predecessor applied its output changes")
	assert.Equal(t, []report.GateFailure{
		failure("apps", "depends on `eks`, which this pull request affects and which is not applied at abc1234; name it in the same comment or apply it first"),
	}, run(refreshed, vpcFinished(at.Add(time.Hour)), "vpc", "apps"),
		"a no-op plan that a predecessor named in the same comment changes the outputs of again")

	intermediate := func(late ...string) planView {
		return replannedLater(view(map[string]store.RunStack{
			"vpc":  planned(outputs, v1.ReasonChanged),
			"eks":  planned(&v1.PlanSummary{}, v1.ReasonDependent),
			"apps": planned(&v1.PlanSummary{}, v1.ReasonDependent),
		}), late...)
	}
	assert.Equal(t, []report.GateFailure{
		failure("dns", "depends on `apps`, which this pull request affects and which is not applied at abc1234; name it in the same comment or apply it first"),
	}, dependencyOrderFailures(deep, intermediate("eks"), vpcFinished(at.Add(time.Hour)), subsetPredecessors(deep, all, []string{"dns"}), nil, head),
		"a no-op plan made before a predecessor changed its outputs through a no-op stack planned again since")
	assert.Empty(t, dependencyOrderFailures(deep, intermediate("eks", "apps"), vpcFinished(at.Add(time.Hour)), subsetPredecessors(deep, all, []string{"dns"}), nil, head),
		"no-op plans made after a predecessor changed its outputs through a no-op stack")

	vpcPlannedAgain := view(map[string]store.RunStack{
		"vpc": planned(&v1.PlanSummary{}, v1.ReasonChanged),
		"eks": planned(&v1.PlanSummary{}, v1.ReasonDependent),
	})
	assert.Equal(t, []report.GateFailure{
		failure("apps", "depends on `eks`, which this pull request affects and which is not applied at abc1234; name it in the same comment or apply it first"),
	}, run(vpcPlannedAgain, applied(stale, map[string]v1.StackStatus{"vpc": v1.StackApplied}), "apps"),
		"a predecessor planned again after it applied its output changes")

	vpcChangesOutputsNow := view(map[string]store.RunStack{
		"vpc": planned(outputs, v1.ReasonChanged),
		"eks": planned(&v1.PlanSummary{}, v1.ReasonDependent),
	})
	assert.Equal(t, []report.GateFailure{
		failure("apps", "depends on `eks`, which this pull request affects and which is not applied at abc1234; name it in the same comment or apply it first"),
	}, run(vpcChangesOutputsNow, applied(noop, map[string]v1.StackStatus{"vpc": v1.StackApplied}), "vpc", "apps"),
		"a named predecessor whose new plan changes outputs after an earlier apply that did not")

	firstApply := at.Add(time.Hour)
	vpcAppliedTwice := replannedLater(view(map[string]store.RunStack{
		"vpc": planned(&v1.PlanSummary{}, v1.ReasonChanged),
		"eks": planned(&v1.PlanSummary{}, v1.ReasonDependent),
	}))
	reapplied := vpcFinished(at.Add(3 * time.Hour))
	for i := range reapplied.rows {
		reapplied.rows[i].Summary = &v1.PlanSummary{}
	}
	reapplied.history = []store.RunStack{{Key: "vpc", Status: v1.StackApplied, Summary: outputs, FinishedAt: &firstApply}}
	assert.Equal(t, []report.GateFailure{
		failure("apps", "depends on `eks`, which this pull request affects and which is not applied at abc1234; name it in the same comment or apply it first"),
	}, run(vpcAppliedTwice, reapplied, "apps"),
		"an earlier apply of a predecessor changed outputs after the no-op plan, and a later apply of it did not")

	eksFailed := func(finished time.Time) applyView {
		v := vpcFinished(at.Add(time.Hour))
		for i := range v.rows {
			if v.rows[i].Key == "eks" {
				v.rows[i].Status, v.rows[i].FinishedAt = v1.StackFailed, &finished
			}
		}
		return v
	}
	assert.Equal(t, []report.GateFailure{
		failure("apps", "depends on `eks`, which this pull request affects and which is not applied at abc1234; name it in the same comment or apply it first"),
	}, run(refreshed, eksFailed(at.Add(3*time.Hour)), "apps"),
		"a no-op plan does not outweigh a later failed apply of the same stack")
	assert.Empty(t, run(refreshed, eksFailed(at.Add(90*time.Minute)), "apps"),
		"a no-op plan made after a failed apply of the same stack")
}

func TestMembershipRefusal(t *testing.T) {
	const tail = "; the App needs the Members: Read permission for apply.allowed_teams"
	assert.Equal(t, `team membership could not be checked (GitHub: "Resource not accessible by integration")`+tail,
		membershipRefusal(&gh.APIError{Status: 403, Message: "Resource not accessible by integration"}, "apply.allowed_teams"))
	assert.Equal(t, "team membership could not be checked (GitHub: \"Although you appear to have the correct authorization credentials, the \\`acme\\` organization has enabled OAuth App access restrictions\")"+tail,
		membershipRefusal(&gh.APIError{Status: 403, Message: "Although you appear to have the correct authorization credentials, the `acme` organization has enabled OAuth App access restrictions"}, "apply.allowed_teams"),
		"GitHub's message is escaped for the comment")
	assert.Equal(t, "team membership could not be checked"+tail, membershipRefusal(&gh.APIError{Status: 403}, "apply.allowed_teams"))
	assert.Equal(t, "team membership could not be checked; the App needs the Members: Read permission for apply.break_glass.teams",
		membershipRefusal(&gh.APIError{Status: 403}, "apply.break_glass.teams"))
}
