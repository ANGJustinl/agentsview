package fleet

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"time"
)

type Device struct {
	ID              string                     `json:"id"`
	Name            string                     `json:"name"`
	Version         string                     `json:"version"`
	LastSeen        time.Time                  `json:"last_seen_at"`
	Uptime          int64                      `json:"uptime_seconds"`
	Sync            string                     `json:"sync_status"`
	Requested       *time.Time                 `json:"report_requested_at,omitempty"`
	Collector       bool                       `json:"managed_collection"`
	ImageProjection int                        `json:"image_projection,omitempty"`
	Supported       []string                   `json:"supported_providers,omitempty"`
	Applied         string                     `json:"applied_policy,omitempty"`
	LastSync        *time.Time                 `json:"last_sync_at,omitempty"`
	Outcome         string                     `json:"last_sync_status,omitempty"`
	Ingestion       map[string]IngestionStatus `json:"ingestion,omitempty"`
}

type IngestionStatus struct {
	Status      string     `json:"status"`
	At          time.Time  `json:"at"`
	AcceptedAt  *time.Time `json:"accepted_at,omitempty"`
	PublishedAt *time.Time `json:"published_at,omitempty"`
}

func (s Store) RecordIngestion(id, provider, status string) error {
	lock.Lock()
	defer lock.Unlock()
	state, err := s.load()
	if err != nil {
		return err
	}
	device, ok := state.Devices[id]
	if !ok {
		return ErrDeviceUnknown
	}
	if device.Ingestion == nil {
		device.Ingestion = make(map[string]IngestionStatus)
	}
	device.Ingestion[provider] = IngestionStatus{Status: status, At: time.Now().UTC()}
	state.Devices[id] = device
	return s.save(state)
}

type Batch struct {
	ID      string            `json:"id"`
	Version string            `json:"version"`
	Devices map[string]string `json:"devices"`
}
type State struct {
	Devices    map[string]Device           `json:"devices"`
	Batches    []Batch                     `json:"batches"`
	Collection map[string]collectionConfig `json:"collection,omitempty"`
}
type Identity struct {
	Name   string `json:"name"`
	Digest string `json:"token_sha256"`
}
type Report struct {
	Version         string   `json:"version"`
	Uptime          int64    `json:"uptime_seconds"`
	Sync            string   `json:"sync_status"`
	Batch           string   `json:"batch_id"`
	Result          string   `json:"result"`
	Collector       bool     `json:"managed_collection,omitempty"`
	ImageProjection int      `json:"image_projection,omitempty"`
	Supported       []string `json:"supported_providers,omitempty"`
	Applied         string   `json:"applied_policy,omitempty"`
}
type Job struct {
	Batch   string `json:"batch_id"`
	Version string `json:"version"`
}

var lock sync.Mutex
var versionPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

func ValidVersion(version string) bool { return versionPattern.MatchString(version) }

type Store struct {
	Dir string
	// Bind these operations to the caller's context when using a hosted store.
	LoadState      func() (State, error)
	SaveState      func(State) error
	LoadIdentities func() (map[string]Identity, error)
	LoadIngestion  func() (map[string]map[string]IngestionStatus, error)
}

// Enrolled reads the current device identities, including revocations since
// a control stream was opened. Historical check-ins do not grant access.
func (s Store) Enrolled(ctx context.Context) (map[string]Identity, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.identities()
}

func (s Store) identities() (map[string]Identity, error) {
	if s.LoadIdentities != nil {
		return s.LoadIdentities()
	}
	data, err := os.ReadFile(filepath.Join(s.Dir, "fleet-identities.json"))
	identities := map[string]Identity{}
	if errors.Is(err, os.ErrNotExist) {
		return identities, nil
	}
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(data, &identities)
	return identities, err
}
func (s Store) Authorized(id, token string) bool {
	if len(token) < 32 {
		return false
	}
	identities, err := s.identities()
	if err != nil {
		return false
	}
	identity, ok := identities[id]
	if !ok {
		return false
	}
	hash := sha256.Sum256([]byte(token))
	expected, err := hex.DecodeString(identity.Digest)
	return err == nil && subtle.ConstantTimeCompare(expected, hash[:]) == 1
}
func (s Store) load() (State, error) {
	state := State{Devices: map[string]Device{}, Batches: []Batch{}}
	if s.LoadState != nil {
		return s.LoadState()
	}
	data, err := os.ReadFile(filepath.Join(s.Dir, "fleet-state.json"))
	if err == nil {
		err = json.Unmarshal(data, &state)
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return state, err
}
func (s Store) save(state State) error {
	if s.SaveState != nil {
		return s.SaveState(state)
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.Dir, ".fleet-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp.Name(), filepath.Join(s.Dir, "fleet-state.json"))
}
func (s Store) Snapshot() (State, error) {
	lock.Lock()
	defer lock.Unlock()
	state, err := s.load()
	if err != nil {
		return state, err
	}
	ids, err := s.identities()
	if err != nil {
		return state, err
	}
	for id := range state.Devices {
		if _, enrolled := ids[id]; !enrolled {
			delete(state.Devices, id)
		}
	}
	for id, identity := range ids {
		if _, exists := state.Devices[id]; !exists {
			state.Devices[id] = Device{ID: id, Name: identity.Name, Sync: "never_reported"}
		}
	}
	return state, nil
}
func (s Store) RequestReport(devices []string) error {
	lock.Lock()
	defer lock.Unlock()
	ids, err := s.identities()
	if err != nil {
		return err
	}
	state, err := s.load()
	if err != nil {
		return err
	}
	if len(devices) == 0 {
		return errors.New("no devices selected")
	}
	now := time.Now().UTC()
	for _, id := range devices {
		identity, ok := ids[id]
		if !ok {
			return errors.New("unenrolled device")
		}
		device := state.Devices[id]
		device.ID = id
		device.Name = identity.Name
		device.Requested = &now
		state.Devices[id] = device
	}
	return s.save(state)
}
func (s Store) Queue(id, version string, devices []string) (Batch, error) {
	lock.Lock()
	defer lock.Unlock()
	if !ValidVersion(version) || len(devices) == 0 {
		return Batch{}, errors.New("invalid batch")
	}
	state, err := s.load()
	if err != nil {
		return Batch{}, err
	}
	identities, err := s.identities()
	if err != nil {
		return Batch{}, err
	}
	batch := Batch{ID: id, Version: version, Devices: map[string]string{}}
	for _, device := range devices {
		if _, ok := identities[device]; !ok {
			return Batch{}, errors.New("unenrolled device")
		}
		batch.Devices[device] = "queued"
		if state.Devices[device].Version == version {
			batch.Devices[device] = "succeeded"
		}
	}
	for _, prior := range state.Batches {
		if prior.ID == id {
			if prior.Version != version || len(prior.Devices) != len(batch.Devices) {
				return Batch{}, errors.New("conflicting batch ID")
			}
			for device := range batch.Devices {
				if _, ok := prior.Devices[device]; !ok {
					return Batch{}, errors.New("conflicting batch devices")
				}
			}
			return prior, nil
		}
	}
	state.Batches = append(state.Batches, batch)
	return batch, s.save(state)
}
func (s Store) CheckIn(id string, report Report) (*Job, error) {
	lock.Lock()
	defer lock.Unlock()
	identities, err := s.identities()
	if err != nil {
		return nil, err
	}
	identity, ok := identities[id]
	if !ok {
		return nil, errors.New("unenrolled device")
	}
	if report.Uptime < 0 || !ValidVersion(report.Version) || !slices.Contains([]string{"idle", "syncing", "skipped", "failed", "succeeded", "paused"}, report.Sync) {
		return nil, errors.New("invalid report")
	}
	state, err := s.load()
	if err != nil {
		return nil, err
	}
	device := state.Devices[id]
	now := time.Now().UTC()
	device.ID, device.Name = id, identity.Name
	device.Version, device.LastSeen, device.Uptime, device.Sync = report.Version, now, report.Uptime, report.Sync
	device.Collector = report.Collector
	device.ImageProjection = report.ImageProjection
	device.Supported = slices.Clone(report.Supported)
	if !report.Collector {
		device.Applied = ""
	} else if report.Applied != "" {
		device.Applied = report.Applied
	}
	if report.Batch == "" {
		device.Requested = nil
		if slices.Contains([]string{"succeeded", "failed", "skipped"}, report.Sync) {
			device.LastSync, device.Outcome = &now, report.Sync
		}
	}
	state.Devices[id] = device
	if report.Batch != "" {
		matched := false
		for _, batch := range state.Batches {
			if batch.ID != report.Batch {
				continue
			}
			if batch.Devices[id] != "issued" && batch.Devices[id] != report.Result {
				return nil, errors.New("job was not issued")
			}
			if !slices.Contains([]string{"failed", "rolled_back", "succeeded"}, report.Result) || report.Result == "succeeded" && report.Version != batch.Version {
				return nil, errors.New("invalid update outcome")
			}
			batch.Devices[id] = report.Result
			matched = true
			break
		}
		if !matched {
			return nil, errors.New("unknown job")
		}
	}
	var job *Job
	if report.Sync == "idle" && report.Batch == "" {
		for _, batch := range state.Batches {
			status := batch.Devices[id]
			if status != "queued" && status != "issued" {
				continue
			}
			if report.Version == batch.Version {
				batch.Devices[id] = "succeeded"
				continue
			}
			batch.Devices[id] = "issued"
			job = &Job{Batch: batch.ID, Version: batch.Version}
			break
		}
	}
	return job, s.save(state)
}
