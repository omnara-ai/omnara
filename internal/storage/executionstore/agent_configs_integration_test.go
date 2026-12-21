//go:build integration

package executionstore_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/agentconfigcompile"
	"github.com/omnara-ai/omnara/internal/jsoncanonical"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/memorystore"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func TestCreateAgentConfigWithoutSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	source := testAgentConfigYAML()
	compiled := mustCompileAgentYAMLResolved(t, ctx, store, source)
	input := executionstore.CreateAgentConfigInput{
		ProjectID: testProjectID, ConfiguredModelID: parseConfiguredModelID(t, compiled),
		CompiledDefinition:      compiled.CanonicalJSON,
		EffectiveDefinitionHash: compiled.Hash,
	}
	first, err := store.Execution().CreateAgentConfig(ctx, input)
	require.NoError(t, err)
	second, err := store.Execution().CreateAgentConfig(ctx, input)
	require.NoError(t, err)
	require.Equal(t, first.ID, second.ID)
	require.False(t, second.Created)
	var noSource bool
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT source IS NULL AND source_format IS NULL AND source_hash IS NULL FROM agent_configs WHERE id = $1`,
		first.ID).Scan(&noSource))
	require.True(t, noSource)
	loaded, found, err := store.Execution().GetAgentConfig(ctx, testProjectID, first.ID)
	require.NoError(t, err)
	require.True(t, found)
	require.Empty(t, loaded.Source)
	require.JSONEq(t, string(compiled.CanonicalJSON), string(loaded.CompiledDefinition))
	input.SourceFormat = "yaml"
	_, err = store.Execution().CreateAgentConfig(ctx, input)
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest)
	input.Source = source
	authored, err := store.Execution().CreateAgentConfig(ctx, input)
	require.NoError(t, err)
	require.NotEqual(t, first.ID, authored.ID)
	require.Equal(t, source, authored.Source)
}

// Versions have no unique key, so only the advisory lock keeps concurrent
// identical creates from inserting duplicates.
func TestCreateAgentConfigConcurrentIdenticalCreatesShareOneVersion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	source := "instruction: concurrent\nmodel:\n  provider_config: openai-prod\n  name: test\n"
	compiled := mustCompileAgentYAMLResolved(t, ctx, store, source)
	base := executionstore.CreateAgentConfigInput{
		ProjectID: testProjectID, ConfiguredModelID: parseConfiguredModelID(t, compiled),
		CompiledDefinition:      compiled.CanonicalJSON,
		EffectiveDefinitionHash: compiled.Hash,
	}
	// Seed the definition so its unique key cannot serialize the creates below.
	seedInput := base
	seedInput.Source = "# seed\n" + source
	seed, err := store.Execution().CreateAgentConfig(ctx, seedInput)
	require.NoError(t, err)
	var definitionID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT definition_id FROM agent_configs WHERE id = $1`, seed.ID).Scan(&definitionID))

	withSource := base
	withSource.Source = source
	sourceHash := sha256.Sum256([]byte(source))
	for name, tc := range map[string]struct {
		input      executionstore.CreateAgentConfigInput
		sourceHash string
	}{"with source": {input: withSource, sourceHash: hex.EncodeToString(sourceHash[:])}, "sourceless": {input: base}} {
		control := integrationdb.BeginTx(t, ctx, pool)
		_, err := control.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(
    'agent_config_version:' || $1::uuid::text || ':' || $2::uuid::text || ':' || $3::text, 0))`,
			testProjectID, definitionID, tc.sourceHash)
		require.NoError(t, err)

		const workers = 2
		records := make([]executionstore.AgentConfigRecord, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		for index := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				records[index], errs[index] = store.Execution().CreateAgentConfig(ctx, tc.input)
			}()
		}
		integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockAgentConfigVersionKey", workers)
		require.NoError(t, control.Rollback(ctx))
		wg.Wait()

		created := 0
		for index := range workers {
			require.NoError(t, errs[index], name)
			require.Equal(t, records[0].ID, records[index].ID, "%s: identical creates must return one config", name)
			if records[index].Created {
				created++
			}
		}
		require.Equal(t, 1, created, "%s: exactly one create should insert", name)
		var versions int
		require.NoError(t, pool.QueryRow(ctx, `
SELECT count(*)
FROM agent_configs config
JOIN agent_configs created ON created.id = $1
WHERE config.project_id = created.project_id
  AND config.definition_id = created.definition_id
  AND config.source IS NOT DISTINCT FROM created.source`, records[0].ID).Scan(&versions))
		require.Equal(t, 1, versions, "%s: concurrent creates must not insert duplicate versions", name)
	}
}

func TestCreateAgentConfigReusesExistingVersionWithoutVersionLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	source := "instruction: reuse\nmodel:\n  provider_config: openai-prod\n  name: test\n"
	compiled := mustCompileAgentYAMLResolved(t, ctx, store, source)
	input := executionstore.CreateAgentConfigInput{
		ProjectID: testProjectID, ConfiguredModelID: parseConfiguredModelID(t, compiled),
		CompiledDefinition:      compiled.CanonicalJSON,
		EffectiveDefinitionHash: compiled.Hash,
		Source:                  source,
	}
	existing, err := store.Execution().CreateAgentConfig(ctx, input)
	require.NoError(t, err)
	var definitionID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT definition_id FROM agent_configs WHERE id = $1`, existing.ID).Scan(&definitionID))

	control := integrationdb.BeginTx(t, ctx, pool)
	require.NoError(t, dbsqlc.New(control).LockAgentConfigVersionKey(ctx, dbsqlc.LockAgentConfigVersionKeyParams{
		ProjectID: testProjectID, DefinitionID: definitionID, SourceHash: &existing.SourceHash,
	}))

	reuseCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	reused, err := store.Execution().CreateAgentConfig(reuseCtx, input)
	require.NoError(t, err)
	require.Equal(t, existing.ID, reused.ID)
	require.False(t, reused.Created)
}

func TestCreateAgentConfigMemoryStoreIDs(t *testing.T) {
	ctx := t.Context()
	_, store := newSeededIntegrationStore(t, ctx)
	admin := createSecretTestUser(t, ctx, store, "Memory Admin", "admin")
	scope := memorystore.Scope{OrgID: testOrgID, ProjectID: testProjectID, Principal: userPrincipal(admin.ID)}
	var attachments []agentconfig.MemoryStoreCompiled
	for _, name := range []string{"first", "second"} {
		memory, err := store.Memories().Create(ctx, scope, name, "", agentconfig.MemoryStoreAccessReadWrite)
		require.NoError(t, err)
		attachments = append(attachments, agentconfig.MemoryStoreCompiled{
			ID: memory.ID, Access: agentconfig.MemoryStoreAccessRead,
		})
	}
	compiled := mustCompileAgentYAMLResolved(t, ctx, store, testAgentConfigYAML())
	var definition agentconfig.Compiled
	require.NoError(t, json.Unmarshal(compiled.CanonicalJSON, &definition))
	writable := attachments[0]
	writable.Access = agentconfig.MemoryStoreAccessReadWrite
	for _, test := range []struct {
		name        string
		attachments []agentconfig.MemoryStoreCompiled
		invalid     bool
	}{
		{name: "distinct", attachments: attachments},
		{
			name: "duplicate", invalid: true,
			attachments: []agentconfig.MemoryStoreCompiled{attachments[0], attachments[1], attachments[0]},
		},
		{
			name: "conflicting access", invalid: true,
			attachments: []agentconfig.MemoryStoreCompiled{attachments[0], attachments[1], writable},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			definition.MemoryStores = test.attachments
			encoded, err := agentconfig.EncodeCompiled(definition)
			require.NoError(t, err)
			_, err = store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
				ProjectID: testProjectID, ConfiguredModelID: parseConfiguredModelID(t, compiled),
				CompiledDefinition: encoded.CanonicalJSON, EffectiveDefinitionHash: encoded.Hash,
			})
			if test.invalid {
				require.ErrorIs(t, err, storeerr.ErrInvalidRequest)
				require.ErrorContains(t, err, "duplicate memory store id")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestCreateAgentConfigRejectsInvalidSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	_, err := store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID: testProjectID,
		Source: `
instruction: test
model:
  provider_config: " openai-prod"
  name: test
`,
		SourceFormat: "yaml",
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "create agent config error = %v, want invalid request", err)
}

func TestCreateAgentConfigRejectsUnresolvedModelContract(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	sourceYAML := testAgentConfigYAML()
	compiled := mustCompileAgentYAML(t, sourceYAML)
	configuredModel := ensureTestConfiguredModelForSource(t, ctx, store, sourceYAML)
	_, err := store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID:               testProjectID,
		Source:                  sourceYAML,
		SourceFormat:            "yaml",
		ConfiguredModelID:       configuredModel.ID,
		CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
		EffectiveDefinitionHash: compiled.Hash,
	})
	require.Error(t, err, "expected unresolved compiled model contract to be rejected")
}

func TestCreateAgentConfigRequiresActiveProjectModelGrant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	sourceYAML := `
instruction: test
model:
  provider_config: openai-prod
  name: grant-required
`
	compiled := mustCompileAgentYAMLResolved(t, ctx, store, sourceYAML)
	configuredModelID := parseConfiguredModelID(t, compiled)
	grant, err := store.Models().GetActiveProjectModelGrantForConfiguredModel(ctx, testOrgID, testProjectID,
		configuredModelID)
	require.NoError(t, err, "load active model grant")
	_, err = store.Models().DeleteProjectModelGrant(ctx, testOrgID, testProjectID, grant.ID)
	require.NoError(t, err, "revoke model grant")
	_, err = store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID:               testProjectID,
		Source:                  sourceYAML,
		SourceFormat:            "yaml",
		ConfiguredModelID:       configuredModelID,
		CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
		EffectiveDefinitionHash: compiled.Hash,
	})
	require.ErrorIs(t, err, storeerr.ErrNotFound,
		"create agent config after model grant unavailable error = %v, want ErrNotFound", err)
}

func TestCreateAgentConfigValidatesRuntimeModelOverridesAgainstGrant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	sourceYAML := `
instruction: test
model:
  provider_config: openai-prod
  name: runtime-bounds
  default_max_output_tokens: 9000
`
	compiled := mustCompileAgentYAMLResolved(t, ctx, store, sourceYAML)
	_, err := store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID:               testProjectID,
		Source:                  sourceYAML,
		SourceFormat:            "yaml",
		ConfiguredModelID:       parseConfiguredModelID(t, compiled),
		CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
		EffectiveDefinitionHash: compiled.Hash,
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidModelProviderConfig,
		"create agent config with model runtime options error = %v, want ErrInvalidModelProviderConfig", err)
}

func TestCreateAgentConfigAllowsProjectModelGrantModalityRestrictions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	providerConfig, err := store.Models().GetModelProviderConfigByName(ctx, testOrgID, "openai-prod")
	require.NoError(t, err, "load provider config")
	configuredModel, err := store.Models().CreateConfiguredModel(ctx, modelstore.CreateConfiguredModelInput{
		OrgID:                 testOrgID,
		ModelProviderConfigID: providerConfig.ID,
		Name:                  "image-only-runtime",
		ProviderModelSlug:     "gpt-image-runtime",
		ContextWindowTokens:   128000,
		MaxOutputTokens:       new(8192),
		InputModalities:       []string{"text", "image"},
		OutputModalities:      []string{"text"},
	})
	require.NoError(t, err, "create configured model")
	_, err = store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID:             testOrgID,
		ProjectID:         testProjectID,
		ConfiguredModelID: configuredModel.ID,
		InputModalities:   []string{"image"},
		OutputModalities:  []string{"text"},
	})
	require.NoError(t, err, "create project model grant")
	sourceYAML := `
instruction: test
model:
  provider_config: openai-prod
  name: image-only-runtime
`
	compiled, err := agentconfig.Compile(agentconfig.SourceFormatYAML, []byte(sourceYAML), agentconfig.CompileOptions{
		ResolveModelSelection: func(
			providerConfigName string,
			configuredModelName string,
		) (agentconfig.ResolvedModelSelection, error) {
			return resolvedTestModelSelection(configuredModel), nil
		},
	})
	require.NoError(t, err, "compile resolved agent yaml")
	_, err = store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID:               testProjectID,
		Source:                  sourceYAML,
		SourceFormat:            "yaml",
		ConfiguredModelID:       configuredModel.ID,
		CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
		EffectiveDefinitionHash: compiled.Hash,
	})
	require.NoError(t, err, "create agent config with project modality restrictions")
}

func TestAgentConfigSchemaValuesSurviveJSONBAndRuntime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	schema := `{"type":"object","properties":{"value":{"enum":[9007199254740993,0.123456789012345678901,-0.0,1e-7]}}}`
	source := testAgentConfigYAML() +
		"tools: {lookup: {type: custom, description: Example, input_schema: " + schema + "}}\n"
	compiled := mustCompileAgentYAMLResolved(t, ctx, store, source)
	saved, err := store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID: testProjectID, ConfiguredModelID: parseConfiguredModelID(t, compiled),
		Source: source, CompiledDefinition: compiled.CanonicalJSON,
	})
	require.NoError(t, err)
	require.Equal(t, compiled.Hash, saved.EffectiveDefinitionHash)
	loaded, found, err := store.Execution().GetAgentConfig(ctx, testProjectID, saved.ID)
	require.NoError(t, err)
	require.True(t, found)
	contract, err := agentconfig.RuntimeContractFromCompiled(loaded.CompiledDefinition, loaded.EffectiveDefinitionHash)
	require.NoError(t, err)
	var inputSchema json.RawMessage
	for _, tool := range contract.Tools {
		if tool.Name == "lookup" {
			inputSchema = tool.InputSchema
		}
	}
	require.True(t, jsoncanonical.Equal([]byte(schema), inputSchema))
	require.True(t, jsoncanonical.Equal(compiled.CanonicalJSON, loaded.CompiledDefinition))

	input := executionstore.CreateAgentConfigInput{
		ProjectID: testProjectID, ConfiguredModelID: saved.ConfiguredModelID,
		CompiledDefinition: compiled.CanonicalJSON, EffectiveDefinitionHash: compiled.Hash,
	}
	withoutSource, err := store.Execution().CreateAgentConfig(ctx, input)
	require.NoError(t, err)
	input.CompiledDefinition = loaded.CompiledDefinition
	duplicate, err := store.Execution().CreateAgentConfig(ctx, input)
	require.NoError(t, err)
	require.Equal(t, withoutSource.ID, duplicate.ID)
	exported, err := agentconfigcompile.GenerateSource(ctx, store.Store, testOrgID, testProjectID, withoutSource,
		agentconfig.SourceFormatYAML)
	require.NoError(t, err)
	recompiled := mustCompileAgentYAMLResolved(t, ctx, store, exported)
	require.Equal(t, withoutSource.EffectiveDefinitionHash, recompiled.Hash)
}
