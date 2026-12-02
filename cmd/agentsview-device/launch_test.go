package main

import (
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestLauncherRestoresPointerBeforeContactingHub(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("not a supported device")
	}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "current"), []byte("v9.9.9"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "previous"), []byte(version), 0600))
	// No network or enrolled identity: the previous worker will fail reading its config.
	require.Error(t, launch(t.Context(), filepath.Join(dir, "missing.json")))
	data, err := os.ReadFile(filepath.Join(dir, "current"))
	require.NoError(t, err)
	require.Equal(t, version, string(data))
}
func TestLauncherExcludesOverlappingSchedules(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("not a supported device")
	}
	dir := t.TempDir()
	unlock, err := tryLock(dir)
	require.NoError(t, err)
	defer unlock()
	_, err = tryLock(dir)
	require.Error(t, err)
}
