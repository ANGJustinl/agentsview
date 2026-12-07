package postgres

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/agentsview/internal/fleet"
)

// PersonalControl uses the existing personal schema grants and a separate
// state key so device check-ins do not write session-control state.
func PersonalControl(control *sql.DB, tenant string) fleet.ControlStore {
	// Raw Sync tenant identifiers cannot contain a slash.
	key := "/session-control/" + tenant
	return fleet.ControlStore{
		Load: func(ctx context.Context) ([]byte, error) {
			var raw []byte
			err := control.QueryRowContext(ctx, `SELECT state FROM agentsview_personal.fleet_state WHERE tenant_id=$1`, key).Scan(&raw)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil
			}
			return raw, err
		},
		Save: func(ctx context.Context, raw []byte) error {
			_, err := control.ExecContext(ctx, `INSERT INTO agentsview_personal.fleet_state (tenant_id,state) VALUES ($1,$2)
				ON CONFLICT (tenant_id) DO UPDATE SET state=EXCLUDED.state`, key, string(raw))
			return err
		},
	}
}
