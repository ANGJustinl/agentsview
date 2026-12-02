package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/fleet"
)

type fixtureTransport func(*http.Request) (*http.Response, error)

func (transport fixtureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestSignedUpdateCycleAndRollback(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a disposable worker executable")
	}
	if runtime.GOOS != "windows" && runtime.GOOS != "linux" {
		t.Skip("supported device platforms only")
	}
	pub, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	key := base64.StdEncoding.EncodeToString(pub)
	const target = "v1.4.3"
	platform := runtime.GOOS + "-" + runtime.GOARCH
	binary := binaryPath(t.TempDir(), target)
	require.NoError(t, os.MkdirAll(filepath.Dir(binary), 0700))
	if fixture := os.Getenv("AV_TEST_WORKER_BINARY"); fixture != "" {
		binary = fixture
	} else {
		output, err := exec.CommandContext(t.Context(), "go", "build", "-tags", "agentsview_device", "-trimpath", "-ldflags", "-s -w -X main.version="+target+" -X main.releaseKey="+key, "-o", binary, ".").CombinedOutput()
		require.NoError(t, err, "%s", output)
	}
	payload, err := os.ReadFile(binary)
	require.NoError(t, err)
	sum := sha256.Sum256(payload)
	spec, err := json.Marshal(manifest{Version: target, Platform: platform, SHA256: hex.EncodeToString(sum[:])})
	require.NoError(t, err)
	assets := map[string][]byte{".json": spec, ".sig": ed25519.Sign(private, spec), ".bin": payload}
	oldKey, oldClient := releaseKey, httpClient
	t.Cleanup(func() { releaseKey = oldKey; httpClient = oldClient })
	releaseKey = key
	for _, bad := range []bool{false, true} {
		name := "healthy"
		if bad {
			name = "broken-before-start"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			store := fleet.Store{Dir: t.TempDir()}
			token := strings.Repeat("a", 48)
			dg := sha256.Sum256([]byte(token))
			ids, err := json.Marshal(map[string]fleet.Identity{"laptop": {Name: "fixture", Digest: hex.EncodeToString(dg[:])}})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(store.Dir, "fleet-identities.json"), ids, 0600))
			_, err = store.Queue("trial", target, []string{"laptop"})
			require.NoError(t, err)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/fleet/checkin" || !store.Authorized(r.Header.Get("X-Device-ID"), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) {
					http.Error(w, "denied", 401)
					return
				}
				var event fleet.Report
				if json.NewDecoder(r.Body).Decode(&event) != nil {
					w.WriteHeader(400)
					return
				}
				job, err := store.CheckIn("laptop", event)
				if err != nil {
					w.WriteHeader(409)
					return
				}
				_ = json.NewEncoder(w).Encode(assignment{Job: job, Codex: false})
			}))
			defer server.Close()
			httpClient = &http.Client{Transport: fixtureTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "github.com" {
					body, ok := assets[filepath.Ext(r.URL.Path)]
					if !ok {
						return nil, os.ErrNotExist
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{}, Request: r}, nil
				}
				return server.Client().Transport.RoundTrip(r)
			})}
			cfg := filepath.Join(dir, "worker.json")
			body, _ := json.Marshal(config{Host: server.URL, Device: "laptop", Token: token, SyncProgram: filepath.Join(dir, "must-not-run")})
			require.NoError(t, os.WriteFile(cfg, body, 0600))
			require.NoError(t, launch(t.Context(), cfg))
			active, err := os.ReadFile(filepath.Join(dir, "current"))
			require.NoError(t, err)
			require.Equal(t, target, string(active))
			installed := binaryPath(dir, target)
			health, err := exec.Command(installed, "-version").Output()
			require.NoError(t, err)
			require.Equal(t, target, strings.TrimSpace(string(health)))
			if bad {
				require.NoError(t, os.Remove(installed))
				require.NoError(t, launch(t.Context(), cfg))
				state, err := store.Snapshot()
				require.NoError(t, err)
				require.Equal(t, "rolled_back", state.Batches[0].Devices["laptop"])
				require.Equal(t, version, state.Devices["laptop"].Version)
			} else if runtime.GOOS == "linux" {
				roots := filepath.Join(dir, "test-ca.pem")
				require.NoError(t, os.WriteFile(roots, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600))
				t.Setenv("SSL_CERT_FILE", roots)
				require.NoError(t, launch(t.Context(), cfg))
				state, err := store.Snapshot()
				require.NoError(t, err)
				require.Equal(t, "succeeded", state.Batches[0].Devices["laptop"])
				require.Equal(t, target, state.Devices["laptop"].Version)
			} else {
				// Exercise next-version acknowledgement using the fixture's private TLS transport.
				before := version
				version = target
				defer func() { version = before }()
				require.NoError(t, run(t.Context(), cfg))
				state, err := store.Snapshot()
				require.NoError(t, err)
				require.Equal(t, "succeeded", state.Batches[0].Devices["laptop"])
			}
		})
	}
}
