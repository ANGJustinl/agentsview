package parser

import (
	"regexp"
	"strings"

	"github.com/tidwall/gjson"
)

// Desktop bridges that drive Claude Code forward a prompt carrying
// attachments as one plain string: a "Files mentioned by the user:" list, a
// fixed instruction line, then the typed text under "My request:". Each
// pasted image stays inline as an <image name=... path=...></image> tag
// because the bridge sends the image separately. Codex Desktop writes the
// same envelope with markdown headings, so both spellings are accepted.
var (
	claudeAttachmentHeaderRe = regexp.MustCompile(`^(?:# )?Files mentioned by the user:[ \t]*\r?\n`)
	claudeRequestMarkerRe    = regexp.MustCompile(`(?m)^(?:## )?My request(?: for Codex)?:[ \t]*\r?$`)
	claudeInlineImageTagRe   = regexp.MustCompile(`<image\s+name=(\[[^\]\r\n]*\]|[^\s>]+)[^>]*>\s*</image>`)
)

// stripClaudeAttachmentEnvelope returns the typed request from a bridge attachment envelope.
// Content that does not open with the envelope header, or has no request
// marker, is returned unchanged with ok=false, so a prompt that quotes the
// envelope is never rewritten.
func stripClaudeAttachmentEnvelope(content string) (request string, ok bool) {
	if !claudeAttachmentHeaderRe.MatchString(content) {
		return content, false
	}
	loc := claudeRequestMarkerRe.FindStringIndex(content)
	if loc == nil {
		return content, false
	}
	request = strings.TrimSpace(content[loc[1]:])
	if request == "" {
		return content, false
	}
	return request, true
}

func formatClaudeUserContent(text string) (string, bool) {
	return preprocessClaudeUserTextWithAttachments(text, func(request string) string {
		return claudeInlineImageTagRe.ReplaceAllStringFunc(request, func(tag string) string {
			image := attachmentImageTag.FindStringSubmatch(tag)
			if image == nil {
				return claudeInlineImageTagRe.ReplaceAllString(tag, "$1")
			}
			return sourceImageLink(image[1], image[2])
		})
	})
}

// A desktop bridge can send both a tag and its native image block. The tag
// owns the position and path; the corresponding pixel block adds no second image.
func claudeBridgeImageCount(blocks gjson.Result) int {
	count := 0
	blocks.ForEach(func(_, block gjson.Result) bool {
		if block.Get("type").Str == "text" {
			if request, ok := stripClaudeAttachmentEnvelope(strings.TrimSpace(block.Get("text").Str)); ok {
				count += len(claudeInlineImageTagRe.FindAllStringIndex(request, -1))
			}
		}
		return true
	})
	return count
}
