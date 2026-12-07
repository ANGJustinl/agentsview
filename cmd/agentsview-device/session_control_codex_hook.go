package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/fleet"
)

// CodexControlHook observes native events and writes no permission decision.
func runCodexControlHook(ctx context.Context, file string, input io.Reader) error {
	if os.Getenv("AGENTSVIEW_CONTROL_RUN_ID") != "" {
		return nil
	}
	var hook struct {
		Name    string          `json:"hook_event_name"`
		Session string          `json:"session_id"`
		Turn    string          `json:"turn_id"`
		Cwd     string          `json:"cwd"`
		Tool    string          `json:"tool_name"`
		ToolID  string          `json:"tool_use_id"`
		Input   json.RawMessage `json:"tool_input"`
		Status  string          `json:"status"`
	}
	if err := json.NewDecoder(io.LimitReader(input, 64<<10)).Decode(&hook); err != nil {
		return err
	}
	if !nativeThreadID.MatchString(hook.Session) || hook.Turn == "" || len(hook.Turn) > 128 {
		return nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var c config
	if err := json.Unmarshal(data, &c); err != nil {
		return err
	}
	if c.RawCredential != "" {
		c.Token = c.RawCredential
	}
	u, err := url.Parse(c.Host)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" ||
		u.Fragment != "" || len(c.Token) < 32 || c.Device == "" {
		return errors.New("Codex hook requires an enrolled HTTPS Hub")
	}
	dir, err := allowedControlDir(hook.Cwd, c)
	if err != nil {
		return err
	}
	in := fleet.ControlNativeEvent{NativeID: hook.Session, TurnID: hook.Turn, Cwd: dir}
	switch hook.Name {
	case "PermissionRequest":
		in.Kind, in.EventID = "native_approval", hook.ToolID
		if in.EventID == "" {
			in.EventID = rand.Text()
		}
		// The original prompt owns the decision. Only report the tool name.
		in.Detail = hook.Tool
	case "PostModelRequest":
		if hook.Status != "failed" || !controlFileExists(c.ControlCodexPath) {
			return nil
		}
		// A failed request may still be retried inside this turn. The polling
		// worker checks the stored outcome later, outside the native hook.
		if !controlRunID.MatchString(in.TurnID) {
			return nil
		}
		dir := filepath.Join(filepath.Dir(file), "session-control", "native-failures")
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		in.Kind = "failure"
		payload, err := json.Marshal(in)
		if err != nil {
			return err
		}
		return persist(filepath.Join(dir, in.TurnID+".json"), payload, 0600)
	case "Stop", "Interrupt", "SessionEnd":
		in.Kind = "native_closed"
	default:
		return nil
	}
	client := controlClient{cfg: c, http: &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	_, err = client.request(ctx, http.MethodPost, fleet.ControlNativePath, in, nil)
	return err
}

func watchCodexNativeFailures(ctx context.Context, c config, client controlClient, dir string) {
	for controlDelay(ctx, 15*time.Second) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			info, err := entry.Info()
			if err != nil || time.Since(info.ModTime()) < 12*time.Second {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			if time.Since(info.ModTime()) > 10*time.Minute {
				_ = os.Remove(path)
				continue
			}
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			var event fleet.ControlNativeEvent
			if json.Unmarshal(data, &event) != nil || !nativeThreadID.MatchString(event.NativeID) || event.Kind != "failure" {
				_ = os.Remove(path)
				continue
			}
			cwd, err := allowedControlDir(event.Cwd, c)
			if err != nil {
				_ = os.Remove(path)
				continue
			}
			reason, status := codexNativeFailure(ctx, c.ControlCodexPath, cwd, event.NativeID, event.TurnID)
			switch status {
			case "failed":
				event.Detail = reason
				_, err = client.request(ctx, http.MethodPost, fleet.ControlNativePath, event, nil)
				if err != nil {
					continue
				}
			case "completed", "interrupted", "advanced":
			default:
				continue
			}
			// A later hook may have replaced the candidate during the check.
			if current, err := os.Stat(path); err == nil && os.SameFile(info, current) && current.ModTime().Equal(info.ModTime()) {
				_ = os.Remove(path)
			}
		}
	}
}

// Check only the matching most recent turn. Stop can fire for turns without
// any failure, so absence of terminal evidence is never treated as failure.
func codexNativeFailure(parent context.Context, path, dir, thread, turn string) (string, string) {
	ctx, cancel := context.WithTimeout(parent, 75*time.Second)
	defer cancel()
	proc := exec.CommandContext(ctx, path, "app-server", "--listen", "stdio://")
	proc.Dir = dir
	in, err := proc.StdinPipe()
	if err != nil {
		return "", ""
	}
	defer in.Close()
	out, err := proc.StdoutPipe()
	if err != nil || proc.Start() != nil {
		return "", ""
	}
	defer func() { cancel(); _ = proc.Wait() }()
	events := make(chan codexControlMessage, 8)
	go readCodexControl(ctx, out, events)
	enc := json.NewEncoder(in)
	if enc.Encode(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"clientInfo": map[string]string{
		"name": "agentsview", "title": "AgentsView", "version": version}}}) != nil {
		return "", ""
	}
	for {
		select {
		case <-ctx.Done():
			return "", ""
		case event, ok := <-events:
			if !ok {
				return "", ""
			}
			if event.Method != "" {
				continue
			}
			switch string(event.ID) {
			case "1":
				if len(event.Result) == 0 || enc.Encode(map[string]any{"method": "initialized"}) != nil ||
					enc.Encode(map[string]any{"id": 2, "method": "thread/turns/list", "params": map[string]any{
						"threadId": thread, "limit": 1, "itemsView": "notLoaded",
					}}) != nil {
					return "", ""
				}
			case "2":
				var result struct {
					Data []struct {
						ID, Status string
						Error      struct{ Message string }
					}
				}
				if json.Unmarshal(event.Result, &result) != nil || len(result.Data) != 1 {
					return "", ""
				}
				if result.Data[0].ID != turn {
					return "", "advanced"
				}
				return strings.TrimSpace(result.Data[0].Error.Message), result.Data[0].Status
			}
		}
	}
}
