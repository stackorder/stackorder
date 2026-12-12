package runs

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/stackorder/stackorder/internal/gh"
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
