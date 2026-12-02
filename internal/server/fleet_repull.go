package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/fleet"
	"go.kenn.io/agentsview/internal/remotesync"
)

type fleetInventoryProof struct {
	Revision string `json:"revision"`
	Files    int    `json:"files"`
	Digest   string `json:"sha256"`
}

type fleetRepullScopeStatus struct {
	Status   string `json:"status"`
	Files    int    `json:"files"`
	Revision string `json:"-"`
}

type fleetRepullReadiness struct {
	Generation string                                       `json:"generation"`
	Ready      bool                                         `json:"ready"`
	Devices    map[string]map[string]fleetRepullScopeStatus `json:"devices"`
}

func sameFleetRoots(expected, supplied []string) bool {
	if len(expected) == 0 || len(expected) != len(supplied) {
		return false
	}
	normalize := func(roots []string) []string {
		names := make([]string, 0, len(roots))
		for _, root := range roots {
			name, err := remotesync.FleetArchiveName(root)
			if err != nil {
				return nil
			}
			names = append(names, name)
		}
		slices.Sort(names)
		if len(slices.Compact(slices.Clone(names))) != len(names) {
			return nil
		}
		return names
	}
	want, got := normalize(expected), normalize(supplied)
	return len(want) != 0 && slices.Equal(want, got)
}

func fleetProofPath(dir string, plan fleet.RepullPlan, device, provider string) string {
	key := sha256.Sum256([]byte(device + "\n" + provider))
	return filepath.Join(dir, "fleet-repull", plan.Key(), "proofs", hex.EncodeToString(key[:])+".json")
}

func (s *Server) verifyQueuedFleetInventory(ctx context.Context, dir, mirror string, job fleetImportJob, plan fleet.RepullPlan) (string, error) {
	if err := remotesync.VerifyFleetInventory(ctx, mirror, job.Provider, job.Targets, *job.Inventory); err != nil {
		return "", err
	}
	path := fleetProofPath(dir, plan, job.Device, string(job.Provider))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", err
	}
	inventory := struct {
		Targets   remotesync.TargetSet `json:"targets"`
		Inventory remotesync.Manifest  `json:"inventory"`
	}{job.Targets, *job.Inventory}
	payload, err := json.Marshal(inventory)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(payload)
	// Keep the confirmed inventory for the archive comparison. Write its
	// proof last so status never advertises an inventory it cannot audit.
	if err := writeFleetJSON(strings.TrimSuffix(path, ".json")+".inventory.json", json.RawMessage(payload)); err != nil {
		return "", err
	}
	proof := fleetInventoryProof{Revision: job.Revision, Files: len(job.Inventory.Files), Digest: hex.EncodeToString(digest[:])}
	if err := writeFleetJSON(path, proof); err != nil {
		return "", err
	}
	return "indexed", syncFleetStoragePath(filepath.Dir(path), dir)
}

type fleetRepullQueueStatus struct {
	Pending bool
	Failed  bool
}

func fleetRepullQueue(ctx context.Context, dir string) (map[[3]string]fleetRepullQueueStatus, error) {
	queue := make(map[[3]string]fleetRepullQueueStatus)
	root := fleetQueueDir(dir)
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return queue, nil
	}
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		isReady := strings.HasPrefix(entry.Name(), "ready-")
		isFailed := strings.HasPrefix(entry.Name(), "failed-")
		if !entry.IsDir() || !isReady && !isFailed {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, entry.Name(), "job.json"))
		if errors.Is(err, os.ErrNotExist) && isReady {
			// It was finalized while taking this status snapshot. Failed
			// jobs are handled before reading proofs for the next snapshot.
			return nil, errors.New("Fleet queue changed during status snapshot")
		}
		if err != nil {
			return nil, err
		}
		var job fleetImportJob
		if err := json.Unmarshal(data, &job); err != nil {
			return nil, err
		}
		key := [3]string{job.Device, string(job.Provider), job.Revision}
		status := queue[key]
		status.Pending = status.Pending || isReady
		// An inventory can be superseded by a later verified full scan.
		// A failed data batch still blocks this revision.
		status.Failed = status.Failed || isFailed && job.Inventory == nil
		queue[key] = status
	}
	return queue, nil
}

func (s *Server) fleetRepullStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	cfg := s.ConfigSnapshot()
	store := fleet.Store{Dir: cfg.DataDir}
	s.settingsApplyMu.Lock()
	defer s.settingsApplyMu.Unlock()
	plan, err := store.ReadRepullPlan()
	if err != nil {
		http.Error(w, "invalid Fleet repull plan", http.StatusServiceUnavailable)
		return
	}
	if plan == nil {
		http.NotFound(w, r)
		return
	}
	if plan.Promoted != "" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"generation": plan.Generation, "ready": false, "promoted": true})
		return
	}
	response, err := s.inspectFleetRepull(r.Context(), store, *plan)
	if err != nil {
		http.Error(w, "Fleet state unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

func (s *Server) inspectFleetRepull(ctx context.Context, store fleet.Store, plan fleet.RepullPlan) (fleetRepullReadiness, error) {
	cfg := s.ConfigSnapshot()
	state, err := store.Snapshot()
	if err != nil {
		return fleetRepullReadiness{}, err
	}
	queue, err := fleetRepullQueue(ctx, cfg.DataDir)
	if err != nil {
		return fleetRepullReadiness{}, err
	}
	response := fleetRepullReadiness{plan.Generation, true, make(map[string]map[string]fleetRepullScopeStatus)}
	allowed := s.fleetProviderAllowed()
	for id, providers := range plan.Devices {
		device, enrolled := state.Devices[id]
		_, base := state.Policy(id, allowed, cfg.FleetUploadEmbeddedImages)
		policy := plan.Apply(id, base)
		statuses := make(map[string]fleetRepullScopeStatus, len(providers))
		for provider := range providers {
			scope := fleetRepullScopeStatus{Revision: policy.Revision}
			job := queue[[3]string{id, provider, policy.Revision}]
			switch {
			case !enrolled:
				scope.Status = "unenrolled"
			case !slices.Contains(policy.Providers, provider):
				scope.Status = "disabled"
			case device.LastSeen.IsZero() || time.Since(device.LastSeen) > 15*time.Minute:
				scope.Status = "unavailable"
			case job.Failed:
				scope.Status = "failed"
			case job.Pending:
				scope.Status = "processing"
			case device.Applied != policy.Revision || device.Sync != "succeeded":
				scope.Status = "waiting"
			default:
				scope.Status = "waiting_inventory"
				data, err := os.ReadFile(fleetProofPath(cfg.DataDir, plan, id, provider))
				var proof fleetInventoryProof
				if err == nil && json.Unmarshal(data, &proof) == nil && proof.Revision == policy.Revision {
					scope.Status, scope.Files = "verified", proof.Files
				}
			}
			statuses[provider] = scope
			response.Ready = response.Ready && scope.Status == "verified"
		}
		response.Devices[id] = statuses
	}
	return response, nil
}
