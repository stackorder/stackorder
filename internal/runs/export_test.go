package runs

import "testing"

// SetRunPageSize makes the server read runs n at a time until the test ends.
func SetRunPageSize(t testing.TB, n int) {
	t.Helper()
	runPageSize.Store(int64(n))
	t.Cleanup(func() { runPageSize.Store(0) })
}
