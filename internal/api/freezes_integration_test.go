//go:build integration

package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/store"
)

type freezeWorld struct {
	*world
	scopedAcme, scopedGlobex, readOnly string
}

func newFreezeWorld(t *testing.T) *freezeWorld {
	t.Helper()
	w := &freezeWorld{world: newWorld(t)}
	ctx := t.Context()
	acme, globex := int64(1), int64(2)
	var err error
	w.scopedAcme, _, err = w.st.CreateAPIKey(ctx, store.NewAPIKey{Name: "acme-ops", CreatedBy: "admin", InstallationID: &acme})
	require.NoError(t, err)
	w.scopedGlobex, _, err = w.st.CreateAPIKey(ctx, store.NewAPIKey{Name: "globex-ops", CreatedBy: "admin", InstallationID: &globex})
	require.NoError(t, err)
	w.readOnly, _, err = w.st.CreateAPIKey(ctx, store.NewAPIKey{Name: "reader", CreatedBy: "admin", ReadOnly: true})
	require.NoError(t, err)
	return w
}

func (w *freezeWorld) send(method, target, key string, body any) *httptest.ResponseRecorder {
	w.t.Helper()
	r := newRequest(w.t, method, target, body)
	if key == "" {
		r.Header.Set("Origin", testBaseURL)
		r.AddCookie(w.session)
	} else {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	w.h.ServeHTTP(rec, r)
	return rec
}

func (w *freezeWorld) setFreeze(repo *store.Repo, reason string) store.Freeze {
	w.t.Helper()
	n := store.NewFreeze{Reason: reason, CreatedBy: "alice", At: time.Now().Add(-time.Minute)}
	if repo != nil {
		n.RepoID = &repo.ID
	}
	f, err := w.st.CreateFreeze(w.t.Context(), n)
	require.NoError(w.t, err)
	return f
}

func freezeIDs(list v1.FreezeList) []string {
	out := make([]string, len(list.Freezes))
	for i, f := range list.Freezes {
		out[i] = f.ID
	}
	return out
}

func TestListFreezesShowsWhatTheCallerSees(t *testing.T) {
	w := newFreezeWorld(t)
	server := w.setFreeze(nil, "change freeze")
	infra := w.setFreeze(&w.infra, "incident")
	globex := w.setFreeze(&w.globex, "globex incident")

	session := decodeBody[v1.FreezeList](t, w.ok("/v1/freezes", true))
	assert.Equal(t, []string{server.ID.String(), infra.ID.String()}, freezeIDs(session), "a session sees server-wide freezes and those of its accounts")
	assert.False(t, session.CanFreezeServer, "a session never freezes the server")
	assert.Nil(t, session.CanFreeze, "can_freeze needs a repository")
	assert.Equal(t, "acme/infra", session.Freezes[1].Repo)

	admin := decodeBody[v1.FreezeList](t, w.ok("/v1/freezes", false))
	assert.Equal(t, []string{server.ID.String(), infra.ID.String(), globex.ID.String()}, freezeIDs(admin))
	assert.True(t, admin.CanFreezeServer)

	scoped := decodeBody[v1.FreezeList](t, w.okRec(w.send(http.MethodGet, "/v1/freezes", w.scopedGlobex, nil)))
	assert.Equal(t, []string{server.ID.String(), globex.ID.String()}, freezeIDs(scoped))
	assert.False(t, scoped.CanFreezeServer)

	w.runs.canAdmin = true
	repo := decodeBody[v1.FreezeList](t, w.ok("/v1/freezes?repo=acme/infra", true))
	assert.Equal(t, []string{server.ID.String(), infra.ID.String()}, freezeIDs(repo))
	require.NotNil(t, repo.CanFreeze)
	assert.True(t, *repo.CanFreeze)
	assert.Equal(t, "CanAdministerRepo", w.runs.last().method)
	w.runs.canAdmin = false
	repo = decodeBody[v1.FreezeList](t, w.ok("/v1/freezes?repo=acme/modules", true))
	assert.Equal(t, []string{server.ID.String()}, freezeIDs(repo), "a repository sees its own freeze and the server-wide one")
	require.NotNil(t, repo.CanFreeze)
	assert.False(t, *repo.CanFreeze)
	readOnly := decodeBody[v1.FreezeList](t, w.okRec(w.send(http.MethodGet, "/v1/freezes?repo=acme/infra", w.readOnly, nil)))
	require.NotNil(t, readOnly.CanFreeze)
	assert.False(t, *readOnly.CanFreeze, "a read-only key cannot freeze")

	assert.Equal(t, http.StatusNotFound, w.get("/v1/freezes?repo=globex/platform", true).Code, "a repository of another account looks absent")
	assert.Equal(t, http.StatusNotFound, w.get("/v1/freezes?repo=acme/none", false).Code)

	_, err := w.st.LiftFreeze(t.Context(), infra.ID, "carol", time.Now())
	require.NoError(t, err)
	assert.Equal(t, []string{server.ID.String()}, freezeIDs(decodeBody[v1.FreezeList](t, w.ok("/v1/freezes", true))), "a lifted freeze is not listed")
}

func TestSetFreezeAuthorization(t *testing.T) {
	w := newFreezeWorld(t)
	body := func(repo string) v1.CreateFreezeRequest {
		return v1.CreateFreezeRequest{Repo: repo, Reason: "incident"}
	}
	cases := []struct {
		name   string
		key    string
		admin  bool
		repo   string
		status int
	}{
		{"a session cannot freeze the server", "", true, "", http.StatusForbidden},
		{"an installation-scoped key cannot freeze the server", "scoped-acme", false, "", http.StatusForbidden},
		{"a read-only key cannot freeze", "read-only", false, "acme/infra", http.StatusForbidden},
		{"a session without admin permission cannot freeze a repository", "", false, "acme/infra", http.StatusForbidden},
		{"a session cannot freeze a repository of another account", "", true, "globex/platform", http.StatusNotFound},
		{"a key of another installation cannot freeze a repository", "scoped-globex", false, "acme/infra", http.StatusNotFound},
		{"an administrator key freezes the server", "admin", false, "", http.StatusCreated},
		{"a session with admin permission freezes a repository", "", true, "acme/infra", http.StatusCreated},
		{"a key of the installation freezes a repository", "scoped-acme", false, "acme/infra", http.StatusCreated},
	}
	keys := map[string]string{"admin": w.key, "scoped-acme": w.scopedAcme, "scoped-globex": w.scopedGlobex, "read-only": w.readOnly}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w.runs.canAdmin = tc.admin
			before := w.runs.count()
			rec := w.send(http.MethodPost, "/v1/freezes", keys[tc.key], body(tc.repo))
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			if tc.status != http.StatusCreated {
				for _, c := range w.runs.calls[before:] {
					assert.NotEqual(t, "SetFreeze", c.method, "a refused request sets no freeze")
				}
				return
			}
			call := w.runs.last()
			assert.Equal(t, "SetFreeze", call.method)
			assert.Equal(t, tc.repo, call.repo)
			got := decodeBody[v1.Freeze](t, rec)
			assert.Equal(t, "incident", got.Reason)
		})
	}

	r := newRequest(t, http.MethodPost, "/v1/freezes", body("acme/infra"))
	r.Header.Set("Origin", "https://evil.example")
	r.AddCookie(w.session)
	rec := httptest.NewRecorder()
	w.h.ServeHTTP(rec, r)
	assert.Equal(t, http.StatusForbidden, rec.Code, "a session request must be same-origin")
	assert.Equal(t, http.StatusBadRequest, w.send(http.MethodPost, "/v1/freezes", w.key, nil).Code, "a body is required")
}

func TestLiftFreezeAuthorization(t *testing.T) {
	w := newFreezeWorld(t)
	server := w.setFreeze(nil, "change freeze")
	infra := w.setFreeze(&w.infra, "incident")
	globex := w.setFreeze(&w.globex, "globex incident")
	path := func(f store.Freeze) string { return "/v1/freezes/" + f.ID.String() }

	w.runs.canAdmin = true
	assert.Equal(t, http.StatusForbidden, w.send(http.MethodDelete, path(server), "", nil).Code, "a session cannot lift a server-wide freeze")
	assert.Equal(t, http.StatusForbidden, w.send(http.MethodDelete, path(server), w.scopedAcme, nil).Code)
	assert.Equal(t, http.StatusNotFound, w.send(http.MethodDelete, path(globex), "", nil).Code, "a freeze of another account looks absent")
	assert.Equal(t, http.StatusNotFound, w.send(http.MethodDelete, path(globex), w.scopedAcme, nil).Code)
	assert.Equal(t, http.StatusForbidden, w.send(http.MethodDelete, path(infra), w.readOnly, nil).Code)
	assert.Equal(t, http.StatusNotFound, w.send(http.MethodDelete, "/v1/freezes/not-a-uuid", w.key, nil).Code)
	w.runs.canAdmin = false
	assert.Equal(t, http.StatusForbidden, w.send(http.MethodDelete, path(infra), "", nil).Code, "lifting needs admin permission too")

	w.runs.canAdmin = true
	rec := w.okRec(w.send(http.MethodDelete, path(infra), "", nil))
	assert.Equal(t, infra.ID.String(), decodeBody[v1.Freeze](t, rec).ID)
	assert.Equal(t, runsCall{method: "LiftFreeze", actor: "octocat", name: infra.ID.String()}, w.runs.last())
	w.okRec(w.send(http.MethodDelete, path(server), w.key, nil))
	assert.Equal(t, "apikey:ci", w.runs.last().actor)

	_, err := w.st.LiftFreeze(t.Context(), globex.ID, "carol", time.Now())
	require.NoError(t, err)
	before := w.runs.count()
	assert.Equal(t, http.StatusNotFound, w.send(http.MethodDelete, path(globex), w.key, nil).Code, "a lifted freeze is gone")
	assert.Equal(t, before, w.runs.count())
}
