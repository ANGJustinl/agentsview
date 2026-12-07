package db

import (
	"context"
	"database/sql"
	"errors"
)

const personalControlKey = "personal_session_control_v1"

func (db *DB) LoadPersonalControl(ctx context.Context) ([]byte, error) {
	var data []byte
	err := db.getReader().QueryRowContext(ctx, "SELECT value FROM stats WHERE key = ?", personalControlKey).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return data, err
}

func (db *DB) SavePersonalControl(ctx context.Context, data []byte) error {
	if err := db.requireWritable(); err != nil {
		return err
	}
	_, err := db.getWriter().ExecContext(ctx, `INSERT INTO stats(key,value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, personalControlKey, string(data))
	return err
}
