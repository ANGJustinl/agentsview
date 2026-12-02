package server

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/agentsview/internal/fleet"
	"go.kenn.io/agentsview/internal/parser"
)

const fleetCheckin = "/api/v1/fleet/checkin"

// WithHostedFleet adds personal device control to an official hosted Hub.
func WithHostedFleet(store func(context.Context) fleet.Store) Option {
	return func(s *Server) { s.hostedFleet = store }
}

func (s *Server) fleetStore(ctx context.Context) fleet.Store {
	if s.hostedFleet != nil {
		return s.hostedFleet(ctx)
	}
	return fleet.Store{Dir: s.ConfigSnapshot().DataDir}
}

func (s *Server) fleetDeviceMachine(id string, aliases map[string]string) string {
	if s.hostedFleet != nil {
		return "raw-device:" + hex.EncodeToString([]byte(id))
	}
	return fleetMachineKey(id, aliases)
}

type fleetDevice struct {
	fleet.Device
	MachineIDs             []string         `json:"machine_ids" doc:"Archive machine keys for matching session.machine or a hosted session's source_machines"`
	Collection             fleet.Collection `json:"collection"`
	Policy                 fleet.Policy     `json:"policy"`
	ImageProjectionUpgrade bool             `json:"image_projection_upgrade,omitempty"`
}

type fleetDevicesOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         struct {
		Devices         []fleetDevice   `json:"devices"`
		Providers       []fleetProvider `json:"providers"`
		ControlWritable bool            `json:"control_writable,omitempty"`
	}
}

func fleetMachineKey(key string, aliases map[string]string) string {
	if canonical := aliases[key]; canonical != "" {
		return canonical
	}
	return key
}

func (s *Server) registerFleetDevicesRoute() {
	group := huma.NewGroup(s.api, "/api/v1/fleet")
	configureRouteGroup(group, "Fleet")
	s.get(group, "/devices", "List fleet devices and their session machine keys", s.getFleetDevices)
	s.put(group, "/devices/{id}/collection", "Set a device collection policy", s.putFleetCollection)
}

func (s *Server) getFleetDevices(ctx context.Context, _ *emptyInput) (*fleetDevicesOutput, error) {
	cfg := s.ConfigSnapshot()
	store := s.fleetStore(ctx)
	state, err := store.Snapshot()
	if err != nil {
		return nil, serverError(err)
	}
	out := &fleetDevicesOutput{CacheControl: "no-store"}
	out.Body.ControlWritable = s.hostedFleet != nil || !s.db.ReadOnly()
	var ingestion map[string]map[string]fleet.IngestionStatus
	if store.LoadIngestion != nil {
		ingestion, err = store.LoadIngestion()
		if err != nil {
			return nil, serverError(err)
		}
	}
	plan, err := store.ReadRepullPlan()
	if err != nil {
		return nil, serverError(err)
	}
	allowed := s.fleetProviderAllowed()
	out.Body.Providers = s.fleetProviderCatalog(s.ConfigSnapshot().DisabledAgents)
	if len(state.Devices) == 0 {
		return out, nil
	}
	aliases, err := s.machineAliases(ctx)
	if err != nil {
		return nil, serverError(err)
	}
	keys := make(map[string][]string)
	for alias, canonical := range aliases {
		keys[canonical] = append(keys[canonical], alias)
	}
	for _, device := range state.Devices {
		if store.LoadIngestion != nil {
			device.Ingestion = ingestion[device.ID]
		}
		if device.Sync == "syncing" && time.Since(device.LastSeen) > 2*time.Minute {
			device.Sync = "unknown"
		}
		id := s.fleetDeviceMachine(device.ID, aliases)
		ids := append([]string{id}, keys[id]...)
		slices.Sort(ids)
		selection, policy := state.Policy(device.ID, allowed, cfg.FleetUploadEmbeddedImages)
		if plan != nil {
			policy = plan.Apply(device.ID, policy)
		}
		needsUpgrade := device.Collector && device.ImageProjection != parser.FleetImageProjection &&
			!policy.UploadEmbeddedImages && slices.ContainsFunc(policy.Providers, func(provider string) bool {
			return parser.FleetProjectsImages(parser.AgentType(provider))
		})
		out.Body.Devices = append(out.Body.Devices, fleetDevice{
			Device: device, MachineIDs: slices.Compact(ids), Collection: selection,
			Policy: policy, ImageProjectionUpgrade: needsUpgrade,
		})
	}
	slices.SortFunc(out.Body.Devices, func(a, b fleetDevice) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

func (s *Server) registerFleet() {
	s.mux.HandleFunc("GET "+fleet.ImageRequestsPath, s.fleetImageHTTP)
	s.mux.HandleFunc("POST "+fleet.ImageResultPath, s.fleetImageHTTP)
	if s.hostedFleet == nil {
		s.fleetImportWake = make(chan struct{}, 1)
		s.mux.HandleFunc("GET "+fleet.RepullStatusPath, s.fleetRepullStatus)
		s.mux.HandleFunc("GET "+fleetRepullArchivePath, s.fleetRepullArchive)
		s.mux.HandleFunc("POST "+fleetRepullArchivePath, s.fleetRepullArchive)
		s.mux.HandleFunc("POST "+fleetRepullPromotePath, s.fleetRepullArchive)
		s.mux.HandleFunc("POST "+fleet.CollectionPath, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Has("upload") {
				s.receiveFleetChunk(w, r)
				return
			}
			s.receiveFleetCollection(w, r)
		})
	}
	for _, path := range []string{"GET /api/v1/fleet/batches", "POST /api/v1/fleet/batches", "POST /api/v1/fleet/report-requests", "POST " + fleetCheckin} {
		s.mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			store := s.fleetStore(r.Context())
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == fleetCheckin {
				if r.Method != "POST" {
					w.WriteHeader(405)
					return
				}
				id := r.Header.Get("X-Device-ID")
				if s.db.ReadOnly() && s.hostedFleet == nil {
					w.WriteHeader(403)
					return
				}
				var report fleet.Report
				if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&report) != nil {
					w.WriteHeader(400)
					return
				}
				job, err := store.CheckIn(id, report)
				if err != nil {
					http.Error(w, "invalid or unsaved report", 409)
					return
				}
				response := map[string]any{"job": job, "codex_enabled": false}
				if report.Collector {
					state, err := store.Snapshot()
					if err != nil {
						w.WriteHeader(500)
						return
					}
					allowed := s.fleetProviderAllowed()
					_, policy := state.Policy(id, allowed, s.ConfigSnapshot().FleetUploadEmbeddedImages)
					plan, err := store.ReadRepullPlan()
					if err != nil {
						http.Error(w, "invalid Fleet repull plan", http.StatusServiceUnavailable)
						return
					}
					if plan != nil {
						policy = plan.Apply(id, policy)
						response["repull"] = policy.Repull
					}
					response["policy"] = policy
				}
				_ = json.NewEncoder(w).Encode(response)
				return
			}
			if r.Method == "POST" && r.URL.Path == "/api/v1/fleet/report-requests" {
				if s.db.ReadOnly() && s.hostedFleet == nil {
					w.WriteHeader(403)
					return
				}
				var body struct {
					Devices []string `json:"devices"`
				}
				if json.NewDecoder(http.MaxBytesReader(w, r.Body, 32768)).Decode(&body) != nil || store.RequestReport(body.Devices) != nil {
					w.WriteHeader(400)
					return
				}
				w.WriteHeader(204)
				return
			}
			if r.Method == "POST" && r.URL.Path == "/api/v1/fleet/batches" {
				if s.db.ReadOnly() && s.hostedFleet == nil {
					w.WriteHeader(403)
					return
				}
				var body struct {
					ID      string   `json:"id"`
					Version string   `json:"version"`
					Devices []string `json:"devices"`
				}
				if json.NewDecoder(http.MaxBytesReader(w, r.Body, 32768)).Decode(&body) != nil || len(body.ID) < 1 || len(body.ID) > 100 {
					w.WriteHeader(400)
					return
				}
				batch, err := store.Queue(body.ID, body.Version, body.Devices)
				if err != nil {
					http.Error(w, "batch rejected", 400)
					return
				}
				_ = json.NewEncoder(w).Encode(batch)
				return
			}
			if r.Method != "GET" {
				w.WriteHeader(405)
				return
			}
			state, err := store.Snapshot()
			if err != nil {
				w.WriteHeader(500)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"batches": state.Batches})
		})
	}
}
