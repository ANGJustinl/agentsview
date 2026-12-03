package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/fleet"
)

func TestCodexClipboardSharing(t *testing.T) {
	temp := t.TempDir()
	for _, key := range []string{"TMPDIR", "TEMP", "TMP"} {
		t.Setenv(key, temp)
	}
	const base = "codex-clipboard-11111111-1111-4111-8111-111111111111.png"
	path := filepath.Join(temp, base)
	data := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{3}, 512)...)
	require.NoError(t, os.WriteFile(path, data, 0600))
	_, err := openSharedImage(t.Context(), config{}, path)
	require.ErrorIs(t, err, fleet.ErrImageDenied)
	enabled := config{ShareCodexClipboard: true}
	img, err := openSharedImage(t.Context(), enabled, path)
	require.NoError(t, err)
	got, err := io.ReadAll(img.Body)
	require.NoError(t, err)
	require.NoError(t, img.Body.Close())
	assert.Equal(t, data, got)
	for _, denied := range []string{filepath.Join(temp, "private.png"), filepath.Join(temp, "sub", base), filepath.Join(filepath.Dir(temp), base)} {
		_, err := openSharedImage(t.Context(), enabled, denied)
		require.ErrorIs(t, err, fleet.ErrImageDenied)
	}
}

func TestImageWorkerReturnsOnlyOriginalInsideSharedDirectory(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.png")
	pixels := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{3}, 1024)...)
	require.NoError(t, os.WriteFile(outside, pixels, 0600))
	original := filepath.Join(dir, "image.png")
	require.NoError(t, os.WriteFile(original, pixels, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "invalid.png"), []byte("plain text"), 0600))
	token := strings.Repeat("k", 32)
	for _, tc := range []struct{ id, path, status string }{
		{"present", "image.png", "ok"}, {"deleted", "missing.png", "not_found"}, {"private", outside, "denied"}, {"invalid", "invalid.png", "unavailable"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			var uploads atomic.Int32
			hub := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
				assert.Equal(t, "worker", r.Header.Get("X-Device-ID"))
				switch r.URL.Path {
				case fleet.ImageRequestsPath:
					assert.Equal(t, "GET", r.Method)
					w.Header().Set("Content-Type", "application/x-ndjson")
					_, _ = io.WriteString(w, "\n")
					_ = json.NewEncoder(w).Encode(fleet.ImageRequest{ID: tc.id, Path: tc.path, Cwd: dir})
				case fleet.ImageResultPath:
					uploads.Add(1)
					assert.Equal(t, "POST", r.Method)
					assert.Equal(t, tc.id, r.Header.Get(fleet.ImageIDHeader))
					assert.Equal(t, tc.status, r.Header.Get(fleet.ImageStatusHeader))
					data, err := io.ReadAll(r.Body)
					assert.NoError(t, err)
					if tc.status == "ok" {
						assert.Equal(t, pixels, data)
						assert.Equal(t, "image/png", r.Header.Get("Content-Type"))
					} else {
						assert.Empty(t, data)
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			}))
			defer hub.Close()
			err := listenForImages(t.Context(), hub.Client(), config{Host: hub.URL, Device: "worker", Token: token, ImageRoots: []string{dir}})
			require.NoError(t, err)
			assert.EqualValues(t, 1, uploads.Load())
		})
	}
}
