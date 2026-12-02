package parser

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"go.kenn.io/agentsview/internal/ctxio"
)

// The projection changes when the wire representation changes. A staged upload
// from a prior projection must not be resumed under a different image policy.
const FleetImageProjection = 1

func FleetProjectsImages(agent AgentType) bool {
	return agent == AgentCodex || agent == AgentClaude
}

// ProjectFleetLog returns the source stamp covered by the projected snapshot.
func ProjectFleetLog(ctx context.Context, dst io.Writer, path string, agent AgentType) (os.FileInfo, error) {
	source, err := openCodexRollout(ctx, path)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	before := source.Source
	changed := errors.New("source changed during image projection")
	named, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || !os.SameFile(before, named) {
		return nil, changed
	}
	reader := source.Reader
	digest := sha256.New()
	limited := io.LimitedReader{R: source.File, N: before.Size()}
	if !source.Compressed {
		reader = io.TeeReader(&limited, digest)
	}
	if err := ProjectFleetImageJSONL(ctx, dst, reader, agent); err != nil {
		return nil, err
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) || after.Size() < before.Size() || (!source.Compressed && limited.N != 0) {
		return nil, changed
	}
	if after.Size() == before.Size() {
		if !before.ModTime().Equal(after.ModTime()) {
			return nil, changed
		}
		return before, nil
	}
	// During growth, verify the entire original byte range before acknowledging
	// it. The next scan will still see the larger source as changed.
	var last [1]byte
	if source.Compressed || before.Size() == 0 {
		return nil, changed
	}
	if _, err := source.File.ReadAt(last[:], before.Size()-1); err != nil || last[0] != '\n' {
		return nil, changed
	}
	check := sha256.New()
	prefix := io.NewSectionReader(source.File, 0, before.Size())
	n, err := io.Copy(check, ctxio.Reader{Context: ctx, Reader: prefix})
	if err != nil {
		return nil, err
	}
	if n != before.Size() || !bytes.Equal(digest.Sum(nil), check.Sum(nil)) {
		return nil, changed
	}
	return before, nil
}

// ProjectFleetImageJSONL preserves native record positions and complete text
// fields. It reads one record at a time, including records larger than the
// default Scanner buffer. Only the device's upload stream is projected.
func ProjectFleetImageJSONL(ctx context.Context, dst io.Writer, src io.Reader, agent AgentType) error {
	scanner := bufio.NewScanner(src)
	sawCodexRecord := false
	scanner.Split(func(data []byte, eof bool) (int, []byte, error) {
		// Some rollouts end with unused zero-filled space after the final newline.
		if eof && sawCodexRecord && len(data) > 0 && data[0] == 0 && len(bytes.Trim(data, "\x00")) == 0 {
			return len(data), nil, nil
		}
		return fleetJSONLRecord(data, eof)
	})
	scanner.Buffer(make([]byte, 64<<10), 128<<20)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		record := scanner.Bytes()
		if agent == AgentCodex && !sawCodexRecord {
			sawCodexRecord = json.Valid(record)
		}
		if len(bytes.TrimSpace(record)) != 0 &&
			(bytes.Contains(record, []byte("image")) || bytes.Contains(record, []byte("base64"))) {
			projected, changed, err := projectFleetImageValue(record, agent, "", false, 0)
			if err != nil {
				return fmt.Errorf("cannot project image-bearing JSONL record: %w", err)
			}
			if changed {
				ending := record[len(bytes.TrimRight(record, "\r\n")):]
				record = append(projected, ending...)
			}
		}
		if _, err := dst.Write(record); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func fleetJSONLRecord(data []byte, eof bool) (int, []byte, error) {
	if end := bytes.IndexByte(data, '\n'); end >= 0 {
		return end + 1, data[:end+1], nil
	}
	if eof && len(data) != 0 {
		// A running agent may still be appending this record. An incomplete
		// projection is never published or entered into the receipt.
		if !json.Valid(bytes.TrimSpace(data)) {
			return 0, nil, errors.New("incomplete final JSONL record")
		}
		return len(data), data, nil
	}
	return 0, nil, nil
}

func projectFleetImageValue(raw json.RawMessage, agent AgentType, role string, imageResult bool, depth int) (json.RawMessage, bool, error) {
	data := bytes.TrimSpace(raw)
	if len(data) == 0 {
		return raw, false, nil
	}
	if depth > 64 {
		return nil, false, errors.New("image record nesting exceeds limit")
	}
	switch data[0] {
	case '{':
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(data, &obj); err != nil {
			return nil, false, errors.New("invalid JSON object")
		}
		if currentRole := fleetJSONString(obj["role"]); currentRole != "" {
			role = currentRole
		}
		kind := fleetJSONString(obj["type"])
		changed := projectFleetImageBlock(obj, agent, role, kind)
		for key, value := range obj {
			nestedImageResult := imageResult
			switch key {
			case "payload", "message", "content", "output", "item", "replacement_history", "guardian_history", "history", "toolUseResult", "tool_use_result":
			case "images":
				nestedImageResult = true
			case "result":
				nestedImageResult = imageResult || agent == AgentCodex && strings.EqualFold(kind, "McpToolCall")
				if !nestedImageResult {
					continue
				}
			default:
				if !imageResult {
					continue
				}
			}
			nested := value
			encoded := agent == AgentCodex && key == "output" &&
				(kind == "function_call_output" || kind == "custom_tool_call_output") &&
				len(value) > 0 && value[0] == '"'
			if encoded {
				nested = []byte(fleetJSONString(value))
				if !json.Valid(nested) {
					continue
				}
			}
			next, projected, err := projectFleetImageValue(nested, agent, role, nestedImageResult, depth+1)
			if err != nil {
				return nil, false, err
			}
			if projected {
				if encoded {
					next, err = json.Marshal(string(next))
					if err != nil {
						return nil, false, err
					}
				}
				obj[key] = next
				changed = true
			}
		}
		if changed {
			value, err := json.Marshal(obj)
			return value, true, err
		}
	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(data, &items); err != nil {
			return nil, false, errors.New("invalid JSON array")
		}
		changed := false
		for i, item := range items {
			next, projected, err := projectFleetImageValue(item, agent, role, imageResult, depth+1)
			if err != nil {
				return nil, false, err
			}
			if projected {
				items[i], changed = next, true
			}
		}
		if changed {
			value, err := json.Marshal(items)
			return value, true, err
		}
	case '"':
		if imageResult {
			if media, data, ok := fleetImageDataURL(fleetJSONString(data)); ok {
				value, err := json.Marshal(fleetImageLabel(media, data))
				return value, true, err
			}
		}
	}
	return raw, false, nil
}

func projectFleetImageBlock(obj map[string]json.RawMessage, agent AgentType, role, kind string) bool {
	if agent == AgentCodex && (kind == "image_generation_call" || kind == "image_generation_end") {
		if payload := fleetJSONString(obj["result"]); payload != "" {
			media, data, ok := fleetImageDataURL(payload)
			if !ok {
				media = fleetGeneratedImageMedia(payload)
				data = payload
			}
			if media != "" {
				delete(obj, "result")
				obj["fleet_image_label"], _ = json.Marshal(fleetImageLabel(media, data))
				return true
			}
		}
	}
	var media, data string
	if agent == AgentClaude && kind == "image" {
		var source map[string]json.RawMessage
		if json.Unmarshal(obj["source"], &source) == nil && fleetJSONString(source["type"]) == "base64" {
			media, data = fleetJSONString(source["media_type"]), fleetJSONString(source["data"])
			if strings.HasPrefix(media, "image/") && data != "" {
				delete(obj, "source")
			} else {
				return false
			}
		}
		// Claude records an image tool result twice. The toolUseResult copy
		// holds bytes under file.base64 outside the standard content array.
		var file map[string]json.RawMessage
		if json.Unmarshal(obj["file"], &file) == nil {
			if raw := fleetJSONString(file["base64"]); raw != "" {
				mime := fleetGeneratedImageMedia(raw)
				if mime == "" {
					mime = "image/*"
				}
				delete(file, "base64")
				file["fleet_image_label"], _ = json.Marshal(fleetImageLabel(mime, raw))
				obj["file"], _ = json.Marshal(file)
				return true
			}
		}
	}
	if agent == AgentCodex && kind == "image" {
		// Codex's completed MCP item uses the native MCP ImageContent shape.
		if raw := fleetJSONString(obj["data"]); raw != "" {
			media = fleetJSONString(obj["mimeType"])
			if !strings.HasPrefix(media, "image/") {
				media = fleetGeneratedImageMedia(raw)
			}
			if media != "" {
				delete(obj, "data")
				data = raw
			}
		}
	}
	if media == "" && (kind == "input_image" || kind == "image_url" || kind == "image") {
		for _, key := range []string{"image_url", "url"} {
			v := fleetJSONString(obj[key])
			if v == "" {
				var link map[string]json.RawMessage
				if json.Unmarshal(obj[key], &link) == nil {
					v = fleetJSONString(link["url"])
				}
			}
			if m, d, ok := fleetImageDataURL(v); ok {
				delete(obj, key)
				media, data = m, d
			}
		}
	}
	if media == "" {
		return false
	}
	label := fleetImageLabel(media, data)
	if agent == AgentCodex && role == "user" {
		// Keep the block so the normal parser associates a preceding path tag
		// with this image. An unpaired block stays a readable placeholder.
		obj["type"] = json.RawMessage(`"input_image"`)
		obj["fleet_image_label"], _ = json.Marshal(label)
		return true
	}
	obj["type"] = json.RawMessage(`"text"`)
	obj["text"], _ = json.Marshal(label)
	return true
}

func fleetImageLabel(media, data string) string {
	size := (len(strings.TrimRight(data, "=")) * 6) / 8
	return fmt.Sprintf("[Image: %s, %d bytes]", media, size)
}

func fleetJSONString(raw json.RawMessage) string {
	if len(raw) == 0 || raw[0] != '"' {
		return ""
	}
	var text string
	_ = json.Unmarshal(raw, &text)
	return text
}

func fleetImageDataURL(value string) (string, string, bool) {
	header, data, ok := strings.Cut(value, ",")
	media := strings.TrimSuffix(strings.TrimPrefix(header, "data:"), ";base64")
	return media, data, ok && strings.HasPrefix(header, "data:image/") && strings.HasSuffix(header, ";base64")
}

func fleetGeneratedImageMedia(data string) string {
	if len(data) < 16 {
		return ""
	}
	start, err := base64.StdEncoding.DecodeString(data[:16])
	if err != nil {
		return ""
	}
	switch {
	case bytes.HasPrefix(start, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(start, []byte("\xff\xd8\xff")):
		return "image/jpeg"
	case bytes.HasPrefix(start, []byte("GIF8")):
		return "image/gif"
	case bytes.HasPrefix(start, []byte("RIFF")) && bytes.Equal(start[8:12], []byte("WEBP")):
		return "image/webp"
	}
	return ""
}
