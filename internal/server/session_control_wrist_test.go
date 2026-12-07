package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/fleet"
)

func TestWristReplyResumesOnlyBoundSessionOnce(t *testing.T) {
	for _, kind := range []string{"choice", "voice"} {
		t.Run(kind, func(t *testing.T) {
			t.Setenv("AKARI_AGENT_URL", "https://watch.example.test")
			t.Setenv("AKARI_AGENT_TOKEN", strings.Repeat("x", 40))
			s := testServer(t, 10*time.Second)
			s.cfg.RequireAuth = true
			s.cfg.AuthToken = "admin-test-token"
			ctx := t.Context()
			device := "device-a"
			digest := sha256.Sum256([]byte("fixture"))
			data, err := json.Marshal(map[string]fleet.Identity{device: {Name: "Test device", Digest: hex.EncodeToString(digest[:])}})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(s.cfg.DataDir, "fleet-identities.json"), data, 0600))
			require.NoError(t, s.fleetStore(ctx).SetCollection(device, fleet.Collection{Enabled: true, Providers: []string{"codex"}}))
			s.controlRuntime.poll(device, []string{"codex"}, 0)
			id := "90da90d9-3c04-476d-b440-e52acaf42b02"
			dbtest.SeedSession(t, s.db.(*db.DB), id, "example", func(sess *db.Session) {
				sess.Agent, sess.Cwd, sess.Machine = "codex", t.TempDir(), device
				sess.TerminationStatus = new("awaiting_user")
			})
			publish := func() fleet.ControlAttention {
				req := httptest.NewRequestWithContext(ctx, "POST", "http://127.0.0.1/api/v1/sessions/"+id+"/wrist", strings.NewReader(`{"device_id":"device-a","idempotency_key":"once"}`))
				req.Header.Set("Authorization", "Bearer "+s.cfg.AuthToken)
				req.Header.Set("Content-Type", "application/json")
				out := httptest.NewRecorder()
				s.Handler().ServeHTTP(out, req)
				require.Equal(t, 202, out.Code, out.Body.String())
				var item fleet.ControlAttention
				require.NoError(t, json.Unmarshal(out.Body.Bytes(), &item))
				return item
			}
			item := publish()
			require.Equal(t, item.ID, publish().ID)
			card := item.Wrist
			require.NotNil(t, card)
			wrong := true
			pubs, reads := 0, 0
			const dictated = "请先解释刚完成的工作。"
			s.wristPublisher.client.Transport = controlPushTransport(func(r *http.Request) (*http.Response, error) {
				var body map[string]any
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				require.Equal(t, "Bearer "+strings.Repeat("x", 40), r.Header.Get("Authorization"))
				var response any
				switch r.URL.Path {
				case "/v1/agent/tasks":
					require.Equal(t, card.Task, body["id"])
					response = map[string]any{"id": card.Task}
				case "/v1/agent/questions":
					pubs++
					require.Equal(t, card.ID, body["id"])
					require.Equal(t, "publisher", body["reply_mode"])
					require.Contains(t, card.Title, card.Code)
					response = map[string]any{"task_id": card.Task, "id": card.ID, "reply_mode": "publisher"}
				case "/v1/agent/card-reply":
					reads++
					require.Equal(t, card.Task, body["task_id"])
					require.Equal(t, card.ID, body["card_id"])
					cardID := card.ID
					if wrong {
						cardID = "another-card"
					}
					response = map[string]any{"status": "answered", "task_id": card.Task, "card_id": cardID,
						"reply": map[string]any{"request_id": "receipt", "submitted_at": time.Now().UnixMilli(),
							"kind": kind, "choice_id": card.Options[0].ID, "choice_label": card.Options[0].Label, "reply_text": dictated}}
				default:
					t.Fatalf("unexpected path: %s", r.URL.Path)
				}
				raw, err := json.Marshal(map[string]any{"ok": true, "data": response})
				require.NoError(t, err)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
			})
			_, err = s.flushWrist(ctx, s.wristPublisher)
			require.NoError(t, err)
			_, err = s.flushWrist(ctx, s.wristPublisher)
			require.Error(t, err)
			wrong = false
			for range 2 {
				_, err = s.flushWrist(ctx, s.wristPublisher)
				require.NoError(t, err)
			}
			require.Equal(t, 1, pubs)
			require.Equal(t, 2, reads)
			require.NoError(t, s.controlStore().Use(ctx, false, func(st *fleet.ControlState) error {
				result := st.Attention[item.ID]
				require.Equal(t, "applied", result.Wrist.Status)
				require.Equal(t, "receipt", result.Wrist.Request)
				require.Len(t, st.Runs, 1)
				run := st.Runs[result.Run]
				require.Equal(t, id, run.Session)
				require.Equal(t, device, run.Device)
				require.Equal(t, "akari", run.Actor)
				if kind == "voice" {
					require.Equal(t, dictated, run.Prompt)
				} else {
					require.Equal(t, card.Options[0].Prompt, run.Prompt)
				}
				return nil
			}))
		})
	}
}

func TestWristApprovalRequiresFullOperation(t *testing.T) {
	item := fleet.ControlAttention{ID: "fixture", Kind: "approval", Created: time.Now(), Target: fleet.ControlTarget{Device: "device", NativeID: "session"}}
	a := fleet.ControlApproval{Kind: "command", Detail: "pwd", Expires: time.Now().Add(time.Minute)}
	c := makeWristCard(item, a, "device")
	require.Equal(t, "allow", c.Options[0].ID)
	require.Equal(t, a.Detail, c.Body)
	a.Detail = strings.Repeat("long command ", 35)
	c = makeWristCard(item, a, "device")
	require.Len(t, c.Options, 1)
	require.Equal(t, "seen", c.Options[0].ID)
}

func TestWristQuestionUsesNativeLabels(t *testing.T) {
	item := fleet.ControlAttention{ID: "sample", Kind: "question", Created: time.Now(), Target: fleet.ControlTarget{Device: "device", NativeID: "native"}}
	label := "This is the complete original native option, including its condition"
	q := &fleet.ControlQuestion{ID: "question-1", Text: "What should the session do?", IsOther: true, Options: []fleet.ControlQuestionOption{{Label: label, Description: "Description"}}}
	a := fleet.ControlApproval{ID: "question", Run: "run", Kind: "question", State: "pending", Question: q, Expires: time.Now().Add(time.Minute)}
	c := makeWristCard(item, a, "device")
	require.Contains(t, c.Body, label)
	require.Equal(t, label, c.Options[0].Prompt)
	require.True(t, c.CanDictate)
	st := fleet.ControlState{Runs: map[string]fleet.ControlRun{"run": {State: "waiting"}}, Approvals: map[string]fleet.ControlApproval{"question": a}}
	_, err := st.Decide("question", "allow", "akari", time.Now())
	require.ErrorIs(t, err, fleet.ErrControlConflict)
	answered, err := st.Answer("question", label, "akari", time.Now())
	require.NoError(t, err)
	require.Equal(t, label, answered.Answer)
	q.IsSecret = true
	require.False(t, q.Valid())
}
