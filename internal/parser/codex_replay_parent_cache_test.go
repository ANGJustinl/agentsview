package parser

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCaptureReplayParentCacheFindsLateParent(t *testing.T) {
	const childID = "22222222-2222-4222-8222-222222222222"
	const parentID = "11111111-1111-4111-8111-111111111111"
	root := filepath.Join(t.TempDir(), "sessions")
	cache := filepath.Join(t.TempDir(), "parents.json")
	header := `{"type":"session_meta","payload":{"id":"` + childID + `"}}` + "\n"
	childPath := canonicalRawCaptureTestPath(t, writeCodexProviderSessionContent(t, root, childID, header))
	plan := func(wantParent string) []string {
		ctx, save := WithCodexReplayParentCache(t.Context(), cache)
		provider, ok := NewProvider(AgentCodex, ProviderConfig{Roots: []string{root}})
		require.True(t, ok)
		source := requireCodexProviderSource(t, provider, childID)
		got, supported, err := ResolveRawCapturePlan(ctx, provider, source)
		require.NoError(t, err)
		require.True(t, supported)
		file, err := os.Open(childPath)
		require.NoError(t, err)
		_, reliable := replayParentFileStamp(file)
		require.NoError(t, file.Close())
		if reliable {
			c := ctx.Value(replayParentCacheKey{}).(*replayParentCache)
			require.Contains(t, c.visited, childPath)
			assert.Equal(t, wantParent, c.visited[childPath].Parent)
		}
		require.NoError(t, save())
		var paths []string
		for _, e := range got.Entries {
			paths = append(paths, e.LocalPath)
		}
		return paths
	}
	assert.Equal(t, []string{childPath}, plan(""))
	line := `{"type":"session_meta","payload":{"id":"` + childID + `","forked_from_id":"` + parentID + `"}}` + "\n"
	f, err := os.OpenFile(childPath, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString(line)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	assert.Equal(t, []string{childPath}, plan(parentID))
	parentPath := canonicalRawCaptureTestPath(t, writeCodexProviderSession(t, root, parentID, "late parent"))
	assert.ElementsMatch(t, []string{childPath, parentPath}, plan(parentID))
	require.NoError(t, os.Remove(parentPath))
	assert.Equal(t, []string{childPath}, plan(parentID))
}

func TestCaptureReplayParentCacheSameStatRewrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "child.jsonl")
	cache := filepath.Join(dir, "cache.json")
	data := func(id string) []byte {
		return []byte(`{"type":"session_meta","payload":{"id":"child","forked_from_id":"` + id + `"}}` + "\n")
	}
	stamp := time.Unix(1700000000, 0)
	write := func(path, id string) {
		require.NoError(t, os.WriteFile(path, data(id), 0o600))
		require.NoError(t, os.Chtimes(path, stamp, stamp))
	}
	check := func(id string) {
		ctx, save := WithCodexReplayParentCache(t.Context(), cache)
		require.Equal(t, id, captureReplayParentID(ctx, path))
		require.NoError(t, save())
	}
	write(path, "first")
	check("first")
	write(path, "other")
	check("other")
	replacement := filepath.Join(dir, "new.jsonl")
	write(replacement, "third")
	require.NoError(t, os.Rename(replacement, path))
	check("third")
	ctx, _ := WithCodexReplayParentCache(t.Context(), cache)
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	assert.Empty(t, captureReplayParentID(ctx, path))
}

func TestCaptureReplayParentCacheSkipsFailedScans(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "cache.json")
	file := filepath.Join(t.TempDir(), "bad.jsonl.zst")
	require.NoError(t, os.WriteFile(file, []byte("invalid compressed data"), 0o600))
	ctx, save := WithCodexReplayParentCache(t.Context(), cache)
	assert.Empty(t, captureReplayParentID(ctx, file))
	assert.Empty(t, ctx.Value(replayParentCacheKey{}).(*replayParentCache).visited)
	require.NoError(t, save())
}
