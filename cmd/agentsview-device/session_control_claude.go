package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	avconfig "go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/fleet"
	"go.kenn.io/agentsview/internal/parser"
)

func runClaudeTurn(ctx context.Context, c config, client controlClient, run fleet.ControlRun) error {
	if !nativeThreadID.MatchString(run.NativeID) {
		return errors.New("archive has no native Claude session ID")
	}
	dir, err := allowedControlDir(run.Cwd, c)
	if err != nil {
		return err
	}
	cfg, err := avconfig.LoadFleetSources([]string{"claude"})
	if err != nil {
		return err
	}
	p, ok := parser.NewProvider(parser.AgentClaude, parser.ProviderConfig{Roots: cfg.ResolveDirs(parser.AgentClaude)})
	if !ok {
		return errors.New("Claude source reader is unavailable")
	}
	source, exists, err := p.FindSource(ctx, parser.FindSourceRequest{RawSessionID: run.NativeID})
	if err != nil || !exists {
		return errors.New("native Claude session is unavailable")
	}
	if err = verifyClaudeWorkspace(source.DisplayPath, dir, c); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Minute)
	defer cancel()
	proc := exec.CommandContext(ctx, c.ControlClaudePath, "--print", "--resume", run.NativeID,
		"--permission-mode", "default", "--output-format", "stream-json", "--verbose", "--settings", c.ControlClaudeSettings)
	proc.Dir = dir
	proc.Stdin = strings.NewReader(run.Prompt)
	proc.Env = append(os.Environ(), "AGENTSVIEW_CONTROL_RUN_ID="+run.ID)
	proc.WaitDelay = 3 * time.Second
	output, err := proc.StdoutPipe()
	if err != nil {
		return err
	}
	if err = client.update(ctx, fleet.ControlUpdate{Run: run.ID, State: "running"}); err != nil {
		return err
	}
	if err = proc.Start(); err != nil {
		return errors.New("could not start the native Claude session")
	}
	defer func() { cancel(); _ = proc.Wait() }()
	confirmed := false
	scanner := bufio.NewScanner(output)
	scanner.Buffer(make([]byte, 32<<10), 8<<20)
	for scanner.Scan() {
		var result struct {
			Type    string `json:"type"`
			Session string `json:"session_id"`
			Error   bool   `json:"is_error"`
		}
		if json.Unmarshal(scanner.Bytes(), &result) == nil && result.Type == "result" && result.Session == run.NativeID {
			if result.Error {
				return errors.New("native Claude turn failed")
			}
			confirmed = true
		}
	}
	if !confirmed {
		return errCodexUnconfirmed
	}
	return nil
}

func verifyClaudeWorkspace(path, dir string, c config) error {
	file, err := os.Open(path)
	if err != nil {
		return errors.New("could not read the native Claude session")
	}
	defer file.Close()
	scanner := bufio.NewScanner(io.LimitReader(file, 2<<20))
	scanner.Buffer(make([]byte, 32<<10), 2<<20)
	for scanner.Scan() {
		var row struct {
			Cwd string `json:"cwd"`
		}
		if json.Unmarshal(scanner.Bytes(), &row) != nil || row.Cwd == "" {
			continue
		}
		native, err := allowedControlDir(row.Cwd, c)
		if err == nil && sameControlDir(native, dir) {
			return nil
		}
		break
	}
	return errors.New("native Claude session has a different working directory")
}

func runClaudePermissionHook(ctx context.Context, file string, input io.Reader, output io.Writer) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var c config
	if err = json.Unmarshal(data, &c); err != nil {
		return err
	}
	if c.RawCredential != "" {
		c.Token = c.RawCredential
	}
	u, err := url.Parse(c.Host)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || len(c.Token) < 32 {
		return errors.New("permission hook needs an enrolled HTTPS Hub")
	}
	var hook struct {
		Event   string          `json:"hook_event_name"`
		Session string          `json:"session_id"`
		Cwd     string          `json:"cwd"`
		Tool    string          `json:"tool_name"`
		Input   json.RawMessage `json:"tool_input"`
	}
	if err = json.NewDecoder(io.LimitReader(input, 32<<10)).Decode(&hook); err != nil {
		return err
	}
	if hook.Event != "PermissionRequest" || !nativeThreadID.MatchString(hook.Session) ||
		hook.Tool == "" || len(hook.Input) == 0 || len(hook.Tool)+len(hook.Input) > 8190 {
		return nil
	}
	if _, err = allowedControlDir(hook.Cwd, c); err != nil {
		return err
	}
	client := controlClient{cfg: c, http: &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	id := rand.Text()
	managed := os.Getenv("AGENTSVIEW_CONTROL_RUN_ID")
	in := struct {
		fleet.ControlUpdate
		NativeID string `json:"native_id"`
		Cwd      string `json:"cwd"`
	}{fleet.ControlUpdate{Run: managed, Approval: id, Detail: hook.Tool + "\n" + string(hook.Input)}, hook.Session, hook.Cwd}
	var approval fleet.ControlApproval
	_, err = client.request(ctx, http.MethodPost, "/api/v1/fleet/control/observe", in, &approval)
	if err != nil {
		return err
	}
	if approval.ID != id || approval.Run == "" || managed != "" && approval.Run != managed {
		return errors.New("unexpected approval identity")
	}
	state := "closed"
	defer func() {
		cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer done()
		_ = client.update(cleanup, fleet.ControlUpdate{Run: approval.Run, Approval: id, State: state})
	}()
	for controlDelay(ctx, time.Second) {
		var current fleet.ControlApproval
		_, err = client.request(ctx, http.MethodGet, "/api/v1/fleet/control/decision?id="+url.QueryEscape(id), nil, &current)
		if err != nil || current.ID != id || current.Run != approval.Run {
			continue
		}
		if current.State == "expired" || current.State == "closed" {
			return nil
		}
		if current.State != "decided" {
			continue
		}
		decision := map[string]string{"behavior": current.Decision}
		if current.Decision == "deny" {
			decision["message"] = "Denied in AgentsView"
		}
		err = json.NewEncoder(output).Encode(map[string]any{"hookSpecificOutput": map[string]any{
			"hookEventName": "PermissionRequest", "decision": decision,
		}})
		if err == nil {
			state = "returned"
		}
		return err
	}
	return nil
}
