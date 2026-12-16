//go:build live

package novita

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestLiveTunnelNovitaBindsSecretNames(t *testing.T) {
	t.Setenv("CI_TUNNEL_URL", "https://machines.example")
	t.Setenv("CI_TUNNEL_SECRET_PREFIX", "run")
	t.Setenv("CF_ACCESS_CLIENT_ID", "client")
	t.Setenv("CF_ACCESS_CLIENT_SECRET", "runner-only-secret")
	api := &fakeAPI{}
	p := testProvider(api)
	p.omnaraAPIURL = "https://machines.example/api/v1"
	_, err := p.ProvisionMachine(t.Context(), uuid.New(), uuid.New(), testProvisioning(t), "machine", nil, true)
	require.NoError(t, err)
	require.Equal(t, "run-id", api.creates[0].Secrets["OMNARA_PROXY_ID"])
	require.Equal(t, "run-key", api.creates[0].Secrets["OMNARA_PROXY_KEY"])
	require.NotContains(t, api.starts[0].Process.Envs, "OMNARA_PROXY_KEY")
}
