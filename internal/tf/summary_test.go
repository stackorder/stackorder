package tf

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"
	tfjson "github.com/hashicorp/terraform-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func loadPlan(t *testing.T, name string) *tfjson.Plan {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	p, err := ParsePlanJSON(data)
	require.NoError(t, err)
	return p
}

func TestSummarize(t *testing.T) {
	tests := []struct {
		fixture   string
		want      v1.PlanSummary
		wantAddrs []string
		wantEmpty bool
	}{
		{
			fixture: "create.json",
			want: v1.PlanSummary{
				Adds:          2,
				Added:         []string{"aws_s3_bucket.logs", "module.vpc.aws_vpc.this"},
				OutputChanges: 1,
			},
			wantAddrs: []string{"aws_s3_bucket.logs", "module.vpc.aws_vpc.this"},
		},
		{
			fixture: "update.json",
			want: v1.PlanSummary{
				Changes: 2,
				Changed: []string{"aws_instance.web[0]", "aws_security_group.web"},
			},
			wantAddrs: []string{"aws_instance.web[0]", "aws_security_group.web"},
		},
		{
			fixture: "delete.json",
			want: v1.PlanSummary{
				Destroys:      2,
				Destroyed:     []string{`aws_iam_user.u["bob"]`, "module.legacy.aws_sqs_queue.jobs"},
				OutputChanges: 1,
			},
			wantAddrs: []string{`aws_iam_user.u["bob"]`, "module.legacy.aws_sqs_queue.jobs"},
		},
		{
			fixture: "replace.json",
			want: v1.PlanSummary{
				Destroys:      1,
				Destroyed:     []string{"aws_launch_template.lt"},
				Replaces:      3,
				Replaced:      []string{"aws_instance.db", "aws_launch_template.lt", "random_id.suffix"},
				OutputChanges: 1,
			},
			wantAddrs: []string{"aws_instance.db", "aws_launch_template.lt", "random_id.suffix"},
		},
		{
			fixture: "import.json",
			want: v1.PlanSummary{
				Adds:    1,
				Added:   []string{"aws_s3_bucket_policy.legacy"},
				Changes: 1,
				Changed: []string{"aws_iam_role.deploy"},
				Imports: 2,
			},
			wantAddrs: []string{"aws_iam_role.deploy", "aws_s3_bucket_policy.legacy"},
		},
		{
			fixture: "move.json",
			want: v1.PlanSummary{
				Changes: 1,
				Changed: []string{"module.network.aws_vpc.main"},
				Moves:   1,
			},
			wantAddrs: []string{"module.network.aws_vpc.main"},
		},
		{
			fixture: "forget.json",
			want: v1.PlanSummary{
				Adds:      2,
				Added:     []string{"aws_instance.bastion", "aws_lb.public"},
				Forgets:   4,
				Forgotten: []string{"aws_cloudwatch_log_group.old", "aws_instance.bastion", "aws_lb.public", "module.legacy.aws_sqs_queue.jobs"},
			},
			wantAddrs: []string{"aws_cloudwatch_log_group.old", "aws_instance.bastion", "aws_lb.public", "module.legacy.aws_sqs_queue.jobs"},
		},
		{
			fixture:   "noop.json",
			want:      v1.PlanSummary{},
			wantEmpty: true,
		},
		{
			fixture: "outputs.json",
			want:    v1.PlanSummary{OutputChanges: 3},
		},
		{
			fixture: "mixed.json",
			want: v1.PlanSummary{
				Adds:          2,
				Added:         []string{`aws_subnet.private["a"]`, `aws_subnet.private["b"]`},
				Changes:       1,
				Changed:       []string{"aws_db_instance.main"},
				Destroys:      1,
				Destroyed:     []string{"aws_nat_gateway.this[0]"},
				Replaces:      1,
				Replaced:      []string{"aws_eip.nat"},
				Imports:       1,
				Moves:         1,
				Forgets:       1,
				Forgotten:     []string{"aws_cloudwatch_log_group.old"},
				OutputChanges: 1,
			},
			wantAddrs: []string{
				"aws_cloudwatch_log_group.old", "aws_db_instance.main", "aws_eip.nat", "aws_nat_gateway.this[0]",
				`aws_subnet.private["a"]`, `aws_subnet.private["b"]`,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.fixture, func(t *testing.T) {
			p := loadPlan(t, tt.fixture)
			got := Summarize(p)
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Fatalf("Summarize mismatch (-want +got):\n%s", diff)
			}
			assert.Equal(t, tt.wantEmpty, got.Empty())
			assert.Equal(t, tt.wantAddrs, AddressSet(p))
			assert.Equal(t, tt.wantAddrs, SummaryAddressSet(got))
			assert.Equal(t, got, Summarize(loadPlan(t, tt.fixture)), "Summarize must be deterministic")
		})
	}
}

func TestSummarizeNil(t *testing.T) {
	tests := []struct {
		name string
		plan *tfjson.Plan
	}{
		{name: "nil plan", plan: nil},
		{name: "nil entries", plan: &tfjson.Plan{
			ResourceChanges: []*tfjson.ResourceChange{nil, {Address: "a.b"}},
			OutputChanges:   map[string]*tfjson.Change{"x": nil, "y": {}},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := Summarize(tt.plan)
			assert.True(t, s.Empty())
			assert.Nil(t, AddressSet(tt.plan))
		})
	}
}

func TestSameAddressSet(t *testing.T) {
	tests := []struct {
		name string
		a, b []string
		want bool
	}{
		{name: "both empty", want: true},
		{name: "nil and empty", a: nil, b: []string{}, want: true},
		{name: "same order", a: []string{"a.x", "b.y"}, b: []string{"a.x", "b.y"}, want: true},
		{name: "different order", a: []string{"b.y", "a.x"}, b: []string{"a.x", "b.y"}, want: true},
		{name: "duplicates ignored", a: []string{"a.x", "a.x", "b.y"}, b: []string{"b.y", "a.x"}, want: true},
		{name: "extra address", a: []string{"a.x"}, b: []string{"a.x", "b.y"}, want: false},
		{name: "different address", a: []string{"a.x"}, b: []string{"a.y"}, want: false},
		{name: "one empty", a: []string{"a.x"}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, SameAddressSet(tt.a, tt.b))
			assert.Equal(t, tt.want, SameAddressSet(tt.b, tt.a))
		})
	}
}

func TestSameAddressSetDoesNotMutate(t *testing.T) {
	a := []string{"b.y", "a.x"}
	SameAddressSet(a, []string{"a.x", "b.y"})
	assert.Equal(t, []string{"b.y", "a.x"}, a)
}

func TestSameChanges(t *testing.T) {
	plan := func(js string) *tfjson.Plan {
		t.Helper()
		p, err := ParsePlanJSON([]byte(js))
		require.NoError(t, err)
		return p
	}
	const subnets = `{"format_version":"1.2","resource_changes":[
		{"address":"aws_eks_node_group.main","mode":"managed","type":"aws_eks_node_group","name":"main",
		 "change":{"actions":["update"],"before":{"subnet_ids":["a","b"],"desired":2},"after":{"subnet_ids":["a","b"],"desired":3},"after_unknown":{}}},
		{"address":"aws_iam_role.node","mode":"managed","type":"aws_iam_role","name":"node",
		 "change":{"actions":["no-op"],"before":{"name":"node"},"after":{"name":"node"}}},
		{"address":"data.aws_caller_identity.current","mode":"data","type":"aws_caller_identity","name":"current",
		 "change":{"actions":["read"],"before":null,"after":{}}}
	],"output_changes":{"cluster":{"actions":["no-op"],"before":"main","after":"main"}}}`
	reviewed := plan(subnets)

	tests := []struct {
		name string
		plan string
		want bool
	}{
		{name: "identical", plan: subnets, want: true},
		{name: "no-op resources and prior state differ", want: true, plan: `{"format_version":"1.2","resource_changes":[
			{"address":"aws_eks_node_group.main","mode":"managed","type":"aws_eks_node_group","name":"main",
			 "change":{"actions":["update"],"before":{"subnet_ids":["a","b"],"desired":1},"after":{"subnet_ids":["a","b"],"desired":3},"after_unknown":{}}},
			{"address":"aws_iam_role.other","mode":"managed","type":"aws_iam_role","name":"other",
			 "change":{"actions":["no-op"],"before":{"name":"x"},"after":{"name":"x"}}},
			{"address":"data.aws_caller_identity.current","mode":"data","type":"aws_caller_identity","name":"current",
			 "change":{"actions":["read"],"before":null,"after":{}}}
		]}`},
		{name: "a data read deferred with another configuration", want: false, plan: `{"format_version":"1.2","resource_changes":[
			{"address":"aws_eks_node_group.main","mode":"managed","type":"aws_eks_node_group","name":"main",
			 "change":{"actions":["update"],"before":{"subnet_ids":["a","b"],"desired":2},"after":{"subnet_ids":["a","b"],"desired":3},"after_unknown":{}}},
			{"address":"data.aws_caller_identity.current","mode":"data","type":"aws_caller_identity","name":"current",
			 "change":{"actions":["read"],"before":null,"after":{"filter":"vpc-2"}}}
		],"output_changes":{"cluster":{"actions":["no-op"],"before":"main","after":"main"}}}`},
		{name: "a data read no longer deferred", want: false, plan: `{"format_version":"1.2","resource_changes":[
			{"address":"aws_eks_node_group.main","mode":"managed","type":"aws_eks_node_group","name":"main",
			 "change":{"actions":["update"],"before":{"subnet_ids":["a","b"],"desired":2},"after":{"subnet_ids":["a","b"],"desired":3},"after_unknown":{}}}
		]}`},
		{name: "a new planned value", want: false, plan: `{"format_version":"1.2","resource_changes":[
			{"address":"aws_eks_node_group.main","mode":"managed","type":"aws_eks_node_group","name":"main",
			 "change":{"actions":["update"],"before":{"subnet_ids":["a","b"],"desired":2},"after":{"subnet_ids":["a","b","c"],"desired":3},"after_unknown":{}}}
		]}`},
		{name: "a value now unknown", want: false, plan: `{"format_version":"1.2","resource_changes":[
			{"address":"aws_eks_node_group.main","mode":"managed","type":"aws_eks_node_group","name":"main",
			 "change":{"actions":["update"],"before":{"subnet_ids":["a","b"],"desired":2},"after":{"desired":3},"after_unknown":{"subnet_ids":true}}}
		]}`},
		{name: "other actions", want: false, plan: `{"format_version":"1.2","resource_changes":[
			{"address":"aws_eks_node_group.main","mode":"managed","type":"aws_eks_node_group","name":"main",
			 "change":{"actions":["delete","create"],"before":{"subnet_ids":["a","b"],"desired":2},"after":{"subnet_ids":["a","b"],"desired":3},"after_unknown":{}}}
		]}`},
		{name: "an extra resource change", want: false, plan: `{"format_version":"1.2","resource_changes":[
			{"address":"aws_eks_node_group.main","mode":"managed","type":"aws_eks_node_group","name":"main",
			 "change":{"actions":["update"],"before":{"subnet_ids":["a","b"],"desired":2},"after":{"subnet_ids":["a","b"],"desired":3},"after_unknown":{}}},
			{"address":"aws_iam_role.node","mode":"managed","type":"aws_iam_role","name":"node",
			 "change":{"actions":["update"],"before":{"name":"node"},"after":{"name":"node2"}}}
		]}`},
		{name: "an output change", want: false, plan: `{"format_version":"1.2","resource_changes":[
			{"address":"aws_eks_node_group.main","mode":"managed","type":"aws_eks_node_group","name":"main",
			 "change":{"actions":["update"],"before":{"subnet_ids":["a","b"],"desired":2},"after":{"subnet_ids":["a","b"],"desired":3},"after_unknown":{}}}
		],"output_changes":{"cluster":{"actions":["update"],"before":"main","after":"blue"}}}`},
		{name: "a move", want: false, plan: `{"format_version":"1.2","resource_changes":[
			{"address":"aws_eks_node_group.main","mode":"managed","type":"aws_eks_node_group","name":"main",
			 "change":{"actions":["update"],"before":{"subnet_ids":["a","b"],"desired":2},"after":{"subnet_ids":["a","b"],"desired":3},"after_unknown":{}}},
			{"address":"aws_iam_role.node","previous_address":"aws_iam_role.old","mode":"managed","type":"aws_iam_role","name":"node",
			 "change":{"actions":["no-op"],"before":{"name":"node"},"after":{"name":"node"}}}
		]}`},
		{name: "empty", want: false, plan: `{"format_version":"1.2"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := plan(tt.plan)
			assert.Equal(t, tt.want, SameChanges(reviewed, p))
			assert.Equal(t, tt.want, SameChanges(p, reviewed))
		})
	}
	assert.True(t, SameChanges(nil, plan(`{"format_version":"1.2"}`)))
}

func TestSameChangesComparesWhichObjects(t *testing.T) {
	plan := func(change string) *tfjson.Plan {
		t.Helper()
		p, err := ParsePlanJSON([]byte(`{"format_version":"1.2","resource_changes":[
			{"address":"aws_eks_node_group.main","mode":"managed","type":"aws_eks_node_group","name":"main","change":` + change + `}]}`))
		require.NoError(t, err)
		return p
	}
	tests := []struct {
		name     string
		a, b     string
		wantSame bool
	}{
		{name: "the same import", wantSame: true,
			a: `{"actions":["no-op"],"before":null,"after":{"name":"main"},"importing":{"id":"main"}}`,
			b: `{"actions":["no-op"],"before":null,"after":{"name":"main"},"importing":{"id":"main"}}`},
		{name: "another import ID",
			a: `{"actions":["no-op"],"before":null,"after":{"name":"main"},"importing":{"id":"main"}}`,
			b: `{"actions":["no-op"],"before":null,"after":{"name":"main"},"importing":{"id":"blue"}}`},
		{name: "the delete of another object",
			a: `{"actions":["delete"],"before":{"name":"main"},"after":null,"before_identity":{"name":"main"}}`,
			b: `{"actions":["delete"],"before":{"name":"blue"},"after":null,"before_identity":{"name":"blue"}}`},
		{name: "the same delete without identities", wantSame: true,
			a: `{"actions":["delete"],"before":{"id":"i-1"},"after":null}`,
			b: `{"actions":["delete"],"before":{"id":"i-1"},"after":null}`},
		{name: "the delete of another object without identities",
			a: `{"actions":["delete"],"before":{"id":"i-1"},"after":null}`,
			b: `{"actions":["delete"],"before":{"id":"i-2"},"after":null}`},
		{name: "the replace of another object without identities",
			a: `{"actions":["delete","create"],"before":{"id":"i-1"},"after":{"name":"main"}}`,
			b: `{"actions":["delete","create"],"before":{"id":"i-2"},"after":{"name":"main"}}`},
		{name: "the forget of another object without identities",
			a: `{"actions":["forget"],"before":{"id":"i-1"},"after":null}`,
			b: `{"actions":["forget"],"before":{"id":"i-2"},"after":null}`},
		{name: "the same forget without identities", wantSame: true,
			a: `{"actions":["forget"],"before":{"id":"i-1"},"after":null}`,
			b: `{"actions":["forget"],"before":{"id":"i-1"},"after":null}`},
		{name: "adjacent integers too large for a float64",
			a: `{"actions":["update"],"before":{"size":1},"after":{"size":9007199254740992}}`,
			b: `{"actions":["update"],"before":{"size":1},"after":{"size":9007199254740993}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantSame, SameChanges(plan(tt.a), plan(tt.b)))
		})
	}
}

func TestNoChanges(t *testing.T) {
	plan := func(js string) *tfjson.Plan {
		t.Helper()
		p, err := ParsePlanJSON([]byte(js))
		require.NoError(t, err)
		return p
	}
	assert.True(t, NoChanges(nil))
	assert.True(t, NoChanges(plan(`{"format_version":"1.2","resource_changes":[
		{"address":"aws_iam_role.node","mode":"managed","type":"aws_iam_role","name":"node","change":{"actions":["no-op"],"before":{},"after":{}}},
		{"address":"data.aws_caller_identity.current","mode":"data","type":"aws_caller_identity","name":"current","change":{"actions":["read"],"before":null,"after":{}}}
	],"output_changes":{"cluster":{"actions":["no-op"],"before":"main","after":"main"}}}`)))

	forget := plan(`{"format_version":"1.2","resource_changes":[
		{"address":"aws_iam_role.node","mode":"managed","type":"aws_iam_role","name":"node","change":{"actions":["forget"],"before":{},"after":null}}]}`)
	assert.False(t, Summarize(forget).Empty(), "the summary counts a forget")
	assert.False(t, NoChanges(forget))
	assert.False(t, NoChanges(plan(`{"format_version":"1.2","output_changes":{"cluster":{"actions":["update"],"before":"main","after":"blue"}}}`)))
}

func TestSameChangesComparesActionInvocations(t *testing.T) {
	plan := func(invocations string) *tfjson.Plan {
		t.Helper()
		p, err := ParsePlanJSON([]byte(`{"format_version":"1.2","resource_changes":[
			{"address":"aws_eks_node_group.main","mode":"managed","type":"aws_eks_node_group","name":"main",
			 "change":{"actions":["update"],"before":{"desired":2},"after":{"desired":3},"after_unknown":{}}}
		],"action_invocations":[` + invocations + `]}`))
		require.NoError(t, err)
		return p
	}
	invoke := func(subnet string) string {
		return `{"address":"action.aws_lambda_invoke.notify","type":"aws_lambda_invoke","name":"notify",
			"config_values":{"payload":"` + subnet + `"},"config_unknown":{},"config_sensitive":{},
			"lifecycle_action_trigger":{"triggering_resource_address":"aws_eks_node_group.main","action_trigger_event":"after_update","action_trigger_block_index":0,"actions_list_index":0}}`
	}
	reviewed := plan(invoke("subnet-a"))

	assert.True(t, SameChanges(reviewed, plan(invoke("subnet-a"))))
	assert.False(t, SameChanges(reviewed, plan(invoke("subnet-b"))), "the action is invoked with another configuration")
	assert.False(t, SameChanges(reviewed, plan("")), "the action is no longer invoked")

	actionOnly, err := ParsePlanJSON([]byte(`{"format_version":"1.2","action_invocations":[` + invoke("subnet-a") + `]}`))
	require.NoError(t, err)
	assert.False(t, NoChanges(actionOnly), "a plan that invokes an action is not empty")
}

func TestIncompletePlansHaveChanges(t *testing.T) {
	plan := func(js string) *tfjson.Plan {
		t.Helper()
		p, err := ParsePlanJSON([]byte(js))
		require.NoError(t, err)
		return p
	}
	const role = `{"address":"aws_iam_role.node","mode":"managed","type":"aws_iam_role","name":"node","change":{"actions":["no-op"],"before":{},"after":{}}}`
	deferred := plan(`{"format_version":"1.2","complete":false,"resource_changes":[` + role + `],"deferred_changes":[
		{"reason":"instance_count_unknown","resource_change":{"address":"aws_eks_node_group.main","mode":"managed","type":"aws_eks_node_group","name":"main","change":{"actions":["create"],"before":null,"after":{}}}}]}`)
	partial := plan(`{"format_version":"1.2","complete":false,"resource_changes":[` + role + `]}`)

	assert.False(t, NoChanges(deferred), "a plan that defers changes is not empty")
	assert.False(t, NoChanges(partial), "a plan that is not complete is not empty")
	assert.False(t, SameChanges(deferred, deferred), "a plan that defers changes never matches")
	assert.False(t, SameChanges(partial, partial))
	assert.True(t, NoChanges(plan(`{"format_version":"1.2","complete":true,"resource_changes":[`+role+`]}`)))
	assert.True(t, NoChanges(plan(`{"format_version":"1.1","resource_changes":[`+role+`]}`)), "a plan format without complete counts as complete")
}

func TestSummarizeRefreshOnly(t *testing.T) {
	p := loadPlan(t, "refresh_only.json")
	want := v1.PlanSummary{
		Drifts:        2,
		Drifted:       []string{"aws_s3_bucket.old", "aws_security_group.web"},
		OutputChanges: 1,
	}
	got := SummarizeRefreshOnly(p)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("summary mismatch (-want +got):\n%s", diff)
	}
	assert.False(t, got.Empty(), "a refresh-only plan that found drift is not empty")
	assert.Equal(t, 0, got.Total(), "drift is not a resource action")
	assert.Equal(t, []string{"aws_s3_bucket.old", "aws_security_group.web"}, RefreshOnlyAddressSet(p))
	assert.Empty(t, Summarize(p).Drifted, "an ordinary summary never reads resource_drift")
	assert.Empty(t, AddressSet(p))
	assert.False(t, SameAddressSet(AddressSet(p), SummaryAddressSet(got)), "an ordinary plan never matches a refresh-only summary that found drift")
	assert.Equal(t, v1.PlanSummary{}, SummarizeRefreshOnly(nil))
	assert.False(t, v1.PlanSummary{Drifts: 1, Drifted: []string{"aws_s3_bucket.old"}}.Empty(), "drift alone is not empty")
}

func TestRefreshOnlyChanges(t *testing.T) {
	plan := func(js string) *tfjson.Plan {
		t.Helper()
		p, err := ParsePlanJSON([]byte(js))
		require.NoError(t, err)
		return p
	}
	drift := func(description string) *tfjson.Plan {
		return plan(`{"format_version":"1.2","resource_drift":[
			{"address":"aws_security_group.web","mode":"managed","type":"aws_security_group","name":"web",
			 "change":{"actions":["update"],"before":{"description":"web tier"},"after":{"description":"` + description + `"},"after_unknown":{}}}]}`)
	}
	none := plan(`{"format_version":"1.2","resource_drift":[
		{"address":"data.aws_caller_identity.current","mode":"data","type":"aws_caller_identity","name":"current",
		 "change":{"actions":["update"],"before":{},"after":{}}}]}`)

	assert.True(t, NoChanges(drift("console")), "an ordinary reading ignores drift")
	assert.False(t, NoRefreshOnlyChanges(drift("console")))
	assert.True(t, NoRefreshOnlyChanges(none), "a data source read is not drift")
	assert.True(t, NoRefreshOnlyChanges(nil))
	assert.True(t, SameChanges(drift("console"), drift("cli")), "an ordinary comparison ignores drift")
	assert.True(t, SameRefreshOnlyChanges(drift("console"), drift("console")))
	assert.False(t, SameRefreshOnlyChanges(drift("console"), drift("cli")), "the drift has other values")
	assert.False(t, SameRefreshOnlyChanges(drift("console"), none), "the drift is gone")
}
