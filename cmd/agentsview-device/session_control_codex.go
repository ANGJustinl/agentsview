package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/fleet"
)

var errCodexUnconfirmed = errors.New("native turn outcome could not be confirmed")
var errControlInterrupted = errors.New("native turn interrupted")
var nativeThreadID = regexp.MustCompile(`^[a-fA-F0-9]{8}(-[a-fA-F0-9]{4}){3}-[a-fA-F0-9]{12}$`)

type codexControlMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
	Params json.RawMessage `json:"params"`
}

type codexControlEvent struct {
	ThreadID  string                  `json:"threadId"`
	TurnID    string                  `json:"turnId"`
	ItemID    string                  `json:"itemId"`
	RequestID json.RawMessage         `json:"requestId"`
	Command   string                  `json:"command"`
	Cwd       string                  `json:"cwd"`
	Questions []fleet.ControlQuestion `json:"questions"`
	Turn      struct {
		ID, Status string
		Error      struct{ Message string }
	} `json:"turn"`
	Item struct {
		ID      string          `json:"id"`
		Type    string          `json:"type"`
		Changes json.RawMessage `json:"changes"`
	} `json:"item"`
}

type codexApproval struct {
	id        string
	native    json.RawMessage
	due       time.Time
	sent      bool
	questions []fleet.ControlQuestion
	answers   map[string]map[string][]string
	index     int
}

func (a *codexApproval) offerQuestion(ctx context.Context, client controlClient, run string) error {
	q := a.questions[a.index]
	a.id = rand.Text()
	a.due = time.Now().Add(5 * time.Minute)
	return client.update(ctx, fleet.ControlUpdate{Run: run, State: "waiting", Approval: a.id, Kind: "question", Detail: q.Text, Question: &q})
}

func codexQuestionError(writer *json.Encoder, id json.RawMessage) error {
	return writer.Encode(map[string]any{"id": id, "error": map[string]any{"code": -32000, "message": "Question cannot be answered by this client"}})
}

func runCodexTurn(ctx context.Context, c config, client controlClient, run fleet.ControlRun) error {
	if !nativeThreadID.MatchString(run.NativeID) {
		return errors.New("archive has no native Codex thread ID")
	}
	dir, err := allowedControlDir(run.Cwd, c)
	if err != nil {
		return err
	}
	if info, err := os.Stat(c.ControlCodexPath); err != nil || !info.Mode().IsRegular() {
		return errors.New("configured Codex executable is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Minute)
	defer cancel()
	args := []string{"app-server", "--listen", "stdio://"}
	if c.ControlCodexProxy {
		args = []string{"app-server", "proxy"}
	}
	proc := exec.CommandContext(ctx, c.ControlCodexPath, args...)
	proc.Dir = dir
	proc.Env = append(os.Environ(), "AGENTSVIEW_CONTROL_RUN_ID="+run.ID)
	proc.WaitDelay = 3 * time.Second
	in, err := proc.StdinPipe()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := proc.StdoutPipe()
	if err != nil {
		return err
	}
	if err = proc.Start(); err != nil {
		return errors.New("could not start the Codex control connection")
	}
	defer func() { cancel(); _ = proc.Wait() }()
	messages := make(chan codexControlMessage, 16)
	go readCodexControl(ctx, out, messages)
	writer := json.NewEncoder(in)
	call := func(id int, method string, p any) error {
		return writer.Encode(map[string]any{"id": id, "method": method, "params": p})
	}
	if err = call(1, "initialize", map[string]any{"clientInfo": map[string]string{"name": "agentsview", "title": "AgentsView", "version": version}}); err != nil {
		return err
	}
	read := func(want, method string, pending *[]codexControlMessage) (json.RawMessage, error) {
		budget := 25 * time.Second
		switch method {
		case "initialize":
			// A cold start loads the user's Codex configuration and databases.
			budget = 45 * time.Second
		case "thread/resume":
			// Resumption loads the native rollout and initializes its tools.
			// This call has not submitted the next prompt yet.
			budget = 75 * time.Second
		}
		handshake, cancelHandshake := context.WithTimeout(ctx, budget)
		defer cancelHandshake()
		for {
			select {
			case <-handshake.Done():
				return nil, fmt.Errorf("Codex %s: %w", method, handshake.Err())
			case m, ok := <-messages:
				if !ok {
					return nil, fmt.Errorf("Codex %s: %w", method, io.ErrUnexpectedEOF)
				}
				if string(m.ID) == want && m.Method == "" {
					if len(m.Error) > 0 && string(m.Error) != "null" {
						return nil, fmt.Errorf("Codex refused %s", method)
					}
					return m.Result, nil
				}
				if pending != nil {
					if len(*pending) == 32 {
						return nil, errors.New("Codex sent too many events before acknowledging the turn")
					}
					*pending = append(*pending, m)
				}
			}
		}
	}
	if _, err = read("1", "initialize", nil); err != nil {
		return err
	}
	if err = writer.Encode(map[string]any{"method": "initialized"}); err != nil {
		return err
	}
	if err = call(2, "thread/read", map[string]any{"threadId": run.NativeID, "includeTurns": false}); err != nil {
		return err
	}
	threadResult, err := read("2", "thread/read", nil)
	if err != nil {
		return err
	}
	if err = validateCodexThread(threadResult, run.NativeID, dir, c, true); err != nil {
		return err
	}
	if err = call(3, "thread/resume", map[string]any{"threadId": run.NativeID, "cwd": dir, "approvalPolicy": "on-request", "sandbox": "read-only"}); err != nil {
		return err
	}
	resumed, err := read("3", "thread/resume", nil)
	if err != nil {
		return err
	}
	if err = validateCodexThread(resumed, run.NativeID, dir, c, false); err != nil {
		return err
	}
	if err = client.update(ctx, fleet.ControlUpdate{Run: run.ID, State: "running"}); err != nil {
		return err
	}
	if err = call(4, "turn/start", map[string]any{"threadId": run.NativeID, "approvalPolicy": "on-request", "input": []map[string]any{{"type": "text", "text": run.Prompt, "text_elements": []any{}}}}); err != nil {
		return errors.Join(errCodexUnconfirmed, err)
	}
	var early []codexControlMessage
	started, err := read("4", "turn/start", &early)
	if err != nil {
		return errors.Join(errCodexUnconfirmed, err)
	}
	var turn codexControlEvent
	if json.Unmarshal(started, &turn) != nil || turn.Turn.ID == "" {
		return errCodexUnconfirmed
	}
	return waitCodexTurn(ctx, client, run, turn.Turn.ID, writer, early, messages)
}

func validateCodexThread(data json.RawMessage, id, dir string, c config, allowUnloaded bool) error {
	var result struct {
		Thread struct {
			ID, Cwd string
			Status  struct{ Type string }
		}
	}
	if json.Unmarshal(data, &result) != nil || result.Thread.ID != id {
		return errors.New("native Codex thread could not be verified")
	}
	state := result.Thread.Status.Type
	if state != "idle" && !(allowUnloaded && state == "notLoaded") {
		return errors.New("native Codex thread is active or unavailable")
	}
	threadDir, err := allowedControlDir(result.Thread.Cwd, c)
	if err != nil || !sameControlDir(dir, threadDir) {
		return errors.New("native thread has a different working directory")
	}
	return nil
}

func sameControlDir(a, b string) bool {
	first, err := os.Stat(a)
	if err != nil {
		return false
	}
	second, err := os.Stat(b)
	return err == nil && os.SameFile(first, second)
}

func readCodexControl(ctx context.Context, r io.Reader, messages chan<- codexControlMessage) {
	defer close(messages)
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 32<<10), 8<<20)
	for scanner.Scan() {
		var msg codexControlMessage
		if json.Unmarshal(scanner.Bytes(), &msg) != nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case messages <- msg:
		}
	}
}

func sendCodexDecision(writer *json.Encoder, native json.RawMessage, allow bool) error {
	decision := "decline"
	if allow {
		decision = "accept"
	}
	return writer.Encode(map[string]any{"id": native, "result": map[string]string{"decision": decision}})
}

func waitCodexTurn(ctx context.Context, client controlClient, run fleet.ControlRun, turnID string, writer *json.Encoder, early []codexControlMessage, messages <-chan codexControlMessage) error {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	buffered := make(chan codexControlMessage, len(early))
	for _, msg := range early {
		buffered <- msg
	}
	stream := messages
	if len(buffered) > 0 {
		stream = buffered
	}
	var approval *codexApproval
	var fileChangeID string
	var fileChanges json.RawMessage
	for {
		select {
		case <-ctx.Done():
			return errors.Join(errCodexUnconfirmed, ctx.Err())
		case <-tick.C:
			if approval == nil || approval.sent {
				continue
			}
			var decision fleet.ControlApproval
			check, cancel := context.WithTimeout(ctx, 4*time.Second)
			_, err := client.request(check, http.MethodGet, "/api/v1/fleet/control/decision?id="+url.QueryEscape(approval.id), nil, &decision)
			cancel()
			expired := time.Now().After(approval.due)
			if !expired && (err != nil || decision.ID != approval.id || decision.Run != run.ID ||
				(decision.State != "decided" && decision.State != "expired" && decision.State != "closed")) {
				continue
			}
			if len(approval.questions) > 0 {
				q := approval.questions[approval.index]
				if expired || decision.State != "decided" || decision.Decision != "answer" || !q.Accepts(decision.Answer) {
					err = codexQuestionError(writer, approval.native)
				} else {
					approval.answers[q.ID] = map[string][]string{"answers": {decision.Answer}}
					if approval.index+1 < len(approval.questions) {
						if err := client.update(ctx, fleet.ControlUpdate{Run: run.ID, Approval: approval.id, State: "returned"}); err != nil {
							return errors.Join(errCodexUnconfirmed, err)
						}
						approval.index++
						if err := approval.offerQuestion(ctx, client, run.ID); err != nil {
							return errors.Join(errCodexUnconfirmed, err)
						}
						continue
					}
					err = writer.Encode(map[string]any{"id": approval.native, "result": map[string]any{"answers": approval.answers}})
				}
			} else {
				err = sendCodexDecision(writer, approval.native, !expired && decision.State == "decided" && decision.Decision == "allow")
			}
			if err != nil {
				return errors.Join(errCodexUnconfirmed, err)
			}
			approval.sent = true
		case msg, ok := <-stream:
			if len(buffered) == 0 {
				stream = messages
			}
			if !ok {
				return errCodexUnconfirmed
			}
			var e codexControlEvent
			if json.Unmarshal(msg.Params, &e) != nil || e.ThreadID != run.NativeID {
				continue
			}
			switch msg.Method {
			case "turn/completed":
				if e.Turn.ID != turnID {
					continue
				}
				switch e.Turn.Status {
				case "completed":
					return nil
				case "interrupted":
					return errControlInterrupted
				case "failed":
					if e.Turn.Error.Message != "" {
						return errors.New(e.Turn.Error.Message)
					}
					return errors.New("native Codex turn failed")
				default:
					return errCodexUnconfirmed
				}
			case "item/started", "item/completed":
				if e.TurnID == turnID && e.Item.Type == "fileChange" && len(e.Item.Changes) <= 8000 {
					fileChangeID, fileChanges = e.Item.ID, e.Item.Changes
				}
			case "serverRequest/resolved":
				if approval != nil && string(e.RequestID) == string(approval.native) {
					if err := client.update(ctx, fleet.ControlUpdate{Run: run.ID, Approval: approval.id, State: "resolved"}); err != nil {
						return errors.Join(errCodexUnconfirmed, err)
					}
					approval = nil
				}
			case "item/tool/requestUserInput":
				if e.TurnID != turnID || len(msg.ID) == 0 {
					continue
				}
				valid := approval == nil && len(e.Questions) > 0 && len(e.Questions) <= 16
				seen := make(map[string]bool)
				for _, q := range e.Questions {
					if !q.Valid() || seen[q.ID] {
						valid = false
						break
					}
					seen[q.ID] = true
				}
				if valid {
					next := &codexApproval{native: msg.ID, questions: e.Questions, answers: make(map[string]map[string][]string)}
					if err := next.offerQuestion(ctx, client, run.ID); err == nil {
						approval = next
						continue
					}
				}
				if err := codexQuestionError(writer, msg.ID); err != nil {
					return errors.Join(errCodexUnconfirmed, err)
				}
			case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
				if e.TurnID != turnID || len(msg.ID) == 0 {
					continue
				}
				kind, detail := "command", strings.TrimSpace(e.Command)
				if e.Cwd != "" && detail != "" {
					detail = e.Cwd + "\n" + detail
				}
				if msg.Method == "item/fileChange/requestApproval" {
					kind, detail = "file_change", ""
					if fileChangeID == e.ItemID && len(fileChanges) > 0 {
						detail = string(fileChanges)
					}
				}
				if approval != nil || detail == "" || len(detail) > 8192 {
					if err := sendCodexDecision(writer, msg.ID, false); err != nil {
						return errors.Join(errCodexUnconfirmed, err)
					}
					continue
				}
				id := rand.Text()
				if err := client.update(ctx, fleet.ControlUpdate{Run: run.ID, Approval: id, State: "waiting", Kind: kind, Detail: detail}); err != nil {
					if replyErr := sendCodexDecision(writer, msg.ID, false); replyErr != nil {
						return errors.Join(errCodexUnconfirmed, err, replyErr)
					}
					continue
				}
				approval = &codexApproval{id: id, native: msg.ID, due: time.Now().Add(5 * time.Minute)}
			default:
				if len(msg.ID) > 0 && msg.Method != "" {
					if err := writer.Encode(map[string]any{"id": msg.ID, "error": map[string]any{"code": -32601, "message": "Request requires the native client"}}); err != nil {
						return errors.Join(errCodexUnconfirmed, err)
					}
				}
			}
		}
	}
}
