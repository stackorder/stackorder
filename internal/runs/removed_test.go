package runs

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/store"
)

func readsState(from, to, bucket, key string) v1.Edge {
	return v1.Edge{From: v1.StackRef(from), To: v1.StackRef(to), Type: v1.EdgeReadsState, Inferred: true,
		Meta: map[string]string{"bucket": bucket, "key": key}}
}

func TestRemovalDependencies(t *testing.T) {
	vpc := v1.Stack{Key: "stacks/prod/vpc", Path: "stacks/prod/vpc"}
	eks := v1.Stack{Key: "stacks/prod/eks", Path: "stacks/prod/eks"}
	apps := v1.Stack{Key: "stacks/prod/apps", Path: "stacks/prod/apps"}
	net := v1.Stack{Key: "stacks/prod/net", Path: "stacks/prod/net"}
	tgw := v1.Stack{Key: "acme/network//stacks/tgw", Path: "stacks/tgw", Repo: "acme/network", External: true}
	def := &v1.Graph{
		Repo:   "acme/infra",
		Stacks: []v1.Stack{vpc, eks, apps},
		Edges: []v1.Edge{
			{From: v1.StackRef(eks.Key), To: v1.StackRef(vpc.Key), Type: v1.EdgeDependsOn},
			readsState(apps.Key, vpc.Key, "acme-state", "prod/vpc.tfstate"),
		},
	}
	removedVPC := []v1.RemovedStack{{Key: vpc.Key, Path: vpc.Path}}
	tests := map[string]struct {
		head    *v1.Graph
		removed []v1.RemovedStack
		refused []string
	}{
		"a depends_on edge to the removed stack and a reader left unchanged refuse": {
			head: &v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{eks, apps},
				Edges: []v1.Edge{{From: v1.StackRef(eks.Key), To: v1.StackRef(vpc.Key), Type: v1.EdgeDependsOn}}},
			removed: removedVPC,
			refused: []string{"stack stacks/prod/apps reads the state of stack stacks/prod/vpc", "stack stacks/prod/eks depends_on stack stacks/prod/vpc"},
		},
		"a depends_on dropped at the head passes, a reader of the default branch is refused although the head may have dropped its read": {
			head:    &v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{eks, apps}},
			removed: removedVPC,
			refused: []string{"stack stacks/prod/apps reads the state of stack stacks/prod/vpc"},
		},
		"a renamed stack keeps its readers on the same state object": {
			head: &v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{eks, apps, net},
				Edges: []v1.Edge{
					{From: v1.StackRef(eks.Key), To: v1.StackRef(net.Key), Type: v1.EdgeDependsOn},
					readsState(apps.Key, net.Key, "acme-state", "prod/vpc.tfstate"),
				}},
			removed: removedVPC,
		},
		"a reader of the same bucket and key on another storage service is still refused": {
			head: &v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{eks, apps, net},
				Edges: []v1.Edge{
					{From: v1.StackRef(eks.Key), To: v1.StackRef(net.Key), Type: v1.EdgeDependsOn},
					{From: v1.StackRef(apps.Key), To: v1.StackRef(net.Key), Type: v1.EdgeReadsState, Inferred: true,
						Meta: map[string]string{"bucket": "acme-state", "key": "prod/vpc.tfstate", "endpoint": "https://minio.acme.internal"}},
				}},
			removed: removedVPC,
			refused: []string{"stack stacks/prod/apps reads the state of stack stacks/prod/vpc"},
		},
		"an external stack's edge and a removed dependent do not count": {
			head: &v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{tgw},
				Edges: []v1.Edge{{From: v1.StackRef(tgw.Key), To: v1.StackRef(vpc.Key), Type: v1.EdgeDependsOn}}},
			removed: []v1.RemovedStack{{Key: vpc.Key}, {Key: eks.Key}, {Key: apps.Key}},
		},
		"a depends_on to a key that never existed is not a removal": {
			head: &v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{vpc, eks, apps},
				Edges: []v1.Edge{{From: v1.StackRef(eks.Key), To: v1.StackRef("stacks/prod/typo"), Type: v1.EdgeDependsOn}}},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.refused, removalDependencies(tc.head, def, tc.removed))
		})
	}
}

func TestRemovalDependenciesMovedReader(t *testing.T) {
	backend := func(key string) *v1.Backend { return &v1.Backend{Type: "s3", Bucket: "acme-state", Key: key} }
	vpc := v1.Stack{Key: "stacks/prod/vpc", Path: "stacks/prod/vpc", Backend: backend("prod/vpc.tfstate")}
	apps := v1.Stack{Key: "stacks/prod/apps", Path: "stacks/prod/apps", Backend: backend("prod/apps.tfstate")}
	def := &v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{apps, vpc},
		Edges: []v1.Edge{readsState(apps.Key, vpc.Key, "acme-state", "prod/vpc.tfstate")}}
	moved := v1.Stack{Key: "stacks/prod/applications", Path: "stacks/prod/applications", Backend: backend("prod/apps.tfstate")}
	net := v1.Stack{Key: "stacks/prod/net", Path: "stacks/prod/net", Backend: backend("prod/vpc.tfstate")}
	removed := []v1.RemovedStack{{Key: apps.Key, Path: apps.Path}, {Key: vpc.Key, Path: vpc.Path}}

	assert.Equal(t, []string{"stack stacks/prod/applications, moved from stacks/prod/apps, reads the state of stack stacks/prod/vpc"},
		removalDependencies(&v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{moved}}, def, removed),
		"a reader moved to another directory with its state object")
	assert.Empty(t, removalDependencies(&v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{moved, net},
		Edges: []v1.Edge{readsState(moved.Key, net.Key, "acme-state", "prod/vpc.tfstate")}}, def, removed),
		"a moved reader that reads the same state object under the producer's new key")

	fresh := v1.Stack{Key: "stacks/prod/web", Path: "stacks/prod/web", Backend: backend("prod/web.tfstate")}
	assert.Empty(t, removalDependencies(&v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{fresh}}, def, removed),
		"a reader removed with its producer")
}

func TestRemovalDependenciesInstanceAlias(t *testing.T) {
	network := v1.Stack{Key: "infra/network:production", Path: "infra/network", Instance: "production"}
	staging := v1.Stack{Key: "infra/network:staging", Path: "infra/network", Instance: "staging"}
	app := v1.Stack{Key: "infra/app:production", Path: "infra/app", Instance: "production"}
	alias := v1.Edge{From: v1.StackRef(app.Key), To: v1.StackRef("infra/network"), Type: v1.EdgeDependsOn}
	head := &v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{app}, Edges: []v1.Edge{alias}}
	removed := []v1.RemovedStack{{Key: network.Key, Path: network.Path}}
	refusal := []string{"stack infra/app:production depends_on stack infra/network:production"}

	assert.Equal(t, refusal, removalDependencies(head, &v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{network, app}}, removed),
		"the directory's only instance on the default branch")
	assert.Equal(t, refusal, removalDependencies(head, &v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{network, staging, app}}, removed),
		"the instance of the dependent's own name")

	unnamed := app
	unnamed.Instance = ""
	assert.Equal(t, refusal, removalDependencies(&v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{unnamed}, Edges: []v1.Edge{alias}},
		&v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{network, staging, app}}, removed),
		"a dependent uploaded without its instance takes it from its key")

	other := v1.Stack{Key: "infra/app:qa", Path: "infra/app", Instance: "qa"}
	head = &v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{other},
		Edges: []v1.Edge{{From: v1.StackRef(other.Key), To: v1.StackRef("infra/network"), Type: v1.EdgeDependsOn}}}
	assert.Empty(t, removalDependencies(head, &v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{network, staging, other}}, removed),
		"an entry the default branch could not resolve either is not a removal")
}

func TestChangesUnder(t *testing.T) {
	changed := []string{"stacks/prod/vpc/main.tf", "./stacks/prod/eks/versions.tf"}
	assert.True(t, changesUnder(changed, "stacks/prod/vpc"))
	assert.True(t, changesUnder(changed, "stacks/prod/eks"))
	assert.False(t, changesUnder(changed, "stacks/prod/vp"), "a sibling with a common prefix is not under the directory")
	assert.False(t, changesUnder(changed, "stacks/prod/vpc/sub"))
	assert.True(t, changesUnder(changed, ""), "every path is under the repository root")
	assert.False(t, changesUnder(nil, ""))

	gitlink := []string{"vendor/infra"}
	assert.True(t, changesUnder(gitlink, "vendor/infra/db"), "a submodule bump changes every directory inside the submodule")
	assert.True(t, changesUnder(gitlink, "vendor/infra"), "a submodule bump changes the submodule's own directory")
	assert.False(t, changesUnder(gitlink, "vendor/infra-db"), "a sibling with a common prefix is not inside the submodule")
}

func TestBackendObject(t *testing.T) {
	st := v1.Stack{Key: "stacks/prod/apps:blue", Workspace: "blue",
		Backend: &v1.Backend{Type: "s3", Bucket: "acme-state", Key: "prod/apps.tfstate", Region: "eu-west-1", Endpoint: "https://r2.acme.example"}}
	assert.Equal(t, &v1.StateObject{Bucket: "acme-state", Key: "env:/blue/prod/apps.tfstate", Region: "eu-west-1", Endpoint: "https://r2.acme.example"}, backendObject(st))
	st.Workspace, st.Backend.WorkspaceKeyPrefix = "blue", "workspaces"
	assert.Equal(t, "workspaces/blue/prod/apps.tfstate", backendObject(st).Key)
	assert.Nil(t, backendObject(v1.Stack{Backend: &v1.Backend{Type: "gcs", Bucket: "b", Key: "k"}}))
	assert.Nil(t, backendObject(v1.Stack{Backend: &v1.Backend{Type: "s3", Bucket: "b"}}))
	assert.Nil(t, backendObject(v1.Stack{}))
}

func TestPlanViewRemovalRefusal(t *testing.T) {
	reason := removalRefusal([]string{"stack stacks/prod/eks depends_on stack stacks/prod/vpc"})
	graphID := uuid.New()
	none := []v1.RemovedStack{}
	failed := store.Run{Status: v1.RunFailed, GraphID: &graphID, Removed: none, Warnings: []string{"stack x has no environment mapping", resolveFailurePrefix + reason}}
	assert.Equal(t, "This pull request removes a stack that a stack left in the graph still depends on: stack stacks/prod/eks depends_on stack stacks/prod/vpc. "+
		"Deleting a stack's directory destroys nothing, and the dependent would keep running against what the removed stack left behind. "+
		"Remove each dependency in a pull request merged before this one, or keep the stack.",
		planView{runs: []store.Run{{Status: v1.RunPending}, failed}}.removalRefusal(), "a newer run that has no graph yet does not lift the refusal")
	assert.NotEmpty(t, planView{runs: []store.Run{{Status: v1.RunPlanning, GraphID: &graphID}, failed}}.removalRefusal(), "a newer server plan, which no upload resolved, does not lift it")
	assert.Empty(t, planView{runs: []store.Run{{Status: v1.RunPlanned, GraphID: &graphID, Removed: none}, failed}}.removalRefusal(), "a newer resolution of the commit that passed lifts it")
	assert.Empty(t, planView{runs: []store.Run{{Status: v1.RunFailed, GraphID: &graphID, Removed: none, Warnings: []string{resolveFailurePrefix + "too many stacks"}}}}.removalRefusal())
	assert.Empty(t, planView{runs: []store.Run{{Status: v1.RunPlanned, GraphID: &graphID, Removed: none, Warnings: failed.Warnings}}}.removalRefusal(), "only a failed run refuses")
	assert.Empty(t, planView{}.removalRefusal())

	removed := []v1.RemovedStack{{Key: "stacks/prod/vpc"}}
	assert.Equal(t, removed, planView{runs: []store.Run{{}, {Removed: removed}}}.removed(), "a newer run no graph upload resolved keeps the older list")
	assert.Empty(t, planView{runs: []store.Run{{Removed: []v1.RemovedStack{}}, {Removed: removed}}}.removed(), "a newer resolution that removes nothing replaces it")
	assert.Nil(t, planView{}.removed())
}
