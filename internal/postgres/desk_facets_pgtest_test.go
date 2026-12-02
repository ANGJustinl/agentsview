//go:build pgtest

package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestPostgresDeskFacets(t *testing.T) {
	t.Parallel()
	dsn := testPGStoreURL(t)
	ensureStoreSchema(t, dsn)
	store, err := NewStore(t.Context(), dsn, testSchema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.pg.ExecContext(t.Context(), `INSERT INTO sessions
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
	facets, err := store.GetDeskFacets(t.Context(), "claude", "desktop", "alpha")
	require.NoError(t, err)
	assert.Equal(t, []db.DeskFacet{{Name: "claude", SessionCount: 1}, {Name: "codex", SessionCount: 2}}, pgCounts(facets.Agents))
	assert.Equal(t, []db.DeskFacet{{Name: "desktop", SessionCount: 1}, {Name: "laptop", SessionCount: 1}}, pgCounts(facets.Machines))
	assert.Equal(t, []db.DeskFacet{{Name: "alpha", SessionCount: 1}}, pgCounts(facets.Projects))
}

func TestHostedDeskFacetsCountSharedSessionOnce(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	p := hostedMachineOutcome("shared session")
	result := &p.Outcome.Results[0].Result
	result.Messages = append(result.Messages, parser.ParsedMessage{
		Ordinal: 2, Role: parser.RoleUser, Content: "follow-up", Timestamp: result.Session.EndedAt,
	})
	for _, device := range []string{"a", "b"} {
		m, _ := f.accept(t, device, "capture-"+device, "")
		require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, p))
	}
	_, err := f.runtime.ExecContext(t.Context(), `INSERT INTO sessions
		(id, project, machine, agent, message_count, user_message_count)
		VALUES ('legacy-session', 'synthetic', 'laptop', 'claude', 4, 2)`)
	require.NoError(t, err)
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	facets, err := h.GetDeskFacets(t.Context(), "", "raw-device:61,raw-device:62", "synthetic")
	require.NoError(t, err)
	assert.Equal(t, []db.DeskFacet{{Name: "codex", SessionCount: 1}}, pgCounts(facets.Agents))
	assert.Equal(t, []db.DeskFacet{
		{Name: "laptop", SessionCount: 1}, {Name: "raw-device:61", SessionCount: 1}, {Name: "raw-device:62", SessionCount: 1},
	}, pgCounts(facets.Machines))
	assert.Equal(t, []db.DeskFacet{{Name: "synthetic", SessionCount: 1}}, pgCounts(facets.Projects))
}

// pgCounts drops the activity time, which the count assertions ignore.
func pgCounts(facets []db.DeskFacet) []db.DeskFacet {
	out := make([]db.DeskFacet, 0, len(facets))
	for _, f := range facets {
		f.LastActiveAt = ""
		out = append(out, f)
	}
	return out
}
