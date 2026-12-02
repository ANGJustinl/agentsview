package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/fleet"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/remotesync"
)

type messageImageInput struct {
	ID      string `path:"id"`
	Ordinal int    `path:"ordinal" minimum:"0"`
	Index   int    `path:"index" minimum:"0" doc:"Zero-based image index within this message"`
}

func (*messageImageInput) Resolve(ctx huma.Context) []error {
	switch {
	case ctx.Method() != http.MethodGet:
		return []error{huma.ErrorWithHeaders(apiError(http.StatusMethodNotAllowed, "use GET to read an image"), http.Header{"Allow": {"GET"}, "Cache-Control": {"no-store"}})}
	case strings.Contains(strings.ToLower(ctx.Header("Sec-Purpose")), "prefetch"), strings.EqualFold(ctx.Header("Purpose"), "prefetch"):
		return []error{huma.ErrorWithHeaders(apiError(http.StatusPreconditionFailed, "image requires an explicit request"), http.Header{"Cache-Control": {"no-store"}})}
	}
	return nil
}

// Both the public links and their targets are enumerated from the same row.
// Paths from a browser are never used to select a file.
func visitMessageImages(m *db.Message, markdown bool, link func(source string, fromMarkdown bool) string) {
	before := len(m.Content)
	if m.Role == "user" {
		m.Content = parser.RenderSourceImageLinks(m.Content, func(p string) string { return link(p, false) })
	}
	for i := range m.ToolCalls {
		call := &m.ToolCalls[i]
		var source string
		switch call.ToolName {
		case "view_image", "functions.view_image":
			source = gjson.Get(call.InputJSON, "path").Str
		case "Read":
			source = gjson.Get(call.InputJSON, "file_path").Str
		}
		if parser.IsSourceImagePath(source) {
			call.SourceImageURL = link(source, false)
		}
	}
	// Append Markdown images after the original coordinates so existing tool
	// links keep their indices, including when a reply contains both.
	if markdown && (m.Role == "assistant" || m.Role == "user") {
		m.Content = renderMarkdownImageLinks(m.Content, func(p string) string { return link(p, true) })
	}
	m.ContentLength += len(m.Content) - before
}

func (s *Server) renderMessageImageLinks(ctx context.Context, sessionID string, messages []db.Message) error {
	markdown := false
	for i := range messages {
		if strings.Contains(messages[i].Content, "![") {
			session, err := s.db.GetSession(ctx, sessionID)
			if err != nil {
				return err
			}
			markdown = session != nil && imageProvider(parser.AgentType(session.Agent))
			break
		}
	}
	for i := range messages {
		m := &messages[i]
		index := 0
		visitMessageImages(m, markdown, func(string, bool) string {
			href := fmt.Sprintf("%s/api/v1/sessions/%s/messages/%d/images/%d", s.basePath, url.PathEscape(sessionID), m.Ordinal, index)
			index++
			return href
		})
	}
	return nil
}

type messageImageOutput struct {
	ContentType        string `header:"Content-Type"`
	ContentDisposition string `header:"Content-Disposition"`
	NoSniff            string `header:"X-Content-Type-Options"`
	CacheControl       string `header:"Cache-Control"`
	Body               func(huma.Context)
}

var (
	errImageAmbiguous   = errors.New("ambiguous source device")
	errImageNotEnrolled = errors.New("source device is not enrolled for images")
)

func imageError(err error) error {
	status, code, msg := http.StatusNotFound, "image_unavailable", "original image unavailable"
	switch {
	case errors.Is(err, os.ErrNotExist):
		code, msg = "image_not_found", "original image no longer exists"
	case errors.Is(err, fleet.ErrImageDenied):
		status, code, msg = http.StatusForbidden, "image_not_allowed", "image outside device sharing policy"
	case errors.Is(err, errImageOffline):
		status, code, msg = http.StatusServiceUnavailable, "device_offline", "source device offline"
	case errors.Is(err, errImageBusy):
		status, code, msg = http.StatusConflict, "device_busy", "source device is serving another image"
	case errors.Is(err, errImageTimeout):
		status, code, msg = http.StatusGatewayTimeout, "device_timeout", "source device did not answer"
	case errors.Is(err, errImagePaused):
		status, code, msg = http.StatusForbidden, "collection_paused", "device or source collection is paused"
	case errors.Is(err, errImageAmbiguous):
		status, code, msg = http.StatusConflict, "image_source_ambiguous", "more than one source device"
	case errors.Is(err, errImageNotEnrolled):
		code, msg = "device_not_enrolled", "source device is not enrolled for images"
	}
	return huma.ErrorWithHeaders(apiErrorWithCode(status, code, msg), http.Header{"Cache-Control": {"no-store"}})
}

func (s *Server) humaMessageImage(ctx context.Context, in *messageImageInput) (*messageImageOutput, error) {
	session, err := s.db.GetSessionFull(ctx, in.ID)
	if err != nil {
		return nil, serverError(err)
	}
	if session == nil || session.DeletedAt != nil {
		return nil, imageError(nil)
	}
	messages, err := s.db.GetMessages(ctx, in.ID, in.Ordinal, 1, true)
	if err != nil {
		return nil, serverError(err)
	}
	if len(messages) == 0 || messages[0].Ordinal != in.Ordinal {
		return nil, imageError(nil)
	}
	index := 0
	var source string
	var fromMarkdown bool
	visitMessageImages(&messages[0], imageProvider(parser.AgentType(session.Agent)), func(p string, md bool) string {
		if index == in.Index {
			source = p
			fromMarkdown = md
		}
		index++
		return ""
	})
	if source == "" {
		return nil, imageError(nil)
	}
	image, err := s.openMessageImage(ctx, session, source, fromMarkdown)
	if err != nil {
		return nil, err
	}
	return &messageImageOutput{ContentType: image.Type, NoSniff: "nosniff", CacheControl: "no-store", Body: func(hctx huma.Context) {
		defer image.Body.Close()
		// Closing the pipe on disconnect releases a worker upload even when
		// its next chunk has not arrived yet.
		stop := context.AfterFunc(hctx.Context(), func() { _ = image.Body.Close() })
		defer stop()
		_, w := humago.Unwrap(hctx)
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(45 * time.Second))
		hctx.SetHeader("Content-Length", strconv.FormatInt(image.Size, 10))
		_, _ = io.CopyN(hctx.BodyWriter(), image.Body, image.Size)
	}}, nil
}

func imageProvider(agent parser.AgentType) bool {
	switch agent {
	case parser.AgentCodex, parser.AgentTraeX, parser.AgentAugureCode, parser.AgentInterpreter,
		parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate:
		return true
	default:
		return false
	}
}

func (s *Server) openMessageImage(ctx context.Context, session *db.Session, source string, fromMarkdown bool) (*fleet.OriginalImage, error) {
	agent := parser.AgentType(session.Agent)
	cfg := s.ingestionConfig()
	if !imageProvider(agent) {
		return nil, imageError(nil)
	}
	if cfg.AgentDisabled(agent) {
		return nil, imageError(errImagePaused)
	}
	aliases, err := s.machineAliases(ctx)
	if err != nil {
		return nil, serverError(err)
	}
	local := s.localMachineName()
	machine := fleetMachineKey(session.Machine, aliases)
	if len(session.SourceMachines) > 0 {
		// Hosted raw provenance identifies contributing devices. A shared
		// session alone does not attribute a particular attachment to one.
		machine = fleetMachineKey(session.SourceMachines[0], aliases)
		for _, key := range session.SourceMachines[1:] {
			if fleetMachineKey(key, aliases) != machine {
				return nil, imageError(errImageAmbiguous)
			}
		}
	} else {
		if s.db.ReadOnly() || s.version.ArchiveOnly {
			return nil, imageError(nil)
		}
		owner := nativeImageSourceOwner(cfg, agent, local, session.FilePath)
		if (owner != "" && fleetMachineKey(owner, aliases) != machine) || machine == "" {
			return nil, imageError(nil)
		}
		if owner != "" && local != "" && machine == fleetMachineKey(local, aliases) {
			name, err := fleet.OriginalPath(source, session.Cwd)
			if err != nil {
				return nil, imageError(err)
			}
			root := filepath.Dir(name)
			if fromMarkdown {
				// Prose alone cannot grant access to another project on the hub.
				root = session.Cwd
				if root == "" || !filepath.IsAbs(root) || filepath.Dir(filepath.Clean(root)) == filepath.Clean(root) {
					return nil, imageError(fleet.ErrImageDenied)
				}
			}
			img, err := fleet.OpenOriginalImage(ctx, name, []string{root})
			if err != nil {
				return nil, imageError(err)
			}
			return img, nil
		}
	}
	store := s.fleetStore(ctx)
	enrolled, err := store.Enrolled(ctx)
	if err != nil {
		return nil, serverError(err)
	}
	var id, digest string
	for key, identity := range enrolled {
		if s.fleetDeviceMachine(key, aliases) != machine {
			continue
		}
		if id != "" {
			return nil, imageError(errImageAmbiguous)
		}
		id, digest = key, identity.Digest
	}
	if id == "" {
		return nil, imageError(errImageNotEnrolled)
	}
	if len(session.SourceMachines) == 0 && nativeImageSourceOwner(cfg, agent, local, session.FilePath) == "" {
		roots, err := store.LegacySourceRoots(ctx, id, string(agent))
		if err != nil {
			return nil, serverError(err)
		}
		roots = append(roots, remotesync.FleetMirror(cfg.DataDir, id, agent))
		if session.FilePath == nil || !watchPathWithinRoots(*session.FilePath, roots) {
			return nil, imageError(nil)
		}
	}
	img, err := s.imageRelay.fetch(ctx, id, digest, string(agent), source, session.Cwd, func() bool {
		return s.fleetAllowed(ctx, id, string(agent), "")
	})
	if err != nil {
		return nil, imageError(err)
	}
	return img, nil
}

// The most specific configured inbox owns its transcripts. An upload's
// self-reported machine alone cannot authorize reading from that device.
func nativeImageSourceOwner(cfg config.Config, agent parser.AgentType, local string, file *string) string {
	if file == nil || !filepath.IsAbs(*file) || unsafeWindowsWatchPath(*file) ||
		watchPathWithinRoots(*file, []string{filepath.Join(cfg.DataDir, "uploads")}) {
		return ""
	}
	var matched string
	for _, root := range cfg.ConfiguredDirs(agent) {
		if len(root) > len(matched) && filepath.IsAbs(root) && !unsafeWindowsWatchPath(root) && watchPathWithinRoots(*file, []string{root}) {
			matched = root
		}
	}
	if matched == "" {
		return ""
	}
	if owner := cfg.SourceMachines[agent][matched]; owner != "" {
		return owner
	}
	return local
}
