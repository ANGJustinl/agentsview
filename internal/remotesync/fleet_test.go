package remotesync

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
)

func TestFleetInventorySQLiteReaderSidecars(t *testing.T) {
	mirror := t.TempDir()
	dir := filepath.Join(mirror, "sources")
	require.NoError(t, os.Mkdir(dir, 0700))
	file := filepath.Join(dir, "sessions.db")
	require.NoError(t, os.WriteFile(file, []byte("SQLite format 3\x00"), 0600))
	info, err := os.Stat(file)
	require.NoError(t, err)
	agent := parser.AgentAntigravity
	targets := TargetSet{Dirs: map[parser.AgentType][]string{agent: {"/sources"}}}
	inventory := Manifest{Files: []ManifestEntry{{Path: "/sources/sessions.db", Size: info.Size(), MtimeNS: info.ModTime().UnixNano()}}}
	verify := func() error { return VerifyFleetInventory(t.Context(), mirror, agent, targets, inventory) }
	require.NoError(t, os.WriteFile(file+"-wal", nil, 0600))
	require.NoError(t, os.WriteFile(file+"-shm", make([]byte, 32768), 0600))
	require.NoError(t, verify())
	require.NoError(t, os.WriteFile(file+"-wal", []byte("unconfirmed writes"), 0600))
	require.Error(t, verify())
	require.NoError(t, os.Remove(file+"-wal"))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "unknown-shm"), nil, 0600))
	require.Error(t, verify())
}

func TestFleetExportUsesProviderOwnedSourceScope(t *testing.T) {
	t.Run("cloud mirror", func(t *testing.T) {
		root := t.TempDir()
		mirror := filepath.Join(root, "thread.jsonl.zstd")
		require.NoError(t, os.WriteFile(mirror, []byte("opaque capture"), 0600))
		require.NoError(t, os.WriteFile(filepath.Join(root, "state.json"), []byte("private state"), 0600))
		cfg := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentCodexCloud: {root}}}
		export, err := PlanFleetExport(t.Context(), cfg, parser.AgentCodexCloud)
		require.NoError(t, err)
		require.Len(t, export.Files, 1)
		assert.Equal(t, mirror, export.Files[0].Path)
	})
	t.Run("local-only provider", func(t *testing.T) {
		cfg := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentCursorIDE: {t.TempDir()}}}
		_, err := PlanFleetExport(t.Context(), cfg, parser.AgentCursorIDE)
		require.ErrorIs(t, err, ErrTargetNotAllowed)
	})
	for _, agent := range []parser.AgentType{parser.AgentForge, parser.AgentAntigravityCLI} {
		t.Run("SQLite online backup/"+string(agent), func(t *testing.T) {
			root := t.TempDir()
			original := filepath.Join(root, parser.ForgeDBFilename)
			db, err := sql.Open("sqlite3", original)
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			_, err = db.ExecContext(t.Context(), "PRAGMA journal_mode=WAL; CREATE TABLE proof (value TEXT); INSERT INTO proof VALUES ('written through WAL')")
			require.NoError(t, err)
			require.FileExists(t, original+"-wal")
			stale := time.Now().Add(-time.Hour)
			require.NoError(t, os.Chtimes(original, stale, stale))
			cfg := config.Config{AgentDirs: map[parser.AgentType][]string{agent: {root}}}
			export, err := PlanFleetExport(t.Context(), cfg, agent)
			require.NoError(t, err)
			require.Len(t, export.Files, 1)
			assert.Equal(t, original, export.Files[0].Path)
			var body bytes.Buffer
			require.NoError(t, export.Write(t.Context(), &body, []string{original}))
			staged := t.TempDir()
			files, err := ExtractFleetArchive(t.Context(), &body, staged, agent, export.Targets)
			require.NoError(t, err)
			require.Len(t, files, 1)
			receivedFile := filepath.Join(staged, filepath.FromSlash(files[0]))
			info, err := os.Stat(receivedFile)
			require.NoError(t, err)
			assert.Equal(t, export.Files[0].MtimeNS, info.ModTime().UnixNano())
			received, err := sql.Open("sqlite3", receivedFile)
			require.NoError(t, err)
			t.Cleanup(func() { _ = received.Close() })
			var value string
			require.NoError(t, received.QueryRowContext(t.Context(), "SELECT value FROM proof").Scan(&value))
			assert.Equal(t, "written through WAL", value)
		})
	}
}

func TestFleetRemovalRequiresReachableSourceDirectory(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.Mkdir(project, 0700))
	file := filepath.Join(project, "session.jsonl")
	require.NoError(t, os.WriteFile(file, []byte("{}\n"), 0600))
	cfg := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}}

	before, err := PlanFleetExport(t.Context(), cfg, parser.AgentClaude)
	require.NoError(t, err)
	directory := before.SourceDirectoryIdentity(parser.AgentClaude, file)
	require.NotEmpty(t, directory)
	require.NoError(t, os.Remove(file))
	export, err := PlanFleetExport(t.Context(), cfg, parser.AgentClaude)
	require.NoError(t, err)
	assert.True(t, export.ConfirmsMissing(parser.AgentClaude, file, directory))
	assert.False(t, export.ConfirmsMissing(parser.AgentClaude, file, ""))

	// A scan that succeeds with this subtree missing cannot prove a
	// deletion inside it. Simulate the directory going unavailable.
	require.NoError(t, os.Rename(project, filepath.Join(root, "unavailable")))
	export, err = PlanFleetExport(t.Context(), cfg, parser.AgentClaude)
	require.NoError(t, err)
	assert.False(t, export.ConfirmsMissing(parser.AgentClaude, file, directory))

	require.NoError(t, os.Mkdir(project, 0700))
	assert.False(t, export.ConfirmsMissing(parser.AgentClaude, file, directory))
}

func TestPrepareFleetFileUsesCapturedSourceStamp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "live.jsonl")
	const record = "{\"type\":\"event_msg\"}\n"
	body := record + record
	require.NoError(t, os.WriteFile(path, []byte(body), 0600))
	discovered := ManifestEntry{Path: path, Size: int64(len(record)), MtimeNS: 1}
	prepared, err := PrepareFleetFile(t.Context(), dir, discovered, parser.AgentCodex)
	require.NoError(t, err)
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, ManifestEntry{Path: path, Size: int64(len(body)), MtimeNS: info.ModTime().UnixNano()}, prepared.Source)
	projected, err := os.ReadFile(prepared.Path)
	require.NoError(t, err)
	assert.Equal(t, body, string(projected))
	assert.EqualValues(t, len(projected), prepared.Entry.Size)
}
