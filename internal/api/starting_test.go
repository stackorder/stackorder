package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stackorder/stackorder/internal/version"
)

func TestStarting(t *testing.T) {
	stage := "waiting for the migration lock"
	h := Starting(Config{BaseURL: "http://stackorder.acme.test", SetupMode: true}, func() string { return stage })
	do := func(method, target string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
		return rec
	}

	rec := do(http.MethodGet, "/healthz")
	require.Equal(t, http.StatusOK, rec.Code, "liveness passes while the server starts")
	assert.Equal(t, healthBody{Status: "ok", Version: version.Version, SetupMode: true}, decodeBody[healthBody](t, rec))
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
	assert.Equal(t, "DENY", rec.Header().Get("X-Frame-Options"))
	assert.Equal(t, "same-origin", rec.Header().Get("Referrer-Policy"))
	assert.Empty(t, rec.Header().Get("Strict-Transport-Security"))

	rec = do(http.MethodHead, "/healthz")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, rec.Body.String())

	rec = do(http.MethodGet, "/readyz")
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "readiness fails until the server can serve")
	assert.Equal(t, codeUnavailable, errorOf(t, rec).Code)
	assert.Equal(t, "the server is starting: waiting for the migration lock", errorOf(t, rec).Message)
	assert.Equal(t, "5", rec.Header().Get("Retry-After"))

	stage = "migrating to version 13 (reclaim_stranded_plan_objects)"
	rec = do(http.MethodGet, "/readyz")
	assert.Equal(t, "the server is starting: "+stage, errorOf(t, rec).Message, "the reason follows the stage")

	for _, tc := range []struct{ method, target string }{
		{http.MethodGet, "/"},
		{http.MethodGet, "/metrics"},
		{http.MethodPost, "/v1/runs"},
		{http.MethodPost, "/healthz"},
		{http.MethodGet, "/setup"},
	} {
		rec := do(tc.method, tc.target)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code, tc.method+" "+tc.target)
		assert.Equal(t, codeUnavailable, errorOf(t, rec).Code, tc.method+" "+tc.target)
	}
}

func TestStartingHSTS(t *testing.T) {
	hsts := Config{BaseURL: "https://stackorder.acme.test", HSTSMaxAge: 8760 * time.Hour, HSTSIncludeSubdomains: true}
	for _, tc := range []struct {
		name string
		cfg  Config
		want string
	}{
		{"https with a max-age", hsts, "max-age=31536000; includeSubDomains"},
		{"https without a max-age", Config{BaseURL: "https://stackorder.acme.test"}, ""},
		{"http with a max-age", Config{BaseURL: "http://stackorder.acme.test", HSTSMaxAge: time.Hour}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := Starting(tc.cfg, func() string { return "waiting for the migration lock" })
			for _, target := range []string{"/healthz", "/readyz", "/"} {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
				assert.Equal(t, tc.want, rec.Header().Get("Strict-Transport-Security"), target)
			}
		})
	}
}
