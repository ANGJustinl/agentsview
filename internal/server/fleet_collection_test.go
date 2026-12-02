package server_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/fleet"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/remotesync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestManagedFleetCollection(t *testing.T) {
	admin := strings.Repeat("a", 40)
	pc, other := strings.Repeat("b", 40), strings.Repeat("c", 40)
	env := setup(t, func(c *config.Config) {
		c.RequireAuth, c.AuthToken = true, admin
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	stopped := make(chan error, 1)
	go func() { stopped <- env.srv.Serve(listener) }()
	t.Cleanup(func() {
		_ = listener.Close()
		<-stopped
	})
	ids := map[string]fleet.Identity{}
	for id, credential := range map[string]string{"pc": pc, "other": other} {
		sum := sha256.Sum256([]byte(credential))
		ids[id] = fleet.Identity{Name: id, Digest: hex.EncodeToString(sum[:])}
	}
	data, err := json.Marshal(ids)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(env.dataDir, "fleet-identities.json"), data, 0600))
	call := func(method, path, id, key, contentType, provider, revision string, body io.Reader) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), method, "http://127.0.0.1:0"+path, body)
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("X-Device-ID", id)
		req.Header.Set(fleet.CollectionProviderHeader, provider)
		req.Header.Set(fleet.CollectionRevisionHeader, revision)
		req.Header.Set(fleet.CollectionImageHeader, "1")
		res := httptest.NewRecorder()
		env.handler.ServeHTTP(res, req)
		return res
	}
	set := func(device, key, selection string) *httptest.ResponseRecorder {
		return call("PUT", "/api/v1/fleet/devices/"+device+"/collection", device, key, "application/json", "", "", strings.NewReader(selection))
	}
	checkin := func(id, token, revision string) struct {
		Policy fleet.Policy `json:"policy"`
		Job    *fleet.Job   `json:"job"`
	} {
		var body bytes.Buffer
		require.NoError(t, json.NewEncoder(&body).Encode(fleet.Report{
			Version: "v1.0.0", Sync: "idle", Collector: true, Applied: revision,
			Supported: []string{"codex", "claude"}, ImageProjection: parser.FleetImageProjection,
		}))
		res := call("POST", "/api/v1/fleet/checkin", id, token, "application/json", "", "", &body)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		return decode[struct {
			Policy fleet.Policy `json:"policy"`
			Job    *fleet.Job   `json:"job"`
		}](t, res)
	}
	require.Empty(t, checkin("pc", pc, "").Policy.Providers)
	require.Equal(t, 401, set("pc", pc, `{"enabled":true,"providers":["codex"]}`).Code)
	require.Equal(t, 400, set("pc", admin, `{"enabled":true,"providers":["cursor-ide"]}`).Code)
	require.Equal(t, 204, set("pc", admin, `{"enabled":true,"providers":["codex"]}`).Code)
	require.Equal(t, 204, set("other", admin, `{"enabled":true,"providers":["claude"]}`).Code)
	policy := checkin("pc", pc, "").Policy
	assert.Equal(t, []string{"codex"}, policy.Providers)
	otherPolicy := checkin("other", other, "").Policy
	assert.Equal(t, []string{"claude"}, otherPolicy.Providers)
	checkin("pc", pc, policy.Revision)

	const sid = "cd01a42a-97d1-4b2c-8919-42abcf832ee7"
	const file = "source/sessions/2026/01/01/rollout-2026-01-01T00-00-00-" + sid + ".jsonl"
	const log = `{"timestamp":"2026-01-01T00:00:00Z","type":"session_meta","payload":{"id":"` + sid + `","cwd":"/work/demo","originator":"codex_cli_rs"}}
{"timestamp":"2026-01-01T00:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Managed Fleet test"}]}}
{"timestamp":"2026-01-01T00:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Received"}]}}
`
	body, mime := fleetArchive(t, file, log)
	res := call("POST", fleet.CollectionPath, "other", other, mime, "codex", otherPolicy.Revision, bytes.NewReader(body))
	require.Equal(t, http.StatusForbidden, res.Code)
	res = call("POST", fleet.CollectionPath, "pc", pc, mime, "codex", policy.Revision, bytes.NewReader(body))
	require.Equal(t, http.StatusNoContent, res.Code, res.Body.String())
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		session, err := env.db.GetSession(t.Context(), "codex:"+sid)
		if assert.NoError(check, err) && assert.NotNil(check, session) {
			assert.Equal(check, "pc", session.Machine)
		}
	}, 5*time.Second, 20*time.Millisecond)

	const parent = "3f7746a2-1111-4111-8111-111111111111"
	const child = "019f41aa-2222-4222-8222-222222222222"
	const stamp = "2026-01-01T10:00:00Z"
	const rollout = "source/sessions/2026/01/01/rollout-2026-01-01T10-00-00-"
	fork := testjsonl.JoinJSONL(
		testjsonl.CodexForkedSessionMetaJSON(child, parent, "/work/demo", "user", stamp),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", stamp),
		testjsonl.CodexMsgJSON("assistant", "shared answer", stamp),
		testjsonl.CodexTokenCountJSON(stamp, 100, 40, 0),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", stamp),
		testjsonl.CodexMsgJSON("assistant", "child answer", stamp),
		testjsonl.CodexTokenCountJSON(stamp, 20, 5, 0),
	)
	body, mime = fleetArchive(t, rollout+child+".jsonl", fork)
	res = call("POST", fleet.CollectionPath, "pc", pc, mime, "codex", policy.Revision, bytes.NewReader(body))
	require.Equal(t, http.StatusNoContent, res.Code, res.Body.String())
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		msgs, err := env.db.GetMessages(t.Context(), "codex:"+child, 0, 10, true)
		assert.NoError(check, err)
		assert.Len(check, msgs, 2)
		assert.Less(check, env.db.GetSessionDataVersion(t.Context(), "codex:"+child), db.CurrentDataVersion())
	}, 5*time.Second, 20*time.Millisecond)

	parentLog := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(parent, "/work/demo", "user", stamp),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", stamp),
		testjsonl.CodexMsgJSON("assistant", "shared answer", stamp),
		testjsonl.CodexTokenCountJSON(stamp, 100, 40, 0),
	)
	body, mime = fleetArchive(t, rollout+parent+".jsonl", parentLog)
	digest := sha256.Sum256(body)
	chunk := func(offset int, part []byte) *httptest.ResponseRecorder {
		path := fmt.Sprintf("%s?upload=%x&size=%d&offset=%d", fleet.CollectionPath, digest, len(body), offset)
		return call("POST", path, "pc", pc, mime, "codex", policy.Revision, bytes.NewReader(part))
	}
	split := len(body) / 2
	bad := bytes.Clone(body)
	bad[split] ^= 1
	require.Equal(t, http.StatusAccepted, chunk(0, bad[:split]).Code)
	require.Equal(t, http.StatusAccepted, chunk(split, bad[split:]).Code)
	badReceipt := chunk(len(body), nil)
	require.Equal(t, http.StatusUnprocessableEntity, badReceipt.Code)
	require.Equal(t, "0", badReceipt.Header().Get(fleet.CollectionOffsetHeader))
	unpublished, err := env.db.GetSession(t.Context(), "codex:"+parent)
	require.NoError(t, err)
	assert.Nil(t, unpublished)
	require.Equal(t, http.StatusAccepted, chunk(0, body[:split]).Code)
	probe := chunk(0, nil)
	require.Equal(t, http.StatusConflict, probe.Code)
	require.Equal(t, fmt.Sprint(split), probe.Header().Get(fleet.CollectionOffsetHeader))
	require.Equal(t, http.StatusAccepted, chunk(split, body[split:]).Code)
	require.Equal(t, http.StatusNoContent, chunk(len(body), nil).Code)
	require.Equal(t, http.StatusNoContent, chunk(0, nil).Code)
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		msgs, err := env.db.GetMessages(t.Context(), "codex:"+child, 0, 10, true)
		assert.NoError(check, err)
		if assert.Len(check, msgs, 1) {
			assert.Equal(check, "child answer", msgs[0].Content)
		}
		assert.Equal(check, db.CurrentDataVersion(), env.db.GetSessionDataVersion(t.Context(), "codex:"+child))
	}, 5*time.Second, 20*time.Millisecond)

	// Pause while the receiver is holding the body open. Publication must
	// use the policy at commit time and must not accept the staged data.
	const pendingFile = "source/sessions/2026/01/01/pending.jsonl"
	body, mime = fleetArchive(t, pendingFile, "not published")
	open := make(chan struct{})
	finish := make(chan struct{})
	reader := &fleetGateReader{Reader: bytes.NewReader(body), open: open, finish: finish}
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response <- call("POST", fleet.CollectionPath, "pc", pc, mime, "codex", policy.Revision, reader)
	}()
	select {
	case <-open:
	case early := <-response:
		t.Fatalf("upload was rejected before staging: %d %s", early.Code, early.Body.String())
	}
	paused := set("pc", admin, `{"enabled":false,"providers":["codex"]}`)
	close(finish)
	require.Equal(t, http.StatusNoContent, paused.Code)
	require.Equal(t, http.StatusForbidden, (<-response).Code)
	require.Equal(t, http.StatusForbidden, chunk(0, nil).Code)
	mirror := remotesync.FleetMirror(env.dataDir, "pc", parser.AgentCodex)
	assert.NoFileExists(t, filepath.Join(mirror, filepath.FromSlash(pendingFile)))

	_, err = (fleet.Store{Dir: env.dataDir}).Queue("safe-update", "v1.1.0", []string{"pc"})
	require.NoError(t, err)
	assign := checkin("pc", pc, policy.Revision)
	assert.Empty(t, assign.Policy.Providers)
	require.NotNil(t, assign.Job)
	assert.Equal(t, "v1.1.0", assign.Job.Version)
	sessions, err := env.db.ListSessions(t.Context(), db.SessionFilter{Machine: "pc"})
	require.NoError(t, err)
	assert.Len(t, sessions.Sessions, 2)

	global := func(value string) *httptest.ResponseRecorder {
		return call("PUT", "/api/v1/personal/settings", "", admin, "application/json", "", "", strings.NewReader(value))
	}
	disabled := global(`{"pages":["desk"],"providers":["codex"]}`)
	require.Equal(t, http.StatusOK, disabled.Code, disabled.Body.String())
	assert.Empty(t, checkin("other", other, "").Policy.Providers)
	enabled := global(`{"pages":["desk"],"providers":["codex","claude"]}`)
	require.Equal(t, http.StatusOK, enabled.Code, enabled.Body.String())
	fresh := checkin("other", other, "").Policy
	assert.Equal(t, []string{"claude"}, fresh.Providers)
	assert.NotEqual(t, otherPolicy.Revision, fresh.Revision)
}

func fleetArchive(t *testing.T, file, content string) ([]byte, string) {
	t.Helper()
	return fleetArchiveBatch(t, remotesync.FleetBatch{
		Targets:  remotesync.TargetSet{Dirs: map[parser.AgentType][]string{parser.AgentCodex: {"/source/sessions"}}},
		Expected: []string{file},
	}, file, content, time.Time{})
}

func fleetArchiveBatch(t *testing.T, batch remotesync.FleetBatch, file, content string, modified time.Time) ([]byte, string) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	require.NoError(t, writer.SetBoundary(fleet.CollectionMultipartBoundary))
	meta, err := writer.CreateFormField("targets")
	require.NoError(t, err)
	require.NoError(t, json.NewEncoder(meta).Encode(batch))
	part, err := writer.CreateFormFile("archive", "sources.tar.gz")
	require.NoError(t, err)
	gzipBody := gzip.NewWriter(part)
	archive := tar.NewWriter(gzipBody)
	if file != "" {
		require.NoError(t, archive.WriteHeader(&tar.Header{Name: file, Mode: 0600, Size: int64(len(content)), ModTime: modified}))
		_, err = io.WriteString(archive, content)
		require.NoError(t, err)
	}
	require.NoError(t, archive.Close())
	require.NoError(t, gzipBody.Close())
	require.NoError(t, writer.Close())
	return body.Bytes(), writer.FormDataContentType()
}

func TestManagedFleetRepullRequiresBothInventories(t *testing.T) {
	const root = "/device/codex"
	const otherRoot = "/device/archived"
	const rollout = "rollout-2026-01-01T00-00-00-"
	const stamp = "2026-01-01T00:00:00Z"
	admin := strings.Repeat("a", 40)
	keys := map[string]string{"first": strings.Repeat("i", 40), "second": strings.Repeat("j", 40)}
	env := setup(t, func(c *config.Config) { c.RequireAuth, c.AuthToken = true, admin })
	identities := make(map[string]fleet.Identity)
	for id, token := range keys {
		sum := sha256.Sum256([]byte(token))
		identities[id] = fleet.Identity{Name: id, Digest: hex.EncodeToString(sum[:])}
	}
	writeJSON := func(name string, value any) {
		body, err := json.Marshal(value)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(env.dataDir, name), body, 0600))
	}
	writeJSON("fleet-identities.json", identities)
	writeJSON("fleet-repull.json", fleet.RepullPlan{
		Generation: "candidate-one",
		Devices: map[string]map[string][]string{
			"first":  {"codex": {root}},
			"second": {"codex": {root, otherRoot}},
		},
	})
	const archivedID = "codex:archived-before-repull"
	require.NoError(t, env.db.UpsertSession(t.Context(), db.Session{ID: archivedID, Agent: "codex", Machine: "second", Project: "archive"}))
	baselinePath := filepath.Join(t.TempDir(), "baseline.db")
	baseline := dbtest.OpenTestDBAt(t, baselinePath)
	archiveRoot := filepath.Join(t.TempDir(), "source")
	const missing = "d82bb1e9-0000-4000-8000-111111111111"
	const curated = "d82bb1e9-0000-4000-8000-222222222222"
	const pinned = "d82bb1e9-0000-4000-8000-333333333333"
	for _, store := range []*db.DB{env.db, baseline} {
		if store == baseline {
			require.NoError(t, store.UpsertSession(t.Context(), db.Session{
				ID: archivedID, Agent: "codex", Machine: "second", Project: "archive",
			}))
		}
		for _, sid := range []string{missing, curated, pinned} {
			file := filepath.Join(archiveRoot, rollout+sid+".jsonl")
			require.NoError(t, store.UpsertSession(t.Context(), db.Session{
				ID: "codex:" + sid, Agent: "codex", Machine: "second", Project: "archive", FilePath: &file,
			}))
		}
		require.NoError(t, store.Update(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), "INSERT INTO session_labels(session_id,label,created_at) VALUES(?,?,?)", "codex:"+curated, "preserve", stamp)
			return err
		}))
		require.NoError(t, store.InsertMessages(t.Context(), []db.Message{
			{SessionID: "codex:" + pinned, Ordinal: 0, Role: "user", Content: "Keep this note"},
		}))
		require.NoError(t, store.Update(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `INSERT INTO pinned_messages(session_id,message_id,ordinal,note,created_at)
				SELECT session_id,id,ordinal,'important',? FROM messages WHERE session_id=?`, stamp, "codex:"+pinned)
			return err
		}))
	}
	writeJSON("fleet-repull-archive.json", map[string]any{
		"baseline": baselinePath,
		"roots":    []map[string]string{{"device": "second", "provider": "codex", "source_root": root, "archive_root": archiveRoot}},
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	stopped := make(chan error, 1)
	go func() { stopped <- env.srv.Serve(listener) }()
	t.Cleanup(func() {
		_ = listener.Close()
		<-stopped
	})

	call := func(method, path, id, token, revision, contentType string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), method, "http://127.0.0.1:0"+path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Device-ID", id)
		req.Header.Set("Content-Type", contentType)
		req.Header.Set(fleet.CollectionProviderHeader, "codex")
		req.Header.Set(fleet.CollectionImageHeader, fmt.Sprint(parser.FleetImageProjection))
		req.Header.Set(fleet.CollectionRevisionHeader, revision)
		res := httptest.NewRecorder()
		env.handler.ServeHTTP(res, req)
		return res
	}
	checkin := func(id, revision, status string) fleet.Policy {
		body, err := json.Marshal(fleet.Report{
			Version: "v1.0.0", Sync: status, Collector: true, Applied: revision,
			Supported: []string{"codex"}, ImageProjection: parser.FleetImageProjection,
		})
		require.NoError(t, err)
		res := call("POST", "/api/v1/fleet/checkin", id, keys[id], "", "application/json", body)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		reply := decode[struct {
			Policy fleet.Policy `json:"policy"`
			Repull bool         `json:"repull"`
		}](t, res)
		require.True(t, reply.Repull)
		return reply.Policy
	}
	for id := range keys {
		res := call("PUT", "/api/v1/fleet/devices/"+id+"/collection", "", admin, "", "application/json",
			[]byte(`{"enabled":true,"providers":["codex"]}`))
		require.Equal(t, http.StatusNoContent, res.Code, res.Body.String())
	}
	upload := func(id, revision string, batch remotesync.FleetBatch, file, content string) int {
		ts, err := time.Parse(time.RFC3339, stamp)
		require.NoError(t, err)
		body, mime := fleetArchiveBatch(t, batch, file, content, ts)
		return call("POST", fleet.CollectionPath, id, keys[id], revision, mime, body).Code
	}
	readStatus := func() *httptest.ResponseRecorder {
		return call("GET", fleet.RepullStatusPath, "", admin, "", "", nil)
	}
	type status struct {
		Generation string `json:"generation"`
		Ready      bool   `json:"ready"`
		Devices    map[string]map[string]struct {
			Status string `json:"status"`
			Files  int    `json:"files"`
		} `json:"devices"`
	}
	run := func(id, sid string, roots []string) {
		policy := checkin(id, "", "idle")
		require.NotEmpty(t, policy.Revision)
		checkin(id, policy.Revision, "syncing")
		ts, err := time.Parse(time.RFC3339, stamp)
		require.NoError(t, err)
		file := root + "/" + rollout + sid + ".jsonl"
		targets := remotesync.TargetSet{Dirs: map[parser.AgentType][]string{parser.AgentCodex: roots}}
		content := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(sid, "/work/demo", "user", stamp),
			testjsonl.CodexMsgJSON("user", id+" repull", stamp),
		)
		body := remotesync.FleetBatch{
			Targets: targets, Expected: []string{strings.TrimPrefix(file, "/")},
		}
		require.Equal(t, http.StatusNoContent, upload(id, policy.Revision, body, strings.TrimPrefix(file, "/"), content))
		body.Expected = nil
		body.Inventory = &remotesync.Manifest{Files: []remotesync.ManifestEntry{{Path: file, Size: int64(len(content)), MtimeNS: ts.UnixNano()}}}
		if id == "second" {
			body.Targets.Dirs[parser.AgentCodex] = []string{root}
			require.Equal(t, http.StatusBadRequest, upload(id, policy.Revision, body, "", ""))
			body.Targets.Dirs[parser.AgentCodex] = roots
		}
		require.Equal(t, http.StatusNoContent, upload(id, policy.Revision, body, "", ""))
		checkin(id, policy.Revision, "succeeded")
		require.EventuallyWithT(t, func(check *assert.CollectT) {
			res := readStatus()
			if !assert.Equal(check, http.StatusOK, res.Code, res.Body.String()) {
				return
			}
			var current status
			if assert.NoError(check, json.Unmarshal(res.Body.Bytes(), &current)) {
				assert.Equal(check, "verified", current.Devices[id]["codex"].Status)
				assert.Equal(check, 1, current.Devices[id]["codex"].Files)
			}
		}, 5*time.Second, 30*time.Millisecond)
	}
	run("first", "3368320c-00ff-4000-8000-111111111111", []string{root})
	first := decode[status](t, readStatus())
	assert.Equal(t, "candidate-one", first.Generation)
	assert.False(t, first.Ready)
	assert.Equal(t, "unavailable", first.Devices["second"]["codex"].Status)
	run("second", "3368320c-00ff-4000-8000-222222222222", []string{root, otherRoot})
	assert.True(t, decode[status](t, readStatus()).Ready)
	archiveAPI := fleet.RepullStatusPath + "/archive"
	res := call("GET", archiveAPI, "", admin, "", "", nil)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	type archiveReview struct {
		Hash    string `json:"review_sha256"`
		Applied bool   `json:"applied"`
		Retire  []struct {
			ID string `json:"id"`
		} `json:"retire"`
	}
	review := decode[archiveReview](t, res)
	require.Len(t, review.Retire, 1)
	assert.Equal(t, "codex:"+missing, review.Retire[0].ID)
	assert.False(t, review.Applied)
	require.Equal(t, http.StatusConflict, call("POST", archiveAPI, "", admin, "", "application/json",
		[]byte(`{"confirm_sha256":"`+strings.Repeat("0", 64)+`"}`)).Code)
	ok := call("POST", archiveAPI, "", admin, "", "application/json",
		[]byte(`{"confirm_sha256":"`+review.Hash+`"}`))
	require.Equal(t, http.StatusOK, ok.Code, ok.Body.String())
	assert.True(t, decode[archiveReview](t, ok).Applied)
	assert.True(t, decode[archiveReview](t, call("GET", archiveAPI, "", admin, "", "", nil)).Applied)
	lost, err := env.db.GetSession(t.Context(), "codex:"+missing)
	require.NoError(t, err)
	assert.Nil(t, lost)
	stored, err := baseline.GetSession(t.Context(), "codex:"+missing)
	require.NoError(t, err)
	require.NotNil(t, stored)
	stored, err = env.db.GetSession(t.Context(), "codex:"+curated)
	require.NoError(t, err)
	require.NotNil(t, stored)
	stored, err = env.db.GetSession(t.Context(), "codex:"+pinned)
	require.NoError(t, err)
	require.NotNil(t, stored)
	var note string
	require.NoError(t, env.db.Reader().QueryRowContext(t.Context(), "SELECT note FROM pinned_messages WHERE session_id=?", "codex:"+pinned).Scan(&note))
	assert.Equal(t, "important", note)
	legacy, err := env.db.GetSession(t.Context(), archivedID)
	require.NoError(t, err)
	require.NotNil(t, legacy)
	res = call("PUT", "/api/v1/fleet/devices/second/collection", "", admin, "", "application/json",
		[]byte(`{"enabled":false,"providers":["codex"]}`))
	require.Equal(t, http.StatusNoContent, res.Code)
	paused := decode[status](t, readStatus())
	assert.False(t, paused.Ready)
	assert.Equal(t, "disabled", paused.Devices["second"]["codex"].Status)
	res = call("PUT", "/api/v1/fleet/devices/second/collection", "", admin, "", "application/json",
		[]byte(`{"enabled":true,"providers":["codex"]}`))
	require.Equal(t, http.StatusNoContent, res.Code)
	run("second", "3368320c-00ff-4000-8000-222222222222", []string{root, otherRoot})
	fresh := decode[archiveReview](t, call("GET", archiveAPI, "", admin, "", "", nil))
	require.NotEqual(t, review.Hash, fresh.Hash)
	payload := []byte(`{"confirm_sha256":"` + fresh.Hash + `"}`)
	promote := fleet.RepullStatusPath + "/promote"
	require.Equal(t, http.StatusConflict, call("POST", promote, "", admin, "", "application/json", payload).Code)
	require.Equal(t, http.StatusOK, call("POST", archiveAPI, "", admin, "", "application/json", payload).Code)
	require.Equal(t, http.StatusNoContent, call("POST", promote, "", admin, "", "application/json", payload).Code)
	require.Equal(t, http.StatusNoContent, call("POST", promote, "", admin, "", "application/json", payload).Code)
	report, err := json.Marshal(fleet.Report{Version: "v1.0.0", Sync: "idle", Collector: true,
		Supported: []string{"codex"}, ImageProjection: parser.FleetImageProjection})
	require.NoError(t, err)
	reply := decode[struct {
		Repull bool         `json:"repull"`
		Policy fleet.Policy `json:"policy"`
	}](t, call("POST", "/api/v1/fleet/checkin", "second", keys["second"], "", "application/json", report))
	assert.False(t, reply.Repull)
	assert.Equal(t, []string{"codex"}, reply.Policy.Providers)
}

type fleetGateReader struct {
	io.Reader
	open, finish chan struct{}
}

func (r *fleetGateReader) Read(p []byte) (int, error) {
	if r.open != nil {
		close(r.open)
		<-r.finish
		r.open = nil
	}
	return r.Reader.Read(p)
}
