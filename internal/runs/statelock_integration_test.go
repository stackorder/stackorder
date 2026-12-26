//go:build integration

package runs_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/report"
	"github.com/stackorder/stackorder/internal/store"
	"github.com/stackorder/stackorder/internal/testutil/ghfake"
)

func lockFailure(key, sha string, created time.Time) v1.StackResult {
	res := planResult(key, sha, 0)
	res.Status, res.ExitCode, res.HasChanges, res.Summary, res.PlanText, res.Artifact = v1.ResultFailure, 1, false, nil, "", ""
	res.ErrorText = "terraform plan exited with code 1: Error: Error acquiring the state lock"
	res.Tool = v1.ToolTofu
	res.StateLock = &v1.StateLockInfo{
		ID: "5f1c0d2e\x00", Path: "acme-state/prod/vpc.tfstate", Operation: "OperationTypePlan", Who: "runner@fv-az1234-567",
		Version: "1.10.5", Created: &created, Tool: v1.ToolTerraform,
		Holder: &v1.StateLockHolder{RunID: "forged"},
	}
	return res
}

func TestPlanFailedOnAHeldStateLockNamesTheProbableHolder(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	_, oldRun, _ := e.startPlan(7, headSHA)
	started := time.Now().Add(-time.Hour).UTC()
	_, err := e.st.Pool().Exec(e.ctx, `UPDATE run_stacks rs SET status = 'planning', started_at = $2, job_url = 'https://github.com/acme/infra/actions/runs/9/job/1'
		FROM stacks s WHERE s.id = rs.stack_id AND rs.run_id = $1 AND s.key = $3`, uuid.MustParse(oldRun), started, vpc)
	require.NoError(t, err)

	e.openPull(7, newHeadSHA)
	job, runID, _ := e.startPlan(7, newHeadSHA)
	require.Equal(t, v1.RunSuperseded, e.run(oldRun).Status)

	created := started.Add(2 * time.Minute)
	row, err := e.svc.RecordResult(e.ctx, job.p, runID, vpc, lockFailure(vpc, newHeadSHA, created))
	require.NoError(t, err)
	assert.Equal(t, v1.StackFailed, row.Status)
	require.NotNil(t, row.StateLock)
	assert.Equal(t, "5f1c0d2e�", row.StateLock.ID, "a NUL, which jsonb cannot hold, is replaced")
	assert.Equal(t, v1.ToolTofu, row.StateLock.Tool, "the tool comes from the result, not the job's lock")
	require.NotNil(t, row.StateLock.Holder, "the job's holder is replaced by the server's match")
	assert.Equal(t, v1.StateLockHolder{RunID: oldRun, Mode: v1.ModePlan, Status: v1.StackPlanning, JobURL: "https://github.com/acme/infra/actions/runs/9/job/1"}, *row.StateLock.Holder)
	assert.Contains(t, row.ErrorText, "Error acquiring the state lock")

	var latest ghfake.CheckRun
	for _, c := range e.checksNamed(report.StackCheckName(report.CheckPlan, vpc)) {
		if c.HeadSHA == newHeadSHA {
			latest = c
		}
	}
	assert.Equal(t, "Plan failed: state lock held", latest.Output.Title)
	assert.Contains(t, latest.Output.Summary, "`tofu force-unlock '5f1c0d2e�'`")
	assert.Contains(t, latest.Output.Summary, oldRun)

	stored := e.run(runID)
	for _, rs := range stored.Stacks {
		if rs.Key == vpc {
			require.NotNil(t, rs.StateLock, "GET /v1/runs/{id} returns the lock")
			assert.True(t, strings.HasPrefix(rs.ErrorText, "terraform plan exited"))
		}
	}

	other := lockFailure(vpc, newHeadSHA, created.Add(time.Minute))
	other.StateLock.ID = "9a8b7c6d"
	row, err = e.svc.RecordResult(e.ctx, job.p, runID, vpc, other)
	require.NoError(t, err)
	require.NotNil(t, row.StateLock)
	assert.Equal(t, "9a8b7c6d", row.StateLock.ID, "a failure on another lock replaces the recorded one")

	plain := lockFailure(vpc, newHeadSHA, created)
	plain.StateLock, plain.ErrorText = nil, "terraform plan exited with code 1: Error: Unsupported argument"
	row, err = e.svc.RecordResult(e.ctx, job.p, runID, vpc, plain)
	require.NoError(t, err)
	assert.Equal(t, v1.StackFailed, row.Status)
	assert.Nil(t, row.StateLock, "a failure without a lock clears the one an earlier failure recorded")
	assert.Contains(t, row.ErrorText, "Unsupported argument")

	retry := planResult(vpc, newHeadSHA, 1)
	row, err = e.svc.RecordResult(e.ctx, job.p, runID, vpc, retry)
	require.NoError(t, err)
	assert.Equal(t, v1.StackPlanned, row.Status)
	assert.Nil(t, row.StateLock, "a later result clears the lock")
}

func TestStateLockWithoutACreationTimeHasNoHolder(t *testing.T) {
	e := newEnv(t, baseConfig())
	e.openPull(7, headSHA)
	job, runID, _ := e.startPlan(7, headSHA)
	res := lockFailure(vpc, headSHA, time.Now())
	res.StateLock.Created = nil
	row, err := e.svc.RecordResult(e.ctx, job.p, runID, vpc, res)
	require.NoError(t, err)
	require.NotNil(t, row.StateLock)
	assert.Nil(t, row.StateLock.Holder)

	e.openPull(8, newHeadSHA)
	job8, run8, _ := e.startPlan(8, newHeadSHA)
	res = lockFailure(vpc, newHeadSHA, time.Now())
	res.StateLock.ID = "  "
	row, err = e.svc.RecordResult(e.ctx, job8.p, run8, vpc, res)
	require.NoError(t, err)
	assert.Nil(t, row.StateLock, "a lock without an id is ignored")
}

func TestScheduledDriftCheckFailedOnAHeldStateLockRecordsTheLock(t *testing.T) {
	e := newEnv(t, driftIssueConfig())
	e.planned(7, headSHA)
	st := e.stack(vpc)

	killed := e.startDriftCheck(st)
	started := e.clock.Now()
	_, err := e.st.Pool().Exec(e.ctx, `UPDATE run_stacks SET status = 'unknown', started_at = $2, job_url = 'https://github.com/acme/infra/actions/runs/9/job/1'
		WHERE run_id = $1 AND stack_id = $3`, uuid.MustParse(killed.Inputs["run_id"]), started, st.ID)
	require.NoError(t, err)
	checks := len(e.gh.CheckRuns(repoName))

	d := e.startDriftCheck(st)
	res := lockFailure(vpc, mainSHA, started.Add(2*time.Minute))
	res.Mode, res.Tool, res.Artifact = v1.ModeDrift, v1.ToolTerraform, ""
	row, err := e.svc.RecordResult(e.ctx, e.dispatchJob(d.RunID, v1.DefaultEnvironment), d.Inputs["run_id"], vpc, res)
	require.NoError(t, err)
	assert.Equal(t, v1.StackFailed, row.Status)
	require.NotNil(t, row.StateLock)
	require.NotNil(t, row.StateLock.Holder)
	assert.Equal(t, v1.StateLockHolder{RunID: killed.Inputs["run_id"], Mode: v1.ModeDrift, Status: v1.StackUnknown, JobURL: "https://github.com/acme/infra/actions/runs/9/job/1"}, *row.StateLock.Holder)

	for _, rs := range e.run(d.Inputs["run_id"]).Stacks {
		require.NotNil(t, rs.StateLock, "the run page shows the lock")
	}
	last, err := e.st.LatestRunStackForStack(e.ctx, st.ID, v1.ModeDrift, v1.StackFailed)
	require.NoError(t, err)
	assert.Equal(t, d.Inputs["run_id"], last.RunID.String())
	require.NotNil(t, last.StateLock, "the stack page's drift card shows the lock")
	assert.Len(t, e.gh.CheckRuns(repoName), checks, "a scheduled drift check writes no check run")
	_, err = e.st.LatestDrift(e.ctx, st.ID)
	require.ErrorIs(t, err, store.ErrNotFound, "a failed check records no drift")
	assert.Empty(t, e.gh.Issues(repoName))
}
