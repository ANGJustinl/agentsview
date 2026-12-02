package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	avconfig "go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/fleet"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/remotesync"
)

func TestManagedCollectionStopsOnHubPauseDuringUpload(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	root := filepath.Join(dir, "sources", "codex-cloud")
	require.NoError(t, os.MkdirAll(root, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "thread.jsonl.zstd"), []byte("local transcript"), 0600))
	old := httpClient
	t.Cleanup(func() { httpClient = old })

	synctest.Test(t, func(t *testing.T) {
		device := config{Host: "https://example.invalid", Device: "test", Token: strings.Repeat("x", 40)}
		allowed := fleet.Policy{Revision: "enabled", Providers: []string{"codex-cloud"}}
		paused := fleet.Policy{Revision: "paused", Providers: []string{}}
		var reports []fleet.Report
		var canceled error
		uploadStarted := make(chan struct{})
		httpClient = &http.Client{Transport: fixtureTransport(func(req *http.Request) (*http.Response, error) {
			defer req.Body.Close()
			switch req.URL.Path {
			case fleet.CollectionPath:
				assert.Equal(t, "enabled", req.Header.Get(fleet.CollectionRevisionHeader))
				close(uploadStarted)
				<-req.Context().Done()
				canceled = req.Context().Err()
				return nil, canceled
			case "/api/v1/fleet/checkin":
				var event fleet.Report
				if err := json.NewDecoder(req.Body).Decode(&event); err != nil {
					return nil, err
				}
				reports = append(reports, event)
				if len(reports) == 2 && event.Sync == "syncing" {
					// Only the running worker's check-in sees the pause.
					<-uploadStarted
				}
				current := &paused
				if len(reports) == 1 {
					current = &allowed
				}
				data, err := json.Marshal(assignment{Policy: current})
				if err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
			default:
				return nil, errors.New("unexpected Hub request")
			}
		})}

		require.NoError(t, runCollection(t.Context(), device, dir, allowed, fleet.Report{Version: "v1.0.0", Collector: true}))
		require.ErrorIs(t, canceled, context.Canceled)
		require.Len(t, reports, 3)
		assert.Equal(t, "syncing", reports[1].Sync)
		assert.Equal(t, "enabled", reports[1].Applied)
		assert.Equal(t, "paused", reports[2].Sync)
		assert.Equal(t, "paused", reports[2].Applied)
		receipts, err := filepath.Glob(filepath.Join(dir, "collection", "*", "*.json"))
		require.NoError(t, err)
		assert.Empty(t, receipts)
	})
}

func TestManagedCollectionCommitsCheckpointOnlyAfterAck(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "thread.jsonl.zstd")
	require.NoError(t, os.WriteFile(file, []byte("first"), 0600))
	receipt := filepath.Join(t.TempDir(), "receipt.json")
	cfg := avconfig.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentCodexCloud: {root}}}
	device := config{Host: "https://example.invalid", Device: "test", Token: strings.Repeat("x", 40)}
	old := httpClient
	t.Cleanup(func() { httpClient = old })
	responseCode := http.StatusForbidden
	transfers := 0
	httpClient = &http.Client{Transport: fixtureTransport(func(req *http.Request) (*http.Response, error) {
		transfers++
		defer req.Body.Close()
		assert.Equal(t, fleet.CollectionPath, req.URL.Path)
		assert.Equal(t, "codex-cloud", req.Header.Get(fleet.CollectionProviderHeader))
		assert.Equal(t, "revision", req.Header.Get(fleet.CollectionRevisionHeader))
		reader := &http.Request{Header: req.Header, Body: req.Body}
		parts, err := reader.MultipartReader()
		if err != nil {
			return nil, err
		}
		meta, err := parts.NextPart()
		if err != nil {
			return nil, err
		}
		var batch remotesync.FleetBatch
		if err := json.NewDecoder(meta).Decode(&batch); err != nil {
			return nil, err
		}
		if !assert.Len(t, batch.Expected, 1) {
			return nil, errors.New("unexpected capture scope")
		}
		assert.True(t, strings.HasSuffix(batch.Expected[0], "/thread.jsonl.zstd"))
		return &http.Response{StatusCode: responseCode, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
	})}
	run := func() error {
		return collectProvider(t.Context(), device, cfg, fleet.Policy{Revision: "revision"}, parser.AgentCodexCloud, receipt)
	}
	require.ErrorIs(t, run(), errPolicyChanged)
	require.NoFileExists(t, receipt)
	responseCode = http.StatusNoContent
	require.NoError(t, run())
	require.FileExists(t, receipt)
	require.NoError(t, run())
	assert.Equal(t, 2, transfers)
	require.NoError(t, os.WriteFile(file, []byte("changed during pause"), 0600))
	stamp := time.Now().Add(time.Second)
	require.NoError(t, os.Chtimes(file, stamp, stamp))
	require.NoError(t, run())
	assert.Equal(t, 3, transfers)
}

func TestManagedCollectionReportsRemovalOnlyFromRecordedDirectory(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.Mkdir(project, 0700))
	file := filepath.Join(project, "session.jsonl")
	require.NoError(t, os.WriteFile(file, []byte("{}\n"), 0600))
	receipt := filepath.Join(t.TempDir(), "receipt.json")
	cfg := avconfig.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}}
	device := config{Host: "https://example.invalid", Device: "test", Token: strings.Repeat("x", 40)}
	var uploads []remotesync.FleetBatch
	old := httpClient
	t.Cleanup(func() { httpClient = old })
	httpClient = &http.Client{Transport: fixtureTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		parts, err := req.MultipartReader()
		if err != nil {
			return nil, err
		}
		part, err := parts.NextPart()
		if err != nil {
			return nil, err
		}
		var batch remotesync.FleetBatch
		if err := json.NewDecoder(part).Decode(&batch); err != nil {
			return nil, err
		}
		uploads = append(uploads, batch)
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})}
	run := func() {
		require.NoError(t, collectProvider(t.Context(), device, cfg, fleet.Policy{UploadEmbeddedImages: true}, parser.AgentClaude, receipt))
	}
	run()
	require.Len(t, uploads, 1)
	require.Len(t, uploads[0].Expected, 1)

	temporarilyUnavailable := filepath.Join(t.TempDir(), "project")
	require.NoError(t, os.Rename(project, temporarilyUnavailable))
	require.NoError(t, os.Mkdir(project, 0700))
	run()
	require.Len(t, uploads, 1, "replacement directory cannot remove the old source")

	require.NoError(t, os.Remove(project))
	require.NoError(t, os.Rename(temporarilyUnavailable, project))
	require.NoError(t, os.Remove(file))
	run()
	require.Len(t, uploads, 2)
	assert.Equal(t, []string{file}, uploads[1].Removed)
	assert.Empty(t, uploads[1].Expected)
}

func TestManagedCollectionRepullSealsOnlyStableDiscovery(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.Mkdir(project, 0700))
	source := filepath.Join(project, "session.jsonl")
	require.NoError(t, os.WriteFile(source, []byte("{}\n"), 0600))
	receipt := filepath.Join(t.TempDir(), "receipt.json")
	cfg := avconfig.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}}
	device := config{Host: "https://example.invalid", Device: "test", Token: strings.Repeat("x", 40)}
	policy := fleet.Policy{Revision: "candidate-one", Repull: true, Resumable: true, UploadEmbeddedImages: true}
	var uploads []remotesync.FleetBatch
	old := httpClient
	t.Cleanup(func() { httpClient = old })
	httpClient = &http.Client{Transport: fixtureTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		parts, err := req.MultipartReader()
		if err != nil {
			return nil, err
		}
		part, err := parts.NextPart()
		if err != nil {
			return nil, err
		}
		var batch remotesync.FleetBatch
		if err := json.NewDecoder(part).Decode(&batch); err != nil {
			return nil, err
		}
		uploads = append(uploads, batch)
		if len(uploads) == 1 {
			// Simulate an active session gaining a record while this
			// upload was in flight.
			if err := os.WriteFile(source, []byte("{}\n{}\n"), 0600); err != nil {
				return nil, err
			}
		}
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})}
	run := func() error {
		return collectProvider(t.Context(), device, cfg, policy, parser.AgentClaude, receipt)
	}
	require.NoError(t, run())
	require.Len(t, uploads, 2)
	assert.Nil(t, uploads[0].Inventory)
	require.NotNil(t, uploads[1].Inventory)
	require.Len(t, uploads[1].Inventory.Files, 1)
	assert.EqualValues(t, 3, uploads[1].Inventory.Files[0].Size)
	require.NoError(t, run())
	require.Len(t, uploads, 4)
	require.NotNil(t, uploads[3].Inventory)
	require.Len(t, uploads[3].Inventory.Files, 1)
	assert.Equal(t, source, uploads[3].Inventory.Files[0].Path)
	assert.EqualValues(t, 6, uploads[3].Inventory.Files[0].Size)
	assert.Empty(t, uploads[3].Removed)
}
