//go:build live

package arker

import (
	"testing"

	"github.com/omnara-ai/omnara/internal/livetunnel"
	"github.com/stretchr/testify/require"
)

func TestLiveTunnelArkerDownloadPolicy(t *testing.T) {
	t.Setenv("CI_TUNNEL_URL", "https://machines.example")
	t.Setenv("CI_TUNNEL_SECRET_PREFIX", "run")
	t.Setenv("CF_ACCESS_CLIENT_ID", "client")
	t.Setenv("CF_ACCESS_CLIENT_SECRET", "secret")
	policies := machinePolicies("machines.example", "machine")
	downloads := policies.Rules["omnara-installer"]
	require.Equal(t, []string{"machines.example"}, downloads.Match.Hosts)
	require.NotContains(t, downloads.Action.Rewrite.Headers, "authorization")
	require.Contains(t, downloads.Match.Paths, "/install/omnarad.sh")
	require.Equal(t, "secret", policies.Secrets["OMNARA_PROXY_KEY"])
	for _, rule := range policies.Rules {
		require.Equal(t, "${secret:OMNARA_PROXY_KEY}", rule.Action.Rewrite.Headers[livetunnel.ClientSecret])
	}
	require.Contains(t, policies.Rules[machineTokenRuleID].Match.Headers, "authorization")
	require.Len(t, machinePolicies("other.example", "machine").Secrets, 1)
}
