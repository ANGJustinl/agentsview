package server

import (
	"context"
	"net/http"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/fleet"
)

type controlSessionInput struct {
	Session string `json:"session_id" jsonschema:"Archived session ID"`
}

type controlHistoryInput struct {
	controlSessionInput
	From int `json:"from,omitempty" jsonschema:"Start at this message ordinal"`
}

func (s *Server) controlHistory(ctx context.Context, id, transport string, from int) ([]db.Message, error) {
	targets, _, err := s.controlTargets(ctx, id)
	if err != nil {
		return nil, err
	}
	var messages []db.Message
	err = s.controlOperation(ctx, false, transport, "read", func(_ *fleet.ControlState, t fleet.ControlToken, _ string) error {
		allowed := t.ID == ""
		for _, target := range targets {
			allowed = allowed || t.Permits("read", target)
		}
		if !allowed {
			return fleet.ErrControlDenied
		}
		if t.Device != "" {
			session, err := s.db.GetSession(ctx, id)
			if err != nil {
				return err
			}
			aliases, err := s.machineAliases(ctx)
			if err != nil {
				return err
			}
			if session == nil || !controlOwnsTranscript(s.fleetDeviceMachine(t.Device, aliases), aliases, *session) {
				return fleet.ErrControlDenied
			}
		}
		var err error
		messages, err = s.db.GetMessages(ctx, id, max(from, 0), 40, true)
		return err
	})
	return messages, err
}

type controlSessionSummary struct {
	ID           string  `json:"session_id"`
	Provider     string  `json:"provider"`
	Project      string  `json:"project"`
	Machine      string  `json:"machine"`
	Status       *string `json:"status,omitempty"`
	LastActivity *string `json:"last_activity,omitempty"`
}

type controlSessionPage struct {
	Sessions []controlSessionSummary `json:"sessions"`
	Cursor   string                  `json:"next_cursor,omitempty"`
}

func controlOwnsTranscript(machine string, aliases map[string]string, session db.Session) bool {
	if fleetMachineKey(session.Machine, aliases) != machine {
		return false
	}
	return !slices.ContainsFunc(session.SourceMachines, func(source string) bool {
		return fleetMachineKey(source, aliases) != machine
	})
}

func (s *Server) controlSessions(ctx context.Context, transport, provider, cursor string) (controlSessionPage, error) {
	out := controlSessionPage{Sessions: []controlSessionSummary{}}
	err := s.controlOperation(ctx, false, transport, "read", func(_ *fleet.ControlState, token fleet.ControlToken, _ string) error {
		if token.ID != "" && !slices.Contains(token.Scopes, "read") {
			return fleet.ErrControlDenied
		}
		if (provider != "codex" && provider != "claude") || !s.controlProviderEnabled(provider) {
			return fleet.ErrControlMissing
		}
		f := db.SessionFilter{Agent: provider, Cursor: cursor, Limit: 40, ExcludeAutomated: true}
		var aliases map[string]string
		if token.Project != "" {
			f.ProjectLabels = []string{token.Project}
		}
		if token.Device != "" {
			var err error
			aliases, err = s.machineAliases(ctx)
			if err != nil {
				return err
			}
			f.Machine = s.fleetDeviceMachine(token.Device, aliases)
		}
		page, err := s.db.ListSessions(ctx, f)
		if err != nil {
			return err
		}
		for _, session := range page.Sessions {
			if (token.Project != "" && token.Project != session.Project) ||
				(token.Device != "" && !controlOwnsTranscript(f.Machine, aliases, session)) {
				continue
			}
			out.Sessions = append(out.Sessions, controlSessionSummary{session.ID, session.Agent, session.Project, session.Machine, session.TerminationStatus, session.EndedAt})
		}
		out.Cursor = page.NextCursor
		return nil
	})
	return out, err
}

func (s *Server) registerControlMCP(route func(string, http.HandlerFunc)) {
	mcpServer := mcp.NewServer(&mcp.Implementation{Name: "agentsview-session-control", Version: "1"}, nil)
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}
	mcp.AddTool(mcpServer, &mcp.Tool{Name: "session_attention", Description: "Read changed Desk attention events or locate one by ID.", Annotations: readOnly},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			ID      string  `json:"id,omitempty"`
			Session string  `json:"session_id,omitempty"`
			After   *uint64 `json:"after,omitempty"`
		}) (*mcp.CallToolResult, attentionPage, error) {
			out, err := s.controlAttention(ctx, "mcp", in.ID, in.Session, in.After)
			return nil, out, err
		})
	mcp.AddTool(mcpServer, &mcp.Tool{Name: "acknowledge_session_failure", Description: "Mark one failed turn as seen in Desk."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			ID string `json:"id"`
		}) (*mcp.CallToolResult, struct{}, error) {
			return nil, struct{}{}, s.acknowledgeAttention(ctx, "mcp", in.ID)
		})
	mcpServer.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, req)
			if list, ok := result.(*mcp.ListToolsResult); ok {
				scopes, _ := ctx.Value(controlAgentScopes).([]string)
				list.Tools = slices.DeleteFunc(slices.Clone(list.Tools), func(tool *mcp.Tool) bool {
					scope := "read"
					switch tool.Name {
					case "resume_session":
						scope = "resume"
					case "decide_session_approval", "acknowledge_session_failure":
						scope = "approve"
					}
					return !slices.Contains(scopes, scope)
				})
			}
			return result, err
		}
	})
	mcp.AddTool(mcpServer, &mcp.Tool{Name: "list_control_sessions", Description: "Find recent Codex or Claude sessions in the token's device and project scope.", Annotations: readOnly},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			Provider string `json:"provider" jsonschema:"codex or claude"`
			Cursor   string `json:"cursor,omitempty"`
		}) (*mcp.CallToolResult, controlSessionPage, error) {
			x, e := s.controlSessions(ctx, "mcp", in.Provider, in.Cursor)
			return nil, x, e
		})
	mcp.AddTool(mcpServer, &mcp.Tool{Name: "session_control", Description: "Read the targets, runs and approvals for an archived session.", Annotations: readOnly},
		func(ctx context.Context, _ *mcp.CallToolRequest, in controlSessionInput) (*mcp.CallToolResult, sessionControlView, error) {
			x, e := s.controlView(ctx, in.Session, "mcp")
			return nil, x, e
		})
	mcp.AddTool(mcpServer, &mcp.Tool{Name: "session_messages", Description: "Read up to 40 messages from an archived session.", Annotations: readOnly},
		func(ctx context.Context, _ *mcp.CallToolRequest, in controlHistoryInput) (*mcp.CallToolResult, struct {
			Messages []db.Message `json:"messages"`
		}, error) {
			x, e := s.controlHistory(ctx, in.Session, "mcp", in.From)
			return nil, struct {
				Messages []db.Message `json:"messages"`
			}{x}, e
		})
	mcp.AddTool(mcpServer, &mcp.Tool{Name: "resume_session", Description: "Queue one turn on the device that owns the archived session. Reuse the same idempotency key on retries."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			controlSessionInput
			fleet.TurnRequest
		}) (*mcp.CallToolResult, fleet.ControlRun, error) {
			x, e := s.controlEnqueue(ctx, in.Session, "mcp", in.TurnRequest)
			return nil, x, e
		})
	mcp.AddTool(mcpServer, &mcp.Tool{Name: "session_run", Description: "Read progress for a single resumed run.", Annotations: readOnly},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			ID    string `json:"run_id"`
			After int    `json:"after,omitempty"`
		}) (*mcp.CallToolResult, fleet.ControlRun, error) {
			x, e := s.controlRun(ctx, in.ID, "mcp", in.After)
			return nil, x, e
		})
	mcp.AddTool(mcpServer, &mcp.Tool{Name: "pending_session_approvals", Description: "List pending native approvals the token can read.", Annotations: readOnly},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, struct {
			Approvals []fleet.PendingControlApproval `json:"approvals"`
		}, error) {
			x, e := s.controlPending(ctx, "mcp")
			return nil, struct {
				Approvals []fleet.PendingControlApproval `json:"approvals"`
			}{x}, e
		})
	mcp.AddTool(mcpServer, &mcp.Tool{Name: "decide_session_approval", Description: "Decide one live native approval with allow or deny."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			ID       string `json:"approval_id"`
			Decision string `json:"decision"`
		}) (*mcp.CallToolResult, fleet.ControlApproval, error) {
			x, e := s.controlDecide(ctx, in.ID, "mcp", in.Decision)
			return nil, x, e
		})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpServer }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	route("POST "+controlMCPPath, func(w http.ResponseWriter, r *http.Request) {
		if r.Context().Value(controlAgentKey) == nil {
			http.Error(w, "Agent access token required", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
}
