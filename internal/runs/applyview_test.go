package runs

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/store"
)

func TestOutdatedApply(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	plan := store.Run{ID: uuid.New(), CreatedAt: at}
	view := planView{runs: []store.Run{plan}}
	changed := store.RunStack{RunID: plan.ID, Status: v1.StackPlanned, HasChanges: true, PlanRunID: 42, Summary: &v1.PlanSummary{Adds: 1}}
	empty := store.RunStack{RunID: plan.ID, Status: v1.StackPlanned, PlanRunID: 42, Summary: &v1.PlanSummary{}}
	tests := []struct {
		name  string
		src   store.RunStack
		apply time.Time
		from  int64
		want  bool
	}{
		{name: "applied from the newest plan", src: changed, apply: at.Add(time.Minute), from: 42},
		{name: "applied before the newest plan was made", src: changed, apply: at.Add(-time.Minute), from: 42, want: true},
		{name: "applied from another plan than the newest", src: changed, apply: at.Add(time.Minute), from: 41, want: true},
		{name: "an empty newest plan confirms any apply", src: empty, apply: at.Add(time.Minute), from: 41},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := store.Run{ID: uuid.New(), CreatedAt: tt.apply}
			rs := store.RunStack{Status: v1.StackApplied, PlanRunID: tt.from}
			assert.Equal(t, tt.want, outdated(view, tt.src, r, rs))
		})
	}
}
