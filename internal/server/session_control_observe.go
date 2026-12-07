package server

import (
	"context"
	"crypto/rand"
	"net/http"
	"slices"
	"time"

	"go.kenn.io/agentsview/internal/fleet"
	"go.kenn.io/agentsview/internal/parser"
)

func (s *Server) controlObserve(w http.ResponseWriter, r *http.Request) {
	var in struct {
		fleet.ControlUpdate
		NativeID string `json:"native_id"`
		Cwd      string `json:"cwd"`
	}
	if !readControlBody(w, r, &in) {
		return
	}
	if !s.ConfigSnapshot().PageEnabled("desk") || s.ConfigSnapshot().AgentDisabled(parser.AgentClaude) {
		http.NotFound(w, r)
		return
	}
	if in.Approval == "" {
		http.Error(w, "Approval ID is required", http.StatusBadRequest)
		return
	}
	device := r.Header.Get("X-Device-ID")
	ctx := r.Context()
	var target fleet.ControlTarget
	isNative := in.Run == ""
	if isNative {
		var err error
		target, err = s.findClaudeControlTarget(ctx, device, in.NativeID, in.Cwd)
		if err != nil {
			controlError(w, err)
			return
		}
	}
	var run fleet.ControlRun
	var approval fleet.ControlApproval
	var attention string
	err := s.controlStore().Use(ctx, true, func(st *fleet.ControlState) error {
		now := time.Now().UTC()
		if previous, ok := st.Approvals[in.Approval]; ok {
			run = st.Runs[previous.Run]
			if run.Device != device || run.NativeID != in.NativeID || previous.Detail != in.Detail {
				return fleet.ErrControlConflict
			}
			approval = previous
			return nil
		}
		if isNative {
			for _, pending := range st.Runs {
				if pending.Device == device && pending.NativeID == target.NativeID && pending.Provider == target.Provider &&
					(fleet.ActiveControlRun(pending.State) || pending.State == "unknown") {
					return fleet.ErrControlConflict
				}
			}
			run = fleet.ControlRun{ID: rand.Text(), Actor: "native", ControlTarget: target}
			run.SetState("running", now)
			st.Runs[run.ID] = run
		} else {
			run = st.Runs[in.Run]
			if run.Device != device || run.Provider != "claude" || run.NativeID != in.NativeID {
				return fleet.ErrControlMissing
			}
		}
		in.Run, in.State, in.Kind = run.ID, "waiting", "tool"
		if err := st.Update(device, in.ControlUpdate, now); err != nil {
			return err
		}
		approval = st.Approvals[in.Approval]
		attention = st.RecordRunAttention(st.Runs[run.ID], in.ControlUpdate, now)
		return nil
	})
	if err != nil {
		controlError(w, err)
		return
	}
	if attention != "" {
		s.signalControlNotifications()
	}
	controlJSON(w, 200, approval)
}

func (s *Server) findClaudeControlTarget(ctx context.Context, device, native, cwd string) (fleet.ControlTarget, error) {
	for _, id := range []string{native, "claude:" + native} {
		targets, _, err := s.controlTargets(ctx, id)
		if err != nil {
			continue
		}
		i := slices.IndexFunc(targets, func(t fleet.ControlTarget) bool {
			return t.Device == device && t.NativeID == native && t.Provider == "claude" && t.Cwd == cwd
		})
		if i >= 0 {
			return targets[i], nil
		}
	}
	return fleet.ControlTarget{}, fleet.ErrControlMissing
}
