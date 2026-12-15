package runs

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/store"
)

func TestUnreportedWarning(t *testing.T) {
	assert.Equal(t, "workflow run 12 ended (cancelled) without reporting the plan of `a`, `b`",
		unreportedWarning(12, "cancelled", "the plan of "+listKeys([]string{"a", "b"})))
	assert.Equal(t, "workflow run 12 no longer exists and never reported the affected stacks",
		unreportedWarning(12, "not_found", "the affected stacks"))

	keys := make([]string, 13)
	for i := range keys {
		keys[i] = fmt.Sprintf("s%d", i)
	}
	assert.Equal(t, "`s0`, `s1`, `s2`, `s3`, `s4`, `s5`, `s6`, `s7`, `s8`, `s9` and 3 more", listKeys(keys))
}

func TestOpenPullPlan(t *testing.T) {
	open := store.Run{Trigger: v1.TriggerPullRequest, Mode: v1.ModePlan, Status: v1.RunPlanning}
	assert.True(t, openPullPlan(open))
	pending := open
	pending.Status = v1.RunPending
	assert.True(t, openPullPlan(pending))
	for name, run := range map[string]store.Run{
		"planned":    {Trigger: v1.TriggerPullRequest, Mode: v1.ModePlan, Status: v1.RunPlanned},
		"failed":     {Trigger: v1.TriggerPullRequest, Mode: v1.ModePlan, Status: v1.RunFailed},
		"superseded": {Trigger: v1.TriggerPullRequest, Mode: v1.ModePlan, Status: v1.RunSuperseded},
		"comment":    {Trigger: v1.TriggerComment, Mode: v1.ModePlan, Status: v1.RunPlanning},
		"apply":      {Trigger: v1.TriggerPullRequest, Mode: v1.ModeApply, Status: v1.RunPending},
	} {
		assert.False(t, openPullPlan(run), name)
	}
}
