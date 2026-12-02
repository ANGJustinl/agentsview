package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"go.kenn.io/agentsview/internal/fleet"
)

// OpenPersonalFleetControl uses the same database under a separate, narrowly
// privileged role so the hosted runtime retains its upstream schema isolation.
func OpenPersonalFleetControl(ctx context.Context, hostedDSN, controlDSN string, allowInsecure bool) (*sql.DB, error) {
	hosted, hostedErr := pgx.ParseConfig(hostedDSN)
	control, controlErr := pgx.ParseConfig(controlDSN)
	if hostedErr != nil || controlErr != nil || controlDSN == "" ||
		hosted.Database != control.Database || hosted.Host != control.Host ||
		hosted.Port != control.Port || hosted.User == control.User {
		return nil, errors.New("Fleet control requires a separate role on the hosted database")
	}
	return Open(ctx, controlDSN, "agentsview_personal", allowInsecure)
}

// ProvisionPersonalFleet adds personal control state alongside the official
// hosted schema without modifying the official schema or its migrations.
func ProvisionPersonalFleet(ctx context.Context, database *sql.DB) error {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `CREATE SCHEMA IF NOT EXISTS agentsview_personal`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS agentsview_personal.fleet_state (
		tenant_id text PRIMARY KEY, state jsonb NOT NULL
	)`); err != nil {
		return err
	}
	return tx.Commit()
}

// PersonalFleet uses the single hosted tenant's official device enrollment and
// stores only additional control state. Fleet serializes control mutations
// within the tenant's serving process.
func PersonalFleet(ctx context.Context, database, control *sql.DB, tenant, dir string) fleet.Store {
	return fleet.Store{
		Dir: dir,
		LoadState: func() (fleet.State, error) {
			state := fleet.State{Devices: map[string]fleet.Device{}, Batches: []fleet.Batch{}}
			var data []byte
			err := control.QueryRowContext(ctx, `
				SELECT state FROM agentsview_personal.fleet_state WHERE tenant_id = $1`, tenant).Scan(&data)
			if errors.Is(err, sql.ErrNoRows) {
				return state, nil
			}
			if err != nil {
				return state, err
			}
			err = json.Unmarshal(data, &state)
			return state, err
		},
		SaveState: func(state fleet.State) error {
			data, err := json.Marshal(state)
			if err != nil {
				return err
			}
			_, err = control.ExecContext(ctx, `
				INSERT INTO agentsview_personal.fleet_state (tenant_id,state) VALUES ($1,$2)
				ON CONFLICT (tenant_id) DO UPDATE SET state=EXCLUDED.state`, tenant, string(data))
			return err
		},
		LoadIdentities: func() (map[string]fleet.Identity, error) {
			rows, err := database.QueryContext(ctx, `
				SELECT device_id, display_name, encode(credential_sha256,'hex')
				FROM raw_devices WHERE tenant_id=$1 AND revoked_at IS NULL`, tenant)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			devices := make(map[string]fleet.Identity)
			for rows.Next() {
				var id string
				var identity fleet.Identity
				if err := rows.Scan(&id, &identity.Name, &identity.Digest); err != nil {
					return nil, err
				}
				devices[id] = identity
			}
			return devices, rows.Err()
		},
		LoadIngestion: func() (map[string]map[string]fleet.IngestionStatus, error) {
			rows, err := database.QueryContext(ctx, `
				SELECT h.device_id,h.provider,max(m.accepted_at),
					max(j.updated_at) FILTER (WHERE j.state='complete'),
					coalesce(bool_or(j.state='failed'),false),
					coalesce(bool_or(j.state='leased'),false),
					coalesce(bool_or(j.state IN ('ready','retrying')),false)
				FROM raw_source_heads h
				JOIN raw_manifests m USING (tenant_id,manifest_id)
				LEFT JOIN raw_ingest_jobs j ON j.tenant_id=h.tenant_id AND
					j.manifest_id=h.manifest_id AND j.stage='parse' AND j.projection_selected
				WHERE h.tenant_id=$1 GROUP BY h.device_id,h.provider`, tenant)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			result := make(map[string]map[string]fleet.IngestionStatus)
			for rows.Next() {
				var device, provider string
				var accepted time.Time
				var published *time.Time
				var failed, leased, pending bool
				if err := rows.Scan(&device, &provider, &accepted, &published, &failed, &leased, &pending); err != nil {
					return nil, err
				}
				status := fleet.IngestionStatus{Status: "accepted", At: accepted, AcceptedAt: &accepted, PublishedAt: published}
				switch {
				case failed:
					status.Status = "failed"
				case leased:
					status.Status = "processing"
				case pending:
					status.Status = "queued"
				case published != nil:
					status.Status, status.At = "indexed", *published
				}
				if result[device] == nil {
					result[device] = make(map[string]fleet.IngestionStatus)
				}
				result[device][provider] = status
			}
			return result, rows.Err()
		},
	}
}
