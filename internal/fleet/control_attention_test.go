package fleet

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestControlDeviceSlotsAndAttention(t *testing.T) {
	now := time.Now().UTC()
	state := ControlState{Runs: map[string]ControlRun{}, Attempts: map[string]string{},
		Approvals: map[string]ControlApproval{}, Attention: map[string]ControlAttention{}}
	target := ControlTarget{Device: "device", Provider: "codex", NativeID: "first"}
	enqueue := func(native string) ControlRun {
		target.NativeID = native
		run, err := state.Enqueue(target, TurnRequest{Prompt: "Continue", Key: native}, "operator", nil, now)
		require.NoError(t, err)
		return run
	}
	first, second, third := enqueue("first"), enqueue("second"), enqueue("third")
	const attempt = "test-control-attempt"
	require.NoError(t, state.Claim(target.Device, first.ID, attempt, now))
	require.NoError(t, state.Update(target.Device, ControlUpdate{Run: first.ID, State: "running", Attempt: attempt}, now))
	wait := ControlUpdate{Run: first.ID, State: "waiting", Approval: "one", Kind: "command", Detail: "Read a fixture"}
	require.NoError(t, state.Update(target.Device, wait, now))
	require.Equal(t, "approval-one", state.RecordRunAttention(state.Runs[first.ID], wait, now))
	require.Empty(t, state.RecordRunAttention(state.Runs[first.ID], wait, now))
	require.NoError(t, state.Claim(target.Device, second.ID, attempt, now))
	require.ErrorIs(t, state.Claim(target.Device, third.ID, attempt, now), ErrControlConflict)
	revision := state.Revision
	failure := ControlUpdate{Run: first.ID, State: "failed", Attempt: attempt, Reason: "fixture failed"}
	require.NoError(t, state.Update(target.Device, failure, now))
	require.NotEmpty(t, state.RecordRunAttention(state.Runs[first.ID], failure, now))
	require.Greater(t, state.Attention["approval-one"].Revision, revision)
	require.Len(t, state.Attention, 2)
	require.NoError(t, state.Claim(target.Device, third.ID, attempt, now))
}
