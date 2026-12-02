package server

import (
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPersonalPageMatrix(t *testing.T) {
	samples := map[string][]string{
		"sessions":     {"/sessions", "/sessions/codex/abc"},
		"desk":         {"/desk", "/desk?session=abc"},
		"usage":        {"/usage", "/token-usage", "/api/v1/usage/summary"},
		"activity":     {"/activity", "/api/v1/activity/report"},
		"recall":       {"/recall", "/api/v1/recall/entries", "/api/v1/insights"},
		"quality":      {"/quality", "/api/v1/analytics/signals", "/api/v1/analytics/signal-sessions"},
		"pinned":       {"/pinned", "/api/v1/pins", "/api/v1/sessions/abc/pins", "/api/v1/sessions/abc/messages/7/pin", "/api/v1/sessions/abc/pin-references/ref"},
		"friction":     {"/friction", "/api/v1/friction/digests"},
		"trash":        {"/trash", "/api/v1/trash", "/api/v1/sessions/abc/permanent", "/api/v1/sessions/abc/restore"},
		"recent-edits": {"/recent-edits", "/api/v1/recent-edits"},
		"data":         {"/data", "/api/v1/data/project-rules"},
	}
	require.Len(t, samples, len(businessPages))
	for _, page := range businessPages {
		t.Run(page, func(t *testing.T) {
			require.NotEmpty(t, samples[page])
			srv := &Server{}
			for _, name := range businessPages {
				if name != page {
					srv.cfg.PersonalPages = append(srv.cfg.PersonalPages, name)
				}
			}
			gate := srv.personalGate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
			for _, path := range samples[page] {
				w := httptest.NewRecorder()
				gate.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
				require.Equal(t, 404, w.Code, path)
			}
			for _, path := range []string{"/settings", "/api/v1/personal/settings", "/api/v1/sessions/abc/messages"} {
				w := httptest.NewRecorder()
				gate.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
				require.Equal(t, 204, w.Code, path)
			}
		})
	}
}
