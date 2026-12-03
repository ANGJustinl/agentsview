package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/fleet"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/remotesync"
)

type fleetImportJob struct {
	Device    string               `json:"device"`
	Provider  parser.AgentType     `json:"provider"`
	Revision  string               `json:"revision"`
	Targets   remotesync.TargetSet `json:"targets"`
	Paths     []string             `json:"paths"`
	Removed   []string             `json:"removed"`
	Inventory *remotesync.Manifest `json:"inventory,omitempty"`
	Attempts  int                  `json:"attempts,omitempty"`
}

type activeFleetImport struct {
	device, provider string
	cancel           context.CancelCauseFunc
	done             chan struct{}
}

var errFleetImportPolicyChanging = errors.New("Fleet import policy is changing")
var errFleetImportMaintenance = errors.New("archive compaction paused Fleet imports")

// Called with settingsApplyMu held, before publishing a changed policy.
func (s *Server) stopFleetImport(device string, changed func(string) bool) {
	active := s.fleetImportActive
	if active != nil && (device == "" || active.device == device) && changed(active.provider) {
		active.cancel(errFleetImportPolicyChanging)
		<-active.done
	}
}

func fleetQueueDir(dataDir string) string {
	return filepath.Join(dataDir, "fleet-input", "queue")
}

func enqueueFleetImport(ctx context.Context, dataDir, stage string, job fleetImportJob) error {
	if err := saveFleetJob(stage, job); err != nil {
		return err
	}
	err := filepath.WalkDir(stage, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			return syncFleetDirectory(path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	root := filepath.Dir(stage)
	name := fmt.Sprintf("ready-%020d-%s", time.Now().UnixNano(), strings.TrimPrefix(filepath.Base(stage), ".incoming-"))
	if err := os.Rename(stage, filepath.Join(root, name)); err != nil {
		return err
	}
	return syncFleetStoragePath(root, dataDir)
}

func saveFleetJob(dir string, job fleetImportJob) error {
	return writeFleetJSON(filepath.Join(dir, "job.json"), job)
}

func writeFleetJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, ".fleet-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	return syncFleetDirectory(dir)
}

func syncFleetDirectory(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// Flush directory entries used by a durable receipt, including directories
// just created for the first upload. Each component belongs to the data dir.
func syncFleetStoragePath(path, dataDir string) error {
	dataDir = filepath.Clean(dataDir)
	for dir := filepath.Clean(path); ; dir = filepath.Dir(dir) {
		if err := syncFleetDirectory(dir); err != nil {
			return err
		}
		if dir == dataDir {
			return nil
		}
		if dir == filepath.Dir(dir) {
			return errors.New("Fleet storage path is outside its data directory")
		}
	}
}

func (s *Server) runFleetImports(ctx context.Context, database *db.DB) {
	for ctx.Err() == nil {
		retry := s.drainFleetImports(ctx, database)
		if retry {
			timer := time.NewTimer(30 * time.Second)
			select {
			case <-ctx.Done():
			case <-timer.C:
			}
			timer.Stop()
		} else {
			select {
			case <-ctx.Done():
			case <-s.fleetImportWake:
			}
		}
	}
}

func (s *Server) drainFleetImports(ctx context.Context, database *db.DB) bool {
	dataDir := s.ConfigSnapshot().DataDir
	root := fleetQueueDir(dataDir)
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		log.Printf("could not read Fleet import queue: %v", err)
		return true
	}
	blocked := make(map[[2]string]bool)
	retry := false
	for _, entry := range entries {
		if ctx.Err() != nil {
			return retry
		}
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "ready-") {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		var job fleetImportJob
		data, err := os.ReadFile(filepath.Join(dir, "job.json"))
		if err != nil || json.Unmarshal(data, &job) != nil {
			log.Print("Fleet import queue contains unreadable metadata")
			retry = true
			continue
		}
		key := [2]string{job.Device, string(job.Provider)}
		if blocked[key] {
			continue
		}
		store := fleet.Store{Dir: dataDir}
		status, err := s.applyFleetImport(ctx, database, store, dir, job)
		if ctx.Err() != nil {
			return retry
		}
		if errors.Is(err, errFleetImportPolicyChanging) {
			blocked[key], retry = true, true
			continue
		}
		if errors.Is(err, errFleetImportMaintenance) {
			return true
		}
		if err != nil {
			job.Attempts++
			status = "retrying"
			if job.Attempts >= 3 {
				status = "failed"
			}
			log.Printf("Fleet %s import %s: %v", job.Provider, status, err)
		}
		if status != "superseded" {
			if err := store.RecordIngestion(job.Device, string(job.Provider), status); err != nil {
				log.Printf("could not record Fleet import status: %v", err)
			}
		}
		var saveErr error
		switch status {
		case "retrying":
			saveErr = saveFleetJob(dir, job)
			blocked[key], retry = true, true
		case "failed":
			saveErr = os.Rename(dir, filepath.Join(root, "failed-"+strings.TrimPrefix(entry.Name(), "ready-")))
		default:
			finished := filepath.Join(root, "processed-"+strings.TrimPrefix(entry.Name(), "ready-"))
			saveErr = os.Rename(dir, finished)
			if saveErr == nil {
				saveErr = syncFleetDirectory(root)
			}
			if saveErr == nil {
				saveErr = os.RemoveAll(finished)
			}
		}
		if saveErr != nil {
			log.Printf("could not finalize Fleet import job: %v", saveErr)
			blocked[key], retry = true, true
		}
	}
	return retry
}

func (s *Server) applyFleetImport(ctx context.Context, database *db.DB, store fleet.Store, dir string, job fleetImportJob) (string, error) {
	s.settingsApplyMu.Lock()
	if s.maintenance.running() || database.WriterClosed() {
		s.settingsApplyMu.Unlock()
		return "", errFleetImportMaintenance
	}
	state, err := store.Snapshot()
	if err != nil {
		s.settingsApplyMu.Unlock()
		return "", err
	}
	cfg := s.ConfigSnapshot()
	_, policy := state.Policy(job.Device, s.fleetProviderAllowed(), cfg.FleetUploadEmbeddedImages)
	plan, err := store.ReadRepullPlan()
	if err != nil {
		s.settingsApplyMu.Unlock()
		return "", err
	}
	if plan != nil {
		policy = plan.Apply(job.Device, policy)
	}
	if _, enrolled := state.Devices[job.Device]; !enrolled ||
		policy.Revision != job.Revision || !slices.Contains(policy.Providers, string(job.Provider)) {
		s.settingsApplyMu.Unlock()
		return "superseded", nil
	}
	ctx, stop := context.WithTimeout(ctx, 5*time.Minute)
	defer stop()
	ctx, cancel := context.WithCancelCause(ctx)
	active := &activeFleetImport{device: job.Device, provider: string(job.Provider), cancel: cancel, done: make(chan struct{})}
	s.fleetImportActive = active
	s.settingsApplyMu.Unlock()
	defer func() {
		cancel(nil)
		close(active.done)
		s.settingsApplyMu.Lock()
		s.fleetImportActive = nil
		s.settingsApplyMu.Unlock()
	}()
	mirror := remotesync.FleetMirror(cfg.DataDir, job.Device, job.Provider)
	if plan != nil && len(plan.Devices[job.Device][string(job.Provider)]) != 0 {
		mirror = remotesync.FleetMirror(filepath.Join(cfg.DataDir, "fleet-repull", plan.Key()), job.Device, job.Provider)
	}
	if plan != nil && plan.Promoted == "" {
		proofPath := fleetProofPath(cfg.DataDir, *plan, job.Device, string(job.Provider))
		if err := os.Remove(proofPath); err == nil {
			if err := syncFleetDirectory(filepath.Dir(proofPath)); err != nil {
				return "", err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if job.Inventory != nil {
			return s.verifyQueuedFleetInventory(ctx, cfg.DataDir, mirror, job, *plan)
		}
	}
	aliases, err := s.machineAliases(ctx)
	if err != nil {
		if errors.Is(context.Cause(ctx), errFleetImportPolicyChanging) {
			return "", errFleetImportPolicyChanging
		}
		return "", err
	}
	legacy, err := store.LegacySourceRoots(ctx, job.Device, string(job.Provider))
	if err != nil {
		return "", err
	}
	waiting, err := remotesync.ImportFleet(ctx, database, fleetMachineKey(job.Device, aliases),
		filepath.Join(dir, "sources"), mirror, job.Provider, job.Targets, job.Paths, job.Removed, cfg.ResultContentBlockedCategories, legacy)
	if errors.Is(context.Cause(ctx), errFleetImportPolicyChanging) {
		return "", errFleetImportPolicyChanging
	}
	if err != nil {
		return "", err
	}
	if s.broadcaster != nil && (len(job.Paths) != 0 || len(job.Removed) != 0) {
		s.broadcaster.Emit("sessions")
	}
	if waiting {
		return "awaiting_parent", nil
	}
	return "indexed", nil
}
