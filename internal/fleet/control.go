package fleet

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	ControlPollPath    = "/api/v1/fleet/control/next"
	ControlUpdatePath  = "/api/v1/fleet/control/event"
	ControlNativePath  = "/api/v1/fleet/control/native"
	ControlTokenPrefix = "avagent_"
	ControlParallelism = 2
)

var (
	ErrControlMissing  = errors.New("control record not found")
	ErrControlConflict = errors.New("control state has changed")
	ErrControlDenied   = errors.New("control permission required")
	controlLock        sync.Mutex
)

type ControlTarget struct {
	Session  string `json:"session_id"`
	NativeID string `json:"native_id"`
	Device   string `json:"device_id"`
	Provider string `json:"provider"`
	Project  string `json:"project"`
	Cwd      string `json:"cwd"`
}

type TurnRequest struct {
	Prompt string `json:"prompt"`
	Key    string `json:"idempotency_key"`
	Device string `json:"device_id,omitempty"`
}

type ControlPoll struct {
	Providers     []string `json:"providers"`
	HeartbeatOnly bool     `json:"heartbeat_only,omitempty"`
	Active        int      `json:"active,omitempty"`
}

type ControlRun struct {
	ControlTarget
	ID             string         `json:"id"`
	Prompt         string         `json:"prompt"`
	State          string         `json:"state"`
	Actor          string         `json:"actor"`
	Updated        time.Time      `json:"updated_at"`
	Events         []ControlEvent `json:"events"`
	Key            string         `json:"key"`
	AfterOrdinal   *int           `json:"after_ordinal,omitempty"`
	MessageOrdinal *int           `json:"message_ordinal,omitempty"`
	Reason         string         `json:"reason,omitempty"`
}

type ControlEvent struct {
	Sequence int       `json:"sequence"`
	State    string    `json:"state"`
	At       time.Time `json:"at"`
}

type ControlApproval struct {
	ID       string           `json:"id"`
	Run      string           `json:"run_id"`
	Kind     string           `json:"kind"`
	Detail   string           `json:"detail"`
	State    string           `json:"state"`
	Decision string           `json:"decision,omitempty"`
	Actor    string           `json:"actor,omitempty"`
	Expires  time.Time        `json:"expires_at"`
	Question *ControlQuestion `json:"question,omitempty"`
	Answer   string           `json:"answer,omitempty"`
}

// ControlQuestion uses Codex's native question and option IDs. Private input
// must stay in the original client, even on an authenticated device.
type ControlQuestion struct {
	ID       string                  `json:"id"`
	Header   string                  `json:"header"`
	Text     string                  `json:"question"`
	IsOther  bool                    `json:"isOther"`
	IsSecret bool                    `json:"isSecret"`
	Options  []ControlQuestionOption `json:"options"`
}
type ControlQuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

func (q *ControlQuestion) Valid() bool {
	if q == nil || q.IsSecret || q.ID == "" || len(q.ID) > 256 || strings.TrimSpace(q.Text) == "" || len(q.Text) > 4096 || len(q.Options) > 32 {
		return false
	}
	seen := map[string]bool{}
	for _, o := range q.Options {
		if strings.TrimSpace(o.Label) == "" || len(o.Label) > 1024 || seen[o.Label] {
			return false
		}
		seen[o.Label] = true
	}
	return true
}
func (q *ControlQuestion) Accepts(answer string) bool {
	return q.Valid() && strings.TrimSpace(answer) != "" && len(answer) <= 2048 &&
		(q.IsOther || len(q.Options) == 0 || slices.ContainsFunc(q.Options, func(o ControlQuestionOption) bool { return o.Label == answer }))
}

type PendingControlApproval struct {
	ControlApproval
	Session   string `json:"session_id"`
	Device    string `json:"device_id"`
	Provider  string `json:"provider"`
	Project   string `json:"project"`
	CanDecide bool   `json:"can_decide"`
}

type ControlToken struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Scopes   []string  `json:"scopes"`
	Device   string    `json:"device_id,omitempty"`
	Project  string    `json:"project,omitempty"`
	Expires  time.Time `json:"expires_at"`
	LastUsed time.Time `json:"last_used_at,omitempty"`
	HTTP     int       `json:"http_calls"`
	MCP      int       `json:"mcp_calls"`
	Reads    int       `json:"reads"`
	Turns    int       `json:"turns"`
	Allows   int       `json:"allows"`
	Denials  int       `json:"denials"`
	Errors   int       `json:"errors"`
}

type controlTokenRecord struct {
	ControlToken
	Digest string `json:"digest"`
}

type ControlState struct {
	Runs      map[string]ControlRun         `json:"runs"`
	Approvals map[string]ControlApproval    `json:"approvals"`
	Tokens    map[string]controlTokenRecord `json:"tokens"`
	Attempts  map[string]string             `json:"attempts"`
	Attention map[string]ControlAttention   `json:"attention,omitempty"`
	Revision  uint64                        `json:"attention_revision,omitempty"`
}

// ControlStore uses the active Hub database. The Hub has one serving process.
type ControlStore struct {
	Load func(context.Context) ([]byte, error)
	Save func(context.Context, []byte) error
}

func (s ControlStore) Use(ctx context.Context, write bool, f func(*ControlState) error) error {
	controlLock.Lock()
	defer controlLock.Unlock()
	raw, err := s.Load(ctx)
	if err != nil {
		return err
	}
	state := ControlState{
		Runs: make(map[string]ControlRun), Approvals: make(map[string]ControlApproval),
		Tokens:    make(map[string]controlTokenRecord),
		Attempts:  make(map[string]string),
		Attention: make(map[string]ControlAttention),
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &state); err != nil {
			return err
		}
	}
	if err := f(&state); err != nil || !write {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return s.Save(ctx, data)
}

func (s *ControlState) Retry(session string, req TurnRequest, actor string) (ControlRun, error) {
	if req.Key == "" {
		return ControlRun{}, nil
	}
	for _, run := range s.Runs {
		if run.Actor == actor && run.Key == req.Key {
			if run.Session != session || (req.Device != "" && run.Device != req.Device) || run.Prompt != req.Prompt {
				return ControlRun{}, ErrControlConflict
			}
			return run, nil
		}
	}
	return ControlRun{}, nil
}

func (s *ControlState) Enqueue(target ControlTarget, req TurnRequest, actor string, afterOrdinal *int, now time.Time) (ControlRun, error) {
	if len(req.Key) == 0 || len(req.Key) > 128 || len(req.Prompt) > 16384 || strings.TrimSpace(req.Prompt) == "" {
		return ControlRun{}, ErrControlConflict
	}
	for _, run := range s.Runs {
		if run.Device == target.Device && run.Provider == target.Provider && run.NativeID == target.NativeID &&
			(ActiveControlRun(run.State) || run.State == "unknown") {
			return ControlRun{}, ErrControlConflict
		}
	}
	if s.NativeApprovalPending(target, now) {
		return ControlRun{}, ErrControlConflict
	}
	run := ControlRun{ControlTarget: target, ID: rand.Text(), Prompt: req.Prompt, Actor: actor, Key: req.Key, AfterOrdinal: afterOrdinal}
	run.SetState("queued", now)
	s.Runs[run.ID] = run
	return run, nil
}

func ActiveControlRun(state string) bool {
	return state == "queued" || state == "claimed" || state == "running" || state == "waiting"
}

func (r *ControlRun) SetState(state string, now time.Time) {
	r.State, r.Updated = state, now
	r.Events = append(r.Events, ControlEvent{Sequence: len(r.Events) + 1, State: state, At: now})
}

type ControlUpdate struct {
	Run      string           `json:"run_id"`
	State    string           `json:"state"`
	Approval string           `json:"approval_id,omitempty"`
	Kind     string           `json:"kind,omitempty"`
	Detail   string           `json:"detail,omitempty"`
	Attempt  string           `json:"attempt,omitempty"`
	Reason   string           `json:"reason,omitempty"`
	Question *ControlQuestion `json:"question,omitempty"`
}

func (s *ControlState) DeviceRunning(device string) int {
	count := 0
	for _, run := range s.Runs {
		if run.Device == device && run.Actor != "native" && run.State != "queued" && ActiveControlRun(run.State) {
			count++
		}
	}
	return count
}

// Claim is the start fence. A worker must persist its attempt locally and
// receive acknowledgement before it can start the native turn.
func (s *ControlState) Claim(device, id, attempt string, now time.Time) error {
	r, ok := s.Runs[id]
	if !ok || r.Device != device {
		return ErrControlMissing
	}
	if r.State != "queued" || len(attempt) < 16 || len(attempt) > 128 || s.DeviceRunning(device) >= ControlParallelism {
		return ErrControlConflict
	}
	r.SetState("claimed", now)
	s.Runs[id] = r
	s.Attempts[id] = attempt
	return nil
}

func (s *ControlState) Update(device string, in ControlUpdate, now time.Time) error {
	r, ok := s.Runs[in.Run]
	if !ok || r.Device != device {
		return ErrControlMissing
	}
	if in.Approval == "" {
		if in.State == "unknown" && !ActiveControlRun(r.State) {
			return nil
		}
		if in.State == "unknown" && s.Attempts[in.Run] != in.Attempt {
			// An interrupted attempt that never acquired the start fence can
			// be discarded, including when another worker claimed the offer.
			return nil
		}
		if in.Attempt == "" || s.Attempts[in.Run] != in.Attempt {
			return ErrControlConflict
		}
	}
	if in.Approval != "" {
		a, exists := s.Approvals[in.Approval]
		if exists && a.Run != r.ID {
			return ErrControlConflict
		}
		if in.State == "waiting" {
			if exists {
				return nil
			}
			if r.State != "running" || len(in.Approval) > 128 || len(in.Detail) > 8192 || strings.TrimSpace(in.Detail) == "" ||
				(in.Kind != "command" && in.Kind != "file_change" && in.Kind != "tool" && in.Kind != "question") ||
				(in.Kind == "question" && !in.Question.Valid()) || (in.Kind != "question" && in.Question != nil) {
				return ErrControlConflict
			}
			s.Approvals[in.Approval] = ControlApproval{ID: in.Approval, Run: r.ID, Kind: in.Kind, Detail: in.Detail, Question: in.Question, State: "pending", Expires: now.Add(5 * time.Minute)}
		} else if in.State == "resolved" || in.State == "returned" || in.State == "closed" {
			if !exists {
				return ErrControlMissing
			}
			if a.State == in.State {
				return nil
			}
			if r.State != "waiting" {
				return ErrControlConflict
			}
			a.State = in.State
			s.Approvals[a.ID] = a
			in.State = "running"
			if r.Actor == "native" {
				in.State = "observed"
			}
		} else {
			return ErrControlConflict
		}
	} else {
		if r.State == in.State {
			return nil
		}
		if !ActiveControlRun(r.State) || r.State == "queued" {
			return ErrControlConflict
		}
		switch in.State {
		case "running":
			if r.State != "claimed" {
				return ErrControlConflict
			}
		case "failed", "succeeded", "unknown", "interrupted":
		default:
			return ErrControlConflict
		}
		if !ActiveControlRun(in.State) {
			for id, a := range s.Approvals {
				if a.Run == r.ID && (a.State == "pending" || a.State == "decided") {
					a.State = "closed"
					s.Approvals[id] = a
				}
			}
		}
	}
	if in.State == "failed" || in.State == "unknown" || in.State == "interrupted" {
		r.Reason = strings.ToValidUTF8(in.Reason[:min(len(in.Reason), 2048)], "")
	}
	r.SetState(in.State, now)
	s.Runs[r.ID] = r
	return nil
}

func (s *ControlState) Decide(id, decision, actor string, now time.Time) (ControlApproval, error) {
	return s.decide(id, decision, "", actor, now)
}

func (s *ControlState) Answer(id, answer, actor string, now time.Time) (ControlApproval, error) {
	return s.decide(id, "answer", answer, actor, now)
}

func (s *ControlState) decide(id, decision, answer, actor string, now time.Time) (ControlApproval, error) {
	a, ok := s.Approvals[id]
	if !ok {
		return a, ErrControlMissing
	}
	if a.Kind == "question" {
		if decision != "answer" || !a.Question.Accepts(answer) {
			return a, ErrControlConflict
		}
	} else if decision != "allow" && decision != "deny" {
		return a, ErrControlConflict
	}
	if a.Decision == decision && a.Answer == answer && a.Actor == actor {
		return a, nil
	}
	if a.State != "pending" || s.Runs[a.Run].State != "waiting" || !now.Before(a.Expires) {
		return a, ErrControlConflict
	}
	a.Decision, a.Answer, a.Actor, a.State = decision, answer, actor, "decided"
	s.Approvals[id] = a
	return a, nil
}

func (s *ControlState) Issue(t ControlToken) (ControlToken, string, error) {
	if strings.TrimSpace(t.Name) == "" || len(t.Name) > 80 || len(t.Device) > 128 || len(t.Project) > 256 {
		return t, "", ErrControlConflict
	}
	if len(t.Scopes) == 0 {
		t.Scopes = []string{"read"}
	}
	for _, scope := range t.Scopes {
		if !slices.Contains([]string{"read", "resume", "approve"}, scope) {
			return t, "", ErrControlConflict
		}
	}
	now := time.Now().UTC()
	if t.Expires.IsZero() {
		t.Expires = now.Add(30 * 24 * time.Hour)
	}
	if !t.Expires.After(now) || t.Expires.After(now.Add(366*24*time.Hour)) {
		return t, "", ErrControlConflict
	}
	t = ControlToken{ID: rand.Text(), Name: t.Name, Scopes: t.Scopes, Device: t.Device, Project: t.Project, Expires: t.Expires}
	secret := ControlTokenPrefix + t.ID + "." + rand.Text() + rand.Text()
	sum := sha256.Sum256([]byte(secret))
	s.Tokens[t.ID] = controlTokenRecord{ControlToken: t, Digest: hex.EncodeToString(sum[:])}
	return t, secret, nil
}

func (s *ControlState) Authenticate(secret string, now time.Time) (ControlToken, error) {
	id, _, _ := strings.Cut(strings.TrimPrefix(secret, ControlTokenPrefix), ".")
	record, ok := s.Tokens[id]
	sum := sha256.Sum256([]byte(secret))
	if !ok || !now.Before(record.Expires) || subtle.ConstantTimeCompare([]byte(record.Digest), []byte(hex.EncodeToString(sum[:]))) != 1 {
		return ControlToken{}, ErrControlDenied
	}
	return record.ControlToken, nil
}

func (s *ControlState) TokensView() []ControlToken {
	out := make([]ControlToken, 0, len(s.Tokens))
	for _, t := range s.Tokens {
		out = append(out, t.ControlToken)
	}
	slices.SortFunc(out, func(a, b ControlToken) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func (s *ControlState) Revoke(id string) { delete(s.Tokens, id) }

func (s *ControlState) Count(id, transport, op string, failed bool, now time.Time) {
	r, ok := s.Tokens[id]
	if !ok {
		return
	}
	r.LastUsed = now
	if transport == "mcp" {
		r.MCP++
	} else {
		r.HTTP++
	}
	if failed {
		r.Errors++
	} else {
		switch op {
		case "read":
			r.Reads++
		case "resume":
			r.Turns++
		case "allow":
			r.Allows++
		case "deny":
			r.Denials++
		}
	}
	s.Tokens[id] = r
}

func (t ControlToken) Permits(scope string, target ControlTarget) bool {
	return t.ID == "" || slices.Contains(t.Scopes, scope) &&
		(t.Device == "" || t.Device == target.Device) && (t.Project == "" || t.Project == target.Project)
}
