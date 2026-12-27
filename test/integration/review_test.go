//go:build integration

package integration

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stackorder/stackorder/internal/gh"
)

func TestApproveAndApplyInOneReview(t *testing.T) {
	e := shared(t)
	f := newFixture(t, e, "review-apply")
	ev := f.openPR(30, f.co.head, "feature/vpc-subnet")
	f.plan(ev)
	review := f.e.GH.PullRequestReviewEvent("submitted", f.name, ev.Number, gh.Review{
		User: gh.User{Login: reviewer, Type: "User"}, State: gh.ReviewApproved, CommitID: f.co.head, Body: "LGTM\n\n" + applyCommand,
	})
	f.deliver(gh.EventPullRequestReview, review)
	all := f.dispatches("")
	require.NotEmpty(t, all, "the approving review's own apply passes require_approvals and is dispatched")
	f.waitDispatches(all[0].Inputs["run_id"], 0, len(all))
	assert.ElementsMatch(t, []string{prodVPC, stagingVPC}, keysOf(f.locks()))
}

func TestCommandInReviewComment(t *testing.T) {
	e := shared(t)
	f := newFixture(t, e, "review-comment-command")
	ev := f.openPR(31, f.co.head, "feature/vpc-subnet")
	f.plan(ev)
	f.approve(ev.Number, reviewer, f.co.head)
	rc := f.e.GH.PullRequestReviewCommentEvent(f.name, ev.Number, applyCommand, applier)
	f.deliver(gh.EventPullRequestReviewComment, rc)
	assert.Equal(t, []string{gh.ReactionEyes, gh.ReactionRocket}, f.e.GH.ReviewCommentReactions(rc.Comment.ID))
	require.NotEmpty(t, f.dispatches(""), "the apply is dispatched")
}
