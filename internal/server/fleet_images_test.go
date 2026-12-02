package server_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/fleet"
	"go.kenn.io/agentsview/internal/parser"
)

func TestClickRoutesImageToEnrolledSource(t *testing.T) {
	root := t.TempDir()
	admin, token, other := strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 32)
	env := setup(t, func(c *config.Config) {
		c.RequireAuth, c.AuthToken = true, admin
		c.AgentDirs = map[parser.AgentType][]string{parser.AgentCodex: {root}}
		c.SourceMachines = map[parser.AgentType]map[string]string{parser.AgentCodex: {root: "device"}}
	})
	ids := map[string]fleet.Identity{}
	for name, secret := range map[string]string{"old-device": token, "other": other} {
		sum := sha256.Sum256([]byte(secret))
		ids[name] = fleet.Identity{Name: "Laptop", Digest: hex.EncodeToString(sum[:])}
	}
	registry := filepath.Join(env.dataDir, "fleet-identities.json")
	writeRegistry := func() {
		data, err := json.Marshal(ids)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(registry, data, 0600))
	}
	writeRegistry()
	require.NoError(t, (fleet.Store{Dir: env.dataDir}).SetCollection("old-device", fleet.Collection{Enabled: true, Providers: []string{"codex"}}))
	require.NoError(t, env.db.SetSyncState(t.Context(), db.MachineAliasKeyPrefix+"old-device", "device"))
	env.seedSession(t, "sample", "project", 1, func(s *db.Session) {
		s.Agent, s.Machine, s.Cwd, s.FilePath = "codex", "device", "/work", new(filepath.Join(root, "sample.jsonl"))
	})
	require.NoError(t, env.db.InsertMessages(t.Context(), []db.Message{{SessionID: "sample", Role: "user", Content: "See [Image](agentsview-source-image:photo.png)"}}))
	host := httptest.NewServer(env.srv.Handler())
	defer host.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	do := func(req *http.Request) (int, []byte) {
		res, err := host.Client().Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		return res.StatusCode, body
	}
	const messages = "/api/v1/sessions/sample/messages"
	const href = messages + "/0/images/0"
	request := func(method, path, device, auth string, body io.Reader) *http.Request {
		r, err := http.NewRequestWithContext(ctx, method, host.URL+path, body)
		require.NoError(t, err)
		r.Header.Set("Authorization", "Bearer "+auth)
		if device != "" {
			r.Header.Set("X-Device-ID", device)
		}
		return r
	}
	status, body := do(request("GET", messages, "", admin, nil))
	require.Equal(t, http.StatusOK, status)
	assert.Contains(t, string(body), href)
	status, body = do(request("GET", href, "", admin, nil))
	require.Equal(t, http.StatusServiceUnavailable, status)
	assert.Contains(t, string(body), "device_offline")
	status, _ = do(request("GET", fleet.ImageRequestsPath, "old-device", other, nil))
	require.Equal(t, http.StatusUnauthorized, status)
	sub, err := host.Client().Do(request("GET", fleet.ImageRequestsPath, "old-device", token, nil))
	require.NoError(t, err)
	defer sub.Body.Close()
	require.Equal(t, http.StatusOK, sub.StatusCode)
	dec := json.NewDecoder(sub.Body)
	// Browsing, HEAD and speculative fetches cannot deposit a job for the device.
	status, _ = do(request("GET", messages, "", admin, nil))
	require.Equal(t, http.StatusOK, status)
	status, _ = do(request("HEAD", href, "", admin, nil))
	require.Equal(t, http.StatusMethodNotAllowed, status)
	prefetch := request("GET", href, "", admin, nil)
	prefetch.Header.Set("Sec-Purpose", "prefetch")
	status, _ = do(prefetch)
	require.Equal(t, http.StatusPreconditionFailed, status)

	pixels := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{1}, 1024)...)
	for _, outcome := range []string{"ok", "not_found"} {
		type clickResult struct {
			response *http.Response
			err      error
		}
		clicked := make(chan clickResult, 1)
		click := request("GET", href, "", admin, nil)
		go func() { r, e := host.Client().Do(click); clicked <- clickResult{r, e} }()
		var job fleet.ImageRequest
		require.NoError(t, dec.Decode(&job))
		require.NotEmpty(t, job.ID)
		require.Equal(t, "photo.png", job.Path)
		require.Equal(t, "/work", job.Cwd)
		send := func(device, auth string) (int, []byte) {
			r := request("POST", fleet.ImageResultPath, device, auth, bytes.NewReader(pixels))
			r.Header.Set(fleet.ImageIDHeader, job.ID)
			r.Header.Set(fleet.ImageStatusHeader, outcome)
			r.Header.Set("Content-Type", "image/png")
			return do(r)
		}
		status, _ = send("other", other)
		assert.Equal(t, http.StatusGone, status)
		status, _ = send("old-device", token)
		require.Equal(t, http.StatusNoContent, status)
		result := <-clicked
		require.NoError(t, result.err)
		r := result.response
		body, err := io.ReadAll(r.Body)
		r.Body.Close()
		require.NoError(t, err)
		assert.Equal(t, "no-store", r.Header.Get("Cache-Control"))
		if outcome == "ok" {
			assert.Equal(t, http.StatusOK, r.StatusCode)
			assert.Equal(t, "image/png", r.Header.Get("Content-Type"))
			assert.Equal(t, pixels, body)
		} else {
			assert.Equal(t, http.StatusNotFound, r.StatusCode)
			assert.Contains(t, string(body), "image_not_found")
		}
		status, _ = send("old-device", token)
		assert.Equal(t, http.StatusGone, status)
	}
	clicked := make(chan error, 1)
	inFlight := request("GET", href, "", admin, nil)
	go func() {
		response, err := host.Client().Do(inFlight)
		if err != nil {
			clicked <- err
			return
		}
		defer response.Body.Close()
		_, err = io.Copy(io.Discard, response.Body)
		assert.Equal(t, http.StatusForbidden, response.StatusCode)
		clicked <- err
	}()
	var pending fleet.ImageRequest
	require.NoError(t, dec.Decode(&pending))
	pause := request("PUT", "/api/v1/fleet/devices/old-device/collection", "", admin, strings.NewReader(`{"enabled":false,"providers":["codex"]}`))
	pause.Header.Set("Content-Type", "application/json")
	status, _ = do(pause)
	require.Equal(t, http.StatusNoContent, status)
	require.NoError(t, <-clicked)
	status, body = do(request("GET", href, "", admin, nil))
	require.Equal(t, http.StatusForbidden, status)
	assert.Contains(t, string(body), "collection_paused")
	delete(ids, "old-device")
	writeRegistry()
	status, _ = do(request("GET", href, "", admin, nil))
	assert.Equal(t, http.StatusNotFound, status)
}
