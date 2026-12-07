package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.kenn.io/agentsview/internal/fleet"
	"go.kenn.io/agentsview/internal/parser"
)

var version = "v0.0.0"
var releaseKey string

type config struct {
	ControlClaudePath                string
	ControlClaudeSettings            string
	ControlRoots                     []string
	ControlAllWorkspaces             bool
	ControlCodexPath                 string
	ControlCodexProxy                bool
	Host, Device, Token, SyncProgram string
	RawCredential                    string
	SyncArgs                         []string
	ImageRoots                       []string
	ShareCodexClipboard              bool
}
type assignment struct {
	Job    *fleet.Job    `json:"job"`
	Codex  bool          `json:"codex_enabled"`
	Policy *fleet.Policy `json:"policy"`
	Repull bool          `json:"repull,omitempty"`
}

var httpClient = &http.Client{Timeout: 90 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" || len(via) > 5 {
		return errors.New("invalid redirect")
	}
	return nil
}}

func report(ctx context.Context, c config, r fleet.Report) (assignment, error) {
	var out assignment
	origin, err := url.Parse(c.Host)
	if err != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil || origin.RawQuery != "" {
		return out, errors.New("worker requires an HTTPS hub")
	}
	payload, err := json.Marshal(r)
	if err != nil {
		return out, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.Host, "/")+"/api/v1/fleet/checkin", bytes.NewReader(payload))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Device-ID", c.Device)
	req.Header.Set("Authorization", "Bearer "+c.Token)
	client := *httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(req)
	if err != nil {
		return out, err
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return out, fmt.Errorf("hub returned %d", response.StatusCode)
	}
	err = json.NewDecoder(io.LimitReader(response.Body, 8192)).Decode(&out)
	if out.Policy != nil {
		out.Policy.Repull = out.Repull
	}
	return out, err
}

type manifest struct{ Version, Platform, SHA256 string }

func trustedManifest(payload, sig, key []byte, target, platform string) (manifest, error) {
	var m manifest
	if len(key) != ed25519.PublicKeySize || !ed25519.Verify(key, payload, sig) {
		return m, errors.New("untrusted release")
	}
	if err := json.Unmarshal(payload, &m); err != nil {
		return m, err
	}
	digest, err := hex.DecodeString(m.SHA256)
	if !fleet.ValidVersion(target) || m.Version != target || m.Platform != platform || err != nil || len(digest) != sha256.Size {
		return m, errors.New("release metadata mismatch")
	}
	return m, nil
}
func download(ctx context.Context, address string, max int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	res, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("release returned %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, max+1))
	if int64(len(body)) > max {
		return nil, errors.New("oversize asset")
	}
	return body, err
}
func persist(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".stage-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Chmod(mode)
	}
	if err == nil {
		err = tmp.Sync()
	}
	closed := tmp.Close()
	if err != nil {
		return err
	}
	if closed != nil {
		return closed
	}
	return os.Rename(tmp.Name(), path)
}
func binaryPath(dir, ver string) string {
	name := "agentsview-device"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(dir, "versions", ver, name)
}
func install(ctx context.Context, dir, target string) error {
	if !fleet.ValidVersion(target) {
		return errors.New("invalid version")
	}
	key, err := base64.StdEncoding.DecodeString(releaseKey)
	if err != nil || len(key) != 32 {
		return errors.New("no trusted release key in worker")
	}
	platform := runtime.GOOS + "-" + runtime.GOARCH
	base := "https://github.com/ANGJustinl/agentsview/releases/download/worker-" + target + "/device-" + platform
	data, err := download(ctx, base+".json", 8192)
	if err != nil {
		return err
	}
	sig, err := download(ctx, base+".sig", 64)
	if err != nil {
		return err
	}
	m, err := trustedManifest(data, sig, key, target, platform)
	if err != nil {
		return err
	}
	payload, err := download(ctx, base+".bin", fleet.MaxReleaseBytes)
	if err != nil {
		return err
	}
	hash := sha256.Sum256(payload)
	if hex.EncodeToString(hash[:]) != m.SHA256 {
		return errors.New("digest mismatch")
	}
	dest := binaryPath(dir, target)
	if err = os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return err
	}
	if err = persist(dest, payload, 0700); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, dest, "-version").Output()
	if err != nil || strings.TrimSpace(string(out)) != target {
		return errors.New("candidate health check failed")
	}
	if err = persist(filepath.Join(dir, "previous"), []byte(version), 0600); err != nil {
		return err
	}
	return persist(filepath.Join(dir, "current"), []byte(target), 0600)
}
func run(ctx context.Context, file string) error {
	raw, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var c config
	if err = json.Unmarshal(raw, &c); err != nil {
		return err
	}
	if c.RawCredential != "" {
		c.Token = c.RawCredential
	}
	if c.Device == "" || len(c.Token) < 32 {
		return errors.New("invalid worker config")
	}
	up := uptime()
	supported := supportedProviders()
	if c.RawCredential != "" {
		supported = rawSupportedProviders()
	}
	event := fleet.Report{Version: version, Uptime: up, Sync: "idle", Collector: true, Supported: supported, ImageProjection: parser.FleetImageProjection}
	r := event
	dir := filepath.Dir(file)
	// A completed local update is acknowledged before another job can be claimed.
	pending := filepath.Join(dir, "update-result.json")
	if data, readErr := os.ReadFile(pending); readErr == nil {
		if err = json.Unmarshal(data, &r); err != nil {
			return err
		}
		if r.Result == "succeeded" && r.Version != version {
			r.Result = "rolled_back"
		}
		r.Version = version
		r.Uptime = up
		r.Collector = true
		r.ImageProjection = event.ImageProjection
		r.Supported = supported
		r.Applied = ""
		if _, err = report(ctx, c, r); err != nil {
			return err
		}
		if err = os.Remove(pending); err != nil {
			return err
		}
		r = event
	} else if !os.IsNotExist(readErr) {
		return readErr
	}
	state, err := report(ctx, c, r)
	if err != nil {
		return err
	}
	r.Sync = "paused"
	if state.Policy != nil {
		r.Applied = state.Policy.Revision
	}
	// Install before scanning so the release does not wait for collection,
	// and the running version confirms it on its next scheduled invocation.
	if state.Job != nil {
		r.Batch = state.Job.Batch
		r.Result = "failed"
		if err = install(ctx, dir, state.Job.Version); err == nil {
			r.Version = state.Job.Version
			r.Result = "succeeded"
		}
		record, _ := json.Marshal(r)
		if saveErr := persist(pending, record, 0600); saveErr != nil {
			return saveErr
		}
		return err
	}
	if state.Policy != nil && len(state.Policy.Providers) != 0 {
		return runCollection(ctx, c, dir, *state.Policy, r)
	}
	_, err = report(ctx, c, r)
	return err
}
func uptime() int64 {
	if runtime.GOOS == "linux" {
		if data, err := os.ReadFile("/proc/uptime"); err == nil {
			values := strings.Fields(string(data))
			if len(values) > 0 {
				seconds, _ := strconv.ParseFloat(values[0], 64)
				return int64(seconds)
			}
		}
	}
	return platformUptime()
}
func main() {
	show := flag.Bool("version", false, "print worker version")
	launcher := flag.Bool("launch", false, "run scheduled worker with single-instance lock")
	images := flag.Bool("image-relay", false, "serve clicked original images over an outbound hub connection")
	claudeHook := flag.Bool("claude-permission-hook", false, "forward a native Claude Code PermissionRequest")
	codexHook := flag.Bool("codex-control-hook", false, "observe a native Codex hook without answering it")
	control := flag.Bool("session-control", false, "receive opt-in native session control tasks from the Hub")
	cfg := flag.String("config", "", "device configuration")
	flag.Parse()
	if *show {
		fmt.Println(version)
		return
	}
	if *cfg == "" {
		fmt.Fprintln(os.Stderr, "-config is required")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *codexHook {
		if *control || *launcher || *images || *claudeHook {
			os.Exit(2)
		}
		if err := runCodexControlHook(ctx, *cfg, os.Stdin); err != nil {
			fmt.Fprintln(os.Stderr, "AgentsView could not report the Codex event")
		}
		return
	}
	if *claudeHook {
		if *control || *launcher || *images {
			os.Exit(2)
		}
		if err := runClaudePermissionHook(ctx, *cfg, os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "AgentsView permission hook unavailable")
		}
		return
	}
	if *control {
		if *launcher || *images {
			fmt.Fprintln(os.Stderr, "choose one worker mode")
			os.Exit(2)
		}
		if err := runControlWorker(ctx, *cfg); err != nil && ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *images {
		if *launcher {
			fmt.Fprintln(os.Stderr, "choose either -image-relay or -launch")
			os.Exit(2)
		}
		if err := runImageRelay(ctx, *cfg); err != nil && ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	action := run
	if *launcher {
		action = launch
	}
	if err := action(ctx, *cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
