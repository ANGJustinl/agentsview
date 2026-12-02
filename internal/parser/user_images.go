package parser

import (
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/assets"
)

var attachmentImageTag = regexp.MustCompile(`<image\s+name=(\[[^\]\r\n]*\]|[^\s>]+)\s+path="([^"\r\n]+)"\s*>`)

// The archive retains a link destination, never an image or a request to read
// it. The HTTP reader replaces these destinations with message-scoped URLs.
const sourceImageScheme = "agentsview-source-image:"

var sourceImageDestination = regexp.MustCompile(`\]\(agentsview-source-image:([A-Za-z0-9._~%+$&=:@-]+)\)`)
var archivedUserImage = regexp.MustCompile(`!\[((?:\\.|[^\\\]\r\n])*)\]\(asset://[0-9a-f]{64}\.(?:png|jpg|gif|webp) "agentsview:click-to-load"\)`)

func sourceImageLink(name, source string) string {
	if name == "" {
		name = "Image"
	}
	name = strings.TrimSuffix(strings.TrimPrefix(name, "["), "]")
	name = strings.NewReplacer(`\`, `\\`, "[", `\[`, "]", `\]`, "\r", " ", "\n", " ").Replace(name)
	label := "[" + name + "]"
	if !IsSourceImagePath(source) {
		return label
	}
	return label + "(" + sourceImageScheme + url.PathEscape(source) + ")"
}

// IsSourceImagePath recognizes passive image filenames on the originating OS.
// No file needs to exist when the transcript is parsed.
func IsSourceImagePath(source string) bool {
	if source == "" || strings.HasPrefix(source, "data:") || strings.ContainsAny(source, "\x00\r\n") {
		return false
	}
	slash := strings.ReplaceAll(source, `\`, "/")
	if strings.HasPrefix(slash, "//") || strings.Contains(slash, "://") {
		return false
	}
	// Keep drive-qualified Windows paths portable. Reject other URI schemes,
	// drive-relative paths and alternate streams.
	rest := slash
	if len(rest) >= 3 && rest[1:3] == ":/" && (rest[0] >= 'A' && rest[0] <= 'Z' || rest[0] >= 'a' && rest[0] <= 'z') {
		rest = rest[2:]
	}
	_, supported := assets.MediaTypeForExt(strings.ToLower(path.Ext(rest)))
	return supported && !strings.Contains(rest, ":")
}

// RenderSourceImageLinks visits each archived attachment path in display
// order. The callback supplies a URL for a click, not an automatic image src.
func RenderSourceImageLinks(content string, link func(string) string) string {
	// Version 188 retained only a hash. A source that cannot be reparsed
	// has no original path to offer, even if the old asset still exists.
	if strings.Contains(content, ` "agentsview:click-to-load")`) {
		content = archivedUserImage.ReplaceAllStringFunc(content, func(match string) string {
			label := match[1 : strings.Index(match, "](asset://")+1]
			if label == "[]" {
				return "[Image]"
			}
			return label
		})
	}
	if !strings.Contains(content, sourceImageScheme) {
		return content
	}
	return sourceImageDestination.ReplaceAllStringFunc(content, func(match string) string {
		source, err := url.PathUnescape(match[len("]("+sourceImageScheme) : len(match)-1])
		if err != nil || !IsSourceImagePath(source) {
			return "]"
		}
		return "](" + link(source) + ")"
	})
}

// The input of a view_image step already records the original path. Preserve
// the order and contents of its other result blocks and skip the pixel payload.
func viewedImageOutput(output gjson.Result, raw string) string {
	if !output.IsArray() {
		return raw
	}
	var blocks []string
	changed := false
	output.ForEach(func(_, block gjson.Result) bool {
		switch block.Get("type").Str {
		case "input_image", "image_url", "image":
			blocks = append(blocks, `{"type":"text","text":"[Image]"}`)
			changed = true
		default:
			blocks = append(blocks, block.Raw)
		}
		return true
	})
	if !changed {
		return raw
	}
	return "[" + strings.Join(blocks, ",") + "]"
}
