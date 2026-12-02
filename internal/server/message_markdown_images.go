package server

import (
	"net/url"
	"strings"

	"github.com/yuin/goldmark/v2/ast"
	markdown "github.com/yuin/goldmark/v2/parser"
	"go.kenn.io/agentsview/internal/parser"
)

var imageMarkdown = markdown.New()

// Reply images often use the original filename directly in Markdown. Turn
// real image nodes into ordinary on-demand links while retaining the rest of
// the Markdown verbatim. Code examples and remote image URLs are left alone.
func renderMarkdownImageLinks(content string, link func(string) string) string {
	if !strings.Contains(content, "![") {
		return content
	}
	src := []byte(content)
	var out strings.Builder
	last := 0
	_ = ast.Walk(imageMarkdown.Parse(src), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		img, ok := node.(*ast.Image)
		if !entering || !ok {
			return ast.WalkContinue, nil
		}
		source := markdownImagePath(img.Destination.Value(src))
		if source == "" {
			return ast.WalkSkipChildren, nil
		}
		start := img.Pos()
		dest := img.Destination.Index()
		from, to := dest.Start, dest.Stop
		if ref := img.Reference; ref != nil {
			// Rewrite the use, never the definition. A definition may also
			// be shared by ordinary links or other images.
			indices := ref.Value.Indices()
			if len(indices) == 0 {
				return ast.WalkSkipChildren, nil
			}
			to = indices[len(indices)-1].Stop + 1
			from = indices[0].Start - 1
			if ref.ReferenceLinkKind == ast.ReferenceLinkKindShortcut {
				from = to
			}
		}
		if start < last || from <= start || to < from || to > len(content) || !strings.HasPrefix(content[start:], "![") {
			return ast.WalkSkipChildren, nil
		}
		out.WriteString(content[last:start])
		label := content[start+1 : from]
		if strings.HasPrefix(label, "[]") {
			out.WriteString("[Image]")
			label = label[2:]
		}
		out.WriteString(label)
		href := link(source)
		if img.Reference != nil {
			href = "(" + href + ")"
		}
		out.WriteString(href)
		last = to
		return ast.WalkSkipChildren, nil
	})
	if last == 0 {
		return content
	}
	out.WriteString(content[last:])
	return out.String()
}

func markdownImagePath(destination string) string {
	source, err := url.PathUnescape(destination)
	if err != nil {
		source = destination // A local filename can contain a literal percent sign.
	}
	if strings.HasPrefix(strings.ToLower(destination), "file:") {
		u, err := url.Parse(destination)
		if err != nil || u.User != nil || u.Host != "" && !strings.EqualFold(u.Host, "localhost") || u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" || !strings.HasPrefix(u.Path, "/") {
			return ""
		}
		source = u.Path
		if len(source) >= 4 && source[2:4] == ":/" {
			source = source[1:] // file:///C:/...
		}
	}
	if !parser.IsSourceImagePath(source) {
		return ""
	}
	return source
}
