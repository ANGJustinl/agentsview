package server

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/fleet"
	"go.kenn.io/agentsview/internal/parser"
)

const (
	controlAgentKey    contextKey = 28
	controlAgentScopes contextKey = 29
	controlMCPPath                = "/api/v1/control/mcp"
	controlTokensPath             = "/api/v1/control/tokens"
)

// Worker presence is independent of archive collection and expires when the
// control process stops polling. No worker check-in writes the control store.
type controlRuntime struct {
	mu        sync.Mutex
	workers   map[string]controlPresence
	approvals map[string]time.Time
	wake      chan struct{}
	notify    chan struct{}
}

type controlPresence struct {
	providers []string
	lastSeen  time.Time
	active    int
}

func (c *controlRuntime) poll(device string, providers []string, active int) <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.workers == nil {
		c.workers = make(map[string]controlPresence)
	}
	now := time.Now()
	for id, worker := range c.workers {
		if now.Sub(worker.lastSeen) > time.Minute {
			delete(c.workers, id)
		}
	}
	c.workers[device] = controlPresence{providers: providers, lastSeen: now, active: active}
	if c.wake == nil {
		c.wake = make(chan struct{})
	}
	return c.wake
}

func (c *controlRuntime) signal() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.wake != nil {
		close(c.wake)
		c.wake = nil
	}
}

func (c *controlRuntime) online(target fleet.ControlTarget) bool {
	online, _ := c.status(target)
	return online
}

func (c *controlRuntime) status(target fleet.ControlTarget) (bool, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	worker := c.workers[target.Device]
	return time.Since(worker.lastSeen) < time.Minute && slices.Contains(worker.providers, target.Provider), worker.active
}

func (c *controlRuntime) touchApproval(id string, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.approvals == nil {
		c.approvals = make(map[string]time.Time)
	}
	for key, lastSeen := range c.approvals {
		if now.Sub(lastSeen) > 15*time.Second {
			delete(c.approvals, key)
		}
	}
	c.approvals[id] = now
}

func (c *controlRuntime) approvalLive(id string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return now.Sub(c.approvals[id]) < 15*time.Second
}

func WithHostedControl(store fleet.ControlStore) Option {
	return func(s *Server) { s.hostedControl = &store }
}

func (s *Server) controlStore() *fleet.ControlStore {
	if s.hostedControl != nil {
		return s.hostedControl
	}
	if local, ok := s.db.(*db.DB); ok && !local.ReadOnly() {
		return &fleet.ControlStore{Load: local.LoadPersonalControl, Save: local.SavePersonalControl}
	}
	return nil
}

func isControlReadWritePath(p string) bool {
	if p == controlMCPPath || p == "/api/v1/approvals" || p == "/api/v1/control/sessions" || strings.HasPrefix(p, "/api/v1/runs/") || strings.HasPrefix(p, "/api/v1/control/history/") ||
		p == controlAttentionPath || strings.HasPrefix(p, controlAttentionPath+"/") {
		return true
	}
	if strings.HasPrefix(p, "/api/v1/approvals/") && strings.HasSuffix(p, "/decision") {
		return true
	}
	if id, op, ok := strings.Cut(strings.TrimPrefix(p, "/api/v1/sessions/"), "/"); strings.HasPrefix(p, "/api/v1/sessions/") && ok && id != "" {
		return op == "control" || op == "turns" || op == "wrist"
	}
	return false
}

func isDeviceControl(r *http.Request) bool {
	return (r.Method == http.MethodPost && (r.URL.Path == fleet.ControlPollPath || r.URL.Path == fleet.ControlUpdatePath || r.URL.Path == fleet.ControlNativePath || r.URL.Path == "/api/v1/fleet/control/observe")) ||
		(r.Method == http.MethodGet && r.URL.Path == "/api/v1/fleet/control/decision")
}

func (s *Server) authenticateControl(w http.ResponseWriter, r *http.Request, next http.Handler) bool {
	secret, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	ctx := r.Context()
	if isDeviceControl(r) {
		if !s.fleetStore(ctx).Authorized(r.Header.Get("X-Device-ID"), secret) {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return true
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, ctxKeyRemoteAuth, true)))
		return true
	}
	if !strings.HasPrefix(secret, fleet.ControlTokenPrefix) || !isControlReadWritePath(r.URL.Path) {
		return false
	}
	store := s.controlStore()
	if store == nil {
		http.NotFound(w, r)
		return true
	}
	var token fleet.ControlToken
	err := store.Use(ctx, false, func(state *fleet.ControlState) error {
		var err error
		token, err = state.Authenticate(secret, time.Now().UTC())
		return err
	})
	if err != nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return true
	}
	ctx = context.WithValue(ctx, controlAgentKey, secret)
	ctx = context.WithValue(ctx, controlAgentScopes, token.Scopes)
	ctx = context.WithValue(ctx, ctxKeyRemoteAuth, true)
	next.ServeHTTP(w, r.WithContext(ctx))
	return true
}

func controlJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func controlError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, fleet.ErrControlMissing):
		status = http.StatusNotFound
	case errors.Is(err, fleet.ErrControlDenied):
		status = http.StatusForbidden
	case errors.Is(err, fleet.ErrControlConflict):
		status = http.StatusConflict
	}
	controlJSON(w, status, map[string]string{"error": http.StatusText(status)})
}

func readControlBody(w http.ResponseWriter, r *http.Request, data any) bool {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") ||
		json.NewDecoder(http.MaxBytesReader(w, r.Body, 32768)).Decode(data) != nil {
		controlJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid JSON request"})
		return false
	}
	return true
}

func (s *Server) controlReady(w http.ResponseWriter, r *http.Request) bool {
	if s.controlStore() == nil {
		http.NotFound(w, r)
		return false
	}
	if isDeviceControl(r) {
		return true
	}
	_, agent := r.Context().Value(controlAgentKey).(string)
	bearer, _ := r.Context().Value(ctxKeyHubBearer).(bool)
	if !agent && !bearer && !(isLocalhostRequest(r) && !s.ConfigSnapshot().RequireAuth) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return false
	}
	if isControlReadWritePath(r.URL.Path) && !s.ConfigSnapshot().PageEnabled("desk") {
		http.NotFound(w, r)
		return false
	}
	return true
}

// controlOperation checks the token again under the same state lock used to
// apply the decision, so revoking a token fences all subsequent operations.
func (s *Server) controlOperation(ctx context.Context, write bool, transport, op string, fn func(*fleet.ControlState, fleet.ControlToken, string) error) error {
	store := s.controlStore()
	if store == nil {
		return fleet.ErrControlMissing
	}
	secret, _ := ctx.Value(controlAgentKey).(string)
	var outcome error
	err := store.Use(ctx, write || secret != "", func(state *fleet.ControlState) error {
		now := time.Now().UTC()
		var token fleet.ControlToken
		actor := "operator"
		if secret != "" {
			var err error
			token, err = state.Authenticate(secret, now)
			if err != nil {
				return err
			}
			actor = "agent:" + token.ID
		}
		outcome = fn(state, token, actor)
		if secret != "" {
			state.Count(token.ID, transport, op, outcome != nil, now)
		} else if outcome != nil {
			return outcome
		}
		return nil
	})
	return errors.Join(err, outcome)
}

type sessionControlView struct {
	Targets      []controlTargetView            `json:"targets"`
	Runs         []fleet.ControlRun             `json:"runs"`
	Approvals    []fleet.PendingControlApproval `json:"approvals"`
	Status       string                         `json:"status"`
	WristEnabled bool                           `json:"wrist_enabled"`
}

type controlTargetView struct {
	fleet.ControlTarget
	Online bool `json:"online"`
	Active int  `json:"active"`
}

func (s *Server) controlProviderEnabled(provider string) bool {
	return !s.ConfigSnapshot().AgentDisabled(parser.AgentType(provider))
}

func (s *Server) controlProviders(ctx context.Context, device string) ([]string, error) {
	state, err := s.fleetStore(ctx).Snapshot()
	if err != nil {
		return nil, err
	}
	_, policy := state.Policy(device, s.fleetProviderAllowed(), false)
	return policy.Providers, nil
}

func controlArchiveBusy(status string) bool {
	return status == "active" || status == "running" || status == "interrupted" ||
		status == string(parser.TerminationToolCallPending) || status == string(parser.TerminationTruncated)
}

func (s *Server) controlTargets(ctx context.Context, id string) ([]fleet.ControlTarget, string, error) {
	session, err := s.db.GetSession(ctx, id)
	if err != nil {
		return nil, "", err
	}
	if session == nil || session.DeletedAt != nil {
		return nil, "", fleet.ErrControlMissing
	}
	agent := parser.AgentType(session.Agent)
	if s.ConfigSnapshot().AgentDisabled(agent) {
		return nil, "", fleet.ErrControlMissing
	}
	status := ""
	if session.TerminationStatus != nil {
		status = *session.TerminationStatus
	}
	ids, err := s.fleetStore(ctx).Enrolled(ctx)
	if err != nil {
		return nil, "", err
	}
	aliases, err := s.machineAliases(ctx)
	if err != nil {
		return nil, "", err
	}
	sourceMachines := session.SourceMachines
	if len(sourceMachines) == 0 {
		sourceMachines = []string{session.Machine}
	}
	native := session.SourceSessionID
	if native == "" {
		native = strings.TrimPrefix(session.ID, session.Agent+":")
	}
	if provider, ok := s.db.(db.ProviderResumeIdentityStore); ok {
		native, err = provider.GetProviderResumeID(ctx, session.ID)
		if err != nil {
			return nil, "", err
		}
	}
	if agent == parser.AgentCodex {
		native = parser.CodexThreadIDFromSessionKey(native)
	}
	if agent == parser.AgentClaude {
		native = parser.BaseSessionID(native)
	}
	targets := []fleet.ControlTarget{}
	for device := range ids {
		if !slices.ContainsFunc(sourceMachines, func(m string) bool { return fleetMachineKey(m, aliases) == s.fleetDeviceMachine(device, aliases) }) {
			continue
		}
		targets = append(targets, fleet.ControlTarget{Session: id, NativeID: native, Device: device, Provider: session.Agent, Project: session.Project, Cwd: session.Cwd})
	}
	slices.SortFunc(targets, func(a, b fleet.ControlTarget) int { return strings.Compare(a.Device, b.Device) })
	return targets, status, nil
}

func (s *Server) controlView(ctx context.Context, id, transport string) (sessionControlView, error) {
	view := sessionControlView{Targets: []controlTargetView{}, Runs: []fleet.ControlRun{}, Approvals: []fleet.PendingControlApproval{}}
	view.WristEnabled = s.wristPublisher != nil && ctx.Value(controlAgentKey) == nil
	targets, status, err := s.controlTargets(ctx, id)
	if err != nil {
		return view, err
	}
	view.Status = status
	err = s.controlOperation(ctx, false, transport, "read", func(st *fleet.ControlState, t fleet.ControlToken, _ string) error {
		for _, target := range targets {
			if t.Permits("read", target) {
				online, active := s.controlRuntime.status(target)
				view.Targets = append(view.Targets, controlTargetView{target, online, active})
			}
		}
		if t.ID != "" && len(view.Targets) == 0 {
			return fleet.ErrControlDenied
		}
		for _, r := range st.Runs {
			if r.Session == id && t.Permits("read", r.ControlTarget) {
				view.Runs = append(view.Runs, r)
			}
		}
		slices.SortFunc(view.Runs, func(a, b fleet.ControlRun) int { return b.Updated.Compare(a.Updated) })
		view.Runs = view.Runs[:min(len(view.Runs), 20)]
		now := time.Now()
		for _, a := range st.Approvals {
			if r, ok := st.Runs[a.Run]; ok && r.Session == id && t.Permits("read", r.ControlTarget) {
				if (a.State == "pending" || a.State == "decided") && !now.Before(a.Expires) {
					a.State = "expired"
				}
				if slices.ContainsFunc(view.Runs, func(run fleet.ControlRun) bool { return run.ID == r.ID }) {
					view.Approvals = append(view.Approvals, s.controlApprovalView(a, r, t, now))
				}
			}
		}
		slices.SortFunc(view.Approvals, func(a, b fleet.PendingControlApproval) int { return b.Expires.Compare(a.Expires) })
		return nil
	})
	if err == nil && len(view.Runs) > 0 {
		view.Runs[0] = s.controlMessageLink(ctx, view.Runs[0])
	}
	return view, err
}

// Link the first indexed user message after the recorded archive position only
// if its content matches the queued prompt.
func (s *Server) controlMessageLink(ctx context.Context, run fleet.ControlRun) fleet.ControlRun {
	if run.AfterOrdinal == nil || run.State != "succeeded" || run.Prompt == "" {
		return run
	}
	messages, err := s.db.GetMessagesWindow(ctx, run.Session, db.MessageWindow{
		From: new(*run.AfterOrdinal + 1), Limit: 1, Asc: true, Roles: []string{"user"},
	})
	if err == nil && len(messages) == 1 && strings.TrimSpace(messages[0].Content) == strings.TrimSpace(run.Prompt) {
		run.MessageOrdinal = &messages[0].Ordinal
	}
	return run
}

func (s *Server) controlTailOrdinal(ctx context.Context, session string) (int, error) {
	tail, err := s.db.GetMessages(ctx, session, math.MaxInt32, 1, false)
	if err != nil {
		return -1, err
	}
	if len(tail) == 0 {
		return -1, nil
	}
	return tail[0].Ordinal, nil
}

func (s *Server) controlEnqueue(ctx context.Context, id, transport string, req fleet.TurnRequest) (fleet.ControlRun, error) {
	var run fleet.ControlRun
	queued := false
	err := s.controlOperation(ctx, true, transport, "resume", func(st *fleet.ControlState, t fleet.ControlToken, actor string) error {
		var err error
		run, err = st.Retry(id, req, actor)
		if err != nil {
			return err
		}
		if run.ID != "" {
			if !s.controlProviderEnabled(run.Provider) || !t.Permits("resume", run.ControlTarget) {
				return fleet.ErrControlDenied
			}
			return nil
		}
		targets, status, err := s.controlTargets(ctx, id)
		if err != nil {
			return err
		}
		if controlArchiveBusy(status) {
			return fleet.ErrControlConflict
		}
		if req.Device != "" {
			targets = slices.DeleteFunc(targets, func(t fleet.ControlTarget) bool { return t.Device != req.Device })
		}
		if len(targets) != 1 || targets[0].Cwd == "" || targets[0].NativeID == "" {
			return fleet.ErrControlConflict
		}
		target := targets[0]
		if !t.Permits("resume", target) {
			return fleet.ErrControlDenied
		}
		if !s.controlRuntime.online(target) {
			return fleet.ErrControlConflict
		}
		providers, err := s.controlProviders(ctx, target.Device)
		if err != nil {
			return err
		}
		if !slices.Contains(providers, target.Provider) {
			return fleet.ErrControlConflict
		}
		ordinal, err := s.controlTailOrdinal(ctx, id)
		if err != nil {
			return err
		}
		run, err = st.Enqueue(target, req, actor, &ordinal, time.Now().UTC())
		queued = err == nil
		return err
	})
	if queued && err == nil {
		s.controlRuntime.signal()
	}
	return run, err
}

func (s *Server) controlRun(ctx context.Context, id, transport string, after int) (fleet.ControlRun, error) {
	var run fleet.ControlRun
	err := s.controlOperation(ctx, false, transport, "read", func(st *fleet.ControlState, t fleet.ControlToken, _ string) error {
		var ok bool
		run, ok = st.Runs[id]
		if !ok || !s.controlProviderEnabled(run.Provider) || !t.Permits("read", run.ControlTarget) {
			return fleet.ErrControlMissing
		}
		run.Events = run.Events[min(max(after, 0), len(run.Events)):]
		return nil
	})
	if err == nil {
		run = s.controlMessageLink(ctx, run)
	}
	return run, err
}

func (s *Server) controlPending(ctx context.Context, transport string) ([]fleet.PendingControlApproval, error) {
	out := []fleet.PendingControlApproval{}
	err := s.controlOperation(ctx, false, transport, "read", func(st *fleet.ControlState, t fleet.ControlToken, _ string) error {
		now := time.Now()
		for _, a := range st.Approvals {
			r, ok := st.Runs[a.Run]
			if ok && (a.State == "pending" || a.State == "decided") && r.State == "waiting" && now.Before(a.Expires) &&
				s.controlProviderEnabled(r.Provider) && t.Permits("read", r.ControlTarget) {
				out = append(out, s.controlApprovalView(a, r, t, now))
			}
		}
		slices.SortFunc(out, func(a, b fleet.PendingControlApproval) int { return a.Expires.Compare(b.Expires) })
		return nil
	})
	return out, err
}

func (s *Server) controlApprovalView(a fleet.ControlApproval, r fleet.ControlRun, t fleet.ControlToken, now time.Time) fleet.PendingControlApproval {
	return fleet.PendingControlApproval{ControlApproval: a, Session: r.Session, Device: r.Device, Provider: r.Provider,
		Project: r.Project, CanDecide: a.State == "pending" && r.State == "waiting" &&
			s.controlRuntime.approvalLive(a.ID, now) && t.Permits("approve", r.ControlTarget)}
}

func (s *Server) controlDecide(ctx context.Context, id, transport, decision string) (fleet.ControlApproval, error) {
	return s.controlRespond(ctx, id, transport, decision, "")
}

func (s *Server) controlRespond(ctx context.Context, id, transport, decision, answer string) (fleet.ControlApproval, error) {
	var a fleet.ControlApproval
	err := s.controlOperation(ctx, true, transport, decision, func(st *fleet.ControlState, t fleet.ControlToken, actor string) error {
		approval, ok := st.Approvals[id]
		run := st.Runs[approval.Run]
		if !ok || !s.controlProviderEnabled(run.Provider) || !t.Permits("approve", run.ControlTarget) {
			return fleet.ErrControlMissing
		}
		now := time.Now().UTC()
		if approval.State == "pending" && !s.controlRuntime.approvalLive(id, now) {
			return fleet.ErrControlConflict
		}
		if approval.State == "pending" {
			allowed, err := s.controlProviders(ctx, run.Device)
			if err != nil {
				return err
			}
			if !slices.Contains(allowed, run.Provider) {
				return fleet.ErrControlConflict
			}
		}
		var err error
		if decision == "answer" {
			a, err = st.Answer(id, answer, actor, now)
		} else {
			a, err = st.Decide(id, decision, actor, now)
		}
		if entry, exists := st.Attention["approval-"+id]; err == nil && exists && approval.State != a.State {
			st.PutAttention(entry)
		}
		return err
	})
	return a, err
}

func (s *Server) registerSessionControl() {
	if s.controlStore() == nil {
		return
	}
	s.controlRuntime.notify = make(chan struct{}, 1)
	route := func(pattern string, handler http.HandlerFunc) {
		s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if s.controlReady(w, r) {
				handler(w, r)
			}
		})
	}
	route("GET /api/v1/sessions/{id}/control", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.controlView(r.Context(), r.PathValue("id"), "http")
		if err != nil {
			controlError(w, err)
			return
		}
		controlJSON(w, 200, out)
	})
	route("POST /api/v1/sessions/{id}/turns", func(w http.ResponseWriter, r *http.Request) {
		var in fleet.TurnRequest
		if !readControlBody(w, r, &in) {
			return
		}
		if strings.TrimSpace(in.Prompt) == "" || len(in.Prompt) > 16384 || len(in.Key) == 0 || len(in.Key) > 128 {
			controlJSON(w, 400, map[string]string{"error": "Invalid prompt or idempotency key"})
			return
		}
		out, err := s.controlEnqueue(r.Context(), r.PathValue("id"), "http", in)
		if err != nil {
			controlError(w, err)
			return
		}
		controlJSON(w, 202, out)
	})
	route("GET /api/v1/control/history/{id}", func(w http.ResponseWriter, r *http.Request) {
		from, _ := strconv.Atoi(r.URL.Query().Get("from"))
		out, err := s.controlHistory(r.Context(), r.PathValue("id"), "http", from)
		if err != nil {
			controlError(w, err)
			return
		}
		controlJSON(w, 200, out)
	})
	route("GET /api/v1/control/sessions", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.controlSessions(r.Context(), "http", r.URL.Query().Get("provider"), r.URL.Query().Get("cursor"))
		if err != nil {
			controlError(w, err)
			return
		}
		controlJSON(w, 200, out)
	})
	route("GET /api/v1/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		after, _ := strconv.Atoi(r.URL.Query().Get("after"))
		out, err := s.controlRun(r.Context(), r.PathValue("id"), "http", after)
		if err != nil {
			controlError(w, err)
			return
		}
		controlJSON(w, 200, out)
	})
	route("GET /api/v1/approvals", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.controlPending(r.Context(), "http")
		if err != nil {
			controlError(w, err)
			return
		}
		controlJSON(w, 200, out)
	})
	route("POST /api/v1/approvals/{id}/decision", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Decision string `json:"decision"`
			Answer   string `json:"answer"`
		}
		if !readControlBody(w, r, &in) {
			return
		}
		out, err := s.controlRespond(r.Context(), r.PathValue("id"), "http", in.Decision, in.Answer)
		if err != nil {
			controlError(w, err)
			return
		}
		controlJSON(w, 200, out)
	})
	route("GET "+controlTokensPath, s.controlTokens)
	route("POST "+controlTokensPath, s.controlTokens)
	route("DELETE "+controlTokensPath+"/{id}", s.controlTokens)
	route("POST "+fleet.ControlPollPath, s.controlOffer)
	route("POST "+fleet.ControlUpdatePath, s.controlUpdate)
	route("POST "+fleet.ControlNativePath, s.controlNativeEvent)
	route("POST /api/v1/fleet/control/observe", s.controlObserve)
	route("GET /api/v1/fleet/control/decision", s.workerDecision)
	s.registerControlAttention(route)
	s.registerWristGuide(route)
	s.registerControlMCP(route)
}

func (s *Server) controlTokens(w http.ResponseWriter, r *http.Request) {
	var out any
	var in fleet.ControlToken
	if r.Method == http.MethodPost && !readControlBody(w, r, &in) {
		return
	}
	err := s.controlOperation(r.Context(), r.Method != http.MethodGet, "http", "", func(st *fleet.ControlState, _ fleet.ControlToken, _ string) error {
		switch r.Method {
		case http.MethodPost:
			t, secret, err := st.Issue(in)
			out = struct {
				fleet.ControlToken
				Secret string `json:"secret"`
			}{t, secret}
			return err
		case http.MethodDelete:
			st.Revoke(r.PathValue("id"))
		default:
			out = st.TokensView()
		}
		return nil
	})
	if err != nil {
		controlError(w, err)
		return
	}
	controlJSON(w, 200, out)
}

func (s *Server) controlOffer(w http.ResponseWriter, r *http.Request) {
	var in fleet.ControlPoll
	if !readControlBody(w, r, &in) {
		return
	}
	device := r.Header.Get("X-Device-ID")
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	providers := []string{}
	eligible, err := s.controlProviders(ctx, device)
	if err != nil {
		controlError(w, err)
		return
	}
	for _, provider := range []string{"codex", "claude"} {
		if slices.Contains(in.Providers, provider) && slices.Contains(eligible, provider) {
			providers = append(providers, provider)
		}
	}
	for {
		wake := s.controlRuntime.poll(device, providers, min(max(0, in.Active), fleet.ControlParallelism))
		var next fleet.ControlRun
		if !in.HeartbeatOnly && s.ConfigSnapshot().PageEnabled("desk") && len(providers) > 0 {
			err := s.controlStore().Use(ctx, false, func(st *fleet.ControlState) error {
				if st.DeviceRunning(device) >= fleet.ControlParallelism {
					return nil
				}
				for _, run := range st.Runs {
					if run.Device == device && run.State == "queued" && slices.Contains(providers, run.Provider) &&
						s.controlProviderEnabled(run.Provider) && (next.ID == "" || run.Updated.Before(next.Updated)) {
						next = run
					}
				}
				return nil
			})
			if err != nil && ctx.Err() == nil {
				controlError(w, err)
				return
			}
		}
		if next.ID != "" {
			controlJSON(w, 200, next)
			return
		}
		select {
		case <-ctx.Done():
			w.WriteHeader(204)
			return
		case <-wake:
		}
	}
}

func (s *Server) controlUpdate(w http.ResponseWriter, r *http.Request) {
	var in fleet.ControlUpdate
	if !readControlBody(w, r, &in) {
		return
	}
	var run fleet.ControlRun
	var attention string
	var superseded bool
	device := r.Header.Get("X-Device-ID")
	err := s.controlStore().Use(r.Context(), true, func(st *fleet.ControlState) error {
		before := st.Runs[in.Run]
		now := time.Now().UTC()
		if in.State == "claimed" || in.State == "waiting" {
			allowed, err := s.controlProviders(r.Context(), device)
			if err != nil {
				return err
			}
			if !slices.Contains(allowed, before.Provider) || !s.ConfigSnapshot().PageEnabled("desk") {
				return fleet.ErrControlConflict
			}
		}
		if in.State == "claimed" {
			if before.Device != device || before.State != "queued" || !s.ConfigSnapshot().PageEnabled("desk") ||
				!s.controlProviderEnabled(before.Provider) || !s.controlRuntime.online(before.ControlTarget) {
				return fleet.ErrControlConflict
			}
			targets, status, err := s.controlTargets(r.Context(), before.Session)
			if err != nil && !errors.Is(err, fleet.ErrControlMissing) {
				return err
			}
			stale := !slices.Contains(targets, before.ControlTarget) || controlArchiveBusy(status)
			if !stale && before.AfterOrdinal != nil {
				ordinal, err := s.controlTailOrdinal(r.Context(), before.Session)
				if err != nil {
					return err
				}
				stale = ordinal != *before.AfterOrdinal
			}
			if stale || st.NativeApprovalPending(before.ControlTarget, now) {
				before.SetState("failed", now)
				before.Reason = "archive_changed"
				st.Runs[in.Run] = before
				run, superseded = before, true
				attention = st.RecordRunAttention(run, fleet.ControlUpdate{State: "failed"}, now)
				return nil
			}
			return st.Claim(device, in.Run, in.Attempt, now)
		}
		if in.State == "waiting" && (!s.ConfigSnapshot().PageEnabled("desk") || !s.controlProviderEnabled(before.Provider)) {
			return fleet.ErrControlConflict
		}
		if err := st.Update(device, in, now); err != nil {
			return err
		}
		run = st.Runs[in.Run]
		if len(before.Events) < len(run.Events) {
			attention = st.RecordRunAttention(run, in, now)
		}
		return nil
	})
	if err != nil {
		controlError(w, err)
		return
	}
	if attention != "" {
		s.signalControlNotifications()
	}
	if run.ID != "" && !fleet.ActiveControlRun(run.State) {
		s.controlRuntime.signal()
	}
	if superseded {
		controlError(w, fleet.ErrControlConflict)
		return
	}
	w.WriteHeader(204)
}

func (s *Server) workerDecision(w http.ResponseWriter, r *http.Request) {
	var out fleet.ControlApproval
	err := s.controlStore().Use(r.Context(), false, func(st *fleet.ControlState) error {
		var ok bool
		out, ok = st.Approvals[r.URL.Query().Get("id")]
		run := st.Runs[out.Run]
		if !ok || run.Device != r.Header.Get("X-Device-ID") {
			return fleet.ErrControlMissing
		}
		now := time.Now()
		providers, err := s.controlProviders(r.Context(), run.Device)
		if err != nil {
			return err
		}
		if run.State != "waiting" || !s.ConfigSnapshot().PageEnabled("desk") || !slices.Contains(providers, run.Provider) {
			out.State = "closed"
			out.Decision = ""
		} else if !now.Before(out.Expires) {
			out.State = "expired"
			out.Decision = ""
		} else if out.State == "pending" || out.State == "decided" {
			s.controlRuntime.touchApproval(out.ID, now)
		}
		return nil
	})
	if err != nil {
		controlError(w, err)
		return
	}
	controlJSON(w, 200, out)
}
