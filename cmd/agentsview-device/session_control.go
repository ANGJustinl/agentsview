package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/fleet"
)

type controlHTTPError struct{ status int }

func (e controlHTTPError) Error() string {
	return fmt.Sprintf("session control returned HTTP %d", e.status)
}

type controlClient struct {
	cfg     config
	http    *http.Client
	attempt string
}

func (c controlClient) request(ctx context.Context, method, path string, in, out any) (bool, error) {
	var payload []byte
	var err error
	if in != nil {
		payload, err = json.Marshal(in)
		if err != nil {
			return false, err
		}
	}
	req, err := imageHubRequest(ctx, c.cfg, method, path, bytes.NewReader(payload))
	if err != nil {
		return false, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 204 {
		return false, nil
	}
	if resp.StatusCode != 200 {
		return false, controlHTTPError{resp.StatusCode}
	}
	if out != nil {
		return true, json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(out)
	}
	return true, nil
}

func (c controlClient) update(ctx context.Context, event fleet.ControlUpdate) error {
	if event.Attempt == "" {
		event.Attempt = c.attempt
	}
	_, err := c.request(ctx, http.MethodPost, fleet.ControlUpdatePath, event, nil)
	return err
}

func runControlWorker(ctx context.Context, file string) error {
	body, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var c config
	if err = json.Unmarshal(body, &c); err != nil {
		return err
	}
	if c.RawCredential != "" {
		c.Token = c.RawCredential
	}
	origin, err := url.Parse(c.Host)
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil ||
		origin.RawQuery != "" || origin.Fragment != "" || c.Device == "" || len(c.Token) < 32 {
		return errors.New("session control requires an enrolled HTTPS Hub")
	}
	providers := []string{}
	if controlFileExists(c.ControlCodexPath) {
		providers = append(providers, "codex")
	}
	if controlFileExists(c.ControlClaudePath) && controlFileExists(c.ControlClaudeSettings) {
		providers = append(providers, "claude")
	}
	if (!c.ControlAllWorkspaces && len(c.ControlRoots) == 0) || len(providers) == 0 {
		return errors.New("configure a native executable and at least one workspace in ControlRoots")
	}
	for _, root := range c.ControlRoots {
		if !filepath.IsAbs(root) || filepath.Dir(filepath.Clean(root)) == filepath.Clean(root) {
			return errors.New("configure individual workspace roots for session control")
		}
	}
	stateDir := filepath.Join(filepath.Dir(file), "session-control")
	if err = os.MkdirAll(stateDir, 0700); err != nil {
		return err
	}
	unlock, err := tryLock(stateDir)
	if err != nil {
		return err
	}
	defer unlock()
	client := controlClient{cfg: c, http: &http.Client{Timeout: 22 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	ctx, stop := context.WithCancel(ctx)
	observed := make(chan struct{})
	go func() {
		defer close(observed)
		if slices.Contains(providers, "codex") {
			watchCodexNativeFailures(ctx, c, client, filepath.Join(stateDir, "native-failures"))
		}
	}()
	finished := make(chan error, fleet.ControlParallelism)
	running := 0
	defer func() {
		stop()
		<-observed
		for running > 0 {
			<-finished
			running--
		}
	}()

	// A receipt from a previous process can report an outcome, never start a turn.
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
			if err := deliverControlReceipt(ctx, client, filepath.Join(stateDir, entry.Name())); err != nil {
				return err
			}
		}
	}
	for ctx.Err() == nil {
		for len(finished) > 0 {
			running--
			if err := <-finished; err != nil {
				return err
			}
		}
		var run fleet.ControlRun
		available := running < fleet.ControlParallelism
		found, err := client.request(ctx, http.MethodPost, fleet.ControlPollPath, fleet.ControlPoll{
			Providers: providers, HeartbeatOnly: !available, Active: running,
		}, &run)
		if err != nil {
			if !controlDelay(ctx, 3*time.Second) {
				return ctx.Err()
			}
			continue
		}
		if !found {
			continue
		}
		if !available || !controlRunID.MatchString(run.ID) || run.Device != c.Device || !slices.Contains(providers, run.Provider) {
			return errors.New("unexpected session control assignment")
		}
		// Claim before polling again so the worker cannot fetch the same offer.
		attempt := rand.Text()
		journal := filepath.Join(stateDir, run.ID+".json")
		receipt := fleet.ControlUpdate{Run: run.ID, Attempt: attempt, State: "unknown", Reason: "worker_restarted"}
		if err = saveControlEvent(journal, receipt); err != nil {
			return err
		}
		turnClient := client
		turnClient.attempt = attempt
		if err = turnClient.update(ctx, fleet.ControlUpdate{Run: run.ID, State: "claimed"}); err != nil {
			log.Printf("session control %s: start acknowledgement unavailable: %v", run.ID, err)
			if err = deliverControlReceipt(ctx, client, journal); err != nil {
				return err
			}
			if !controlDelay(ctx, 3*time.Second) {
				return ctx.Err()
			}
			continue
		}
		running++
		go func() { finished <- executeControlAssignment(ctx, c, turnClient, run, journal, receipt) }()
	}
	return ctx.Err()
}

var controlRunID = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

func executeControlAssignment(ctx context.Context, c config, client controlClient, run fleet.ControlRun, journal string, receipt fleet.ControlUpdate) error {
	var err error
	if run.Provider == "codex" {
		err = runCodexTurn(ctx, c, client, run)
	} else {
		err = runClaudeTurn(ctx, c, client, run)
	}
	receipt.State, receipt.Reason = "succeeded", ""
	if err != nil {
		receipt.State, receipt.Reason = "failed", err.Error()
		if errors.Is(err, errControlInterrupted) {
			receipt.State = "interrupted"
		} else if errors.Is(err, errCodexUnconfirmed) || ctx.Err() != nil {
			receipt.State = "unknown"
		}
		log.Printf("session control %s: %v", run.ID, err)
	}
	if err := saveControlEvent(journal, receipt); err != nil {
		return err
	}
	return deliverControlReceipt(ctx, client, journal)
}

func deliverControlReceipt(ctx context.Context, client controlClient, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var receipt fleet.ControlUpdate
	if err := json.Unmarshal(data, &receipt); err != nil {
		return err
	}
	for {
		err := client.update(ctx, receipt)
		if err == nil {
			return os.Remove(path)
		}
		var rejection controlHTTPError
		if errors.As(err, &rejection) && (rejection.status == http.StatusNotFound || rejection.status == http.StatusConflict) {
			// Keep rejected receipts available for operator inspection.
			return os.Rename(path, path+".rejected")
		}
		if !controlDelay(ctx, 3*time.Second) {
			return ctx.Err()
		}
	}
}

func controlFileExists(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func saveControlEvent(path string, event fleet.ControlUpdate) error {
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	return persist(path, data, 0600)
}

func controlDelay(ctx context.Context, duration time.Duration) bool {
	t := time.NewTimer(duration)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func allowedControlDir(path string, c config) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("session working directory is unavailable")
	}
	dir, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", errors.New("session working directory is unavailable")
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return "", errors.New("session working directory is unavailable")
	}
	if c.ControlAllWorkspaces {
		return dir, nil
	}
	for _, root := range c.ControlRoots {
		real, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		relative, err := filepath.Rel(real, dir)
		if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return dir, nil
		}
	}
	return "", errors.New("session working directory is outside ControlRoots")
}
