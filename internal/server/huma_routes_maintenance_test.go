package server_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/server"
)

func TestRemoteArchiveMaintenanceSurvivesRequestAndDeduplicates(t *testing.T) {
	const token = "test-hub-administrator"
	const id = "eae6da25-fbfd-47b8-8f89-5d9d17ec38c4"
	backupStats := filepath.Join(t.TempDir(), "backup-stats.json")
	require.NoError(t, os.WriteFile(backupStats, []byte(`{"bytes":4242,"measured_at":"2026-12-03T01:02:03Z"}`), 0o600))
	t.Setenv("AGENTSVIEW_MAINTENANCE_BACKUP_STATS", backupStats)
	running, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	te := setupWithServerOpts(t, []server.Option{
		server.WithDataDir(t.TempDir()),
		server.WithLocalCompactRunner(func(ctx context.Context, opts db.CompactOptions) (db.CompactResult, error) {
			calls.Add(1)
			opts.Progress(db.CompactProgress{Phase: "paused"})
			opts.Progress(db.CompactProgress{Phase: "building", Bytes: 10, TotalBytes: 30})
			close(running)
			select {
			case <-ctx.Done():
				return db.CompactResult{}, ctx.Err()
			case <-release:
			}
			opts.Progress(db.CompactProgress{Phase: "resumed"})
			return db.CompactResult{ReclaimedBytes: 99}, nil
		}),
	}, func(c *config.Config) {
		c.RequireAuth, c.AuthToken = true, token
		c.PersonalPages = []string{"sessions"}
	})
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- te.srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		require.NoError(t, te.srv.Shutdown(ctx))
		require.ErrorIs(t, <-done, http.ErrServerClosed)
	})
	base := "http://" + ln.Addr().String() + "/api/v1/data/maintenance"
	request := func(method, path, key, body string) (int, map[string]any) {
		req, err := http.NewRequestWithContext(t.Context(), method, base+path, strings.NewReader(body))
		require.NoError(t, err)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		var result map[string]any
		if res.StatusCode != http.StatusUnauthorized {
			require.NoError(t, json.NewDecoder(res.Body).Decode(&result))
		}
		return res.StatusCode, result
	}
	body := `{"request_id":"` + id + `"}`
	status, _ := request(http.MethodPost, "/compact", "", body)
	require.Equal(t, http.StatusUnauthorized, status)
	status, _ = request(http.MethodPost, "/compact", "test-device-token", body)
	require.Equal(t, http.StatusUnauthorized, status)
	status, overview := request(http.MethodGet, "", token, "")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, true, overview["can_start"])
	status, overview = request(http.MethodGet, "?scan=true", token, "")
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, map[string]any{"backup_bytes": float64(4242), "backup_measured_at": "2026-12-03T01:02:03Z"},
		map[string]any{
			"backup_bytes":       overview["directories"].(map[string]any)["backup_bytes"],
			"backup_measured_at": overview["directories"].(map[string]any)["backup_measured_at"],
		})
	status, _ = request(http.MethodPost, "/compact", token, body)
	require.Equal(t, http.StatusAccepted, status)
	<-running
	status, job := request(http.MethodGet, "/jobs/"+id, token, "")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "building", job["phase"])
	require.Equal(t, true, job["writes_paused"])
	status, job = request(http.MethodPost, "/compact", token, body)
	require.Equal(t, http.StatusAccepted, status)
	require.Equal(t, id, job["id"])
	status, _ = request(http.MethodPost, "/compact", token, `{"request_id":"bcef1964-8719-41f6-9773-dcdd34c600ec"}`)
	require.Equal(t, http.StatusConflict, status)
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for job["status"] != "succeeded" && time.Now().Before(deadline) {
		_, job = request(http.MethodGet, "/jobs/"+id, token, "")
		if job["status"] != "succeeded" {
			time.Sleep(time.Second)
		}
	}
	require.Equal(t, "succeeded", job["status"])
	assert.Equal(t, false, job["writes_paused"])
	assert.Equal(t, float64(99), job["reclaimed_bytes"])
	status, _ = request(http.MethodPost, "/compact", token, body)
	require.Equal(t, http.StatusAccepted, status)
	assert.EqualValues(t, 1, calls.Load())
}
