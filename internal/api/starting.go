package api

import (
	"encoding/json"
	"net/http"
	"net/url"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/version"
)

// Starting returns the handler a server answers with while it starts, before
// the handler New returns can serve: between binding its listener and
// finishing its migrations and set-up. GET /healthz answers 200 as the full
// handler does, so liveness checks pass while migrations run. GET /readyz
// answers 503 unavailable with "the server is starting: " and stage(), such
// as "waiting for the migration lock", and every other request answers 503
// unavailable. Every response carries the security headers New's handler
// sends, Strict-Transport-Security included as cfg configures it.
func Starting(cfg Config, stage func() string) http.Handler {
	hsts := ""
	if base, err := url.Parse(cfg.BaseURL); err == nil && base.Scheme == "https" {
		hsts = hstsHeader(cfg)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w.Header(), hsts)
		get := r.Method == http.MethodGet || r.Method == http.MethodHead
		switch {
		case get && r.URL.Path == "/healthz":
			writeStarting(w, r, http.StatusOK, healthBody{Status: "ok", Version: version.Version, SetupMode: cfg.SetupMode})
		case get && r.URL.Path == "/readyz":
			writeStarting(w, r, http.StatusServiceUnavailable, v1.Error{Code: codeUnavailable, Message: "the server is starting: " + stage()})
		default:
			writeStarting(w, r, http.StatusServiceUnavailable, v1.Error{Code: codeUnavailable, Message: "the server is starting; try again shortly"})
		}
	})
}

func writeStarting(w http.ResponseWriter, r *http.Request, status int, v any) {
	data, _ := json.Marshal(v)
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	if status == http.StatusServiceUnavailable {
		h.Set("Retry-After", "5")
	}
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(append(data, '\n'))
	}
}
