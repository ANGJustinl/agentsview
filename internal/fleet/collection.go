package fleet

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const CollectionPath = "/api/v1/fleet/collection"

const CollectionProviderHeader = "X-Fleet-Provider"
const CollectionRevisionHeader = "X-Fleet-Policy"
const CollectionImageHeader = "X-Fleet-Project-Images"
const CollectionLimit = 80 << 20
const CollectionChunkLimit = 4 << 20
const CollectionResumableLimit = 1 << 30
const CollectionMultipartBoundary = "agentsview-fleet-collection-v2"
const CollectionOffsetHeader = "X-Fleet-Upload-Offset"

// Legacy workers already enforce this bound when downloading an update.
const MaxReleaseBytes = 64 << 20

var ErrDeviceUnknown = errors.New("device is not enrolled")

type Collection struct {
	Enabled   bool     `json:"enabled"`
	Providers []string `json:"providers"`
}

// Policy identifies the Hub selection and the subset a worker may collect.
type Policy struct {
	Revision             string   `json:"revision"`
	Providers            []string `json:"providers"`
	UploadEmbeddedImages bool     `json:"upload_embedded_images"`
	Resumable            bool     `json:"resumable"`
	// The existing worker check-in envelope carries this candidate-only flag.
	Repull bool `json:"-"`
}

type collectionConfig struct {
	Collection
	Generation string `json:"generation"`
}

// LegacySourceRoots retains source identity after an operator removes the old
// uploader's inbox from the active ingestion configuration.
func (s Store) LegacySourceRoots(ctx context.Context, id, provider string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(s.Dir, "fleet-legacy-sources.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var roots map[string]map[string][]string
	if err := json.Unmarshal(data, &roots); err != nil {
		return nil, err
	}
	return roots[id][provider], nil
}

func (s Store) SetCollection(id string, selection Collection) error {
	lock.Lock()
	defer lock.Unlock()
	ids, err := s.identities()
	if err != nil {
		return err
	}
	if _, ok := ids[id]; !ok {
		return ErrDeviceUnknown
	}
	state, err := s.load()
	if err != nil {
		return err
	}
	selection.Providers = slices.Clone(selection.Providers)
	slices.Sort(selection.Providers)
	selection.Providers = slices.Compact(selection.Providers)
	current := state.Collection[id]
	if current.Enabled == selection.Enabled && slices.Equal(current.Providers, selection.Providers) {
		return nil
	}
	if state.Collection == nil {
		state.Collection = make(map[string]collectionConfig)
	}
	state.Collection[id] = collectionConfig{Collection: selection, Generation: rand.Text()}
	return s.save(state)
}

// InvalidateProviders prevents an in-flight transfer from an old global
// policy from becoming valid again after a disable/enable cycle.
func (s Store) InvalidateProviders(changed func(string) bool) error {
	lock.Lock()
	defer lock.Unlock()
	state, err := s.load()
	if err != nil {
		return err
	}
	dirty := false
	for id, selection := range state.Collection {
		if selection.Enabled && slices.ContainsFunc(selection.Providers, changed) {
			selection.Generation = rand.Text()
			state.Collection[id] = selection
			dirty = true
		}
	}
	if dirty {
		return s.save(state)
	}
	return nil
}

func (state State) Policy(id string, allowed func(string) bool, uploadEmbeddedImages bool) (Collection, Policy) {
	saved := state.Collection[id]
	selection := saved.Collection
	if selection.Providers == nil {
		selection.Providers = []string{}
	}
	policy := Policy{Providers: []string{}, UploadEmbeddedImages: uploadEmbeddedImages, Resumable: true}
	device := state.Devices[id]
	if selection.Enabled {
		for _, provider := range selection.Providers {
			if allowed(provider) && (!device.Collector || slices.Contains(device.Supported, provider)) {
				policy.Providers = append(policy.Providers, provider)
			}
		}
	}
	digest := sha256.Sum256([]byte(saved.Generation + "\n" + strconv.FormatBool(uploadEmbeddedImages) + "\n" + strings.Join(policy.Providers, "\n")))
	policy.Revision = hex.EncodeToString(digest[:])
	return selection, policy
}
