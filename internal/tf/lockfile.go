package tf

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

// LockFileName is the dependency lock file init reads and writes in a root module.
const LockFileName = ".terraform.lock.hcl"

// LockedH1Hashes returns the h1: checksums the dependency lock file in dir records for each provider.
func LockedH1Hashes(dir string) (map[string][]string, error) {
	data, err := os.ReadFile(filepath.Join(dir, LockFileName))
	if err != nil {
		return nil, err
	}
	file, diags := hclsyntax.ParseConfig(data, LockFileName, hcl.InitialPos)
	if diags.HasErrors() {
		return nil, fmt.Errorf("tf: parsing %s: %w", LockFileName, diags)
	}
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return nil, fmt.Errorf("tf: parsing %s: unexpected body", LockFileName)
	}
	locked := map[string][]string{}
	for _, block := range body.Blocks {
		if block.Type != "provider" || len(block.Labels) != 1 {
			continue
		}
		hashes, err := h1Hashes(block.Body.Attributes["hashes"])
		if err != nil {
			return nil, fmt.Errorf("tf: parsing %s: provider %s: %w", LockFileName, block.Labels[0], err)
		}
		locked[block.Labels[0]] = append(locked[block.Labels[0]], hashes...)
	}
	return locked, nil
}

func h1Hashes(attr *hclsyntax.Attribute) ([]string, error) {
	if attr == nil {
		return nil, nil
	}
	v, diags := attr.Expr.Value(nil)
	if diags.HasErrors() {
		return nil, diags
	}
	if v.IsNull() || !v.IsWhollyKnown() || !v.CanIterateElements() {
		return nil, nil
	}
	var hashes []string
	for it := v.ElementIterator(); it.Next(); {
		_, e := it.Element()
		if e.IsNull() || e.Type() != cty.String {
			continue
		}
		if h := e.AsString(); strings.HasPrefix(h, "h1:") {
			hashes = append(hashes, h)
		}
	}
	return hashes, nil
}

// ProvidersGainingH1 returns, sorted, the providers that have an h1: checksum in after that before lacks.
func ProvidersGainingH1(before, after map[string][]string) []string {
	var gained []string
	for provider, hashes := range after {
		for _, h := range hashes {
			if !slices.Contains(before[provider], h) {
				gained = append(gained, provider)
				break
			}
		}
	}
	slices.Sort(gained)
	return gained
}
