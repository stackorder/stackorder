package cli

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/tf"
)

type archiveEntry struct {
	name     string
	content  string
	mode     int64
	typeflag byte
	link     string
}

func readArchive(t *testing.T, path string) map[string]archiveEntry {
	t.Helper()
	f, err := os.Open(path) //nolint:gosec
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	require.NoError(t, err)
	tr := tar.NewReader(gz)
	out := map[string]archiveEntry{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return out
		}
		require.NoError(t, err)
		data, err := io.ReadAll(tr)
		require.NoError(t, err)
		out[hdr.Name] = archiveEntry{name: hdr.Name, content: string(data), mode: hdr.Mode, typeflag: hdr.Typeflag}
	}
}

func writeArchive(t *testing.T, path string, entries ...archiveEntry) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	f, err := os.Create(path) //nolint:gosec
	require.NoError(t, err)
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Mode: e.mode, Size: int64(len(e.content)), Typeflag: e.typeflag, Linkname: e.link}
		if hdr.Typeflag == 0 {
			hdr.Typeflag = tar.TypeReg
		}
		if hdr.Mode == 0 {
			hdr.Mode = 0o644
		}
		if hdr.Typeflag != tar.TypeReg {
			hdr.Size = 0
		}
		require.NoError(t, tw.WriteHeader(hdr))
		if hdr.Typeflag == tar.TypeReg {
			_, err := tw.Write([]byte(e.content))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	require.NoError(t, f.Close())
}

func TestPlanArchivesTheFilesTheApplyNeeds(t *testing.T) {
	h := newHarness(t)
	app := filepath.Join(h.root, "stacks", "app")
	writeFile(t, filepath.Join(h.root, ".gitignore"), "build/\n/stacks/shared/out.txt\n.stackorder/plans/\n")
	writeFile(t, filepath.Join(app, ".stackorder.yaml"), "apply:\n  plan_files: [\"build/**\", ../shared/out.txt, missing/*.zip, build/linked-dir/secret.txt, \".terraform/**\"]\n")
	writeFile(t, filepath.Join(app, "build", "committed.zip"), "committed")
	initGit(t, h.root)
	gitRun(t, h.root, "add", "-f", "stacks/app/build/committed.zip")
	gitRun(t, h.root, "commit", "-q", "-m", "commit a build file")
	writeFile(t, filepath.Join(app, "build", "handler.zip"), "zip bytes")
	writeFile(t, filepath.Join(app, "build", "nested", "layer.zip"), "layer bytes")
	require.NoError(t, os.Chmod(filepath.Join(app, "build", "nested", "layer.zip"), 0o755)) //nolint:gosec
	writeFile(t, filepath.Join(h.root, "stacks", "shared", "out.txt"), "shared")
	writeFile(t, filepath.Join(h.root, "outside", "secret.txt"), "secret")
	require.NoError(t, os.Symlink("handler.zip", filepath.Join(app, "build", "link.zip")))
	require.NoError(t, os.Symlink(filepath.Join(h.root, "outside"), filepath.Join(app, "build", "linked-dir")))
	writeFile(t, filepath.Join(app, ".terraform", "providers", "aws"), "provider binary")
	h.tf.LockFile = writeFile(t, filepath.Join(t.TempDir(), "lock.hcl"), bothLock)
	fs := newFakeServer(t)
	h.ci(fs, "pull_request", prPayload())

	r := h.run("plan", "--stack", "stacks/app", "--run-id", "run-1")
	require.Equal(t, 0, r.code, r.stderr)

	planFile := filepath.Join(h.root, ".stackorder", "plans", v1.PlanArtifactName("stacks/app", headSHA)+".tfplan")
	archive := strings.TrimSuffix(planFile, ".tfplan") + ".tgz"
	assert.Equal(t, archive, h.outputs()["plan-files"])
	got := readArchive(t, archive)
	assert.ElementsMatch(t, []string{
		"stacks/app/.terraform.lock.hcl",
		"stacks/app/build/handler.zip",
		"stacks/app/build/nested/layer.zip",
		"stacks/shared/out.txt",
	}, keys(got))
	assert.Equal(t, bothLock, got["stacks/app/.terraform.lock.hcl"].content)
	assert.Equal(t, "zip bytes", got["stacks/app/build/handler.zip"].content)
	assert.Equal(t, "shared", got["stacks/shared/out.txt"].content)
	if runtime.GOOS != "windows" {
		assert.Equal(t, int64(0o755), got["stacks/app/build/nested/layer.zip"].mode)
	}
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestPlanLeavesSubmoduleFilesOut(t *testing.T) {
	h := newHarness(t)
	app := filepath.Join(h.root, "stacks", "app")
	writeFile(t, filepath.Join(app, ".stackorder.yaml"), "apply:\n  plan_files: [\"vendor/**\"]\n")
	initGit(t, h.root)
	addSubmodule(t, h.root, "stacks/app/vendor")
	writeFile(t, filepath.Join(app, "vendor", "build", "handler.zip"), "zip bytes")
	fs := newFakeServer(t)
	h.ci(fs, "pull_request", prPayload())

	r := h.run("plan", "--stack", "stacks/app", "--run-id", "run-1")
	require.Equal(t, 0, r.code, r.stderr)

	got := readArchive(t, h.outputs()["plan-files"])
	assert.ElementsMatch(t, []string{"stacks/app/vendor/build/handler.zip"}, keys(got))
}

func addSubmodule(t *testing.T, root, rel string) {
	t.Helper()
	sub := t.TempDir()
	writeFile(t, filepath.Join(sub, "module.tf"), "submodule")
	initGit(t, sub)
	gitRun(t, root, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, rel)
	gitRun(t, root, "commit", "-q", "-m", "add a submodule")
}

func TestPlanLeavesOutTrackedFilesNamedInAnotherCase(t *testing.T) {
	h := newHarness(t)
	app := filepath.Join(h.root, "stacks", "app")
	writeFile(t, filepath.Join(app, ".stackorder.yaml"), "apply:\n  plan_files: [build/*.zip]\n")
	writeFile(t, filepath.Join(app, "build", "Handler.zip"), "committed")
	initGit(t, h.root)
	require.NoError(t, os.Rename(filepath.Join(app, "build", "Handler.zip"), filepath.Join(app, "build", "handler.zip")))
	if _, err := os.Stat(filepath.Join(app, "build", "Handler.zip")); err != nil {
		t.Skip("the filesystem is case sensitive")
	}
	writeFile(t, filepath.Join(app, "build", "handler.zip"), "working copy")
	writeFile(t, filepath.Join(app, "build", "other.zip"), "zip bytes")

	r := h.run("--format", "json", "plan", "--stack", "stacks/app")
	require.Equal(t, 0, r.code, r.stderr)

	var out stackOutput
	require.NoError(t, json.Unmarshal([]byte(r.stdout), &out), r.stdout)
	assert.Equal(t, []string{"stacks/app/build/other.zip"}, keys(readArchive(t, out.PlanFiles)))
}

func TestPlanLeavesOutTheGitDirectoryUnderAnyName(t *testing.T) {
	h := newHarness(t)
	writeFile(t, filepath.Join(h.root, ".gitignore"), "/admin/\nbuild/\n")
	writeFile(t, filepath.Join(h.root, "stacks", "app", ".stackorder.yaml"), "apply:\n  plan_files: [\"../../admin/*\", \"../../ADMIN/*\", \"../../.GIT/*\", build/*.zip]\n")
	writeFile(t, filepath.Join(h.root, "stacks", "app", "build", "handler.zip"), "zip bytes")
	gitRun(t, h.root, "init", "-q", "--separate-git-dir", filepath.Join(h.root, "admin"))
	gitRun(t, h.root, "add", "-A")
	gitRun(t, h.root, "commit", "-q", "-m", "initial")

	r := h.run("--format", "json", "plan", "--stack", "stacks/app")
	require.Equal(t, 0, r.code, r.stderr)

	var out stackOutput
	require.NoError(t, json.Unmarshal([]byte(r.stdout), &out), r.stdout)
	assert.Equal(t, []string{"stacks/app/build/handler.zip"}, keys(readArchive(t, out.PlanFiles)))
}

func TestPlanArchivesAnUntrackedHardLinkToATrackedFile(t *testing.T) {
	h := newHarness(t)
	app := filepath.Join(h.root, "stacks", "app")
	writeFile(t, filepath.Join(h.root, ".gitignore"), "*.txt\n")
	writeFile(t, filepath.Join(app, ".stackorder.yaml"), "apply:\n  plan_files: [\"*.txt\"]\n")
	initGit(t, h.root)
	require.NoError(t, os.Link(filepath.Join(app, "main.tf"), filepath.Join(app, "notes.txt")))

	r := h.run("--format", "json", "plan", "--stack", "stacks/app")
	require.Equal(t, 0, r.code, r.stderr)

	var out stackOutput
	require.NoError(t, json.Unmarshal([]byte(r.stdout), &out), r.stdout)
	assert.Equal(t, []string{"stacks/app/notes.txt"}, keys(readArchive(t, out.PlanFiles)))
}

func TestInsideGitDirCoversEverythingWhenTheGitDirectoryIsTheRoot(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer func() { _ = root.Close() }()

	inGit, err := insideGitDir(root, []string{".git", "."}, "config")
	require.NoError(t, err)
	assert.True(t, inGit)
	inGit, err = insideGitDir(root, []string{".git", "admin"}, "config")
	require.NoError(t, err)
	assert.False(t, inGit)
}

func TestPlanLeavesOutTheHooksDirectory(t *testing.T) {
	h := newHarness(t)
	writeFile(t, filepath.Join(h.root, "stacks", "app", ".stackorder.yaml"), "apply:\n  plan_files: [\"../../.stackorder/hooks/*\", build/*.zip]\n")
	writeFile(t, filepath.Join(h.root, ".stackorder", "hooks", "generated.sh"), "echo hi\n")
	writeFile(t, filepath.Join(h.root, "stacks", "app", "build", "handler.zip"), "zip bytes")

	r := h.run("--format", "json", "plan", "--stack", "stacks/app")
	require.Equal(t, 0, r.code, r.stderr)

	var out stackOutput
	require.NoError(t, json.Unmarshal([]byte(r.stdout), &out), r.stdout)
	assert.Equal(t, []string{"stacks/app/build/handler.zip"}, keys(readArchive(t, out.PlanFiles)))
}

func TestPlanLeavesOutTheDataDirectoryInAnyCase(t *testing.T) {
	h := newHarness(t)
	app := filepath.Join(h.root, "stacks", "app")
	writeFile(t, filepath.Join(app, ".stackorder.yaml"), "apply:\n  plan_files: [\".TERRAFORM/*\", build/*.zip]\n")
	writeFile(t, filepath.Join(app, ".TERRAFORM", "handler.zip"), "data")
	writeFile(t, filepath.Join(app, "build", "handler.zip"), "zip bytes")

	r := h.run("--format", "json", "plan", "--stack", "stacks/app")
	require.Equal(t, 0, r.code, r.stderr)

	var out stackOutput
	require.NoError(t, json.Unmarshal([]byte(r.stdout), &out), r.stdout)
	assert.Equal(t, []string{"stacks/app/build/handler.zip"}, keys(readArchive(t, out.PlanFiles)))
}

func TestPlanFailsOnADanglingHooksDirectoryLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need privileges on Windows")
	}
	h := newHarness(t)
	h.tf.LockFile = writeFile(t, filepath.Join(t.TempDir(), "lock.hcl"), bothLock)
	require.NoError(t, os.MkdirAll(filepath.Join(h.root, ".stackorder"), 0o750))
	require.NoError(t, os.Symlink(filepath.Join("..", "generated", "hooks"), filepath.Join(h.root, ".stackorder", "hooks")))

	r := h.run("plan", "--stack", "stacks/app")

	require.NotEqual(t, 0, r.code, r.stderr)
	assert.Contains(t, r.stderr, "which goes through a symbolic link")
}

func TestPlanWritesNoArchiveWhenNothingTravels(t *testing.T) {
	h := newHarness(t)
	writeFile(t, filepath.Join(h.root, "stacks", "app", tf.LockFileName), bothLock)
	writeFile(t, filepath.Join(h.root, ".gitignore"), ".stackorder/\n")
	initGit(t, h.root)
	fs := newFakeServer(t)
	h.ci(fs, "pull_request", prPayload())
	planFile := filepath.Join(h.root, ".stackorder", "plans", v1.PlanArtifactName("stacks/app", headSHA)+".tfplan")
	stale := writeFile(t, strings.TrimSuffix(planFile, ".tfplan")+".tgz", "stale")

	r := h.run("plan", "--stack", "stacks/app", "--run-id", "run-1")
	require.Equal(t, 0, r.code, r.stderr)

	outs := h.outputs()
	v, ok := outs["plan-files"]
	assert.True(t, ok)
	assert.Empty(t, v)
	assert.NoFileExists(t, stale)
}

func TestPlanJSONNamesThePlanFilesArchive(t *testing.T) {
	h := newHarness(t)
	h.tf.LockFile = writeFile(t, filepath.Join(t.TempDir(), "lock.hcl"), bothLock)

	r := h.run("--format", "json", "plan", "--stack", "stacks/app")
	require.Equal(t, 0, r.code, r.stderr)

	var out stackOutput
	require.NoError(t, json.Unmarshal([]byte(r.stdout), &out), r.stdout)
	assert.Equal(t, strings.TrimSuffix(out.PlanFile, ".tfplan")+".tgz", out.PlanFiles)
	assert.Equal(t, []string{"stacks/app/.terraform.lock.hcl"}, keys(readArchive(t, out.PlanFiles)))
}

func TestPlanKeepsAPlanFileNamedLikeTheArchive(t *testing.T) {
	h := newHarness(t)
	h.tf.LockFile = writeFile(t, filepath.Join(t.TempDir(), "lock.hcl"), bothLock)
	planFile := filepath.Join(t.TempDir(), "review.tgz")

	r := h.run("--format", "json", "plan", "--stack", "stacks/app", "--out", planFile)
	require.Equal(t, 0, r.code, r.stderr)

	var out stackOutput
	require.NoError(t, json.Unmarshal([]byte(r.stdout), &out), r.stdout)
	assert.Equal(t, planFile+".tgz", out.PlanFiles)
	data, err := os.ReadFile(planFile) //nolint:gosec
	require.NoError(t, err)
	assert.Equal(t, "fake plan", string(data))
	assert.Equal(t, []string{"stacks/app/.terraform.lock.hcl"}, keys(readArchive(t, out.PlanFiles)))
}

func TestPlanWrittenInsideTheStackArchivesTheStackFiles(t *testing.T) {
	h := newHarness(t)
	app := filepath.Join(h.root, "stacks", "app")
	writeFile(t, filepath.Join(app, ".stackorder.yaml"), "apply:\n  plan_files: [build/*.zip, \"review.*\", \"../../.stackorder/**\"]\n")
	writeFile(t, filepath.Join(app, "build", "handler.zip"), "zip bytes")
	writeFile(t, filepath.Join(h.root, ".stackorder", "plans", "other.tfplan"), "another plan")
	h.tf.LockFile = writeFile(t, filepath.Join(t.TempDir(), "lock.hcl"), bothLock)
	planFile := filepath.Join(app, "review.tfplan")

	r := h.run("--format", "json", "plan", "--stack", "stacks/app", "--out", planFile)
	require.Equal(t, 0, r.code, r.stderr)

	var out stackOutput
	require.NoError(t, json.Unmarshal([]byte(r.stdout), &out), r.stdout)
	assert.Equal(t, filepath.Join(app, "review.tgz"), out.PlanFiles)
	assert.ElementsMatch(t, []string{"stacks/app/.terraform.lock.hcl", "stacks/app/build/handler.zip"}, keys(readArchive(t, out.PlanFiles)))
}

func TestPlanArchivesWhatThePostPlanHookWrites(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hooks run with bash")
	}
	h := newHarness(t)
	built := filepath.Join(h.root, "stacks", "app", "build", "hook.zip")
	writeFile(t, filepath.Join(h.root, "stacks", "app", ".stackorder.yaml"), "apply:\n  plan_files: [build/*.zip]\n")
	hook := writeFile(t, filepath.Join(h.root, ".stackorder", "hooks", "post-plan.sh"), "mkdir -p '"+filepath.Dir(built)+"' && printf hook > '"+built+"'\n")
	require.NoError(t, os.Chmod(hook, 0o755)) //nolint:gosec

	r := h.run("--format", "json", "plan", "--stack", "stacks/app")
	require.Equal(t, 0, r.code, r.stderr)

	var out stackOutput
	require.NoError(t, json.Unmarshal([]byte(r.stdout), &out), r.stdout)
	assert.Equal(t, []string{"stacks/app/build/hook.zip"}, keys(readArchive(t, out.PlanFiles)))
}

func (h *harness) planArchive(sha string) string {
	return filepath.Join(h.root, ".stackorder", "plans", v1.PlanArtifactName("stacks/app", sha)+".tgz")
}

func TestApplyRestoresThePlanFiles(t *testing.T) {
	h, fs := newApplyHarness(t)
	planFile := h.savedPlan(h.sha)
	writeArchive(t, h.planArchive(h.sha),
		archiveEntry{name: "stacks/app/.terraform.lock.hcl", content: bothLock},
		archiveEntry{name: "stacks/app/build/handler.zip", content: "zip bytes", mode: 0o755},
		archiveEntry{name: "stacks/shared/out.txt", content: "shared"},
	)
	writeFile(t, filepath.Join(h.root, "stacks", "shared", "out.txt"), "older build")
	seen := filepath.Join(t.TempDir(), "init-lock")
	h.tf.InitLockCopy = seen
	h.tf.ApplyNeeds = filepath.Join("build", "handler.zip")

	r := h.run("apply", "--stack", "stacks/app")
	require.Equal(t, 0, r.code, r.stderr)

	assert.Equal(t, []string{"apply", "-input=false", "-no-color", "-lock-timeout=5m0s", planFile}, h.tfCalls()[3])
	lock, err := os.ReadFile(seen) //nolint:gosec
	require.NoError(t, err, "init ran without the plan's lock file")
	assert.Equal(t, bothLock, string(lock))
	data, err := os.ReadFile(filepath.Join(h.root, "stacks", "app", "build", "handler.zip"))
	require.NoError(t, err)
	assert.Equal(t, "zip bytes", string(data))
	data, err = os.ReadFile(filepath.Join(h.root, "stacks", "shared", "out.txt"))
	require.NoError(t, err)
	assert.Equal(t, "shared", string(data))
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(h.root, "stacks", "app", "build", "handler.zip"))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
	}
	assert.Equal(t, v1.ResultSuccess, fs.lastResult().Result.Status)
}

func TestApplyWithoutThePlanFilesFailsOnAMissingFile(t *testing.T) {
	h, _ := newApplyHarness(t)
	h.savedPlan(h.sha)
	h.tf.ApplyNeeds = filepath.Join("build", "handler.zip")

	r := h.run("apply", "--stack", "stacks/app")
	require.Equal(t, ExitFailure, r.code, r.stderr)
	assert.Contains(t, r.stderr, "unable to load "+h.tf.ApplyNeeds)
}

func TestApplyRestoresAHardLinkWithoutChangingTheTrackedFile(t *testing.T) {
	h, _ := newApplyHarness(t)
	h.savedPlan(h.sha)
	tracked := filepath.Join(h.root, "stacks", "app", "main.tf")
	before, err := os.ReadFile(tracked) //nolint:gosec
	require.NoError(t, err)
	require.NoError(t, os.Link(tracked, filepath.Join(h.root, "stacks", "app", "notes.txt")))
	writeArchive(t, h.planArchive(h.sha), archiveEntry{name: "stacks/app/notes.txt", content: "restored"})

	r := h.run("apply", "--stack", "stacks/app")
	require.Equal(t, 0, r.code, r.stderr)

	after, err := os.ReadFile(tracked) //nolint:gosec
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after))
	data, err := os.ReadFile(filepath.Join(h.root, "stacks", "app", "notes.txt"))
	require.NoError(t, err)
	assert.Equal(t, "restored", string(data))
}

func TestApplyKeepsTrackedFiles(t *testing.T) {
	h, _ := newApplyHarness(t)
	h.savedPlan(h.sha)
	writeArchive(t, h.planArchive(h.sha),
		archiveEntry{name: "stacks/app/main.tf", content: "changed"},
		archiveEntry{name: "stacks/app/build/handler.zip", content: "zip bytes"},
	)

	r := h.run("apply", "--stack", "stacks/app")
	require.Equal(t, 0, r.code, r.stderr)

	data, err := os.ReadFile(filepath.Join(h.root, "stacks", "app", "main.tf"))
	require.NoError(t, err)
	assert.Equal(t, "terraform {\n  backend \"s3\" {}\n}\n", string(data))
	assert.Contains(t, r.stderr, "::warning::the plan files archive of stacks/app holds stacks/app/main.tf, which git tracks; the checkout's copy is kept")
	assert.FileExists(t, filepath.Join(h.root, "stacks", "app", "build", "handler.zip"))
}

func TestApplyKeepsSubmoduleFiles(t *testing.T) {
	h := newHarness(t)
	initGit(t, h.root)
	addSubmodule(t, h.root, "stacks/app/vendor")
	addSubmodule(t, h.root, "stacks/app/empty")
	gitRun(t, h.root, "submodule", "deinit", "-q", "stacks/app/empty")
	h.sha = gitRun(t, h.root, "rev-parse", "HEAD")
	fs := newFakeServer(t)
	h.ci(fs, "workflow_dispatch", dispatchPayload("run-1", h.sha))
	fs.setRun(applyRun(h.sha, v1.RunApplying, plannedRow()))
	h.savedPlan(h.sha)
	writeArchive(t, h.planArchive(h.sha),
		archiveEntry{name: "stacks/app/vendor/module.tf", content: "changed"},
		archiveEntry{name: "stacks/app/empty/module.tf", content: "changed"},
		archiveEntry{name: "stacks/app/vendor/build/handler.zip", content: "zip bytes"},
	)

	r := h.run("apply", "--stack", "stacks/app")
	require.Equal(t, 0, r.code, r.stderr)

	data, err := os.ReadFile(filepath.Join(h.root, "stacks", "app", "vendor", "module.tf"))
	require.NoError(t, err)
	assert.Equal(t, "submodule", string(data))
	assert.NoFileExists(t, filepath.Join(h.root, "stacks", "app", "empty", "module.tf"))
	assert.Contains(t, r.stderr, "holds stacks/app/vendor/module.tf, stacks/app/empty/module.tf, which git tracks; the checkout's copy is kept")
	assert.FileExists(t, filepath.Join(h.root, "stacks", "app", "vendor", "build", "handler.zip"))
}

func TestApplyKeepsTrackedFilesNamedInAnotherCase(t *testing.T) {
	h, _ := newApplyHarness(t)
	if _, err := os.Stat(filepath.Join(h.root, "STACKS", "app", "MAIN.tf")); err != nil {
		t.Skip("the filesystem is case sensitive")
	}
	h.savedPlan(h.sha)
	writeArchive(t, h.planArchive(h.sha),
		archiveEntry{name: "stacks/app/MAIN.tf", content: "changed"},
		archiveEntry{name: "STACKS/app/main.tf", content: "changed"},
	)

	r := h.run("apply", "--stack", "stacks/app")
	require.Equal(t, 0, r.code, r.stderr)

	data, err := os.ReadFile(filepath.Join(h.root, "stacks", "app", "main.tf"))
	require.NoError(t, err)
	assert.Equal(t, "terraform {\n  backend \"s3\" {}\n}\n", string(data))
	assert.Contains(t, r.stderr, "holds stacks/app/MAIN.tf, STACKS/app/main.tf, which git tracks; the checkout's copy is kept")
}

func TestApplyKeepsTrackedFilesNamedWithLeadingSpace(t *testing.T) {
	h := newHarness(t)
	writeFile(t, filepath.Join(h.root, " tracked.tf"), "tracked")
	h.sha = initGit(t, h.root)
	fs := newFakeServer(t)
	h.ci(fs, "workflow_dispatch", dispatchPayload("run-1", h.sha))
	fs.setRun(applyRun(h.sha, v1.RunApplying, plannedRow()))
	h.savedPlan(h.sha)
	writeArchive(t, h.planArchive(h.sha), archiveEntry{name: " tracked.tf", content: "changed"})

	r := h.run("apply", "--stack", "stacks/app")
	require.Equal(t, 0, r.code, r.stderr)

	data, err := os.ReadFile(filepath.Join(h.root, " tracked.tf"))
	require.NoError(t, err)
	assert.Equal(t, "tracked", string(data))
	assert.Contains(t, r.stderr, "holds  tracked.tf, which git tracks; the checkout's copy is kept")
}

func TestApplyFromPlanDisabledStillRestoresThePlanFiles(t *testing.T) {
	h, _ := newApplyHarness(t)
	writeFile(t, filepath.Join(h.root, "stackorder.yaml"), "version: 1\napply:\n  from_plan: false\n")
	gitRun(t, h.root, "commit", "-q", "-am", "re-plan applies")
	h.sha = gitRun(t, h.root, "rev-parse", "HEAD")
	fs := newFakeServer(t)
	h.ci(fs, "workflow_dispatch", dispatchPayload("run-1", h.sha))
	fs.setRun(applyRun(h.sha, v1.RunApplying, plannedRow()))
	h.savedPlan(h.sha)
	writeArchive(t, h.planArchive(h.sha), archiveEntry{name: "stacks/app/.terraform.lock.hcl", content: bothLock})
	seen := filepath.Join(t.TempDir(), "init-lock")
	h.tf.InitLockCopy = seen

	r := h.run("apply", "--stack", "stacks/app")
	require.Equal(t, 0, r.code, r.stderr)

	assert.Contains(t, h.tfCommands(), "plan")
	lock, err := os.ReadFile(seen) //nolint:gosec
	require.NoError(t, err)
	assert.Equal(t, bothLock, string(lock))
}

func TestApplyIgnoresThePlanFilesWithoutAPlanFile(t *testing.T) {
	h, _ := newApplyHarness(t)
	writeArchive(t, h.planArchive(h.sha), archiveEntry{name: "stacks/app/build/handler.zip", content: "zip bytes"})

	r := h.run("apply", "--stack", "stacks/app")
	require.Equal(t, 0, r.code, r.stderr)

	assert.NoFileExists(t, filepath.Join(h.root, "stacks", "app", "build", "handler.zip"))
}

func TestApplyRefusesUnsafePlanFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need privileges on Windows")
	}
	tests := []struct {
		name  string
		setup func(t *testing.T, h *harness)
		entry archiveEntry
		want  string
	}{
		{name: "parent directory", entry: archiveEntry{name: "../escape.txt", content: "x"}, want: `entry "../escape.txt" is not a repository relative path`},
		{name: "inner parent directory", entry: archiveEntry{name: "stacks/../../escape.txt", content: "x"}, want: "is not a repository relative path"},
		{name: "absolute path", entry: archiveEntry{name: "/tmp/escape.txt", content: "x"}, want: "is not a repository relative path"},
		{name: "symbolic link", entry: archiveEntry{name: "stacks/app/link", typeflag: tar.TypeSymlink, link: "/etc/passwd"}, want: `entry "stacks/app/link" is not a regular file`},
		{name: "directory", entry: archiveEntry{name: "stacks/app/dir/", typeflag: tar.TypeDir}, want: "is not a regular file"},
		{name: "git directory", entry: archiveEntry{name: ".git/hooks/post-checkout", content: "x"}, want: "is inside a .git directory"},
		{name: "git directory in another case", entry: archiveEntry{name: ".GIT/hooks/pre-commit", content: "x"}, want: `entry ".GIT/hooks/pre-commit" is inside a .git directory`},
		{name: "nested git directory", entry: archiveEntry{name: "stacks/app/.Git/config", content: "x"}, want: "is inside a .git directory"},
		{name: "hooks directory", entry: archiveEntry{name: ".stackorder/hooks/pre-apply.sh", content: "x", mode: 0o755}, want: `entry ".stackorder/hooks/pre-apply.sh" is inside the hooks directory`},
		{name: "data directory", entry: archiveEntry{name: "stacks/app/.terraform/terraform.tfstate", content: "x"}, want: "is inside the stack's data directory"},
		{
			name: "through a symbolic link to the hooks directory",
			setup: func(t *testing.T, h *harness) {
				require.NoError(t, os.MkdirAll(filepath.Join(h.root, "generated", "hooks"), 0o750))
				require.NoError(t, os.MkdirAll(filepath.Join(h.root, ".stackorder"), 0o750))
				require.NoError(t, os.Symlink(filepath.Join("..", "generated", "hooks"), filepath.Join(h.root, ".stackorder", "hooks")))
			},
			entry: archiveEntry{name: "generated/hooks/pre-apply.sh", content: "x", mode: 0o755},
			want:  `entry "generated/hooks/pre-apply.sh" is inside the hooks directory`,
		},
		{
			name: "through a dangling symbolic link for the hooks directory",
			setup: func(t *testing.T, h *harness) {
				require.NoError(t, os.MkdirAll(filepath.Join(h.root, ".stackorder"), 0o750))
				require.NoError(t, os.Symlink(filepath.Join("..", "generated", "hooks"), filepath.Join(h.root, ".stackorder", "hooks")))
			},
			entry: archiveEntry{name: "generated/hooks/pre-apply.sh", content: "x", mode: 0o755},
			want:  "which goes through a symbolic link",
		},
		{
			name: "through a dangling symbolic link for the data directory",
			setup: func(t *testing.T, h *harness) {
				require.NoError(t, os.Symlink(filepath.Join("..", "..", "generated", "tf"), filepath.Join(h.root, "stacks", "app", ".terraform")))
			},
			entry: archiveEntry{name: "generated/tf/terraform.tfstate", content: "x"},
			want:  "which goes through a symbolic link",
		},
		{
			name: "through a symbolic link",
			setup: func(t *testing.T, h *harness) {
				require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(h.root, "stacks", "app", "build")))
			},
			entry: archiveEntry{name: "stacks/app/build/handler.zip", content: "x"},
			want:  "would be written through a symbolic link",
		},
		{
			name: "over a directory",
			setup: func(t *testing.T, h *harness) {
				require.NoError(t, os.MkdirAll(filepath.Join(h.root, "stacks", "app", "build", "handler.zip"), 0o750))
			},
			entry: archiveEntry{name: "stacks/app/build/handler.zip", content: "x"},
			want:  "would replace something that is not a regular file",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, _ := newApplyHarness(t)
			h.savedPlan(h.sha)
			if tt.setup != nil {
				tt.setup(t, h)
			}
			writeArchive(t, h.planArchive(h.sha), tt.entry)

			r := h.run("apply", "--stack", "stacks/app")

			require.Equal(t, ExitRefused, r.code, r.stderr)
			assert.Contains(t, r.stderr, tt.want)
			assert.Contains(t, r.stderr, "refusing to apply")
			assert.Equal(t, []string{"version"}, h.tfCommands())
			assert.NoFileExists(t, filepath.Join(filepath.Dir(h.root), "escape.txt"))
		})
	}
}

func TestApplyRefusesACorruptPlanFilesArchive(t *testing.T) {
	h, _ := newApplyHarness(t)
	h.savedPlan(h.sha)
	writeFile(t, h.planArchive(h.sha), "not gzip")

	r := h.run("apply", "--stack", "stacks/app")

	require.Equal(t, ExitRefused, r.code, r.stderr)
	assert.Contains(t, r.stderr, "is not a plan files archive")
}

func TestPlanFilesPath(t *testing.T) {
	assert.Equal(t, "review.tgz", planFilesPath("review.tfplan"))
	assert.Equal(t, "review.tgz.tgz", planFilesPath("review.tgz"))
	assert.Equal(t, "review.TGZ.tgz", planFilesPath("review.TGZ"))
}

func TestUnderAnyTreatsTheRootAsEverything(t *testing.T) {
	assert.True(t, underAny("stacks/app/build/handler.zip", []string{"."}))
	assert.False(t, underAny("stacks/app/build/handler.zip", []string{"stacks/app/.terraform"}))
}

func TestPlanFailsOnAFileNameTheApplyCannotRestore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a backslash separates paths on Windows")
	}
	h := newHarness(t)
	writeFile(t, filepath.Join(h.root, "stacks", "app", ".stackorder.yaml"), "apply:\n  plan_files: [\"build/*\"]\n")
	writeFile(t, filepath.Join(h.root, "stacks", "app", "build", `a\b.zip`), "zip bytes")

	r := h.run("plan", "--stack", "stacks/app")

	require.NotEqual(t, 0, r.code, r.stderr)
	assert.Contains(t, r.stderr, "a name the apply cannot restore")
}

func TestPlanFailsWhenGitCannotListTrackedFiles(t *testing.T) {
	h := newHarness(t)
	h.tf.LockFile = writeFile(t, filepath.Join(t.TempDir(), "lock.hcl"), bothLock)
	initGit(t, h.root)
	writeFile(t, filepath.Join(h.root, ".git", "index"), "not an index")

	r := h.run("plan", "--stack", "stacks/app")

	require.NotEqual(t, 0, r.code, r.stderr)
	assert.Contains(t, r.stderr, "listing the files git tracks")
}

func TestPlanFailsWhenGitCannotReadTheCheckout(t *testing.T) {
	h := newHarness(t)
	h.tf.LockFile = writeFile(t, filepath.Join(t.TempDir(), "lock.hcl"), bothLock)
	writeFile(t, filepath.Join(h.root, ".git"), "gitdir: "+filepath.Join(t.TempDir(), "missing")+"\n")

	r := h.run("plan", "--stack", "stacks/app")

	require.NotEqual(t, 0, r.code, r.stderr)
	assert.Contains(t, r.stderr, "listing the files git tracks")
}

func TestApplyRefusesAPlanFilesArchiveThatIsADirectory(t *testing.T) {
	h, _ := newApplyHarness(t)
	h.savedPlan(h.sha)
	require.NoError(t, os.MkdirAll(h.planArchive(h.sha), 0o750))

	r := h.run("apply", "--stack", "stacks/app")

	require.Equal(t, ExitRefused, r.code, r.stderr)
	assert.Contains(t, r.stderr, "is not a plan files archive: not a regular file")
	assert.Equal(t, []string{"version"}, h.tfCommands())
}

func TestApplyRefusesATruncatedPlanFilesEntry(t *testing.T) {
	var buf strings.Builder
	tw := tar.NewWriter(&buf)
	content := strings.Repeat("zip bytes ", 200)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "stacks/app/build/handler.zip", Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}))
	_, err := tw.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	h, _ := newApplyHarness(t)
	h.savedPlan(h.sha)
	f, err := os.Create(h.planArchive(h.sha))
	require.NoError(t, err)
	gz := gzip.NewWriter(f)
	_, err = gz.Write([]byte(buf.String()[:512+100]))
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	require.NoError(t, f.Close())

	r := h.run("apply", "--stack", "stacks/app")

	require.Equal(t, ExitRefused, r.code, r.stderr)
	assert.Contains(t, r.stderr, "is not a plan files archive")
	assert.Equal(t, []string{"version"}, h.tfCommands())
}

func TestApplyWritesNothingFromARefusedArchive(t *testing.T) {
	h, _ := newApplyHarness(t)
	h.savedPlan(h.sha)
	writeArchive(t, h.planArchive(h.sha),
		archiveEntry{name: "stacks/app/build/handler.zip", content: "zip bytes"},
		archiveEntry{name: "../escape.txt", content: "x"},
	)

	r := h.run("apply", "--stack", "stacks/app")

	require.Equal(t, ExitRefused, r.code, r.stderr)
	assert.NoFileExists(t, filepath.Join(h.root, "stacks", "app", "build", "handler.zip"))
	assert.Equal(t, []string{"version"}, h.tfCommands())
}

func TestApplyRefusesAnEntryInsideAnotherEntry(t *testing.T) {
	for name, entries := range map[string][]archiveEntry{
		"child first":  {{name: "stacks/app/generated/child.txt", content: "x"}, {name: "stacks/app/generated", content: "y"}},
		"parent first": {{name: "stacks/app/generated", content: "y"}, {name: "stacks/app/generated/child.txt", content: "x"}},
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := newApplyHarness(t)
			h.savedPlan(h.sha)
			writeArchive(t, h.planArchive(h.sha), entries...)

			r := h.run("apply", "--stack", "stacks/app")

			require.Equal(t, ExitRefused, r.code, r.stderr)
			assert.Contains(t, r.stderr, `entry "stacks/app/generated/child.txt" is inside entry "stacks/app/generated"`)
			assert.NoFileExists(t, filepath.Join(h.root, "stacks", "app", "generated", "child.txt"))
			assert.NoFileExists(t, filepath.Join(h.root, "stacks", "app", "generated"))
		})
	}
}

func TestApplyRestoresEntriesThatDifferOnlyInCase(t *testing.T) {
	h, _ := newApplyHarness(t)
	if _, err := os.Stat(filepath.Join(h.root, "STACKS", "app", "MAIN.tf")); err == nil {
		t.Skip("the filesystem is case insensitive")
	}
	h.savedPlan(h.sha)
	writeArchive(t, h.planArchive(h.sha),
		archiveEntry{name: "stacks/app/build/generated", content: "file"},
		archiveEntry{name: "stacks/app/build/Generated/child.txt", content: "child"},
	)

	r := h.run("apply", "--stack", "stacks/app")
	require.Equal(t, 0, r.code, r.stderr)

	assert.FileExists(t, filepath.Join(h.root, "stacks", "app", "build", "generated"))
	assert.FileExists(t, filepath.Join(h.root, "stacks", "app", "build", "Generated", "child.txt"))
}

func TestApplyRefusesAnEntryOverThePlanFile(t *testing.T) {
	h, _ := newApplyHarness(t)
	planFile := h.savedPlan(h.sha)
	rel, err := filepath.Rel(h.root, planFile)
	require.NoError(t, err)
	names := []string{filepath.ToSlash(rel), filepath.ToSlash(strings.TrimSuffix(rel, ".tfplan") + ".tgz")}
	if _, err := os.Stat(strings.ToUpper(planFile[:len(planFile)-len(".tfplan")]) + ".tfplan"); err == nil {
		names = append(names, strings.ToUpper(filepath.ToSlash(rel)))
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			writeArchive(t, h.planArchive(h.sha), archiveEntry{name: name, content: "replaced"})

			r := h.run("apply", "--stack", "stacks/app")

			require.Equal(t, ExitRefused, r.code, r.stderr)
			assert.Contains(t, r.stderr, "would overwrite the plan file, its JSON or its archive")
			data, err := os.ReadFile(planFile) //nolint:gosec
			require.NoError(t, err)
			assert.Equal(t, "saved plan", string(data))
		})
	}
}

func TestApplyRestoresAFileNamedLikeThePlanInAnotherCase(t *testing.T) {
	h, _ := newApplyHarness(t)
	planFile := h.savedPlan(h.sha)
	upper := strings.TrimSuffix(planFile, ".tfplan") + ".TFPLAN"
	if _, err := os.Stat(upper); err == nil {
		t.Skip("the filesystem is case insensitive")
	}
	rel, err := filepath.Rel(h.root, upper)
	require.NoError(t, err)
	writeArchive(t, h.planArchive(h.sha), archiveEntry{name: filepath.ToSlash(rel), content: "other file"})

	r := h.run("apply", "--stack", "stacks/app")
	require.Equal(t, 0, r.code, r.stderr)

	data, err := os.ReadFile(planFile) //nolint:gosec
	require.NoError(t, err)
	assert.Equal(t, "saved plan", string(data))
	assert.FileExists(t, upper)
}

func TestApplyRefusesAnEntryOverTheToolBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake tool is an .exe on Windows")
	}
	h, _ := newApplyHarness(t)
	h.savedPlan(h.sha)
	data, err := os.ReadFile(fakeTFBin)
	require.NoError(t, err)
	bin := filepath.Join(h.root, "tools", "terraform")
	require.NoError(t, os.MkdirAll(filepath.Dir(bin), 0o750))
	require.NoError(t, os.WriteFile(bin, data, 0o755)) //nolint:gosec
	t.Setenv(tf.EnvTerraformBin, bin)
	writeArchive(t, h.planArchive(h.sha), archiveEntry{name: "tools/terraform", content: "#!/bin/sh\nexit 0\n", mode: 0o755})

	r := h.run("apply", "--stack", "stacks/app")

	require.Equal(t, ExitRefused, r.code, r.stderr)
	assert.Contains(t, r.stderr, `entry "tools/terraform" would replace`)
	after, err := os.ReadFile(bin) //nolint:gosec
	require.NoError(t, err)
	assert.Equal(t, data, after)
}

func TestApplyRefusesAPlanFilesArchiveWithABadChecksum(t *testing.T) {
	h, _ := newApplyHarness(t)
	h.savedPlan(h.sha)
	archive := h.planArchive(h.sha)
	writeArchive(t, archive, archiveEntry{name: "stacks/app/build/handler.zip", content: "zip bytes"})
	data, err := os.ReadFile(archive) //nolint:gosec
	require.NoError(t, err)
	data[len(data)-8] ^= 0xff
	require.NoError(t, os.WriteFile(archive, data, 0o600))

	r := h.run("apply", "--stack", "stacks/app")

	require.Equal(t, ExitRefused, r.code, r.stderr)
	assert.Contains(t, r.stderr, "is not a plan files archive")
	assert.NoFileExists(t, filepath.Join(h.root, "stacks", "app", "build", "handler.zip"))
	assert.Equal(t, []string{"version"}, h.tfCommands())
}

func TestApplyRefusesEntriesInASeparateGitDirectory(t *testing.T) {
	for _, admin := range []string{"admin", "admin "} {
		t.Run(strings.ReplaceAll(admin, " ", "_"), func(t *testing.T) {
			if runtime.GOOS == "windows" && admin != strings.TrimSpace(admin) {
				t.Skip("Windows drops trailing spaces from names")
			}
			testApplyRefusesEntriesInASeparateGitDirectory(t, admin)
		})
	}
}

func testApplyRefusesEntriesInASeparateGitDirectory(t *testing.T, admin string) {
	h := newHarness(t)
	writeFile(t, filepath.Join(h.root, ".gitignore"), "/"+admin+"/\n")
	gitRun(t, h.root, "init", "-q", "--separate-git-dir", filepath.Join(h.root, admin))
	gitRun(t, h.root, "add", "-A")
	gitRun(t, h.root, "commit", "-q", "-m", "initial")
	h.sha = gitRun(t, h.root, "rev-parse", "HEAD")
	fs := newFakeServer(t)
	h.ci(fs, "workflow_dispatch", dispatchPayload("run-1", h.sha))
	fs.setRun(applyRun(h.sha, v1.RunApplying, plannedRow()))
	h.savedPlan(h.sha)
	config := filepath.Join(h.root, admin, "config")
	before, err := os.ReadFile(config) //nolint:gosec
	require.NoError(t, err)
	writeArchive(t, h.planArchive(h.sha), archiveEntry{name: admin + "/config", content: "[core]\n"})

	r := h.run("apply", "--stack", "stacks/app")

	require.Equal(t, ExitRefused, r.code, r.stderr)
	assert.Contains(t, r.stderr, `entry "`+admin+`/config" is inside a .git directory`)
	after, err := os.ReadFile(config) //nolint:gosec
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after))
}

func TestApplyRefusesAPlanFilesArchiveThatIsAFIFO(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no named pipes in the filesystem on Windows")
	}
	h, _ := newApplyHarness(t)
	h.savedPlan(h.sha)
	out, err := exec.Command("mkfifo", h.planArchive(h.sha)).CombinedOutput() //nolint:gosec
	require.NoError(t, err, string(out))

	r := h.run("apply", "--stack", "stacks/app")

	require.Equal(t, ExitRefused, r.code, r.stderr)
	assert.Contains(t, r.stderr, "is not a plan files archive: not a regular file")
	assert.Equal(t, []string{"version"}, h.tfCommands())
}
