package tf

import (
	"strings"
	"time"
	"unicode/utf8"

	v1 "github.com/stackorder/stackorder/api/v1"
)

// StateLockError is the summary of the diagnostic both tools print when
// they cannot take the state lock.
const StateLockError = "Error acquiring the state lock"

// MaxStateLockField is the most bytes ParseStateLock keeps of each field.
const MaxStateLockField = 1 << 10

const lockCreatedLayout = "2006-01-02 15:04:05.999999999 -0700 MST"

// ParseStateLock returns the lock described by the "Lock Info" block of a
// failed command's output, or nil when the output does not report a held
// state lock or names no lock ID.
func ParseStateLock(output string) *v1.StateLockInfo {
	var lock *v1.StateLockInfo
	seen, inBlock := false, false
	for line := range strings.Lines(output) {
		line = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "│╷╵"))
		switch {
		case !seen:
			seen = strings.HasPrefix(line, "Error: "+StateLockError)
			continue
		case !inBlock:
			if line == "Lock Info:" {
				inBlock, lock = true, &v1.StateLockInfo{}
			}
			continue
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok || !lockField(lock, name, strings.TrimSpace(value)) {
			break
		}
	}
	if lock == nil || lock.ID == "" {
		return nil
	}
	return lock
}

func lockField(lock *v1.StateLockInfo, name, value string) bool {
	value = cutField(value)
	switch name {
	case "ID":
		lock.ID = value
	case "Path":
		lock.Path = value
	case "Operation":
		lock.Operation = value
	case "Who":
		lock.Who = value
	case "Version":
		lock.Version = value
	case "Created":
		value, _, _ = strings.Cut(value, " m=")
		if t, err := time.Parse(lockCreatedLayout, value); err == nil {
			t = t.UTC()
			lock.Created = &t
		}
	case "Info":
	default:
		return false
	}
	return true
}

func cutField(s string) string {
	if len(s) <= MaxStateLockField {
		return s
	}
	cut := MaxStateLockField
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
