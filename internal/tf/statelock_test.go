package tf

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
)

const plainLockOutput = `
Error: Error acquiring the state lock

Error message: operation error S3: PutObject, https response error
StatusCode: 412, RequestID: 6Q3J, api error PreconditionFailed: At least one
of the pre-conditions you specified did not hold
Lock Info:
  ID:        5f1c0d2e-8a4b-4c3d-9e2f-1a0b9c8d7e6f
  Path:      acme-state/prod/vpc.tfstate
  Operation: OperationTypePlan
  Who:       runner@fv-az1234-567
  Version:   1.10.5
  Created:   2026-12-01 10:15:02.123456789 +0000 UTC
  Info:

Terraform acquires a state lock to protect the state from being written
by multiple users at the same time. Please resolve the issue above and try
again. For most commands, you can disable locking with the "-lock=false"
flag, but this is not recommended.
`

const boxedLockOutput = `╷
│ Error: Error acquiring the state lock
│
│ Error message: ConditionalCheckFailedException: The conditional request failed
│ Lock Info:
│   ID:        0c3a1e4f-7b2d-4e9a-8c1f-5d6e7f8a9b0c
│   Path:      acme-state/prod/db.tfstate
│   Operation: OperationTypeApply
│   Who:       alice@laptop
│   Version:   1.11.0
│   Created:   2026-12-02 08:00:00.5 -0500 EST
│   Info:
│
│ OpenTofu acquires a state lock to protect the state from being written
╵
`

func TestParseStateLock(t *testing.T) {
	created := time.Date(2026, 12, 1, 10, 15, 2, 123456789, time.UTC)
	assert.Equal(t, &v1.StateLockInfo{
		ID:        "5f1c0d2e-8a4b-4c3d-9e2f-1a0b9c8d7e6f",
		Path:      "acme-state/prod/vpc.tfstate",
		Operation: "OperationTypePlan",
		Who:       "runner@fv-az1234-567",
		Version:   "1.10.5",
		Created:   &created,
	}, ParseStateLock(plainLockOutput))

	got := ParseStateLock(boxedLockOutput)
	require.NotNil(t, got)
	assert.Equal(t, "0c3a1e4f-7b2d-4e9a-8c1f-5d6e7f8a9b0c", got.ID)
	assert.Equal(t, "OperationTypeApply", got.Operation)
	assert.Equal(t, "alice@laptop", got.Who)
	require.NotNil(t, got.Created)
	assert.Equal(t, time.Date(2026, 12, 2, 13, 0, 0, 500000000, time.UTC), *got.Created)
	assert.Equal(t, time.UTC, got.Created.Location())
}

func TestParseStateLockIgnoresOtherFailures(t *testing.T) {
	tests := map[string]string{
		"no lock error":                "Error: creating S3 bucket: AccessDenied\n",
		"lock error without lock info": "Error: Error acquiring the state lock\n\nError message: AccessDenied\n",
		"lock info of another error":   "Error: Unsupported argument\n\nLock Info:\n  ID: x\n",
		"lock info without an id":      "Error: Error acquiring the state lock\n\nLock Info:\n  Path: a/b\n  Who: alice\n",
		"empty":                        "",
	}
	for name, out := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Nil(t, ParseStateLock(out))
		})
	}
}

func TestParseStateLockStopsAtTheBlockEnd(t *testing.T) {
	out := "Error: Error acquiring the state lock\n\nLock Info:\n  ID:        abc\n  Created:   not a time\n\nWho: someone else\n"
	got := ParseStateLock(out)
	require.NotNil(t, got)
	assert.Equal(t, "abc", got.ID)
	assert.Empty(t, got.Who)
	assert.Nil(t, got.Created, "an unparseable creation time is left out")
}

func TestParseStateLockCutsLongFields(t *testing.T) {
	long := strings.Repeat("é", MaxStateLockField)
	got := ParseStateLock("Error: Error acquiring the state lock\nLock Info:\n  ID: abc\n  Who: " + long + "\n")
	require.NotNil(t, got)
	assert.LessOrEqual(t, len(got.Who), MaxStateLockField)
	assert.True(t, strings.HasPrefix(long, got.Who))
	assert.NotEmpty(t, got.Who)
}
