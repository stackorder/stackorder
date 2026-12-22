//go:build integration

package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
)

func (w *world) flagRemoved(key string) {
	w.t.Helper()
	_, err := w.st.Pool().Exec(w.t.Context(), `UPDATE stacks SET removed_at = now(), removed_with_resources = true WHERE id = $1`, w.stacks[key])
	require.NoError(w.t, err)
}

func (w *world) post(target string, body any) *httptest.ResponseRecorder {
	w.t.Helper()
	r := newRequest(w.t, http.MethodPost, target, body)
	r.Header.Set("Origin", testBaseURL)
	r.AddCookie(w.session)
	rec := httptest.NewRecorder()
	w.h.ServeHTTP(rec, r)
	return rec
}

func TestRemovedWithResourcesFilter(t *testing.T) {
	w := newWorld(t)
	w.flagRemoved("stacks/prod/new")

	live := decodeBody[v1.Page[v1.StackDetail]](t, w.ok("/v1/repos/acme/infra/stacks", true))
	assert.Equal(t, 3, live.Total, "the removed stack leaves the default list")
	removed := decodeBody[v1.Page[v1.StackDetail]](t, w.ok("/v1/repos/acme/infra/stacks?removed_with_resources=true", true))
	require.Len(t, removed.Items, 1)
	assert.Equal(t, 1, removed.Total)
	assert.Equal(t, "stacks/prod/new", removed.Items[0].Key)
	assert.True(t, removed.Items[0].RemovedWithResources)
	assert.NotNil(t, removed.Items[0].RemovedAt)
	assert.Equal(t, removed.Items[0], decodeBody[v1.StackDetail](t, w.ok("/v1/stacks/"+w.stacks["stacks/prod/new"].String(), true)),
		"the stack detail carries the flag")
	assert.Equal(t, 3, decodeBody[v1.Page[v1.StackDetail]](t, w.ok("/v1/repos/acme/infra/stacks?removed_with_resources=false", true)).Total)

	all := decodeBody[v1.Page[v1.StackDetail]](t, w.ok("/v1/stacks?removed_with_resources=true", false))
	require.Len(t, all.Items, 1)
	assert.Equal(t, "acme/infra", all.Items[0].Repo)
	assert.Empty(t, decodeBody[v1.Page[v1.StackDetail]](t, w.ok("/v1/repos/globex/platform/stacks?removed_with_resources=true", false)).Items)

	rec := w.get("/v1/stacks?removed_with_resources=yes", true)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, map[string]any{"field": "removed_with_resources", "reason": "must be true or false"}, errorOf(t, rec).Details)
	assert.Equal(t, http.StatusBadRequest, w.get("/v1/repos/acme/infra/stacks?removed_with_resources=1", true).Code)

	live = decodeBody[v1.Page[v1.StackDetail]](t, w.ok("/v1/repos/acme/infra/stacks", true))
	for _, d := range live.Items {
		assert.False(t, d.RemovedWithResources)
		assert.Nil(t, d.RemovedAt)
	}
}

func TestAcknowledgeRemovalEndpoint(t *testing.T) {
	w := newWorld(t)
	w.flagRemoved("stacks/prod/new")
	id := w.stacks["stacks/prod/new"].String()
	target := "/v1/stacks/" + id + "/acknowledge-removal"

	rec := w.post(target, v1.AcknowledgeRemovalRequest{Reason: "destroyed"})
	assert.Equal(t, http.StatusForbidden, rec.Code, "push permission is required")
	assert.NotEqual(t, "AcknowledgeRemoval", w.runs.last().method)

	w.runs.canAct = true
	rec = w.post(target, v1.AcknowledgeRemovalRequest{Reason: "destroyed"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := decodeBody[v1.StackDetail](t, rec)
	assert.Equal(t, "stacks/prod/new", got.Key)
	call := w.runs.last()
	assert.Equal(t, "AcknowledgeRemoval", call.method)
	assert.Equal(t, "octocat", call.actor)
	assert.Equal(t, id, call.stackID)
	assert.Equal(t, v1.AcknowledgeRemovalRequest{Reason: "destroyed"}, call.body)

	rec = w.post(target, nil)
	require.Equal(t, http.StatusOK, rec.Code, "the body is optional: %s", rec.Body.String())

	r := newRequest(t, http.MethodPost, target, v1.AcknowledgeRemovalRequest{})
	r.AddCookie(w.session)
	cross := httptest.NewRecorder()
	w.h.ServeHTTP(cross, r)
	assert.Equal(t, http.StatusForbidden, cross.Code, "a session request must come from the server's own origin")
	assert.Equal(t, http.StatusNotFound, w.post("/v1/stacks/"+w.globexStack.String()+"/acknowledge-removal", nil).Code)
}
