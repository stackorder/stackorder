package report

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func TestDriftIssueGolden(t *testing.T) {
	finished := t0.Add(-72 * time.Hour)
	stack := v1.StackDetail{
		ID: "stk-prod-vpc", Repo: "acme/infra", Key: "stacks/prod/vpc", Path: "stacks/prod/vpc", Environment: "production",
		Backend:   &v1.Backend{Type: "s3", Bucket: "acme-tfstate", Key: "prod/vpc.tfstate", Region: "eu-west-1"},
		LastApply: &v1.RunStackRef{RunID: "8e7d6c5b-0000-4000-8000-000000000031", SHA: "0a1b2c3d4e5f60718293a4b5c6d7e8f901234567", PRNumber: 31, Status: v1.StackApplied, FinishedAt: &finished},
	}
	drifted := v1.DriftStatus{CheckedAt: t0, Drifted: true, Summary: &v1.PlanSummary{
		Changes: 2, Destroys: 1, Changed: []string{"aws_security_group.web", "aws_route_table.private"}, Destroyed: []string{"aws_route.legacy"},
	}}
	tests := map[string]struct {
		stack v1.StackDetail
		drift v1.DriftStatus
	}{
		"drift_issue":            {stack, drifted},
		"drift_issue_reconciled": {stack, v1.DriftStatus{CheckedAt: t0.Add(24 * time.Hour)}},
		"drift_issue_minimal":    {v1.StackDetail{Path: "stacks/dev/app", Workspace: "green"}, v1.DriftStatus{Drifted: true}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			title, body := DriftIssue(tc.stack, tc.drift, testOpts)
			golden(t, name, "title: "+title+"\n\n"+body)
		})
	}
}

func TestDriftRemovedCommentGolden(t *testing.T) {
	golden(t, "drift_removed", DriftRemovedComment("acme/infra", "stacks/legacy/dns", "0a1b2c3d4e5f60718293a4b5c6d7e8f901234567", testOpts))
	golden(t, "drift_removed_minimal", DriftRemovedComment("", "stacks/legacy/dns", "", Options{ServerName: "Infra bot"}))
}

func TestDriftIssueKey(t *testing.T) {
	tests := []struct {
		name  string
		stack v1.StackDetail
		want  string
	}{
		{"the key wins", v1.StackDetail{Key: "infra/api:production", Path: "infra/api", Instance: "staging"}, "infra/api:production"},
		{"the instance, not the workspace", v1.StackDetail{Path: "infra/api", Instance: "production", Workspace: "prod"}, "infra/api:production"},
		{"a legacy workspace", v1.StackDetail{Path: "stacks/dev/app", Workspace: "green"}, "stacks/dev/app:green"},
		{"the default workspace is none", v1.StackDetail{Path: "stacks/dev/app", Workspace: "default"}, "stacks/dev/app"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			title, _ := DriftIssue(tt.stack, v1.DriftStatus{Drifted: true}, testOpts)
			assert.Equal(t, "Drift detected in "+tt.want, title)
		})
	}
}

func TestDriftIssueState(t *testing.T) {
	backend := &v1.Backend{Type: "s3", Bucket: "acme-state", Key: "network.tfstate"}
	tests := []struct {
		name  string
		stack v1.StackDetail
		want  string
	}{
		{"the default workspace", v1.StackDetail{Key: "infra/network", Backend: backend}, "s3://acme-state/network.tfstate"},
		{"a workspace named default", v1.StackDetail{Key: "infra/network", Workspace: "default", Backend: backend}, "s3://acme-state/network.tfstate"},
		{"an instance workspace", v1.StackDetail{Key: "infra/network:production", Instance: "production", Workspace: "production", Backend: backend}, "s3://acme-state/env:/production/network.tfstate"},
		{
			"a workspace key prefix",
			v1.StackDetail{Key: "infra/network:staging", Instance: "staging", Workspace: "staging",
				Backend: &v1.Backend{Type: "s3", Bucket: "acme-state", Key: "network.tfstate", WorkspaceKeyPrefix: "workspaces"}},
			"s3://acme-state/workspaces/staging/network.tfstate",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, body := DriftIssue(tt.stack, v1.DriftStatus{Drifted: true}, testOpts)
			assert.Contains(t, body, "**State:** `"+tt.want+"`")
		})
	}
}

func TestDriftIssueTitle(t *testing.T) {
	assert.Equal(t, "Drift detected in stacks/prod/vpc", DriftIssueTitle("stacks/prod/vpc"))
	assert.Equal(t, "Drift detected in stacks/dev/app:green", DriftIssueTitle("stacks/dev/app:green"))
	assert.Equal(t, "Drift detected in stacks/a b", DriftIssueTitle("stacks/a\nb"))
}

func TestDriftIssueTitleFitsGitHub(t *testing.T) {
	keyOf := func(n int, fill string) string { return "live/" + strings.Repeat(fill, n-len("live/")) }
	t.Run("a key that fits keeps the whole title", func(t *testing.T) {
		key := keyOf(238, "a")
		assert.Equal(t, "Drift detected in "+key, DriftIssueTitle(key))
		assert.Equal(t, MaxIssueTitle, utf8.RuneCountInString(DriftIssueTitle(key)))
		key = keyOf(238, "é")
		assert.Equal(t, "Drift detected in "+key, DriftIssueTitle(key), "characters, not bytes")
	})
	t.Run("a longer key is cut and ends with its hash", func(t *testing.T) {
		for _, key := range []string{keyOf(239, "a"), keyOf(239, "é"), keyOf(5000, "a")} {
			title := DriftIssueTitle(key)
			assert.Equal(t, MaxIssueTitle, utf8.RuneCountInString(title), key)
			assert.True(t, utf8.ValidString(title))
			sum := sha256.Sum256([]byte(key))
			assert.True(t, strings.HasSuffix(title, "… "+hex.EncodeToString(sum[:8])), title)
			assert.True(t, strings.HasPrefix("Drift detected in "+key, strings.TrimSuffix(title, "… "+hex.EncodeToString(sum[:8]))), title)
			assert.Equal(t, title, DriftIssueTitle(key), "stable")
		}
	})
	t.Run("long keys that differ after the cut get different titles", func(t *testing.T) {
		assert.NotEqual(t, DriftIssueTitle(keyOf(300, "a")+":blue"), DriftIssueTitle(keyOf(300, "a")+":green"))
		prefix := "live/" + strings.Repeat("p/", 120) + "app"
		a, b := prefix+"/stack-25945", prefix+"/stack-58692"
		sumA, sumB := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
		require.Equal(t, sumA[:4], sumB[:4], "same 8-character hash")
		assert.NotEqual(t, DriftIssueTitle(a), DriftIssueTitle(b))
	})
	t.Run("the issue body names the full key", func(t *testing.T) {
		key := keyOf(300, "a")
		title, body := DriftIssue(v1.StackDetail{Key: key, Repo: "acme/infra"}, v1.DriftStatus{Drifted: true}, testOpts)
		assert.Equal(t, DriftIssueTitle(key), title)
		assert.Contains(t, body, "`"+key+"`")
	})
}

func TestDriftIssueStaysWithinTheBodyLimit(t *testing.T) {
	addrs := make([]string, 20000)
	for i := range addrs {
		addrs[i] = fmt.Sprintf("module.fleet.aws_instance.node[%d]", i)
	}
	stack := v1.StackDetail{Key: "stacks/prod/fleet", Repo: "acme/infra", LastApply: &v1.RunStackRef{RunID: "r1", SHA: headSHA}}
	title, body := DriftIssue(stack, v1.DriftStatus{CheckedAt: t0, Drifted: true, Summary: &v1.PlanSummary{Changes: len(addrs), Changed: addrs}}, testOpts)
	assert.Equal(t, DriftIssueTitle(stack.Key), title)
	assert.LessOrEqual(t, len(body), MaxComment)
	assert.True(t, strings.HasPrefix(body, "The scheduled drift check on the default branch found that `stacks/prod/fleet`"))
	assert.Contains(t, body, TruncationNote)
	assert.Contains(t, body, "`stackorder plan stacks/prod/fleet`")
}

func TestDriftIssueReconciliation(t *testing.T) {
	stack := v1.StackDetail{Path: "infra/kyc", Instance: "production"}
	const key = "infra/kyc:production"
	for _, onMerge := range []bool{false, true} {
		title, body := DriftIssue(stack, v1.DriftStatus{Drifted: true}, Options{ApplyOnMerge: onMerge})
		assert.Equal(t, DriftIssueTitle(key), title)
		assert.Contains(t, body, "empty commit")
		assert.Contains(t, body, "plan workflow")
		assert.Contains(t, body, "Planned without refresh")
		assert.Contains(t, body, "`stackorder plan "+key+"`")
		assert.Contains(t, body, "empty plan")
		if onMerge {
			assert.Contains(t, body, "merge the pull request")
			assert.NotContains(t, body, "stackorder apply")
		} else {
			assert.Contains(t, body, "`stackorder apply "+key+"`")
		}
		_, resolved := DriftIssue(stack, v1.DriftStatus{}, Options{ApplyOnMerge: onMerge})
		assert.NotContains(t, resolved, "stackorder plan")
		assert.NotContains(t, resolved, "Planned without refresh")
	}
}

func TestDriftIssueWhenACommentCannotNameTheStack(t *testing.T) {
	for _, key := range []string{"stacks/my stack", "stacks/a,b", "--replace"} {
		t.Run(key, func(t *testing.T) {
			for _, onMerge := range []bool{false, true} {
				_, body := DriftIssue(v1.StackDetail{Key: key}, v1.DriftStatus{Drifted: true}, Options{ApplyOnMerge: onMerge})
				assert.NotContains(t, body, "stackorder plan")
				assert.NotContains(t, body, "empty commit")
				assert.Contains(t, body, "a comment in a `.tf` file")
				assert.Contains(t, body, "`.tofu`")
				assert.Contains(t, body, "`.stackorder.yaml`")
				assert.Contains(t, body, "`stacks.ignore`")
				assert.Contains(t, body, "Planned without refresh")
				if onMerge {
					assert.NotContains(t, body, "stackorder apply")
				} else {
					assert.Contains(t, body, "`stackorder apply`")
					assert.NotContains(t, body, "stackorder apply "+key)
				}
			}
		})
	}
}
