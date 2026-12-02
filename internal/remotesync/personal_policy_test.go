package remotesync

import (
	"context"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"testing"
)

type policyTargetsProbe struct {
	Source
	calls int
}

func (p *policyTargetsProbe) Targets(context.Context) (TargetSet, error) {
	p.calls++
	return TargetSet{Dirs: map[parser.AgentType][]string{parser.AgentGemini: {"/fixture/gemini"}}, ExtraFiles: []string{"/fixture/extra"}}, nil
}
func TestPersonalProviderStopsBeforeTransfer(t *testing.T) {
	source := &policyTargetsProbe{}
	remote := RemoteSync{Source: source, EnabledProviders: []string{}}
	_, err := remote.Run(t.Context())
	require.NoError(t, err)
	require.Zero(t, source.calls)
	remote.EnabledProviders = []string{"codex"}
	_, err = remote.Prepare(t.Context())
	require.EqualError(t, err, "no enabled remote providers")
	require.Equal(t, 1, source.calls)
}
