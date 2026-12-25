//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func TestStacksRunWithTheToolVersionTheyDeclare(t *testing.T) {
	e := shared(t)
	f := newFixture(t, e, "tool-version", withEdit(func(root string) {
		require.NoError(t, os.WriteFile(filepath.Join(root, "stacks", "prod", ".terraform-version"), []byte("1.10.6\n"), 0o600))
	}))

	p := f.plan(f.openPR(70, f.co.head, "feature/vpc-subnet"))
	entries := matrixByKey(p.matrix)
	require.Contains(t, entries, prodVPC)
	require.Contains(t, entries, stagingVPC)
	assert.Equal(t, "1.10.6", entries[prodVPC].ToolVersion, "a stack with only a .terraform-version above it installs that version")
	assert.Equal(t, ">=1.10.0", entries[stagingVPC].ToolVersion, "a stack with only required_version installs the newest release it allows")

	f.co.branch("chore/terraform", f.co.base)
	head := f.co.edit("stacks/prod/.terraform-version", "chore: bump terraform", func(string) string { return "1.10.7\n" })
	p = f.plan(f.openPR(71, head, "chore/terraform"))
	entries = matrixByKey(p.matrix)
	stacks := runStacks(e.run(p.runID))
	for _, key := range []string{prodVPC, prodEKS, prodApps} {
		require.Contains(t, entries, key, "bumping stacks/prod/.terraform-version plans %s", key)
		assert.Equal(t, "1.10.7", entries[key].ToolVersion, key)
		assert.Contains(t, stacks[key].Reasons, v1.ReasonWatchPath, key)
	}
	assert.NotContains(t, entries, stagingVPC)
}
