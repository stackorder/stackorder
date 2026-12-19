//go:build integration

package runs_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/store"
)

const renamedName = "acme/platform-infra"

func (e *env) renameOnGitHub(installationID int64, account, to string) {
	e.t.Helper()
	e.gh.SetRepo(to, gh.Repository{ID: repoID, DefaultBranch: "main", Private: true})
	e.gh.AddInstallation(installationID, account, to)
	e.gh.SetRef(to, "heads/main", mainSHA)
	e.gh.SetCollaboratorPermission(to, applier, "write")
}

func (e *env) saveDefaultGraph() {
	e.t.Helper()
	g := testGraph(mainSHA)
	gid, _, err := e.st.SaveGraph(e.ctx, repoID, &g)
	require.NoError(e.t, err)
	_, err = e.st.SetDefaultGraph(e.ctx, repoID, gid)
	require.NoError(e.t, err)
}

func (e *env) hasDefaultGraph() bool {
	e.t.Helper()
	_, _, err := e.st.GetDefaultGraph(e.ctx, repoID)
	if err != nil {
		require.ErrorIs(e.t, err, store.ErrNotFound)
		return false
	}
	return true
}

func TestIssueCommentFollowsARename(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.renameOnGitHub(instID, "acme", renamedName)

	ev := e.gh.IssueCommentEvent(renamedName, 7, "stackorder help", applier)
	require.NoError(t, e.svc.HandleIssueComment(e.ctx, ev))

	assert.Equal(t, []string{gh.ReactionEyes}, e.gh.Reactions(ev.Comment.ID), "a command under the new name is answered")
	assert.Equal(t, renamedName, e.storedRepo().FullName, "the delivery's name is recorded")
	_, err := e.st.GetRepoByName(e.ctx, renamedName)
	require.NoError(t, err)
}

func TestPullRequestDeliveryFollowsARename(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.renameOnGitHub(instID, "acme", renamedName)

	ev := e.gh.PullRequestEvent("closed", renamedName, gh.PullRequest{Number: 7, HeadSHA: headSHA, BaseRef: "main"})
	ev.Repository.DefaultBranch = "trunk"
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, ev))

	got := e.storedRepo()
	assert.Equal(t, renamedName, got.FullName, "the delivery's name is recorded")
	assert.Equal(t, "trunk", got.DefaultBranch, "a default branch change does not write the old name back")
	assert.Equal(t, instID, got.InstallationID)
}

func TestRepositoryEventFollowsARenameAndATransfer(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.saveDefaultGraph()

	renamed := repositoryEvent("renamed", false)
	renamed.Repository.FullName = renamedName
	require.NoError(t, e.svc.HandleRepository(e.ctx, renamed))
	assert.Equal(t, renamedName, e.storedRepo().FullName)

	_, err := e.st.UpsertInstallation(e.ctx, store.Installation{ID: 2, Account: "globex", AccountType: "Organization"})
	require.NoError(t, err)
	transferred := repositoryEvent("transferred", false)
	transferred.Installation = &gh.Installation{ID: 2}
	transferred.Repository.FullName = "globex/infra"
	require.NoError(t, e.svc.HandleRepository(e.ctx, transferred))
	got := e.storedRepo()
	assert.Equal(t, "globex/infra", got.FullName)
	assert.Equal(t, int64(2), got.InstallationID, "a transfer moves the repository to the receiving installation")
	assert.Equal(t, "globex", got.Account)
	assert.NotNil(t, got.Config, "a transfer keeps the stored configuration")
	assert.True(t, e.hasDefaultGraph(), "a transfer keeps the history")

	unknown := repositoryEvent("transferred", false)
	unknown.Installation = &gh.Installation{ID: 3}
	unknown.Repository.FullName = "initech/infra"
	require.NoError(t, e.svc.HandleRepository(e.ctx, unknown))
	got = e.storedRepo()
	assert.Equal(t, "initech/infra", got.FullName)
	assert.Equal(t, int64(2), got.InstallationID, "an installation the server does not know is left to its own deliveries")

	stranger := repositoryEvent("renamed", false)
	stranger.Repository = &gh.Repository{ID: 999, FullName: "acme/stranger"}
	require.NoError(t, e.svc.HandleRepository(e.ctx, stranger))
	_, err = e.st.GetRepo(e.ctx, 999)
	require.ErrorIs(t, err, store.ErrNotFound, "a rename of an unknown repository records nothing")
}

func TestRecreatedRepositoryDoesNotUseTheDeletedOne(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.saveDefaultGraph()
	const recreatedID = int64(900)
	e.gh.SetRepo(repoName, gh.Repository{ID: recreatedID, DefaultBranch: "main", Private: true})
	requests := len(e.gh.Requests())

	comment := e.gh.IssueCommentEvent(repoName, 7, "stackorder plan", applier)
	require.Equal(t, recreatedID, comment.Repository.ID)
	require.NoError(t, e.svc.HandleIssueComment(e.ctx, comment))
	pr := e.gh.PullRequestEvent("synchronize", repoName, gh.PullRequest{Number: 7, HeadSHA: headSHA, BaseRef: "main"})
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, pr))
	push := &gh.PushEvent{EventCommon: pr.EventCommon, Ref: "refs/heads/main", After: newHeadSHA}
	push.Action = ""
	require.NoError(t, e.svc.HandlePush(e.ctx, push))

	assert.Len(t, e.gh.Requests(), requests, "events of the recreated repository reach nothing of the deleted one")
	assert.Empty(t, e.gh.Reactions(comment.Comment.ID))
	assert.Empty(t, e.gh.Dispatches())
	runsOf, _, err := e.st.ListRuns(e.ctx, store.RunFilter{RepoID: repoID})
	require.NoError(t, err)
	assert.Empty(t, runsOf)
	stored := e.storedRepo()
	assert.Equal(t, repoName, stored.FullName)
	assert.Equal(t, mainSHA, stored.ConfigSHA)
}

func TestTransferBetweenInstallationsKeepsTheRepository(t *testing.T) {
	added := func() *gh.InstallationRepositoriesEvent {
		return &gh.InstallationRepositoriesEvent{
			EventCommon:       gh.EventCommon{Action: "added", Installation: &gh.Installation{ID: 2, Account: gh.User{Login: "globex", Type: "Organization"}}},
			RepositoriesAdded: []gh.Repository{{ID: repoID, FullName: "globex/infra", DefaultBranch: "main", Private: true}},
		}
	}
	removed := func() *gh.InstallationRepositoriesEvent {
		return &gh.InstallationRepositoriesEvent{
			EventCommon:         gh.EventCommon{Action: "removed", Installation: &gh.Installation{ID: instID, Account: gh.User{Login: "acme", Type: "Organization"}}},
			RepositoriesRemoved: []gh.Repository{{ID: repoID, FullName: repoName}},
		}
	}
	deleted := func() *gh.RepositoryEvent {
		ev := repositoryEvent("deleted", false)
		ev.Repository.FullName = "globex/infra"
		return ev
	}

	t.Run("added before removed keeps the history", func(t *testing.T) {
		e := newEnv(t, baseConfig())
		e.saveDefaultGraph()
		e.renameOnGitHub(2, "globex", "globex/infra")

		require.NoError(t, e.svc.HandleInstallationRepositories(e.ctx, added()))
		require.NoError(t, e.svc.HandleInstallationRepositories(e.ctx, removed()))
		require.NoError(t, e.svc.HandleRepository(e.ctx, deleted()))

		got := e.storedRepo()
		assert.Equal(t, int64(2), got.InstallationID)
		assert.Equal(t, "globex/infra", got.FullName)
		assert.True(t, e.hasDefaultGraph(), "a removal from the old installation keeps the history")
	})

	t.Run("removed before added records the repository under the new installation", func(t *testing.T) {
		e := newEnv(t, baseConfig())
		e.saveDefaultGraph()
		e.renameOnGitHub(2, "globex", "globex/infra")

		require.NoError(t, e.svc.HandleInstallationRepositories(e.ctx, removed()))
		require.NoError(t, e.svc.HandleInstallationRepositories(e.ctx, added()))

		got := e.storedRepo()
		assert.Equal(t, int64(2), got.InstallationID)
		assert.Equal(t, "globex/infra", got.FullName)
	})

	t.Run("a transferred delivery before the removal keeps the history", func(t *testing.T) {
		e := newEnv(t, baseConfig())
		e.saveDefaultGraph()
		_, err := e.st.UpsertInstallation(e.ctx, store.Installation{ID: 2, Account: "globex", AccountType: "Organization"})
		require.NoError(t, err)
		transferred := repositoryEvent("transferred", false)
		transferred.Installation = &gh.Installation{ID: 2}
		transferred.Repository.FullName = "globex/infra"

		require.NoError(t, e.svc.HandleRepository(e.ctx, transferred))
		require.NoError(t, e.svc.HandleInstallationRepositories(e.ctx, removed()))

		got := e.storedRepo()
		assert.Equal(t, int64(2), got.InstallationID)
		assert.True(t, e.hasDefaultGraph())
	})
}
