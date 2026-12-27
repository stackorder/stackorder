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

	audited, replies := len(e.audit("command")), len(e.comments(7))
	require.NoError(t, e.svc.HandlePullRequestReview(e.ctx, ev))
	assert.Equal(t, 1, e.applyRunCount(7), "a redelivered review runs its command once")
	assert.Len(t, e.audit("command"), audited, "a redelivered review is not audited again")
	assert.Len(t, e.comments(7), replies, "a redelivered review gets no reply")
}

func TestReviewApplyOnStaleCommitRefused(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, newHeadSHA)

	e.review(7, applier, gh.ReviewApproved, "stackorder apply")
	assert.Contains(t, e.lastComment(7), "It was given on 3333333, but the head of the pull request is now 4444444")
	assert.Zero(t, e.applyRunCount(7), "an apply asked for in a review of an older commit starts nothing")

	rc := e.gh.PullRequestReviewCommentEvent(repoName, 7, "stackorder apply", applier)
	rc.Comment.CommitID, rc.Comment.OriginalCommitID = headSHA, headSHA
	require.NoError(t, e.svc.HandlePullRequestReviewComment(e.ctx, rc))
	assert.Contains(t, e.lastComment(7), "It was given on 3333333")
	assert.Zero(t, e.applyRunCount(7), "an apply asked for on the diff of an older commit starts nothing")
	assert.Equal(t, []string{gh.ReactionEyes}, e.gh.ReviewCommentReactions(rc.Comment.ID))

	moved := e.gh.PullRequestReviewCommentEvent(repoName, 7, "stackorder apply", applier)
	moved.Comment.OriginalCommitID = headSHA
	require.NoError(t, e.svc.HandlePullRequestReviewComment(e.ctx, moved))
	assert.Equal(t, newHeadSHA, moved.Comment.CommitID)
	assert.Contains(t, e.lastComment(7), "It was given on 3333333")
	assert.Zero(t, e.applyRunCount(7), "a pending comment GitHub moved to the head still names the commit it was written on")

	ev := e.gh.PullRequestReviewEvent("submitted", repoName, 7, gh.Review{
		User: gh.User{Login: applier, Type: "User"}, State: gh.ReviewApproved, CommitID: newHeadSHA, Body: "stackorder apply",
	})
	require.NoError(t, e.svc.HandlePullRequestReview(e.ctx, ev))
	assert.Equal(t, 1, e.applyRunCount(7), "a review of the head commit applies")
}

func TestReviewReplyJudgedByItsReviewCommit(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.planned(7, newHeadSHA)
	reply := func(reviewCommit, threadCommit string) *gh.PullRequestReviewCommentEvent {
		rev := e.gh.PullRequestReviewEvent("submitted", repoName, 7, gh.Review{User: gh.User{Login: applier, Type: "User"}, State: gh.ReviewCommented, CommitID: reviewCommit})
		ev := e.gh.PullRequestReviewCommentEvent(repoName, 7, "stackorder apply", applier)
		ev.Comment.InReplyToID, ev.Comment.PullRequestReviewID = ev.Comment.ID-1, rev.Review.ID
		ev.Comment.CommitID, ev.Comment.OriginalCommitID = threadCommit, threadCommit
		require.NoError(t, e.svc.HandlePullRequestReviewComment(e.ctx, ev))
		return ev
	}

	reply(headSHA, newHeadSHA)
	assert.Contains(t, e.lastComment(7), "It was given on 3333333, but the head of the pull request is now 4444444")
	assert.Zero(t, e.applyRunCount(7), "a reply in a review of an older commit starts nothing, whatever commit its thread is on")

	reply(newHeadSHA, headSHA)
	assert.Equal(t, 1, e.applyRunCount(7), "a reply in a review of the head commit applies, though its thread started on an older commit")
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

func TestReviewWaiverOnStaleCommitRefused(t *testing.T) {
	e := newWaiveEnv(t, waiveConfig())
	runID := e.plannedGraphWith(7, testGraph(newHeadSHA), failPolicy(e))

	e.review(7, checkOwner, gh.ReviewCommented, "stackorder waive policy -- accepted on the reviewed commit")
	assert.Contains(t, e.lastComment(7), "It was given on 3333333, but the head of the pull request is now 4444444")

	rc := e.gh.PullRequestReviewCommentEvent(repoName, 7, "stackorder waive policy -- accepted on the reviewed commit", checkOwner)
	rc.Comment.CommitID, rc.Comment.OriginalCommitID = headSHA, headSHA
	require.NoError(t, e.svc.HandlePullRequestReviewComment(e.ctx, rc))
	assert.Contains(t, e.lastComment(7), "It was given on 3333333")
	assert.Nil(t, vpcPolicy(e, runID).Waiver, "a waiver written on an older commit waives nothing on the head")
	assert.Empty(t, e.audit("waive_check"))

	e.comment(7, checkOwner, "stackorder waive policy -- accepted")
	assert.NotNil(t, vpcPolicy(e, runID).Waiver, "a conversation comment names no commit and waives the head")
}

func TestReviewCommandFromReadOnlyReviewerIgnored(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.gh.SetCollaboratorPermission(repoName, "reader", "read")
	e.planned(7, headSHA)
	before, dispatched := len(e.comments(7)), len(e.gh.Dispatches())

	ev := e.review(7, "reader", gh.ReviewApproved, "LGTM\n\nstackorder apply")
	assert.Zero(t, e.applyRunCount(7), "a review from someone without push permission starts no apply")
	assert.Len(t, e.gh.Dispatches(), dispatched)
	assert.Len(t, e.comments(7), before, "a command from someone without push permission gets no reply")
	assert.Empty(t, e.audit("command"))
	ignored := e.audit("command_ignored")
	require.Len(t, ignored, 1)
	assert.Equal(t, "reader", ignored[0].Actor)
	assert.Equal(t, "no write permission", ignored[0].Details["reason"])
	assert.Equal(t, "review", ignored[0].Details["source"])
	assert.EqualValues(t, ev.Review.ID, ignored[0].Details["review_id"])
}
