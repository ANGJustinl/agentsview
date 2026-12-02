package server

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/fleet"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/remotesync"
)

type fleetProvider struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Remote  bool   `json:"remote"`
	Enabled bool   `json:"enabled"`
}

func (s *Server) fleetProviderAllowed() func(string) bool {
	s.mu.RLock()
	disabled := slices.Clone(s.cfg.DisabledAgents)
	s.mu.RUnlock()
	return func(name string) bool {
		agent := parser.AgentType(name)
		return !slices.Contains(disabled, agent) && s.fleetProviderSupported(agent)
	}
}

func (s *Server) fleetProviderSupported(agent parser.AgentType) bool {
	if !remotesync.FleetProvider(agent) {
		return false
	}
	if s.hostedFleet == nil {
		return true
	}
	factory, ok := parser.ProviderFactoryByType(agent)
	return ok && factory.Capabilities().RawCapture.Support == parser.CapabilitySupported
}

func (s *Server) fleetProviderCatalog(disabled []parser.AgentType) []fleetProvider {
	providers := make([]fleetProvider, 0, len(parser.Registry))
	for _, def := range parser.Registry {
		providers = append(providers, fleetProvider{
			ID: string(def.Type), Name: def.DisplayName,
			Remote: s.fleetProviderSupported(def.Type), Enabled: !slices.Contains(disabled, def.Type),
		})
	}
	return providers
}

func (s *Server) invalidateFleetProviders(ctx context.Context, previous []parser.AgentType) error {
	cfg := s.ConfigSnapshot()
	if slices.Equal(sortedAgentSet(previous), sortedAgentSet(cfg.DisabledAgents)) {
		return nil
	}
	disabled := func(provider string) bool {
		return slices.Contains(cfg.DisabledAgents, parser.AgentType(provider))
	}
	s.imageRelay.cancelUnallowed("", func(provider string) bool { return !disabled(provider) })
	return s.fleetStore(ctx).InvalidateProviders(func(provider string) bool {
		return disabled(provider) != slices.Contains(previous, parser.AgentType(provider))
	})
}

type fleetCollectionInput struct {
	ID   string `path:"id"`
	Body fleet.Collection
}

func (s *Server) putFleetCollection(ctx context.Context, in *fleetCollectionInput) (*noContentOutput, error) {
	if s.db.ReadOnly() && s.hostedFleet == nil {
		return nil, apiError(http.StatusForbidden, "archive is read-only")
	}
	for _, provider := range in.Body.Providers {
		if !s.fleetProviderSupported(parser.AgentType(provider)) {
			return nil, apiError(http.StatusBadRequest, "provider does not support remote collection")
		}
	}
	s.settingsApplyMu.Lock()
	defer s.settingsApplyMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, serverError(err)
	}
	s.stopFleetImport(in.ID, func(string) bool { return true })
	store := s.fleetStore(ctx)
	if err := store.SetCollection(in.ID, in.Body); err != nil {
		if errors.Is(err, fleet.ErrDeviceUnknown) {
			return nil, apiError(http.StatusNotFound, "device is not enrolled")
		}
		return nil, serverError(err)
	}
	allowed := s.fleetProviderAllowed()
	s.imageRelay.cancelUnallowed(in.ID, func(provider string) bool {
		return in.Body.Enabled && slices.Contains(in.Body.Providers, provider) && allowed(provider)
	})
	return &noContentOutput{Status: http.StatusNoContent}, nil
}

func (s *Server) fleetAllowed(ctx context.Context, id, provider, revision string) bool {
	if ctx.Err() != nil {
		return false
	}
	cfg := s.ConfigSnapshot()
	store := s.fleetStore(ctx)
	state, err := store.Snapshot()
	if err != nil {
		return false
	}
	device, known := state.Devices[id]
	allowed := s.fleetProviderAllowed()
	_, policy := state.Policy(id, allowed, cfg.FleetUploadEmbeddedImages)
	plan, err := store.ReadRepullPlan()
	if err != nil {
		return false
	}
	if plan != nil {
		policy = plan.Apply(id, policy)
	}
	return known && (revision == "" || device.Collector && device.Applied == revision && policy.Revision == revision) &&
		slices.Contains(policy.Providers, provider)
}

func (s *Server) fleetUploadAllowed(r *http.Request) bool {
	id := r.Header.Get("X-Device-ID")
	provider := r.Header.Get(fleet.CollectionProviderHeader)
	revision := r.Header.Get(fleet.CollectionRevisionHeader)
	cfg := s.ConfigSnapshot()
	if revision == "" || !s.fleetAllowed(r.Context(), id, provider, revision) {
		return false
	}
	if cfg.FleetUploadEmbeddedImages || !parser.FleetProjectsImages(parser.AgentType(provider)) {
		return true
	}
	if r.Header.Get(fleet.CollectionImageHeader) != strconv.Itoa(parser.FleetImageProjection) {
		return false
	}
	state, err := (fleet.Store{Dir: cfg.DataDir}).Snapshot()
	return err == nil && state.Devices[id].ImageProjection == parser.FleetImageProjection
}

func (s *Server) receiveFleetCollection(w http.ResponseWriter, r *http.Request) {
	s.receiveFleetBatch(w, r, fleet.CollectionLimit)
}

func (s *Server) receiveFleetBatch(w http.ResponseWriter, r *http.Request, bodyLimit int64) {
	w.Header().Set("Cache-Control", "no-store")
	local, ok := s.db.(*db.DB)
	if !ok || local.ReadOnly() {
		http.Error(w, "collection requires a writable SQLite Hub", http.StatusForbidden)
		return
	}
	deadline := time.Now().Add(3 * time.Minute)
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	id := r.Header.Get("X-Device-ID")
	provider := r.Header.Get(fleet.CollectionProviderHeader)
	if !s.fleetUploadAllowed(r) {
		http.Error(w, "collection policy changed", http.StatusForbidden)
		return
	}
	control := http.NewResponseController(w)
	_ = control.SetReadDeadline(deadline)
	_ = control.SetWriteDeadline(deadline)
	r.Body = http.MaxBytesReader(w, r.Body, bodyLimit)
	parts, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "expected a multipart collection", http.StatusBadRequest)
		return
	}
	part, err := parts.NextPart()
	var batch remotesync.FleetBatch
	if err != nil || part.FormName() != "targets" || json.NewDecoder(io.LimitReader(part, 8<<20)).Decode(&batch) != nil {
		http.Error(w, "invalid collection targets", http.StatusBadRequest)
		return
	}
	agent := parser.AgentType(provider)
	if !remotesync.ValidFleetTargets(agent, batch.Targets) {
		http.Error(w, "invalid collection targets", http.StatusBadRequest)
		return
	}
	part, err = parts.NextPart()
	if err != nil || part.FormName() != "archive" {
		http.Error(w, "missing collection archive", http.StatusBadRequest)
		return
	}
	dataDir := s.ConfigSnapshot().DataDir
	stageRoot := fleetQueueDir(dataDir)
	if err := os.MkdirAll(stageRoot, 0700); err != nil {
		http.Error(w, "collection storage unavailable", http.StatusServiceUnavailable)
		return
	}
	stage, err := os.MkdirTemp(stageRoot, ".incoming-")
	if err != nil {
		http.Error(w, "collection storage unavailable", http.StatusServiceUnavailable)
		return
	}
	defer os.RemoveAll(stage)
	sourceStage := filepath.Join(stage, "sources")
	gz, err := gzip.NewReader(part)
	if err != nil {
		http.Error(w, "invalid collection archive", http.StatusBadRequest)
		return
	}
	defer gz.Close()
	expandedLimit := int64(512 << 20)
	if bodyLimit > fleet.CollectionLimit {
		expandedLimit = 2 << 30
	}
	body := &io.LimitedReader{R: gz, N: expandedLimit}
	paths, err := remotesync.ExtractFleetArchive(ctx, body, sourceStage, agent, batch.Targets)
	if err != nil || body.N == 0 {
		http.Error(w, "invalid or oversized collection archive", http.StatusBadRequest)
		return
	}
	removed, err := batch.ValidateFiles(agent, paths)
	if err != nil {
		http.Error(w, "collection files did not match expected scope", http.StatusBadRequest)
		return
	}
	if _, err := parts.NextPart(); !errors.Is(err, io.EOF) {
		http.Error(w, "unexpected collection data", http.StatusBadRequest)
		return
	}

	// Serialize publication with both device and global provider settings.
	// Bytes are received without holding the settings lock.
	s.settingsApplyMu.Lock()
	defer s.settingsApplyMu.Unlock()
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	store := fleet.Store{Dir: dataDir}
	if !store.Authorized(id, token) || !s.fleetUploadAllowed(r.WithContext(ctx)) {
		http.Error(w, "collection policy changed", http.StatusForbidden)
		return
	}
	plan, err := store.ReadRepullPlan()
	if err != nil {
		http.Error(w, "invalid Fleet repull plan", http.StatusServiceUnavailable)
		return
	}
	repull := plan != nil && plan.Promoted == ""
	matchesScope := !repull || len(batch.Removed) == 0 &&
		sameFleetRoots(plan.Devices[id][provider], batch.Targets.Dirs[agent])
	if !matchesScope || batch.Inventory != nil && (!repull || len(paths) != 0) {
		http.Error(w, "collection does not match expected repull scope", http.StatusBadRequest)
		return
	}
	job := fleetImportJob{
		Device: id, Provider: agent, Revision: r.Header.Get(fleet.CollectionRevisionHeader),
		Targets: batch.Targets, Paths: paths, Removed: removed, Inventory: batch.Inventory,
	}
	if err := enqueueFleetImport(ctx, dataDir, stage, job); err != nil {
		http.Error(w, "collection could not be queued", http.StatusServiceUnavailable)
		return
	}
	if err := store.RecordIngestion(id, provider, "queued"); err != nil {
		// The durable queue still owns the received batch.
		slog.Warn("could not record Fleet receipt status", "error", err)
	}
	select {
	case s.fleetImportWake <- struct{}{}:
	default:
	}
	w.WriteHeader(http.StatusNoContent)
}
