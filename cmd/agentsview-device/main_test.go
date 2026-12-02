package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReleaseBindsPlatformVersionAndDigest(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	body := []byte(`{"Version":"v1.0.0","Platform":"linux-arm64","SHA256":"` + strings.Repeat("a", 64) + `"}`)
	sig := ed25519.Sign(priv, body)
	_, err = trustedManifest(body, sig, pub, "v1.0.0", "linux-arm64")
	require.NoError(t, err)
	_, err = trustedManifest(body, sig, pub, "v1.0.0", "windows-amd64")
	require.Error(t, err)
	_, err = trustedManifest(body, sig, pub, "v2.0.0", "linux-arm64")
	require.Error(t, err)
	sig[0] ^= 1
	_, err = trustedManifest(body, sig, pub, "v1.0.0", "linux-arm64")
	require.Error(t, err)
}
