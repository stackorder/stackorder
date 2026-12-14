package scan

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/graph"
)

func toolStack(key string, tool v1.Tool, backend *v1.Backend, cfg *v1.StackConfig) v1.Stack {
	st := defaultStack(key, backend, cfg)
	st.Tool = tool
	return st
}

func scanFiles(t *testing.T, files map[string]string, cfg *v1.RepoConfig) *v1.Graph {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		writeFile(t, root, rel, content)
	}
	g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo, SHA: "sha", Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func wantGraph(stacks []v1.Stack, modules []v1.Module, edges []v1.Edge, warnings ...string) *v1.Graph {
	g := &v1.Graph{Repo: fixtureRepo, SHA: "sha", Stacks: stacks, Modules: modules, Edges: edges, Warnings: warnings}
	if g.Stacks == nil {
		g.Stacks = []v1.Stack{}
	}
	if g.Modules == nil {
		g.Modules = []v1.Module{}
	}
	if g.Edges == nil {
		g.Edges = []v1.Edge{}
	}
	return g
}

func TestSelectFiles(t *testing.T) {
	names := []string{
		"backend.tofu", "main.tf", "main.tofu", "net.tf.json", "net.tofu.json",
		"vars.tf", "vars.tofu.json", "out.tofu.json", "override.tf", "override.tofu", "x_override.tf",
	}
	tests := []struct {
		tool v1.Tool
		want []string
	}{
		{v1.ToolTerraform, []string{"main.tf", "net.tf.json", "vars.tf", "override.tf", "x_override.tf"}},
		{v1.ToolTofu, []string{"backend.tofu", "main.tofu", "net.tofu.json", "vars.tf", "vars.tofu.json", "out.tofu.json", "override.tofu", "x_override.tf"}},
	}
	for _, tt := range tests {
		t.Run(string(tt.tool), func(t *testing.T) {
			if diff := cmp.Diff(tt.want, selectFiles(names, tt.tool)); diff != "" {
				t.Errorf("selectFiles mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSplitOverrides(t *testing.T) {
	primaries, overrides := splitOverrides([]string{
		"main.tf", "main.tofu", "override.tf", "override.tf.json", "override.tofu", "override.tofu.json",
		"a_override.tofu", "b_override.tofu.json", "overrides.tofu", "c_override.tofu.json.bak",
	})
	if diff := cmp.Diff([]string{"main.tf", "main.tofu", "overrides.tofu", "c_override.tofu.json.bak"}, primaries); diff != "" {
		t.Errorf("primaries mismatch (-want +got):\n%s", diff)
	}
	want := []string{"override.tf", "override.tf.json", "override.tofu", "override.tofu.json", "a_override.tofu", "b_override.tofu.json"}
	if diff := cmp.Diff(want, overrides); diff != "" {
		t.Errorf("overrides mismatch (-want +got):\n%s", diff)
	}
}

func TestScanOpenTofuFiles(t *testing.T) {
	files := map[string]string{
		"stacks/vpc/backend.tofu":  s3Block("b", "vpc.tfstate"),
		"stacks/vpc/main.tofu":     moduleBlock("net", "../../modules/net", `stack = "stacks/db"`),
		"stacks/app/main.tf":       s3Block("b", "app.tfstate"),
		"stacks/app/remote.tofu":   remoteStateBlock("vpc", "b", "vpc.tfstate"),
		"stacks/app/outputs.tofu":  outputsBlock("data", "db", `"stacks/db"`),
		"stacks/db/main.tf":        s3Block("b", "db.tfstate"),
		"modules/net/main.tofu":    moduleBlock("inner", "../inner"),
		"modules/net/outputs.tofu": outputsBlock("data", "db", "var.stack"),
		"modules/inner/main.tf":    "",
	}
	net, inner := fixtureRepo+"//modules/net", fixtureRepo+"//modules/inner"
	tofuEdges := []v1.Edge{
		usesModule(v1.ModuleRef(net), inner, "", "../inner"),
		readsOutputs("stacks/app", "stacks/db"),
		readsState("stacks/app", "stacks/vpc", "b", "vpc.tfstate"),
		readsOutputs("stacks/vpc", "stacks/db"),
		usesModule(v1.StackRef("stacks/vpc"), net, "", "../../modules/net"),
	}
	tofuModules := []v1.Module{
		{Key: inner, Kind: v1.ModuleLocal, Path: "modules/inner", Source: "../inner"},
		{Key: net, Kind: v1.ModuleLocal, Path: "modules/net", Source: "../../modules/net"},
	}
	tofuCfg := &v1.StackConfig{Tool: v1.ToolTofu}
	tests := []struct {
		name   string
		config *v1.RepoConfig
		extra  map[string]string
		want   *v1.Graph
	}{
		{
			name: "terraform ignores OpenTofu files",
			want: wantGraph(
				[]v1.Stack{
					defaultStack("stacks/app", state("b", "app.tfstate"), nil),
					defaultStack("stacks/db", state("b", "db.tfstate"), nil),
				},
				[]v1.Module{
					{Key: inner, Kind: v1.ModuleLocal, Path: "modules/inner", Source: "./modules/inner"},
					{Key: net, Kind: v1.ModuleLocal, Path: "modules/net", Source: "./modules/net"},
				},
				nil,
			),
		},
		{
			name:   "the root tool is tofu",
			config: &v1.RepoConfig{Tool: v1.ToolTofu},
			want: wantGraph(
				[]v1.Stack{
					toolStack("stacks/app", v1.ToolTofu, state("b", "app.tfstate"), nil),
					toolStack("stacks/db", v1.ToolTofu, state("b", "db.tfstate"), nil),
					toolStack("stacks/vpc", v1.ToolTofu, state("b", "vpc.tfstate"), nil),
				},
				tofuModules,
				tofuEdges,
			),
		},
		{
			name: "the stack tool is tofu",
			extra: map[string]string{
				"stacks/vpc/.stackorder.yaml": "tool: tofu\n",
				"stacks/app/.stackorder.yaml": "tool: tofu\n",
			},
			want: wantGraph(
				[]v1.Stack{
					toolStack("stacks/app", v1.ToolTofu, state("b", "app.tfstate"), tofuCfg),
					defaultStack("stacks/db", state("b", "db.tfstate"), nil),
					toolStack("stacks/vpc", v1.ToolTofu, state("b", "vpc.tfstate"), tofuCfg),
				},
				tofuModules,
				tofuEdges,
			),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			all := map[string]string{}
			for rel, content := range files {
				all[rel] = content
			}
			for rel, content := range tt.extra {
				all[rel] = content
			}
			got := scanFiles(t, all, tt.config)
			if diff := cmp.Diff(tt.want, got, ignoreTreeHash); diff != "" {
				t.Errorf("Scan mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestScanOpenTofuShadowsAndOverrides(t *testing.T) {
	files := map[string]string{
		"stacks/a/main.tf":            s3Block("b", "tf.tfstate") + moduleBlock("net", "../../lib/tf"),
		"stacks/a/main.tofu":          s3Block("b", "tofu.tfstate") + moduleBlock("net", "../../lib/tofu"),
		"stacks/a/remote.tf.json":     `{"data": {"terraform_remote_state": {"x": {"backend": "s3", "config": {"bucket": "b", "key": "x.tfstate"}}}}}`,
		"stacks/a/remote.tofu.json":   `{"data": {"terraform_remote_state": {"y": {"backend": "s3", "config": {"bucket": "b", "key": "y.tfstate"}}}}}`,
		"stacks/a/override.tofu":      moduleBlock("net", "../../lib/override"),
		"stacks/a/c_override.tofu":    outputsBlock("data", "z", `"stacks/w"`),
		"stacks/a/outputs.tf":         outputsBlock("data", "z", `"stacks/x"`),
		"stacks/x/main.tf":            s3Block("b", "x.tfstate"),
		"stacks/y/main.tf":            s3Block("b", "y.tfstate"),
		"stacks/w/main.tf":            s3Block("b", "w.tfstate"),
		"lib/tf/main.tf":              "",
		"lib/tofu/main.tf":            "",
		"lib/override/main.tf":        "",
		"stacks/a/.stackorder.yaml":   "tool: tofu\n",
		"stacks/a/ignored/main.tofu~": s3Block("b", "backup.tfstate"),
	}
	got := scanFiles(t, files, nil)
	override := fixtureRepo + "//lib/override"
	want := wantGraph(
		[]v1.Stack{
			toolStack("stacks/a", v1.ToolTofu, state("b", "tofu.tfstate"), &v1.StackConfig{Tool: v1.ToolTofu}),
			defaultStack("stacks/w", state("b", "w.tfstate"), nil),
			defaultStack("stacks/x", state("b", "x.tfstate"), nil),
			defaultStack("stacks/y", state("b", "y.tfstate"), nil),
		},
		[]v1.Module{{Key: override, Kind: v1.ModuleLocal, Path: "lib/override", Source: "../../lib/override"}},
		[]v1.Edge{
			readsOutputs("stacks/a", "stacks/w"),
			readsState("stacks/a", "stacks/y", "b", "y.tfstate"),
			usesModule(v1.StackRef("stacks/a"), override, "", "../../lib/override"),
		},
	)
	if diff := cmp.Diff(want, got, ignoreTreeHash); diff != "" {
		t.Errorf("Scan mismatch (-want +got):\n%s", diff)
	}
}

func TestScanTreeHashCoversOpenTofuFiles(t *testing.T) {
	for _, tool := range []v1.Tool{v1.ToolTerraform, v1.ToolTofu} {
		t.Run(string(tool), func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, root, "stacks/a/main.tf", s3Block("b", "a.tfstate"))
			writeFile(t, root, "stacks/a/remote.tofu", remoteStateBlock("x", "b", "x.tfstate"))
			cfg := &v1.RepoConfig{Tool: tool}
			hash := func() string {
				g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo, Config: cfg})
				if err != nil {
					t.Fatal(err)
				}
				return g.TreeHash
			}
			seen := map[string]string{"initial": hash()}
			for _, step := range []struct{ name, rel, content string }{
				{"edit .tofu", "stacks/a/remote.tofu", remoteStateBlock("x", "b", "y.tfstate")},
				{"add .tofu.json", "stacks/a/extra.tofu.json", "{}"},
			} {
				writeFile(t, root, step.rel, step.content)
				h := hash()
				for prev, ph := range seen {
					if ph == h {
						t.Errorf("%s: tree hash equals the one after %s", step.name, prev)
					}
				}
				seen[step.name] = h
			}
		})
	}
}

func TestScanInvalidStackConfigWithOpenTofuBackend(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		wantErr bool
	}{
		{
			name: "backend only in a .tofu file",
			files: map[string]string{
				"stacks/a/backend.tofu":     s3Block("b", "a.tfstate"),
				"stacks/a/.stackorder.yaml": "tool: pulumi\n",
			},
			wantErr: true,
		},
		{
			name: "s3 backend in a .tofu file shadowing a local backend",
			files: map[string]string{
				"stacks/a/main.tf":          "terraform {\n  backend \"local\" {}\n}\n",
				"stacks/a/main.tofu":        s3Block("b", "a.tfstate"),
				"stacks/a/.stackorder.yaml": "tool: tofuu\n",
			},
			wantErr: true,
		},
		{
			name: "no backend",
			files: map[string]string{
				"stacks/a/main.tofu":        "",
				"stacks/a/main.tf":          "",
				"stacks/a/.stackorder.yaml": "tool: pulumi\n",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for rel, content := range tt.files {
				writeFile(t, root, rel, content)
			}
			_, err := Scan(context.Background(), root, Options{Repo: fixtureRepo})
			if (err != nil) != tt.wantErr {
				t.Fatalf("Scan error = %v, want error %v", err, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), "stacks/a/.stackorder.yaml") {
				t.Errorf("error %q does not name the stack file", err)
			}
		})
	}
}

func TestScanModuleSharedByBothTools(t *testing.T) {
	files := map[string]string{
		"stacks/a/main.tf":           s3Block("b", "a.tfstate") + moduleBlock("shared", "../../lib/shared"),
		"stacks/b/main.tf":           s3Block("b", "b.tfstate") + moduleBlock("shared", "../../lib/shared"),
		"stacks/b/.stackorder.yaml":  "tool: tofu\n",
		"stacks/c/main.tf":           s3Block("b", "c.tfstate") + moduleBlock("solo", "../../modules/solo"),
		"stacks/c/.stackorder.yaml":  "tool: tofu\n",
		"lib/shared/main.tf":         moduleBlock("x", "../tf-only"),
		"lib/shared/main.tofu":       moduleBlock("x", "../tofu-only"),
		"lib/shared/common.tf":       moduleBlock("common", "../common"),
		"lib/tf-only/main.tf":        "",
		"lib/tofu-only/main.tf":      moduleBlock("deep", "../deep"),
		"lib/deep/main.tf":           "",
		"lib/common/main.tf":         "",
		"modules/solo/main.tf":       moduleBlock("x", "../tf-child"),
		"modules/solo/main.tofu":     moduleBlock("x", "../tofu-child"),
		"modules/tf-child/main.tf":   "",
		"modules/tofu-child/main.tf": "",
	}
	g := scanFiles(t, files, nil)
	mod := func(dir string) string { return fixtureRepo + "//" + dir }
	want := []v1.Edge{
		usesModule(v1.ModuleRef(mod("lib/shared")), mod("lib/common"), "", "../common"),
		usesModule(v1.ModuleRef(mod("lib/tofu-only")), mod("lib/deep"), "", "../deep"),
		usesModule(v1.ModuleRef(mod("modules/solo")), mod("modules/tofu-child"), "", "../tofu-child"),
		usesModule(v1.StackRef("stacks/a"), mod("lib/shared"), "", "../../lib/shared"),
		usesModule(v1.StackRef("stacks/a"), mod("lib/tf-only"), "", "../tf-only"),
		usesModule(v1.StackRef("stacks/b"), mod("lib/shared"), "", "../../lib/shared"),
		usesModule(v1.StackRef("stacks/b"), mod("lib/tofu-only"), "", "../tofu-only"),
		usesModule(v1.StackRef("stacks/c"), mod("modules/solo"), "", "../../modules/solo"),
	}
	if diff := cmp.Diff(want, g.Edges); diff != "" {
		t.Errorf("edges mismatch (-want +got):\n%s", diff)
	}
	for _, tt := range []struct {
		changed string
		want    []string
	}{
		{"lib/tf-only/main.tf", []string{"stacks/a"}},
		{"lib/tofu-only/main.tf", []string{"stacks/b"}},
		{"lib/deep/main.tf", []string{"stacks/b"}},
		{"lib/common/main.tf", []string{"stacks/a", "stacks/b"}},
		{"lib/shared/main.tofu", []string{"stacks/a", "stacks/b"}},
		{"modules/tf-child/main.tf", nil},
		{"modules/tofu-child/main.tf", []string{"stacks/c"}},
	} {
		t.Run(tt.changed, func(t *testing.T) {
			res, err := graph.Resolve(g, graph.Input{ChangedPaths: []string{tt.changed}})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, a := range res.Affected {
				got = append(got, a.Key)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("affected mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestScanOpenTofuModuleThroughSymlinkedDirectory(t *testing.T) {
	root := t.TempDir()
	for rel, content := range map[string]string{
		"stackorder.yaml":        "version: 1\ntool: tofu\n",
		"stacks/a/main.tf":       s3Block("b", "a.tfstate") + moduleBlock("m", "../../lib/alias"),
		"lib/real/main.tf":       moduleBlock("x", "../tf-child"),
		"lib/real/main.tofu":     moduleBlock("x", "../tofu-child"),
		"lib/tf-child/main.tf":   "",
		"lib/tofu-child/main.tf": "",
	} {
		writeFile(t, root, rel, content)
	}
	if err := os.Symlink("real", filepath.Join(root, "lib", "alias")); err != nil {
		t.Fatal(err)
	}
	g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo, SHA: "sha"})
	if err != nil {
		t.Fatal(err)
	}
	mod := func(dir string) string { return fixtureRepo + "//" + dir }
	want := []v1.Edge{
		usesModule(v1.ModuleRef(mod("lib/real")), mod("lib/tofu-child"), "", "../tofu-child"),
		usesModule(v1.StackRef("stacks/a"), mod("lib/real"), "", "../../lib/alias"),
	}
	if diff := cmp.Diff(want, g.Edges); diff != "" {
		t.Errorf("edges mismatch (-want +got):\n%s", diff)
	}
}

func TestScanSymlinkWatchesFollowTheReadingTool(t *testing.T) {
	root := t.TempDir()
	for rel, content := range map[string]string{
		"stacks/tf/main.tf":            s3Block("b", "tf.tfstate") + moduleBlock("m", "../../lib/shared"),
		"stacks/tofu/main.tf":          s3Block("b", "tofu.tfstate") + moduleBlock("m", "../../lib/shared"),
		"stacks/tofu/.stackorder.yaml": "tool: tofu\n",
		"lib/shared/main.tf":           "",
		"lib/shared/calls.tofu":        moduleBlock("one", "../alias"),
		"lib/shared/extra.tofu":        "",
		"lib/one/main.tf":              "",
		"shared/providers.tofu":        "",
		"shared/extra.tf":              "",
	} {
		writeFile(t, root, rel, content)
	}
	for rel, target := range map[string]string{
		"lib/alias":                 "one",
		"lib/shared/providers.tofu": "../../shared/providers.tofu",
		"lib/shared/extra.tf":       "../../shared/extra.tf",
	} {
		if err := os.Symlink(target, filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			t.Fatal(err)
		}
	}
	g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo, SHA: "sha"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, st := range g.Stacks {
		got[st.Key] = st.WatchPaths
	}
	want := map[string][]string{
		"stacks/tf":   {"shared/extra.tf"},
		"stacks/tofu": {"lib/alias", "shared/providers.tofu"},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("watch paths mismatch (-want +got):\n%s", diff)
	}
}
