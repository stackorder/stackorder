package cli

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func TestSummaryLine(t *testing.T) {
	tests := []struct {
		name string
		in   *v1.PlanSummary
		want string
	}{
		{name: "missing", in: nil, want: "no plan summary"},
		{name: "empty", in: &v1.PlanSummary{}, want: "no changes"},
		{name: "counts", in: &v1.PlanSummary{Adds: 1, Changes: 2, Destroys: 3, Replaces: 4}, want: "1 to add, 2 to change, 3 to destroy, 4 to replace"},
		{name: "imports, moves and outputs", in: &v1.PlanSummary{Imports: 2, Moves: 1, OutputChanges: 3}, want: "0 to add, 0 to change, 0 to destroy, 0 to replace, 2 to import, 1 moved, 3 output changes"},
		{name: "forgets only", in: &v1.PlanSummary{Forgets: 2}, want: "0 to add, 0 to change, 0 to destroy, 0 to replace, 2 to forget"},
		{name: "outputs only", in: &v1.PlanSummary{OutputChanges: 1}, want: "0 to add, 0 to change, 0 to destroy, 0 to replace, 1 output changes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, summaryLine(tt.in))
		})
	}
}

func TestClip(t *testing.T) {
	assert.Equal(t, "abc", clip("abc", 5))
	assert.Equal(t, "ab", clip("abc", 2))
	assert.Equal(t, "a", clip("aé", 2))
	assert.Equal(t, "aé", clip("aé", 3))
}

func TestCycleLines(t *testing.T) {
	assert.Equal(t, []string{"cycle: a -> b -> a", "cycle: c -> c", "cycle: "}, cycleLines([][]string{{"a", "b", "a"}, {"c"}, {}}))
}

func TestStackMarkdown(t *testing.T) {
	many := make([]string, 60)
	for i := range many {
		many[i] = fmt.Sprintf("null_resource.r[%d]", i)
	}
	t.Run("success lists addresses", func(t *testing.T) {
		md := stackMarkdown(v1.ModePlan, "stacks/app", &v1.StackResult{Status: v1.ResultSuccess, Summary: &v1.PlanSummary{Adds: 60, Added: many, Destroys: 1, Destroyed: []string{"aws_s3_bucket.old"}}}, "a note", "")
		assert.True(t, strings.HasPrefix(md, "### stackorder plan: `stacks/app`\n\n> a note\n\n**60 to add, 0 to change, 1 to destroy, 0 to replace**\n"))
		assert.Contains(t, md, "<details><summary>Added (60)</summary>")
		assert.Contains(t, md, "- `null_resource.r[49]`\n- and 10 more\n")
		assert.NotContains(t, md, "null_resource.r[50]")
		assert.Contains(t, md, "<details><summary>Destroyed (1)</summary>\n\n- `aws_s3_bucket.old`\n")
		assert.NotContains(t, md, "Changed")
	})
	t.Run("success lists forgotten addresses", func(t *testing.T) {
		md := stackMarkdown(v1.ModePlan, "stacks/app", &v1.StackResult{Status: v1.ResultSuccess, Summary: &v1.PlanSummary{Forgets: 1, Forgotten: []string{"aws_cloudwatch_log_group.old"}}}, "", "")
		assert.Contains(t, md, "**0 to add, 0 to change, 0 to destroy, 0 to replace, 1 to forget**\n")
		assert.Contains(t, md, "<details><summary>Forgotten (1)</summary>\n\n- `aws_cloudwatch_log_group.old`\n")
	})
	t.Run("failure quotes the error", func(t *testing.T) {
		md := stackMarkdown(v1.ModeApply, "stacks/app", &v1.StackResult{Status: v1.ResultFailure, ExitCode: 1, ErrorText: "Error: ```boom```"}, "", "")
		assert.Equal(t, "### stackorder apply: `stacks/app`\n\n**failure** (exit code 1)\n\n```\nError: '''boom'''\n```\n", md)
	})
	t.Run("error without text", func(t *testing.T) {
		md := stackMarkdown(v1.ModeDrift, "stacks/app", &v1.StackResult{Status: v1.ResultError, ExitCode: 1}, "", "")
		assert.Equal(t, "### stackorder drift: `stacks/app`\n\n**error** (exit code 1)\n", md)
	})
}

func TestResolveMarkdown(t *testing.T) {
	resp := sampleResolve()
	resp.RunID = "run-1"
	md := resolveMarkdown(resp, "")
	assert.Equal(t, "### stackorder resolve\n\nRun `run-1`.\n\n2 stacks affected in 2 waves.\n\n"+
		"| Wave | Stack | Reasons | Environment |\n| --- | --- | --- | --- |\n"+
		"| 0 | `stacks/a` | changed,module | production |\n"+
		"| 1 | `stacks/b` | dependent | default |\n"+
		"\n- warning: stacks/b is locked by PR #3\n", md)
	assert.Equal(t, "### stackorder resolve\n\n> careful\n\nNo stacks affected.\n", resolveMarkdown(&v1.ResolveResponse{}, "careful"))
}

func TestResolveOutputListsRemovedStacks(t *testing.T) {
	removed := []v1.RemovedStack{{Key: "stacks/prod/legacy", Resources: intPtr(42)}, {Key: "stacks/prod/old", Resources: intPtr(1)}, {Key: "stacks/dev/scratch"}}
	resp := sampleResolve()
	resp.Warnings, resp.Removed = nil, removed
	note := "\nRemoved from the graph, and planned only when the default branch's configuration still finds one affected. Deleting a stack's directory does not destroy its resources.\n\n" +
		"- `stacks/prod/legacy`: 42 resources left\n- `stacks/prod/old`: 1 resource left\n- `stacks/dev/scratch`: no resource list recorded\n"
	assert.True(t, strings.HasSuffix(resolveMarkdown(resp, ""), "| 1 | `stacks/b` | dependent | default |\n"+note))
	assert.Equal(t, "### stackorder resolve\n\nNo stacks affected.\n"+note, resolveMarkdown(&v1.ResolveResponse{Removed: removed}, ""))

	var out strings.Builder
	require.NoError(t, writeAffectedTable(&out, &v1.ResolveResponse{Removed: removed[:1]}))
	assert.Equal(t, "no stacks affected\nremoved stacks/prod/legacy: 42 resources left, nothing destroyed\n", out.String())
	require.ErrorContains(t, writeAffectedTable(&failingWriter{after: 1}, &v1.ResolveResponse{Removed: removed}), "disk full", "a failed write of a removed stack is returned")
}

func intPtr(n int) *int { return &n }

func TestWriteAffectedTableErrors(t *testing.T) {
	err := writeAffectedTable(&failingWriter{}, &v1.ResolveResponse{})
	require.ErrorContains(t, err, "disk full")
	err = writeAffectedTable(&failingWriter{}, sampleResolve())
	require.ErrorContains(t, err, "disk full")
	require.ErrorContains(t, writeJSON(&failingWriter{}, 1), "writing JSON")
}

func TestWriteGraphTextPrintsAModuleRefOnce(t *testing.T) {
	g := &v1.Graph{
		Stacks:  []v1.Stack{{Key: "stacks/app", Path: "stacks/app"}},
		Modules: []v1.Module{{Key: "registry:terraform-aws-modules/iam/aws//modules/iam-role@~>6.8.0"}, {Key: "local:modules/vpc"}},
		Edges: []v1.Edge{
			{Type: v1.EdgeUsesModule, From: v1.NodeRef{Key: "stacks/app"}, To: v1.NodeRef{Key: "registry:terraform-aws-modules/iam/aws//modules/iam-role@~>6.8.0"}, Meta: map[string]string{"ref": "~>6.8.0"}},
			{Type: v1.EdgeUsesModule, From: v1.NodeRef{Key: "stacks/app"}, To: v1.NodeRef{Key: "local:modules/vpc"}, Meta: map[string]string{"ref": ""}},
		},
	}
	var b strings.Builder
	require.NoError(t, writeGraphText(&b, g))
	assert.Contains(t, b.String(), "uses_module  registry:terraform-aws-modules/iam/aws//modules/iam-role@~>6.8.0\n")
	assert.NotContains(t, b.String(), "@~>6.8.0 @~>6.8.0")
	assert.Contains(t, b.String(), "uses_module  local:modules/vpc\n")
}
