package config

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// MaxCheckNameLength is the longest name a named check may have.
const MaxCheckNameLength = 64

// ValidCheckName reports whether name may name a check: 1 to
// MaxCheckNameLength letters, digits, '-', '_' or '.'.
func ValidCheckName(name string) bool {
	if name == "" || len(name) > MaxCheckNameLength {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

// ReservedCheckName reports whether a check named name would share its check
// run name, "stackorder/<name>", with one of the server's own check runs.
func ReservedCheckName(name string) bool {
	for _, own := range []string{"resolve", "plan", "apply"} {
		if strings.EqualFold(name, own) {
			return true
		}
	}
	return false
}

func validateCheckOwners(add addFunc, owners map[string][]string) {
	for _, name := range slices.Sorted(maps.Keys(owners)) {
		key := fmt.Sprintf("apply.check_owners[%q]", name)
		switch {
		case !ValidCheckName(name):
			add("%s: a check name is 1 to %d letters, digits, '-', '_' or '.'", key, MaxCheckNameLength)
		case ReservedCheckName(name):
			add("%s: names one of the server's own check runs", key)
		case name == "--":
			add("%s: stackorder waive reads a lone \"--\" as the start of its reason, so it cannot name this check", key)
		}
		if len(owners[name]) == 0 {
			add("%s: name at least one team", key)
		}
		validateTeams(add, key, owners[name])
	}
}
