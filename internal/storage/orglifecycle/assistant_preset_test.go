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
	for name, timeout := range map[string]int{"dashboard_click": 5, "dashboard_point_at": 3} {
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
	require.EqualValues(t, 1, AssistantDefinitionVersion)
	require.Equal(t, "6be5d0efe337ea053a1e2a478e85c382a0e3ed7b33b7f0f632c612da97f28808",
		fmt.Sprintf("%x", sha256.Sum256([]byte(assistantPreset))),
		"update the template digest and bump the version if the previous definition has shipped")
}
