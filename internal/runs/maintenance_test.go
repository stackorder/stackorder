package runs

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stackorder/stackorder/internal/store"
)

func TestDegradedListing(t *testing.T) {
	cases := []struct {
		omitted, total int
		want           bool
	}{
		{0, 0, false},
		{0, 1, false},
		{1, 1, false},
		{1, 2, false},
		{2, 2, true},
		{1, 3, false},
		{2, 3, true},
		{3, 6, false},
	}
	for _, c := range cases {
		if got := degradedListing(c.omitted, c.total); got != c.want {
			t.Errorf("degradedListing(%d, %d) = %v, want %v", c.omitted, c.total, got, c.want)
		}
	}
}

func TestDegradedRepoListing(t *testing.T) {
	cases := []struct {
		omitted, total int
		want           bool
	}{
		{0, 0, false},
		{0, 1, false},
		{1, 1, true},
		{1, 2, false},
		{2, 2, true},
		{1, 3, false},
		{2, 3, true},
		{3, 3, true},
		{3, 6, false},
	}
	for _, c := range cases {
		if got := degradedRepoListing(c.omitted, c.total); got != c.want {
			t.Errorf("degradedRepoListing(%d, %d) = %v, want %v", c.omitted, c.total, got, c.want)
		}
	}
}

type deletedKeys []string

func (d *deletedKeys) Put(context.Context, string, string, []byte) (string, error) { return "", nil }

func (d *deletedKeys) Delete(_ context.Context, key string) error {
	*d = append(*d, key)
	return nil
}

func TestDeleteStackObjectsDeletesObjectsStoredBeforeTheCut(t *testing.T) {
	run := uuid.New()
	var deleted deletedKeys
	s := &Service{artifacts: &deleted}

	require.NoError(t, s.deleteStackObjects(t.Context(), run, "stacks/prod/vpc"))
	assert.Equal(t, deletedKeys{store.PlanTextArtifactKey(run, "stacks/prod/vpc"), store.PlanJSONArtifactKey(run, "stacks/prod/vpc")}, deleted)

	deleted = nil
	key := "live/" + strings.Repeat("a", 795)
	text, json, ok := store.LegacyPlanArtifactKeys(run, key)
	require.True(t, ok)
	require.NoError(t, s.deleteStackObjects(t.Context(), run, key))
	assert.Equal(t, deletedKeys{store.PlanTextArtifactKey(run, key), store.PlanJSONArtifactKey(run, key), text, json}, deleted)
}
