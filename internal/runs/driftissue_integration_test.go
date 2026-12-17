//go:build integration

package runs_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stackorder/stackorder/internal/gh"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
)

const getIssueRoute = "GET /repos/{owner}/{repo}/issues/{issue_number}"

func (e *env) driftCheck(st store.Stack, drifted bool) store.Drift {
	e.t.Helper()
	e.reportDrift(e.startDriftCheck(st), st.Key, drifted)
	d, err := e.st.LatestDrift(e.ctx, st.ID)
	require.NoError(e.t, err)
	return d
}

func (e *env) openIssues() []gh.Issue {
	e.t.Helper()
	var out []gh.Issue
	for _, is := range e.gh.Issues(repoName) {
		if is.State == gh.IssueOpen {
			out = append(out, is)
		}
	}
	return out
}

func (e *env) resolvedComments(number int) int {
	e.t.Helper()
	n := 0
	for _, c := range e.gh.Comments(repoName, number) {
		if strings.Contains(c.Body, "found no drift") {
			n++
		}
	}
	return n
}

func TestDriftIssueFollowedByNumberAfterPeopleEditIt(t *testing.T) {
	tests := []struct {
		name string
		edit func(*gh.Issue)
	}{
		{"retitled", func(is *gh.Issue) { is.Title += " (acme-ops investigating)" }},
		{"unlabelled", func(is *gh.Issue) { is.Labels = nil }},
		{"relabelled", func(is *gh.Issue) { is.Labels = gh.Labels{"team-ops"} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, driftIssueConfig())
			st := e.defaultGraphWithLegacy()
			num := e.openDriftIssue(st)
			e.gh.EditIssue(repoName, num, tt.edit)
			edited := e.issue(num)
			e.gh.EditIssue(repoName, num, func(is *gh.Issue) { is.Body = "stale" })

			d := e.driftCheck(st, true)
			require.Len(t, e.gh.Issues(repoName), 1, "no second issue is opened for the stack")
			assert.Equal(t, num, d.IssueNumber)
			got := e.issue(num)
			assert.Equal(t, gh.IssueOpen, got.State)
			assert.NotEqual(t, "stale", got.Body, "the body is refreshed")
			assert.Equal(t, edited.Title, got.Title, "the title people set is kept")
			assert.Equal(t, edited.Labels, got.Labels, "the labels people set are kept")

			d = e.driftCheck(st, false)
			require.Len(t, e.gh.Issues(repoName), 1)
			assert.Equal(t, num, d.IssueNumber)
			assert.Equal(t, gh.IssueClosed, e.issue(num).State, "the edited issue is closed when drift clears")
			assert.Equal(t, 1, e.resolvedComments(num))

			d = e.driftCheck(st, false)
			assert.Zero(t, d.IssueNumber, "a closed issue is left alone")
			assert.Equal(t, 1, e.resolvedComments(num))
		})
	}
}

func TestDriftIssueClosedByHandWhileDriftedGetsAFreshIssue(t *testing.T) {
	e := newEnv(t, driftIssueConfig())
	st := e.defaultGraphWithLegacy()
	num := e.openDriftIssue(st)
	e.gh.EditIssue(repoName, num, func(is *gh.Issue) {
		is.State = gh.IssueClosed
		is.Title += " (wontfix)"
	})

	d := e.driftCheck(st, true)
	open := e.openIssues()
	require.Len(t, open, 1)
	assert.NotEqual(t, num, open[0].Number)
	assert.Equal(t, report.DriftIssueTitle(st.Key), open[0].Title)
	assert.Equal(t, open[0].Number, d.IssueNumber)
	assert.Equal(t, gh.IssueClosed, e.issue(num).State, "the closed issue is not reopened")
}

func TestDriftIssueGoneFallsBackToTheTitle(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusGone} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			e := newEnv(t, driftIssueConfig())
			st := e.defaultGraphWithLegacy()
			num := e.openDriftIssue(st)

			e.gh.FailNext(getIssueRoute, status, 1)
			d := e.driftCheck(st, true)
			require.Len(t, e.gh.Issues(repoName), 1, "the open issue with the drift title is found instead")
			assert.Equal(t, num, d.IssueNumber)

			e.gh.EditIssue(repoName, num, func(is *gh.Issue) { is.Title = "Deleted" })
			e.gh.FailNext(getIssueRoute, status, 1)
			d = e.driftCheck(st, true)
			open := e.openIssues()
			require.Len(t, open, 2)
			assert.NotEqual(t, num, d.IssueNumber, "a missing issue with no title match is replaced")
			assert.Equal(t, report.DriftIssueTitle(st.Key), e.issue(d.IssueNumber).Title)
		})
	}
}

func TestDriftIssueLookupFailureOpensNothing(t *testing.T) {
	e := newEnv(t, driftIssueConfig())
	st := e.defaultGraphWithLegacy()
	num := e.openDriftIssue(st)
	e.gh.EditIssue(repoName, num, func(is *gh.Issue) { is.Labels = nil })

	e.gh.FailNext(getIssueRoute, http.StatusForbidden, 1)
	d := e.driftCheck(st, true)
	require.Len(t, e.gh.Issues(repoName), 1, "an unreadable issue is not taken for a missing one")
	assert.Zero(t, d.IssueNumber)

	d = e.driftCheck(st, true)
	require.Len(t, e.gh.Issues(repoName), 1)
	assert.Equal(t, num, d.IssueNumber, "the next check follows the issue again")
}

func TestDriftIssueTransferredAwayIsReplaced(t *testing.T) {
	for _, tt := range []struct {
		name       string
		sameNumber bool
	}{
		{"new number", false},
		{"same number", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, driftIssueConfig())
			st := e.defaultGraphWithLegacy()
			num := e.openDriftIssue(st)
			for range num - 1 {
				e.gh.AddIssue("acme/ops", "alice", gh.IssueParams{Title: "Rotate keys"})
			}
			if !tt.sameNumber {
				e.gh.AddIssue("acme/ops", "alice", gh.IssueParams{Title: "Rotate keys"})
			}
			moved := e.gh.TransferIssue(repoName, num, "acme/ops")
			require.Equal(t, tt.sameNumber, moved.Number == num)

			d := e.driftCheck(st, true)
			open := e.openIssues()
			require.Len(t, open, 1, "an issue moved to another repository is not followed")
			assert.Equal(t, open[0].Number, d.IssueNumber)
			assert.Equal(t, report.DriftIssueTitle(st.Key), open[0].Title)
			there := e.gh.Issues("acme/ops")
			i := slices.IndexFunc(there, func(is gh.Issue) bool { return is.Number == moved.Number })
			require.GreaterOrEqual(t, i, 0)
			assert.Equal(t, moved.Body, there[i].Body, "the moved issue is left alone")
			assert.Equal(t, gh.IssueOpen, there[i].State)
		})
	}
}

func TestDriftClearsClosesLeftoverDuplicates(t *testing.T) {
	e := newEnv(t, driftIssueConfig())
	st := e.defaultGraphWithLegacy()
	num := e.openDriftIssue(st)
	e.gh.EditIssue(repoName, num, func(is *gh.Issue) { is.Title = "VPC drift, acme-ops investigating" })
	dup := e.gh.AddIssue(repoName, "stackorder-test[bot]", gh.IssueParams{
		Title: report.DriftIssueTitle(st.Key), Body: "opened before the rename was followed", Labels: []string{"stackorder-drift"},
	})
	other := e.gh.AddIssue(repoName, "alice", gh.IssueParams{
		Title: report.DriftIssueTitle(eks), Labels: []string{"stackorder-drift"},
	})

	d := e.driftCheck(st, true)
	assert.Equal(t, num, d.IssueNumber, "the issue the server opened wins over a title match")
	assert.Len(t, e.openIssues(), 3)

	d = e.driftCheck(st, false)
	assert.Equal(t, num, d.IssueNumber)
	assert.Equal(t, gh.IssueClosed, e.issue(num).State)
	assert.Equal(t, gh.IssueClosed, e.issue(dup.Number).State, "a duplicate with the drift title converges")
	assert.Equal(t, 1, e.resolvedComments(num))
	assert.Equal(t, 1, e.resolvedComments(dup.Number))
	assert.Equal(t, gh.IssueOpen, e.issue(other.Number).State, "another stack's issue is left alone")
	assert.Zero(t, e.resolvedComments(other.Number))
}

func TestDriftClearsClosesDuplicatesWhenTheFollowedIssueFails(t *testing.T) {
	e := newEnv(t, driftIssueConfig())
	st := e.defaultGraphWithLegacy()
	num := e.openDriftIssue(st)
	e.gh.EditIssue(repoName, num, func(is *gh.Issue) { is.Title = "VPC drift, acme-ops investigating" })
	dup := e.gh.AddIssue(repoName, "stackorder-test[bot]", gh.IssueParams{
		Title: report.DriftIssueTitle(st.Key), Labels: []string{"stackorder-drift"},
	})
	e.driftCheck(st, true)

	e.gh.FailNext("POST /repos/{owner}/{repo}/issues/{issue_number}/comments", http.StatusForbidden, 1)
	e.driftCheck(st, false)
	assert.Equal(t, gh.IssueClosed, e.issue(num).State)
	assert.Zero(t, e.resolvedComments(num))
	assert.Equal(t, gh.IssueClosed, e.issue(dup.Number).State, "a failure on one issue does not stop the others")
	assert.Equal(t, 1, e.resolvedComments(dup.Number))
}
