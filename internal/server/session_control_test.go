package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/fleet"
)

func TestSessionControlSharesScopeAndApprovals(t *testing.T) {
	s := testServer(t, 10*time.Second)
	const admin = "admin-test-token"
	s.cfg.AuthToken = admin
	s.cfg.RequireAuth = true
	const device = "machine-a"
	const credential = "long-device-credential-for-tests"
	digest := sha256.Sum256([]byte(credential))
	identity, err := json.Marshal(map[string]fleet.Identity{device: {Name: "Machine A", Digest: hex.EncodeToString(digest[:])}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(s.cfg.DataDir, "fleet-identities.json"), identity, 0600))
	require.NoError(t, s.fleetStore(t.Context()).SetCollection(device, fleet.Collection{Enabled: true, Providers: []string{"codex"}}))
	const id = "0f0c13e5-916e-49e7-b9ea-e6fd53779b1d"
	dbtest.SeedSession(t, s.db.(*db.DB), id, "project", func(row *db.Session) {
		row.Agent = "codex"
		row.Machine = device
		row.Cwd = t.TempDir()
		row.TerminationStatus = new("awaiting_user")
	})
	request := func(method, path, body, secret, machine string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, "http://127.0.0.1"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+secret)
		if machine != "" {
			req.Header.Set("X-Device-ID", machine)
		}
		response := httptest.NewRecorder()
		s.Handler().ServeHTTP(response, req)
		return response
	}
	const tokens = "/api/v1/control/tokens"
	issue := func(body string) string {
		t.Helper()
		response := request(http.MethodPost, tokens, body, admin, "")
		require.Equal(t, 200, response.Code, response.Body.String())
		var token struct {
			Secret string `json:"secret"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &token))
		require.NotEmpty(t, token.Secret)
		return token.Secret
	}
	reader := issue(`{"name":"Read only","device_id":"machine-a"}`)
	approver := issue(`{"name":"Scoped agent","project":"project","scopes":["read","resume","approve"]}`)
	outsider := issue(`{"name":"Other project","project":"somewhere-else","scopes":["read","resume","approve"]}`)
	path := "/api/v1/sessions/" + id
	payload := `{"prompt":"Continue the project","idempotency_key":"requested-once"}`
	assert.Equal(t, 403, request(http.MethodPost, path+"/turns", payload, reader, "").Code)
	assert.Equal(t, 403, request(http.MethodPost, path+"/turns", payload, outsider, "").Code)
	assert.Equal(t, 409, request(http.MethodPost, path+"/turns", payload, approver, "").Code)
	s.controlRuntime.poll(device, []string{"codex"}, 0)
	resp := request(http.MethodPost, path+"/turns", payload, approver, "")
	require.Equal(t, 202, resp.Code, resp.Body.String())
	var run fleet.ControlRun
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &run))
	require.NotEmpty(t, run.ID)
	resp = request(http.MethodPost, path+"/turns", payload, approver, "")
	assert.Equal(t, 202, resp.Code)
	assert.Contains(t, resp.Body.String(), run.ID)
	assert.Equal(t, 409, request(http.MethodPost, path+"/turns", strings.Replace(payload, "requested-once", "different-key", 1), approver, "").Code)
	resp = request(http.MethodPost, fleet.ControlPollPath, `{"providers":["codex"]}`, credential, device)
	require.Equal(t, 200, resp.Code, resp.Body.String())
	assert.Contains(t, resp.Body.String(), run.ID)
	resp = request(http.MethodPost, fleet.ControlPollPath, `{"providers":["codex"]}`, credential, device)
	require.Equal(t, 200, resp.Code, resp.Body.String())
	assert.Contains(t, resp.Body.String(), `"state":"queued"`)
	update := func(in fleet.ControlUpdate, who string) int {
		t.Helper()
		data, err := json.Marshal(in)
		require.NoError(t, err)
		return request(http.MethodPost, fleet.ControlUpdatePath, string(data), credential, who).Code
	}
	const attempt = "worker-attempt-0123456789"
	assert.Equal(t, 401, update(fleet.ControlUpdate{Run: run.ID, State: "running"}, "another-machine"))
	require.Equal(t, 204, update(fleet.ControlUpdate{Run: run.ID, State: "unknown", Attempt: "unacknowledged-attempt"}, device))
	require.Equal(t, 409, update(fleet.ControlUpdate{Run: run.ID, State: "running", Attempt: attempt}, device))
	require.Equal(t, 204, update(fleet.ControlUpdate{Run: run.ID, State: "claimed", Attempt: attempt}, device))
	require.Equal(t, 409, update(fleet.ControlUpdate{Run: run.ID, State: "claimed", Attempt: attempt}, device))
	require.Equal(t, 204, update(fleet.ControlUpdate{Run: run.ID, State: "unknown", Attempt: "another-attempt"}, device))
	require.Equal(t, 204, update(fleet.ControlUpdate{Run: run.ID, State: "running", Attempt: attempt}, device))
	require.Equal(t, 204, update(fleet.ControlUpdate{Run: run.ID, State: "waiting", Approval: "test-request", Kind: "command", Detail: "go test ./..."}, device))
	const decision = "/api/v1/approvals/test-request/decision"
	assert.Equal(t, 404, request(http.MethodPost, decision, `{"decision":"allow"}`, reader, "").Code)
	assert.Equal(t, 404, request(http.MethodPost, decision, `{"decision":"allow"}`, outsider, "").Code)
	assert.Equal(t, 409, request(http.MethodPost, decision, `{"decision":"allow"}`, admin, "").Code)
	const decisionPoll = "/api/v1/fleet/control/decision?id=test-request"
	require.Equal(t, 200, request(http.MethodGet, decisionPoll, "", credential, device).Code)
	resp = request(http.MethodGet, "/api/v1/approvals", "", reader, "")
	require.Equal(t, 200, resp.Code)
	assert.Contains(t, resp.Body.String(), id)
	assert.Contains(t, resp.Body.String(), `"can_decide":false`)
	resp = request(http.MethodGet, controlAttentionPath, "", reader, "")
	require.Equal(t, 200, resp.Code)
	assert.Contains(t, resp.Body.String(), "approval-test-request")
	assert.NotContains(t, request(http.MethodGet, controlAttentionPath, "", outsider, "").Body.String(), "approval-test-request")
	resp = request(http.MethodGet, "/api/v1/control/sessions?provider=codex", "", reader, "")
	require.Equal(t, 200, resp.Code, resp.Body.String())
	assert.Contains(t, resp.Body.String(), id)
	resp = request(http.MethodPost, controlMCPPath, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, reader, "")
	require.Equal(t, 200, resp.Code, resp.Body.String())
	assert.Contains(t, resp.Body.String(), "session_messages")
	assert.NotContains(t, resp.Body.String(), "resume_session")
	resp = request(http.MethodPost, controlMCPPath, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"decide_session_approval","arguments":{"approval_id":"test-request","decision":"allow"}}}`, approver, "")
	require.Equal(t, 200, resp.Code, resp.Body.String())
	assert.Contains(t, resp.Body.String(), `"decision":"allow"`)
	assert.Equal(t, 409, request(http.MethodPost, decision, `{"decision":"deny"}`, admin, "").Code)
	resp = request(http.MethodGet, decisionPoll, "", credential, device)
	require.Equal(t, 200, resp.Code)
	assert.Contains(t, resp.Body.String(), `"decision":"allow"`)
	require.Equal(t, 204, update(fleet.ControlUpdate{Run: run.ID, State: "resolved", Approval: "test-request"}, device))
	require.Equal(t, 204, update(fleet.ControlUpdate{Run: run.ID, State: "succeeded", Attempt: attempt}, device))
	resp = request(http.MethodGet, controlAttentionPath+"?id=approval-test-request", "", reader, "")
	require.Equal(t, 200, resp.Code)
	assert.Contains(t, resp.Body.String(), `"state":"resolved"`)
	assert.NotContains(t, request(http.MethodGet, controlAttentionPath, "", reader, "").Body.String(), "approval-test-request")
	native := `{"native_id":"11111111-1111-4111-8111-111111111111","turn_id":"turn-x","event_id":"event-x","kind":"native_approval"}`
	require.Equal(t, 204, request(http.MethodPost, fleet.ControlNativePath, native, credential, device).Code)
	require.Equal(t, 204, request(http.MethodPost, fleet.ControlNativePath, native, credential, device).Code)
	var inbox attentionPage
	resp = request(http.MethodGet, controlAttentionPath, "", reader, "")
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &inbox))
	require.Len(t, inbox.Items, 1)
	assert.False(t, inbox.Items[0].CanDecide)
	const indexedNative = "remote~codex:11111111-1111-4111-8111-111111111111"
	dbtest.SeedSession(t, s.db.(*db.DB), indexedNative, "project", func(row *db.Session) {
		row.Agent, row.Machine = "codex", device
		row.SourceSessionID = "11111111-1111-4111-8111-111111111111"
	})
	resp = request(http.MethodGet, controlAttentionPath+"?id="+inbox.Items[0].ID, "", approver, "")
	require.Equal(t, 200, resp.Code)
	assert.Contains(t, resp.Body.String(), indexedNative)
	closeNative := strings.Replace(native, "native_approval", "native_closed", 1)
	require.Equal(t, 204, request(http.MethodPost, fleet.ControlNativePath, closeNative, credential, device).Code)
	failed := strings.Replace(native, "native_approval", "failure", 1)
	require.Equal(t, 204, request(http.MethodPost, fleet.ControlNativePath, failed, credential, device).Code)
	resp = request(http.MethodGet, controlAttentionPath, "", reader, "")
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &inbox))
	require.Len(t, inbox.Items, 1)
	assert.Equal(t, "failure", inbox.Items[0].Kind)
	require.Equal(t, 204, request(http.MethodPost, controlAttentionPath+"/"+inbox.Items[0].ID+"/ack", "", admin, "").Code)
	resp = request(http.MethodGet, controlAttentionPath+"?id="+inbox.Items[0].ID, "", reader, "")
	assert.Contains(t, resp.Body.String(), `"acknowledged":true`)
	resp = request(http.MethodGet, "/api/v1/runs/"+run.ID+"?after=4", "", reader, "")
	require.Equal(t, 200, resp.Code)
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &run))
	assert.Equal(t, "succeeded", run.State)
	assert.Len(t, run.Events, 2)
	tokenID := strings.Split(strings.TrimPrefix(approver, fleet.ControlTokenPrefix), ".")[0]
	assert.Equal(t, 200, request(http.MethodDelete, tokens+"/"+tokenID, "", admin, "").Code)
	assert.Equal(t, 401, request(http.MethodGet, path+"/control", "", approver, "").Code)
}
