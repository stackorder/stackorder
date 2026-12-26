package config

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	version "github.com/hashicorp/go-version"

	v1 "github.com/stackorder/stackorder/api/v1"
)

// Version files a stack can declare its tool version in.
const (
	TerraformVersionFile = ".terraform-version"
	OpenTofuVersionFile  = ".opentofu-version"
	ToolVersionsFile     = ".tool-versions"
)

// MaxRangeAlternatives bounds the alternatives of the range ToolVersionRange
// builds, which every != constraint doubles.
const MaxRangeAlternatives = 16

// RequiredVersion is one required_version attribute of a stack's root
// module.
type RequiredVersion struct {
	// Constraint is the attribute's value, in Terraform's constraint syntax.
	Constraint string
	// Source is the repository relative file and line, such as
	// "stacks/app/versions.tf:2".
	Source string
}

// DeclaredToolVersion is the tool version a stack directory's own files
// declare: the nearest version file and the required_version constraints of
// its root module.
type DeclaredToolVersion struct {
	// File is the version the nearest version file names; empty when there
	// is none or it names none Stackorder can install.
	File string
	// FileSource is the repository relative path of the file File comes from.
	FileSource string
	// VersionFile is the repository relative path of the nearest version
	// file, even one that names no version, which hides the version files
	// of the directories above it.
	VersionFile string
	// Required lists the required_version constraints Terraform and OpenTofu
	// enforce, after override files replaced them.
	Required []RequiredVersion
	// Warnings are the problems found reading the files, such as a version
	// file naming something that is not a version.
	Warnings []string
}

// IsVersionFile reports whether name is one of the version files any tool
// reads.
func IsVersionFile(name string) bool {
	return name == TerraformVersionFile || name == OpenTofuVersionFile || name == ToolVersionsFile
}

func versionFileOf(tool v1.Tool) (file, asdfName string) {
	if tool == v1.ToolTofu {
		return OpenTofuVersionFile, "opentofu"
	}
	return TerraformVersionFile, "terraform"
}

var installableVersion = regexp.MustCompile(`^(\d+(\.\d+){0,2}|\d+\.\d+\.\d+-[0-9A-Za-z.-]+)$`)

// VersionFileLookup is the result of FindVersionFile: the version the
// nearest version file Source names, if any, and the warning about a value
// that is not a version.
type VersionFileLookup struct {
	Version string
	Source  string
	Warning string
}

// FindVersionFile looks for the version file of tool in the stack directory
// stackPath and then in each parent up to the repository root, and returns
// the nearest. In each directory .terraform-version (.opentofu-version for
// tofu) comes before the terraform (opentofu) line of an asdf .tool-versions;
// a .tool-versions without that line is passed over, and so is one read
// returns false for. A nearest file whose value is latest or latest-allowed
// yields no version; one naming anything else that is not a version yields
// none and a warning. read returns a file's content and whether it exists.
func FindVersionFile(stackPath string, tool v1.Tool, read func(rel string) ([]byte, bool)) VersionFileLookup {
	file, asdfName := versionFileOf(tool)
	var out VersionFileLookup
	dir := NormalizePath(stackPath)
	for {
		for _, name := range []string{file, ToolVersionsFile} {
			rel := path.Join(dir, name)
			data, ok := read(rel)
			if !ok {
				continue
			}
			value, found := versionFileValue(name, asdfName, data)
			if !found {
				continue
			}
			out.Source = rel
			switch {
			case installableVersion.MatchString(value):
				out.Version = value
			case value == "latest" || value == "latest-allowed":
			default:
				out.Warning = fmt.Sprintf("%s: %q is not a version Stackorder can install; the file is ignored", rel, value)
			}
			return out
		}
		if dir == "" {
			return out
		}
		if dir = path.Dir(dir); dir == "." {
			dir = ""
		}
	}
}

func versionFileValue(name, asdfName string, data []byte) (string, bool) {
	for _, line := range strings.Split(string(data), "\n") {
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if name != ToolVersionsFile {
			return strings.TrimPrefix(fields[0], "v"), true
		}
		if fields[0] == asdfName && len(fields) > 1 {
			return strings.TrimPrefix(fields[1], "v"), true
		}
	}
	return "", false
}

var errUntranslatable = errors.New("cannot be turned into a version range")

var constraintPart = regexp.MustCompile(`^\s*(<=|>=|!=|~>|<|>|=)?\s*v?(\d+(?:\.\d+){0,2})(-[0-9A-Za-z.-]+)?\s*$`)

// VersionRange is the npm semver range ToolVersionRange builds.
type VersionRange struct {
	// Range is empty when no constraint can be written as a range.
	Range string
	// Used lists the required_version attributes Range is made from.
	Used []RequiredVersion
	// Skipped describes each constraint left out of Range.
	Skipped []string
}

// ToolVersionRange turns required_version constraints into the npm semver
// range hashicorp/setup-terraform and opentofu/setup-opentofu install the
// newest release of. All constraints must hold, as in Terraform: ">= 1.11"
// is ">=1.11.0", "~> 1.9.0" ">=1.9.0 <1.10.0", "~> 1.9" ">=1.9.0 <2.0.0",
// "= 1.9.2" and "1.9.2" "1.9.2", "!= 1.9.3" "<1.9.3 || >1.9.3", and commas
// join with spaces. An attribute Terraform would reject, and a constraint
// with build metadata or more than three segments or a ~> with a
// pre-release, is left out and described in Skipped. A range of more than
// MaxRangeAlternatives alternatives is an error.
func ToolVersionRange(required []RequiredVersion) (VersionRange, error) {
	var out VersionRange
	alternatives := [][]string{nil}
	for _, r := range required {
		if _, err := version.NewConstraint(r.Constraint); err != nil {
			out.Skipped = append(out.Skipped, fmt.Sprintf("required_version %q in %s: %v", r.Constraint, r.Source, err))
			continue
		}
		used := false
		for _, part := range strings.Split(r.Constraint, ",") {
			alts, err := translateConstraint(part)
			if err != nil {
				what := fmt.Sprintf("required_version %q in %s", r.Constraint, r.Source)
				if p := strings.TrimSpace(part); p != strings.TrimSpace(r.Constraint) {
					what += fmt.Sprintf(": %q", p)
				}
				out.Skipped = append(out.Skipped, fmt.Sprintf("%s %v", what, err))
				continue
			}
			next := make([][]string, 0, len(alternatives)*len(alts))
			for _, a := range alternatives {
				for _, b := range alts {
					next = append(next, append(append([]string(nil), a...), b...))
				}
			}
			if len(next) > MaxRangeAlternatives {
				return VersionRange{}, fmt.Errorf("required_version %q in %s %w of at most %d alternatives", r.Constraint, r.Source, errUntranslatable, MaxRangeAlternatives)
			}
			alternatives, used = next, true
		}
		if used {
			out.Used = append(out.Used, r)
		}
	}
	if len(out.Used) == 0 {
		return out, nil
	}
	ranges := make([]string, 0, len(alternatives))
	for _, a := range alternatives {
		ranges = append(ranges, strings.Join(a, " "))
	}
	out.Range = strings.Join(ranges, " || ")
	return out, nil
}

func translateConstraint(part string) ([][]string, error) {
	m := constraintPart.FindStringSubmatch(part)
	if m == nil {
		return nil, errUntranslatable
	}
	op, pre := m[1], m[3]
	segs := strings.Split(m[2], ".")
	nums := make([]int, 3)
	for i, s := range segs {
		n, err := strconv.Atoi(s)
		if err != nil {
			return nil, errUntranslatable
		}
		nums[i] = n
	}
	full := fmt.Sprintf("%d.%d.%d%s", nums[0], nums[1], nums[2], pre)
	switch op {
	case "", "=":
		return [][]string{{full}}, nil
	case "!=":
		return [][]string{{"<" + full}, {">" + full}}, nil
	case "~>":
		if pre != "" {
			return nil, fmt.Errorf("%w: ~> with a pre-release", errUntranslatable)
		}
		switch len(segs) {
		case 1:
			return [][]string{{">=" + full}}, nil
		case 2:
			return [][]string{{">=" + full, fmt.Sprintf("<%d.0.0", nums[0]+1)}}, nil
		default:
			return [][]string{{">=" + full, fmt.Sprintf("<%d.%d.0", nums[0], nums[1]+1)}}, nil
		}
	default:
		return [][]string{{op + full}}, nil
	}
}

var exactVersion = regexp.MustCompile(`^v?\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`)

// UnsatisfiedRequirement returns the first of required that the exact
// release v does not satisfy, as Terraform checks required_version: against
// the version without its pre-release, so 1.14.0-beta1 satisfies
// "~> 1.14.0". It returns false when v satisfies them all or is not an exact
// release, such as "1.9" or "latest", and skips a constraint Terraform would
// reject, such as one naming a pre-release.
func UnsatisfiedRequirement(v string, required []RequiredVersion) (RequiredVersion, bool) {
	if !exactVersion.MatchString(strings.TrimSpace(v)) {
		return RequiredVersion{}, false
	}
	ver, err := version.NewVersion(strings.TrimSpace(v))
	if err != nil {
		return RequiredVersion{}, false
	}
	core := ver.Core()
	for _, r := range required {
		c, err := version.NewConstraint(r.Constraint)
		if err == nil && !slices.ContainsFunc(c, (*version.Constraint).Prerelease) && !c.Check(core) {
			return r, true
		}
	}
	return RequiredVersion{}, false
}

var plainToolVersion = regexp.MustCompile(`^\d+(\.\d+){0,2}$`)

// VersionMatches reports whether the release got matches want, where a plain
// want such as "1", "1.9" or "1.9.8" matches itself and every release it is
// a prefix of, and a pre-release such as "1.10.0-beta1" only itself. Any
// other want, such as "latest" or a range, matches.
func VersionMatches(want, got string) bool {
	want = strings.TrimPrefix(strings.TrimSpace(want), "v")
	got = strings.TrimPrefix(strings.TrimSpace(got), "v")
	switch {
	case plainToolVersion.MatchString(want):
		return got == want || strings.HasPrefix(got, want+".")
	case exactVersion.MatchString(want):
		return got == want
	}
	return true
}

func samePin(a, b string) bool {
	return VersionMatches(a, b) || VersionMatches(b, a)
}

// resolveToolVersion applies the order of precedence of a stack's tool
// version: the stack's tool_version, the root's, the nearest version file,
// required_version, else none, which leaves the workflow's tool-version
// input. It returns the version, the file it comes from and the warnings
// about a configured version or version file that contradicts what the
// stack declares.
func resolveToolVersion(root *v1.RepoConfig, stack *v1.StackConfig, stackPath string, d DeclaredToolVersion) (string, string, []string) {
	var warnings []string
	conflicts := func(what, value, source string, file bool) {
		if file && d.File != "" && !samePin(value, d.File) {
			warnings = append(warnings, fmt.Sprintf("%s: tool_version %q in %s differs from %q in %s; the stack runs with %q",
				stackPath, value, source, d.File, d.FileSource, value))
		}
		if r, bad := UnsatisfiedRequirement(value, d.Required); bad {
			warnings = append(warnings, fmt.Sprintf("%s: %s %q in %s does not satisfy required_version %q in %s",
				stackPath, what, value, source, r.Constraint, r.Source))
		}
	}
	switch {
	case stack.ToolVersion != "":
		source := path.Join(stackPath, StackFile)
		conflicts("tool_version", stack.ToolVersion, source, true)
		return stack.ToolVersion, source, warnings
	case root.ToolVersion != "":
		conflicts("tool_version", root.ToolVersion, RootFile, true)
		return root.ToolVersion, RootFile, warnings
	case d.File != "":
		conflicts("version", d.File, d.FileSource, false)
		return d.File, d.FileSource, warnings
	case len(d.Required) > 0:
		vr, err := ToolVersionRange(d.Required)
		if err != nil {
			return "", "", append(warnings, fmt.Sprintf("%s: %v; the stack runs with the workflow's tool-version", stackPath, err))
		}
		effect := "it is not used to pick the tool version"
		if vr.Range == "" {
			effect = "the stack runs with the workflow's tool-version"
		}
		for _, skipped := range vr.Skipped {
			warnings = append(warnings, fmt.Sprintf("%s: %s; %s", stackPath, skipped, effect))
		}
		sources := make([]string, 0, len(vr.Used))
		for _, r := range vr.Used {
			sources = append(sources, r.Source)
		}
		return vr.Range, strings.Join(sources, ", "), warnings
	}
	return "", "", nil
}

// VersionFileAffects reports whether a change to the repository relative
// file changed can change the version FindVersionFile finds for the stack
// directory stackPath of tool, whose nearest version file is now nearest,
// empty for none: changed is a version file tool reads, in stackPath or a
// parent, and nearest is not nearer than it or beside it and ahead of it.
func VersionFileAffects(stackPath string, tool v1.Tool, nearest, changed string) bool {
	file, _ := versionFileOf(tool)
	base, dir := path.Base(changed), parentDir(changed)
	if base != file && base != ToolVersionsFile {
		return false
	}
	if stackPath = NormalizePath(stackPath); !within(stackPath, dir) {
		return false
	}
	if nearest == "" {
		return true
	}
	nearDir := parentDir(nearest)
	if nearDir == dir {
		return path.Base(nearest) != file || base != ToolVersionsFile
	}
	return !within(nearDir, dir)
}

func parentDir(p string) string {
	if d := path.Dir(p); d != "." {
		return d
	}
	return ""
}

func within(p, dir string) bool {
	return dir == "" || p == dir || strings.HasPrefix(p, dir+"/")
}
