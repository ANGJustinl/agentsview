package config

import (
	"go.kenn.io/agentsview/internal/parser"
	"slices"
)

func DisabledOutside(enabled []string) []parser.AgentType {
	disabled := []parser.AgentType{}
	for _, provider := range parser.Registry {
		if !provider.FileBased && provider.EnvVar == "" {
			continue
		}
		if !slices.Contains(enabled, string(provider.Type)) {
			disabled = append(disabled, provider.Type)
		}
	}
	return disabled
}

func (c Config) PageEnabled(name string) bool {
	return c.PersonalPages == nil || slices.Contains(c.PersonalPages, name)
}
