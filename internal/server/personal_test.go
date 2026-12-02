package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPersonalGateHidesLinksBeforeReads(t *testing.T) {
	s := &Server{}
	s.cfg.PersonalPages = []string{"desk"}
	for _, example := range []struct {
		path    string
		allowed bool
	}{{"/usage", false}, {"/token-usage", false}, {"/sessions/codex/example", false}, {"/desk", true}, {"/api/v1/usage/summary", false}, {"/api/v1/sessions/example/messages", true}, {"/settings", true}} {
		called := false
		handler := s.personalGate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true; w.WriteHeader(204) }))
		writer := httptest.NewRecorder()
		handler.ServeHTTP(writer, httptest.NewRequest("GET", example.path, nil))
		require.Equal(t, example.allowed, called, example.path)
		if !example.allowed {
			require.Equal(t, 404, writer.Code)
		}
	}
}
