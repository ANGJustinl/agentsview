package parser

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"sync"

	"go.kenn.io/kit/atomicfile"
)

type replayParentStamp struct {
	Inode, Device      uint64
	Size, Mtime, Ctime int64
}

type replayParentRecord struct {
	replayParentStamp
	Parent string
}

type replayParentCacheKey struct{}

type replayParentCache struct {
	mu                sync.Mutex
	previous, visited map[string]replayParentRecord
}

// WithCodexReplayParentCache reuses the child's replay dependency across
// device runs. Each capture still locates the parent's currently available files.
// Call save after the last capture. An absent or unreadable cache is a cold start.
func WithCodexReplayParentCache(ctx context.Context, path string) (context.Context, func() error) {
	cache := &replayParentCache{visited: make(map[string]replayParentRecord)}
	if data, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(data, &cache.previous) != nil {
			cache.previous = nil
		}
	}
	return context.WithValue(ctx, replayParentCacheKey{}, cache), func() error {
		if ctx.Err() != nil || maps.Equal(cache.previous, cache.visited) {
			return nil
		}
		data, err := json.Marshal(cache.visited)
		if err != nil {
			return err
		}
		return atomicfile.WriteFile(path, data, atomicfile.WithPrivate())
	}
}

// Bind the decision to the same descriptor whose contents we scanned. Ctime
// detects same-size rewrites even when an application restores the mtime.
func replayParentFileStamp(file *os.File) (replayParentStamp, bool) {
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return replayParentStamp{}, false
	}
	inode, device := sourceFileIdentityForFile(file, info)
	ctime, ok := codexIndexChangeTimeForFile(file, info)
	return replayParentStamp{inode, device, info.Size(), info.ModTime().UnixNano(), ctime}, ok && inode != 0 && ctime != 0
}

func captureReplayParentID(ctx context.Context, path string) string {
	if ctx.Err() != nil {
		return ""
	}
	cache, _ := ctx.Value(replayParentCacheKey{}).(*replayParentCache)
	if cache == nil {
		id, _ := codexReplayParentIDContext(ctx, path)
		return id
	}
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	stamp, reliable := replayParentFileStamp(file)
	if reliable {
		cache.mu.Lock()
		record, ok := cache.visited[path]
		if !ok {
			record, ok = cache.previous[path]
		}
		if ok && record.replayParentStamp == stamp {
			cache.visited[path] = record
			cache.mu.Unlock()
			file.Close()
			return record.Parent
		}
		cache.mu.Unlock()
	}

	reader, err := codexRolloutLinesFromFile(file, path)
	if err != nil {
		return ""
	}
	defer reader.Close()
	id, err := scanCodexReplayParent(ctx, reader)
	if err == nil && ctx.Err() == nil && reliable {
		if after, ok := replayParentFileStamp(file); ok && stamp == after {
			cache.mu.Lock()
			cache.visited[path] = replayParentRecord{stamp, id}
			cache.mu.Unlock()
		}
	}
	return id
}
