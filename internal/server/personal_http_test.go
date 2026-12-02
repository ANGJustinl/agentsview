package server_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/server"
)

func TestPersonalFleetAndPolicyHTTP(t *testing.T) {
	admin := strings.Repeat("h", 48)
	device := strings.Repeat("w", 48)
	env := setup(t, func(c *config.Config) { c.RequireAuth = true; c.AuthToken = admin })
	sum := sha256.Sum256([]byte(device))
	identities := map[string]any{
		"pc":    map[string]string{"name": "Laptop", "token_sha256": hex.EncodeToString(sum[:])},
		"other": map[string]string{"name": "Laptop"},
	}
	data, err := json.Marshal(identities)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(env.dataDir, "fleet-identities.json"), data, 0600))
	require.NoError(t, env.db.SetSyncState(t.Context(), db.MachineAliasKeyPrefix+"pc", "desktop"))
	require.NoError(t, env.db.SetSyncState(t.Context(), db.MachineAliasKeyPrefix+"former", "desktop"))
	env.seedSession(t, "current", "alpha", 4, func(s *db.Session) { s.Machine = "desktop" })
	env.seedSession(t, "historical", "alpha", 4, func(s *db.Session) { s.Machine = "former" })
	call := func(method, path, body, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:0"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Device-ID", "pc")
		w := httptest.NewRecorder()
		env.handler.ServeHTTP(w, req)
		return w
	}
	require.Equal(t, 401, call("GET", "/api/v1/fleet/devices", "", device).Code)
	require.Equal(t, 401, call("POST", "/api/v1/fleet/checkin", "{}", admin).Code)
	policy := call("PUT", "/api/v1/personal/settings", `{"pages":["desk"],"providers":[]}`, admin)
	require.Equal(t, 200, policy.Code, policy.Body.String())
	require.Equal(t, 404, call("GET", "/sessions/codex/example", "", "").Code)
	require.Equal(t, 404, call("GET", "/api/v1/usage/summary", "", admin).Code)
	require.Equal(t, 200, call("POST", "/api/v1/fleet/batches", `{"id":"b1","devices":["pc"],"version":"v1.2.0"}`, admin).Code)
	check := call("POST", "/api/v1/fleet/checkin", `{"version":"v1.0.0","sync_status":"idle","uptime_seconds":11}`, device)
	require.Equal(t, 200, check.Code, check.Body.String())
	require.Contains(t, check.Body.String(), `"codex_enabled":false`)
	require.Contains(t, check.Body.String(), `"batch_id":"b1"`)
	devices := call("GET", "/api/v1/fleet/devices", "", admin)
	require.Equal(t, 200, devices.Code)
	require.NotContains(t, devices.Body.String(), device)
	assert.Equal(t, "no-store", devices.Header().Get("Cache-Control"))
	result := decode[struct {
		Devices []struct {
			ID         string   `json:"id"`
			Name       string   `json:"name"`
			MachineIDs []string `json:"machine_ids"`
			LastSeen   string   `json:"last_seen_at"`
			Sync       string   `json:"sync_status"`
		} `json:"devices"`
	}](t, devices)
	require.Len(t, result.Devices, 2)
	other, pc := result.Devices[0], result.Devices[1]
	assert.Equal(t, "other", other.ID)
	assert.Equal(t, []string{"other"}, other.MachineIDs)
	assert.Equal(t, "never_reported", other.Sync)
	assert.Equal(t, "pc", pc.ID)
	assert.Equal(t, "Laptop", pc.Name)
	assert.Equal(t, []string{"desktop", "former", "pc"}, pc.MachineIDs)
	assert.Equal(t, "idle", pc.Sync)
	assert.NotEqual(t, other.LastSeen, pc.LastSeen)
	require.Equal(t, http.StatusNoContent, call("POST", "/api/v1/fleet/report-requests", `{"devices":["pc"]}`, admin).Code)
}

func TestDeskFacetsHTTP(t *testing.T) {
	env := setup(t, func(c *config.Config) { c.PersonalPages = []string{"desk"} })
	const path = "/api/v1/personal/desk/facets"
	// seedSession gives every session the same end time; agent and project
	// facets report it as last_active_at, machine facets do not.
	const seeded = "2025-01-15T11:00:00Z"
	seed := func(id, agent, machine, project string) {
		env.seedSession(t, id, project, 4, func(s *db.Session) { s.Agent, s.Machine = agent, machine })
	}
	seed("a", "claude", "desktop", "alpha")
	seed("b", "codex", "desktop", "alpha")
	seed("c", "claude", "laptop", "alpha")
	seed("d", "claude", "desktop", "beta")
	require.NoError(t, env.db.SetSyncState(t.Context(), db.MachineLabelKeyPrefix+"desktop", "Work, Linux"))
	require.NoError(t, env.db.SetSyncState(t.Context(), db.MachineAliasKeyPrefix+"old-desktop", "desktop"))
	for _, machine := range []string{"desktop", "old-desktop", "Work, Linux"} {
		res := env.get(t, path+"?agent=claude&project=alpha&machine="+url.QueryEscape(machine))
		assertStatus(t, res, http.StatusOK)
		assert.JSONEq(t, `{"agents":[{"name":"claude","session_count":1,"last_active_at":"`+seeded+`"},
				{"name":"codex","session_count":1,"last_active_at":"`+seeded+`"}],
			"machines":[{"name":"desktop","session_count":1},{"name":"laptop","session_count":1}],
			"projects":[{"name":"alpha","session_count":1,"last_active_at":"`+seeded+`"},
				{"name":"beta","session_count":1,"last_active_at":"`+seeded+`"}]}`, res.Body.String())
	}
	res := env.get(t, path+"?project=empty")
	assertStatus(t, res, http.StatusOK)
	assert.JSONEq(t, `{"agents":[],"machines":[],
		"projects":[{"name":"alpha","session_count":3,"last_active_at":"`+seeded+`"},
			{"name":"beta","session_count":1,"last_active_at":"`+seeded+`"}]}`, res.Body.String())

	require.NoError(t, env.db.SetSyncState(t.Context(), db.MachineLabelKeyPrefix+"laptop", "Work, Linux"))
	for _, machine := range []string{"Work, Linux", "unknown"} {
		res := env.get(t, path+"?machine="+url.QueryEscape(machine))
		assertStatus(t, res, http.StatusBadRequest)
		assert.Equal(t, "invalid_machine_filter", decode[map[string]string](t, res)["code"])
	}
}

func TestDeskFacetsPersonalRegistration(t *testing.T) {
	const path = "/api/v1/personal/desk/facets"
	for _, tc := range []struct {
		name       string
		cfg        setupOption
		registered bool
		status     int
	}{
		// Unconfigured instances allow every page, /desk included, so the counts follow.
		{"unconfigured", func(*config.Config) {}, true, http.StatusOK},
		{"personal default pages", func(c *config.Config) { c.PersonalProviders = []string{} }, true, http.StatusOK},
		{"desk disabled", func(c *config.Config) { c.PersonalPages = []string{"sessions"} }, true, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := setup(t, tc.cfg)
			spec := decode[struct {
				Paths map[string]json.RawMessage `json:"paths"`
			}](t, env.get(t, "/api/openapi.json"))
			_, registered := spec.Paths[path]
			assert.Equal(t, tc.registered, registered)
			assertStatus(t, env.get(t, path), tc.status)
		})
	}
}

func TestPersonalPageSaveComparesDisabledProvidersAsSet(t *testing.T) {
	var restarts []config.Config
	env := setupWithServerOpts(t, []server.Option{
		server.WithDaemonRestart(func(_ context.Context, cfg config.Config) error {
			restarts = append(restarts, cfg)
			return nil
		}),
	}, func(c *config.Config) {
		c.PersonalPages = []string{"desk", "sessions"}
		c.DisabledAgents = []parser.AgentType{parser.AgentCodex, parser.AgentClaude}
	})
	const path = "/api/v1/personal/settings"
	type policy struct {
		Pages     []string `json:"pages"`
		Providers []string `json:"providers"`
	}
	p := decode[policy](t, env.get(t, path))
	save := func() {
		body, err := json.Marshal(p)
		require.NoError(t, err)
		assertStatus(t, env.put(t, path, string(body)), http.StatusOK)
	}
	p.Pages = []string{"desk"}
	save()
	assert.Equal(t, []string{"desk"}, decode[policy](t, env.get(t, path)).Pages)
	assert.Empty(t, restarts)

	// Enable Codex and disable Cowork, keeping the number of disabled providers equal.
	p.Providers = slices.DeleteFunc(p.Providers, func(id string) bool { return id == "cowork" })
	p.Providers = append(p.Providers, "codex")
	save()
	require.Len(t, restarts, 1)
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentClaude, parser.AgentCowork}, restarts[0].DisabledAgents)
	p.Pages = []string{"desk", "usage"}
	save()
	require.Len(t, restarts, 2)
	assert.True(t, restarts[1].PageEnabled("usage"))
}
