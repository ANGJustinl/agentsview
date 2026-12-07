package fleet

import "time"

// ControlAttention is an event that remains addressable after it leaves the
// operator's queue. It also holds the outcome of its single PushPlus attempt.
type ControlAttention struct {
	ID           string        `json:"id"`
	Target       ControlTarget `json:"target"`
	Run          string        `json:"run_id,omitempty"`
	Approval     string        `json:"approval_id,omitempty"`
	NativeTurn   string        `json:"native_turn,omitempty"`
	Kind         string        `json:"kind"`
	Detail       string        `json:"detail,omitempty"`
	Created      time.Time     `json:"created_at"`
	Expires      *time.Time    `json:"expires_at,omitempty"`
	Acknowledged bool          `json:"acknowledged"`
	Revision     uint64        `json:"revision"`
	Push         string        `json:"push_status,omitempty"`
	Receipt      string        `json:"push_receipt,omitempty"`
	Wrist        *WristCard    `json:"wrist,omitempty"`
}

// The published fields stay immutable so an interrupted publish can be retried
// with the exact task, card and contents accepted by Akari.
type WristCard struct {
	Task       string        `json:"task_id"`
	ID         string        `json:"id"`
	Code       string        `json:"short_code"`
	TaskTitle  string        `json:"task_title"`
	Title      string        `json:"title"`
	Summary    string        `json:"summary"`
	Body       string        `json:"body"`
	Options    []WristChoice `json:"options"`
	Expires    int64         `json:"expires_at"`
	Status     string        `json:"status"`
	CanDictate bool          `json:"can_dictate,omitempty"`
	Ordinal    int           `json:"ordinal"`
	Request    string        `json:"reply_id,omitempty"`
	Reply      string        `json:"reply,omitempty"`
	Note       string        `json:"note,omitempty"`
}

type WristChoice struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Prompt string `json:"prompt,omitempty"`
}

type ControlNativeEvent struct {
	NativeID string `json:"native_id"`
	TurnID   string `json:"turn_id"`
	EventID  string `json:"event_id"`
	Cwd      string `json:"cwd"`
	Kind     string `json:"kind"`
	Detail   string `json:"detail,omitempty"`
}

func (s *ControlState) PutAttention(a ControlAttention) {
	s.Revision++
	a.Revision = s.Revision
	s.Attention[a.ID] = a
}

func (s *ControlState) NativeApprovalPending(target ControlTarget, now time.Time) bool {
	for _, a := range s.Attention {
		if a.Kind == "native_approval" && !a.Acknowledged && a.Expires != nil && now.Before(*a.Expires) &&
			a.Target.Device == target.Device && a.Target.Provider == target.Provider && a.Target.NativeID == target.NativeID {
			return true
		}
	}
	return false
}

func (s *ControlState) RecordRunAttention(run ControlRun, update ControlUpdate, now time.Time) string {
	if update.Approval != "" {
		id := "approval-" + update.Approval
		if prior, exists := s.Attention[id]; exists {
			s.PutAttention(prior)
		} else if update.State == "waiting" {
			kind := "approval"
			if update.Kind == "question" {
				kind = "question"
			}
			s.PutAttention(ControlAttention{ID: id, Target: run.ControlTarget, Run: run.ID,
				Approval: update.Approval, Kind: kind, Created: now, Push: "pending"})
			return id
		}
	}
	if !ActiveControlRun(update.State) {
		for _, approval := range s.Approvals {
			if a, exists := s.Attention["approval-"+approval.ID]; exists && approval.Run == run.ID &&
				approval.State == "closed" {
				s.PutAttention(a)
			}
		}
	}
	if update.State == "failed" {
		id := "run-" + run.ID
		if _, exists := s.Attention[id]; !exists {
			s.PutAttention(ControlAttention{ID: id, Target: run.ControlTarget, Run: run.ID,
				Kind: "failure", Detail: run.Reason, Created: now, Push: "pending"})
			return id
		}
	}
	return ""
}
