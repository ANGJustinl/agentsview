package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/fleet"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/remotesync"
)

const fleetRepullArchivePath = fleet.RepullStatusPath + "/archive"
const fleetRepullPromotePath = fleet.RepullStatusPath + "/promote"
const fleetRetiredCause = "fleet_repull"

type fleetArchiveRoot struct {
	Device   string `json:"device"`
	Provider string `json:"provider"`
	Remote   string `json:"source_root"`
	Archive  string `json:"archive_root"`
}

type fleetArchiveConfig struct {
	Baseline string             `json:"baseline"`
	Roots    []fleetArchiveRoot `json:"roots"`
}

type fleetArchiveRow struct {
	ID       string `json:"id"`
	Machine  string `json:"machine"`
	Provider string `json:"provider"`
	Path     string `json:"-"`
	Native   string `json:"-"`
	Title    string `json:"-"`
	Trash    string `json:"-"`
	Cause    string `json:"-"`
	Guarded  bool   `json:"-"`
}

type fleetArchiveReview struct {
	Generation string            `json:"generation"`
	Digest     string            `json:"review_sha256"`
	Baseline   int               `json:"baseline_sessions"`
	Retire     []fleetArchiveRow `json:"retire"`
	Applied    bool              `json:"applied"`
}

type fleetArchiveQuery interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func readFleetArchiveRows(ctx context.Context, reader fleetArchiveQuery) ([]fleetArchiveRow, error) {
	rows, err := reader.QueryContext(ctx, `SELECT s.id,s.machine,s.agent,coalesce(s.file_path,''),
		s.source_session_id,coalesce(s.session_name,''),coalesce(s.deleted_at,''),coalesce(s.deletion_cause,''),
		(s.session_name IS NOT NULL AND s.session_name != '') OR s.parent_session_id IS NOT NULL
		OR EXISTS (SELECT 1 FROM sessions WHERE parent_session_id=s.id)
		OR EXISTS (SELECT 1 FROM pinned_messages WHERE session_id=s.id)
		OR EXISTS (SELECT 1 FROM starred_sessions WHERE session_id=s.id)
		OR EXISTS (SELECT 1 FROM session_labels WHERE session_id=s.id)
		OR EXISTS (SELECT 1 FROM session_external_parents WHERE session_id=s.id OR parent_session_id=s.id)
		OR EXISTS (SELECT 1 FROM session_project_assignments WHERE session_id=s.id)
		OR EXISTS (SELECT 1 FROM archive_session_provenance WHERE session_id=s.id)
		FROM sessions s ORDER BY s.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []fleetArchiveRow
	for rows.Next() {
		var row fleetArchiveRow
		if err := rows.Scan(&row.ID, &row.Machine, &row.Provider, &row.Path, &row.Native,
			&row.Title, &row.Trash, &row.Cause, &row.Guarded); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func fleetCurations(ctx context.Context, reader fleetArchiveQuery) (map[string]int, error) {
	// Pins may be reattached to new message IDs by an ordinary reparse.
	rows, err := reader.QueryContext(ctx, `SELECT json_array('pin',p.session_id,p.note,p.created_at,
		coalesce(nullif(m.source_uuid,''),cast(p.ordinal AS text)),m.role,m.timestamp)
		FROM pinned_messages p JOIN messages m ON m.id=p.message_id AND m.session_id=p.session_id
		UNION ALL SELECT json_array('star',session_id,created_at) FROM starred_sessions
		UNION ALL SELECT json_array('label',session_id,label,created_at) FROM session_labels
		UNION ALL SELECT json_array('parent',session_id,parent_session_id) FROM session_external_parents
		UNION ALL SELECT json_array('project',session_id,project) FROM session_project_assignments
		UNION ALL SELECT json_array('excluded',id,file_path,include_codex_pages) FROM excluded_sessions`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]int)
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		result[key]++
	}
	return result, rows.Err()
}

type fleetArchiveInventory struct {
	Digests map[string]string
	Paths   map[string]map[string]bool
	Names   map[string]map[string]bool
	Scopes  map[string]int
	Devices int
}

func loadFleetArchiveInventories(ctx context.Context, dir string, plan fleet.RepullPlan, ready fleetRepullReadiness) (fleetArchiveInventory, error) {
	out := fleetArchiveInventory{
		Digests: make(map[string]string), Paths: make(map[string]map[string]bool),
		Names: make(map[string]map[string]bool), Scopes: make(map[string]int), Devices: len(ready.Devices),
	}
	owners := make(map[[2]string]string)
	for device, providers := range ready.Devices {
		for provider, status := range providers {
			proofPath := fleetProofPath(dir, plan, device, provider)
			meta, err := os.ReadFile(proofPath)
			if err != nil {
				return out, err
			}
			payload, err := os.ReadFile(strings.TrimSuffix(proofPath, ".json") + ".inventory.json")
			if err != nil {
				return out, err
			}
			sum := sha256.Sum256(payload)
			var proof fleetInventoryProof
			if json.Unmarshal(meta, &proof) != nil || proof.Revision != status.Revision ||
				proof.Digest != hex.EncodeToString(sum[:]) {
				return out, errors.New("Fleet inventory proof changed")
			}
			var body struct {
				Targets   remotesync.TargetSet `json:"targets"`
				Inventory remotesync.Manifest  `json:"inventory"`
			}
			agent := parser.AgentType(provider)
			if err := json.Unmarshal(payload, &body); err != nil ||
				!sameFleetRoots(plan.Devices[device][provider], body.Targets.Dirs[agent]) ||
				len(body.Inventory.Files) != proof.Files {
				return out, errors.New("invalid verified Fleet inventory")
			}
			mirror := remotesync.FleetMirror(filepath.Join(dir, "fleet-repull", plan.Key()), device, agent)
			if err := remotesync.VerifyFleetInventory(ctx, mirror, agent, body.Targets, body.Inventory); err != nil {
				return out, err
			}
			out.Digests[device+"\n"+provider] = proof.Revision + ":" + proof.Digest
			out.Scopes[provider]++
			if out.Paths[provider] == nil {
				out.Paths[provider], out.Names[provider] = make(map[string]bool), make(map[string]bool)
			}
			for _, file := range body.Inventory.Files {
				name, err := remotesync.FleetArchiveName(file.Path)
				if err != nil {
					return out, err
				}
				out.Paths[provider][strings.ToLower(name)] = true
				out.Names[provider][strings.ToLower(path.Base(name))] = true
				switch provider {
				case string(parser.AgentCodex), string(parser.AgentClaude):
					native := fleetNativeFileID(provider, path.Base(name))
					if native != "" {
						out.Names[provider][native] = true
						key := [2]string{provider, native}
						if previous := owners[key]; previous != "" && previous != device {
							return out, errors.New("a native Fleet session is present on multiple devices; candidate ownership requires review")
						}
						owners[key] = device
					}
				}
			}
		}
	}
	return out, nil
}

func fleetNativeFileID(provider, base string) string {
	base = strings.ToLower(base)
	if provider == string(parser.AgentCodex) {
		return parser.CodexThreadIDFromSessionKey(parser.CodexSessionUUIDFromFilename(base))
	}
	if provider == string(parser.AgentClaude) && strings.HasSuffix(base, ".jsonl") {
		return strings.TrimSuffix(base, ".jsonl")
	}
	return ""
}

func fleetArchiveAbsent(row fleetArchiveRow, roots []fleetArchiveRoot, inventory fleetArchiveInventory) bool {
	if row.Path == "" || row.Trash != "" || row.Guarded ||
		row.Provider != string(parser.AgentCodex) && row.Provider != string(parser.AgentClaude) {
		return false
	}
	matches := 0
	var relative, remote string
	for _, root := range roots {
		if root.Device != row.Machine || root.Provider != row.Provider {
			continue
		}
		rel, err := filepath.Rel(root.Archive, row.Path)
		if err != nil || rel == "." || !filepath.IsLocal(rel) || !strings.HasSuffix(rel, ".jsonl") && !strings.HasSuffix(rel, ".jsonl.zst") {
			continue
		}
		relative, remote = filepath.ToSlash(rel), root.Remote
		matches++
	}
	if matches != 1 {
		return false
	}
	name, err := remotesync.FleetArchiveName(remote)
	if err != nil {
		return false
	}
	normalized := strings.ToLower(path.Join(name, relative))
	base := strings.ToLower(path.Base(relative))
	native := strings.ToLower(row.Native)
	if row.Provider == string(parser.AgentCodex) || native == "" {
		native = fleetNativeFileID(row.Provider, base)
	}
	return native != "" && !inventory.Paths[row.Provider][normalized] &&
		!inventory.Names[row.Provider][base] && !inventory.Names[row.Provider][native]
}

func compareFleetArchives(ctx context.Context, baseline, candidate fleetArchiveQuery, roots []fleetArchiveRoot, inventory fleetArchiveInventory, generation string) (fleetArchiveReview, error) {
	review := fleetArchiveReview{Generation: generation, Retire: []fleetArchiveRow{}}
	old, err := readFleetArchiveRows(ctx, baseline)
	if err != nil {
		return review, err
	}
	next, err := readFleetArchiveRows(ctx, candidate)
	if err != nil {
		return review, err
	}
	byID := make(map[string]fleetArchiveRow, len(next))
	for _, row := range next {
		byID[row.ID] = row
	}
	review.Baseline = len(old)
	for _, row := range old {
		current, ok := byID[row.ID]
		if !ok || current.Machine != row.Machine || current.Provider != row.Provider || current.Title != row.Title {
			return review, errors.New("candidate did not preserve baseline session identity, title or trash state")
		}
		retire := !current.Guarded && current.Path == row.Path &&
			inventory.Devices > 0 && inventory.Scopes[row.Provider] == inventory.Devices &&
			fleetArchiveAbsent(row, roots, inventory)
		if current.Trash != row.Trash && !(retire && current.Trash != "" && current.Cause == fleetRetiredCause) {
			return review, errors.New("candidate trash state differs from the current review")
		}
		if retire {
			review.Retire = append(review.Retire, current)
		}
	}
	oldCurations, err := fleetCurations(ctx, baseline)
	if err != nil {
		return review, err
	}
	newCurations, err := fleetCurations(ctx, candidate)
	if err != nil {
		return review, err
	}
	for key, count := range oldCurations {
		if newCurations[key] < count {
			return review, errors.New("candidate is missing a baseline annotation")
		}
	}
	type decision struct{ ID, Machine, Provider, Path string }
	decisions := make([]decision, 0, len(review.Retire))
	for _, row := range review.Retire {
		decisions = append(decisions, decision{row.ID, row.Machine, row.Provider, row.Path})
	}
	payload, err := json.Marshal([]any{generation, inventory.Digests, review.Baseline, decisions})
	if err != nil {
		return review, err
	}
	digest := sha256.Sum256(payload)
	review.Digest = hex.EncodeToString(digest[:])
	return review, nil
}

func (s *Server) fleetRepullArchive(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	local, ok := s.db.(*db.DB)
	if !ok || local.ReadOnly() {
		http.Error(w, "Fleet archive review requires a writable candidate", http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	confirm := ""
	if r.Method == http.MethodPost {
		var input struct {
			Confirm string `json:"confirm_sha256"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		if dec.Decode(&input) != nil || len(input.Confirm) != 64 || dec.Decode(new(any)) != io.EOF {
			http.Error(w, "expected a review checksum", http.StatusBadRequest)
			return
		}
		confirm = input.Confirm
	}
	s.settingsApplyMu.Lock()
	defer s.settingsApplyMu.Unlock()
	cfg := s.ConfigSnapshot()
	if !cfg.RequireAuth || cfg.AuthToken == "" {
		http.Error(w, "Fleet archive review requires administrator authentication", http.StatusForbidden)
		return
	}
	store := fleet.Store{Dir: cfg.DataDir}
	plan, err := store.ReadRepullPlan()
	if err != nil || plan == nil {
		http.Error(w, "candidate plan unavailable", http.StatusConflict)
		return
	}
	promote := r.URL.Path == fleetRepullPromotePath
	if plan.Promoted != "" {
		if promote && confirm == plan.Promoted {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Error(w, "Fleet candidate already promoted", http.StatusConflict)
		return
	}
	ready, err := s.inspectFleetRepull(ctx, store, *plan)
	if err != nil || !ready.Ready {
		http.Error(w, "Fleet inventories are incomplete", http.StatusConflict)
		return
	}
	apply := confirm
	if promote {
		apply = ""
	}
	review, err := s.reviewFleetArchive(ctx, local, store, *plan, ready, apply)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if promote {
		if !review.Applied || review.Digest != confirm {
			http.Error(w, "candidate archive review changed", http.StatusConflict)
			return
		}
		dir := filepath.Join(cfg.DataDir, "fleet-repull", plan.Key())
		if err := writeFleetJSON(filepath.Join(dir, "promoted.json"), confirm); err != nil {
			http.Error(w, "could not save candidate promotion", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(review)
}

func (s *Server) reviewFleetArchive(ctx context.Context, local *db.DB, store fleet.Store, plan fleet.RepullPlan, ready fleetRepullReadiness, confirm string) (review fleetArchiveReview, retErr error) {
	var config fleetArchiveConfig
	data, err := os.ReadFile(filepath.Join(store.Dir, "fleet-repull-archive.json"))
	if err != nil || json.Unmarshal(data, &config) != nil || !filepath.IsAbs(config.Baseline) {
		return review, errors.New("candidate archive review configuration unavailable")
	}
	original, err := os.Stat(config.Baseline)
	if err != nil {
		return review, errors.New("baseline archive unavailable")
	}
	candidate, err := os.Stat(local.Path())
	if err != nil || os.SameFile(original, candidate) {
		return review, errors.New("candidate and baseline must be separate archives")
	}
	aliases, err := s.machineAliases(ctx)
	if err != nil {
		return review, err
	}
	machines := make(map[string]int)
	for device := range plan.Devices {
		machines[fleetMachineKey(device, aliases)]++
	}
	for i, root := range config.Roots {
		valid := false
		for _, expected := range plan.Devices[root.Device][root.Provider] {
			if sameFleetRoots([]string{expected}, []string{root.Remote}) {
				valid = true
			}
		}
		machine := fleetMachineKey(root.Device, aliases)
		if !valid || filepath.Clean(root.Archive) == filepath.VolumeName(root.Archive)+string(filepath.Separator) ||
			!filepath.IsAbs(root.Archive) || machines[machine] != 1 {
			return review, errors.New("archive root requires an unambiguous verified device and source")
		}
		config.Roots[i].Device = machine
	}
	inventory, err := loadFleetArchiveInventories(ctx, store.Dir, plan, ready)
	if err != nil {
		return review, err
	}
	baseline, err := db.OpenReadOnly(ctx, config.Baseline)
	if err != nil {
		return review, errors.New("baseline archive cannot be opened read-only")
	}
	defer baseline.Close()
	if confirm == "" {
		review, err = compareFleetArchives(ctx, baseline.Reader(), local.Reader(), config.Roots, inventory, plan.Generation)
		if err != nil {
			return review, err
		}
		var applied string
		err = local.Reader().QueryRowContext(ctx, "SELECT value FROM stats WHERE key=?", "fleet_repull_review").Scan(&applied)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return review, err
		}
		review.Applied = applied == review.Digest
		return review, nil
	}
	var integrity string
	if err := local.Reader().QueryRowContext(ctx, "PRAGMA quick_check").Scan(&integrity); err != nil || integrity != "ok" {
		return review, errors.New("candidate failed SQLite quick_check")
	}
	err = local.Update(ctx, func(tx *sql.Tx) error {
		var err error
		review, err = compareFleetArchives(ctx, baseline.Reader(), tx, config.Roots, inventory, plan.Generation)
		if err != nil {
			return err
		}
		if review.Digest != confirm {
			return errors.New("archive review changed")
		}
		for _, row := range review.Retire {
			_, err := tx.ExecContext(ctx, `UPDATE sessions SET deleted_at=strftime('%Y-%m-%dT%H:%M:%fZ','now'),
				deletion_cause=?, local_modified_at=strftime('%Y-%m-%dT%H:%M:%fZ','now')
				WHERE id=? AND deleted_at IS NULL`, fleetRetiredCause, row.ID)
			if err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO stats(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value",
			"fleet_repull_review", confirm)
		return err
	})
	if err != nil {
		return review, err
	}
	review.Applied = true
	return review, nil
}
