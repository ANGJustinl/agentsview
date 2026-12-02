package main

import (
	"context"
	"errors"
	"go.kenn.io/agentsview/internal/fleet"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func launch(ctx context.Context, file string) error {
	dir := filepath.Dir(file)
	unlock, err := tryLock(dir)
	if err != nil {
		return err
	}
	defer unlock()
	active := version
	if data, readErr := os.ReadFile(filepath.Join(dir, "current")); readErr == nil {
		active = strings.TrimSpace(string(data))
	} else if !os.IsNotExist(readErr) {
		return readErr
	}
	if !fleet.ValidVersion(active) {
		return errors.New("invalid installed version")
	}
	if active == version {
		return run(ctx, file)
	}
	path := binaryPath(dir, active)
	probe, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	output, err := exec.CommandContext(probe, path, "-version").Output()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || strings.TrimSpace(string(output)) != active {
		old := version
		if data, readErr := os.ReadFile(filepath.Join(dir, "previous")); readErr == nil && fleet.ValidVersion(strings.TrimSpace(string(data))) {
			old = strings.TrimSpace(string(data))
		}
		if err = persist(filepath.Join(dir, "current"), []byte(old), 0600); err != nil {
			return err
		}
		if old == version {
			return run(ctx, file)
		}
		path = binaryPath(dir, old)
	}
	return exec.CommandContext(ctx, path, "-config", file).Run()
}
