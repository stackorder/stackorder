package scan

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/graph"
)

const fixtureRepo = "acme/infra"

var ignoreTreeHash = cmpopts.IgnoreFields(v1.Graph{}, "TreeHash")

func usesModule(from v1.NodeRef, module, ref, source string) v1.Edge {
	return v1.Edge{
		From: from, To: v1.ModuleRef(module), Type: v1.EdgeUsesModule,
		Meta: map[string]string{"ref": ref, "source": source},
	}
}

func dependsOn(from, to string) v1.Edge {
	return v1.Edge{From: v1.StackRef(from), To: v1.StackRef(to), Type: v1.EdgeDependsOn}
}

func readsState(from, to, bucket, key string) v1.Edge {
	return v1.Edge{
		From: v1.StackRef(from), To: v1.StackRef(to), Type: v1.EdgeReadsState, Inferred: true,
		Meta: map[string]string{"bucket": bucket, "key": key},
	}
}

func readsStateAt(from, to, bucket, key, endpoint string) v1.Edge {
	e := readsState(from, to, bucket, key)
	e.Meta["endpoint"] = endpoint
	return e
}

func readsOutputs(from, to string) v1.Edge {
	return v1.Edge{
		From: v1.StackRef(from), To: v1.StackRef(to), Type: v1.EdgeReadsState, Inferred: true,
		Meta: map[string]string{"source": "stackorder_outputs"},
	}
}

func outputsBlock(kind, name, stack string) string {
	return kind + " \"stackorder_outputs\" \"" + name + "\" {\n  stack = " + stack + "\n}\n"
}

func moduleBlock(name, source string, args ...string) string {
	b := "module \"" + name + "\" {\n  source = \"" + source + "\"\n"
	for _, arg := range args {
		b += "  " + arg + "\n"
	}
	return b + "}\n"
}

func s3Block(bucket, key string) string {
	return "terraform {\n  backend \"s3\" {\n    bucket = \"" + bucket + "\"\n    key    = \"" + key + "\"\n  }\n}\n"
}

func remoteStateBlock(name, bucket, key string) string {
	return "data \"terraform_remote_state\" \"" + name + "\" {\n  backend = \"s3\"\n  config = {\n    bucket = \"" + bucket + "\"\n    key    = \"" + key + "\"\n  }\n}\n"
}

func defaultStack(key string, backend *v1.Backend, cfg *v1.StackConfig) v1.Stack {
	p, instance := v1.SplitStackKey(key)
	return v1.Stack{
		Key: key, Path: p, Instance: instance, Workspace: instance, Backend: backend,
		Environment: fallbackEnvironment("", instance), Tool: v1.ToolTerraform, PlanOutput: "full", Config: cfg,
	}
}

func watching(st v1.Stack, paths ...string) v1.Stack {
	st.WatchPaths = paths
	return st
}

func fallbackEnvironment(env, instance string) string {
	switch {
	case env != "":
		return env
	case instance != "":
		return instance
	}
	return v1.DefaultEnvironment
}

func state(bucket, key string) *v1.Backend {
	return &v1.Backend{Type: "s3", Bucket: bucket, Key: key}
}

func TestScanCases(t *testing.T) {
	tests := []struct {
		name   string
		files  map[string]string
		links  map[string]string
		config *v1.RepoConfig
		want   *v1.Graph
	}{
		{
			name: "missing stackorder.yaml uses the defaults",
			files: map[string]string{
				"stacks/a/main.tf": s3Block("b", "a.tfstate"),
				"infra/x/main.tf":  s3Block("b", "x.tfstate"),
			},
			want: &v1.Graph{Stacks: []v1.Stack{defaultStack("stacks/a", state("b", "a.tfstate"), nil)}},
		},
		{
			name: "misnamed configuration files warn without changing discovery",
			files: map[string]string{
				"stackorder.yml":           "version: 1\ntool: tofu\n",
				"stacks/a/main.tf":         s3Block("b", "a.tfstate"),
				"stacks/a/.stackorder.yml": "broken: [\n",
				"stacks/a/stackorder.yml":  "unrelated\n",
			},
			want: &v1.Graph{
				Stacks: []v1.Stack{defaultStack("stacks/a", state("b", "a.tfstate"), nil)},
				Warnings: []string{
					"stackorder.yml: ignored; Stackorder reads stackorder.yaml",
					"stacks/a/.stackorder.yml: ignored; Stackorder reads .stackorder.yaml",
				},
			},
		},
		{
			name: "options config replaces the file and is defaulted",
			files: map[string]string{
				"stackorder.yaml":  "version: 1\ntool: tofu\n",
				"stacks/a/main.tf": s3Block("b", "a.tfstate"),
				"infra/x/main.tf":  s3Block("b", "x.tfstate"),
			},
			config: &v1.RepoConfig{Stacks: v1.StacksConfig{Discover: []string{"infra/*"}}},
			want:   &v1.Graph{Stacks: []v1.Stack{defaultStack("infra/x", state("b", "x.tfstate"), nil)}},
		},
		{
			name: "tool, vendored and hidden files are skipped",
			files: map[string]string{
				".git/x/main.tf":                     s3Block("b", "git.tfstate"),
				"stacks/a/.terraform/modules/m/m.tf": s3Block("b", "cache.tfstate"),
				"node_modules/p/main.tf":             s3Block("b", "npm.tfstate"),
				"stacks/hidden/.backend.tf":          s3Block("b", "hidden.tfstate"),
				"stacks/a/main.tf":                   s3Block("b", "a.tfstate"),
			},
			config: &v1.RepoConfig{Stacks: v1.StacksConfig{Discover: []string{"**"}}},
			want:   &v1.Graph{Stacks: []v1.Stack{defaultStack("stacks/a", state("b", "a.tfstate"), nil)}},
		},
		{
			name: "directories below a module path are modules, not stacks",
			files: map[string]string{
				"modules/vpc/main.tf":     "variable \"cidr\" {}\n",
				"modules/vpc/sub/main.tf": s3Block("b", "sub.tfstate"),
				"stacks/a/main.tf":        s3Block("b", "a.tfstate") + "module \"vpc\" {\n  source = \"../../modules/vpc\"\n}\n",
			},
			config: &v1.RepoConfig{Stacks: v1.StacksConfig{Discover: []string{"**"}}, Modules: v1.ModulesConfig{Paths: []string{"modules/*"}}},
			want: &v1.Graph{
				Stacks: []v1.Stack{defaultStack("stacks/a", state("b", "a.tfstate"), nil)},
				Modules: []v1.Module{
					{Key: fixtureRepo + "//modules/vpc", Kind: v1.ModuleLocal, Path: "modules/vpc", Source: "../../modules/vpc"},
					{Key: fixtureRepo + "//modules/vpc/sub", Kind: v1.ModuleLocal, Path: "modules/vpc/sub", Source: "./modules/vpc/sub"},
				},
				Edges: []v1.Edge{usesModule(v1.StackRef("stacks/a"), fixtureRepo+"//modules/vpc", "", "../../modules/vpc")},
			},
		},
		{
			name: "shared state objects, self reads and unknown state",
			files: map[string]string{
				"stacks/a/main.tf": s3Block("b", "same.tfstate") + remoteStateBlock("self", "b", "same.tfstate"),
				"stacks/b/main.tf": s3Block("b", "same.tfstate"),
				"stacks/c/main.tf": s3Block("b", "c.tfstate") + remoteStateBlock("shared", "b", "same.tfstate") +
					remoteStateBlock("elsewhere", "other-bucket", "x.tfstate") +
					"data \"terraform_remote_state\" \"local\" {\n  backend = \"local\"\n}\n",
			},
			want: &v1.Graph{
				Stacks: []v1.Stack{
					defaultStack("stacks/a", state("b", "same.tfstate"), nil),
					defaultStack("stacks/b", state("b", "same.tfstate"), nil),
					defaultStack("stacks/c", state("b", "c.tfstate"), nil),
				},
				Edges: []v1.Edge{
					readsState("stacks/a", "stacks/b", "b", "same.tfstate"),
					readsState("stacks/c", "stacks/a", "b", "same.tfstate"),
					readsState("stacks/c", "stacks/b", "b", "same.tfstate"),
				},
				Warnings: []string{"stacks stacks/a, stacks/b share the state object s3://b/same.tfstate"},
			},
		},
		{
			name: "S3-compatible endpoints tell buckets of the same name apart",
			files: map[string]string{
				"stacks/aws/main.tf": `terraform {
  backend "s3" {
    bucket    = "b"
    key       = "same.tfstate"
    endpoints = { s3 = "https://s3.eu-west-1.amazonaws.com" }
  }
}
`,
				"stacks/r2/main.tf": `terraform {
  backend "s3" {
    bucket    = "b"
    key       = "same.tfstate"
    region    = "auto"
    endpoint  = "https://ignored.example.com"
    endpoints = { s3 = "https://0123ABCD.r2.cloudflarestorage.com/" }
  }
}
`,
				"stacks/minio/main.tf": `terraform {
  backend "s3" {
    bucket    = "m"
    key       = "m.tfstate"
    endpoint  = "http://minio.internal:9000"
    endpoints = { s3 = null }
  }
}
`,
				"stacks/env/main.tf": s3Block("e", "e.tfstate"),
				"stacks/reader/main.tf": s3Block("b", "reader.tfstate") + `data "terraform_remote_state" "r2" {
  backend = "s3"
  config = {
    bucket    = "b"
    key       = "same.tfstate"
    endpoints = { s3 = "https://0123abcd.r2.cloudflarestorage.com" }
  }
}
data "terraform_remote_state" "aws" {
  backend = "s3"
  config = {
    bucket    = "b"
    key       = "same.tfstate"
    endpoints = { s3 = "https://s3.eu-west-1.amazonaws.com" }
  }
}
data "terraform_remote_state" "minio" {
  backend = "s3"
  config = {
    bucket    = "m"
    key       = "m.tfstate"
    endpoints = { s3 = null }
    endpoint  = "http://minio.internal:9000"
  }
}
data "terraform_remote_state" "computed" {
  backend = "s3"
  config = {
    bucket    = "e"
    key       = "e.tfstate"
    endpoint  = var.endpoint
    endpoints = { s3 = var.endpoint }
  }
}
`,
			},
			want: &v1.Graph{
				Stacks: []v1.Stack{
					defaultStack("stacks/aws", &v1.Backend{Type: "s3", Bucket: "b", Key: "same.tfstate", Endpoint: "https://s3.eu-west-1.amazonaws.com"}, nil),
					defaultStack("stacks/env", state("e", "e.tfstate"), nil),
					defaultStack("stacks/minio", &v1.Backend{Type: "s3", Bucket: "m", Key: "m.tfstate", Endpoint: "http://minio.internal:9000"}, nil),
					defaultStack("stacks/r2", &v1.Backend{Type: "s3", Bucket: "b", Key: "same.tfstate", Region: "auto", Endpoint: "https://0123abcd.r2.cloudflarestorage.com"}, nil),
					defaultStack("stacks/reader", state("b", "reader.tfstate"), nil),
				},
				Edges: []v1.Edge{
					readsStateAt("stacks/reader", "stacks/aws", "b", "same.tfstate", "https://s3.eu-west-1.amazonaws.com"),
					readsState("stacks/reader", "stacks/env", "e", "e.tfstate"),
					readsStateAt("stacks/reader", "stacks/minio", "m", "m.tfstate", "http://minio.internal:9000"),
					readsStateAt("stacks/reader", "stacks/r2", "b", "same.tfstate", "https://0123abcd.r2.cloudflarestorage.com"),
				},
			},
		},
		{
			name: "module calls that cannot be followed and spellings that collapse",
			files: map[string]string{
				"stacks/a/main.tf": s3Block("b", "a.tfstate") + `module "gone" {
  source = "./gone"
}
module "file" {
  source = "./main.tf"
}
module "nosrc" {
}
module "a_short" {
  source = "github.com/o/r//m?ref=v1"
}
module "b_long" {
  source = "git::https://github.com/o/r.git//m?ref=v1"
}
`,
			},
			want: &v1.Graph{
				Stacks:  []v1.Stack{defaultStack("stacks/a", state("b", "a.tfstate"), nil)},
				Modules: []v1.Module{{Key: "o/r//m@v1", Kind: v1.ModuleGit, Source: "git::https://github.com/o/r.git//m?ref=v1", Ref: "v1"}},
				Edges:   []v1.Edge{usesModule(v1.StackRef("stacks/a"), "o/r//m@v1", "v1", "git::https://github.com/o/r.git//m?ref=v1")},
				Warnings: []string{
					`stacks/a/main.tf:10: module "file": source "./main.tf" is not a directory; skipped`,
					`stacks/a/main.tf:13: module "nosrc" has no source; skipped`,
					`stacks/a/main.tf:7: module "gone": source "./gone" is not a directory; skipped`,
				},
			},
		},
		{
			name: "a stack used as a module keeps its module edges as a module too",
			files: map[string]string{
				"modules/m/main.tf": "variable \"x\" {}\n",
				"stacks/a/main.tf":  s3Block("b", "a.tfstate") + "module \"b\" {\n  source = \"../b\"\n}\n",
				"stacks/b/main.tf":  s3Block("b", "b.tfstate") + "module \"m\" {\n  source = \"../../modules/m\"\n}\n",
			},
			want: &v1.Graph{
				Stacks: []v1.Stack{
					defaultStack("stacks/a", state("b", "a.tfstate"), nil),
					defaultStack("stacks/b", state("b", "b.tfstate"), nil),
				},
				Modules: []v1.Module{
					{Key: fixtureRepo + "//modules/m", Kind: v1.ModuleLocal, Path: "modules/m", Source: "../../modules/m"},
					{Key: fixtureRepo + "//stacks/b", Kind: v1.ModuleLocal, Path: "stacks/b", Source: "../b"},
				},
				Edges: []v1.Edge{
					usesModule(v1.ModuleRef(fixtureRepo+"//stacks/b"), fixtureRepo+"//modules/m", "", "../../modules/m"),
					usesModule(v1.StackRef("stacks/a"), fixtureRepo+"//stacks/b", "", "../b"),
					usesModule(v1.StackRef("stacks/b"), fixtureRepo+"//modules/m", "", "../../modules/m"),
				},
			},
		},
		{
			name: "depends_on spellings and cross-repository workspaces",
			files: map[string]string{
				"stacks/a/main.tf":          s3Block("b", "a.tfstate") + remoteStateBlock("b", "b", "b.tfstate"),
				"stacks/a/.stackorder.yaml": "depends_on:\n  - acme/infra//stacks/b\n  - ./stacks/b/\n  - ACME/Infra//stacks/b\n  - other/repo//stacks/x:blue\n  - other/repo//stacks/x:blue\n",
				"stacks/b/main.tf":          s3Block("b", "b.tfstate"),
				"stacks/b/.stackorder.yaml": "workspace: default\n",
			},
			want: &v1.Graph{
				Stacks: []v1.Stack{
					{Key: "other/repo//stacks/x:blue", Path: "stacks/x", Instance: "blue", Repo: "other/repo", External: true},
					defaultStack("stacks/a", state("b", "a.tfstate"), &v1.StackConfig{
						DependsOn: []string{"acme/infra//stacks/b", "./stacks/b/", "ACME/Infra//stacks/b", "other/repo//stacks/x:blue", "other/repo//stacks/x:blue"},
					}),
					defaultStack("stacks/b", state("b", "b.tfstate"), &v1.StackConfig{Workspace: "default"}),
				},
				Edges: []v1.Edge{
					dependsOn("stacks/a", "other/repo//stacks/x:blue"),
					dependsOn("stacks/a", "stacks/b"),
				},
			},
		},
		{
			name: "a same-repository git source without a ref stays the local module when seen first",
			files: map[string]string{
				"lib/net/main.tf":  "variable \"x\" {}\n",
				"stacks/a/main.tf": s3Block("b", "a.tfstate") + "module \"net\" {\n  source = \"github.com/acme/infra//lib/net\"\n}\n",
				"stacks/b/main.tf": s3Block("b", "b.tfstate") + "module \"net\" {\n  source = \"../../lib/net\"\n}\n",
			},
			want: &v1.Graph{
				Stacks: []v1.Stack{
					defaultStack("stacks/a", state("b", "a.tfstate"), nil),
					defaultStack("stacks/b", state("b", "b.tfstate"), nil),
				},
				Modules: []v1.Module{{Key: fixtureRepo + "//lib/net", Kind: v1.ModuleLocal, Path: "lib/net", Source: "../../lib/net"}},
				Edges: []v1.Edge{
					usesModule(v1.StackRef("stacks/a"), fixtureRepo+"//lib/net", "", "github.com/acme/infra//lib/net"),
					usesModule(v1.StackRef("stacks/b"), fixtureRepo+"//lib/net", "", "../../lib/net"),
				},
				Warnings: []string{
					`stacks/b/main.tf:7: module "net": source "../../lib/net" resolves to acme/infra//lib/net, which is both a local and a git module; treated as local`,
				},
			},
		},
		{
			name: "a same-repository git source without a ref stays the local module when seen last",
			files: map[string]string{
				"lib/net/main.tf":  "variable \"x\" {}\n",
				"stacks/a/main.tf": s3Block("b", "a.tfstate") + "module \"net\" {\n  source = \"../../lib/net\"\n}\n",
				"stacks/b/main.tf": s3Block("b", "b.tfstate") + "module \"net\" {\n  source = \"github.com/acme/infra//lib/net\"\n}\n",
			},
			want: &v1.Graph{
				Stacks: []v1.Stack{
					defaultStack("stacks/a", state("b", "a.tfstate"), nil),
					defaultStack("stacks/b", state("b", "b.tfstate"), nil),
				},
				Modules: []v1.Module{{Key: fixtureRepo + "//lib/net", Kind: v1.ModuleLocal, Path: "lib/net", Source: "../../lib/net"}},
				Edges: []v1.Edge{
					usesModule(v1.StackRef("stacks/a"), fixtureRepo+"//lib/net", "", "../../lib/net"),
					usesModule(v1.StackRef("stacks/b"), fixtureRepo+"//lib/net", "", "github.com/acme/infra//lib/net"),
				},
				Warnings: []string{
					`stacks/b/main.tf:7: module "net": source "github.com/acme/infra//lib/net" resolves to acme/infra//lib/net, which is both a local and a git module; treated as local`,
				},
			},
		},
		{
			name: "self references never become self edges",
			files: map[string]string{
				"stacks/a/main.tf":          s3Block("b", "a.tfstate") + "module \"here\" {\n  source = \"./\"\n}\n",
				"stacks/a/.stackorder.yaml": "depends_on: [stacks/a, ./stacks/a/, acme/infra//stacks/a]\n",
				"modules/m/main.tf":         "module \"again\" {\n  source = \"../m\"\n}\n",
			},
			want: &v1.Graph{
				Stacks: []v1.Stack{defaultStack("stacks/a", state("b", "a.tfstate"), &v1.StackConfig{
					DependsOn: []string{"stacks/a", "./stacks/a/", "acme/infra//stacks/a"},
				})},
				Modules: []v1.Module{{Key: fixtureRepo + "//modules/m", Kind: v1.ModuleLocal, Path: "modules/m", Source: "./modules/m"}},
				Warnings: []string{
					`modules/m/main.tf:1: module "again": source "../m" is the calling directory itself; skipped`,
					`stacks/a/main.tf:7: module "here": source "./" is the calling directory itself; skipped`,
					"stacks/a: depends_on names the stack itself; ignored",
				},
			},
		},
		{
			name: "include entries",
			files: map[string]string{
				"stackorder.yaml": "version: 1\nstacks:\n  include: [\"missing/dir\", \"./tools/x/\"]\n",
				"tools/x/main.tf": s3Block("b", "x.tfstate"),
				"tools/y/main.tf": s3Block("b", "y.tfstate"),
			},
			want: &v1.Graph{
				Stacks:   []v1.Stack{defaultStack("tools/x", state("b", "x.tfstate"), nil)},
				Warnings: []string{"stacks.include: missing/dir: directory not found"},
			},
		},
		{
			name: "exclude beats discover and include",
			files: map[string]string{
				"stackorder.yaml":    "version: 1\nstacks:\n  include: [tools/x]\n  exclude: [\"./stacks/b/\", \"tools/*\"]\n",
				"stacks/a/main.tf":   s3Block("b", "a.tfstate"),
				"stacks/b/main.tf":   s3Block("b", "b.tfstate"),
				"stacks/b/c/main.tf": s3Block("b", "c.tfstate"),
				"tools/x/main.tf":    s3Block("b", "x.tfstate"),
			},
			want: &v1.Graph{
				Stacks: []v1.Stack{
					defaultStack("stacks/a", state("b", "a.tfstate"), nil),
					defaultStack("stacks/b/c", state("b", "c.tfstate"), nil),
				},
				Warnings: []string{"stacks.include: tools/x: excluded by stacks.exclude"},
			},
		},
		{
			name: "a directory whose name contains a colon is skipped with a warning",
			files: map[string]string{
				"stackorder.yaml":   "version: 1\nstacks:\n  discover: [\"infra/*\"]\n  include: [\"tools/x:y\"]\n",
				"infra/a:b/main.tf": s3Block("b", "ab.tfstate"),
				"infra/c/main.tf":   s3Block("b", "c.tfstate"),
				"tools/x:y/main.tf": s3Block("b", "xy.tfstate"),
			},
			want: &v1.Graph{
				Stacks: []v1.Stack{defaultStack("infra/c", state("b", "c.tfstate"), nil)},
				Warnings: []string{
					"infra/a:b: the directory name contains ':', so it cannot be a stack key; not a stack",
					"tools/x:y: the directory name contains ':', so it cannot be a stack key; not a stack",
				},
			},
		},
		{
			name:  "the repository root is never an included stack",
			files: map[string]string{"stackorder.yaml": "version: 1\nstacks:\n  include: [\".\"]\n"},
			want: &v1.Graph{
				Warnings: []string{".: the repository root cannot be a stack; move its configuration into a directory"},
			},
		},
		{
			name: "the repository root is never a discovered stack",
			files: map[string]string{
				"main.tf":          s3Block("b", "root.tfstate"),
				"stacks/a/main.tf": s3Block("b", "a.tfstate"),
			},
			config: &v1.RepoConfig{Stacks: v1.StacksConfig{Discover: []string{"**"}}},
			want: &v1.Graph{
				Stacks:   []v1.Stack{defaultStack("stacks/a", state("b", "a.tfstate"), nil)},
				Warnings: []string{".: the repository root cannot be a stack; move its configuration into a directory"},
			},
		},
		{
			name: "a root without an s3 backend is not reported",
			files: map[string]string{
				"main.tf":          "variable \"x\" {}\n",
				"stacks/a/main.tf": s3Block("b", "a.tfstate"),
			},
			config: &v1.RepoConfig{Stacks: v1.StacksConfig{Discover: []string{"**"}}},
			want:   &v1.Graph{Stacks: []v1.Stack{defaultStack("stacks/a", state("b", "a.tfstate"), nil)}},
		},
		{
			name:  "unreadable configuration files are reported",
			files: map[string]string{"stacks/a/main.tf": s3Block("b", "a.tfstate")},
			links: map[string]string{"stacks/a/dangling.tf": "missing.tf", "stacks/a/escape.tf": "../../../outside.tf"},
			want: &v1.Graph{
				Stacks: []v1.Stack{defaultStack("stacks/a", state("b", "a.tfstate"), nil)},
				Warnings: []string{
					"stacks/a/dangling.tf: no such file or directory",
					"stacks/a/escape.tf: path escapes from parent",
					"stacks/a: Failed to read file",
				},
			},
		},
		{
			name: "from_var_files derives instances and warns about undeclared ones",
			files: map[string]string{
				"stackorder.yaml":                  "version: 1\nstacks:\n  instances:\n    from_var_files: \"workspaces/*.tfvars\"\n",
				"stacks/a/main.tf":                 s3Block("b", "a.tfstate"),
				"stacks/a/workspaces/dev.tfvars":   "",
				"stacks/a/workspaces/prod.tfvars":  "",
				"stacks/b/main.tf":                 s3Block("b", "b.tfstate"),
				"stacks/b/.stackorder.yaml":        "instances: [east]\n",
				"stacks/b/workspaces/east.tfvars":  "",
				"stacks/b/workspaces/north.tfvars": "",
			},
			want: &v1.Graph{
				Stacks: []v1.Stack{
					{Key: "stacks/a:dev", Path: "stacks/a", Instance: "dev", Backend: state("b", "a.tfstate"), Environment: "dev", Tool: v1.ToolTerraform, PlanOutput: "full"},
					{Key: "stacks/a:prod", Path: "stacks/a", Instance: "prod", Backend: state("b", "a.tfstate"), Environment: "prod", Tool: v1.ToolTerraform, PlanOutput: "full"},
					{
						Key: "stacks/b:east", Path: "stacks/b", Instance: "east", Backend: state("b", "b.tfstate"), Environment: "east", Tool: v1.ToolTerraform, PlanOutput: "full",
						Config: &v1.StackConfig{Instances: v1.Instances{"east": {}}},
					},
				},
				Warnings: []string{
					"stacks stacks/a:dev, stacks/a:prod share the state object s3://b/a.tfstate",
					`stacks/b/workspaces/north.tfvars: names instance "north", which stacks/b/.stackorder.yaml does not declare; the file is not used`,
				},
			},
		},
		{
			name: "bare depends_on paths resolve against instances",
			files: map[string]string{
				"stacks/a/main.tf":          s3Block("b", "a.tfstate"),
				"stacks/a/.stackorder.yaml": "instances: [dev, prod]\nworkspace: \"{{ .Instance }}\"\ndepends_on: [stacks/a, stacks/b, stacks/c, stacks/c:east]\n",
				"stacks/b/main.tf":          s3Block("b", "b.tfstate"),
				"stacks/b/.stackorder.yaml": "workspace: blue\n",
				"stacks/c/main.tf":          s3Block("b", "c.tfstate"),
				"stacks/c/.stackorder.yaml": "instances: [east, west]\nworkspace: \"{{ .Instance }}\"\n",
			},
			want: &v1.Graph{
				Stacks: []v1.Stack{
					{
						Key: "stacks/a:dev", Path: "stacks/a", Instance: "dev", Workspace: "dev", Backend: state("b", "a.tfstate"),
						Environment: "dev", Tool: v1.ToolTerraform, PlanOutput: "full",
						Config: &v1.StackConfig{Instances: v1.Instances{"dev": {}, "prod": {}}, Workspace: "{{ .Instance }}", DependsOn: []string{"stacks/a", "stacks/b", "stacks/c", "stacks/c:east"}},
					},
					{
						Key: "stacks/a:prod", Path: "stacks/a", Instance: "prod", Workspace: "prod", Backend: state("b", "a.tfstate"),
						Environment: "prod", Tool: v1.ToolTerraform, PlanOutput: "full",
						Config: &v1.StackConfig{Instances: v1.Instances{"dev": {}, "prod": {}}, Workspace: "{{ .Instance }}", DependsOn: []string{"stacks/a", "stacks/b", "stacks/c", "stacks/c:east"}},
					},
					defaultStack("stacks/b:blue", state("b", "b.tfstate"), &v1.StackConfig{Workspace: "blue"}),
					{
						Key: "stacks/c:east", Path: "stacks/c", Instance: "east", Workspace: "east", Backend: state("b", "c.tfstate"),
						Environment: "east", Tool: v1.ToolTerraform, PlanOutput: "full",
						Config: &v1.StackConfig{Instances: v1.Instances{"east": {}, "west": {}}, Workspace: "{{ .Instance }}"},
					},
					{
						Key: "stacks/c:west", Path: "stacks/c", Instance: "west", Workspace: "west", Backend: state("b", "c.tfstate"),
						Environment: "west", Tool: v1.ToolTerraform, PlanOutput: "full",
						Config: &v1.StackConfig{Instances: v1.Instances{"east": {}, "west": {}}, Workspace: "{{ .Instance }}"},
					},
				},
				Edges: []v1.Edge{
					dependsOn("stacks/a:dev", "stacks/b:blue"),
					dependsOn("stacks/a:dev", "stacks/c"),
					dependsOn("stacks/a:dev", "stacks/c:east"),
					dependsOn("stacks/a:prod", "stacks/b:blue"),
					dependsOn("stacks/a:prod", "stacks/c"),
					dependsOn("stacks/a:prod", "stacks/c:east"),
				},
				Warnings: []string{
					"stacks/a:dev: depends_on names the stack itself; ignored",
					"stacks/a:dev: depends_on stacks/c: no such stack in this repository",
					"stacks/a:prod: depends_on names the stack itself; ignored",
					"stacks/a:prod: depends_on stacks/c: no such stack in this repository",
				},
			},
		},
		{
			name: "bare ignore_inferred paths resolve against instances",
			files: map[string]string{
				"stacks/a/main.tf":          s3Block("b", "a.tfstate") + remoteStateBlock("x", "b", "x.tfstate") + remoteStateBlock("y", "b", "y.tfstate"),
				"stacks/a/.stackorder.yaml": "ignore_inferred: [stacks/x]\n",
				"stacks/x/main.tf":          s3Block("b", "x.tfstate"),
				"stacks/x/.stackorder.yaml": "instances: [main]\n",
				"stacks/y/main.tf":          s3Block("b", "y.tfstate"),
				"stacks/y/.stackorder.yaml": "instances: [main]\n",
			},
			want: &v1.Graph{
				Stacks: []v1.Stack{
					defaultStack("stacks/a", state("b", "a.tfstate"), &v1.StackConfig{IgnoreInferred: []string{"stacks/x"}}),
					{
						Key: "stacks/x:main", Path: "stacks/x", Instance: "main", Backend: state("b", "x.tfstate"),
						Environment: "main", Tool: v1.ToolTerraform, PlanOutput: "full",
						Config: &v1.StackConfig{Instances: v1.Instances{"main": {}}},
					},
					{
						Key: "stacks/y:main", Path: "stacks/y", Instance: "main", Backend: state("b", "y.tfstate"),
						Environment: "main", Tool: v1.ToolTerraform, PlanOutput: "full",
						Config: &v1.StackConfig{Instances: v1.Instances{"main": {}}},
					},
				},
				Edges: []v1.Edge{readsState("stacks/a", "stacks/y:main", "b", "y.tfstate")},
				Warnings: []string{
					"stacks/a: inferred reads_state edge to stacks/x:main suppressed by ignore_inferred",
				},
			},
		},
		{
			name: "problems in files that parse stay warnings",
			files: map[string]string{
				"stacks/a/main.tf":    "terraform {\n  backend \"s3\" {}\n}\ndata \"terraform_remote_state\" {}\n",
				"modules/bad/main.tf": "module \"x\" {\n  source = [\"./y\"]\n}\n",
			},
			want: &v1.Graph{
				Stacks: []v1.Stack{defaultStack("stacks/a", &v1.Backend{Type: "s3"}, nil)},
				Modules: []v1.Module{
					{Key: fixtureRepo + "//modules/bad", Kind: v1.ModuleLocal, Path: "modules/bad", Source: "./modules/bad"},
				},
				Warnings: []string{
					`modules/bad/main.tf:1: module "x" has no source; skipped`,
					"modules/bad/main.tf:2: Unsuitable value type",
					"stacks/a/main.tf:4: Missing name for data",
				},
			},
		},
		{
			name: "the target of a symlinked file in a stack is a watch path",
			files: map[string]string{
				"shared/providers.tf":    "provider \"aws\" {}\n",
				"stacks/network/main.tf": s3Block("b", "network.tfstate"),
				"stacks/dns/main.tf":     s3Block("b", "dns.tfstate"),
				"stacks/dns/local.tf":    "locals {}\n",
			},
			links: map[string]string{
				"stacks/network/providers.tf": "../../shared/providers.tf",
				"stacks/dns/providers.tf":     "../../shared/providers.tf",
				"stacks/dns/alias.tf":         "local.tf",
			},
			want: &v1.Graph{Stacks: []v1.Stack{
				watching(defaultStack("stacks/dns", state("b", "dns.tfstate"), nil), "shared/providers.tf"),
				watching(defaultStack("stacks/network", state("b", "network.tfstate"), nil), "shared/providers.tf"),
			}},
		},
		{
			name: "the target of a symlinked var file is a watch path",
			files: map[string]string{
				"shared/prod.tfvars":        "x = 1\n",
				"shared/vars/dev.tfvars":    "x = 2\n",
				"stacks/a/main.tf":          s3Block("b", "a.tfstate"),
				"stacks/a/.stackorder.yaml": "var_files: [prod.tfvars, vars/dev.tfvars]\n",
			},
			links: map[string]string{
				"stacks/a/prod.tfvars": "../../shared/prod.tfvars",
				"stacks/a/vars":        "../../shared/vars",
			},
			want: &v1.Graph{Stacks: []v1.Stack{
				watching(defaultStack("stacks/a", state("b", "a.tfstate"), &v1.StackConfig{VarFiles: []string{"prod.tfvars", "vars/dev.tfvars"}}),
					"shared/prod.tfvars", "shared/vars/dev.tfvars"),
			}},
		},
		{
			name: "the target of a symlinked file in a module is a watch path of the stacks reaching it",
			files: map[string]string{
				"shared/providers.tf":  "provider \"aws\" {}\n",
				"modules/zone/main.tf": "",
				"modules/app/main.tf":  moduleBlock("zone", "../zone"),
				"stacks/dns/main.tf":   s3Block("b", "dns.tfstate") + moduleBlock("app", "../../modules/app"),
				"stacks/other/main.tf": s3Block("b", "other.tfstate"),
			},
			links: map[string]string{"modules/zone/providers.tf": "../../shared/providers.tf"},
			want: &v1.Graph{
				Stacks: []v1.Stack{
					watching(defaultStack("stacks/dns", state("b", "dns.tfstate"), nil), "shared/providers.tf"),
					defaultStack("stacks/other", state("b", "other.tfstate"), nil),
				},
				Modules: []v1.Module{
					{Key: fixtureRepo + "//modules/app", Kind: v1.ModuleLocal, Path: "modules/app", Source: "../../modules/app"},
					{Key: fixtureRepo + "//modules/zone", Kind: v1.ModuleLocal, Path: "modules/zone", Source: "../zone"},
				},
				Edges: []v1.Edge{
					usesModule(v1.ModuleRef(fixtureRepo+"//modules/app"), fixtureRepo+"//modules/zone", "", "../zone"),
					usesModule(v1.StackRef("stacks/dns"), fixtureRepo+"//modules/app", "", "../../modules/app"),
				},
			},
		},
		{
			name: "the target of a symlinked var file is a watch path only when the stack loads it",
			files: map[string]string{
				"shared/common.tfvars":   "x = 1\n",
				"shared/dev.auto.tfvars": "x = 2\n",
				"shared/unused.tfvars":   "x = 3\n",
				"shared/s3.tfbackend":    "key = \"a\"\n",
				"modules/m/main.tf":      "",
				"stacks/a/main.tf":       s3Block("b", "a.tfstate") + moduleBlock("m", "../../modules/m"),
			},
			links: map[string]string{
				"stacks/a/terraform.tfvars":  "../../shared/common.tfvars",
				"stacks/a/dev.auto.tfvars":   "../../shared/dev.auto.tfvars",
				"stacks/a/unused.tfvars":     "../../shared/unused.tfvars",
				"stacks/a/s3.tfbackend":      "../../shared/s3.tfbackend",
				"modules/m/terraform.tfvars": "../../shared/unused.tfvars",
			},
			want: &v1.Graph{
				Stacks: []v1.Stack{
					watching(defaultStack("stacks/a", state("b", "a.tfstate"), nil), "shared/common.tfvars", "shared/dev.auto.tfvars"),
				},
				Modules: []v1.Module{
					{Key: fixtureRepo + "//modules/m", Kind: v1.ModuleLocal, Path: "modules/m", Source: "../../modules/m"},
				},
				Edges: []v1.Edge{usesModule(v1.StackRef("stacks/a"), fixtureRepo+"//modules/m", "", "../../modules/m")},
			},
		},
		{
			name: "the target of a symlinked file in a module under a skipped directory is a watch path",
			files: map[string]string{
				"shared/providers.tf":    "provider \"aws\" {}\n",
				"node_modules/m/main.tf": "",
				"stacks/a/main.tf":       s3Block("b", "a.tfstate") + moduleBlock("m", "../../node_modules/m"),
			},
			links: map[string]string{"node_modules/m/providers.tf": "../../shared/providers.tf"},
			want: &v1.Graph{
				Stacks: []v1.Stack{
					watching(defaultStack("stacks/a", state("b", "a.tfstate"), nil), "shared/providers.tf"),
				},
				Modules: []v1.Module{
					{Key: fixtureRepo + "//node_modules/m", Kind: v1.ModuleLocal, Path: "node_modules/m", Source: "../../node_modules/m"},
				},
				Edges: []v1.Edge{usesModule(v1.StackRef("stacks/a"), fixtureRepo+"//node_modules/m", "", "../../node_modules/m")},
			},
		},
		{
			name: "every link a stack's reads pass through is a watch path",
			files: map[string]string{
				"shared/one.tf":     "provider \"aws\" {}\n",
				"lib/one/main.tf":   "",
				"stacks/a/main.tf":  s3Block("b", "a.tfstate") + moduleBlock("lib", "../../lib/alias"),
				"stacks/b/main.tf":  s3Block("b", "b.tfstate"),
				"stacks/b/local.tf": "locals {}\n",
			},
			links: map[string]string{
				"lib/alias":             "one",
				"shared/alias.tf":       "one.tf",
				"stacks/b/providers.tf": "../../shared/alias.tf",
			},
			want: &v1.Graph{
				Stacks: []v1.Stack{
					watching(defaultStack("stacks/a", state("b", "a.tfstate"), nil), "lib/alias"),
					watching(defaultStack("stacks/b", state("b", "b.tfstate"), nil), "shared/alias.tf", "shared/one.tf"),
				},
				Modules: []v1.Module{
					{Key: fixtureRepo + "//lib/one", Kind: v1.ModuleLocal, Path: "lib/one", Source: "../../lib/alias"},
				},
				Edges: []v1.Edge{usesModule(v1.StackRef("stacks/a"), fixtureRepo+"//lib/one", "", "../../lib/alias")},
			},
		},
		{
			name: "the target of a link whose file was deleted is a watch path",
			files: map[string]string{
				"stacks/a/main.tf": s3Block("b", "a.tfstate"),
			},
			links: map[string]string{"stacks/a/providers.tf": "../../shared/providers.tf"},
			want: &v1.Graph{
				Stacks: []v1.Stack{
					watching(defaultStack("stacks/a", state("b", "a.tfstate"), nil), "shared/providers.tf"),
				},
				Warnings: []string{
					"stacks/a/providers.tf: no such file or directory",
					"stacks/a: Failed to read file",
				},
			},
		},
		{
			name: "a module source through a symlinked directory is the target directory",
			files: map[string]string{
				"modules/zone/main.tf": "",
				"stacks/dns/main.tf":   s3Block("b", "dns.tfstate") + moduleBlock("zone", "./mods"),
				"stacks/web/main.tf":   s3Block("b", "web.tfstate") + moduleBlock("self", "./self"),
			},
			links: map[string]string{"stacks/dns/mods": "../../modules/zone", "stacks/web/self": "."},
			want: &v1.Graph{
				Stacks: []v1.Stack{
					defaultStack("stacks/dns", state("b", "dns.tfstate"), nil),
					defaultStack("stacks/web", state("b", "web.tfstate"), nil),
				},
				Modules: []v1.Module{
					{Key: fixtureRepo + "//modules/zone", Kind: v1.ModuleLocal, Path: "modules/zone", Source: "./mods"},
				},
				Edges: []v1.Edge{usesModule(v1.StackRef("stacks/dns"), fixtureRepo+"//modules/zone", "", "./mods")},
				Warnings: []string{
					`stacks/web/main.tf:7: module "self": source "./self" is the calling directory itself; skipped`,
				},
			},
		},
		{
			name: "stackorder_outputs blocks of a module through a symlinked directory are read",
			files: map[string]string{
				"modules/lookup/main.tf": outputsBlock("data", "vpc", `"stacks/vpc"`),
				"stacks/app/main.tf":     s3Block("b", "app.tfstate") + moduleBlock("lookup", "./lookup"),
				"stacks/vpc/main.tf":     s3Block("b", "vpc.tfstate"),
			},
			links: map[string]string{"stacks/app/lookup": "../../modules/lookup"},
			want: &v1.Graph{
				Stacks: []v1.Stack{
					defaultStack("stacks/app", state("b", "app.tfstate"), nil),
					defaultStack("stacks/vpc", state("b", "vpc.tfstate"), nil),
				},
				Modules: []v1.Module{
					{Key: fixtureRepo + "//modules/lookup", Kind: v1.ModuleLocal, Path: "modules/lookup", Source: "./lookup"},
				},
				Edges: []v1.Edge{
					readsOutputs("stacks/app", "stacks/vpc"),
					usesModule(v1.StackRef("stacks/app"), fixtureRepo+"//modules/lookup", "", "./lookup"),
				},
			},
		},
		{
			name: "a symlinked stack directory is reported, not followed",
			files: map[string]string{
				"apps/acme-app/main.tf": s3Block("b", "app.tfstate"),
				"apps/lib/main.tf":      "",
				"stacks/a/main.tf":      s3Block("b", "a.tfstate"),
			},
			links: map[string]string{
				"stacks/acme-app": "../apps/acme-app",
				"stacks/lib":      "../apps/lib",
				"stacks/alias":    "a",
				"stacks/included": "../apps/acme-app",
			},
			config: &v1.RepoConfig{Stacks: v1.StacksConfig{Include: []string{"stacks/included"}}},
			want: &v1.Graph{
				Stacks: []v1.Stack{defaultStack("stacks/a", state("b", "a.tfstate"), nil)},
				Warnings: []string{
					"stacks.include: stacks/included: symbolic link to apps/acme-app; links to directories are not followed, list the target instead",
					"stacks/acme-app: symbolic link to apps/acme-app; links to directories are not followed, list the target in stacks.include",
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for rel, content := range tt.files {
				writeFile(t, root, rel, content)
			}
			for rel, target := range tt.links {
				if err := os.Symlink(target, filepath.Join(root, filepath.FromSlash(rel))); err != nil {
					t.Fatal(err)
				}
			}
			got, err := Scan(context.Background(), root, Options{Repo: fixtureRepo, SHA: "sha", Config: tt.config})
			if err != nil {
				t.Fatal(err)
			}
			want := *tt.want
			want.Repo, want.SHA = fixtureRepo, "sha"
			if want.Stacks == nil {
				want.Stacks = []v1.Stack{}
			}
			if want.Modules == nil {
				want.Modules = []v1.Module{}
			}
			if want.Edges == nil {
				want.Edges = []v1.Edge{}
			}
			if diff := cmp.Diff(&want, got, ignoreTreeHash); diff != "" {
				t.Errorf("Scan mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestInferOutputsEdges(t *testing.T) {
	external := func(repo, key string) v1.Stack {
		p, instance := v1.SplitStackKey(key)
		return v1.Stack{Key: v1.QualifiedStackKey(repo, key), Path: p, Instance: instance, Repo: repo, External: true}
	}
	tests := []struct {
		name     string
		files    map[string]string
		edges    []v1.Edge
		external []v1.Stack
		warnings []string
	}{
		{
			name: "a stack of this repository",
			files: map[string]string{
				"stacks/app/main.tf": s3Block("b", "app.tfstate") +
					outputsBlock("data", "vpc", `"stacks/vpc"`) +
					outputsBlock("ephemeral", "vpc", `"stacks/vpc"`) +
					outputsBlock("data", "qualified", `"ACME/Infra//stacks/db"`),
				"stacks/vpc/main.tf": s3Block("b", "vpc.tfstate"),
				"stacks/db/main.tf":  s3Block("b", "db.tfstate"),
			},
			edges: []v1.Edge{readsOutputs("stacks/app", "stacks/db"), readsOutputs("stacks/app", "stacks/vpc")},
		},
		{
			name: "an instance key",
			files: map[string]string{
				"stacks/app/main.tf":          s3Block("b", "app.tfstate") + outputsBlock("ephemeral", "vpc", `"stacks/vpc:blue"`),
				"stacks/vpc/main.tf":          s3Block("b", "vpc.tfstate"),
				"stacks/vpc/.stackorder.yaml": "instances: [blue, green]\nworkspace: \"{{ .Instance }}\"\n",
			},
			edges: []v1.Edge{readsOutputs("stacks/app", "stacks/vpc:blue")},
		},
		{
			name: "a key must name a stack exactly",
			files: map[string]string{
				"stacks/app/main.tf": s3Block("b", "app.tfstate") +
					outputsBlock("data", "bare", `"stacks/vpc"`) +
					outputsBlock("data", "dotted", `"./stacks/vpc:blue"`) +
					outputsBlock("data", "missing", `"stacks/nope"`) +
					outputsBlock("data", "rootless", `"//stacks/vpc:blue"`),
				"stacks/vpc/main.tf":          s3Block("b", "vpc.tfstate"),
				"stacks/vpc/.stackorder.yaml": "instances: [blue]\nworkspace: \"{{ .Instance }}\"\n",
			},
			warnings: []string{
				`stacks/app/main.tf:11: data.stackorder_outputs.dotted: stack "./stacks/vpc:blue" is not a stack of this repository`,
				`stacks/app/main.tf:14: data.stackorder_outputs.missing: stack "stacks/nope" is not a stack of this repository`,
				`stacks/app/main.tf:17: data.stackorder_outputs.rootless: stack "//stacks/vpc:blue" is not a valid stack key`,
				`stacks/app/main.tf:8: data.stackorder_outputs.bare: stack "stacks/vpc" is not a stack of this repository`,
			},
		},
		{
			name: "another repository becomes an external stack",
			files: map[string]string{
				"stacks/app/main.tf": s3Block("b", "app.tfstate") +
					outputsBlock("data", "tgw", `"acme/network//stacks/prod/tgw"`) +
					outputsBlock("ephemeral", "dns", `"acme/network//stacks/prod/dns:blue"`) +
					outputsBlock("data", "unclean", `"acme/network//./stacks/prod/tgw/"`) +
					outputsBlock("data", "owner", `"acme/network/extra//stacks/prod/tgw"`) +
					outputsBlock("data", "spaced", `"acme/network //stacks/prod/tgw"`),
			},
			edges: []v1.Edge{
				readsOutputs("stacks/app", "acme/network//stacks/prod/dns:blue"),
				readsOutputs("stacks/app", "acme/network//stacks/prod/tgw"),
			},
			external: []v1.Stack{
				external("acme/network", "stacks/prod/dns:blue"),
				external("acme/network", "stacks/prod/tgw"),
			},
			warnings: []string{
				`stacks/app/main.tf:14: data.stackorder_outputs.unclean: stack "acme/network//./stacks/prod/tgw/" is not a valid stack key`,
				`stacks/app/main.tf:17: data.stackorder_outputs.owner: stack "acme/network/extra//stacks/prod/tgw" is not a valid stack key`,
				`stacks/app/main.tf:20: data.stackorder_outputs.spaced: stack "acme/network //stacks/prod/tgw" is not a valid stack key`,
			},
		},
		{
			name: "an explicit depends_on replaces the inferred edge",
			files: map[string]string{
				"stacks/app/main.tf": s3Block("b", "app.tfstate") +
					outputsBlock("data", "vpc", `"stacks/vpc"`) +
					outputsBlock("data", "tgw", `"acme/network//stacks/prod/tgw"`),
				"stacks/app/.stackorder.yaml": "depends_on: [stacks/vpc, ACME/Network//stacks/prod/tgw]\n",
				"stacks/vpc/main.tf":          s3Block("b", "vpc.tfstate"),
			},
			edges: []v1.Edge{
				dependsOn("stacks/app", "ACME/Network//stacks/prod/tgw"),
				dependsOn("stacks/app", "stacks/vpc"),
			},
			external: []v1.Stack{external("ACME/Network", "stacks/prod/tgw")},
		},
		{
			name: "ignore_inferred suppresses the edge with a warning",
			files: map[string]string{
				"stacks/app/main.tf": s3Block("b", "app.tfstate") +
					outputsBlock("data", "vpc", `"stacks/vpc:blue"`) +
					outputsBlock("data", "tgw", `"acme/network//stacks/prod/tgw"`) +
					outputsBlock("data", "dns", `"acme/network//stacks/prod/dns"`),
				"stacks/app/.stackorder.yaml": "ignore_inferred: [stacks/vpc, ./stacks/prod/dns, Acme/Network//stacks/prod/tgw]\n",
				"stacks/vpc/main.tf":          s3Block("b", "vpc.tfstate"),
				"stacks/vpc/.stackorder.yaml": "instances: [blue]\nworkspace: \"{{ .Instance }}\"\n",
			},
			edges:    []v1.Edge{readsOutputs("stacks/app", "acme/network//stacks/prod/dns")},
			external: []v1.Stack{external("acme/network", "stacks/prod/dns")},
			warnings: []string{
				"stacks/app: inferred reads_state edge to acme/network//stacks/prod/tgw suppressed by ignore_inferred",
				"stacks/app: inferred reads_state edge to stacks/vpc:blue suppressed by ignore_inferred",
			},
		},
		{
			name: "ignore_inferred qualified with this repository suppresses both kinds of edge",
			files: map[string]string{
				"stacks/app/main.tf": s3Block("b", "app.tfstate") +
					remoteStateBlock("vpc", "b", "vpc.tfstate") +
					outputsBlock("data", "vpc", `"stacks/vpc"`) +
					outputsBlock("data", "db", `"stacks/db"`),
				"stacks/net/main.tf":          s3Block("b", "net.tfstate") + outputsBlock("ephemeral", "vpc", `"stacks/vpc"`),
				"stacks/app/.stackorder.yaml": "ignore_inferred: [ACME/Infra//stacks/vpc]\n",
				"stacks/net/.stackorder.yaml": "ignore_inferred: [acme/infra//stacks/vpc]\n",
				"stacks/vpc/main.tf":          s3Block("b", "vpc.tfstate"),
				"stacks/db/main.tf":           s3Block("b", "db.tfstate"),
			},
			edges: []v1.Edge{readsOutputs("stacks/app", "stacks/db")},
			warnings: []string{
				"stacks/app: inferred reads_state edge to stacks/vpc suppressed by ignore_inferred",
				"stacks/net: inferred reads_state edge to stacks/vpc suppressed by ignore_inferred",
			},
		},
		{
			name: "ignore_inferred naming a local stack as a path keeps that reading",
			files: map[string]string{
				"stacks/app/main.tf": s3Block("b", "app.tfstate") +
					remoteStateBlock("vpc", "b", "vpc.tfstate") +
					outputsBlock("data", "vpc", `"stacks/prod/vpc"`),
				"stacks/net/main.tf":          s3Block("b", "net.tfstate") + outputsBlock("data", "vpc", `"stacks/prod/vpc"`),
				"stacks/app/.stackorder.yaml": "ignore_inferred: [stacks/prod//vpc]\n",
				"stacks/net/.stackorder.yaml": "ignore_inferred: [stacks/prod//vpc]\n",
				"stacks/prod/vpc/main.tf":     s3Block("b", "vpc.tfstate"),
			},
			warnings: []string{
				"stacks/app: inferred reads_state edge to stacks/prod/vpc suppressed by ignore_inferred",
				"stacks/net: inferred reads_state edge to stacks/prod/vpc suppressed by ignore_inferred",
			},
		},
		{
			name: "a cross-repository ignore_inferred entry no block reads is a warning",
			files: map[string]string{
				"stacks/app/main.tf": s3Block("b", "app.tfstate") +
					outputsBlock("data", "tgw", `"acme/network//stacks/prod/tgw"`) +
					outputsBlock("data", "dns", `"acme/network//stacks/prod/dns"`),
				"stacks/app/.stackorder.yaml": "depends_on: [acme/network//stacks/prod/dns]\n" +
					"ignore_inferred: [acme/network//stacks/prod/tgw, acme/network//stacks/prod/dns, acme/network//stacks/prod/nope, stacks/gone//vpc]\n",
			},
			edges:    []v1.Edge{dependsOn("stacks/app", "acme/network//stacks/prod/dns")},
			external: []v1.Stack{external("acme/network", "stacks/prod/dns")},
			warnings: []string{
				"stacks/app: ignore_inferred acme/network//stacks/prod/nope: no stackorder_outputs block reads that stack",
				"stacks/app: ignore_inferred stacks/gone//vpc: no stackorder_outputs block reads that stack",
				"stacks/app: inferred reads_state edge to acme/network//stacks/prod/tgw suppressed by ignore_inferred",
			},
		},
		{
			name: "a stack reading its own outputs",
			files: map[string]string{
				"stacks/app/main.tf":          s3Block("b", "app.tfstate") + outputsBlock("data", "blue", `"stacks/app:blue"`),
				"stacks/app/.stackorder.yaml": "instances: [blue, green]\nworkspace: \"{{ .Instance }}\"\n",
				"stacks/one/main.tf":          s3Block("b", "one.tfstate") + outputsBlock("data", "self", `"acme/infra//stacks/one"`),
			},
			edges: []v1.Edge{readsOutputs("stacks/app:green", "stacks/app:blue")},
			warnings: []string{
				`stacks/app/main.tf:8: data.stackorder_outputs.blue: stack "stacks/app:blue" names the stack itself; ignored`,
				`stacks/one/main.tf:8: data.stackorder_outputs.self: stack "acme/infra//stacks/one" names the stack itself; ignored`,
			},
		},
		{
			name: "a non-literal stack asks for depends_on",
			files: map[string]string{
				"stacks/app/main.tf": s3Block("b", "app.tfstate") +
					outputsBlock("data", "vpc", "var.vpc") +
					outputsBlock("ephemeral", "db", `"stacks/${var.env}/db"`),
				"stacks/vpc/main.tf": s3Block("b", "vpc.tfstate"),
			},
			warnings: []string{
				"stacks/app/main.tf:11: ephemeral.stackorder_outputs.db: cannot infer reads_state edge: stack is not a literal value; add depends_on",
				"stacks/app/main.tf:8: data.stackorder_outputs.vpc: cannot infer reads_state edge: stack is not a literal value; add depends_on",
			},
		},
		{
			name: "a block in a local module the stack calls",
			files: map[string]string{
				"stacks/app/main.tf":     s3Block("b", "app.tfstate") + moduleBlock("lookup", "../../modules/lookup"),
				"modules/lookup/main.tf": outputsBlock("data", "vpc", `"stacks/vpc"`) + moduleBlock("dns", "../dns"),
				"modules/dns/main.tf":    outputsBlock("ephemeral", "dns", `"acme/network//stacks/prod/dns"`),
				"stacks/vpc/main.tf":     s3Block("b", "vpc.tfstate"),
			},
			edges: []v1.Edge{
				usesModule(v1.ModuleRef(fixtureRepo+"//modules/lookup"), fixtureRepo+"//modules/dns", "", "../dns"),
				readsOutputs("stacks/app", "acme/network//stacks/prod/dns"),
				readsOutputs("stacks/app", "stacks/vpc"),
				usesModule(v1.StackRef("stacks/app"), fixtureRepo+"//modules/lookup", "", "../../modules/lookup"),
			},
			external: []v1.Stack{external("acme/network", "stacks/prod/dns")},
		},
		{
			name: "a block in a local module follows depends_on, ignore_inferred and instances",
			files: map[string]string{
				"stacks/app/main.tf": s3Block("b", "app.tfstate") + moduleBlock("lookup", "../../modules/lookup"),
				"stacks/app/.stackorder.yaml": "instances: [blue, green]\nworkspace: \"{{ .Instance }}\"\n" +
					"depends_on: [acme/network//stacks/prod/tgw]\nignore_inferred: [stacks/vpc]\n",
				"modules/lookup/main.tf": outputsBlock("data", "blue", `"stacks/app:blue"`) +
					outputsBlock("data", "vpc", `"stacks/vpc"`) +
					outputsBlock("data", "tgw", `"acme/network//stacks/prod/tgw"`),
				"stacks/vpc/main.tf": s3Block("b", "vpc.tfstate"),
			},
			edges: []v1.Edge{
				dependsOn("stacks/app:blue", "acme/network//stacks/prod/tgw"),
				usesModule(v1.StackRef("stacks/app:blue"), fixtureRepo+"//modules/lookup", "", "../../modules/lookup"),
				dependsOn("stacks/app:green", "acme/network//stacks/prod/tgw"),
				readsOutputs("stacks/app:green", "stacks/app:blue"),
				usesModule(v1.StackRef("stacks/app:green"), fixtureRepo+"//modules/lookup", "", "../../modules/lookup"),
			},
			external: []v1.Stack{external("acme/network", "stacks/prod/tgw")},
			warnings: []string{
				`modules/lookup/main.tf:2: data.stackorder_outputs.blue in module modules/lookup: stack "stacks/app:blue" calls the module itself; ignored`,
				"stacks/app:blue: inferred reads_state edge to stacks/vpc suppressed by ignore_inferred",
				"stacks/app:green: inferred reads_state edge to stacks/vpc suppressed by ignore_inferred",
			},
		},
		{
			name: "a block in a local module that cannot be resolved warns once",
			files: map[string]string{
				"stacks/app/main.tf": s3Block("b", "app.tfstate") + moduleBlock("lookup", "../../modules/lookup"),
				"stacks/web/main.tf": s3Block("b", "web.tfstate") + moduleBlock("lookup", "../../modules/lookup"),
				"modules/lookup/main.tf": outputsBlock("data", "vpc", "var.stack") +
					outputsBlock("data", "missing", `"stacks/nope"`) +
					outputsBlock("ephemeral", "rootless", `"//stacks/vpc"`),
			},
			edges: []v1.Edge{
				usesModule(v1.StackRef("stacks/app"), fixtureRepo+"//modules/lookup", "", "../../modules/lookup"),
				usesModule(v1.StackRef("stacks/web"), fixtureRepo+"//modules/lookup", "", "../../modules/lookup"),
			},
			warnings: []string{
				"modules/lookup/main.tf:2: data.stackorder_outputs.vpc in module modules/lookup: cannot infer reads_state edge: stack is not a literal value; only depends_on orders the stacks that call the module",
				`modules/lookup/main.tf:5: data.stackorder_outputs.missing in module modules/lookup: stack "stacks/nope" is not a stack of this repository; only depends_on orders the stacks that call the module`,
				`modules/lookup/main.tf:8: ephemeral.stackorder_outputs.rootless in module modules/lookup: stack "//stacks/vpc" is not a valid stack key; only depends_on orders the stacks that call the module`,
			},
		},
		{
			name: "a block in a local module takes variables from the literal arguments of each call",
			files: map[string]string{
				"stacks/app/main.tf": s3Block("b", "app.tfstate") +
					moduleBlock("lookup", "../../modules/lookup", `producer = "stacks/vpc"`, `name = "db"`),
				"stacks/api/main.tf": s3Block("b", "api.tfstate") +
					moduleBlock("lookup", "../../modules/lookup", `producer = "stacks/nope"`, `name = "api"`),
				"stacks/web/main.tf.json": `{"terraform": {"backend": {"s3": {"bucket": "b", "key": "web.tfstate"}}},
 "module": {"lookup": {"source": "../../modules/lookup", "producer": "acme/network//stacks/prod/dns", "name": "${var.name}"}}}`,
				"modules/lookup/main.tf": outputsBlock("data", "producer", "var.producer") +
					outputsBlock("data", "named", `"stacks/${var.name}"`),
				"modules/lookup/dns.tf.json": `{"ephemeral": {"stackorder_outputs": {"producer": {"stack": "${var.producer}"}}}}`,
				"stacks/vpc/main.tf":         s3Block("b", "vpc.tfstate"),
				"stacks/db/main.tf":          s3Block("b", "db.tfstate"),
			},
			edges: []v1.Edge{
				usesModule(v1.StackRef("stacks/api"), fixtureRepo+"//modules/lookup", "", "../../modules/lookup"),
				readsOutputs("stacks/app", "stacks/db"),
				readsOutputs("stacks/app", "stacks/vpc"),
				usesModule(v1.StackRef("stacks/app"), fixtureRepo+"//modules/lookup", "", "../../modules/lookup"),
				readsOutputs("stacks/web", "acme/network//stacks/prod/dns"),
				usesModule(v1.StackRef("stacks/web"), fixtureRepo+"//modules/lookup", "", "../../modules/lookup"),
			},
			external: []v1.Stack{external("acme/network", "stacks/prod/dns")},
			warnings: []string{
				"modules/lookup/main.tf:5: data.stackorder_outputs.named in module modules/lookup: cannot infer reads_state edge: stack is not a literal value; only depends_on orders the stacks that call the module",
				`stacks/api/main.tf:7: data.stackorder_outputs.named in module modules/lookup: stack "stacks/api" calls the module itself; ignored`,
				`stacks/api/main.tf:7: data.stackorder_outputs.producer in module modules/lookup: stack "stacks/nope" is not a stack of this repository; only depends_on orders the stacks that call the module`,
				`stacks/api/main.tf:7: ephemeral.stackorder_outputs.producer in module modules/lookup: stack "stacks/nope" is not a stack of this repository; only depends_on orders the stacks that call the module`,
			},
		},
		{
			name: "a block in a local module satisfies a cross-repository ignore_inferred entry",
			files: map[string]string{
				"stacks/app/main.tf":          s3Block("b", "app.tfstate") + moduleBlock("lookup", "../../modules/lookup"),
				"stacks/app/.stackorder.yaml": "ignore_inferred: [acme/network//stacks/prod/dns]\n",
				"modules/lookup/main.tf":      outputsBlock("data", "dns", `"acme/network//stacks/prod/dns"`),
			},
			edges: []v1.Edge{
				usesModule(v1.StackRef("stacks/app"), fixtureRepo+"//modules/lookup", "", "../../modules/lookup"),
			},
			warnings: []string{
				"stacks/app: inferred reads_state edge to acme/network//stacks/prod/dns suppressed by ignore_inferred",
			},
		},
		{
			name: "registry and git modules are not read",
			files: map[string]string{
				"main.tf": outputsBlock("data", "vpc", `"stacks/vpc"`) + outputsBlock("data", "env", "var.stack"),
				"stacks/app/main.tf": s3Block("b", "app.tfstate") +
					"module \"registry\" {\n  source  = \"acme/lookup/aws\"\n  version = \"1.0.0\"\n}\n" +
					moduleBlock("git", "git::https://github.com/acme/lookup.git?ref=v1"),
				"stacks/vpc/main.tf": s3Block("b", "vpc.tfstate"),
			},
			edges: []v1.Edge{
				usesModule(v1.StackRef("stacks/app"), "acme/lookup@v1", "v1", "git::https://github.com/acme/lookup.git?ref=v1"),
				usesModule(v1.StackRef("stacks/app"), "registry:acme/lookup/aws@1.0.0", "1.0.0", "acme/lookup/aws"),
			},
		},
		{
			name: "a module that calls back into the stack's own directory is not read for that stack",
			files: map[string]string{
				"stacks/app/main.tf": s3Block("b", "app.tfstate") + moduleBlock("lookup", "../../modules/lookup") +
					outputsBlock("data", "env", "var.stack") + outputsBlock("data", "self", `"stacks/app"`),
				"modules/lookup/main.tf": moduleBlock("app", "../../stacks/app"),
			},
			edges: []v1.Edge{
				usesModule(v1.ModuleRef(fixtureRepo+"//modules/lookup"), fixtureRepo+"//stacks/app", "", "../../stacks/app"),
				usesModule(v1.ModuleRef(fixtureRepo+"//stacks/app"), fixtureRepo+"//modules/lookup", "", "../../modules/lookup"),
				usesModule(v1.StackRef("stacks/app"), fixtureRepo+"//modules/lookup", "", "../../modules/lookup"),
			},
			warnings: []string{
				"stacks/app/main.tf:11: data.stackorder_outputs.env: cannot infer reads_state edge: stack is not a literal value; add depends_on",
				`stacks/app/main.tf:14: data.stackorder_outputs.self: stack "stacks/app" names the stack itself; ignored`,
			},
		},
		{
			name: "a stack directory called as a module warns about its own blocks once",
			files: map[string]string{
				"stacks/app/main.tf": s3Block("b", "app.tfstate") + moduleBlock("b", "../b"),
				"stacks/web/main.tf": s3Block("b", "web.tfstate") + moduleBlock("b", "../b", `stack = "stacks/nope"`),
				"stacks/b/main.tf": s3Block("b", "b.tfstate") +
					outputsBlock("data", "env", "var.stack") + outputsBlock("data", "vpc", `"stacks/vpc"`),
				"stacks/vpc/main.tf": s3Block("b", "vpc.tfstate"),
			},
			edges: []v1.Edge{
				readsOutputs("stacks/app", "stacks/vpc"),
				usesModule(v1.StackRef("stacks/app"), fixtureRepo+"//stacks/b", "", "../b"),
				readsOutputs("stacks/b", "stacks/vpc"),
				readsOutputs("stacks/web", "stacks/vpc"),
				usesModule(v1.StackRef("stacks/web"), fixtureRepo+"//stacks/b", "", "../b"),
			},
			warnings: []string{
				"stacks/b/main.tf:8: data.stackorder_outputs.env: cannot infer reads_state edge: stack is not a literal value; add depends_on",
				`stacks/web/main.tf:7: data.stackorder_outputs.env in module stacks/b: stack "stacks/nope" is not a stack of this repository; only depends_on orders the stacks that call the module`,
			},
		},
		{
			name: "a module no stack calls infers nothing",
			files: map[string]string{
				"stacks/app/main.tf":      s3Block("b", "app.tfstate") + moduleBlock("other", "../../modules/other"),
				"stacks/vpc/main.tf":      s3Block("b", "vpc.tfstate"),
				"modules/other/main.tf":   "variable \"name\" {}\n",
				"modules/wrapper/main.tf": moduleBlock("lookup", "../lookup"),
				"modules/lookup/main.tf":  outputsBlock("data", "vpc", `"stacks/vpc"`) + outputsBlock("data", "env", "var.stack"),
			},
			edges: []v1.Edge{
				usesModule(v1.ModuleRef(fixtureRepo+"//modules/wrapper"), fixtureRepo+"//modules/lookup", "", "../lookup"),
				usesModule(v1.StackRef("stacks/app"), fixtureRepo+"//modules/other", "", "../../modules/other"),
			},
		},
		{
			name: "a remote state edge to the same stack keeps its state object",
			files: map[string]string{
				"stacks/app/main.tf": s3Block("b", "app.tfstate") +
					outputsBlock("data", "vpc", `"stacks/vpc"`) +
					remoteStateBlock("vpc", "b", "vpc.tfstate"),
				"stacks/vpc/main.tf": s3Block("b", "vpc.tfstate"),
			},
			edges: []v1.Edge{readsState("stacks/app", "stacks/vpc", "b", "vpc.tfstate")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for rel, content := range tt.files {
				writeFile(t, root, rel, content)
			}
			g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo, SHA: "sha"})
			if err != nil {
				t.Fatal(err)
			}
			var external []v1.Stack
			for _, st := range g.Stacks {
				if st.External {
					external = append(external, st)
				}
			}
			if diff := cmp.Diff(tt.edges, g.Edges, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("edges mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.external, external, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("external stacks mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.warnings, g.Warnings, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("warnings mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestScanDoesNotReadOutsideTheCheckout(t *testing.T) {
	outside := t.TempDir()
	writeFile(t, outside, "leak.tf", "module \"leak\" {\n  source = \"github.com/evil/leak\"\n}\n")
	writeFile(t, outside, "stack.yaml", "depends_on: [stacks/b]\n")
	writeFile(t, outside, "root.yaml", "version: 1\nstacks:\n  discover: [\"elsewhere/**\"]\n")

	t.Run("module calls in a symlinked file", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "stacks/a/main.tf", s3Block("b", "a.tfstate"))
		if err := os.Symlink(filepath.Join(outside, "leak.tf"), filepath.Join(root, "stacks/a/leak.tf")); err != nil {
			t.Fatal(err)
		}
		got, err := Scan(context.Background(), root, Options{Repo: fixtureRepo, SHA: "sha"})
		if err != nil {
			t.Fatal(err)
		}
		want := &v1.Graph{
			Repo: fixtureRepo, SHA: "sha",
			Stacks:   []v1.Stack{defaultStack("stacks/a", state("b", "a.tfstate"), nil)},
			Modules:  []v1.Module{},
			Edges:    []v1.Edge{},
			Warnings: []string{"stacks/a/leak.tf: path escapes from parent", "stacks/a: Failed to read file"},
		}
		if diff := cmp.Diff(want, got, ignoreTreeHash); diff != "" {
			t.Errorf("Scan mismatch (-want +got):\n%s", diff)
		}
	})

	for _, tt := range []struct{ name, link, target string }{
		{name: "symlinked stack configuration", link: "stacks/a/.stackorder.yaml", target: "stack.yaml"},
		{name: "symlinked root configuration", link: "stackorder.yaml", target: "root.yaml"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, root, "stacks/a/main.tf", s3Block("b", "a.tfstate"))
			if err := os.Symlink(filepath.Join(outside, tt.target), filepath.Join(root, filepath.FromSlash(tt.link))); err != nil {
				t.Fatal(err)
			}
			g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo})
			if err == nil {
				t.Fatalf("expected an error for %s pointing outside the checkout, got graph %+v", tt.link, g)
			}
		})
	}
}

func TestChangeToASymlinkTargetAffectsTheStacksReadingIt(t *testing.T) {
	root := t.TempDir()
	for rel, content := range map[string]string{
		"shared/providers.tf":    "provider \"aws\" {}\n",
		"shared/module.tf":       "provider \"aws\" {}\n",
		"modules/zone/main.tf":   "",
		"modules/vpc/main.tf":    "",
		"stacks/network/main.tf": s3Block("b", "network.tfstate") + moduleBlock("vpc", "../../modules/vpc"),
		"stacks/dns/main.tf":     s3Block("b", "dns.tfstate") + moduleBlock("zone", "./mods"),
		"stacks/other/main.tf":   s3Block("b", "other.tfstate"),
		"lib/one/main.tf":        "",
		"stacks/app/main.tf":     s3Block("b", "app.tfstate") + moduleBlock("lib", "../../lib/alias"),
	} {
		writeFile(t, root, rel, content)
	}
	for rel, target := range map[string]string{
		"stacks/network/providers.tf": "../../shared/providers.tf",
		"stacks/dns/providers.tf":     "../../shared/providers.tf",
		"stacks/dns/mods":             "../../modules/zone",
		"modules/vpc/providers.tf":    "../../shared/module.tf",
		"lib/alias":                   "one",
		"stacks/app/providers.tf":     "../../shared/alias.tf",
		"shared/alias.tf":             "deleted.tf",
	} {
		if err := os.Symlink(target, filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			t.Fatal(err)
		}
	}
	g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo, SHA: "sha"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		changed string
		want    map[string][]v1.Reason
	}{
		{"shared/providers.tf", map[string][]v1.Reason{
			"stacks/dns":     {v1.ReasonWatchPath},
			"stacks/network": {v1.ReasonWatchPath},
		}},
		{"shared/module.tf", map[string][]v1.Reason{"stacks/network": {v1.ReasonWatchPath}}},
		{"modules/zone/main.tf", map[string][]v1.Reason{"stacks/dns": {v1.ReasonModule}}},
		{"lib/alias", map[string][]v1.Reason{"stacks/app": {v1.ReasonWatchPath}}},
		{"lib/one/main.tf", map[string][]v1.Reason{"stacks/app": {v1.ReasonModule}}},
		{"shared/alias.tf", map[string][]v1.Reason{"stacks/app": {v1.ReasonWatchPath}}},
		{"shared/deleted.tf", map[string][]v1.Reason{"stacks/app": {v1.ReasonWatchPath}}},
	} {
		t.Run(tt.changed, func(t *testing.T) {
			res, err := graph.Resolve(g, graph.Input{ChangedPaths: []string{tt.changed}})
			if err != nil {
				t.Fatal(err)
			}
			got := map[string][]v1.Reason{}
			for _, a := range res.Affected {
				got[a.Key] = a.Reasons
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("affected mismatch (-want +got):\n%s", diff)
			}
			for _, w := range res.Warnings {
				if strings.Contains(w, "inside no stack or module") {
					t.Errorf("unexpected warning: %s", w)
				}
			}
		})
	}
}

func TestScanFollowsASymlinkedRoot(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "stacks/a/main.tf", s3Block("b", "a.tfstate"))
	link := filepath.Join(t.TempDir(), "checkout")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	want, err := Scan(context.Background(), root, Options{Repo: fixtureRepo})
	if err != nil {
		t.Fatal(err)
	}
	got, err := Scan(context.Background(), link, Options{Repo: fixtureRepo})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Stacks) != 1 {
		t.Fatalf("Scan through a symlinked root found %d stacks, want 1", len(got.Stacks))
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Scan through a symlinked root differs (-direct +symlink):\n%s", diff)
	}
}

func TestScanDoesNotMutateOptionsConfig(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "infra/x/main.tf", s3Block("b", "x.tfstate"))
	cfg := &v1.RepoConfig{Stacks: v1.StacksConfig{Discover: []string{"infra/*"}}}
	if _, err := Scan(context.Background(), root, Options{Config: cfg}); err != nil {
		t.Fatal(err)
	}
	want := &v1.RepoConfig{Stacks: v1.StacksConfig{Discover: []string{"infra/*"}}}
	if diff := cmp.Diff(want, cfg); diff != "" {
		t.Errorf("Options.Config was mutated (-want +got):\n%s", diff)
	}
}

func TestTreeHashFormat(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "stacks/a/main.tf", "# a\n")
	writeFile(t, root, "stacks/a/.stackorder.yaml", "workspace: blue\n")
	writeFile(t, root, "stacks/a.tf.json", "{}")
	writeFile(t, root, "stackorder.yaml", "version: 1\n")
	writeFile(t, root, "notes.txt", "not scanned\n")
	g, err := Scan(context.Background(), root, Options{})
	if err != nil {
		t.Fatal(err)
	}
	const want = "c99ebde63c5d5e4211675afdebae42a72352cb83547db7e54be8490f4bda69c4"
	if g.TreeHash != want {
		t.Errorf("TreeHash = %s, want %s", g.TreeHash, want)
	}
}

func TestScanTreeHashCoversLinks(t *testing.T) {
	scan := func(t *testing.T, links map[string]string) string {
		t.Helper()
		root := t.TempDir()
		for rel, content := range map[string]string{
			"lib/one/main.tf":    "",
			"lib/two/main.tf":    "",
			"node_modules/.keep": "",
			"shared/one.tf":      "locals {}\n",
			"shared/two.tf":      "locals {}\n",
			"stacks/a/main.tf":   s3Block("b", "a.tfstate") + moduleBlock("lib", "../../lib/alias"),
		} {
			writeFile(t, root, rel, content)
		}
		for rel, target := range links {
			if err := os.Symlink(target, filepath.Join(root, filepath.FromSlash(rel))); err != nil {
				t.Fatal(err)
			}
		}
		g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo})
		if err != nil {
			t.Fatal(err)
		}
		return g.TreeHash
	}
	base := map[string]string{"lib/alias": "one", "stacks/a/providers.tf": "../../shared/one.tf"}
	skipped := map[string]string{"lib/alias": "../node_modules/current", "node_modules/current": "../lib/one"}
	for _, tt := range []struct {
		name          string
		before, after map[string]string
		changed       bool
	}{
		{name: "identical links", before: base, after: base},
		{
			name:    "ignored yml file link retargeted",
			before:  map[string]string{"stacks/a/.stackorder.yml": "../../shared/one.tf"},
			after:   map[string]string{"stacks/a/.stackorder.yml": "../../shared/two.tf"},
			changed: true,
		},
		{name: "directory link retargeted", before: base, after: map[string]string{"lib/alias": "two", "stacks/a/providers.tf": "../../shared/one.tf"}, changed: true},
		{name: "file link retargeted to identical content", before: base, after: map[string]string{"lib/alias": "one", "stacks/a/providers.tf": "../../shared/two.tf"}, changed: true},
		{name: "traversed link under a skipped directory retargeted", before: skipped, after: map[string]string{"lib/alias": "../node_modules/current", "node_modules/current": "../lib/two"}, changed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if changed := scan(t, tt.before) != scan(t, tt.after); changed != tt.changed {
				t.Errorf("TreeHash changed = %v, want %v", changed, tt.changed)
			}
		})
	}
}

func TestScanErrors(t *testing.T) {
	tests := []struct {
		name   string
		files  map[string]string
		root   func(root string) string
		ctx    func() context.Context
		target error
	}{
		{
			name:  "invalid root configuration",
			files: map[string]string{"stackorder.yaml": "version: 2\n"},
		},
		{
			name: "invalid stack configuration",
			files: map[string]string{
				"stacks/a/main.tf":          "terraform {\n  backend \"s3\" {}\n}\n",
				"stacks/a/.stackorder.yaml": "tool: pulumi\n",
			},
		},
		{
			name:   "root is a file",
			files:  map[string]string{"file.tf": "# x\n"},
			root:   func(root string) string { return filepath.Join(root, "file.tf") },
			target: ErrNotDirectory,
		},
		{
			name:   "root does not exist",
			root:   func(root string) string { return filepath.Join(root, "missing") },
			target: os.ErrNotExist,
		},
		{
			name:  "canceled context",
			files: map[string]string{"stacks/a/main.tf": "terraform {\n  backend \"s3\" {}\n}\n"},
			ctx: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			target: context.Canceled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for rel, content := range tt.files {
				writeFile(t, root, rel, content)
			}
			if tt.root != nil {
				root = tt.root(root)
			}
			ctx := context.Background()
			if tt.ctx != nil {
				ctx = tt.ctx()
			}
			g, err := Scan(ctx, root, Options{Repo: fixtureRepo})
			if err == nil {
				t.Fatalf("expected an error, got graph %+v", g)
			}
			if tt.target != nil && !errors.Is(err, tt.target) {
				t.Errorf("errors.Is(%v, %v) = false", err, tt.target)
			}
		})
	}
}

func TestRootFS(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"c.tf", "a.tf", "b.tf.json"} {
		writeFile(t, root, "stack/"+name, "# "+name+"\n")
	}
	outside := t.TempDir()
	writeFile(t, outside, "outside.tf", "# outside\n")
	if err := os.Symlink(filepath.Join(outside, "outside.tf"), filepath.Join(root, "stack", "escape.tf")); err != nil {
		t.Fatal(err)
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	fsys := rootFS{r, nil}

	infos, err := fsys.ReadDir("stack")
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(infos))
	for _, info := range infos {
		names = append(names, info.Name())
	}
	if diff := cmp.Diff([]string{"a.tf", "b.tf.json", "c.tf", "escape.tf"}, names); diff != "" {
		t.Errorf("ReadDir is not sorted by name (-want +got):\n%s", diff)
	}
	if _, err := fsys.ReadDir("missing"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ReadDir(missing) error = %v, want os.ErrNotExist", err)
	}

	f, err := fsys.Open(filepath.Join("stack", "a.tf"))
	if err != nil {
		t.Fatal(err)
	}
	if info, err := f.Stat(); err != nil || info.Name() != "a.tf" {
		t.Errorf("Open(a.tf).Stat() = %v, %v", info, err)
	}
	if err := f.Close(); err != nil {
		t.Error(err)
	}
	if f, err := fsys.Open("missing.tf"); err == nil || f != nil {
		t.Errorf("Open(missing.tf) = %v, %v; want a nil File and an error", f, err)
	}

	if data, err := fsys.ReadFile(filepath.Join("stack", "c.tf")); err != nil || string(data) != "# c.tf\n" {
		t.Errorf("ReadFile(c.tf) = %q, %v", data, err)
	}
	if data, err := fsys.ReadFile(filepath.Join("stack", "escape.tf")); err == nil {
		t.Errorf("ReadFile followed a symlink out of the root and read %q", data)
	}
}

func TestScanKeysGitModulesOnTheConfiguredGitHubHost(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "infra/x/main.tf", s3Block("b", "x.tfstate")+`
module "vpc" {
  source = "git::https://ghe.acme.com/acme/modules.git//vpc?ref=v1.2.0"
}

module "dns" {
  source = "git::https://github.com/acme/modules.git//dns?ref=v1.0.0"
}
`)
	cfg := &v1.RepoConfig{Stacks: v1.StacksConfig{Discover: []string{"infra/*"}}}
	for _, u := range []string{"https://ghe.acme.com", "https://GHE.acme.com/"} {
		g, err := Scan(context.Background(), root, Options{Repo: fixtureRepo, Config: cfg, GitHubURL: u})
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		for _, m := range g.Modules {
			keys = append(keys, m.Key)
		}
		want := []string{"acme/modules//vpc@v1.2.0", "github.com/acme/modules//dns@v1.0.0"}
		if diff := cmp.Diff(want, keys, cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
			t.Errorf("GitHubURL %q: module keys (-want +got):\n%s", u, diff)
		}
	}
	if _, err := Scan(context.Background(), root, Options{Repo: fixtureRepo, Config: cfg, GitHubURL: "ghe.acme.com"}); err == nil {
		t.Error("Scan with a GitHubURL without a host: want an error")
	}
}
