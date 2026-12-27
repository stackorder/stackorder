//go:build integration

package runs_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/store"
)

func (e *env) review(pr int, login, state, body string) *gh.PullRequestReviewEvent {
	e.t.Helper()
	ev := e.gh.PullRequestReviewEvent("submitted", repoName, pr, gh.Review{
		User: gh.User{Login: login, Type: "User"}, State: state, CommitID: headSHA, Body: body,
	})
	require.NoError(e.t, e.svc.HandlePullRequestReview(e.ctx, ev))
	return ev
}

func (e *env) applyRunCount(pr int) int {
	e.t.Helper()
	runs, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID, PRNumber: pr, Mode: v1.ModeApply})
	require.NoError(e.t, err)
	return len(runs)
}

func helpReplies(comments []string) int {
	n := 0
	for _, c := range comments {
		if strings.HasPrefix(c, "**Stackorder commands**") {
			n++
		}
	}
	return n
}

func TestReviewBodyCommandCountsItsOwnApproval(t *testing.T) {
	cfg := baseConfig()
	cfg.Apply.RequireApprovals = 1
	e := newEnv(t, cfg)
	e.planned(7, headSHA)

	e.review(7, applier, gh.ReviewCommented, "Looks right.\n\nstackorder apply")
	assert.Contains(t, e.lastComment(7), "0 of 1 required approvals on the head commit 3333333", "a commenting review runs its command, and the gate refuses it")
	assert.Zero(t, e.applyRunCount(7))

	before := len(e.gh.Dispatches())
	ev := e.review(7, applier, gh.ReviewApproved, "LGTM\n\nstackorder apply")
	require.Equal(t, 1, e.applyRunCount(7), "the approving review satisfies require_approvals for its own apply")
	assert.Greater(t, len(e.gh.Dispatches()), before)
	assert.Equal(t, applier, e.applyRun(7).RequestedBy)

	var accepted []store.AuditEntry
	for _, a := range e.audit("command") {
		if a.Details["accepted"] == true {
			accepted = append(accepted, a)
		}
	}
	require.Len(t, accepted, 1)
	assert.Equal(t, applier, accepted[0].Actor)
	assert.Equal(t, "review", accepted[0].Details["source"])
	assert.EqualValues(t, ev.Review.ID, accepted[0].Details["review_id"])
	assert.NotContains(t, accepted[0].Details, "comment_id")
	assert.Empty(t, e.gh.Reactions(ev.Review.ID), "a review has no reactions")

	require.NoError(t, e.svc.HandlePullRequestReview(e.ctx, ev))
	assert.Equal(t, 1, e.applyRunCount(7), "a redelivered review runs its command once")
}

func TestReviewBodyCommandIgnoredLikeAComment(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)
	e.gh.SetCollaboratorPermission(repoName, "reader", "read")
	n := len(e.comments(7))

	e.review(7, "reader", gh.ReviewApproved, "stackorder apply")
	assert.Len(t, e.comments(7), n, "a reviewer without push permission gets no answer")
	ignored := e.audit("command_ignored")
	require.Len(t, ignored, 1)
	assert.Equal(t, "no write permission", ignored[0].Details["reason"])
	assert.Equal(t, "review", ignored[0].Details["source"])

	e.review(7, "renovate[bot]", gh.ReviewApproved, "stackorder apply")
	ignored = e.audit("command_ignored")
	require.Len(t, ignored, 2)
	assert.Equal(t, "bot sender", ignored[0].Details["reason"])

	e.review(7, applier, gh.ReviewApproved, "LGTM")
	e.review(7, applier, gh.ReviewCommented, "```\nstackorder apply\n```")
	for _, action := range []string{"edited", "dismissed"} {
		ev := e.gh.PullRequestReviewEvent(action, repoName, 7, gh.Review{User: gh.User{Login: applier}, State: gh.ReviewApproved, CommitID: headSHA, Body: "stackorder apply"})
		require.NoError(t, e.svc.HandlePullRequestReview(e.ctx, ev))
	}
	assert.Len(t, e.comments(7), n, "a review without a command, an edited review and a dismissed one run nothing")
	assert.Empty(t, e.audit("command"))
	assert.Zero(t, e.applyRunCount(7))

	e.review(7, applier, gh.ReviewCommented, "stackorder frobnicate")
	assert.Equal(t, 1, helpReplies(e.comments(7)), "an unknown verb in a review gets the help text")
}

func TestReviewCommentCommand(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, headSHA)

	ev := e.gh.PullRequestReviewCommentEvent(repoName, 7, "stackorder apply", applier)
	require.NoError(t, e.svc.HandlePullRequestReviewComment(e.ctx, ev))
	require.Equal(t, 1, e.applyRunCount(7))
	assert.Equal(t, []string{gh.ReactionEyes, gh.ReactionRocket}, e.gh.ReviewCommentReactions(ev.Comment.ID))
	cmds := e.audit("command")
	require.Len(t, cmds, 1)
	assert.Equal(t, "review_comment", cmds[0].Details["source"])
	assert.EqualValues(t, ev.Comment.ID, cmds[0].Details["review_comment_id"])

	require.NoError(t, e.svc.HandlePullRequestReviewComment(e.ctx, ev))
	assert.Len(t, e.audit("command"), 1, "a redelivered review comment runs once")

	for _, action := range []string{"edited", "deleted"} {
		other := e.gh.PullRequestReviewCommentEvent(repoName, 7, "stackorder help", applier)
		other.Action = action
		require.NoError(t, e.svc.HandlePullRequestReviewComment(e.ctx, other))
	}
	assert.Zero(t, helpReplies(e.comments(7)), "only a created review comment runs")
}

func TestCommandSourcesHaveSeparateIDs(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)

	cm := e.comment(7, applier, "stackorder help")
	require.Equal(t, 1, helpReplies(e.comments(7)))

	rev := e.gh.PullRequestReviewEvent("submitted", repoName, 7, gh.Review{ID: cm.ID, User: gh.User{Login: applier}, State: gh.ReviewCommented, Body: "stackorder help"})
	require.NoError(t, e.svc.HandlePullRequestReview(e.ctx, rev))
	assert.Equal(t, 2, helpReplies(e.comments(7)), "a review with an issue comment's id still runs")

	rc := e.gh.PullRequestReviewCommentEvent(repoName, 7, "stackorder help", applier)
	rc.Comment.ID = cm.ID
	require.NoError(t, e.svc.HandlePullRequestReviewComment(e.ctx, rc))
	assert.Equal(t, 3, helpReplies(e.comments(7)), "a review comment with an issue comment's id still runs")

	redelivered := e.gh.IssueCommentEvent(repoName, 7, "stackorder help", applier)
	redelivered.Comment.ID = cm.ID
	require.NoError(t, e.svc.HandleIssueComment(e.ctx, redelivered))
	assert.Equal(t, 3, helpReplies(e.comments(7)), "the issue comment itself still runs once")
}
