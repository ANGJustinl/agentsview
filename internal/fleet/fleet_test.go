package fleet

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckInAndBatchRecovery(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	token := strings.Repeat("a", 40)
	digest := sha256.Sum256([]byte(token))
	identities := map[string]Identity{"pc": {Name: "Laptop", Digest: hex.EncodeToString(digest[:])}, "linux": {Name: "Server"}}
	data, err := json.Marshal(identities)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(store.Dir, "fleet-identities.json"), data, 0600))
	require.True(t, store.Authorized("pc", token))
	require.False(t, store.Authorized("linux", token))
	first, err := store.Queue("batch", "v1.2.0", []string{"pc", "linux"})
	require.NoError(t, err)
	second, err := store.Queue("batch", "v1.2.0", []string{"linux", "pc"})
	require.NoError(t, err)
	require.Equal(t, first, second)
	_, err = store.Queue("batch", "v2.0.0", []string{"pc"})
	require.Error(t, err)
	report := Report{Version: "v1.1.0", Uptime: 42, Sync: "syncing"}
	job, err := store.CheckIn("pc", report)
	require.NoError(t, err)
	require.Nil(t, job)
	report.Sync = "idle"
	job, err = store.CheckIn("pc", report)
	require.NoError(t, err)
	require.Equal(t, "batch", job.Batch)
	restored := Store{Dir: store.Dir}
	job, err = restored.CheckIn("pc", report)
	require.NoError(t, err)
	require.Equal(t, "batch", job.Batch)
	report.Batch = "batch"
	report.Result = "succeeded"
	_, err = restored.CheckIn("pc", report)
	require.Error(t, err)
	report.Result = "rolled_back"
	job, err = restored.CheckIn("pc", report)
	require.NoError(t, err)
	require.Nil(t, job)
	state, err := store.Snapshot()
	require.NoError(t, err)
	require.Equal(t, "queued", state.Batches[0].Devices["linux"])
	require.Equal(t, "rolled_back", state.Batches[0].Devices["pc"])
	require.Equal(t, "v1.1.0", state.Devices["pc"].Version)
}
