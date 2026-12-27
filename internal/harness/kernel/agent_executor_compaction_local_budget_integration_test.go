//go:build integration

package kernel

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/harness/tools"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/stretchr/testify/require"
)

func TestAgentExecutorSendsFittingRequestAfterHighUsageTruncation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	agentID, userID := fixture.createAgentWithModelOptions(t, ctx, "openai/kernel-test", fixture.Now,
		kernelConfiguredModelOptions{ContextWindowTokens: new(10_000), MaxOutputTokens: new(6_000)})

	const replayMarker = "preserved-reasoning-replay"
	firstModel := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		capabilities:      model.Capabilities{ContextWindowTokens: 10_000, MaxOutputTokens: new(6_000)},
		responses: []model.Response{{
			ID:                      "resp_large_hidden_reasoning",
			ServedProviderModelSlug: "router/fallback-model",
			ProviderReplay: json.RawMessage(
				`[{"type":"reasoning","encrypted_content":"` + replayMarker + `"},` +
					`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"short visible truncated response"}]}]`,
			),
			Content:    []model.ResponsePart{{Type: "text", Text: "short visible truncated response"}},
			StopReason: model.StopReasonMaxTokens,
			Usage: model.Usage{
				InputTokens:     modelenvelope.Reported(1_450),
				OutputTokens:    modelenvelope.Reported(5_000),
				ReasoningTokens: modelenvelope.Reported(4_990),
			},
		}},
	}
	firstTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID,
		"seed a response with provider usage that is much larger than its visible content",
		fixture.Now.Add(time.Second))
	firstExecutor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, firstModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return fixture.Now.Add(2 * time.Second) },
	}
	require.NoError(t, firstExecutor.ExecuteModelWork(ctx, firstTurn), "execute first turn")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		firstTurn.RuntimeLockID), "release first runtime lock")

	currentModel := &sequenceKernelModel{
		providerModelSlug:           "kernel-test",
		preparedInputTokenEstimator: func(modelcontext.Bundle) int { return 500 },
		capabilities:                model.Capabilities{ContextWindowTokens: 10_000, MaxOutputTokens: new(6_000)},
		responses: []model.Response{{
			ID:         "resp_current_request",
			Content:    []model.ResponsePart{{Type: "text", Text: "current fitting request was sent"}},
			StopReason: model.StopReasonEndTurn,
		}},
	}
	currentTurn := fixture.admitSteeringInputsTurn(t, ctx, agentID, userID,
		[]string{"continue with the current fitting request"}, fixture.Now.Add(3*time.Second))
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, currentModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return fixture.Now.Add(4 * time.Second) },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, currentTurn), "execute current fitting turn")
	require.Equal(t, 1, currentModel.respondedCount(), "current turn sent")
	request := currentModel.responded[0]
	require.Len(t, request.ProviderReplays, 1, "max-token replay was not preserved")
	require.Contains(t, string(request.ProviderReplays[0]), replayMarker, "max-token replay was not preserved")
	if body := string(request.ProviderRequest); !strings.Contains(body, "short visible truncated response") ||
		!strings.Contains(body, "continue with the current fitting request") {
		t.Fatalf("current prepared request contains the wrong prior surface: %s", body)
	}

	var priorInput, priorOutput, priorReasoning int
	var priorReplayPreserved bool
	var servedModel string
	if err := fixture.Pool.QueryRow(ctx, `
		SELECT context.input_tokens_total,
		       context.output_tokens_total,
		       context.reasoning_output_tokens,
		       output.provider_replay IS NOT NULL,
		       output.served_provider_model_slug
		FROM model_call_contexts context
		JOIN model_outputs output
		  ON output.agent_id = context.agent_id
		 AND output.model_call_context_id = context.id
		WHERE context.project_id = $1
		  AND context.agent_id = $2
		  AND context.input_event_sequence = $3`,
		kernelTestProjectID,
		agentID,
		firstTurn.OpeningEventSequence,
	).Scan(&priorInput, &priorOutput, &priorReasoning, &priorReplayPreserved, &servedModel); err != nil {
		t.Fatalf("load prior provider evidence: %v", err)
	}
	require.Equal(t, 1_450, priorInput, "prior evidence")
	require.Equal(t, 5_000, priorOutput, "prior evidence")
	require.Equal(t, 4_990, priorReasoning, "prior evidence")
	require.True(t, priorReplayPreserved, "prior evidence")
	require.Equal(t, "router/fallback-model", servedModel, "prior evidence")

	var compactionContexts, checkpoints, finalOutputs int
	if err := fixture.Pool.QueryRow(ctx, `
		SELECT count(*)
		FROM model_call_contexts context
		WHERE context.project_id = $1
		  AND context.agent_id = $2
		  AND context.operation_kind = 'compaction'`, kernelTestProjectID, agentID).Scan(&compactionContexts); err != nil {
		t.Fatalf("count unexpected compaction contexts: %v", err)
	}
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
		SELECT count(*)
		FROM context_checkpoints checkpoint
		JOIN agents agent ON agent.id = checkpoint.agent_id
		WHERE agent.project_id = $1 AND checkpoint.agent_id = $2`, kernelTestProjectID, agentID).Scan(
		&checkpoints,
	), "count unexpected checkpoints")
	if err := fixture.Pool.QueryRow(
		ctx,
		`SELECT count(*) FROM agent_events event JOIN agents agent ON agent.id = event.agent_id JOIN content_blocks block ON block.agent_id = event.agent_id AND block.owner_model_output_id = event.model_output_id WHERE agent.project_id = $1 AND event.agent_id = $2 AND event.turn_id = $3 AND block.block_kind = 'text' AND block.text_content = 'current fitting request was sent'`,
		kernelTestProjectID, agentID, currentTurn.TurnID,
	).
		Scan(&finalOutputs); err != nil {
		t.Fatalf("count current output: %v", err)
	}
	require.Equal(t, 0, compactionContexts, "current request state compactions")
	require.Equal(t, 0, checkpoints, "current request state compactions")
	require.Equal(t, 1, finalOutputs, "current request state compactions")
}

func TestAgentExecutorCompactionKeepsRecentRawTail(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	providerName := "openai-keep-recent-prod"
	configuredModelName := "kernel-keep-recent-test"
	provider := storagefixture.EnsureModelProvider(t, ctx, fixture.Store.Models(), fixture.Store.Secrets(),
		storagefixture.ModelProviderInput{OrgID: kernelTestOrgID, UserID: kernelTestUserID, Name: providerName})
	input := storagefixture.DefaultModelInput(kernelTestOrgID, provider.ID, configuredModelName)
	input.ContextWindowTokens, input.MaxOutputTokens, input.DefaultMaxOutputTokens = 3500, new(64), new(64)
	configuredModel := storagefixture.SeedModel(t, ctx, fixture.Store.Models(), kernelTestProjectID, input)
	sourceYAML := "instruction: Help the user make progress.\nmodel:\n  provider_config: " + providerName + "\n  name: " +
		configuredModelName +
		"\n"
	compiled, err := agentconfig.Compile(agentconfig.SourceFormatYAML, []byte(sourceYAML), agentconfig.CompileOptions{
		ResolveModelSelection: func(
			providerConfigName string,
			selectedModelName string,
		) (agentconfig.ResolvedModelSelection, error) {
			return resolvedKernelAgentConfigModel(configuredModel), nil
		},
	})
	require.NoError(t, err, "compile keep-recent config")
	config, err := fixture.Store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID:               kernelTestProjectID,
		Source:                  sourceYAML,
		SourceFormat:            "yaml",
		ConfiguredModelID:       configuredModel.ID,
		CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
		EffectiveDefinitionHash: compiled.Hash,
	})
	require.NoError(t, err, "create keep-recent agent config")
	profile, err := fixture.Store.Execution().CreateAgentProfile(ctx, executionstore.CreateAgentProfileInput{
		ProjectID:       kernelTestProjectID,
		Name:            "Kernel Keep Recent",
		CurrentConfigID: config.ID,
		IdempotencyKey:  "kernel-keep-recent-profile",
	})
	require.NoError(t, err, "create keep-recent profile")
	launch, err := fixture.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      kernelTestProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  config.ID,
		LaunchedBy:     kernelTestUserPrincipal(kernelTestUserID),
		IdempotencyKey: "kernel-keep-recent-launch",
	})
	require.NoError(t, err, "launch keep-recent agent")
	agentID, userID := launch.Agent.ID, kernelTestUserID

	oldNeedle := "OLD_HISTORY_TO_SUMMARIZE " + strings.Repeat("compactable old payload ", 400)
	oldModel := &sequenceKernelModel{
		providerModelSlug: configuredModelName,
		capabilities:      model.Capabilities{ContextWindowTokens: 10000, MaxOutputTokens: new(64)},
		responses: []model.Response{{
			ID:         "resp_old_history",
			Content:    []model.ResponsePart{{Type: "text", Text: "old history accepted"}},
			StopReason: model.StopReasonEndTurn,
		}},
	}
	oldTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, oldNeedle, fixture.Now.Add(time.Second))
	oldExecutor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, oldModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return fixture.Now.Add(2 * time.Second) },
	}
	require.NoError(t, oldExecutor.ExecuteModelWork(ctx, oldTurn), "execute old history turn")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		oldTurn.RuntimeLockID), "release old history lock")

	recentNeedle := "RECENT_RAW_TAIL_MUST_REMAIN_VISIBLE " + strings.Repeat("recent detail ", 80)
	recentModel := &sequenceKernelModel{
		providerModelSlug: configuredModelName,
		capabilities:      model.Capabilities{ContextWindowTokens: 10000, MaxOutputTokens: new(64)},
		responses: []model.Response{{
			ID:         "resp_recent_tail",
			Content:    []model.ResponsePart{{Type: "text", Text: "recent tail accepted"}},
			StopReason: model.StopReasonEndTurn,
		}},
	}
	recentTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, recentNeedle, fixture.Now.Add(3*time.Second))
	recentExecutor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, recentModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return fixture.Now.Add(4 * time.Second) },
	}
	require.NoError(t, recentExecutor.ExecuteModelWork(ctx, recentTurn), "execute recent tail turn")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		recentTurn.RuntimeLockID), "release recent tail lock")

	retryModel := &sequenceKernelModel{
		providerModelSlug: configuredModelName,
		preparedInputTokenEstimator: func(bundle modelcontext.Bundle) int {
			if bundle.ContextCheckpoint != nil || isCompactionRequestBundle(bundle) {
				return 500
			}
			return 4_000
		},
		capabilities: model.Capabilities{ContextWindowTokens: 3500, MaxOutputTokens: new(64)},
		responses: []model.Response{
			{
				ID:         "resp_recent_tail_summary",
				Content:    []model.ResponsePart{{Type: "text", Text: "The old compactable payload was summarized."}},
				StopReason: model.StopReasonEndTurn,
			},
			{
				ID:         "resp_after_recent_tail_compaction",
				Content:    []model.ResponsePart{{Type: "text", Text: "continued with recent raw tail"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	retryTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID,
		"continue with the recent detail "+strings.Repeat("final pressure ", 100), fixture.Now.Add(5*time.Second))
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, retryModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return fixture.Now.Add(6 * time.Second) },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, retryTurn), "execute keep-recent retry turn")
	require.Equal(t, 1, retryModel.respondedCount(), "keep-recent retry prepared")
	finalTurn := continueTurnOnNewLeaseForKernelTest(t, ctx, fixture, retryTurn, fixture.Now.Add(7*time.Second))
	require.NoError(t, executor.ExecuteModelWork(ctx, finalTurn), "execute keep-recent post-compaction turn")
	require.Equal(t, 2, retryModel.respondedCount(), "keep-recent retry prepared")
	summaryRequest := string(retryModel.responded[0].ProviderRequest)
	require.Contains(t, summaryRequest, "OLD_HISTORY_TO_SUMMARIZE",
		"summary request did not include old compactable history: %s", summaryRequest)
	require.NotContains(t, summaryRequest, recentNeedle, "summary request compacted recent raw tail")
	require.NotContains(t, summaryRequest, "recent tail accepted", "summary request compacted recent raw tail")
	retryRequest := string(retryModel.responded[1].ProviderRequest)
	if !strings.Contains(retryRequest, "The old compactable payload was summarized.") ||
		!strings.Contains(retryRequest, recentNeedle) ||
		!strings.Contains(retryRequest, "recent tail accepted") {
		t.Fatalf("retry request did not include summary plus complete recent raw turn: %s", retryRequest)
	}
	require.NotContains(t, retryRequest, "OLD_HISTORY_TO_SUMMARIZE",
		"retry request retained compacted old history raw: %s", retryRequest)

	var summarizedThrough, recentInputSequence int64
	if err := fixture.Pool.QueryRow(
		ctx,
		`SELECT checkpoint.summarized_through_event_sequence FROM context_checkpoints checkpoint JOIN agents agent ON agent.id = checkpoint.agent_id WHERE agent.project_id = $1 AND checkpoint.agent_id = $2`,
		kernelTestProjectID, agentID,
	).
		Scan(&summarizedThrough); err != nil {
		t.Fatalf("load keep-recent checkpoint: %v", err)
	}
	if err := fixture.Pool.QueryRow(
		ctx,
		`SELECT event.sequence FROM agent_events event JOIN agents agent ON agent.id = event.agent_id WHERE agent.project_id = $1 AND event.agent_id = $2 AND event.agent_input_id = $3`,
		kernelTestProjectID, agentID, recentTurn.InputIDs[0],
	).
		Scan(&recentInputSequence); err != nil {
		t.Fatalf("load recent input sequence: %v", err)
	}
	require.Less(t, summarizedThrough, recentInputSequence, "checkpoint summarized through")
}

func TestAgentExecutorCompactsMultiInputTurnAfterLocalBudgetOverflow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	agentID, userID := fixture.createAgent(t, ctx, "openai/kernel-test", fixture.Now)

	firstModel := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		responses: []model.Response{{
			ID:         "resp_multi_large_history",
			Content:    []model.ResponsePart{{Type: "text", Text: "large multi-input history accepted"}},
			StopReason: model.StopReasonEndTurn,
		}},
	}
	largeText := "large multi-input history " + strings.Repeat("context payload ", 180)
	firstTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, largeText, fixture.Now.Add(time.Second))
	firstExecutor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, firstModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return fixture.Now.Add(2 * time.Second) },
	}
	require.NoError(t, firstExecutor.ExecuteModelWork(ctx, firstTurn), "execute first turn")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		firstTurn.RuntimeLockID), "release first runtime lock")

	retryModel := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		capabilities:      model.Capabilities{ContextWindowTokens: 1300, MaxOutputTokens: new(64)},
		responses: []model.Response{
			{
				ID: "resp_multi_budget_summary",
				Content: []model.ResponsePart{
					{Type: "text", Text: "The earlier oversized history has been compacted for a multi-input turn."},
				},
				StopReason: model.StopReasonEndTurn,
			},
			{
				ID:         "resp_after_multi_budget_compaction",
				Content:    []model.ResponsePart{{Type: "text", Text: "continued after multi-input budget compaction"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	retryTurn := fixture.admitSteeringInputsTurn(
		t,
		ctx,
		agentID,
		userID,
		[]string{
			"first steering continuation " + strings.Repeat("retained detail ", 50),
			"second steering continuation " + strings.Repeat("retained detail ", 50),
		},
		fixture.Now.Add(3*time.Second),
	)
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, retryModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return fixture.Now.Add(4 * time.Second) },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, retryTurn), "execute multi-input budget retry turn")
	require.Equal(t, 1, retryModel.respondedCount(), "multi-input budget retry prepared")
	finalTurn := continueTurnOnNewLeaseForKernelTest(t, ctx, fixture, retryTurn, fixture.Now.Add(5*time.Second))
	require.NoError(t, executor.ExecuteModelWork(ctx, finalTurn), "execute multi-input post-compaction turn")
	require.Equal(t, 2, retryModel.respondedCount(), "multi-input budget retry prepared")

	var compactionWatermark int64
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
			SELECT mcc.input_event_sequence
			FROM context_checkpoints checkpoint
			JOIN model_call_contexts mcc ON mcc.agent_id = checkpoint.agent_id
		  AND mcc.id = checkpoint.producer_model_call_context_id
		JOIN LATERAL (
			  SELECT opening.turn_id
			  FROM agent_events opening
			  WHERE opening.agent_id = mcc.agent_id
		    AND opening.is_opening_event
		    AND opening.sequence <= mcc.input_event_sequence
		  ORDER BY opening.sequence DESC, opening.id DESC
		  LIMIT 1
		) context_turn ON true
			WHERE mcc.project_id = $1
			  AND checkpoint.agent_id = $2
		  AND context_turn.turn_id = $3`, kernelTestProjectID, agentID, retryTurn.TurnID).Scan(
		&compactionWatermark,
	), "load compaction model context watermark")
	require.Greater(t, compactionWatermark, int64(0), "compaction model context watermark")
	var finalOutputs int
	if err := fixture.Pool.QueryRow(
		ctx,
		`SELECT count(*) FROM agent_events event JOIN agents agent ON agent.id = event.agent_id JOIN content_blocks block ON block.agent_id = event.agent_id AND block.owner_model_output_id = event.model_output_id WHERE agent.project_id = $1 AND event.agent_id = $2 AND event.turn_id = $3 AND block.block_kind = 'text' AND block.text_content = 'continued after multi-input budget compaction'`,
		kernelTestProjectID, agentID, retryTurn.TurnID,
	).
		Scan(&finalOutputs); err != nil {
		t.Fatalf("count final multi-input budget output: %v", err)
	}
	require.Equal(t, 1, finalOutputs, "final multi-input budget output count")
}

func TestAgentExecutorCompactionKeepsToolCallResultGroupRaw(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	agentID, userID := fixture.createAgentWithModelOptions(t, ctx, "openai/kernel-test", fixture.Now,
		kernelConfiguredModelOptions{ContextWindowTokens: new(1600), MaxOutputTokens: new(64)}, "run_command")
	userNeedle := "pre-tool user instruction " + strings.Repeat("compactable user history ", 120)
	commandNeedle := "TOOL_GROUP_MUST_STAY_RAW"
	toolInput := json.RawMessage(`{"command":"printf '` + commandNeedle + `\n' ` + strings.Repeat("&& true ", 80) + `"}`)
	modelClient := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		preparedInputTokenEstimator: func(bundle modelcontext.Bundle) int {
			if bundle.ContextCheckpoint != nil || isCompactionRequestBundle(bundle) {
				return 500
			}
			if len(bundle.ToolResults) > 0 {
				return 2_000
			}
			return 500
		},
		capabilities: model.Capabilities{ContextWindowTokens: 1600, MaxOutputTokens: new(64)},
		responses: []model.Response{
			{
				ID:         "resp_tool_call_before_compaction",
				StopReason: model.StopReasonToolUse,
				Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{{
					ID:    "call_split_turn_tool",
					Name:  "run_command",
					Input: toolInput,
				}}),
			},
			{
				ID: "resp_split_turn_summary",
				Content: []model.ResponsePart{
					{Type: "text", Text: "The compacted user instruction asked the agent to continue after tool execution."},
				},
				StopReason: model.StopReasonEndTurn,
			},
			{
				ID: "resp_after_split_turn_compaction",
				Content: []model.ResponsePart{
					{Type: "text", Text: "continued after preserving the raw tool call and result group"},
				},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, userNeedle, fixture.Now.Add(time.Second))
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return fixture.Now.Add(2 * time.Second) },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute split-turn compaction")
	require.Equal(t, 1, modelClient.respondedCount(), "prepared")
	scope := executeNextToolWork(t, ctx, fixture, executor, turn)
	select {
	case <-scope.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("split-turn tool work did not finish")
	}
	require.NoError(t, scope.Err(), "execute split-turn tool work")
	compactionTurn := executeNextModelWork(t, ctx, fixture, executor, turn)
	require.Equal(t, 2, modelClient.respondedCount(), "prepared")
	finalTurn := continueTurnOnNewLeaseForKernelTest(t, ctx, fixture, compactionTurn, fixture.Now.Add(4*time.Second))
	require.NoError(t, executor.ExecuteModelWork(ctx, finalTurn), "execute split-turn post-compaction call")
	require.Equal(t, 3, modelClient.respondedCount(), "prepared")
	summaryRequest := string(modelClient.responded[1].ProviderRequest)
	require.Contains(t, summaryRequest, "compactable user history",
		"summary request did not include compactable user history: %s", summaryRequest)
	require.NotContains(t, summaryRequest, commandNeedle,
		"summary request split tool group into checkpoint source: %s", summaryRequest)
	retryRequest := string(modelClient.responded[2].ProviderRequest)
	if !strings.Contains(retryRequest, "The compacted user instruction") ||
		!strings.Contains(retryRequest, commandNeedle) ||
		!strings.Contains(retryRequest, "no_active_agent_machine_binding") {
		t.Fatalf("retry request did not contain summary plus raw tool group/result: %s", retryRequest)
	}
	var summarizedThrough int64
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT summarized_through_event_sequence
	FROM context_checkpoints checkpoint
	JOIN agents agent ON agent.id = checkpoint.agent_id
	WHERE agent.project_id = $1 AND checkpoint.agent_id = $2
`, kernelTestProjectID, agentID).
		Scan(&summarizedThrough), "load split-turn checkpoint")
	var toolCallEventSequence, toolResultEventSequence int64
	if err := fixture.Pool.QueryRow(ctx, `
SELECT min(CASE WHEN event.event_kind = 'model_output' THEN event.sequence END),
       min(CASE WHEN event.event_kind = 'tool_result' THEN event.sequence END)
	FROM agent_events event
	JOIN agents agent ON agent.id = event.agent_id
	WHERE agent.project_id = $1 AND event.agent_id = $2 AND event.turn_id = $3
`, kernelTestProjectID, agentID, turn.TurnID).Scan(&toolCallEventSequence, &toolResultEventSequence); err != nil {
		t.Fatalf("load tool group event sequences: %v", err)
	}
	require.Equal(t, toolCallEventSequence-1, summarizedThrough,
		"checkpoint summarized through range before raw tool group %d..%d", toolCallEventSequence, toolResultEventSequence)
	var finalOutputs int
	if err := fixture.Pool.QueryRow(
		ctx,
		`SELECT count(*) FROM agent_events event JOIN agents agent ON agent.id = event.agent_id JOIN content_blocks block ON block.agent_id = event.agent_id AND block.owner_model_output_id = event.model_output_id WHERE agent.project_id = $1 AND event.agent_id = $2 AND event.turn_id = $3 AND block.block_kind = 'text' AND block.text_content = 'continued after preserving the raw tool call and result group'`,
		kernelTestProjectID, agentID, turn.TurnID,
	).
		Scan(&finalOutputs); err != nil {
		t.Fatalf("count split-turn final output: %v", err)
	}
	require.Equal(t, 1, finalOutputs, "final output count")
}

func TestAgentExecutorStopsWhenCompactionLeavesOversizedUnansweredOpening(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	agentID, userID := fixture.createAgent(t, ctx, "openai/kernel-test", fixture.Now)

	seedModel := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		responses: []model.Response{{
			ID:         "resp_serialized_candidate_seed",
			Content:    []model.ResponsePart{{Type: "text", Text: "seed output " + strings.Repeat("durable detail ", 50)}},
			StopReason: model.StopReasonEndTurn,
		}},
	}
	seedTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID,
		"seed input "+strings.Repeat("serialized candidate history ", 50), fixture.Now.Add(time.Second))
	seedExecutor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, seedModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return fixture.Now.Add(2 * time.Second) },
	}
	require.NoError(t, seedExecutor.ExecuteModelWork(ctx, seedTurn), "execute serialized-candidate seed")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		seedTurn.RuntimeLockID), "release serialized-candidate seed runtime")

	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID,
		"current input "+strings.Repeat("must remain semantically represented ", 50), fixture.Now.Add(3*time.Second))
	watermark, err := fixture.Store.Execution().MaxEventSequence(ctx, kernelTestProjectID, agentID)
	require.NoError(t, err, "load serialized-candidate watermark")
	require.Equal(t, int64(4), watermark, "serialized-candidate watermark/opening")
	require.Equal(t, int64(4), turn.OpeningEventSequence, "serialized-candidate watermark/opening")

	compactionModel := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		capabilities: model.Capabilities{
			ContextWindowTokens:    10_000,
			MaxOutputTokens:        new(1_024),
			DefaultMaxOutputTokens: 1_024,
		},
		preparedInputTokenEstimator: func(bundle modelcontext.Bundle) int {
			if isCompactionRequestBundle(bundle) {
				return 500
			}
			if bundle.ContextCheckpoint != nil &&
				(strings.Contains(bundle.ContextCheckpoint.Summary, "[Earlier conversation compacted.]") ||
					strings.Contains(bundle.ContextCheckpoint.Summary, "[Additional closed history compacted.]")) {
				return 500
			}
			return 9_000
		},
		responses: []model.Response{completeProgressiveSummaryResponse("Earlier seed history remains relevant.")},
	}
	runNow := fixture.Now.Add(4 * time.Second)
	executor := AgentExecutor{
		Store: fixture.Store,
		ContextBuilder: modelcontext.Builder{
			Store: modelcontext.NewStore(fixture.Store.Execution(), fixture.Store.Artifacts(), fixture.Store.Integrations()),
		},
		ModelResolver: liveTestModelResolver(fixture.Store, compactionModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return runNow },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute oversized unanswered opening")
	require.Equal(t, 1, compactionModel.respondedCount(), "serialized-candidate provider calls")
	turn = continueTurnOnNewLeaseForKernelTest(t, ctx, fixture, turn, runNow.Add(time.Second))
	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute normal request after checkpoint")
	require.Equal(t, 1, compactionModel.respondedCount(), "oversized normal request must not bypass compaction")
	var errorCode string
	require.NoError(t, fixture.Pool.QueryRow(ctx, `SELECT error_code FROM model_call_contexts
		WHERE agent_id=$1 AND state='failed' AND recovery_kind IS NULL`, agentID).Scan(&errorCode))
	require.Equal(t, contextMaintenanceErrorCodeCannotCompact, errorCode, "expected bounded terminal overflow")
	require.Equal(t, 0, pendingModelWork(t, ctx, fixture, agentID), "expected bounded terminal overflow")
	currentInput := "current input " + strings.Repeat("must remain semantically represented ", 50)
	var preserved int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `SELECT count(*) FROM content_blocks
		WHERE agent_id=$1 AND text_content=$2`, agentID, currentInput).Scan(&preserved))
	require.Equal(t, 1, preserved, "unanswered opening must remain stored verbatim")
	var checkpoints int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
		SELECT count(*)
			FROM context_checkpoints checkpoint
			JOIN agents agent ON agent.id = checkpoint.agent_id
			WHERE agent.project_id = $1 AND checkpoint.agent_id = $2`, kernelTestProjectID, agentID).Scan(
		&checkpoints,
	), "count serialized-candidate checkpoints")
	require.Equal(t, 1, checkpoints, "serialized-candidate checkpoint count")
}
