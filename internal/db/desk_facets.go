package db

import (
	"context"
	"time"
)

// DeskFacet is a filter option and the number of visible sessions it selects.
type DeskFacet struct {
	Name         string `json:"name"`
	SessionCount int    `json:"session_count"`
	// LastActiveAt is the latest end (or start) among the counted sessions, so
	// the desk sidebar can order providers and projects by recent activity.
	// Device facets leave it empty.
	LastActiveAt string `json:"last_active_at,omitempty"`
}

type DeskFacets struct {
	Agents   []DeskFacet `json:"agents"`
	Machines []DeskFacet `json:"machines"`
	// Projects applies both the agent and machine selections, so the desk
	// sidebar can list every matching project rather than only loaded pages.
	Projects []DeskFacet `json:"projects"`
}

func (db *DB) GetDeskFacets(ctx context.Context, agent, machine, project string) (DeskFacets, error) {
	return CountDeskFacets(ctx, db.getReader(), SQLiteQueryDialect(), agent, machine, project, nil)
}

// CountDeskFacets groups each dimension with only the other dimension selected.
// A hosted archive supplies one machine row per distinct (session, source device).
func CountDeskFacets(ctx context.Context, reader messageRowsQuerier, dialect QueryDialect,
	agent, machine, project string, machineRows func(where string) string,
) (DeskFacets, error) {
	b := NewQueryBuilder(dialect, 0)
	filter := SessionFilter{Project: project, Machine: machine, ExcludeOneShot: true, ExcludeAutomated: true}
	agentsWhere := buildSessionFilterWithBuilder(filter, b, "sessions")
	filter.Agent, filter.Machine = agent, ""
	machinesWhere := buildSessionFilterWithBuilder(filter, b, "sessions")
	machines := "SELECT machine FROM sessions WHERE " + machinesWhere
	if machineRows != nil {
		machines = machineRows(machinesWhere)
	}
	// Placeholders are numbered in build order, so this filter is built last
	// and its subquery appears last in the statement.
	filter.Machine, filter.Project = machine, ""
	projectsWhere := buildSessionFilterWithBuilder(filter, b, "sessions")
	last := "MAX(COALESCE(" + dialect.timestampExpr("ended_at") + ", " + dialect.timestampExpr("started_at") + "))"
	query := `SELECT facet, name, session_count, last_active_at FROM (
		SELECT 'agent' AS facet, agent AS name, COUNT(*) AS session_count, ` + last + ` AS last_active_at
		FROM sessions WHERE ` + agentsWhere + ` AND agent <> '' GROUP BY agent
		UNION ALL
		SELECT 'machine' AS facet, machine AS name, COUNT(*) AS session_count, NULL AS last_active_at
		FROM (` + machines + `) AS session_machines WHERE machine <> '' GROUP BY machine
		UNION ALL
		SELECT 'project' AS facet, project AS name, COUNT(*) AS session_count, ` + last + ` AS last_active_at
		FROM sessions WHERE ` + projectsWhere + ` AND project <> '' GROUP BY project
	) AS counts ORDER BY facet, name`
	rows, err := reader.QueryContext(ctx, query, b.Args()...)
	if err != nil {
		return DeskFacets{}, err
	}
	defer rows.Close()
	out := DeskFacets{Agents: []DeskFacet{}, Machines: []DeskFacet{}, Projects: []DeskFacet{}}
	for rows.Next() {
		var kind string
		var item DeskFacet
		var lastActive any
		if err := rows.Scan(&kind, &item.Name, &item.SessionCount, &lastActive); err != nil {
			return DeskFacets{}, err
		}
		item.LastActiveAt = deskTimestamp(lastActive)
		switch kind {
		case "agent":
			out.Agents = append(out.Agents, item)
		case "machine":
			out.Machines = append(out.Machines, item)
		default:
			out.Projects = append(out.Projects, item)
		}
	}
	return out, rows.Err()
}

// SQLite returns the stored text; Postgres and ClickHouse return a time.
func deskTimestamp(value any) string {
	switch v := value.(type) {
	case time.Time:
		if v.IsZero() {
			return ""
		}
		return v.UTC().Format(time.RFC3339Nano)
	case string:
		return v
	case []byte:
		return string(v)
	}
	return ""
}
