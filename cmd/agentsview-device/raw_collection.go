package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"

	avconfig "go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawcapture"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawclient"
	"go.kenn.io/agentsview/internal/rawupload"
	"go.kenn.io/agentsview/internal/rawwatch"
)

func rawSupportedProviders() []string {
	var providers []string
	for _, factory := range parser.ProviderFactories() {
		if !factory.Definition().RemoteSyncExcluded && factory.Capabilities().RawCapture.Support == parser.CapabilitySupported {
			providers = append(providers, string(factory.Definition().Type))
		}
	}
	return providers
}

func collectRaw(ctx context.Context, c config, stateDir string, permitted []string) error {
	cfg, err := avconfig.LoadFleetSources(permitted)
	if err != nil {
		return errors.New("could not read local source configuration")
	}
	client, err := rawclient.NewClient(rawclient.Config{
		BaseURL: c.Host, DeviceID: c.Device, Credential: c.RawCredential,
	})
	if err != nil {
		return err
	}
	namespace := sha256.Sum256([]byte(c.Host + "\n" + c.Device))
	checkpointRoot := filepath.Join(stateDir, "hosted-raw", hex.EncodeToString(namespace[:]))
	var outcome error
	for _, factory := range cfg.LocalProviderFactories() {
		if err := ctx.Err(); err != nil {
			return errors.Join(outcome, err)
		}
		if factory.Definition().RemoteSyncExcluded || factory.Capabilities().RawCapture.Support != parser.CapabilitySupported {
			continue
		}
		agent := factory.Definition().Type
		var roots []string
		for _, root := range cfg.ResolveDirs(agent) {
			if filepath.IsAbs(root) && !strings.HasPrefix(strings.ToLower(root), "s3://") {
				roots = append(roots, root)
			}
		}
		if len(roots) == 0 {
			continue
		}
		provider := factory.NewProvider(parser.ProviderConfig{
			Roots: roots, Machine: cfg.InstallationID, SourceMachines: cfg.SourceMachines[agent],
		})
		// Each provider has an independent outbox. A disabled provider's
		// queued captures must never be drained by an enabled provider.
		err := auditRawProvider(ctx, c, client, provider, filepath.Join(checkpointRoot, string(agent), "checkpoint.db"))
		if err != nil {
			outcome = errors.Join(outcome, fmt.Errorf("%s: %w", agent, err))
		}
	}
	return outcome
}

func auditRawProvider(ctx context.Context, c config, client *rawclient.Client, provider parser.Provider, path string) error {
	store, err := rawcheckpoint.Open(ctx, path)
	if err != nil {
		return err
	}
	defer store.Close()
	if err := store.EnsureDevice(ctx, c.Device); err != nil {
		return err
	}
	if err := store.EnsureDestination(ctx, c.Host); err != nil {
		return err
	}
	capturer := rawcapture.NewWithoutEmbeddedImages(store)
	auditor := rawwatch.NewAuditor(store, capturer, 64)
	defer auditor.Close()
	var visited, captured, degraded, changed, objects int
	var bytes int64
	var outcome error
	uploader := rawupload.New(store, client, c.Device)
	start := time.Now()
	defer func() {
		log.Printf("raw sync %s: visited=%d captured=%d busy=%d degraded=%d uploaded_objects=%d uploaded_object_bytes=%d elapsed=%s",
			provider.Definition().Type, visited, captured, changed, degraded, objects, bytes, time.Since(start).Round(time.Millisecond))
	}()
	for {
		result, auditErr := auditor.AuditProvider(ctx, provider)
		visited += result.Visited
		captured += result.Captured
		degraded += result.Degraded
		changed += result.Changed
		for {
			uploaded, found, err := uploader.UploadNext(ctx)
			objects += uploaded.Uploaded
			bytes += uploaded.UploadedBytes
			if err != nil {
				if errors.Is(err, rawupload.ErrPermanentFailure) {
					outcome = errors.Join(outcome, err)
					continue
				}
				return errors.Join(outcome, auditErr, err)
			}
			if !found {
				break
			}
		}
		if auditErr != nil || result.PassFinished {
			if degraded != 0 {
				outcome = errors.Join(outcome, fmt.Errorf("%d captures deferred by outbox limits", degraded))
			}
			return errors.Join(outcome, auditErr)
		}
	}
}
