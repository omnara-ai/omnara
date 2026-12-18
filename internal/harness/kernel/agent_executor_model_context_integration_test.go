//go:build integration

package kernel

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/harness/tools"
	integrationruntime "github.com/omnara-ai/omnara/internal/integration"
	"github.com/omnara-ai/omnara/internal/integrationdefinition"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/modelprovider"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPreparedSnapshotSkipsAbsentHistory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newKernelFixture(t, ctx)
	agentID, userID := f.createAgent(t, ctx, "openai/context-history", f.Now)
	turn := f.admitContentInputTurn(t, ctx, agentID, userID, "hello", f.Now)
	prepared, err := f.Store.Execution().PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
		ProjectID: turn.ProjectID, AgentID: agentID, RuntimeLockID: turn.RuntimeLockID, OpeningInputIDs: turn.InputIDs,
	})
	require.NoError(t, err)
	require.True(t, prepared.Claim.Claimed)

	var checkpoints, results, transcripts atomic.Int32
	config := f.Pool.Config()
	config.ConnConfig.Tracer = &integrationdb.QueryTrace{OnQuery: func(query string) {
		switch {
		case strings.HasPrefix(query, "-- name: GetLatestApplicableContextCheckpoint "):
			checkpoints.Add(1)
		case strings.HasPrefix(query, "-- name: ListCompletedToolCallsAtWatermark "):
			results.Add(1)
		case strings.HasPrefix(query, "-- name: ListContextEvents "):
			transcripts.Add(1)
		}
	}}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	defer pool.Close()
	builder := (AgentExecutor{Store: storage.NewStore(pool)}).contextBuilder()
	build := func(snapshot executionstore.AgentConfigSnapshotRecord) modelcontext.Bundle {
		t.Helper()
		verified, err := modelcontext.VerifySnapshot(snapshot)
		require.NoError(t, err)
		bundle, err := builder.Build(ctx, modelcontext.BuildInput{
			ProjectID: turn.ProjectID, AgentID: agentID, TurnID: turn.TurnID, OpeningInputIDs: turn.InputIDs,
			Now: turn.Now, AgentConfigSnapshot: verified,
		})
		require.NoError(t, err)
		return bundle
	}
	fast := build(prepared.Snapshot)
	require.NotEmpty(t, fast.Messages)
	require.EqualValues(t, 1, transcripts.Load())
	require.Zero(t, checkpoints.Load())
	require.Zero(t, results.Load())

	// The same watermark without the database proof must take the normal path.
	full := build(executionstore.AgentConfigSnapshotRecord{
		AgentConfig: prepared.Snapshot.AgentConfig, InputEventSequence: prepared.Snapshot.InputEventSequence,
	})
	require.EqualValues(t, 1, checkpoints.Load())
	require.EqualValues(t, 1, results.Load())
	require.Equal(t, full, fast)

	// After completing a tool call (but before any compaction checkpoint),
	// preparation still proves no checkpoints exist, so checkpoint lookup is
	// skipped while completed tool calls are loaded.
	var slug string
	require.NoError(t, f.Pool.QueryRow(ctx,
		`SELECT provider_model_slug FROM configured_model_revisions WHERE id = $1`,
		prepared.Claim.Context.ConfiguredModelRevisionID).Scan(&slug))
	callID := uuid.New()
	_, err = f.Store.Execution().RecordToolCallSourceAndCompleteContext(ctx,
		executionstore.RecordToolCallSourceAndCompleteContextInput{
			ProjectID: turn.ProjectID, AgentID: agentID, RuntimeLockID: turn.RuntimeLockID,
			ModelCallContextID: prepared.Claim.Context.ID,
			ProviderResponse: modelenvelope.ResponseEnvelope{
				RequestedProviderModelSlug: slug,
				ServedProviderModelSlug:    slug,
				APIFormat:                  modelprotocol.APIFormatOpenAIResponses,
				APIVariant:                 modelprotocol.APIVariantDefault,
				Normalized: modelenvelope.ResponseNormalized{
					ID: "resp_tool_skip_check",
					Content: []modelenvelope.ResponsePart{{
						Type: modelenvelope.ResponsePartTypeToolCall, ProviderCallID: "call_1",
						ToolName: "custom_probe", ToolInput: json.RawMessage(`{}`),
					}},
					StopReason: modelenvelope.StopReasonToolUse,
				},
			},
			ToolCallBindings: []executionstore.ToolCallBindingInput{{
				ID: callID, ProviderCallID: "call_1", Type: toolcatalog.ToolTypeBuiltIn,
			}},
		})
	require.NoError(t, err)
	_, err = f.Store.Execution().MarkToolCallReady(ctx, executionstore.MarkToolCallReadyInput{
		ProjectID: turn.ProjectID, AgentID: agentID, RuntimeLockID: turn.RuntimeLockID, ID: callID,
	})
	require.NoError(t, err)
	_, err = f.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID: turn.ProjectID, AgentID: agentID, RuntimeLockID: turn.RuntimeLockID,
		ID: callID, Outcome: executionstore.ToolResultOutcomeSucceeded,
		ResultContentParts: json.RawMessage(`[{"type":"text","text":"ok"}]`),
	})
	require.NoError(t, err)
	output, found, err := f.Store.Execution().GetModelOutputForContext(
		ctx, turn.ProjectID, agentID, prepared.Claim.Context.ID,
	)
	require.NoError(t, err)
	require.True(t, found)
	continued, err := f.Store.Execution().PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
		ProjectID: turn.ProjectID, AgentID: agentID, RuntimeLockID: turn.RuntimeLockID,
		OpeningInputIDs:          turn.InputIDs,
		SourceModelCallContextID: prepared.Claim.Context.ID,
		SourceModelOutputID:      output.ID,
	})
	require.NoError(t, err)
	require.True(t, continued.Claim.Claimed)
	require.True(t, continued.Snapshot.NoCheckpoints(agentID))
	require.False(t, continued.Snapshot.NoToolResults(agentID))

	checkpoints.Store(0)
	results.Store(0)
	transcripts.Store(0)
	afterTool := build(continued.Snapshot)
	require.Len(t, afterTool.ToolResults, 1)
	require.EqualValues(t, 1, transcripts.Load())
	require.Zero(t, checkpoints.Load(), "checkpoint lookup must still be skipped before first compaction")
	require.EqualValues(t, 1, results.Load(), "tool results must be loaded once a tool call completed")
}

func TestAgentExecutorTargetDoesNotImplicitlyGrantMessagingTools(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	sourceYAML := `
instruction: Send messages through the connected integrations.
model:
  provider_config: openai-prod
  name: implicit-integration-tool-model
`
	profile := fixture.createConfigAndProfileBookmark(t, ctx, "Kernel Implicit Integration Tool",
		"kernel-implicit-integration-tool-agent", sourceYAML)
	secret, _, err := fixture.Store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          kernelTestOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: kernelTestProjectID,
		Name:           "kernel-implicit-integration-tool-credentials",
		Material: secrets.SlackAppCredentialsMaterial{
			AccessToken:   "xoxb-test",
			ClientID:      "client-id",
			ClientSecret:  "client-secret",
			SigningSecret: "signing-secret",
		},
		Actor: kernelTestUserPrincipal(kernelTestUserID),
	})
	require.NoError(t, err, "create integration credential secret")
	integration, err := fixture.Store.Integrations().
		CreateIntegration(ctx, integrationstore.SaveIntegrationInput{
			OrgID: kernelTestOrgID, ProjectID: kernelTestProjectID,
			Name: "implicit", IntegrationKind: integrationdefinition.SlackThread,
		})
	require.NoError(t, err)
	install, err := fixture.Store.Integrations().
		ConfigureIntegration(ctx, integrationstore.ConfigureIntegrationInput{
			OrgID:                 kernelTestOrgID,
			ProjectID:             kernelTestProjectID,
			IntegrationID:         integration.ID,
			ExpectedSetupRevision: integration.SetupRevision,
			InstalledByUserID:     kernelTestUserID,
			Provider:              integrationdefinition.ProviderSlack,
			ProviderTenantID:      "T_IMPLICIT_TOOL",
			ProviderAccountRef:    "A_IMPLICIT_TOOL",
			CredentialSecretID:    secret.ID,
			CredentialVersionID:   secret.CurrentVersionID,
			OAuthFlowID:           uuid.Must(uuid.NewV7()),
			ProviderIdentity:      json.RawMessage(`{"bot_user_id":"B_IMPLICIT_TOOL"}`),
		})
	require.NoError(t, err)
	actor, err := executionstore.IntegrationActorParams(install, "U_FIXTURE", nil)
	require.NoError(t, err)
	launch, err := fixture.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      kernelTestProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     kernelTestUserPrincipal(kernelTestUserID),
		IdempotencyKey: "kernel-implicit-integration-tool-agent",
		InitialInput: &executionstore.LaunchInitialInput{
			ContentBlocks:    json.RawMessage(`[{"type":"text","text":"hello"}]`),
			SemanticEventKey: "kernel-origin",
			Actor:            &actor,
			Origin: &executionstore.AgentInputOrigin{
				IntegrationID: install.ID,
				Address:       integrationstore.ConversationAddress{Kind: "thread", Ref: "CIMPLICITTOOL:1.0"},
			},
		},
	})
	require.NoError(t, err, "launch agent")
	require.NotEqual(t, uuid.Nil, launch.IntegrationTarget.ID)
	specs, err := (AgentExecutor{Store: fixture.Store}).toolRuntimeFromConfig(ctx, kernelTestProjectID, launch.Agent.ID,
		launch.AgentConfig, now)
	require.NoError(t, err, "reload model context tool runtime")
	for _, spec := range specs {
		require.False(t, toolcatalog.UsesIntegrationToolNamespace(spec.Name),
			"attribution must not grant integration tools")
	}
	selection, err := fixture.Store.Execution().
		GetInteractionSelection(ctx, kernelTestProjectID, launch.Agent.ID)
	require.NoError(t, err)
	require.Equal(t, executionstore.InteractionSelection{AutoSelect: true}, selection,
		"an origin without a handler remains dashboard only")
}

func TestAgentExecutorRecordsErrorWhenModelGrantUnavailableBeforeContextCreation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	sourceYAML := `
instruction: Keep model grants enforced.
model:
  provider_config: openai-prod
  name: unavailable-grant-model
`
	profile := fixture.createConfigAndProfileBookmark(t, ctx, "Kernel Unavailable Grant",
		"kernel-unavailable-grant-agent", sourceYAML)
	launch, err := fixture.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      kernelTestProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     kernelTestUserPrincipal(kernelTestUserID),
		IdempotencyKey: "kernel-unavailable-grant-agent",
	})
	require.NoError(t, err, "launch agent")
	handler := attachKernelSlackHandler(t, ctx, fixture, launch.Agent.ID, "unavailable-grant", "CUNAVAILABLEGRANT:1.0")
	config, found, err := fixture.Store.Execution().
		GetAgentConfig(ctx, kernelTestProjectID, profile.CurrentConfigID)
	require.NoError(t, err, "load agent config")
	require.True(t, found, "agent config not found")
	configuredModelID := configuredModelIDForKernelConfig(t, ctx, fixture.Store, config)
	grant, err := fixture.Store.Models().GetActiveProjectModelGrantForConfiguredModel(ctx, kernelTestOrgID,
		kernelTestProjectID, configuredModelID)
	require.NoError(t, err, "load active model grant")
	_, err = fixture.Store.Models().DeleteProjectModelGrant(ctx, kernelTestOrgID, kernelTestProjectID, grant.ID)
	require.NoError(t, err, "revoke model grant")
	turn := fixture.admitSlackContentInputTurn(t, ctx, handler, "hello", now.Add(3*time.Millisecond))
	modelClient := &sequenceKernelModel{
		providerModelSlug: "unavailable-grant-model",
		responses: []model.Response{
			{
				ID:         "resp_unreachable",
				Content:    []model.ResponsePart{{Type: "text", Text: "should not respond"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	var postedMessage struct {
		Channel  string `json:"channel"`
		Text     string `json:"text"`
		ThreadTS string `json:"thread_ts"`
	}
	postCount := 0
	postedPath := ""
	postedAuthorization := ""
	var postedDecodeErr error
	integrationHTTPClient := kernelSlackRuntimeHTTPClient(t, "unavailable-grant",
		func(req *http.Request) (*http.Response, error) {
			postCount++
			postedPath = req.URL.Path
			postedAuthorization = req.Header.Get("Authorization")
			postedDecodeErr = json.NewDecoder(req.Body).Decode(&postedMessage)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"ok":true,"channel":"CUNAVAILABLEGRANT","ts":"2.0"}`)),
				Request:    req,
			}, nil
		},
	)
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor: tools.Executor{
			Store:                 fixture.Store,
			IntegrationHTTPClient: integrationHTTPClient,
		},
		OnModelFailure: integrationruntime.RuntimeFailureNotifier{
			Store: fixture.Store, HTTPClient: integrationHTTPClient,
		}.Notify,
		Now: func() time.Time { return now.Add(4 * time.Millisecond) },
	}
	err = executor.ExecuteModelWork(ctx, turn)
	require.NoError(t, err, "execute turn after model grant unavailable")
	require.Equal(t, 1, len(modelClient.responses), "model responded after unavailable grant; remaining responses")
	require.NoError(t, postedDecodeErr, "decode Slack runtime message")
	require.Equal(t, 1, postCount, "Slack runtime message post count")
	require.Equal(t, "/api/chat.postMessage", postedPath, "Slack runtime message path")
	require.Equal(t, "Bearer "+handler.botToken, postedAuthorization, "Slack runtime message authorization")
	require.Equal(t, "CUNAVAILABLEGRANT", postedMessage.Channel, "Slack runtime message = %+v", postedMessage)
	require.Equal(t, "1.0", postedMessage.ThreadTS, "Slack runtime message = %+v", postedMessage)
	require.Equal(t, integrationruntime.AgentRequestFailureMessage, postedMessage.Text, "Slack runtime message = %+v",
		postedMessage)
	assertDurableModelErrorForKernelTest(t, ctx, fixture, launch.Agent.ID, turn.TurnID, "auth",
		"model_grant_unavailable")
	var providerRequestID, providerResponseID string
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
		SELECT context.provider_request_id,
		       context.provider_response_id
		FROM model_call_contexts context
		WHERE context.project_id = $1 AND context.agent_id = $2
		ORDER BY context.created_at DESC, context.id DESC
		LIMIT 1`, kernelTestProjectID, launch.Agent.ID).Scan(&providerRequestID,
		&providerResponseID), "load unavailable-grant attempt evidence")
	require.Empty(t, providerRequestID, "pre-send normal response evidence")
	require.Empty(t, providerResponseID, "pre-send normal response evidence")
}

type kernelSlackRoundTripFunc func(*http.Request) (*http.Response, error)

func (f kernelSlackRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func kernelSlackRuntimeHTTPClient(
	t *testing.T,
	identifier string,
	postMessage kernelSlackRoundTripFunc,
) *http.Client {
	t.Helper()
	identity, err := json.Marshal(map[string]any{
		"ok": true, "team_id": "T_" + identifier,
		"user_id": "B_KERNEL_TEST", "bot_id": "BOT_KERNEL_TEST",
	})
	require.NoError(t, err)
	return &http.Client{Transport: kernelSlackRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		assert.Equal(t, "Bearer xoxb-"+identifier, req.Header.Get("Authorization"))
		if req.URL.Path != "/api/auth.test" {
			return postMessage(req)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(string(identity))),
			Request:    req,
		}, nil
	})}
}

type kernelSlackHandler struct {
	botToken    string
	integration integrationstore.IntegrationRecord
	target      integrationstore.IntegrationTargetRecord
}

func attachKernelSlackHandler(
	t *testing.T,
	ctx context.Context,
	fixture kernelFixture,
	agentID uuid.UUID,
	identifier, providerRef string,
) kernelSlackHandler {
	t.Helper()
	botToken := "xoxb-" + identifier
	secret, _, err := fixture.Store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          kernelTestOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: kernelTestProjectID,
		Name:           "kernel-" + identifier + "-integration-credentials",
		Material: secrets.SlackAppCredentialsMaterial{
			AccessToken:   botToken,
			ClientID:      "client-id",
			ClientSecret:  "client-secret",
			SigningSecret: "signing-secret",
		},
		Actor: kernelTestUserPrincipal(kernelTestUserID),
	})
	require.NoError(t, err, "create integration credential secret")
	const handlerKey = "runtime-notifications"
	integration, err := fixture.Store.Integrations().
		CreateIntegration(ctx, integrationstore.SaveIntegrationInput{
			OrgID: kernelTestOrgID, ProjectID: kernelTestProjectID,
			Name: handlerKey, IntegrationKind: integrationdefinition.SlackThread,
		})
	require.NoError(t, err)
	install, err := fixture.Store.Integrations().
		ConfigureIntegration(ctx, integrationstore.ConfigureIntegrationInput{
			OrgID:                 kernelTestOrgID,
			ProjectID:             kernelTestProjectID,
			IntegrationID:         integration.ID,
			ExpectedSetupRevision: integration.SetupRevision,
			InstalledByUserID:     kernelTestUserID,
			Provider:              integrationdefinition.ProviderSlack,
			ProviderTenantID:      "T_" + identifier,
			ProviderAccountRef:    "A_" + identifier,
			CredentialSecretID:    secret.ID,
			CredentialVersionID:   secret.CurrentVersionID,
			OAuthFlowID:           uuid.Must(uuid.NewV7()),
			ProviderIdentity:      json.RawMessage(`{"bot_user_id":"B_KERNEL_TEST"}`),
		})
	require.NoError(t, err)
	config := fixture.currentAgentConfig(t, ctx, agentID)
	source, err := agentconfig.ParseSource(agentconfig.SourceFormat(config.SourceFormat), []byte(config.Source))
	require.NoError(t, err)
	integrationID := install.ID
	_, _, found := strings.Cut(providerRef, ":")
	require.True(t, found, "runtime-message fixture requires a Slack thread")
	if source.InteractionHandlers == nil {
		source.InteractionHandlers = make(map[string]agentconfig.AgentConfigIntegrationCapabilitySource)
	}
	source.InteractionHandlers[handlerKey] = agentconfig.AgentConfigIntegrationCapabilitySource{}
	raw, err := json.Marshal(source)
	require.NoError(t, err)
	configuredModel := currentConfiguredModelForKernelConfig(t, ctx, fixture.Store, config)
	compiled, err := agentconfig.Compile(agentconfig.SourceFormatJSON, raw, agentconfig.CompileOptions{
		ResolveModelSelection: func(string, string) (agentconfig.ResolvedModelSelection, error) {
			return resolvedKernelAgentConfigModel(configuredModel), nil
		},
		ResolveIntegrationName: func(name string) (agentconfig.IntegrationResolution, error) {
			require.Equal(t, install.Name, name)
			return agentconfig.IntegrationResolution{
				IntegrationID:   integrationID,
				IntegrationKind: install.IntegrationKind,
			}, nil
		},
	})
	require.NoError(t, err)
	_, err = fixture.Store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: executionstore.CreateAgentConfigInput{
			ProjectID: kernelTestProjectID, Source: string(raw), SourceFormat: "json",
			ConfiguredModelID: config.ConfiguredModelID, CompiledDefinition: compiled.CanonicalJSON,
			EffectiveDefinitionHash: compiled.Hash,
		},
		AgentID:                 agentID,
		ExpectedCurrentConfigID: config.ID,
		ActorType:               "user",
		ActorID:                 kernelTestUserID,
		IdempotencyKey:          "kernel-handler-" + identifier,
	})
	require.NoError(t, err)

	tx, err := fixture.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	require.NoError(t, integrationstore.LockIntegrationsTx(ctx, tx, kernelTestProjectID, nil, install.ID))
	address := integrationstore.ConversationAddress{Kind: "thread", Ref: providerRef}
	require.NoError(t, integrationstore.LockConversationTx(ctx, tx, kernelTestProjectID, install.ID, address))
	_, err = tx.Exec(ctx, "SELECT id FROM agents WHERE project_id = $1 AND id = $2 FOR UPDATE", kernelTestProjectID,
		agentID)
	require.NoError(t, err)
	target, err := fixture.Store.Integrations().
		EnsureConversationTargetTx(ctx, tx, integrationstore.EnsureConversationTargetInput{
			ProjectID: kernelTestProjectID, AgentID: agentID, IntegrationID: install.ID,
			Address: address, LaunchKey: "default",
		})
	require.NoError(t, err)
	require.NoError(t, fixture.Store.Integrations().
		AssignAgentIntegrationConversationTx(ctx, tx, kernelTestProjectID, agentID, install.ID, address))
	require.NoError(t, tx.Commit(ctx))
	return kernelSlackHandler{botToken: botToken, integration: install, target: target}
}

func (f kernelFixture) admitSlackContentInputTurn(
	t *testing.T,
	ctx context.Context,
	handler kernelSlackHandler,
	text string,
	now time.Time,
) ModelWorkExecution {
	t.Helper()
	agentID := handler.target.AgentID
	inbox := f.Store.Integrations()
	scope, err := integrationdefinition.ParseConversation(handler.integration.Provider, handler.target.ScopeKind,
		handler.target.ScopeRef)
	require.NoError(t, err)
	conversation, err := scope.ConversationJSON()
	require.NoError(t, err)
	_, err = inbox.CreateIntegrationSubscription(ctx, integrationstore.CreateIntegrationSubscriptionInput{
		OrgID: kernelTestOrgID, ProjectID: kernelTestProjectID, AgentID: agentID,
		IntegrationID: handler.integration.ID, Conversation: conversation,
	})
	require.NoError(t, err)
	actor, err := executionstore.IntegrationActorParams(handler.integration, "U_KERNEL_TEST", nil)
	require.NoError(t, err)
	event := integrationruntime.IntegrationEvent{
		Event:         integrationdefinition.Event{Kind: integrationdefinition.EventMessage, Scope: scope},
		SemanticKey:   "kernel-slack-input-" + agentID.String(),
		ContentBlocks: mustKernelJSON([]map[string]string{{"type": "text", "text": text}}),
		Actor:         actor,
	}
	_, _, err = inbox.AcceptIntegrationReceipt(ctx, integrationstore.VerifiedIntegrationReceipt{
		ProjectID: kernelTestProjectID, IntegrationID: handler.integration.ID,
		ReceiptKey: event.SemanticKey, Payload: event.ContentBlocks,
	})
	require.NoError(t, err)
	receipt, found, err := inbox.ClaimIntegrationInbox(ctx, integrationstore.ClaimIntegrationInboxInput{
		ProjectID: kernelTestProjectID, IntegrationID: handler.integration.ID, LeaseDuration: time.Minute,
	})
	require.NoError(t, err)
	require.True(t, found)
	router := integrationruntime.NewIntegrationRouter(f.Store.Execution(), inbox)
	plan, _, err := router.Freeze(ctx, receipt.Lease(), &event, nil)
	require.NoError(t, err)
	require.Len(t, plan.Recipients, 1)
	results, err := router.Admit(ctx, receipt.Lease(), nil)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.NotNil(t, results[0].Input)
	require.True(t, results[0].Input.Created)
	require.Equal(t, handler.target.ID, results[0].Input.AgentInput.IntegrationTargetID)
	selection, err := f.Store.Execution().GetInteractionSelection(ctx, kernelTestProjectID, agentID)
	require.NoError(t, err)
	require.Equal(t, executionstore.InteractionSelection{AutoSelect: true}, selection,
		"queued Slack content must not select a destination before turn admission")
	claim, found, err := f.Store.Execution().ClaimNextAgentWork(ctx, kernelTestClaimInput(now.Add(2*time.Millisecond)))
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, executionstore.AgentWorkModel, claim.Kind)
	require.Equal(t, agentID, claim.AgentID)
	require.Equal(t, []uuid.UUID{results[0].Input.AgentInput.ID}, claim.Model.InputIDs)
	selection, err = f.Store.Execution().GetInteractionSelection(ctx, kernelTestProjectID, agentID)
	require.NoError(t, err)
	require.Equal(t, executionstore.InteractionSelection{
		AutoSelect: true, IntegrationTargetID: handler.target.ID, HandlerKey: handler.integration.Name,
	}, selection, "admitted Slack origin selects the configured handler")
	return modelWorkExecutionFromClaimForKernelTest(claim, now.Add(3*time.Millisecond))
}

func TestAgentExecutorSettlesTurnWhenConfiguredModelWasDeleted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	agentID, userID := fixture.createAgent(t, ctx, "openai/deleted-configured-model", now)
	config := fixture.currentAgentConfig(t, ctx, agentID)
	configuredModel := currentConfiguredModelForKernelConfig(t, ctx, fixture.Store, config)
	grant, err := fixture.Store.Models().GetActiveProjectModelGrantForConfiguredModel(ctx, kernelTestOrgID,
		kernelTestProjectID, configuredModel.ID)
	require.NoError(t, err, "load configured-model grant")
	_, err = fixture.Store.Models().DeleteProjectModelGrant(ctx, kernelTestOrgID, kernelTestProjectID, grant.ID)
	require.NoError(t, err, "revoke configured-model grant")
	_, err = fixture.Store.Models().DeleteConfiguredModel(ctx, kernelTestOrgID, configuredModel.ID)
	require.NoError(t, err, "delete configured model")

	work := fixture.admitContentInputTurn(t, ctx, agentID, userID, "continue", now.Add(time.Millisecond))
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: modelprovider.Resolver{Models: fixture.Store.Models(), Secrets: fixture.Store.Secrets()},
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return now.Add(2 * time.Millisecond) },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, work), "execute turn after configured model deletion")
	assertDurableModelErrorForKernelTest(t, ctx, fixture, agentID, work.TurnID, "invalid_request",
		"configured_model_revision_unavailable")
}

func TestAgentExecutorAllowsPreparedAttemptAcrossGrantReplacement(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		change func(
			t *testing.T,
			ctx context.Context,
			fixture kernelFixture,
			config executionstore.AgentConfigRecord,
		) (uuid.UUID, func() (uuid.UUID, error))
	}{
		{
			name: "grant replacement",
			change: func(
				t *testing.T,
				ctx context.Context,
				fixture kernelFixture,
				config executionstore.AgentConfigRecord,
			) (uuid.UUID, func() (uuid.UUID, error)) {
				configuredModelID := configuredModelIDForKernelConfig(t, ctx, fixture.Store, config)
				originalGrantID := currentProjectModelGrantIDForKernelConfig(t, ctx, fixture.Store, config)
				return originalGrantID, func() (uuid.UUID, error) {
					if _, err := fixture.Store.Models().DeleteProjectModelGrant(ctx, kernelTestOrgID,
						kernelTestProjectID, originalGrantID); err != nil {
						return uuid.Nil, err
					}
					grant, err := fixture.Store.Models().CreateProjectModelGrant(
						ctx,
						modelstore.CreateProjectModelGrantInput{
							OrgID:             kernelTestOrgID,
							ProjectID:         kernelTestProjectID,
							ConfiguredModelID: configuredModelID,
						},
					)
					return grant.ID, err
				}
			},
		},
		{
			name: "credential rotation",
			change: func(
				t *testing.T,
				ctx context.Context,
				fixture kernelFixture,
				config executionstore.AgentConfigRecord,
			) (uuid.UUID, func() (uuid.UUID, error)) {
				configuredModel := currentConfiguredModelForKernelConfig(t, ctx, fixture.Store, config)
				provider, err := fixture.Store.Models().GetModelProviderConfig(ctx, config.OrgID,
					configuredModel.ModelProviderConfigID)
				require.NoError(t, err, "load model provider")
				credential, err := fixture.Store.Secrets().
					GetSecret(ctx, config.OrgID, provider.CredentialSecretID)
				require.NoError(t, err, "load model credential")
				return credential.CurrentVersionID, func() (uuid.UUID, error) {
					_, version, err := fixture.Store.Secrets().CreateSecretVersion(
						ctx,
						secretstore.CreateSecretVersionInput{
							OrgID:    kernelTestOrgID,
							SecretID: provider.CredentialSecretID,
							Material: secrets.GenericMaterial{Value: "rotated-kernel-model-key"},
							Actor:    kernelTestUserPrincipal(kernelTestUserID),
						},
					)
					return version.ID, err
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			fixture := newKernelFixture(t, ctx)
			agentID, userID := fixture.createAgent(t, ctx, "openai/kernel-test", fixture.Now)
			turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "finish the prepared request",
				fixture.Now.Add(time.Second))
			previousID, change := tc.change(t, ctx, fixture, fixture.currentAgentConfig(t, ctx, agentID))

			var changeOnce sync.Once
			var changedID uuid.UUID
			var changeErr error
			modelClient := &sequenceKernelModel{
				providerModelSlug: "kernel-test",
				afterPrepare: func() {
					changeOnce.Do(func() {
						changedID, changeErr = change()
					})
				},
				responses: []model.Response{
					{
						ID:         "resp_after_prepared_change",
						Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "prepared request completed"}},
						StopReason: model.StopReasonEndTurn,
					},
				},
			}
			executor := AgentExecutor{
				Store:         fixture.Store,
				ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
				ToolExecutor:  tools.Executor{Store: fixture.Store},
				Now:           func() time.Time { return fixture.Now.Add(2 * time.Second) },
			}
			require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute prepared request race")
			require.NoError(t, changeErr, "change model access after request preparation")
			require.NotEqual(t, uuid.Nil, changedID, "model access was not changed")
			require.NotEqual(t, previousID, changedID, "model access was not changed")
			require.Equal(t, 1, modelClient.preparedCount(), "prepared/responded")
			require.Equal(t, 1, modelClient.respondedCount(), "prepared/responded")
			var succeeded int
			require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM model_call_contexts
WHERE project_id = $1
  AND agent_id = $2
  AND input_event_sequence = $3
  AND state = 'succeeded'
  AND attempt_number = 1`,
				kernelTestProjectID,
				agentID,
				turn.OpeningEventSequence,
			).Scan(&succeeded), "count completed prepared attempt")
			require.Equal(t, 1, succeeded, "completed prepared attempts")
		})
	}
}

func TestAgentExecutorRecordsErrorWhenCurrentModelLacksRequiredToolSupport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	sourceYAML := `
instruction: Use the configured tool.
model:
  provider_config: openai-prod
  name: tool-support-model
tools:
  run_command: {}
`
	profile := fixture.createConfigAndProfileBookmark(t, ctx, "Kernel Tool Support", "kernel-tool-support-agent",
		sourceYAML)
	launch, err := fixture.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      kernelTestProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     kernelTestUserPrincipal(kernelTestUserID),
		IdempotencyKey: "kernel-tool-support-agent",
	})
	require.NoError(t, err, "launch agent")
	config, found, err := fixture.Store.Execution().
		GetAgentConfig(ctx, kernelTestProjectID, profile.CurrentConfigID)
	require.NoError(t, err, "load agent config")
	require.True(t, found, "agent config not found")
	configuredModel := currentConfiguredModelForKernelConfig(t, ctx, fixture.Store, config)
	supportsTools := false
	_, err = fixture.Store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
		OrgID:                 kernelTestOrgID,
		ModelProviderConfigID: configuredModel.ModelProviderConfigID,
		ID:                    configuredModel.ID,
		SupportsTools:         &supportsTools,
	})
	require.NoError(t, err, "disable model tool support")
	turn := fixture.admitContentInputTurn(t, ctx, launch.Agent.ID, kernelTestUserID, "hello",
		now.Add(3*time.Millisecond))
	modelClient := &sequenceKernelModel{
		providerModelSlug: "tool-support-model",
		capabilities:      model.Capabilities{SupportsTools: &supportsTools},
		responses: []model.Response{
			{
				ID:         "resp_unreachable",
				Content:    []model.ResponsePart{{Type: "text", Text: "should not respond"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return now.Add(4 * time.Millisecond) },
	}
	err = executor.ExecuteModelWork(ctx, turn)
	require.NoError(t, err, "execute turn with unsupported required tools")
	require.Equal(t, 0, modelClient.preparedCount(), "model prepared")
	assertDurableModelErrorForKernelTest(t, ctx, fixture, launch.Agent.ID, turn.TurnID, "invalid_request",
		"required_tools_unsupported")
}
