package fleet

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
)

const RepullStatusPath = "/api/v1/fleet/repull"

// RepullPlan belongs to an isolated candidate Hub. Roots are explicit so
// unavailable roots cannot silently disappear from its expected inventory.
type RepullPlan struct {
	Generation string                         `json:"generation"`
	Devices    map[string]map[string][]string `json:"devices"`
	Promoted   string                         `json:"-"`
}

func (s Store) ReadRepullPlan() (*RepullPlan, error) {
	data, err := os.ReadFile(filepath.Join(s.Dir, "fleet-repull.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var plan RepullPlan
	if err := json.Unmarshal(data, &plan); err != nil {
		return nil, err
	}
	if plan.Generation == "" || len(plan.Generation) > 100 || len(plan.Devices) == 0 {
		return nil, errors.New("invalid Fleet repull plan")
	}
	for id, providers := range plan.Devices {
		if id == "" || len(providers) == 0 {
			return nil, errors.New("invalid Fleet repull device")
		}
		for provider, roots := range providers {
			slices.Sort(roots)
			if provider == "" || len(roots) == 0 || len(slices.Compact(slices.Clone(roots))) != len(roots) ||
				slices.Contains(roots, "") {
				return nil, errors.New("invalid Fleet repull provider roots")
			}
		}
	}
	marker, err := os.ReadFile(filepath.Join(s.Dir, "fleet-repull", plan.Key(), "promoted.json"))
	if err == nil {
		if json.Unmarshal(marker, &plan.Promoted) != nil || len(plan.Promoted) != 64 {
			return nil, errors.New("invalid Fleet promotion marker")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return &plan, nil
}

// Apply binds acknowledgements and worker checkpoints to this candidate and
// selects only the providers in the plan and allowed by the current policy.
func (p RepullPlan) Apply(device string, policy Policy) Policy {
	if p.Promoted != "" {
		key := sha256.Sum256([]byte(policy.Revision + "\n" + p.Key() + "\npromoted"))
		policy.Revision = hex.EncodeToString(key[:])
		return policy
	}
	providers := p.Devices[device]
	policy.Providers = slices.DeleteFunc(slices.Clone(policy.Providers), func(provider string) bool {
		return len(providers[provider]) == 0
	})
	key := sha256.Sum256([]byte(policy.Revision + "\n" + p.Key()))
	policy.Revision = hex.EncodeToString(key[:])
	policy.Repull = true
	return policy
}

func (p RepullPlan) Key() string {
	scope, _ := json.Marshal(p)
	key := sha256.Sum256(scope)
	return hex.EncodeToString(key[:])
}
