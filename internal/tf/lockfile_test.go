package tf

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const darwinOnlyLock = `# This file is maintained automatically by "terraform init".

provider "registry.terraform.io/hashicorp/aws" {
  version     = "5.80.0"
  constraints = "~> 5.0"
  hashes = [
    "h1:darwinAWS=",
    "zh:0000000000000000000000000000000000000000000000000000000000000001",
  ]
}

provider "registry.terraform.io/hashicorp/random" {
  version = "3.6.3"
  hashes = [
    "zh:0000000000000000000000000000000000000000000000000000000000000002",
  ]
}

provider "registry.terraform.io/hashicorp/null" {
  version = "3.2.3"
}
`

func writeLockFile(t *testing.T, dir, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, LockFileName), []byte(content), 0o600))
}

func TestLockedH1HashesKeepsOnlyH1ChecksumsPerProvider(t *testing.T) {
	dir := t.TempDir()
	writeLockFile(t, dir, darwinOnlyLock)

	got, err := LockedH1Hashes(dir)

	require.NoError(t, err)
	assert.Equal(t, map[string][]string{
		awsProvider:                              {"h1:darwinAWS="},
		"registry.terraform.io/hashicorp/random": nil,
		"registry.terraform.io/hashicorp/null":   nil,
	}, got)
}

func TestLockedH1HashesReportsAMissingFile(t *testing.T) {
	_, err := LockedH1Hashes(t.TempDir())

	require.ErrorIs(t, err, fs.ErrNotExist)
}

func TestLockedH1HashesFailsOnAFileThatDoesNotParse(t *testing.T) {
	dir := t.TempDir()
	writeLockFile(t, dir, "provider \"registry.terraform.io/hashicorp/aws\" {\n")

	_, err := LockedH1Hashes(dir)

	require.ErrorContains(t, err, "parsing .terraform.lock.hcl")
}

func TestProvidersGainingH1(t *testing.T) {
	before := map[string][]string{
		awsProvider:  {"h1:darwinAWS="},
		helmProvider: {"h1:darwinHelm=", "h1:linuxHelm="},
	}
	after := map[string][]string{
		awsProvider:                              {"h1:darwinAWS=", "h1:linuxAWS="},
		helmProvider:                             {"h1:darwinHelm=", "h1:linuxHelm="},
		"registry.terraform.io/hashicorp/random": {"h1:linuxRandom="},
		"registry.terraform.io/hashicorp/null":   nil,
	}

	assert.Equal(t, []string{awsProvider, "registry.terraform.io/hashicorp/random"}, ProvidersGainingH1(before, after))
	assert.Empty(t, ProvidersGainingH1(after, after))
	assert.Empty(t, ProvidersGainingH1(after, before))
}
