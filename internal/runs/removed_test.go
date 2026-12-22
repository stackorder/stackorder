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
		head     *v1.Graph
		removed  []v1.RemovedStack
		affected []v1.AffectedStack
		refused  []string
		warned   []string
	}{
		"a depends_on edge to the removed stack and a reader left unchanged refuse": {
			head: &v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{eks, apps},
				Edges: []v1.Edge{{From: v1.StackRef(eks.Key), To: v1.StackRef(vpc.Key), Type: v1.EdgeDependsOn}}},
			removed: removedVPC,
			refused: []string{"stack stacks/prod/apps reads the state of stack stacks/prod/vpc", "stack stacks/prod/eks depends_on stack stacks/prod/vpc"},
		},
		"dependents edited off the removed stack pass, an edited reader is warned about": {
			head:     &v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{eks, apps}},
			removed:  removedVPC,
			affected: []v1.AffectedStack{{Key: eks.Key, Reasons: []v1.Reason{v1.ReasonChanged}}, {Key: apps.Key, Reasons: []v1.Reason{v1.ReasonChanged}}},
			warned: []string{"stack stacks/prod/apps read the state of stack stacks/prod/vpc on the default branch, and this pull request removes stacks/prod/vpc and changes stacks/prod/apps; " +
				"check that stacks/prod/apps no longer reads that state"},
		},
		"a reader that reaches the state only through a module change is still refused": {
			head:     &v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{eks, apps}},
			removed:  removedVPC,
			affected: []v1.AffectedStack{{Key: apps.Key, Reasons: []v1.Reason{v1.ReasonModule}}},
			refused:  []string{"stack stacks/prod/apps reads the state of stack stacks/prod/vpc"},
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
			refused, warned := removalDependencies(tc.head, def, tc.removed, tc.affected)
			assert.Equal(t, tc.refused, refused)
			assert.Equal(t, tc.warned, warned)
		})
	}
}

func TestRemovalDependenciesInstanceAlias(t *testing.T) {
	network := v1.Stack{Key: "infra/network:production", Path: "infra/network", Instance: "production"}
	staging := v1.Stack{Key: "infra/network:staging", Path: "infra/network", Instance: "staging"}
	app := v1.Stack{Key: "infra/app:production", Path: "infra/app", Instance: "production"}
	alias := v1.Edge{From: v1.StackRef(app.Key), To: v1.StackRef("infra/network"), Type: v1.EdgeDependsOn}
	head := &v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{app}, Edges: []v1.Edge{alias}}
	removed := []v1.RemovedStack{{Key: network.Key, Path: network.Path}}
	refusal := []string{"stack infra/app:production depends_on stack infra/network:production"}

	refused, _ := removalDependencies(head, &v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{network, app}}, removed, nil)
	assert.Equal(t, refusal, refused, "the directory's only instance on the default branch")

	refused, _ = removalDependencies(head, &v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{network, staging, app}}, removed, nil)
	assert.Equal(t, refusal, refused, "the instance of the dependent's own name")

	other := v1.Stack{Key: "infra/app:qa", Path: "infra/app", Instance: "qa"}
	head = &v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{other},
		Edges: []v1.Edge{{From: v1.StackRef(other.Key), To: v1.StackRef("infra/network"), Type: v1.EdgeDependsOn}}}
	refused, _ = removalDependencies(head, &v1.Graph{Repo: "acme/infra", Stacks: []v1.Stack{network, staging, other}}, removed, nil)
	assert.Empty(t, refused, "an entry the default branch could not resolve either is not a removal")
}

func TestChangesUnder(t *testing.T) {
	changed := []string{"stacks/prod/vpc/main.tf", "./stacks/prod/eks/versions.tf"}
	assert.True(t, changesUnder(changed, "stacks/prod/vpc"))
	assert.True(t, changesUnder(changed, "stacks/prod/eks"))
	assert.False(t, changesUnder(changed, "stacks/prod/vp"), "a sibling with a common prefix is not under the directory")
	assert.False(t, changesUnder(changed, "stacks/prod/vpc/sub"))
	assert.True(t, changesUnder(changed, ""), "every path is under the repository root")
	assert.False(t, changesUnder(nil, ""))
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
	failed := store.Run{Status: v1.RunFailed, GraphID: &graphID, Warnings: []string{"stack x has no environment mapping", resolveFailurePrefix + reason}}
	assert.Equal(t, "This pull request removes a stack that a stack left in the graph still depends on: stack stacks/prod/eks depends_on stack stacks/prod/vpc. "+
		"Deleting a stack's directory destroys nothing, and the dependent would keep running against what the removed stack left behind. "+
		"Remove each dependency in a pull request merged before this one, or keep the stack.",
		planView{runs: []store.Run{{Status: v1.RunPending}, failed}}.removalRefusal(), "a newer run that has no graph yet does not lift the refusal")
	assert.Empty(t, planView{runs: []store.Run{{Status: v1.RunPlanned, GraphID: &graphID}, failed}}.removalRefusal(), "a newer resolution of the commit that passed lifts it")
	assert.Empty(t, planView{runs: []store.Run{{Status: v1.RunFailed, GraphID: &graphID, Warnings: []string{resolveFailurePrefix + "too many stacks"}}}}.removalRefusal())
	assert.Empty(t, planView{runs: []store.Run{{Status: v1.RunPlanned, GraphID: &graphID, Warnings: failed.Warnings}}}.removalRefusal(), "only a failed run refuses")
	assert.Empty(t, planView{}.removalRefusal())

	removed := []v1.RemovedStack{{Key: "stacks/prod/vpc"}}
	assert.Equal(t, removed, planView{runs: []store.Run{{}, {Removed: removed}}}.removed())
	assert.Nil(t, planView{}.removed())
}
