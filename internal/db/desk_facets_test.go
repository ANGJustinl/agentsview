package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeskFacets(t *testing.T) {
	d := testDB(t)
	_, err := d.getWriter().ExecContext(t.Context(), `INSERT INTO sessions
		(id, project, machine, agent, message_count, user_message_count, relationship_type, is_automated, deleted_at)
		VALUES
		('a', 'alpha', 'desktop', 'codex', 5, 3, '', false, NULL),
		('b', 'alpha', 'desktop', 'codex', 4, 2, '', false, NULL),
		('c', 'alpha', 'desktop', 'claude', 4, 2, '', false, NULL),
		('d', 'alpha', 'laptop', 'claude', 4, 2, 'continuation', false, NULL),
		('e', 'beta', 'laptop', 'codex', 4, 2, '', false, NULL),
		('empty', 'alpha', 'desktop', 'codex', 0, 0, '', false, NULL),
		('one-shot', 'alpha', 'desktop', 'codex', 3, 1, '', false, NULL),
		('automated', 'alpha', 'desktop', 'claude', 6, 3, '', true, NULL),
		('child', 'alpha', 'desktop', 'codex', 4, 2, 'subagent', false, NULL),
		('fork', 'alpha', 'desktop', 'claude', 5, 3, 'fork', false, NULL),
		('trashed', 'alpha', 'desktop', 'claude', 4, 2, '', false, '2026-01-02T00:00:00Z')`)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, agent, machine, project string
		agents, machines, projects    []deskCount
	}{
		{"unfiltered", "", "", "",
			[]deskCount{{"claude", 2}, {"codex", 3}}, []deskCount{{"desktop", 3}, {"laptop", 2}},
			[]deskCount{{"alpha", 4}, {"beta", 1}}},
		{"each ignores itself", "claude", "desktop", "alpha",
			[]deskCount{{"claude", 1}, {"codex", 2}}, []deskCount{{"desktop", 1}, {"laptop", 1}},
			[]deskCount{{"alpha", 1}}},
		{"multiple IDs", "codex,claude", "desktop,laptop", "alpha",
			[]deskCount{{"claude", 2}, {"codex", 2}}, []deskCount{{"desktop", 3}, {"laptop", 1}},
			[]deskCount{{"alpha", 4}, {"beta", 1}}},
		{"no matching agent", "missing", "desktop", "alpha",
			[]deskCount{{"claude", 1}, {"codex", 2}}, []deskCount{}, []deskCount{}},
		{"no matching project", "", "", "missing", []deskCount{}, []deskCount{},
			[]deskCount{{"alpha", 4}, {"beta", 1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facets, err := d.GetDeskFacets(t.Context(), tc.agent, tc.machine, tc.project)
			require.NoError(t, err)
			assert.Equal(t, tc.agents, counts(facets.Agents))
			assert.Equal(t, tc.machines, counts(facets.Machines))
			assert.Equal(t, tc.projects, counts(facets.Projects))
		})
	}
}

// deskCount drops the activity time so the count cases stay readable.
type deskCount struct {
	Name         string
	SessionCount int
}

func counts(facets []DeskFacet) []deskCount {
	out := make([]deskCount, 0, len(facets))
	for _, f := range facets {
		out = append(out, deskCount{f.Name, f.SessionCount})
	}
	return out
}

func TestDeskFacetsLastActive(t *testing.T) {
	d := testDB(t)
	_, err := d.getWriter().ExecContext(t.Context(), `INSERT INTO sessions
		(id, project, machine, agent, message_count, user_message_count, relationship_type, is_automated, started_at, ended_at)
		VALUES
		('a', 'alpha', 'desktop', 'codex', 5, 3, '', false, '2026-01-01T00:00:00Z', '2026-01-03T00:00:00Z'),
		('b', 'beta', 'desktop', 'codex', 5, 3, '', false, '2026-01-05T00:00:00Z', ''),
		('c', 'alpha', 'desktop', 'claude', 5, 3, '', false, '2026-01-02T00:00:00Z', '2026-01-02T01:00:00Z')`)
	require.NoError(t, err)
	facets, err := d.GetDeskFacets(t.Context(), "codex", "", "")
	require.NoError(t, err)
	assert.Equal(t, []DeskFacet{
		{Name: "claude", SessionCount: 1, LastActiveAt: "2026-01-02T01:00:00Z"},
		{Name: "codex", SessionCount: 2, LastActiveAt: "2026-01-05T00:00:00Z"},
	}, facets.Agents)
	// A session with no end falls back to its start.
	assert.Equal(t, []DeskFacet{
		{Name: "alpha", SessionCount: 1, LastActiveAt: "2026-01-03T00:00:00Z"},
		{Name: "beta", SessionCount: 1, LastActiveAt: "2026-01-05T00:00:00Z"},
	}, facets.Projects)
	for _, m := range facets.Machines {
		assert.Empty(t, m.LastActiveAt)
	}
}
