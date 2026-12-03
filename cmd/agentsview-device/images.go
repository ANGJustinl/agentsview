package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/fleet"
)

var errImageCredentials = errors.New("hub rejected the image worker credential")

func runImageRelay(ctx context.Context, configPath string) error {
	data, err := os.ReadFile(configPath)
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
	host, err := url.Parse(c.Host)
	if err != nil || host.Scheme != "https" || host.Hostname() == "" || host.User != nil || host.RawQuery != "" || host.Fragment != "" || host.ForceQuery {
		return errors.New("image worker requires an HTTPS hub")
	}
	if c.Device == "" || len(c.Token) < 32 || (len(c.ImageRoots) == 0 && !c.ShareCodexClipboard) {
		return errors.New("configure device credentials and an image sharing policy")
	}
	for _, root := range c.ImageRoots {
		if _, err := fleet.OriginalPath(root, ""); err != nil {
			return errors.New("image directories must be absolute local paths")
		}
	}
	// A control connection may be idle for hours. Bound connection setup
	// and individual uploads independently and keep credentials on this origin.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 15 * time.Second
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	delay := time.Second
	for {
		started := time.Now()
		err := listenForImages(ctx, client, c)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errImageCredentials) {
			return err
		}
		if time.Since(started) > time.Minute {
			delay = time.Second
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay = min(2*delay, 30*time.Second)
	}
}

func imageHubRequest(ctx context.Context, c config, method, endpoint string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.Host, "/")+endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Device-ID", c.Device)
	req.Header.Set("Authorization", "Bearer "+c.Token)
	return req, nil
}

func listenForImages(ctx context.Context, client *http.Client, c config) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := imageHubRequest(ctx, c, http.MethodGet, fleet.ImageRequestsPath, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/x-ndjson")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return errImageCredentials
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("image channel returned HTTP %d", resp.StatusCode)
	}
	// Reconnect after sleep or a silent proxy disconnect. The hub flushes a
	// line every 25 seconds, including when no image has been requested.
	heartbeat := time.AfterFunc(75*time.Second, cancel)
	defer heartbeat.Stop()
	lines := bufio.NewScanner(resp.Body)
	// Windows filenames may exceed the default scanner limit after JSON escaping.
	lines.Buffer(make([]byte, 4096), 512<<10)
	for lines.Scan() {
		heartbeat.Reset(75 * time.Second)
		if len(lines.Bytes()) == 0 {
			continue
		}
		var job fleet.ImageRequest
		if err := json.Unmarshal(lines.Bytes(), &job); err != nil {
			return err
		}
		if job.ID == "" || len(job.ID) > 128 {
			return errors.New("invalid image request ID")
		}
		if err := sendOriginalImage(ctx, client, c, job); err != nil {
			return err
		}
	}
	return lines.Err()
}

var codexClipboardName = regexp.MustCompile(`(?i)^codex-clipboard-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\.(png|jpe?g|gif|webp)$`)

func openSharedImage(ctx context.Context, c config, name string) (*fleet.OriginalImage, error) {
	if c.ShareCodexClipboard {
		temp := os.TempDir()
		rel, err := filepath.Rel(temp, name)
		if err == nil && rel == filepath.Base(rel) && codexClipboardName.MatchString(rel) {
			return fleet.OpenOriginalImage(ctx, name, []string{temp})
		}
	}
	return fleet.OpenOriginalImage(ctx, name, c.ImageRoots)
}

func sendOriginalImage(ctx context.Context, client *http.Client, c config, job fleet.ImageRequest) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	name, err := fleet.OriginalPath(job.Path, job.Cwd)
	var img *fleet.OriginalImage
	if err == nil {
		img, err = openSharedImage(ctx, c, name)
	}
	status := "unavailable"
	var body io.Reader
	switch {
	case err == nil:
		defer img.Body.Close()
		body = io.LimitReader(img.Body, img.Size)
		status = "ok"
	case errors.Is(err, os.ErrNotExist):
		status = "not_found"
	case errors.Is(err, fleet.ErrImageDenied), errors.Is(err, os.ErrPermission):
		status = "denied"
	}
	req, err := imageHubRequest(ctx, c, http.MethodPost, fleet.ImageResultPath, body)
	if err != nil {
		return err
	}
	req.Header.Set(fleet.ImageIDHeader, job.ID)
	req.Header.Set(fleet.ImageStatusHeader, status)
	if img != nil {
		req.ContentLength = img.Size
		req.Header.Set("Content-Type", img.Type)
	}
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusNoContent, http.StatusGone:
		return nil // the reader may have navigated away
	case http.StatusUnauthorized, http.StatusForbidden:
		return errImageCredentials
	default:
		return fmt.Errorf("image result returned HTTP %d", response.StatusCode)
	}
}
