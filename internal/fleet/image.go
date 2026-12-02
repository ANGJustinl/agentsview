package fleet

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/assets"
)

// The device opens one outbound control stream. Only a clicked reference
// produces a request and a separate, length-delimited result upload.
const (
	ImageRequestsPath = "/api/v1/fleet/image-requests"
	ImageResultPath   = "/api/v1/fleet/image-result"
	ImageIDHeader     = "X-Image-Request-ID"
	ImageStatusHeader = "X-Image-Status"
	MaxImageBytes     = 16 << 20
)

type ImageRequest struct {
	ID   string `json:"id"`
	Path string `json:"path"`
	Cwd  string `json:"cwd,omitempty"`
}

type OriginalImage struct {
	Body io.ReadCloser
	Type string
	Size int64
}

var (
	ErrImageDenied = errors.New("image outside approved directories")
	ErrImageFormat = errors.New("unsupported image")
)

func localFileSyntax(p string) bool {
	s := strings.ReplaceAll(p, `\`, "/")
	// A drive letter is the only permitted colon. UNC, device namespaces,
	// alternate streams and URLs are not local image references.
	if len(s) >= 3 && s[1:3] == ":/" && filepath.VolumeName(p) != "" {
		s = s[2:]
	}
	return s != "" && !strings.HasPrefix(s, "//") && !strings.HasPrefix(strings.ToLower(s), "/device/") &&
		!strings.HasPrefix(s, "/??/") && !strings.ContainsAny(s, ":\x00\r\n")
}

// OriginalPath resolves relative names on the originating machine only.
func OriginalPath(name, cwd string) (string, error) {
	if !localFileSyntax(name) {
		return "", ErrImageDenied
	}
	if !filepath.IsAbs(name) {
		if !filepath.IsLocal(name) || strings.HasPrefix(name, "/") || strings.HasPrefix(name, `\`) ||
			!filepath.IsAbs(cwd) || !localFileSyntax(cwd) {
			return "", ErrImageDenied
		}
		name = filepath.Join(cwd, name)
	}
	return filepath.Clean(name), nil
}

// OpenOriginalImage confines lookups, including symlinks in intermediate
// directories, to an operator-approved root. It reads only the signature here.
func OpenOriginalImage(ctx context.Context, name string, roots []string) (*OriginalImage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(name) || !localFileSyntax(name) {
		return nil, ErrImageDenied
	}
	media, ok := assets.MediaTypeForExt(strings.ToLower(filepath.Ext(name)))
	if !ok {
		return nil, ErrImageFormat
	}
	for _, dir := range roots {
		if !filepath.IsAbs(dir) || !localFileSyntax(dir) {
			continue
		}
		rel, err := filepath.Rel(dir, name)
		if err != nil || !filepath.IsLocal(rel) || rel == "." {
			continue
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		info, err := root.Lstat(rel)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > MaxImageBytes {
			return nil, ErrImageFormat
		}
		f, err := root.Open(rel)
		if err != nil {
			return nil, err
		}
		opened, err := f.Stat()
		if err != nil || !os.SameFile(info, opened) || opened.Size() != info.Size() {
			f.Close()
			return nil, ErrImageFormat
		}
		var signature [512]byte
		head := signature[:min(info.Size(), int64(len(signature)))]
		if _, err := io.ReadFull(f, head); err != nil || http.DetectContentType(head) != media {
			f.Close()
			return nil, ErrImageFormat
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			f.Close()
			return nil, err
		}
		return &OriginalImage{Body: f, Type: media, Size: info.Size()}, nil
	}
	return nil, ErrImageDenied
}
