package runs

import (
	"testing"

	"github.com/stretchr/testify/assert"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func TestSameWatchGlobs(t *testing.T) {
	graph := func(stacks ...v1.Stack) *v1.Graph { return &v1.Graph{Stacks: stacks} }
	watched := v1.Stack{Key: "stacks/a", WatchGlobs: []string{"config/users.yaml"}}
	plain := v1.Stack{Key: "stacks/a"}
	extra := v1.Stack{Key: "stacks/b", WatchGlobs: []string{"policies/*.json"}}

	assert.True(t, sameWatchGlobs(graph(watched), graph(watched)))
	assert.True(t, sameWatchGlobs(graph(plain), graph(v1.Stack{Key: "stacks/a", WatchGlobs: []string{}})))
	assert.False(t, sameWatchGlobs(graph(plain), graph(watched)), "a graph stored without the globs")
	assert.False(t, sameWatchGlobs(graph(watched), graph(plain)))
	assert.False(t, sameWatchGlobs(graph(watched), graph(v1.Stack{Key: "stacks/a", WatchGlobs: []string{"config/*.yaml"}})))
	assert.True(t, sameWatchGlobs(graph(watched, extra), graph(watched)), "a stack the default branch's configuration added to the stored graph")
}
