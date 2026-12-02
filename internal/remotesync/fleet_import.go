package remotesync

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

type FleetBatch struct {
	Targets   TargetSet `json:"targets"`
	Expected  []string  `json:"expected,omitempty"`
	Removed   []string  `json:"removed,omitempty"`
	Inventory *Manifest `json:"inventory,omitempty"`
}

func FleetMirror(dataDir, device string, agent parser.AgentType) string {
	return MirrorDir(filepath.Join(dataDir, "fleet-input"), device+"/"+string(agent))
}

func ValidFleetTargets(agent parser.AgentType, targets TargetSet) bool {
	if len(targets.Dirs) != 1 || len(targets.Dirs[agent]) == 0 ||
		len(targets.ExtraFiles) != 0 || len(targets.ForbiddenRoots) != 0 ||
		validateTargetSetPaths(targets) != nil {
		return false
	}
	for id := range targets.Files {
		if id != agent {
			return false
		}
	}
	for id := range targets.ProviderExtraFiles {
		if id != agent {
			return false
		}
	}
	for _, root := range targets.Dirs[agent] {
		name, err := safeRemotePathArchiveName(root)
		if err != nil || name == "" || name == "." || !remoteAbsolute(root) {
			return false
		}
	}
	return len(targets.CodexIndexFiles) == 0 || agent == parser.AgentCodex
}

func remoteAbsolute(name string) bool {
	p := strings.ReplaceAll(name, `\`, "/")
	return strings.HasPrefix(p, "/") || (len(p) >= 3 && p[1:3] == ":/")
}

func FleetArchiveName(name string) (string, error) {
	if !remoteAbsolute(name) {
		return "", ErrFileNotAllowed
	}
	return safeRemotePathArchiveName(name)
}

// ExtractFleetArchive verifies the provider scope before any file can become
// input to the archive parser. The stage is private and never watched.
func ExtractFleetArchive(ctx context.Context, input io.Reader, stage string, agent parser.AgentType, targets TargetSet) ([]string, error) {
	roots := make([]string, 0, len(targets.Dirs[agent]))
	for _, root := range targets.Dirs[agent] {
		name, _ := safeRemotePathArchiveName(root)
		roots = append(roots, name)
	}
	extras := make(map[string]struct{})
	for _, file := range targets.ProviderExtraFiles[agent] {
		name, _ := safeRemotePathArchiveName(file)
		extras[name] = struct{}{}
	}
	reader := &tarEndMarkerReader{r: input}
	archive := tar.NewReader(reader)
	paths := make([]string, 0)
	seen := make(map[string]bool)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		before := reader.total
		hdr, err := archive.Next()
		if errors.Is(err, io.EOF) {
			if reader.total-before < tarEndMarkerSize || !reader.hasEndMarker() {
				return nil, errors.New("incomplete fleet archive")
			}
			_, err = io.Copy(io.Discard, reader)
			return paths, err
		}
		if err != nil {
			return nil, err
		}
		_, extra := extras[hdr.Name]
		if !extra && !fleetArchiveInRoot(hdr.Name, roots) {
			return nil, ErrFileNotAllowed
		}
		local, err := safeLocalArchivePath(stage, hdr.Name)
		if err != nil || local == stage || fleetImageFile(local) || seen[local] {
			return nil, ErrFileNotAllowed
		}
		seen[local] = true
		switch hdr.Typeflag {
		case tar.TypeDir:
			continue
		case tar.TypeReg:
			if err := writeFleetSource(local, archive, hdr); err != nil {
				return nil, err
			}
			paths = append(paths, hdr.Name)
		default:
			return nil, ErrFileNotAllowed
		}
	}
}

func writeFleetSource(path string, input io.Reader, hdr *tar.Header) error {
	if err := writeRegular(path, input, hdr); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}

func fleetArchiveInRoot(name string, roots []string) bool {
	for _, root := range roots {
		if name == root || strings.HasPrefix(name, root+"/") {
			return true
		}
	}
	return false
}

func (batch FleetBatch) ValidateFiles(agent parser.AgentType, received []string) ([]string, error) {
	expect := slices.Clone(batch.Expected)
	if expect != nil {
		slices.Sort(expect)
		actual := slices.Clone(received)
		slices.Sort(actual)
		if !slices.Equal(actual, expect) {
			return nil, errors.New("incomplete collection batch")
		}
	}
	var roots []string
	for _, root := range batch.Targets.Dirs[agent] {
		name, _ := safeRemotePathArchiveName(root)
		roots = append(roots, name)
	}
	for _, extra := range batch.Targets.ProviderExtraFiles[agent] {
		name, _ := safeRemotePathArchiveName(extra)
		roots = append(roots, name)
	}
	var remove []string
	for _, original := range batch.Removed {
		name, err := FleetArchiveName(original)
		if err != nil {
			return nil, err
		}
		if fleetArchiveInRoot(name, roots) && !slices.Contains(received, name) {
			remove = append(remove, name)
		}
	}
	return remove, nil
}

// VerifyFleetInventory checks the whole candidate mirror after prior batches
// have been indexed. Unexpected files also block completion.
func VerifyFleetInventory(ctx context.Context, mirror string, agent parser.AgentType, targets TargetSet, inventory Manifest) error {
	expected := make(map[string]int64, len(inventory.Files))
	roots := make([]string, 0, len(targets.Dirs[agent]))
	for _, path := range targets.Dirs[agent] {
		name, err := FleetArchiveName(path)
		if err != nil {
			return err
		}
		roots = append(roots, name)
	}
	extras := make(map[string]bool)
	for _, path := range targets.ProviderExtraFiles[agent] {
		name, err := FleetArchiveName(path)
		if err != nil {
			return err
		}
		extras[name] = true
	}
	for _, file := range inventory.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		name, err := FleetArchiveName(file.Path)
		if err != nil || file.Size < 0 || fleetImageFile(name) || !extras[name] && !fleetArchiveInRoot(name, roots) {
			return ErrFileNotAllowed
		}
		path, err := safeLocalArchivePath(mirror, name)
		if err != nil || path == mirror {
			return ErrFileNotAllowed
		}
		if _, dup := expected[path]; dup {
			return errors.New("duplicate Fleet inventory entry")
		}
		expected[path] = file.MtimeNS
	}
	count := 0
	err := filepath.WalkDir(mirror, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		stamp, found := expected[path]
		if !found && entry.Type().IsRegular() && fleetSQLiteReadSidecar(path, expected) {
			// Opening an uploaded database for parsing can create local
			// SQLite reader sidecars. They are not device source files.
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		// SQLite updates the shared-memory lock index when the Hub parses
		// a received WAL database. Its timestamp is local reader state,
		// even if the original capture included a copy on the device.
		localSHM := found && strings.HasSuffix(path, "-shm") && fleetSQLiteReadSidecar(path, expected)
		if !found || !info.Mode().IsRegular() || info.ModTime().UnixNano() != stamp && !localSHM {
			return errors.New("candidate mirror differs from Fleet inventory")
		}
		count++
		return nil
	})
	if errors.Is(err, os.ErrNotExist) && count == 0 && len(expected) == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	if count != len(expected) {
		return errors.New("candidate mirror is missing Fleet inventory entries")
	}
	return nil
}

func fleetSQLiteReadSidecar(path string, expected map[string]int64) bool {
	var base string
	switch {
	case strings.HasSuffix(path, "-shm"):
		base = strings.TrimSuffix(path, "-shm")
	case strings.HasSuffix(path, "-wal"):
		base = strings.TrimSuffix(path, "-wal")
		info, err := os.Stat(path)
		if err != nil || info.Size() != 0 {
			return false
		}
	default:
		return false
	}
	if _, ok := expected[base]; !ok {
		return false
	}
	f, err := os.Open(base)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [16]byte
	_, err = io.ReadFull(f, magic[:])
	return err == nil && string(magic[:]) == "SQLite format 3\x00"
}

// ImportFleet keeps native session IDs so switching the transport preserves
// existing links. Only the files in a completed upload are offered for import.
func ImportFleet(ctx context.Context, database *db.DB, machine, stage, mirror string, agent parser.AgentType, targets TargetSet, paths, removed, blocked, legacy []string) (bool, error) {
	if len(paths) == 0 && len(removed) == 0 {
		return false, nil
	}
	if err := os.MkdirAll(mirror, 0o700); err != nil {
		return false, err
	}
	changes := make([]string, 0, len(paths))
	for _, path := range removed {
		file, err := safeLocalArchivePath(mirror, path)
		if err != nil || file == mirror {
			return false, ErrFileNotAllowed
		}
		info, err := os.Lstat(file)
		if errors.Is(err, os.ErrNotExist) {
			changes = append(changes, file)
			continue
		}
		if err != nil {
			return false, err
		}
		if info.Mode().IsRegular() {
			if err := os.Remove(file); err != nil {
				return false, err
			}
			changes = append(changes, file)
		}
	}
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		from, err := safeLocalArchivePath(stage, path)
		if err != nil {
			return false, err
		}
		to, err := safeLocalArchivePath(mirror, path)
		if err != nil {
			return false, err
		}
		if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
			return false, err
		}
		// Retain the accepted input across parser retries and daemon restarts.
		// Both paths live under fleet-input on the same filesystem.
		next := to + ".fleet-stage"
		if err := os.Remove(next); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		if err := os.Link(from, next); err != nil {
			return false, err
		}
		if err := os.Rename(next, to); err != nil {
			return false, err
		}
		// POSIX rename succeeds without removing the source when both
		// names are hard links to the same inode (replaying a queued job).
		if err := os.Remove(next); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		changes = append(changes, to)
	}
	layout, cfg, err := newImportInputs(machine, blocked, targets, mirror)
	if err != nil {
		return false, err
	}
	cfg.IDPrefix = ""
	cfg.ArchiveContent = database.ArchiveContent()
	cfg.DiscardPendingWritesOnCancel = true
	cfg.PathRewriter, cfg.StoredPathResolver = nil, nil
	if len(legacy) != 0 {
		cfg.PathRewriter, cfg.StoredPathResolver = fleetLegacyPaths(layout, legacy)
	}
	engine := syncpkg.NewEngine(ctx, database, cfg)
	defer engine.Close()
	var plan syncpkg.ChangedPathPlan
	if agent == parser.AgentCodex {
		plan, err = engine.PlanFleetChangedPaths(ctx, changes, mirror)
	} else {
		plan, err = engine.PlanChangedPathsContext(ctx, changes)
	}
	if err != nil {
		return false, err
	}
	result, err := engine.SyncChangedPathPlanWithOptionsContext(ctx, plan, syncpkg.ChangedPathSyncOptions{
		AcceptWaitingCodexParents: agent == parser.AgentCodex,
	}, nil)
	if err != nil {
		return false, err
	}
	if agent == parser.AgentCodex && result.Stats.Deferred > 0 {
		return true, nil
	}
	return false, requireCompleteProcessing(result.Stats)
}

// Keep the recorded path when an imported source was already indexed from a
// retired inbox. Path-scoped providers use it to preserve the existing ID and
// exclusion decisions. Only an existing file under an operator-mapped inbox
// can match, and source roots with the same basename map to each other.
func fleetLegacyPaths(layout importLayout, legacy []string) (func(string) string, func(string) (string, bool)) {
	rewrite := func(path string) string {
		remote, ok := tempPathToRemotePath(path, layout.paths.remoteDirs, layout.paths.localDirs)
		if !ok {
			return path
		}
		remoteName, err := safeRemotePathArchiveName(remote)
		if err != nil {
			return path
		}
		parts := strings.Split(remoteName, "/")
		match := ""
		for _, root := range legacy {
			if !filepath.IsAbs(root) {
				continue
			}
			for i, part := range parts {
				if part != filepath.Base(root) {
					continue
				}
				candidate := filepath.Join(root, filepath.FromSlash(strings.Join(parts[i+1:], "/")))
				if info, err := os.Lstat(candidate); err == nil && info.Mode().IsRegular() {
					if match != "" && match != candidate {
						return path
					}
					match = candidate
				}
			}
		}
		if match != "" {
			return match
		}
		return path
	}
	resolve := func(stored string) (string, bool) {
		if within(layout.paths.root, stored) {
			return stored, true
		}
		for _, root := range legacy {
			if !filepath.IsAbs(root) || !within(root, stored) {
				continue
			}
			rel, _ := filepath.Rel(root, stored)
			for _, candidate := range layout.paths.localDirs {
				if filepath.Base(candidate) == filepath.Base(root) {
					return filepath.Join(candidate, rel), true
				}
			}
		}
		return "", false
	}
	return rewrite, resolve
}
