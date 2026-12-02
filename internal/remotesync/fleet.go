package remotesync

import (
	"archive/tar"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawcapture"
)

var fleetProviders = sync.OnceValue(func() map[parser.AgentType]bool {
	supported := make(map[parser.AgentType]bool)
	modes := parser.ProviderMigrationModes()
	for _, factory := range parser.ProviderFactories() {
		def := factory.Definition()
		supported[def.Type] = !def.RemoteSyncExcluded && (factory.Capabilities().RawCapture.Support == parser.CapabilitySupported ||
			!def.RemoteHostSyncBlocked() && def.FileBased && modes[def.Type] == parser.ProviderMigrationProviderAuthoritative)
	}
	return supported
})

func FleetProvider(agent parser.AgentType) bool { return fleetProviders()[agent] }

type FleetExport struct {
	Targets     TargetSet
	Files       []ManifestEntry
	raw         bool
	sqlite      bool
	sqliteFiles map[string]bool
	roots       map[string]fs.FileInfo
}

// PlanFleetExport applies selection before opening directories or constructing
// providers. It uses the provider's narrow capture plan where available.
func PlanFleetExport(ctx context.Context, cfg config.Config, agent parser.AgentType) (FleetExport, error) {
	var export FleetExport
	factory, ok := parser.ProviderFactoryByType(agent)
	if !ok || cfg.AgentDisabled(agent) || !FleetProvider(agent) {
		return export, ErrTargetNotAllowed
	}
	roots := slices.DeleteFunc(cfg.ResolveDirs(agent), func(p string) bool {
		return !filepath.IsAbs(p) || !isLocalRemoteSyncSource(cfg, agent, p)
	})
	export.roots = make(map[string]fs.FileInfo, len(roots))
	present := roots[:0]
	for _, path := range roots {
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return export, err
		}
		export.roots[path] = info
		present = append(present, path)
	}
	roots = present
	cfg.AgentDirs = cloneAgentDirsWith(cfg.AgentDirs, agent, roots)
	caps := factory.Capabilities().RawCapture
	if caps.Support != parser.CapabilitySupported {
		targets, err := resolveTargets(ctx, cfg, agent)
		if err != nil {
			return export, err
		}
		export.Targets = targets
		if targets.HasSanitizedFileScopedAgents() {
			return export, nil
		}
		manifest, err := BuildManifest(ctx, targets)
		export.Files = slices.DeleteFunc(manifest.Files, func(f ManifestEntry) bool { return fleetImageFile(f.Path) })
		if err == nil && agent == parser.AgentAntigravityCLI {
			err = export.planFleetSQLiteFiles(ctx)
		}
		return export, err
	}

	export.raw = true
	export.sqlite = caps.Snapshot == parser.RawCaptureSnapshotOnlineBackup
	for _, def := range parser.Registry {
		if def.RemoteSyncExcluded {
			for _, root := range cfg.ResolveDirs(def.Type) {
				export.Targets.ForbiddenRoots = appendUniqueForbiddenRoot(export.Targets.ForbiddenRoots, root)
			}
		}
	}
	forbidden := newForbiddenRootMatcher(export.Targets.ForbiddenRoots)
	roots = slices.DeleteFunc(roots, forbidden.within)
	if len(roots) == 0 {
		return export, nil
	}
	export.Targets.Dirs = map[parser.AgentType][]string{agent: roots}
	provider := factory.NewProvider(parser.ProviderConfig{
		Roots: roots, MetadataDirs: cfg.ProviderMetadata[agent],
	})
	seen := make(map[string]bool)
	complete, err := parser.StreamRawCaptureSources(ctx, provider, func(source parser.SourceRef) error {
		plan, _, err := parser.ResolveRawCapturePlan(ctx, provider, source)
		if err != nil {
			return err
		}
		for _, entry := range plan.Entries {
			if seen[entry.LocalPath] || fleetImageFile(entry.LocalPath) || forbidden.within(entry.LocalPath) {
				continue
			}
			seen[entry.LocalPath] = true
			info, err := os.Lstat(entry.LocalPath)
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return ErrFileNotAllowed
			}
			stamp := fleetSourceMtime(entry.LocalPath, info, export.sqlite)
			export.Files = append(export.Files, ManifestEntry{Path: entry.LocalPath, Size: info.Size(), MtimeNS: stamp.UnixNano()})
			if !slices.ContainsFunc(roots, func(root string) bool { return within(root, entry.LocalPath) }) {
				if export.Targets.ProviderExtraFiles == nil {
					export.Targets.ProviderExtraFiles = make(map[parser.AgentType][]string)
				}
				export.Targets.ProviderExtraFiles[agent] = append(export.Targets.ProviderExtraFiles[agent], entry.LocalPath)
			}
		}
		return nil
	})
	if err == nil && !complete {
		err = errors.New("source discovery did not complete")
	}
	slices.SortFunc(export.Files, func(a, b ManifestEntry) int { return cmp.Compare(a.Path, b.Path) })
	slices.Sort(export.Targets.ProviderExtraFiles[agent])
	if agent == parser.AgentCodex {
		indexes := make(map[string][]string)
		for _, root := range roots {
			for _, dir := range cfg.ProviderMetadata[agent][root] {
				file := filepath.Join(dir, "session_index.jsonl")
				if seen[file] {
					indexes[root] = append(indexes[root], file)
				}
			}
		}
		export.Targets.CodexIndexFiles = indexes
	}
	return export, err
}

// Antigravity CLI mixes normal files and SQLite databases in a single
// directory capture. WAL/SHM files can disappear between discovery and tar
// creation. Ship the logical database (including committed WAL pages) once.
func (e *FleetExport) planFleetSQLiteFiles(ctx context.Context) error {
	e.sqliteFiles = make(map[string]bool)
	for i, entry := range e.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !strings.HasSuffix(entry.Path, ".db") {
			continue
		}
		file, err := os.Open(entry.Path)
		if err != nil {
			return err
		}
		var magic [16]byte
		_, readErr := io.ReadFull(file, magic[:])
		info, statErr := file.Stat()
		closeErr := file.Close()
		if err := errors.Join(statErr, closeErr); err != nil {
			return err
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			return readErr
		}
		if string(magic[:]) == "SQLite format 3\x00" {
			e.sqliteFiles[entry.Path] = true
			e.Files[i].MtimeNS = fleetSourceMtime(entry.Path, info, true).UnixNano()
		}
	}
	e.Files = slices.DeleteFunc(e.Files, func(entry ManifestEntry) bool {
		for _, suffix := range []string{"-wal", "-shm"} {
			if base, ok := strings.CutSuffix(entry.Path, suffix); ok && e.sqliteFiles[base] {
				return true
			}
		}
		return false
	})
	return nil
}

// ConfirmsMissing restricts ordinary mirror removals to a source that was
// absent inside a directory that is still reachable below the scanned root.
// A vanished directory may be an unavailable subtree, so wait for it to
// return before reporting removals inside it.
func (e FleetExport) ConfirmsMissing(agent parser.AgentType, path, previousDirectory string) bool {
	if previousDirectory == "" || previousDirectory != e.SourceDirectoryIdentity(agent, path) {
		return false
	}
	_, err := os.Lstat(path)
	return errors.Is(err, fs.ErrNotExist)
}

// SourceDirectoryIdentity fingerprints each directory between a discovered
// source and its scanned root. A replacement or unmounted subtree must not
// inherit deletion authority from a previous device checkpoint.
func (e FleetExport) SourceDirectoryIdentity(agent parser.AgentType, path string) string {
	for _, root := range e.Targets.Dirs[agent] {
		if !within(root, path) {
			continue
		}
		before, known := e.roots[root]
		now, err := os.Lstat(root)
		if !known || err != nil || !now.IsDir() || !os.SameFile(before, now) {
			return ""
		}
		relative, err := filepath.Rel(root, path)
		if err != nil || relative == "." {
			return ""
		}
		digest := sha256.New()
		for dir := filepath.Dir(relative); ; dir = filepath.Dir(dir) {
			identity := rawcapture.DirectoryIdentity(filepath.Join(root, dir))
			if identity == "" {
				return ""
			}
			_, _ = io.WriteString(digest, identity+"\n")
			if dir == "." {
				return hex.EncodeToString(digest.Sum(nil))
			}
		}
	}
	return ""
}

// FleetInventory reruns the same provider-owned discovery after all uploads.
// A write or root replacement during upload invalidates the attempted proof.
func (e FleetExport) FleetInventory(ctx context.Context, cfg config.Config, agent parser.AgentType) (*Manifest, error) {
	if e.Targets.HasSanitizedFileScopedAgents() {
		return nil, errors.New("sanitized Fleet source does not support a complete inventory")
	}
	current, err := PlanFleetExport(ctx, cfg, agent)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(e.Targets.Dirs[agent], current.Targets.Dirs[agent]) ||
		!slices.Equal(e.Files, current.Files) {
		return nil, errors.New("Fleet sources changed during repull")
	}
	for _, path := range current.Targets.Dirs[agent] {
		before, after := e.roots[path], current.roots[path]
		if before == nil || after == nil || !os.SameFile(before, after) ||
			rawcapture.DirectoryIdentity(path) == "" {
			return nil, errors.New("Fleet source directory changed during repull")
		}
	}
	return &Manifest{Files: current.Files}, nil
}

func cloneAgentDirsWith(dirs map[parser.AgentType][]string, agent parser.AgentType, roots []string) map[parser.AgentType][]string {
	copy := make(map[parser.AgentType][]string, len(dirs))
	for id, paths := range dirs {
		copy[id] = paths
	}
	copy[agent] = roots
	return copy
}

func fleetImageFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".avif", ".bmp", ".heic", ".ico", ".tif", ".tiff":
		return true
	}
	return false
}

func (e FleetExport) Write(ctx context.Context, w io.Writer, files []string) error {
	if e.Targets.HasSanitizedFileScopedAgents() {
		return WriteArchive(ctx, w, e.Targets)
	}
	if !e.raw && len(e.sqliteFiles) == 0 {
		return WriteArchiveFiles(ctx, w, e.Targets, files)
	}
	tw := tar.NewWriter(ctxio.Writer{Context: ctx, Writer: w})
	for _, file := range files {
		info, err := os.Lstat(file)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return ErrFileNotAllowed
		}
		if e.sqlite || e.sqliteFiles[file] {
			if err := writeFleetSQLite(ctx, tw, file, info); err != nil {
				return err
			}
		} else if err := writeFleetFile(tw, file, file, info.Size(), info.ModTime()); err != nil {
			return err
		}
	}
	return tw.Close()
}

func fleetSourceMtime(file string, info os.FileInfo, sqlite bool) time.Time {
	if sqlite {
		if wal, err := os.Lstat(file + "-wal"); err == nil && wal.Mode().IsRegular() && wal.Size() > 0 && wal.ModTime().After(info.ModTime()) {
			return wal.ModTime()
		}
	}
	return info.ModTime()
}

func writeFleetSQLite(ctx context.Context, tw *tar.Writer, file string, info os.FileInfo) error {
	stamp := fleetSourceMtime(file, info, true)
	dir, err := os.MkdirTemp("", "agentsview-fleet-snapshot-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	snapshot := filepath.Join(dir, "snapshot.db")
	if err := rawcapture.SnapshotSQLite(ctx, file, snapshot, info); err != nil {
		return err
	}
	snapshotInfo, err := os.Stat(snapshot)
	if err != nil {
		return err
	}
	return writeFleetFile(tw, file, snapshot, snapshotInfo.Size(), stamp)
}
