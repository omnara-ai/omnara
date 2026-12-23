package orglifecycle

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/stretchr/testify/require"
)

func TestAssistantPreset(t *testing.T) {
	model := modelstore.ConfiguredModelSummaryRecord{ID: uuid.New(), ProviderConfigName: "self-hosted", Name: "my-model"}
	result, err := compileAssistantPreset(model)
	require.NoError(t, err)
	contract, err := agentconfig.RuntimeContractFromCompiled(result.CanonicalJSON, result.Hash)
	require.NoError(t, err)
	require.Equal(t, model.ID, contract.Model.ConfiguredModelID)
	require.Empty(t, contract.MachineSources)
	require.Empty(t, contract.MCPServers)
	for name, timeout := range map[string]int{"dashboard_click": 5, "dashboard_point_at": 3, "dashboard_scroll": 3} {
		i := slices.IndexFunc(contract.Tools, func(tool agentconfig.RuntimeTool) bool { return tool.Name == name })
		require.NotEqual(t, -1, i, name)
		tool := contract.Tools[i]
		require.Equal(t, "custom", tool.Type)
		require.Equal(t, &timeout, tool.TimeoutSeconds)
		require.Equal(t, toolpermission.ModeAlwaysAllow, tool.Permission.Mode)
		require.False(t, tool.CodeMode)
	}
}

func TestShippedAssistantVersion(t *testing.T) {
	require.EqualValues(t, 2, AssistantDefinitionVersion)
	require.Equal(t, "a730eaf604e746bb524ebb0ee0d66274c567dcbf1019a82ea539adf8ab8a91de",
		fmt.Sprintf("%x", sha256.Sum256([]byte(assistantPreset))),
		"update the template digest and bump the version if the previous definition has shipped")
}
