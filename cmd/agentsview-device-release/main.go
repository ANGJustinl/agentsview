package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/fleet"
)

func main() {
	version := flag.String("version", "", "worker version vX.Y.Z")
	keyFile := flag.String("key", "", "private base64 Ed25519 seed file")
	output := flag.String("out", "", "new local release directory")
	platform := flag.String("platform", "", "build one supported platform (default: all)")
	flag.Parse()
	if !fleet.ValidVersion(*version) || *keyFile == "" || *output == "" {
		flag.Usage()
		os.Exit(2)
	}
	if err := build(*version, *keyFile, *output, *platform); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func build(version, keyFile, output, selected string) error {
	platforms := []string{"linux-amd64", "linux-arm64", "windows-amd64"}
	if selected != "" {
		if !slices.Contains(platforms, selected) {
			return fmt.Errorf("unsupported worker platform %q", selected)
		}
		platforms = []string{selected}
	}
	data, err := os.ReadFile(keyFile)
	if err != nil {
		return err
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return fmt.Errorf("invalid Ed25519 seed")
	}
	private := ed25519.NewKeyFromSeed(seed)
	key := base64.StdEncoding.EncodeToString(private.Public().(ed25519.PublicKey))
	if err = os.Mkdir(output, 0700); err != nil {
		return err
	}
	for _, platform := range platforms {
		target, arch, _ := strings.Cut(platform, "-")
		prefix := filepath.Join(output, "device-"+platform)
		cmd := exec.Command("go", "build", "-tags", "agentsview_device", "-trimpath", "-ldflags", "-s -w -X main.version="+version+" -X main.releaseKey="+key, "-o", prefix+".bin", "./cmd/agentsview-device")
		cmd.Env = append(slices.DeleteFunc(os.Environ(), func(value string) bool {
			return strings.HasPrefix(value, "GOOS=") || strings.HasPrefix(value, "GOARCH=") || strings.HasPrefix(value, "CGO_ENABLED=")
		}), "GOOS="+target, "GOARCH="+arch, "CGO_ENABLED=1")
		if platform != runtime.GOOS+"-"+runtime.GOARCH {
			key := "AGENTSVIEW_DEVICE_CC_" + strings.ReplaceAll(strings.ToUpper(platform), "-", "_")
			compiler := os.Getenv(key)
			if compiler == "" {
				return fmt.Errorf("%s is required for a %s cross-build", key, platform)
			}
			cmd.Env = append(cmd.Env, "CC="+compiler)
		}
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err = cmd.Run(); err != nil {
			return err
		}
		binary, err := os.ReadFile(prefix + ".bin")
		if err != nil {
			return err
		}
		if len(binary) > fleet.MaxReleaseBytes {
			return fmt.Errorf("%s worker exceeds the %d MiB update limit", platform, fleet.MaxReleaseBytes>>20)
		}
		digest := sha256.Sum256(binary)
		manifest, err := json.Marshal(map[string]string{"Version": version, "Platform": platform, "SHA256": hex.EncodeToString(digest[:])})
		if err != nil {
			return err
		}
		if err = os.WriteFile(prefix+".json", manifest, 0644); err != nil {
			return err
		}
		if err = os.WriteFile(prefix+".sig", ed25519.Sign(private, manifest), 0644); err != nil {
			return err
		}
	}
	return nil
}
