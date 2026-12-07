package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/fleet"
)

const controlAttentionPath = "/api/v1/control/attention"

var controlNativeCodexID = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

type attentionView struct {
	fleet.ControlAttention
	State          string                 `json:"state"`
	Pending        bool                   `json:"pending"`
	CanDecide      bool                   `json:"can_decide"`
	Decision       string                 `json:"decision,omitempty"`
	Question       *fleet.ControlQuestion `json:"question,omitempty"`
	Answer         string                 `json:"answer,omitempty"`
	RunState       string                 `json:"run_state,omitempty"`
	MessageOrdinal *int                   `json:"message_ordinal,omitempty"`
}

type attentionPage struct {
	Items  []attentionView `json:"items"`
	Cursor uint64          `json:"cursor"`
}

func (s *Server) attentionTarget(ctx context.Context, a fleet.ControlAttention) fleet.ControlTarget {
	if a.Target.Session != "" {
		return a.Target
	}
	ids, err := s.sessions.FindSessionIDsByRawSuffix(ctx, a.Target.NativeID, 16)
	if err != nil {
		return a.Target
	}
	for _, id := range ids {
		targets, _, err := s.controlTargets(ctx, id)
		if err != nil {
			continue
		}
		for _, target := range targets {
			if target.Device == a.Target.Device && target.Provider == a.Target.Provider && target.NativeID == a.Target.NativeID {
				return target
			}
		}
	}
	return a.Target
}

func (s *Server) controlAttention(ctx context.Context, transport, id, session string, after *uint64) (attentionPage, error) {
	page := attentionPage{Items: []attentionView{}}
	var focusedRun fleet.ControlRun
	err := s.controlOperation(ctx, false, transport, "read", func(st *fleet.ControlState, token fleet.ControlToken, _ string) error {
		now := time.Now()
		page.Cursor = st.Revision
		for key, entry := range st.Attention {
			if (id != "" && key != id) || (after != nil && entry.Revision <= *after) ||
				(session != "" && entry.Target.Session != "" && entry.Target.Session != session) ||
				!s.controlProviderEnabled(entry.Target.Provider) {
				continue
			}
			if entry.Target.Session == "" && (token.Project != "" || session != "") {
				entry.Target = s.attentionTarget(ctx, entry)
			}
			if !token.Permits("read", entry.Target) {
				continue
			}
			item := attentionView{ControlAttention: entry}
			if run, exists := st.Runs[entry.Run]; exists {
				item.RunState = run.State
				if id == key {
					focusedRun = run
				}
			}
			switch entry.Kind {
			case "approval", "question":
				a := st.Approvals[entry.Approval]
				item.State = a.State
				item.Decision = a.Decision
				item.Question, item.Answer = a.Question, a.Answer
				item.Pending = now.Before(a.Expires) && (a.State == "pending" || a.State == "decided")
				item.CanDecide = item.Pending && a.State == "pending" && s.controlRuntime.approvalLive(a.ID, now) && token.Permits("approve", entry.Target)
				item.Detail = a.Detail
				item.Expires = &a.Expires
				if !item.Pending && (a.State == "pending" || a.State == "decided") {
					item.State = "expired"
				}
			case "native_approval":
				item.State = "native"
				item.Pending = !entry.Acknowledged && entry.Expires != nil && now.Before(*entry.Expires)
				if !item.Pending {
					item.State = "closed"
				}
			case "failure":
				item.State = "failed"
				item.Pending = !entry.Acknowledged
			case "guidance":
				if entry.Wrist == nil {
					continue
				}
				item.State = entry.Wrist.Status
				item.Pending = (item.State == "publishing" || item.State == "sent") && now.UnixMilli() < entry.Wrist.Expires
			}
			if id != "" || session != "" || (after != nil && *after > 0) || item.Pending {
				page.Items = append(page.Items, item)
			}
		}
		if id != "" && len(page.Items) == 0 {
			return fleet.ErrControlMissing
		}
		slices.SortFunc(page.Items, func(a, b attentionView) int { return a.Created.Compare(b.Created) })
		return nil
	})
	if err != nil {
		return page, err
	}
	for i := range page.Items {
		page.Items[i].Target = s.attentionTarget(ctx, page.Items[i].ControlAttention)
	}
	if session != "" {
		page.Items = slices.DeleteFunc(page.Items, func(item attentionView) bool { return item.Target.Session != session })
	}
	if session != "" && len(page.Items) > 20 {
		page.Items = page.Items[len(page.Items)-20:]
	}
	if len(page.Items) == 1 && focusedRun.ID != "" {
		page.Items[0].MessageOrdinal = s.controlMessageLink(ctx, focusedRun).MessageOrdinal
	}
	return page, nil
}

func (s *Server) acknowledgeAttention(ctx context.Context, transport, id string) error {
	return s.controlOperation(ctx, true, transport, "ack", func(st *fleet.ControlState, token fleet.ControlToken, _ string) error {
		a, ok := st.Attention[id]
		if !ok || a.Kind != "failure" || !s.controlProviderEnabled(a.Target.Provider) {
			return fleet.ErrControlMissing
		}
		if !token.Permits("approve", s.attentionTarget(ctx, a)) {
			return fleet.ErrControlMissing
		}
		if !a.Acknowledged {
			a.Acknowledged = true
			st.PutAttention(a)
		}
		return nil
	})
}

func (s *Server) registerControlAttention(route func(string, http.HandlerFunc)) {
	route("GET "+controlAttentionPath, func(w http.ResponseWriter, r *http.Request) {
		var after *uint64
		if value := r.URL.Query().Get("after"); value != "" {
			n, err := strconv.ParseUint(value, 10, 64)
			if err != nil {
				controlJSON(w, 400, map[string]string{"error": "Invalid attention cursor"})
				return
			}
			after = &n
		}
		page, err := s.controlAttention(r.Context(), "http", r.URL.Query().Get("id"), r.URL.Query().Get("session"), after)
		if err != nil {
			controlError(w, err)
			return
		}
		controlJSON(w, 200, page)
	})
	route("POST "+controlAttentionPath+"/{id}/ack", func(w http.ResponseWriter, r *http.Request) {
		if err := s.acknowledgeAttention(r.Context(), "http", r.PathValue("id")); err != nil {
			controlError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func (s *Server) controlNativeEvent(w http.ResponseWriter, r *http.Request) {
	var in fleet.ControlNativeEvent
	if !readControlBody(w, r, &in) {
		return
	}
	if !s.ConfigSnapshot().PageEnabled("desk") {
		http.NotFound(w, r)
		return
	}
	if !controlNativeCodexID.MatchString(in.NativeID) || len(in.TurnID) > 128 || in.TurnID == "" || len(in.EventID) > 128 ||
		len(in.Cwd) > 4096 || !slices.Contains([]string{"native_approval", "failure", "native_closed"}, in.Kind) ||
		(in.Kind == "native_approval" && in.EventID == "") {
		controlJSON(w, 400, map[string]string{"error": "Invalid native event"})
		return
	}
	device := r.Header.Get("X-Device-ID")
	ctx := r.Context()
	allowed, err := s.controlProviders(ctx, device)
	if err != nil || !slices.Contains(allowed, "codex") {
		controlError(w, errors.Join(err, fleet.ErrControlDenied))
		return
	}
	hash := sha256.Sum256([]byte(strings.Join([]string{device, in.NativeID, in.TurnID, in.Kind, in.EventID}, "\x00")))
	id := "native-" + hex.EncodeToString(hash[:])
	now := time.Now().UTC()
	entry := fleet.ControlAttention{ID: id, Target: fleet.ControlTarget{NativeID: in.NativeID, Device: device, Provider: "codex", Cwd: in.Cwd},
		NativeTurn: in.TurnID, Kind: in.Kind, Detail: strings.ToValidUTF8(in.Detail[:min(len(in.Detail), 8192)], ""), Created: now, Push: "pending"}
	if in.Kind != "native_closed" {
		entry.Target = s.attentionTarget(ctx, entry)
	}
	created := false
	err = s.controlStore().Use(ctx, true, func(st *fleet.ControlState) error {
		if in.Kind == "native_closed" || in.Kind == "failure" {
			for _, a := range st.Attention {
				if a.Kind == "native_approval" && !a.Acknowledged && a.NativeTurn == in.TurnID &&
					a.Target.Device == device && a.Target.NativeID == in.NativeID {
					a.Acknowledged = true
					st.PutAttention(a)
				}
			}
		}
		if in.Kind == "native_closed" {
			return nil
		}
		if _, exists := st.Attention[id]; exists {
			return nil
		}
		if in.Kind == "native_approval" {
			expires := now.Add(5 * time.Minute)
			entry.Expires = &expires
		}
		st.PutAttention(entry)
		created = true
		return nil
	})
	if err != nil {
		controlError(w, err)
		return
	}
	if created {
		s.signalControlNotifications()
	}
	w.WriteHeader(http.StatusNoContent)
}
