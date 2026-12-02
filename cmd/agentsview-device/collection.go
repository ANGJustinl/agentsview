package main

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	avconfig "go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/fleet"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/remotesync"
)

func supportedProviders() []string {
	var providers []string
	for _, def := range parser.Registry {
		if remotesync.FleetProvider(def.Type) {
			providers = append(providers, string(def.Type))
		}
	}
	return providers
}

func collect(ctx context.Context, c config, stateDir string, policy fleet.Policy) error {
	if slices.Contains(policy.Providers, string(parser.AgentCodex)) {
		var save func() error
		ctx, save = parser.WithCodexReplayParentCache(ctx, filepath.Join(stateDir, "codex-replay-parents-v1.json"))
		defer func() {
			if err := save(); err != nil {
				log.Print("could not save Codex replay parent cache")
			}
		}()
	}
	if c.RawCredential != "" {
		return collectRaw(ctx, c, stateDir, policy.Providers)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg, err := avconfig.LoadFleetSources(policy.Providers)
	if err != nil {
		return errors.New("could not read local source configuration")
	}
	digest := sha256.Sum256([]byte(c.Host + "\n" + c.Device))
	receipts := filepath.Join(stateDir, "collection", hex.EncodeToString(digest[:]))
	if err := os.MkdirAll(receipts, 0700); err != nil {
		return err
	}
	var outcome error
	for _, name := range policy.Providers {
		if err := ctx.Err(); err != nil {
			return errors.Join(outcome, err)
		}
		agent := parser.AgentType(name)
		if !remotesync.FleetProvider(agent) || cfg.AgentDisabled(agent) {
			if policy.Repull {
				outcome = errors.Join(outcome, fmt.Errorf("%s: source disabled on worker", name))
			}
			continue
		}
		if err := collectProvider(ctx, c, cfg, policy, agent, filepath.Join(receipts, name+".json")); err != nil {
			outcome = errors.Join(outcome, fmt.Errorf("%s: %w", name, err))
			if errors.Is(err, errPolicyChanged) || ctx.Err() != nil {
				break
			}
		}
	}
	return outcome
}

type fleetFileReceipt struct {
	remotesync.ManifestEntry
	Directory string `json:"directory,omitempty"`
}

func collectProvider(ctx context.Context, c config, cfg avconfig.Config, policy fleet.Policy, agent parser.AgentType, receipt string) (retErr error) {
	export, err := remotesync.PlanFleetExport(ctx, cfg, agent)
	if err != nil {
		return errors.New("local source discovery failed")
	}
	if export.Targets.IsEmpty() || len(export.Targets.Dirs[agent]) == 0 {
		if policy.Repull {
			return errors.New("repull sources unavailable")
		}
		return nil
	}
	// Exclusions govern what the local archive writer can see. They do not
	// need to be shared with the Hub.
	targets := export.Targets
	targets.ForbiddenRoots = nil
	project := parser.FleetProjectsImages(agent) && !policy.UploadEmbeddedImages
	if policy.Resumable {
		// A receipt from another revision may reference a batch the Hub
		// superseded before processing. Reconfirm it under current policy.
		revision := sha256.Sum256([]byte(policy.Revision))
		receipt += "." + hex.EncodeToString(revision[:])
	}
	if project {
		receipt += ".images-" + strconv.Itoa(parser.FleetImageProjection)
	}
	if targets.HasSanitizedFileScopedAgents() {
		if policy.Repull {
			return errors.New("sanitized Fleet source does not support repull")
		}
		return postCollection(ctx, c, policy, agent, remotesync.FleetBatch{Targets: targets}, receipt, func(w io.Writer) error {
			return export.Write(ctx, w, nil)
		})
	}
	targets.Files = nil

	previous := make(map[string]fleetFileReceipt)
	if data, err := os.ReadFile(receipt); err == nil {
		if err := json.Unmarshal(data, &previous); err != nil {
			return errors.New("invalid local collection checkpoint")
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	dirty := false
	defer func() {
		if !dirty {
			return
		}
		data, err := json.Marshal(previous)
		if err == nil {
			err = persist(receipt, data, 0600)
		}
		retErr = errors.Join(retErr, err)
	}()
	batch := remotesync.FleetBatch{Targets: targets}
	current := make(map[string]bool, len(export.Files))
	for _, entry := range export.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		current[entry.Path] = true
	}
	var removed []string
	for path, prior := range previous {
		if !policy.Repull && !current[path] && export.ConfirmsMissing(agent, path, prior.Directory) {
			removed = append(removed, path)
		}
	}
	var failures error
	var spool string
	type stagedBatch struct {
		path    string
		entries []fleetFileReceipt
	}
	var staged []stagedBatch
	if project || policy.Repull {
		spool, err = os.MkdirTemp(filepath.Dir(receipt), ".fleet-project-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(spool)
	}
	var pending *remotesync.PreparedFleetFile
	for offset := 0; offset < len(export.Files); {
		files := make([]string, 0, 64)
		var prepared []remotesync.PreparedFleetFile
		checked := make([]fleetFileReceipt, 0, 64)
		batch.Expected = make([]string, 0, 64)
		var size int64
		for ; offset < len(export.Files) && len(files) < cap(files); offset++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			entry := export.Files[offset]
			if previous[entry.Path].ManifestEntry == entry {
				continue
			}
			file := remotesync.PreparedFleetFile{Path: entry.Path, Entry: entry, Source: entry}
			if pending != nil {
				file = *pending
				pending = nil
			} else if project {
				file, err = remotesync.PrepareFleetFile(ctx, spool, entry, agent)
				if err != nil {
					failures = errors.Join(failures, fmt.Errorf("could not project a source: %w", err))
					continue
				}
			}
			if len(files) > 0 && size+file.Entry.Size > 32<<20 {
				pending = &file
				break
			}
			name, err := remotesync.FleetArchiveName(entry.Path)
			if err != nil {
				return err
			}
			files = append(files, entry.Path)
			prepared = append(prepared, file)
			checked = append(checked, fleetFileReceipt{ManifestEntry: file.Source, Directory: export.SourceDirectoryIdentity(agent, entry.Path)})
			batch.Expected = append(batch.Expected, name)
			size += file.Entry.Size
		}
		if len(files) == 0 {
			continue
		}
		writeBatch := func(w io.Writer) error {
			if project {
				return remotesync.WritePreparedFleetFiles(ctx, w, prepared)
			}
			return export.Write(ctx, w, files)
		}
		var err error
		if policy.Repull {
			var name string
			name, _, err = prepareCollectionUpload(ctx, spool, batch, false, writeBatch)
			if err == nil {
				staged = append(staged, stagedBatch{name, checked})
			}
		} else {
			err = postCollection(ctx, c, policy, agent, batch, "", writeBatch)
		}
		for _, file := range prepared {
			if file.Path != file.Entry.Path {
				_ = os.Remove(file.Path)
			}
		}
		if err != nil {
			if errors.Is(err, errPolicyChanged) || ctx.Err() != nil {
				return err
			}
			failures = errors.Join(failures, err)
			continue
		}
		if policy.Repull {
			continue
		}
		for _, entry := range checked {
			previous[entry.Path] = entry
		}
		dirty = true
	}
	if failures != nil {
		return failures
	}
	if policy.Repull {
		inventory, sealErr := export.FleetInventory(ctx, cfg, agent)
		for _, pending := range staged {
			if err := sendPreparedCollection(ctx, c, policy, agent, pending.path); err != nil {
				return err
			}
			_ = os.Remove(pending.path)
			for _, entry := range pending.entries {
				previous[entry.Path] = entry
			}
			dirty = true
		}
		// The candidate may accept staged data when discovery changed. Keep
		// its receipts so the next pass only recaptures the moving files.
		// Only a matching discovery pass may submit the final inventory.
		if sealErr != nil {
			return sealErr
		}
		return postCollection(ctx, c, policy, agent, remotesync.FleetBatch{Targets: targets, Inventory: inventory}, "", func(w io.Writer) error {
			return export.Write(ctx, w, nil)
		})
	}
	for offset := 0; offset < len(removed); offset += 256 {
		batch.Expected = nil
		batch.Removed = removed[offset:min(offset+256, len(removed))]
		if err := postCollection(ctx, c, policy, agent, batch, "", func(w io.Writer) error {
			return export.Write(ctx, w, nil)
		}); err != nil {
			return err
		}
		for _, path := range batch.Removed {
			delete(previous, path)
		}
		dirty = true
	}
	return nil
}

var errPolicyChanged = errors.New("Hub declined collection under the current policy")

func postCollection(ctx context.Context, c config, policy fleet.Policy, agent parser.AgentType, batch remotesync.FleetBatch, fingerprintFile string, archive func(io.Writer) error) error {
	name, fingerprint, err := prepareCollectionUpload(ctx, "", batch, fingerprintFile != "", archive)
	if err != nil {
		return err
	}
	defer os.Remove(name)
	if fingerprintFile != "" {
		if previous, err := os.ReadFile(fingerprintFile); err == nil && string(previous) == fingerprint {
			return nil
		}
	}
	if err := sendPreparedCollection(ctx, c, policy, agent, name); err != nil {
		return err
	}
	if fingerprintFile != "" {
		return persist(fingerprintFile, []byte(fingerprint), 0600)
	}
	return nil
}

func prepareCollectionUpload(ctx context.Context, dir string, batch remotesync.FleetBatch, fingerprint bool, archive func(io.Writer) error) (name, digestString string, retErr error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	upload, err := os.CreateTemp(dir, "agentsview-fleet-upload-*")
	if err != nil {
		return "", "", err
	}
	defer func() {
		retErr = errors.Join(retErr, upload.Close())
		if retErr != nil {
			_ = os.Remove(upload.Name())
		}
	}()
	parts := multipart.NewWriter(upload)
	if err := parts.SetBoundary(fleet.CollectionMultipartBoundary); err != nil {
		return "", "", err
	}
	meta, err := parts.CreateFormField("targets")
	if err != nil {
		return "", "", err
	}
	if err := json.NewEncoder(meta).Encode(batch); err != nil {
		return "", "", err
	}
	data, err := parts.CreateFormFile("archive", "sources.tar.gz")
	if err != nil {
		return "", "", err
	}
	writer := io.Writer(data)
	digest := sha256.New()
	if fingerprint {
		writer = io.MultiWriter(data, digest)
	}
	gz := gzip.NewWriter(writer)
	if err := errors.Join(archive(gz), gz.Close()); err != nil {
		return "", "", errors.New("local source archive could not be built")
	}
	if err := parts.Close(); err != nil {
		return "", "", err
	}
	return upload.Name(), hex.EncodeToString(digest.Sum(nil)), nil
}

func sendPreparedCollection(ctx context.Context, c config, policy fleet.Policy, agent parser.AgentType, path string) error {
	upload, err := os.Open(path)
	if err != nil {
		return err
	}
	defer upload.Close()
	info, err := upload.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	endpoint := strings.TrimRight(c.Host, "/") + fleet.CollectionPath
	if policy.Resumable && (size > fleet.CollectionLimit || policy.Repull && size > fleet.CollectionChunkLimit) {
		return postCollectionChunks(ctx, c, policy, agent, upload, size, endpoint)
	}
	req, err := fleetUploadRequest(ctx, c, policy, agent, endpoint, upload)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "multipart/form-data; boundary="+fleet.CollectionMultipartBoundary)
	client := *httpClient
	client.Timeout = 3 * time.Minute
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusNoContent:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return errPolicyChanged
	default:
		return fmt.Errorf("Hub collection returned HTTP %d", res.StatusCode)
	}
}

func fleetUploadRequest(ctx context.Context, c config, policy fleet.Policy, agent parser.AgentType, endpoint string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("X-Device-ID", c.Device)
	req.Header.Set(fleet.CollectionProviderHeader, string(agent))
	req.Header.Set(fleet.CollectionRevisionHeader, policy.Revision)
	if parser.FleetProjectsImages(agent) && !policy.UploadEmbeddedImages {
		req.Header.Set(fleet.CollectionImageHeader, strconv.Itoa(parser.FleetImageProjection))
	}
	return req, nil
}

func postCollectionChunks(ctx context.Context, c config, policy fleet.Policy, agent parser.AgentType, upload *os.File, size int64, endpoint string) error {
	if size > fleet.CollectionResumableLimit {
		return fmt.Errorf("prepared collection exceeds %d MiB", fleet.CollectionResumableLimit>>20)
	}
	digest := sha256.New()
	if _, err := io.Copy(digest, io.NewSectionReader(upload, 0, size)); err != nil {
		return err
	}
	query := url.Values{"upload": {hex.EncodeToString(digest.Sum(nil))}, "size": {strconv.FormatInt(size, 10)}}
	client := *httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	conflicts := 0
	probe := true
	for offset := int64(0); ; {
		n := min(fleet.CollectionChunkLimit, size-offset)
		if probe {
			n = 0
		}
		query.Set("offset", strconv.FormatInt(offset, 10))
		var body io.Reader
		if n > 0 {
			body = io.NewSectionReader(upload, offset, n)
		}
		req, err := fleetUploadRequest(ctx, c, policy, agent, endpoint+"?"+query.Encode(), body)
		if err != nil {
			return err
		}
		req.ContentLength = n
		res, err := client.Do(req)
		if err != nil {
			return err
		}
		res.Body.Close()
		switch res.StatusCode {
		case http.StatusNoContent:
			return nil
		case http.StatusUnauthorized, http.StatusForbidden:
			return errPolicyChanged
		case http.StatusConflict, http.StatusAccepted:
			next, err := strconv.ParseInt(res.Header.Get(fleet.CollectionOffsetHeader), 10, 64)
			if err != nil || next < 0 || next > size || (!probe && next == offset) {
				return errors.New("Hub returned invalid collection offset")
			}
			if res.StatusCode == http.StatusConflict {
				conflicts++
				if conflicts > 8 {
					return errors.New("Hub returned too many collection offset conflicts")
				}
			} else if next != offset+n {
				return errors.New("Hub confirmed an unexpected collection offset")
			}
			offset = next
			probe = false
		default:
			return fmt.Errorf("Hub collection chunk returned HTTP %d", res.StatusCode)
		}
	}
}
