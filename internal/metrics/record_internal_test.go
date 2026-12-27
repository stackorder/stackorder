package metrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func TestRetirementWaitsForARecordingInProgress(t *testing.T) {
	r := New()
	retired := make(chan struct{})
	r.withRepo("acme/legacy", func(label string) {
		go func() {
			defer close(retired)
			r.SetDriftedStacks(map[string]int{"acme/infra-network": 0}, r.RepoMark())
		}()
		time.Sleep(20 * time.Millisecond)
		r.dispatches.WithLabelValues(label, string(v1.ModePlan), "error").Inc()
	})
	<-retired

	assert.Zero(t, testutil.CollectAndCount(r.dispatches, "stackorder_dispatches_total"),
		"a series recorded while its repository was being retired is retired with it")
	assert.NotContains(t, r.repos, "acme/legacy")
}
