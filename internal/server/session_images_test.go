package server_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestAssistantMarkdownImagesInArchivedMessages(t *testing.T) {
	root, work := t.TempDir(), t.TempDir()
	env := setup(t, func(c *config.Config) {
		c.AgentDirs = map[parser.AgentType][]string{parser.AgentCodex: {root}}
	})
	const id = "codex:sample"
	const messages = "/api/v1/sessions/" + id + "/messages"
	const base = messages + "/0/images/"
	env.seedSession(t, id, "sample", 1, func(s *db.Session) {
		s.Agent, s.Cwd, s.FilePath = "codex", work, new(filepath.Join(root, "sample.jsonl"))
	})
	const windows = "![Map overview](C:/workspace/sample/artifacts/overview-390.png)"
	const first = "![first](<./map one.png>)"
	const reference = "![again][map]"
	const definition = "[map]: <./map one.png>"
	const code = "`![literal](secret.png)`\n\n~~~md\n![example](never.png)\n~~~"
	const external = "![web](https://example.org/map.png)"
	outside := filepath.Join(t.TempDir(), "private.png")
	content := strings.Join([]string{first, windows, code, external, reference, definition, "![private](<" + filepath.ToSlash(outside) + ">)"}, "\n\n")
	require.NoError(t, env.db.InsertMessages(t.Context(), []db.Message{{
		SessionID: id, Role: "assistant", Content: content, HasToolUse: true,
		ToolCalls: []db.ToolCall{{ToolName: "view_image", ToolUseID: "view", InputJSON: `{"path":"tool.png"}`}},
	}}))
	r := env.get(t, messages)
	require.Equal(t, http.StatusOK, r.Code)
	var page struct {
		Messages []db.Message `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(r.Body.Bytes(), &page))
	require.Len(t, page.Messages, 1)
	msg := page.Messages[0]
	assert.Equal(t, strings.Join([]string{"[first](<" + base + "1>)", "[Map overview](" + base + "2)", code, external, "[again](" + base + "3)", definition, "[private](<" + base + "4>)"}, "\n\n"), msg.Content)
	require.Len(t, msg.ToolCalls, 1)
	assert.Equal(t, base+"0", msg.ToolCalls[0].SourceImageURL)
	require.Equal(t, http.StatusNotFound, env.get(t, base+"1").Code)
	pixels, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(work, "map one.png"), pixels, 0600))
	require.NoError(t, os.WriteFile(outside, pixels, 0600))
	for _, href := range []string{base + "1", base + "3"} {
		image := env.get(t, href)
		require.Equal(t, http.StatusOK, image.Code)
		assert.Equal(t, pixels, image.Body.Bytes())
		assert.Equal(t, "no-store", image.Header().Get("Cache-Control"))
	}
	assert.Equal(t, http.StatusForbidden, env.get(t, base+"4").Code)
	assert.Equal(t, http.StatusNotFound, env.get(t, base+"5").Code)
	rows, err := env.db.GetMessages(t.Context(), id, 0, 1, true)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, content, rows[0].Content)
}

func TestMessageImageReadsCurrentOriginalOnlyOnClick(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000189"
	const listed = "/api/v1/sessions/codex:" + id + "/messages"
	work := t.TempDir()
	env := setup(t, func(c *config.Config) {
		c.AgentDirs = map[parser.AgentType][]string{parser.AgentCodex: {filepath.Join(c.DataDir, "codex")}}
	})
	transcript := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(id, work, "codex_cli_rs", "2025-01-01T00:00:00Z"),
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Look"},{"type":"input_text","text":"<image name=[Image #1] path=\"capture.png\">"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"},{"type":"input_text","text":"</image>"},{"type":"input_image","path":"next.png"}]}}`,
		testjsonl.CodexFunctionCallWithCallIDJSON("view_image", "view", `{"path":"capture.png"}`, "2025-01-01T00:01:00Z"),
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"view","output":[{"type":"input_text","text":"result"},{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC"}]}}`,
	)
	path := filepath.Join(env.dataDir, "codex", "rollout-2025-01-01T00-00-00-"+id+".jsonl")
	require.NoError(t, os.WriteFile(path, []byte(transcript), 0o600))
	env.db.SetToolResultImages(config.ToolResultImagesOffload)
	env.db.SetAssetsDir(t.TempDir())
	stats := env.engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, stats.Synced)
	resp := env.get(t, listed)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	var page struct{ Messages []db.Message }
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &page, json.MatchCaseInsensitiveNames(true)))
	require.Len(t, page.Messages, 2)
	assert.Equal(t, "Look\n[Image #1]("+listed+"/0/images/0)\n[Image]("+listed+"/0/images/1)", page.Messages[0].Content)
	require.Len(t, page.Messages[1].ToolCalls, 1)
	assert.Equal(t, listed+"/1/images/0", page.Messages[1].ToolCalls[0].SourceImageURL)
	assert.Contains(t, page.Messages[1].ToolCalls[0].ResultContent, "result")
	assert.NotContains(t, resp.Body.String(), "base64")
	assert.NotContains(t, resp.Body.String(), "asset://")
	original := filepath.Join(work, "capture.png")
	require.Equal(t, http.StatusNotFound, env.get(t, listed+"/0/images/0").Code)
	red, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC")
	require.NoError(t, err)
	blue, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGNgYPgPAAEDAQAIicLsAAAAAElFTkSuQmCC")
	require.NoError(t, err)
	for _, pixels := range [][]byte{red, blue} {
		require.NoError(t, os.WriteFile(original, pixels, 0o600))
		for _, href := range []string{listed + "/0/images/0", listed + "/1/images/0"} {
			r := env.get(t, href)
			require.Equal(t, http.StatusOK, r.Code, r.Body.String())
			assert.Equal(t, "no-store", r.Header().Get("Cache-Control"))
			assert.Equal(t, "image/png", r.Header().Get("Content-Type"))
			assert.Equal(t, pixels, r.Body.Bytes())
		}
	}
	require.Equal(t, http.StatusNotFound, env.get(t, listed+"/0/images/1").Code)
	require.NoError(t, os.WriteFile(original, []byte("<html>invalid</html>"), 0o600))
	require.Equal(t, http.StatusNotFound, env.get(t, listed+"/0/images/0").Code)
	require.NoError(t, os.Remove(original))
	r := env.get(t, listed+"/0/images/0")
	assert.Equal(t, http.StatusNotFound, r.Code)
	assert.Equal(t, "no-store", r.Header().Get("Cache-Control"))
	files, err := os.ReadDir(env.db.AssetsDir())
	require.NoError(t, err)
	assert.Empty(t, files)
}

func TestMessageImageRequiresLocalSourceAndRecordedIndex(t *testing.T) {
	root, work := t.TempDir(), t.TempDir()
	env := setup(t, func(c *config.Config) {
		c.AgentDirs = map[parser.AgentType][]string{parser.AgentClaude: {root}}
	})
	pixels := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0}, 20)...)
	require.NoError(t, os.WriteFile(filepath.Join(work, "photo.png"), pixels, 0o600))
	for _, tc := range []struct{ id, machine, file string }{
		{"local", "test", filepath.Join(root, "local.jsonl")},
		{"other", "remote", filepath.Join(root, "remote.jsonl")},
		{"uploaded", "test", filepath.Join(env.dataDir, "uploads", "a.jsonl")},
		{"object", "test", "s3://bucket/transcript.jsonl"},
	} {
		env.seedSession(t, tc.id, "project", 1, func(s *db.Session) {
			s.Agent, s.Machine, s.Cwd, s.FilePath = "claude", tc.machine, work, &tc.file
		})
		require.NoError(t, env.db.InsertMessages(t.Context(), []db.Message{
			{SessionID: tc.id, Role: "assistant", Ordinal: 1, HasToolUse: true, Content: "Read", ToolCalls: []db.ToolCall{{ToolName: "Read", ToolUseID: "read", InputJSON: `{"file_path":"photo.png"}`}}},
		}))
		base := "/api/v1/sessions/" + tc.id + "/messages/"
		expected := http.StatusNotFound
		if tc.id == "local" {
			expected = http.StatusOK
		}
		assert.Equal(t, expected, env.get(t, base+"1/images/0").Code, tc.id)
		assert.Equal(t, http.StatusNotFound, env.get(t, base+"0/images/0").Code, tc.id)
		assert.Equal(t, http.StatusNotFound, env.get(t, base+"1/images/1?path=photo.png").Code, tc.id)
	}
}
