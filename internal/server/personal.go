package server

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

var businessPages = []string{"sessions", "desk", "usage", "activity", "recall", "pinned", "quality", "friction", "trash", "recent-edits", "data"}

type personalSettings struct {
	Pages     []string `json:"pages"`
	Providers []string `json:"providers"`
}

type personalSettingsOutput struct {
	personalSettings
	ControlWritable bool `json:"control_writable,omitempty"`
}

func (s *Server) registerPersonalRoutes() {
	s.registerFleet()
	s.registerFleetDevicesRoute()
	s.registerSessionControl()
	// Always registered: personalGate maps desk/facets to the "desk" page,
	// so the counts follow the same per-request rule as /desk itself.
	s.registerDeskFacetsRoute()
	group := huma.NewGroup(s.api, "/api/v1/personal")
	s.get(group, "/settings", "Get instance page and provider policy", s.getPersonal)
	s.put(group, "/settings", "Apply instance page and provider policy", s.putPersonal)
}

func (s *Server) registerDeskFacetsRoute() {
	group := huma.NewGroup(s.api, "/api/v1/personal/desk")
	configureRouteGroup(group, "Personal")
	s.get(group, "/facets", "Count visible sessions for the personal desk filters", s.getDeskFacets)
}

type deskFacetsInput struct {
	Agent   string `query:"agent" doc:"Agent selector for machine counts"`
	Machine string `query:"machine" doc:"Machine ID, alias or unique display label for agent counts"`
	Project string `query:"project" doc:"Exact session project for both counts"`
}

func (s *Server) getDeskFacets(ctx context.Context, in *deskFacetsInput) (*jsonOutput[db.DeskFacets], error) {
	machine, err := db.ResolveMachineFilter(ctx, s.db, in.Machine)
	if err != nil {
		return nil, serverError(err)
	}
	facets, err := s.db.GetDeskFacets(ctx, in.Agent, machine, in.Project)
	if err != nil {
		return nil, serverError(err)
	}
	return &jsonOutput[db.DeskFacets]{Body: facets}, nil
}

func sortedAgentSet(agents []parser.AgentType) []parser.AgentType {
	ordered := slices.Clone(agents)
	slices.Sort(ordered)
	return slices.Compact(ordered)
}

func (s *Server) getPersonal(context.Context, *emptyInput) (*jsonOutput[personalSettingsOutput], error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	pages := s.cfg.PersonalPages
	if pages == nil {
		pages = businessPages
	}
	out := personalSettings{Pages: append([]string{}, pages...), Providers: []string{}}
	for _, def := range parser.Registry {
		if !def.FileBased && def.EnvVar == "" {
			continue
		}
		if !slices.Contains(s.cfg.DisabledAgents, def.Type) {
			out.Providers = append(out.Providers, string(def.Type))
		}
	}
	return &jsonOutput[personalSettingsOutput]{Body: personalSettingsOutput{
		personalSettings: out, ControlWritable: s.hostedFleet != nil || !s.db.ReadOnly(),
	}}, nil
}

func (s *Server) putPersonal(ctx context.Context, in *struct{ Body personalSettings }) (*jsonOutput[personalSettingsOutput], error) {
	if s.db.ReadOnly() && s.hostedFleet == nil {
		return nil, apiError(http.StatusForbidden, "archive is read-only")
	}
	if in.Body.Pages == nil || in.Body.Providers == nil {
		return nil, apiError(400, "expected pages and providers arrays")
	}
	for _, page := range in.Body.Pages {
		if !slices.Contains(businessPages, page) {
			return nil, apiError(400, "unknown page")
		}
	}
	for _, provider := range in.Body.Providers {
		valid := false
		for _, def := range parser.Registry {
			if string(def.Type) == provider {
				valid = true
				break
			}
		}
		if !valid {
			return nil, apiError(400, "unknown provider")
		}
	}
	s.settingsApplyMu.Lock()
	defer s.settingsApplyMu.Unlock()
	disabled := config.DisabledOutside(in.Body.Providers)
	current := s.ConfigSnapshot()
	s.stopFleetImport("", func(provider string) bool {
		agent := parser.AgentType(provider)
		return slices.Contains(current.DisabledAgents, agent) != slices.Contains(disabled, agent)
	})
	s.mu.Lock()
	prev := s.cfg.PersonalPages
	previousDisabled := slices.Clone(s.cfg.DisabledAgents)
	workSetChanged := false
	for _, feature := range []string{"friction", "recall", "usage", "activity"} {
		if s.cfg.PageEnabled(feature) != slices.Contains(in.Body.Pages, feature) {
			workSetChanged = true
		}
	}
	providersChanged := !slices.Equal(sortedAgentSet(s.cfg.DisabledAgents), sortedAgentSet(disabled))
	patch := map[string]any{"personal_pages": in.Body.Pages, "personal_providers": in.Body.Providers, "disabled_agents": disabled}
	rollback := s.ingestionRollbackLocked(patch)
	err := s.cfg.SaveSettings(patch)
	s.mu.Unlock()
	if err != nil {
		return nil, internalError("save personal settings", err)
	}
	if len(rollback) > 0 {
		previous := rollback["disabled_agents"]
		var enabled []string
		if old, ok := previous.([]parser.AgentType); ok {
			for _, def := range parser.Registry {
				if !slices.Contains(old, def.Type) {
					enabled = append(enabled, string(def.Type))
				}
			}
		}
		rollback["personal_providers"] = append([]string{}, enabled...)
		rollback["personal_pages"] = prev
	}
	if err = s.applyIngestionSettings(ctx, rollback); err != nil {
		return nil, err
	}
	if providersChanged {
		if err := s.invalidateFleetProviders(ctx, previousDisabled); err != nil {
			return nil, internalError("saved settings; could not invalidate the fleet policy", err)
		}
	}
	if !slices.Contains(in.Body.Pages, "friction") || !slices.Contains(in.Body.Pages, "recall") {
		s.drainFrictionWork()
	}
	if !slices.Contains(in.Body.Pages, "usage") && !slices.Contains(in.Body.Pages, "activity") {
		if cache, ok := s.db.(interface{ DisableUsageCacheBackfill() }); ok {
			cache.DisableUsageCacheBackfill()
		}
	}
	if s.restartSupported() && (workSetChanged || providersChanged) {
		if err = s.restartDaemon(ctx, s.ConfigSnapshot()); err != nil {
			return nil, internalError("policy saved; daemon restart required", err)
		}
	}
	if s.broadcaster != nil {
		s.broadcaster.Emit("personal_settings")
	}
	return s.getPersonal(ctx, &emptyInput{})
}

func requiredPersonalPage(path string) string {
	// Settings stays accessible even when the separate Data page is disabled.
	if isMaintenancePath(path) || path == "/api/v1/data/compact" {
		return ""
	}
	head, _, _ := strings.Cut(strings.Trim(path, "/"), "/")
	if head == "token-usage" {
		return "usage"
	}
	if slices.Contains(businessPages, head) {
		return head
	}
	api, ok := strings.CutPrefix(path, "/api/v1/")
	if !ok {
		return ""
	}
	resource, rest, _ := strings.Cut(api, "/")
	switch resource {
	case "personal":
		if rest == "desk/facets" {
			return "desk"
		}
	case "sessions":
		_, operation, _ := strings.Cut(rest, "/")
		switch operation {
		case "pins":
			return "pinned"
		case "restore", "permanent":
			return "trash"
		}
		if strings.HasPrefix(operation, "pin-references/") || (strings.HasPrefix(operation, "messages/") && strings.HasSuffix(operation, "/pin")) {
			return "pinned"
		}
	case "insights":
		return "recall"
	case "usage", "activity", "recall", "friction", "trash", "recent-edits", "data":
		return resource
	case "pins":
		return "pinned"
	case "analytics":
		if strings.HasPrefix(api, "analytics/signals") || strings.HasPrefix(api, "analytics/signal-sessions") {
			return "quality"
		}
	}
	return ""
}

func (s *Server) personalGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := requiredPersonalPage(r.URL.Path)
		if r.URL.Path == "/" && (r.Method == "GET" || r.Method == "HEAD") {
			s.mu.RLock()
			configured := s.cfg.PersonalPages != nil
			pages := append([]string{}, s.cfg.PersonalPages...)
			s.mu.RUnlock()
			if configured && !slices.Contains(pages, "sessions") {
				dest := "settings"
				for _, candidate := range businessPages {
					if slices.Contains(pages, candidate) {
						dest = candidate
						break
					}
				}
				http.Redirect(w, r, strings.TrimRight(s.basePath, "/")+"/"+dest, http.StatusTemporaryRedirect)
				return
			}
		}
		if page == "" && strings.HasPrefix(r.URL.Path, "/api/v1/sessions") {
			s.mu.RLock()
			reading := s.cfg.PageEnabled("sessions") || s.cfg.PageEnabled("desk")
			s.mu.RUnlock()
			if !reading {
				http.NotFound(w, r)
				return
			}
		}
		if page != "" {
			s.mu.RLock()
			allow := s.cfg.PersonalPages == nil || slices.Contains(s.cfg.PersonalPages, page)
			s.mu.RUnlock()
			if !allow {
				http.NotFound(w, r)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
