package main

import (
	"context"
	"errors"
	"time"

	"go.kenn.io/agentsview/internal/fleet"
)

const collectionPolicyInterval = 30 * time.Second

func runCollection(ctx context.Context, c config, dir string, policy fleet.Policy, event fleet.Report) error {
	// Full repulls can span several GiB. Their lifetime is owned by the
	// calling job and the live Hub policy check. Individual uploads still
	// have deadlines, including resumable chunks.
	var cycle context.Context
	var endCycle context.CancelFunc
	if policy.Repull {
		cycle, endCycle = context.WithCancel(ctx)
	} else {
		cycle, endCycle = context.WithTimeout(ctx, 12*time.Minute)
	}
	defer endCycle()
	event.Sync = "syncing"
	event.Applied = policy.Revision
	confirmed, err := checkCollectionPolicy(cycle, c, event)
	if err != nil {
		return err
	}
	if confirmed.Revision != policy.Revision {
		return reportCollectionStopped(ctx, c, event, confirmed)
	}

	active, stop := context.WithCancel(cycle)
	defer stop()
	checked := make(chan policyCheck, 1)
	go func() {
		defer stop()
		checked <- watchCollectionPolicy(active, c, event)
	}()
	syncErr := collect(active, c, dir, policy)
	stop()
	change := <-checked
	if change.policy != nil {
		return reportCollectionStopped(ctx, c, event, change.policy)
	}
	if errors.Is(syncErr, errPolicyChanged) && cycle.Err() == nil && change.err == nil {
		// The receiver can see a new revision before the next periodic check.
		confirmed, err = checkCollectionPolicy(cycle, c, event)
		if err == nil && confirmed.Revision != policy.Revision {
			return reportCollectionStopped(ctx, c, event, confirmed)
		}
	}
	syncErr = errors.Join(syncErr, change.err, err, cycle.Err())
	event.Sync = "succeeded"
	if syncErr != nil {
		event.Sync = "failed"
	}
	event.Applied = ""
	_, reportErr := report(ctx, c, event)
	return errors.Join(syncErr, reportErr)
}

type policyCheck struct {
	policy *fleet.Policy
	err    error
}

func watchCollectionPolicy(ctx context.Context, c config, event fleet.Report) policyCheck {
	ticker := time.NewTicker(collectionPolicyInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return policyCheck{}
		case <-ticker.C:
			policy, err := checkCollectionPolicy(ctx, c, event)
			if err != nil {
				if ctx.Err() != nil {
					return policyCheck{}
				}
				return policyCheck{err: err}
			}
			if policy.Revision != event.Applied {
				return policyCheck{policy: policy}
			}
		}
	}
}

func checkCollectionPolicy(ctx context.Context, c config, event fleet.Report) (*fleet.Policy, error) {
	poll, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	state, err := report(poll, c, event)
	if err != nil {
		return nil, err
	}
	if state.Policy == nil || state.Policy.Revision == "" {
		return nil, errors.New("Hub did not return a collection policy")
	}
	return state.Policy, nil
}

func reportCollectionStopped(ctx context.Context, c config, event fleet.Report, policy *fleet.Policy) error {
	event.Sync = "paused"
	event.Applied = ""
	if len(policy.Providers) == 0 {
		event.Applied = policy.Revision
	}
	// A policy that still allows collection is applied on the next run.
	_, err := report(ctx, c, event)
	return err
}
