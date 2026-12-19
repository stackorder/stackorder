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
	e.gh.AddInstallation(installationID, account)
	e.gh.RenameRepo(repoName, to, installationID)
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

func TestPullRequestDeliveryFollowsATransfer(t *testing.T) {
	e := newEnv(t, baseConfig())
	_, err := e.st.UpsertInstallation(e.ctx, store.Installation{ID: 2, Account: "globex", AccountType: "Organization"})
	require.NoError(t, err)
	e.renameOnGitHub(2, "globex", "globex/infra")

	ev := e.gh.PullRequestEvent("closed", "globex/infra", gh.PullRequest{Number: 7, HeadSHA: headSHA, BaseRef: "main"})
	require.Equal(t, int64(2), ev.InstallationID())
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, ev))

	got := e.storedRepo()
	assert.Equal(t, "globex/infra", got.FullName, "the name is read through the delivery's installation")
	assert.Equal(t, int64(2), got.InstallationID, "the delivery's installation is recorded")
}

func TestRepositoryEventFollowsARenameAndATransfer(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.saveDefaultGraph()

	e.renameOnGitHub(instID, "acme", renamedName)
	renamed := repositoryEvent("renamed", false)
	renamed.Repository.FullName = renamedName
	require.NoError(t, e.svc.HandleRepository(e.ctx, renamed))
	assert.Equal(t, renamedName, e.storedRepo().FullName)

	_, err := e.st.UpsertInstallation(e.ctx, store.Installation{ID: 2, Account: "globex", AccountType: "Organization"})
	require.NoError(t, err)
	e.gh.AddInstallation(2, "globex")
	e.gh.RenameRepo(renamedName, "globex/infra", 2)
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

	e.gh.AddInstallation(3, "initech")
	e.gh.RenameRepo("globex/infra", "initech/infra", 3)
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
		e.renameOnGitHub(2, "globex", "globex/infra")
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

func TestStaleDeliveriesAndTokensKeepTheCurrentName(t *testing.T) {
	e := newEnv(t, baseConfig())
	const recreatedID = int64(900)
	e.renameOnGitHub(instID, "acme", renamedName)
	current := e.gh.PullRequestEvent("closed", renamedName, gh.PullRequest{Number: 7, HeadSHA: headSHA, BaseRef: "main"})
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, current))
	require.Equal(t, renamedName, e.storedRepo().FullName)

	e.gh.SetRepo(repoName, gh.Repository{ID: recreatedID, DefaultBranch: "main", Private: true})
	e.gh.AddInstallation(instID, "acme", repoName)
	_, err := e.st.UpsertRepo(e.ctx, store.RepoParams{ID: recreatedID, InstallationID: instID, FullName: repoName, DefaultBranch: "main", Private: true})
	require.NoError(t, err)

	stale := e.gh.PullRequestEvent("closed", renamedName, gh.PullRequest{Number: 7, HeadSHA: headSHA, BaseRef: "main"})
	stale.Repository.FullName = repoName
	require.NoError(t, e.svc.HandlePullRequest(e.ctx, stale))
	renamed := repositoryEvent("renamed", false)
	require.NoError(t, e.svc.HandleRepository(e.ctx, renamed))
	got, err := e.svc.FollowRepoName(e.ctx, e.storedRepo(), repoName)
	require.NoError(t, err)

	assert.Equal(t, renamedName, got.FullName, "a token issued before the rename does not restore the old name")
	assert.Equal(t, renamedName, e.storedRepo().FullName, "a delivery sent before the rename does not restore the old name")
	other, err := e.st.GetRepo(e.ctx, recreatedID)
	require.NoError(t, err)
	assert.Equal(t, repoName, other.FullName, "the repository that took the old name keeps it")
}

func TestRenamesDeliveredOutOfOrderLeaveTheLatestName(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.renameOnGitHub(instID, "acme", renamedName)
	e.gh.RenameRepo(renamedName, "acme/platform", 0)

	latest := repositoryEvent("renamed", false)
	latest.Repository.FullName = "acme/platform"
	earlier := repositoryEvent("renamed", false)
	earlier.Repository.FullName = renamedName
	require.NoError(t, e.svc.HandleRepository(e.ctx, latest))
	require.NoError(t, e.svc.HandleRepository(e.ctx, earlier))
	assert.Equal(t, "acme/platform", e.storedRepo().FullName)

	e2 := newEnv(t, baseConfig())
	e2.renameOnGitHub(instID, "acme", "acme/platform")
	require.NoError(t, e2.svc.HandleRepository(e2.ctx, earlier))
	assert.Equal(t, "acme/platform", e2.storedRepo().FullName, "a rename is recorded under the name GitHub gives the repository now")
}

func TestStaleTransferKeepsTheCurrentInstallation(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.saveDefaultGraph()
	_, err := e.st.UpsertInstallation(e.ctx, store.Installation{ID: 2, Account: "globex", AccountType: "Organization"})
	require.NoError(t, err)
	e.gh.AddInstallation(2, "globex")

	transferred := repositoryEvent("transferred", false)
	transferred.Installation = &gh.Installation{ID: 2}
	transferred.Repository.FullName = "globex/infra"
	require.NoError(t, e.svc.HandleRepository(e.ctx, transferred))
	removed := &gh.InstallationRepositoriesEvent{
		EventCommon:         gh.EventCommon{Action: "removed", Installation: &gh.Installation{ID: 2, Account: gh.User{Login: "globex", Type: "Organization"}}},
		RepositoriesRemoved: []gh.Repository{{ID: repoID, FullName: "globex/infra"}},
	}
	require.NoError(t, e.svc.HandleInstallationRepositories(e.ctx, removed))

	got := e.storedRepo()
	assert.Equal(t, repoName, got.FullName, "a transfer the repository has since been moved back from is not recorded")
	assert.Equal(t, instID, got.InstallationID)
	assert.True(t, e.hasDefaultGraph(), "the removal from the obsolete installation keeps the history")
}

func TestRenamedDeliveryFromTheReceivingInstallationRecordsTheTransfer(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.saveDefaultGraph()
	_, err := e.st.UpsertInstallation(e.ctx, store.Installation{ID: 2, Account: "globex", AccountType: "Organization"})
	require.NoError(t, err)
	e.renameOnGitHub(2, "globex", "globex/infra")
	e.gh.RenameRepo("globex/infra", "globex/platform", 0)

	renamed := repositoryEvent("renamed", false)
	renamed.Installation = &gh.Installation{ID: 2}
	renamed.Repository.FullName = "globex/platform"
	require.NoError(t, e.svc.HandleRepository(e.ctx, renamed))
	removed := &gh.InstallationRepositoriesEvent{
		EventCommon:         gh.EventCommon{Action: "removed", Installation: &gh.Installation{ID: instID, Account: gh.User{Login: "acme", Type: "Organization"}}},
		RepositoriesRemoved: []gh.Repository{{ID: repoID, FullName: repoName}},
	}
	require.NoError(t, e.svc.HandleInstallationRepositories(e.ctx, removed))

	got := e.storedRepo()
	assert.Equal(t, "globex/platform", got.FullName)
	assert.Equal(t, int64(2), got.InstallationID, "the rename is read through the installation that delivered it")
	assert.True(t, e.hasDefaultGraph(), "the removal from the old installation keeps the history")
}

func TestTransferDoesNotReuseACachedPermission(t *testing.T) {
	e := newEnv(t, baseConfig())
	before := e.gh.IssueCommentEvent(repoName, 7, "stackorder help", applier)
	require.NoError(t, e.svc.HandleIssueComment(e.ctx, before))
	require.Equal(t, []string{gh.ReactionEyes}, e.gh.Reactions(before.Comment.ID))

	_, err := e.st.UpsertInstallation(e.ctx, store.Installation{ID: 2, Account: "globex", AccountType: "Organization"})
	require.NoError(t, err)
	e.renameOnGitHub(2, "globex", "globex/infra")
	e.gh.SetCollaboratorPermission("globex/infra", applier, "read")

	after := e.gh.IssueCommentEvent("globex/infra", 7, "stackorder help", applier)
	require.Equal(t, int64(2), after.InstallationID())
	require.NoError(t, e.svc.HandleIssueComment(e.ctx, after))

	assert.Equal(t, int64(2), e.storedRepo().InstallationID)
	assert.Empty(t, e.gh.Reactions(after.Comment.ID), "the permission is checked again under the receiving installation")
}

func TestStaleTransferOfAPublicRepositoryKeepsTheCurrentInstallation(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.gh.SetRepo(repoName, gh.Repository{ID: repoID, DefaultBranch: "main"})
	_, err := e.st.UpsertInstallation(e.ctx, store.Installation{ID: 2, Account: "globex", AccountType: "Organization"})
	require.NoError(t, err)
	e.gh.AddInstallation(2, "globex")

	transferred := repositoryEvent("transferred", false)
	transferred.Installation = &gh.Installation{ID: 2}
	transferred.Repository.FullName = "globex/infra"
	require.NoError(t, e.svc.HandleRepository(e.ctx, transferred))

	got := e.storedRepo()
	assert.Equal(t, repoName, got.FullName)
	assert.Equal(t, instID, got.InstallationID, "an installation that can read a public repository but whose account does not own it is not recorded")
}
