package server

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"go.kenn.io/agentsview/internal/db"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/kit/atomicfile"
)

const maintenancePath = "/api/v1/data/maintenance"

func isMaintenancePath(path string) bool {
	return path == maintenancePath || strings.HasPrefix(path, maintenancePath+"/")
}

type maintenanceJob struct {
	ID               string     `json:"id"`
	Status           string     `json:"status" enum:"running,succeeded,failed,interrupted"`
	Phase            string     `json:"phase,omitempty"`
	StartedAt        time.Time  `json:"started_at"`
	FinishedAt       *time.Time `json:"finished_at,omitempty"`
	Bytes            int64      `json:"bytes"`
	TotalBytes       int64      `json:"total_bytes"`
	ReclaimedBytes   int64      `json:"reclaimed_bytes"`
	PausedMillis     int64      `json:"paused_millis"`
	WritesPaused     bool       `json:"writes_paused"`
	RecoveryRequired bool       `json:"recovery_required"`
	ErrorCode        string     `json:"error_code,omitempty"`
}

type maintenanceDirectories struct {
	MirrorBytes      int64      `json:"mirror_bytes"`
	BackupBytes      *int64     `json:"backup_bytes,omitempty"`
	MeasuredAt       time.Time  `json:"measured_at"`
	BackupMeasuredAt *time.Time `json:"backup_measured_at,omitempty"`
}

type maintenanceBackupMeasurement struct {
	Bytes      int64     `json:"bytes"`
	MeasuredAt time.Time `json:"measured_at"`
}

type maintenanceLedger struct {
	Latest string                    `json:"latest"`
	Jobs   map[string]maintenanceJob `json:"jobs"`
}

type archiveMaintenance struct {
	mu     sync.Mutex
	ctx    context.Context
	path   string
	ledger maintenanceLedger
	done   chan struct{}

	diskMu      sync.Mutex
	directories *maintenanceDirectories
}

type maintenanceOverview struct {
	Archive        db.CompactEstimate      `json:"archive"`
	AvailableBytes *uint64                 `json:"available_bytes,omitempty"`
	Directories    *maintenanceDirectories `json:"directories,omitempty"`
	QueueCount     int                     `json:"queue_count"`
	UpgradePending bool                    `json:"upgrade_pending"`
	WritesPaused   bool                    `json:"writes_paused"`
	CanStart       bool                    `json:"can_start"`
	Job            *maintenanceJob         `json:"job,omitempty"`
}

type maintenanceOverviewInput struct {
	Scan bool `query:"scan" doc:"Measure source mirrors and archive backups"`
}

type maintenanceStartInput struct {
	Body struct {
		RequestID  string `json:"request_id" format:"uuid"`
		KeepBackup bool   `json:"keep_backup,omitempty"`
	}
}

type maintenanceJobInput struct {
	ID string `path:"id" format:"uuid"`
}

type maintenanceJobOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         maintenanceJob
}

func (s *Server) registerMaintenanceRoutes() {
	group := huma.NewGroup(s.api, maintenancePath)
	configureRouteGroup(group, "Data")
	s.getLong(group, "", "Inspect local archive maintenance", s.getMaintenanceOverview)
	s.get(group, "/jobs/{id}", "Get archive compaction job", s.getMaintenanceJob)
	registerRoute(group, http.MethodPost, "/compact", "Start archive compaction", s.startMaintenanceCompact,
		s.humaTimeout(), func(op *huma.Operation) {
			op.DefaultStatus = http.StatusAccepted
			op.Errors = append(op.Errors, 403, 409, 507)
		})
}

func (a *archiveMaintenance) start(ctx context.Context, dataDir string) (func(), error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.path = filepath.Join(dataDir, "archive-maintenance.json")
	ledger := maintenanceLedger{Jobs: make(map[string]maintenanceJob)}
	content, err := os.ReadFile(a.path)
	if err == nil {
		if err := json.Unmarshal(content, &ledger); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	a.ledger = ledger
	if a.ledger.Jobs == nil {
		a.ledger.Jobs = make(map[string]maintenanceJob)
	}
	if active := ledger.Jobs[ledger.Latest]; active.Status == "running" {
		finished := time.Now().UTC()
		active.Status, active.ErrorCode, active.FinishedAt = "interrupted", "interrupted", &finished
		active.WritesPaused = false // Existing SQLite open has already settled its recovery manifest.
		a.ledger.Jobs[active.ID] = active
		if err := a.save(); err != nil {
			return nil, err
		}
	} else if active.RecoveryRequired {
		// SQLite open already ran recovery before the HTTP listener started.
		active.RecoveryRequired, active.WritesPaused = false, false
		active.ErrorCode = "interrupted"
		a.ledger.Jobs[active.ID] = active
		if err := a.save(); err != nil {
			return nil, err
		}
	}
	worker, cancel := context.WithCancel(ctx)
	a.ctx = worker
	return func() {
		a.mu.Lock()
		cancel()
		done := a.done
		a.mu.Unlock()
		if done != nil {
			<-done
		}
	}, nil
}

func (a *archiveMaintenance) save() error {
	content, err := json.Marshal(a.ledger)
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(a.path, content, atomicfile.WithPrivate())
}

func (a *archiveMaintenance) running() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.done != nil
}

func (s *Server) maintenanceAllowed(ctx context.Context) bool {
	cfg := s.ConfigSnapshot()
	authenticated, _ := ctx.Value(ctxKeyHubBearer).(bool)
	return cfg.RequireAuth && cfg.AuthToken != "" && authenticated && !restrictedIngress(ctx)
}

func (s *Server) maintenanceDB() (*db.DB, error) {
	local, ok := s.db.(*db.DB)
	if !ok {
		return nil, apiError(http.StatusNotImplemented, "SQLite archive maintenance is unavailable")
	}
	return local, nil
}

func (s *Server) getMaintenanceOverview(ctx context.Context, in *maintenanceOverviewInput) (*jsonOutput[maintenanceOverview], error) {
	local, err := s.maintenanceDB()
	if err != nil {
		return nil, err
	}
	archive, err := local.EstimateCompact(ctx)
	if err != nil {
		return nil, internalError("cannot estimate archive space", err)
	}
	available, err := local.CompactAvailableBytes()
	if err != nil {
		return nil, internalError("cannot check free disk space", err)
	}
	cfg := s.ConfigSnapshot()
	a := &s.maintenance
	if in.Scan {
		if !s.maintenanceAllowed(ctx) {
			return nil, apiError(http.StatusForbidden, "Hub authentication required")
		}
		if a.diskMu.TryLock() {
			defer a.diskMu.Unlock()
			backup := os.Getenv("AGENTSVIEW_MAINTENANCE_BACKUP_DIR")
			if backup == "" {
				backup = filepath.Join(cfg.DataDir, "backups")
			}
			mirrorBytes, err := maintenanceDirectorySize(ctx, filepath.Join(cfg.DataDir, "fleet-input", "remote-mirrors"))
			if err != nil {
				return nil, internalError("cannot measure source mirrors", err)
			}
			directories := &maintenanceDirectories{MirrorBytes: mirrorBytes, MeasuredAt: time.Now().UTC()}
			if result, ok := measureMaintenanceBackups(ctx, backup); ok {
				directories.BackupBytes = &result.Bytes
				directories.BackupMeasuredAt = &result.MeasuredAt
			}
			a.mu.Lock()
			a.directories = directories
			a.mu.Unlock()
		}
	}
	queue, err := os.ReadDir(fleetQueueDir(cfg.DataDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, internalError("cannot inspect Fleet queue", err)
	}
	count := 0
	for _, entry := range queue {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), "ready-") {
			count++
		}
	}
	a.mu.Lock()
	dirs := a.directories
	job, hasJob := a.ledger.Jobs[a.ledger.Latest]
	a.mu.Unlock()
	data := maintenanceOverview{Archive: archive, AvailableBytes: available, Directories: dirs, QueueCount: count,
		UpgradePending: s.scopedUpgradePending(ctx), WritesPaused: local.WriterClosed(),
		CanStart: !local.ReadOnly() && s.maintenanceAllowed(ctx)}
	if hasJob {
		data.Job = &job
	}
	return &jsonOutput[maintenanceOverview]{Body: data}, nil
}

func maintenanceDirectorySize(ctx context.Context, root string) (int64, error) {
	var bytes int64
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		bytes += info.Size()
		return nil
	})
	return bytes, err
}

func measureMaintenanceBackups(ctx context.Context, path string) (maintenanceBackupMeasurement, bool) {
	if snapshot := os.Getenv("AGENTSVIEW_MAINTENANCE_BACKUP_STATS"); snapshot != "" {
		var measurement maintenanceBackupMeasurement
		content, err := os.ReadFile(snapshot)
		if err != nil || json.Unmarshal(content, &measurement) != nil {
			return maintenanceBackupMeasurement{}, false
		}
		return measurement, measurement.Bytes >= 0 && !measurement.MeasuredAt.IsZero()
	}
	bytes, err := maintenanceDirectorySize(ctx, path)
	return maintenanceBackupMeasurement{Bytes: bytes, MeasuredAt: time.Now().UTC()}, err == nil
}

func (s *Server) getMaintenanceJob(ctx context.Context, in *maintenanceJobInput) (*maintenanceJobOutput, error) {
	if !s.maintenanceAllowed(ctx) {
		return nil, apiError(http.StatusForbidden, "Hub authentication required")
	}
	a := &s.maintenance
	a.mu.Lock()
	defer a.mu.Unlock()
	job, ok := a.ledger.Jobs[in.ID]
	if !ok {
		return nil, apiError(http.StatusNotFound, "maintenance job not found")
	}
	return &maintenanceJobOutput{CacheControl: "no-store", Body: job}, nil
}

func (s *Server) startMaintenanceCompact(ctx context.Context, in *maintenanceStartInput) (*maintenanceJobOutput, error) {
	if !s.maintenanceAllowed(ctx) {
		return nil, apiError(http.StatusForbidden, "Hub authentication required")
	}
	local, err := s.maintenanceDB()
	if err != nil {
		return nil, err
	}
	if local.ReadOnly() {
		return nil, apiError(http.StatusForbidden, "archive is read-only")
	}
	id, err := uuid.Parse(in.Body.RequestID)
	if err != nil {
		return nil, apiError(http.StatusBadRequest, "invalid maintenance request ID")
	}
	a := &s.maintenance
	s.settingsApplyMu.Lock()
	defer s.settingsApplyMu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if job, ok := a.ledger.Jobs[id.String()]; ok {
		return &maintenanceJobOutput{CacheControl: "no-store", Body: job}, nil
	}
	if a.done != nil || s.fleetImportActive != nil || local.WriterClosed() || s.archiveStale() || s.scopedUpgradePending(ctx) {
		return nil, apiError(http.StatusConflict, "another archive maintenance operation is active")
	}
	if a.ctx == nil || a.ctx.Err() != nil {
		return nil, apiError(http.StatusServiceUnavailable, "archive maintenance is unavailable")
	}
	estimate, err := local.EstimateCompact(ctx)
	if err != nil {
		return nil, internalError("cannot estimate archive space", err)
	}
	available, err := local.CompactAvailableBytes()
	if err != nil {
		return nil, internalError("cannot check free disk space", err)
	}
	if available != nil && *available < uint64(estimate.StagingRequiredBytes) {
		return nil, apiError(http.StatusInsufficientStorage, "insufficient disk space for archive compaction")
	}
	job := maintenanceJob{ID: id.String(), Status: "running", StartedAt: time.Now().UTC()}
	previous := a.ledger.Latest
	a.ledger.Jobs[job.ID], a.ledger.Latest = job, job.ID
	if err := a.save(); err != nil {
		delete(a.ledger.Jobs, job.ID)
		a.ledger.Latest = previous
		return nil, internalError("cannot record the maintenance job", err)
	}
	a.done = make(chan struct{})
	go s.runMaintenanceCompact(a.ctx, local, job, in.Body.KeepBackup)
	return &maintenanceJobOutput{CacheControl: "no-store", Body: job}, nil
}

func (s *Server) runMaintenanceCompact(ctx context.Context, local *db.DB, job maintenanceJob, keepBackup bool) {
	a := &s.maintenance
	var pausedAt time.Time
	options := db.CompactOptions{KeepBackup: keepBackup, Progress: func(p db.CompactProgress) {
		a.mu.Lock()
		defer a.mu.Unlock()
		job.Phase, job.Bytes, job.TotalBytes = p.Phase, p.Bytes, p.TotalBytes
		switch p.Phase {
		case "paused":
			pausedAt = time.Now()
			job.WritesPaused = true
		case "resumed":
			job.PausedMillis = time.Since(pausedAt).Milliseconds()
			pausedAt = time.Time{}
			job.WritesPaused = false
		}
		a.ledger.Jobs[job.ID] = job
	}}
	result, err := s.runLocalArchiveCompact(ctx, local, options)
	a.mu.Lock()
	defer a.mu.Unlock()
	defer func() {
		close(a.done)
		a.done = nil
		if !local.WriterClosed() {
			select {
			case s.fleetImportWake <- struct{}{}:
			default:
			}
		}
	}()
	now := time.Now().UTC()
	job.FinishedAt, job.WritesPaused = &now, local.WriterClosed()
	if !pausedAt.IsZero() {
		job.PausedMillis = now.Sub(pausedAt).Milliseconds()
	}
	job.Status, job.ReclaimedBytes = "succeeded", result.ReclaimedBytes
	if err != nil {
		job.Status = "failed"
		switch {
		case errors.Is(err, db.ErrCompactRecoveryRequired):
			job.ErrorCode, job.RecoveryRequired = "recovery_required", true
		case errors.Is(err, syncpkg.ErrSyncInProgress), errors.Is(err, db.ErrCompactInProgress):
			job.ErrorCode = "busy"
		case errors.Is(err, context.Canceled):
			job.Status, job.ErrorCode = "interrupted", "interrupted"
		default:
			job.ErrorCode = "compact_failed"
		}
		log.Printf("archive maintenance %s: %v", job.ID, err)
	}
	a.ledger.Jobs[job.ID] = job
	if err := a.save(); err != nil {
		log.Printf("cannot save archive maintenance result: %v", err)
	}
}
