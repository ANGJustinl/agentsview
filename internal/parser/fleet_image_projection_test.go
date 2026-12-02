package parser

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFleetImageProjection(t *testing.T) {
	const image = "iVBORw0KGgoAAAANSUhEUg=="
	const path = "/source/screenshot.png"
	cases := []struct {
		agent AgentType
		lines []string
	}{
		{AgentCodex, []string{
			`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Inspect screenshot"},{"type":"input_text","text":"<image path=\"` + path + `\">"},{"type":"input_image","image_url":"data:image/png;base64,` + image + `"}]}}`,
			`{"type":"response_item","payload":{"type":"function_call_output","output":"[{\"type\":\"input_image\",\"image_url\":\"data:image/png;base64,` + image + `\"},{\"type\":\"input_text\",\"text\":\"Screenshot result\"}]"}}`,
			`{"type":"event_msg","payload":{"type":"image_generation_end","result":"` + image + `"}}`,
			`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"McpToolCall","result":{"content":[{"type":"image","mimeType":"image/png","data":"` + image + `"}],"structuredContent":{"screenshot":{"url":"data:image/png;base64,` + image + `"}}}}}}`,
			`{"type":"compacted","payload":{"guardian_history":[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,` + image + `"}]}]}}`,
		}},
		{AgentClaude, []string{
			`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"Inspect screenshot at ` + path + `"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + image + `"}}]}}`,
			`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + image + `"}},{"type":"text","text":"Screenshot result"}]}]}}`,
			`{"type":"user","toolUseResult":{"type":"image","file":{"base64":"` + image + `","filePath":"` + path + `"}}}`,
		}},
	}
	for _, tt := range cases {
		t.Run(string(tt.agent), func(t *testing.T) {
			const untouched = ` { "type":"metadata", "text":"ordinary base64 and image text" }`
			input := strings.Join(append(tt.lines, untouched), "\r\n") + "\r\n"
			var output bytes.Buffer
			require.NoError(t, ProjectFleetImageJSONL(t.Context(), &output, strings.NewReader(input), tt.agent))
			got := output.String()
			assert.NotContains(t, got, image)
			assert.Contains(t, got, path)
			assert.Contains(t, got, "Inspect screenshot")
			assert.Contains(t, got, "Screenshot result")
			assert.Contains(t, got, "[Image: image/png, 16 bytes]")
			assert.Equal(t, len(tt.lines)+1, strings.Count(got, "\r\n"))
			assert.True(t, strings.HasSuffix(got, untouched+"\r\n"))
			output.Reset()
			require.NoError(t, ProjectFleetImageJSONL(t.Context(), &output, strings.NewReader(got), tt.agent))
			assert.Equal(t, got, output.String())
		})
	}
}

func TestFleetCodexTrailingNULPadding(t *testing.T) {
	const record = "{\"type\":\"session_meta\",\"payload\":{}}\n"
	var out bytes.Buffer
	input := record + strings.Repeat("\x00", 3139)
	require.NoError(t, ProjectFleetImageJSONL(t.Context(), &out, strings.NewReader(input), AgentCodex))
	assert.Equal(t, record, out.String())
	for _, incomplete := range []string{"\x00\x00", record + "{\"partial\":\x00", record + "{\"partial\":"} {
		require.ErrorContains(t, ProjectFleetImageJSONL(t.Context(), &out, strings.NewReader(incomplete), AgentCodex), "incomplete final JSONL record")
	}
	require.ErrorContains(t, ProjectFleetImageJSONL(t.Context(), &out, strings.NewReader(input), AgentClaude), "incomplete final JSONL record")
}

type fleetProjectionTestWriter struct {
	bytes.Buffer
	onWrite func()
}

func (w *fleetProjectionTestWriter) Write(data []byte) (int, error) {
	if w.onWrite != nil {
		w.onWrite()
		w.onWrite = nil
	}
	return w.Buffer.Write(data)
}

func TestFleetGrowingJSONLSnapshot(t *testing.T) {
	const original = "{\"a\":1}\n{\"b\":2}\n"
	const added = "{\"c\":3}\n"
	for _, rewrite := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "session.jsonl")
		require.NoError(t, os.WriteFile(path, []byte(original), 0600))
		out := &fleetProjectionTestWriter{onWrite: func() {
			f, err := os.OpenFile(path, os.O_WRONLY, 0)
			require.NoError(t, err)
			if rewrite {
				_, err = f.WriteAt([]byte("9"), 5)
				require.NoError(t, err)
			}
			_, err = f.WriteAt([]byte(added), int64(len(original)))
			require.NoError(t, err)
			require.NoError(t, f.Close())
		}}
		info, err := ProjectFleetLog(t.Context(), out, path, AgentCodex)
		if rewrite {
			require.ErrorContains(t, err, "source changed")
			continue
		}
		require.NoError(t, err)
		assert.EqualValues(t, len(original), info.Size())
		assert.Equal(t, original, out.String())
		out.Reset()
		info, err = ProjectFleetLog(t.Context(), out, path, AgentCodex)
		require.NoError(t, err)
		assert.EqualValues(t, len(original)+len(added), info.Size())
		assert.Equal(t, original+added, out.String())
	}
}
