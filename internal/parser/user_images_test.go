package parser

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestCodexUserImagesKeepOnlyOriginalPaths(t *testing.T) {
	root := t.TempDir()
	const id = "00000000-0000-0000-0000-000000000001"
	path := filepath.Join(root, "rollout-2025-01-01T00-00-00-"+id+".jsonl")
	writeSourceFile(t, path, testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(id, root, "codex_cli_rs", tsEarly),
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[`+
			`{"type":"input_text","text":"Before"},`+
			`{"type":"input_text","text":"<image name=[Image #1] path=\"missing (1).png\">"},`+
			`{"type":"input_image","image_url":"data:image/png;base64,AAEC"},`+
			`{"type":"input_text","text":"</image>"},`+
			`{"type":"input_text","text":"Between"},`+
			`{"type":"image_url","image_url":{"url":"second.jpg"}},`+
			`{"type":"input_text","text":"After"}]}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]}}`,
	))
	provider := newCodexTestProvider(t, root)
	_, messages, _, _, _, _, _, err := provider.parseSessionWithCursor(t.Context(), path, "local", false)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "Before\n[Image #1](agentsview-source-image:missing%20%281%29.png)\nBetween\n[Image](agentsview-source-image:second.jpg)\nAfter", messages[0].Content)
	assert.Equal(t, "[Image]", messages[1].Content)
}

func TestClaudeUserImagesKeepOnlyOriginalPaths(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "project", "user-images.jsonl")
	bridge := "Files mentioned by the user:\nMy request:\nAttached " +
		`<image name=[Image #1] path="missing.png"></image>` + "\nKeep reading."
	writeSourceFile(t, path, testjsonl.JoinJSONL(
		fmt.Sprintf(`{"type":"user","uuid":"u1","timestamp":"2025-01-01T00:00:00Z","message":{"role":"user","content":[{"type":"text","text":%q},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAEC"}}]}}`, bridge),
		`{"type":"user","uuid":"u2","parentUuid":"u1","timestamp":"2025-01-01T00:01:00Z","message":{"role":"user","content":[{"type":"text","text":"Before"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAEC"}},{"type":"text","text":"After"}]}}`,
	))
	provider, ok := NewProvider(AgentClaude, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	parsed, err := provider.Parse(t.Context(), ParseRequest{Source: sources[0], Machine: "local"})
	require.NoError(t, err)
	require.Len(t, parsed.Results, 1)
	messages := parsed.Results[0].Result.Messages
	require.Len(t, messages, 2)
	assert.Equal(t, "Attached [Image #1](agentsview-source-image:missing.png)\nKeep reading.", messages[0].Content)
	assert.Equal(t, "Before\n[Image]\nAfter", messages[1].Content)
}

func TestPreviouslyCopiedUserImageHasNoOriginalPath(t *testing.T) {
	const asset = "asset://b1ff9c8ea3a780bad09b346c423d2d0e46815926879b18e841d928376a946640.png"
	const ordinary = "![imported](" + asset + ")"
	content := `![Image #1](` + asset + ` "agentsview:click-to-load") ![](` + asset + ` "agentsview:click-to-load") ` + ordinary
	got := RenderSourceImageLinks(content, func(string) string { t.Fatal("an asset hash is not an original path"); return "" })
	assert.Equal(t, "[Image #1] [Image] "+ordinary, got)
}
