package config

import (
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"os"
	"path/filepath"
	"testing"
)

func TestPersonalProviderMigrationAndExplicitEmpty(t *testing.T) {
	tests := []struct {
		name, initial string
		codex         bool
	}{
		{"fresh", "", false},
		{"legacy Codex source", "[[session_sources]]\nagent='codex'\ndir='/archive/codex'\n", true},
		{"explicit disabled", "disabled_agents=['codex']\n[[session_sources]]\nagent='codex'\ndir='/archive/codex'\n", false},
		{"all disabled", "personal_providers=[]\npersonal_pages=[]\n[[session_sources]]\nagent='codex'\ndir='/archive/codex'\n", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			if test.initial != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(test.initial), 0600))
			}
			for i := 0; i < 2; i++ {
				cfg, err := Default()
				require.NoError(t, err)
				cfg.DataDir = dir
				require.NoError(t, cfg.loadFile())
				require.Equal(t, test.codex, !cfg.AgentDisabled(parser.AgentCodex))
				if test.name == "all disabled" {
					require.NotNil(t, cfg.PersonalPages)
					require.Empty(t, cfg.PersonalPages)
				}
			}
		})
	}
}
