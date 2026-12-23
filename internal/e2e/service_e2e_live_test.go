//go:build integration && servicee2e && live

package e2e

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/mcptest"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestServiceE2ELiveOpenAIResponsesModelTurn(t *testing.T) {
	runLiveServiceProviderJourney(t, "openai-prod", "model-turn", 3*time.Minute, runLiveServiceModelTurn)
}

func TestServiceE2ELiveOpenAIChatCompletionsModelTurn(t *testing.T) {
	runLiveServiceProviderJourney(t, "openai-chat-prod", "model-turn", 3*time.Minute, runLiveServiceModelTurn)
}

func TestServiceE2ELiveOpenRouterModelTurn(t *testing.T) {
	runLiveServiceProviderJourney(t, "openrouter-prod", "model-turn", 3*time.Minute, runLiveServiceModelTurn)
}

func TestServiceE2ELiveAnthropicModelTurn(t *testing.T) {
	runLiveServiceProviderJourney(t, "anthropic-prod", "model-turn", 3*time.Minute, runLiveServiceModelTurn)
}

func TestServiceE2ELiveGeminiModelTurn(t *testing.T) {
	runLiveServiceProviderJourney(t, "gemini-prod", "model-turn", 3*time.Minute, runLiveServiceModelTurn)
}

func TestServiceE2ELiveAPIFormatSwitchingPreservesHistory(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	openAI := requireLiveServiceProvider(t, ctx, "openai-prod")
	openAIChat := requireLiveServiceProvider(t, ctx, "openai-chat-prod")
	openRouter := requireLiveServiceProvider(t, ctx, "openrouter-prod")
	anthropic := requireLiveServiceProvider(t, ctx, "anthropic-prod")
	gemini := requireLiveServiceProvider(t, ctx, "gemini-prod")

	env := newDaemonOnlyServiceE2EEnvironment(t, ctx, "live-api-format-switching")
	env.modelProviderAPIKeys = liveModelProviderAPIKeys(openAI, openAIChat, openRouter, anthropic, gemini)
	toolResult := "OPAQUE_TOOL_RESULT_" + rand.Text()
	mcpServer := mcptest.NewJSONServerWithGreetResult(t, toolResult)
	env.startAPI(t, ctx)
	nonce := strings.ToUpper(strings.ReplaceAll(env.seed, "-", "_"))
	toolName := toolcatalog.MCPRuntimeToolName("docs", "greet")
	toolArgument := "TOOL_FACT_" + nonce
	secondFact := "BETA_" + nonce
	thirdFact := "GAMMA_" + nonce
	fourthFact := "DELTA_" + nonce
	fifthFact := "EPSILON_" + nonce
	stages := []liveAPIFormatSwitchStage{
		{
			ProviderConfig:      openAI.ProviderConfig,
			ConfiguredModelName: openAI.ConfiguredModelName,
			BaseURL:             openAI.BaseURL,
			Prompt: strings.Join([]string{
				"Call the " + toolName + " tool exactly once with name set to " + toolArgument + ".",
				"The exact result is generated inside the tool server and cannot be reconstructed from the tool name or arguments.",
				"Treat that exact result as a durable fact for the rest of the conversation.",
				"After the tool returns, do not call another tool. Reply with exactly TOOL_CAPTURED_" + nonce + ".",
			}, "\n"),
			ExpectedOutput:     []string{"TOOL_CAPTURED_" + nonce},
			ForbiddenOutput:    []string{toolResult},
			ExpectedFormat:     openAI.APIFormat,
			ExpectedVariant:    openAI.APIVariant,
			ExpectedModelCalls: 2,
		},
		{
			ProviderConfig:      anthropic.ProviderConfig,
			ConfiguredModelName: anthropic.ConfiguredModelName,
			BaseURL:             anthropic.BaseURL,
			Prompt: strings.Join([]string{
				"Do not call any tool. Recall the exact greeting returned by the only earlier tool call.",
				"Also remember this second opaque durable fact for later: " + secondFact + ". Do not repeat the second fact yet.",
				"Reply on one line beginning with ANTHROPIC_RECALL_" + nonce + " followed by the exact tool greeting.",
			}, "\n"),
			ExpectedOutput:     []string{"ANTHROPIC_RECALL_" + nonce, toolResult},
			ExpectedFormat:     anthropic.APIFormat,
			ExpectedVariant:    anthropic.APIVariant,
			ExpectedModelCalls: 1,
		},
		{
			ProviderConfig:      openAIChat.ProviderConfig,
			ConfiguredModelName: openAIChat.ConfiguredModelName,
			BaseURL:             openAIChat.BaseURL,
			Prompt: strings.Join([]string{
				"Do not call any tool. Recall the exact earlier tool greeting and the second durable fact.",
				"Also remember this third opaque durable fact for later: " + thirdFact + ". Do not repeat the third fact yet.",
				"Reply on one line beginning with CHAT_RECALL_" + nonce + " followed by the tool greeting and second fact.",
			}, "\n"),
			ExpectedOutput:     []string{"CHAT_RECALL_" + nonce, toolResult, secondFact},
			ExpectedFormat:     openAIChat.APIFormat,
			ExpectedVariant:    openAIChat.APIVariant,
			ExpectedModelCalls: 1,
		},
		{
			ProviderConfig:      openRouter.ProviderConfig,
			ConfiguredModelName: openRouter.ConfiguredModelName,
			BaseURL:             openRouter.BaseURL,
			Prompt: strings.Join([]string{
				"Do not call any tool. Recall the exact earlier tool greeting and all three durable facts.",
				"Also remember this fourth opaque durable fact for later: " + fourthFact + ". Do not repeat the fourth fact yet.",
				"Reply on one line beginning with OPENROUTER_RECALL_" + nonce + " followed by the greeting and the first three facts.",
			}, "\n"),
			ExpectedOutput:     []string{"OPENROUTER_RECALL_" + nonce, toolResult, secondFact, thirdFact},
			ExpectedFormat:     openRouter.APIFormat,
			ExpectedVariant:    openRouter.APIVariant,
			ExpectedModelCalls: 1,
		},
		{
			ProviderConfig:      gemini.ProviderConfig,
			ConfiguredModelName: gemini.ConfiguredModelName,
			BaseURL:             gemini.BaseURL,
			Prompt: strings.Join([]string{
				"Do not call any tool. Recall the exact earlier tool greeting and all four durable facts.",
				"Also remember this fifth opaque durable fact for later: " + fifthFact + ". Do not repeat the fifth fact yet.",
				"Reply on one line beginning with GEMINI_RECALL_" + nonce + " followed by the greeting and the first four facts.",
			}, "\n"),
			ExpectedOutput:     []string{"GEMINI_RECALL_" + nonce, toolResult, secondFact, thirdFact, fourthFact},
			ExpectedFormat:     gemini.APIFormat,
			ExpectedVariant:    gemini.APIVariant,
			ExpectedModelCalls: 1,
		},
		{
			ProviderConfig:      openAI.ProviderConfig,
			ConfiguredModelName: openAI.ConfiguredModelName,
			BaseURL:             openAI.BaseURL,
			Prompt: strings.Join([]string{
				"Do not call any tool. Recall the exact earlier tool greeting and all five durable facts.",
				"Reply on one line beginning with FINAL_RECALL_" + nonce + " followed by the greeting and all five facts.",
			}, "\n"),
			ExpectedOutput: []string{
				"FINAL_RECALL_" + nonce, toolResult, secondFact, thirdFact, fourthFact, fifthFact,
			},
			ExpectedFormat:     openAI.APIFormat,
			ExpectedVariant:    openAI.APIVariant,
			ExpectedModelCalls: 1,
		},
	}

	project := env.bootstrapProjectViaAPIWithSourceAndModelOptions(
		t,
		ctx,
		"live-api-format-switching",
		liveAPIFormatSwitchConfig(stages[0], mcpServer.URL),
		serviceE2EConfiguredModelOptionsByIdentity{
			{
				ProviderConfigName:  openAIChat.ProviderConfig,
				ConfiguredModelName: openAIChat.ConfiguredModelName,
			}: openAIChat.ModelOptions,
			{
				ProviderConfigName:  openRouter.ProviderConfig,
				ConfiguredModelName: openRouter.ConfiguredModelName,
			}: openRouter.ModelOptions,
		},
	)
	env.applyLiveGeminiADC(t, ctx, project, gemini.GeminiADC)
	agentID := project.createAgent(t, ctx)
	projectUUID := mustDecodeServiceE2EPublicID(t, publicid.KindProject, project.projectID)
	agentUUID := mustDecodeServiceE2EPublicID(t, publicid.KindAgent, agentID)

	for index, stage := range stages {
		var beforeSequence int64
		if err := env.db.QueryRow(
			ctx,
			`SELECT coalesce(max(event.sequence), 0) FROM agent_events event JOIN agents agent ON agent.id = event.agent_id WHERE agent.project_id = $1 AND event.agent_id = $2`,
			projectUUID, agentUUID,
		).
			Scan(&beforeSequence); err != nil {
			t.Fatalf("query event sequence before stage %d: %v", index+1, err)
		}
		if index > 0 {
			project.updateConfig(t, ctx, agentID, liveAPIFormatSwitchConfig(stage, mcpServer.URL))
		}
		project.createInput(t, ctx, agentID, stage.Prompt)
		worker := env.startWorker(t, ctx, project.projectID, serviceWorkerOptions{
			ProviderConfig: stage.ProviderConfig,
			BaseURL:        stage.BaseURL,
		})
		output := waitForLiveModelOutputContaining(t, ctx, env, project.projectID, agentID, beforeSequence,
			stage.ExpectedOutput, worker)
		for _, forbidden := range stage.ForbiddenOutput {
			if strings.Contains(output, forbidden) {
				t.Fatalf("stage %d output %q unexpectedly repeated %q", index+1, output, forbidden)
			}
		}
		waitForLiveAgentIdle(t, ctx, env, project.projectID, agentID, worker)
		worker.stop()
	}

	rows, err := env.db.Query(ctx, `
SELECT provider_config.name, context.api_format, context.api_variant, revision.provider_model_slug
FROM model_call_contexts context
JOIN configured_model_revisions revision
  ON revision.org_id = context.org_id
 AND revision.id = context.configured_model_revision_id
JOIN model_provider_configs provider_config
  ON provider_config.org_id = revision.org_id
 AND provider_config.id = revision.model_provider_config_id
WHERE context.project_id = $1
  AND context.agent_id = $2
  AND context.operation_kind = 'normal'
  AND context.state = 'succeeded'
ORDER BY context.input_event_sequence, context.attempt_number, context.created_at, context.id`, projectUUID, agentUUID)
	require.NoError(t, err, "query API-format switching model contexts")
	defer rows.Close()
	var gotProviders, gotFormats, gotVariants, gotModels []string
	for rows.Next() {
		var providerConfig, apiFormat, apiVariant, providerModelSlug string
		require.NoError(t, rows.Scan(&providerConfig, &apiFormat, &apiVariant, &providerModelSlug),
			"scan API-format switching model context")
		gotProviders = append(gotProviders, providerConfig)
		gotFormats = append(gotFormats, apiFormat)
		gotVariants = append(gotVariants, apiVariant)
		gotModels = append(gotModels, providerModelSlug)
	}
	require.NoError(t, rows.Err(), "iterate API-format switching model contexts")
	wantProviders := make([]string, 0, len(stages))
	wantFormats := make([]string, 0, len(stages))
	wantVariants := make([]string, 0, len(stages))
	wantModels := make([]string, 0, len(stages))
	for _, stage := range stages {
		for range stage.ExpectedModelCalls {
			wantProviders = append(wantProviders, stage.ProviderConfig)
			wantFormats = append(wantFormats, stage.ExpectedFormat)
			wantVariants = append(wantVariants, stage.ExpectedVariant)
			wantModels = append(wantModels, stage.ConfiguredModelName)
		}
	}
	require.Equal(t, strings.Join(wantProviders, ","), strings.Join(gotProviders, ","),
		"model context providers/formats/variants/models = %v/%v/%v/%v, want %v/%v/%v/%v", gotProviders, gotFormats,
		gotVariants, gotModels, wantProviders, wantFormats, wantVariants, wantModels)
	require.Equal(t, strings.Join(wantFormats, ","), strings.Join(gotFormats, ","),
		"model context providers/formats/variants/models = %v/%v/%v/%v, want %v/%v/%v/%v", gotProviders, gotFormats,
		gotVariants, gotModels, wantProviders, wantFormats, wantVariants, wantModels)
	require.Equal(t, strings.Join(wantVariants, ","), strings.Join(gotVariants, ","),
		"model context providers/formats/variants/models = %v/%v/%v/%v, want %v/%v/%v/%v", gotProviders, gotFormats,
		gotVariants, gotModels, wantProviders, wantFormats, wantVariants, wantModels)
	require.Equal(t, strings.Join(wantModels, ","), strings.Join(gotModels, ","),
		"model context providers/formats/variants/models = %v/%v/%v/%v, want %v/%v/%v/%v", gotProviders, gotFormats,
		gotVariants, gotModels, wantProviders, wantFormats, wantVariants, wantModels)
	assertLiveToolResultEvidence(t, ctx, env, projectUUID, agentUUID, toolName, toolResult)
}

// Gemini must accept the placeholder thought signature Omnara sends for a tool
// call another provider made. Switching while the tool call is still open puts
// that call and its result in the turn Gemini continues, followed only by the
// configuration-change notice Omnara adds for the switch.
func TestServiceE2ELiveGeminiContinuesAfterOtherProviderToolCall(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	anthropic := requireLiveServiceProvider(t, ctx, "anthropic-prod")
	gemini := requireLiveServiceProvider(t, ctx, "gemini-prod")
	const seed = "live-gemini-continues-tool-call"
	env := newDaemonOnlyServiceE2EEnvironment(t, ctx, seed)
	env.modelProviderAPIKeys = liveModelProviderAPIKeys(anthropic, gemini)
	env.startAPI(t, ctx)
	configFor := func(provider liveServiceProvider) string {
		return strings.Join([]string{
			"instruction: Use tools only when explicitly requested. Preserve exact tool results.",
			"model:",
			"  provider_config: " + provider.ProviderConfig,
			"  name: " + provider.ConfiguredModelName,
			"tools:",
			"  ask_question: {}",
			"",
		}, "\n")
	}
	project := env.bootstrapProjectViaAPIWithSource(t, ctx, seed, configFor(anthropic))
	env.applyLiveGeminiADC(t, ctx, project, gemini.GeminiADC)
	agentID := project.createAgent(t, ctx)
	projectUUID := mustDecodeServiceE2EPublicID(t, publicid.KindProject, project.projectID)
	agentUUID := mustDecodeServiceE2EPublicID(t, publicid.KindAgent, agentID)
	marker := "GEMINI_CONTINUED_" + rand.Text()
	answer := "OPAQUE_ANSWER_" + rand.Text()
	project.createInput(t, ctx, agentID, strings.Join([]string{
		"Call the ask_question tool exactly once with one question, \"Which code should I use?\", and one option, " +
			"\"Default\".",
		"The answer includes a free-text code that you cannot know in advance.",
		"After the tool returns, do not call another tool. Reply on one line with " + marker +
			" followed by the exact free-text code.",
	}, "\n"))
	worker := env.startWorker(t, ctx, project.projectID, serviceWorkerOptions{
		ProviderConfig: anthropic.ProviderConfig,
		BaseURL:        anthropic.BaseURL,
	})

	var interactionID string
	var textOptionIndex int
	waitForServiceE2EConditionUntil(t, ctx, time.Now().Add(3*time.Minute), func() (bool, string) {
		listed := env.requestJSON(t, ctx, http.MethodGet,
			project.projectPath+"/agents/"+agentID+"/interactions?state=open", nil, "", project.adminToken,
			http.StatusOK)
		if data := testutil.RequireType[[]any](t, listed["data"]); len(data) > 0 {
			interaction := testutil.RequireType[map[string]any](t, data[0])
			interactionID = testutil.RequireType[string](t, interaction["id"])
			form := testutil.RequireType[map[string]any](t, interaction["request"])
			questions := testutil.RequireType[[]any](t, form["questions"])
			require.Len(t, questions, 1, "ask_question form questions")
			question := testutil.RequireType[map[string]any](t, questions[0])
			textOptionIndex = slices.IndexFunc(testutil.RequireType[[]any](t, question["options"]), func(raw any) bool {
				return testutil.RequireType[map[string]any](t, raw)["allows_text"] == true
			})
			require.NotEqual(t, -1, textOptionIndex, "ask_question form has no free-text option: %+v", question)
			return true, ""
		}
		failure, err := latestTerminalLiveModelFailure(ctx, env, projectUUID, agentUUID, 0)
		if err != nil {
			return false, err.Error()
		}
		if failure != "" {
			t.Fatalf("terminal live model failure: %s worker_logs=%s", failure, worker.logExcerpt())
		}
		return false, "ask_question interaction not open yet worker_logs=" + worker.logExcerpt()
	})
	waitForLiveAgentIdle(t, ctx, env, project.projectID, agentID, worker)
	project.updateConfig(t, ctx, agentID, configFor(gemini))
	waitForLiveAgentIdle(t, ctx, env, project.projectID, agentID, worker)
	env.requestJSON(t, ctx, http.MethodPost,
		project.projectPath+"/agents/"+agentID+"/interactions/"+interactionID+"/resolve",
		map[string]any{"answers": []map[string]any{{"option_indices": []int{textOptionIndex}, "text": answer}}}, "",
		project.adminToken, http.StatusOK)
	waitForLiveModelOutputContaining(t, ctx, env, project.projectID, agentID, 0, []string{marker, answer}, worker)
	waitForLiveAgentIdle(t, ctx, env, project.projectID, agentID, worker)

	var formats string
	var turns int
	require.NoError(t, env.db.QueryRow(ctx, `
SELECT coalesce(string_agg(context.api_format, ',' ORDER BY context.input_event_sequence, context.attempt_number,
         context.created_at, context.id), ''),
       count(DISTINCT context.turn_id)
FROM model_call_contexts context
WHERE context.project_id = $1
  AND context.agent_id = $2
  AND context.operation_kind = 'normal'
  AND context.state = 'succeeded'`, projectUUID, agentUUID).Scan(&formats, &turns), "query model contexts")
	require.Equal(t, anthropic.APIFormat+","+gemini.APIFormat, formats, "Gemini must answer the Anthropic tool call")
	require.Equal(t, 1, turns, "Gemini must continue the same turn")
}

func assertLiveToolResultEvidence(
	t *testing.T,
	ctx context.Context,
	env *serviceE2EEnvironment,
	projectUUID, agentUUID, toolName, toolResult string,
) {
	t.Helper()
	var toolCalls, completedCalls, resultBlocks int
	require.NoError(t, env.db.QueryRow(ctx, `
SELECT count(*),
       count(*) FILTER (WHERE call.name = $3 AND call.state = 'completed')
FROM tool_call_read_projection call
WHERE call.project_id = $1 AND call.agent_id = $2`, projectUUID, agentUUID, toolName).Scan(&toolCalls,
		&completedCalls), "query live tool calls")
	if err := env.db.QueryRow(ctx, `
SELECT count(*)
FROM tool_call_read_projection call
JOIN tool_call_results result
  ON result.agent_id = call.agent_id
 AND result.tool_call_id = call.id
JOIN content_blocks block
  ON block.agent_id = result.agent_id
 AND block.owner_tool_call_result_id = result.id
WHERE call.project_id = $1
  AND call.agent_id = $2
  AND call.name = $3
  AND result.outcome = 'succeeded'
  AND block.block_kind = 'text'
  AND block.text_content = $4`, projectUUID, agentUUID, toolName, toolResult).Scan(&resultBlocks); err != nil {
		t.Fatalf("query live tool result: %v", err)
	}
	require.Equal(t, 1, toolCalls, "live tool evidence calls")
	require.Equal(t, 1, completedCalls, "live tool evidence calls")
	require.Equal(t, 1, resultBlocks, "live tool evidence calls")
}

func assertLiveToolResultSummarized(
	t *testing.T,
	ctx context.Context,
	env *serviceE2EEnvironment,
	projectUUID, agentUUID, toolName, toolResult string,
) {
	t.Helper()
	var callSequence, resultSequence, summarizedThrough int64
	require.NoError(t, env.db.QueryRow(ctx, `
SELECT call.source_event_sequence,
       result_event.sequence,
       checkpoint.summarized_through_event_sequence
FROM tool_call_read_projection call
JOIN tool_call_results result
  ON result.agent_id = call.agent_id
 AND result.tool_call_id = call.id
JOIN agent_events result_event
  ON result_event.agent_id = result.agent_id
 AND result_event.tool_call_result_id = result.id
 AND result_event.event_kind = 'tool_result'
JOIN context_checkpoints checkpoint
  ON checkpoint.agent_id = call.agent_id
 AND strpos(checkpoint.summary, $4) > 0
WHERE call.project_id = $1
  AND call.agent_id = $2
  AND call.name = $3
ORDER BY checkpoint.created_at DESC, checkpoint.id DESC
LIMIT 1`, projectUUID, agentUUID, toolName, toolResult).Scan(&callSequence, &resultSequence,
		&summarizedThrough), "query summarized live tool boundary")
	require.Less(t, callSequence, resultSequence, "live compaction cut tool boundary call")
	require.LessOrEqual(t, resultSequence, summarizedThrough, "live compaction cut tool boundary call")
}

func assertLiveBudgetAdmissionEvidence(
	t *testing.T,
	ctx context.Context,
	env *serviceE2EEnvironment,
	projectUUID, agentUUID string,
) {
	t.Helper()
	var errorDetails json.RawMessage
	require.NoError(t, env.db.QueryRow(ctx, `
SELECT error_details
FROM model_call_contexts
WHERE project_id = $1
  AND agent_id = $2
  AND state = 'failed'
  AND recovery_kind = 'compact'
  AND error_kind = 'context_window'
  AND error_code = 'configured_input_budget_exceeded'
ORDER BY created_at DESC, id DESC
LIMIT 1`, projectUUID, agentUUID).Scan(&errorDetails), "query live request-admission evidence")
	var details struct {
		RequestAdmission model.InputBudgetAssessment `json:"request_admission"`
	}
	require.NoError(t, json.Unmarshal(errorDetails, &details), "decode live request-admission evidence")
	assessment := details.RequestAdmission
	if assessment.EstimatedInputTokens <= 0 ||
		assessment.EstimatedInputTokens <= assessment.UsableInputTokens {
		t.Fatalf("live request admission = %+v, want current prepared estimate above usable input", assessment)
	}
}

func TestServiceE2ELiveOpenAIResponsesCompactionRecall(t *testing.T) {
	runLiveServiceProviderJourney(t, "openai-prod", "compaction-recall", 8*time.Minute, runLiveServiceCompactionRecall)
}

func TestServiceE2ELiveOpenAIChatCompletionsCompactionRecall(t *testing.T) {
	runLiveServiceProviderJourney(t, "openai-chat-prod", "compaction-recall", 8*time.Minute,
		runLiveServiceCompactionRecall)
}

func TestServiceE2ELiveOpenRouterCompactionRecall(t *testing.T) {
	runLiveServiceProviderJourney(t, "openrouter-prod", "compaction-recall", 8*time.Minute,
		runLiveServiceCompactionRecall)
}

func TestServiceE2ELiveAnthropicCompactionRecall(t *testing.T) {
	runLiveServiceProviderJourney(t, "anthropic-prod", "compaction-recall", 8*time.Minute,
		runLiveServiceCompactionRecall)
}

func TestServiceE2ELiveGeminiCompactionRecall(t *testing.T) {
	runLiveServiceProviderJourney(t, "gemini-prod", "compaction-recall", 8*time.Minute,
		runLiveServiceCompactionRecall)
}

func runLiveServiceProviderJourney(
	t *testing.T,
	providerConfig, journey string,
	timeout time.Duration,
	run func(*testing.T, context.Context, liveServiceJourneyOptions),
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	run(t, ctx, requireLiveServiceProvider(t, ctx, providerConfig).journeyOptions(journey))
}

type liveServiceProvider struct {
	Name                        string
	Seed                        string
	APIKeyEnv                   string
	APIKey                      string
	GeminiADC                   *modeltest.LiveGeminiADC
	ProviderConfig              string
	ConfiguredModelName         string
	BaseURL                     string
	APIFormat                   string
	APIVariant                  string
	ModelOptions                serviceE2EConfiguredModelOptions
	RequireProviderReportedCost bool
}

func liveServiceProviders() []liveServiceProvider {
	return []liveServiceProvider{
		{
			Name:                "OpenAI Responses",
			Seed:                "openai",
			APIKeyEnv:           "OPENAI_API_KEY",
			ProviderConfig:      "openai-prod",
			ConfiguredModelName: modeltest.LiveOpenAIProviderModelSlug,
			BaseURL:             os.Getenv("OPENAI_BASE_URL"),
			APIFormat:           "openai-responses",
			APIVariant:          "default",
		},
		{
			Name:                "OpenAI Chat Completions",
			Seed:                "openai-chat-completions",
			APIKeyEnv:           "OPENAI_API_KEY",
			ProviderConfig:      "openai-chat-prod",
			ConfiguredModelName: modeltest.LiveOpenAIProviderModelSlug,
			BaseURL:             os.Getenv("OPENAI_BASE_URL"),
			APIFormat:           "openai-chat-completions",
			APIVariant:          "default",
			ModelOptions: serviceE2EConfiguredModelOptions{
				DefaultReasoningEffort:    "none",
				SupportedReasoningEfforts: []string{"none"},
			},
		},
		{
			Name:                "OpenRouter",
			Seed:                "openrouter",
			APIKeyEnv:           "OPENROUTER_API_KEY",
			ProviderConfig:      "openrouter-prod",
			ConfiguredModelName: modeltest.LiveOpenRouterProviderModelSlug,
			BaseURL:             os.Getenv("OPENROUTER_BASE_URL"),
			APIFormat:           "openai-chat-completions",
			APIVariant:          "openrouter",
			ModelOptions: serviceE2EConfiguredModelOptions{
				APIVariantOptions: map[string]any{"reasoning": map[string]any{"enabled": false}},
			},
			RequireProviderReportedCost: true,
		},
		{
			Name:                "Anthropic Messages",
			Seed:                "anthropic",
			APIKeyEnv:           "ANTHROPIC_API_KEY",
			ProviderConfig:      "anthropic-prod",
			ConfiguredModelName: modeltest.LiveAnthropicProviderModelSlug,
			BaseURL:             os.Getenv("ANTHROPIC_BASE_URL"),
			APIFormat:           "anthropic-messages",
			APIVariant:          "default",
		},
		{
			Name:           "Google Gemini",
			Seed:           "gemini",
			APIKeyEnv:      "GEMINI_API_KEY",
			ProviderConfig: "gemini-prod",
			ConfiguredModelName: cmp.Or(
				strings.TrimSpace(os.Getenv("GEMINI_LIVE_MODEL")),
				modeltest.LiveGeminiProviderModelSlug,
			),
			APIFormat:  "gemini-interactions",
			APIVariant: "default",
		},
	}
}

// requireLiveServiceProvider returns the provider with its real credentials
// resolved, failing the test when they are missing.
func requireLiveServiceProvider(t *testing.T, ctx context.Context, providerConfig string) liveServiceProvider {
	t.Helper()
	for _, provider := range liveServiceProviders() {
		if provider.ProviderConfig == providerConfig {
			return provider.resolveCredentials(t, ctx)
		}
	}
	t.Fatalf("live service provider %q is not registered", providerConfig)
	return liveServiceProvider{}
}

func (provider liveServiceProvider) resolveCredentials(t *testing.T, ctx context.Context) liveServiceProvider {
	t.Helper()
	provider.APIKey = strings.TrimSpace(os.Getenv(provider.APIKeyEnv))
	// GEMINI_BASE_URL and GEMINI_ENDPOINT_PATH configure the ADC fallback only:
	// they may name a Vertex endpoint, which the API key flow does not use.
	if provider.APIKey == "" && provider.ProviderConfig == "gemini-prod" {
		adc, err := modeltest.ResolveLiveGeminiADC(ctx)
		require.NoError(t, err, "%s or Google Application Default Credentials are required for live %s service E2E",
			provider.APIKeyEnv, provider.Name)
		provider.GeminiADC = &adc
		provider.BaseURL = adc.BaseURL
		provider.ConfiguredModelName = adc.ModelSlug
		return provider
	}
	require.NotEmpty(t, provider.APIKey, "%s is required for live %s service E2E", provider.APIKeyEnv, provider.Name)
	return provider
}

func liveModelProviderAPIKeys(providers ...liveServiceProvider) map[string]string {
	keys := make(map[string]string, len(providers))
	for _, provider := range providers {
		keys[provider.ProviderConfig] = provider.APIKey
	}
	return keys
}

func (provider liveServiceProvider) journeyOptions(journey string) liveServiceJourneyOptions {
	return liveServiceJourneyOptions{
		Seed:                        "live-" + provider.Seed + "-" + journey,
		ProviderConfig:              provider.ProviderConfig,
		ConfiguredModelName:         provider.ConfiguredModelName,
		BaseURL:                     provider.BaseURL,
		ModelProviderAPIKeys:        liveModelProviderAPIKeys(provider),
		GeminiADC:                   provider.GeminiADC,
		ModelOptions:                provider.ModelOptions,
		RequireProviderReportedCost: provider.RequireProviderReportedCost,
	}
}

type liveServiceJourneyOptions struct {
	Seed                        string
	ProviderConfig              string
	ConfiguredModelName         string
	BaseURL                     string
	ModelProviderAPIKeys        map[string]string
	GeminiADC                   *modeltest.LiveGeminiADC
	ModelOptions                serviceE2EConfiguredModelOptions
	RequireProviderReportedCost bool
}

// applyLiveGeminiADC points gemini-prod at the ADC endpoint with a bearer token.
// It is a no-op with GEMINI_API_KEY, which leaves the app's own Gemini preset in place.
func (e *serviceE2EEnvironment) applyLiveGeminiADC(
	t *testing.T,
	ctx context.Context,
	project deterministicProject,
	adc *modeltest.LiveGeminiADC,
) {
	t.Helper()
	if adc == nil {
		return
	}
	token, err := adc.AccessToken()
	require.NoError(t, err, "fetch Google ADC access token for live Gemini E2E")
	secret := e.requestJSON(
		t,
		ctx,
		http.MethodPost,
		"/api/v1/orgs/"+project.orgID+"/secrets",
		map[string]any{
			"owner":    map[string]any{"kind": "org"},
			"name":     "service-e2e-gemini-adc-token",
			"material": map[string]any{"kind": "generic", "value": token},
		},
		"",
		project.adminToken,
		http.StatusCreated,
	)
	configsResp := e.requestJSON(
		t,
		ctx,
		http.MethodGet,
		"/api/v1/orgs/"+project.orgID+"/model-provider-configs",
		nil,
		"",
		project.adminToken,
		http.StatusOK,
	)
	var geminiConfigID string
	for _, raw := range testutil.RequireType[[]any](t, configsResp["data"]) {
		item := testutil.RequireType[map[string]any](t, raw)
		if item["name"] == "gemini-prod" {
			geminiConfigID = testutil.RequireType[string](t, item["id"])
			break
		}
	}
	require.NotEmpty(t, geminiConfigID, "gemini-prod provider config not found")
	patch := map[string]any{
		"base_url":             adc.BaseURL,
		"endpoint_path":        adc.EndpointPath,
		"auth_kind":            "bearer_token",
		"auth_options":         map[string]any{},
		"credential_secret_id": testutil.RequireType[string](t, secret["id"]),
	}
	if headers := adc.Headers(); len(headers) > 0 {
		patch["headers"] = headers
	}
	e.requestJSON(
		t,
		ctx,
		http.MethodPut,
		"/api/v1/orgs/"+project.orgID+"/model-provider-configs/"+geminiConfigID,
		patch,
		"",
		project.adminToken,
		http.StatusOK,
	)
}

type liveAPIFormatSwitchStage struct {
	ProviderConfig      string
	ConfiguredModelName string
	BaseURL             string
	Prompt              string
	ExpectedOutput      []string
	ForbiddenOutput     []string
	ExpectedFormat      string
	ExpectedVariant     string
	ExpectedModelCalls  int
}

func liveAPIFormatSwitchConfig(stage liveAPIFormatSwitchStage, mcpURL string) string {
	return strings.Join([]string{
		"instruction: Use tools only when explicitly requested. Preserve exact tool results and opaque facts across the conversation.",
		"model:",
		"  provider_config: " + stage.ProviderConfig,
		"  name: " + stage.ConfiguredModelName,
		"mcp:",
		"  docs:",
		"    url: " + mcpURL,
		"    permission:",
		"      mode: always_allow",
		"",
	}, "\n")
}

func runLiveServiceModelTurn(t *testing.T, ctx context.Context, opts liveServiceJourneyOptions) {
	t.Helper()
	env := newDaemonOnlyServiceE2EEnvironment(t, ctx, opts.Seed)
	env.modelProviderAPIKeys = opts.ModelProviderAPIKeys
	env.startAPI(t, ctx)
	project := env.bootstrapProjectViaAPIWithToolsAndModelOptions(
		t,
		ctx,
		opts.Seed,
		opts.ProviderConfig,
		opts.ConfiguredModelName,
		serviceE2EConfiguredModelOptionsByIdentity{
			{
				ProviderConfigName:  opts.ProviderConfig,
				ConfiguredModelName: opts.ConfiguredModelName,
			}: opts.ModelOptions,
		},
	)
	env.applyLiveGeminiADC(t, ctx, project, opts.GeminiADC)
	agentID := project.createAgent(t, ctx)
	nonce := strings.ToUpper(strings.ReplaceAll(opts.Seed+"-"+env.seed, "-", "_"))
	project.createInput(t, ctx, agentID, "Reply with exactly this token and no extra words: "+nonce)
	worker := env.startWorker(t, ctx, project.projectID, serviceWorkerOptions{
		ProviderConfig: opts.ProviderConfig,
		BaseURL:        opts.BaseURL,
	})
	projectUUID := mustDecodeServiceE2EPublicID(t, publicid.KindProject, project.projectID)
	agentUUID := mustDecodeServiceE2EPublicID(t, publicid.KindAgent, agentID)

	waitForServiceE2ECondition(t, ctx, func() (bool, string) {
		var count int
		err := env.db.QueryRow(
			ctx,
			`SELECT count(*) FROM agent_events event JOIN agents agent ON agent.id = event.agent_id JOIN content_blocks block ON block.agent_id = event.agent_id AND block.owner_model_output_id = event.model_output_id WHERE agent.project_id = $1 AND event.agent_id = $2 AND event.event_kind = 'model_output' AND block.block_kind = 'text' AND block.text_content LIKE '%' || $3 || '%'`,
			projectUUID, agentUUID, nonce,
		).
			Scan(&count)
		if err != nil {
			return false, err.Error()
		}
		return count == 1, "live provider assistant output not recorded yet"
	})
	waitForLiveAgentIdle(t, ctx, env, project.projectID, agentID, worker)
	assertLiveModelUsage(t, ctx, env, projectUUID, agentUUID, nonce, opts.RequireProviderReportedCost)
}

func assertLiveModelUsage(
	t *testing.T,
	ctx context.Context,
	env *serviceE2EEnvironment,
	projectID, agentID string,
	outputContains string,
	requireProviderReportedCost bool,
) {
	t.Helper()
	var (
		counts                  liveUsageCounts
		providerReportedCostUSD *string
	)
	require.NoError(t, env.db.QueryRow(ctx, `
SELECT context.input_tokens_total, context.uncached_input_tokens, context.cache_read_input_tokens,
       context.cache_write_input_tokens, context.output_tokens_total, context.reasoning_output_tokens,
       context.provider_reported_cost_usd::text
FROM agent_events event
JOIN agents agent ON agent.id = event.agent_id
JOIN content_blocks block
  ON block.agent_id = event.agent_id
 AND block.owner_model_output_id = event.model_output_id
JOIN model_outputs output
  ON output.agent_id = event.agent_id
 AND output.id = event.model_output_id
JOIN model_call_contexts context
  ON context.agent_id = output.agent_id
 AND context.id = output.model_call_context_id
WHERE agent.project_id = $1
  AND event.agent_id = $2
  AND event.event_kind = 'model_output'
  AND block.block_kind = 'text'
  AND block.text_content LIKE '%' || $3 || '%'
  AND context.operation_kind = 'normal'
  AND context.state = 'succeeded'
ORDER BY event.sequence DESC
LIMIT 1`, projectID, agentID, outputContains).Scan(append(counts.targets(), &providerReportedCostUSD)...),
		"query live model usage")
	assertLivePersistedModelUsage(t, "normal", counts.usage(), providerReportedCostUSD, requireProviderReportedCost)
}

func assertLiveCompactionUsage(
	t *testing.T,
	ctx context.Context,
	env *serviceE2EEnvironment,
	projectID, agentID string,
	requireProviderReportedCost bool,
) {
	t.Helper()
	var (
		counts                  liveUsageCounts
		providerReportedCostUSD *string
	)
	require.NoError(t, env.db.QueryRow(ctx, `
SELECT input_tokens_total, uncached_input_tokens, cache_read_input_tokens, cache_write_input_tokens,
       output_tokens_total, reasoning_output_tokens, provider_reported_cost_usd::text
FROM model_call_contexts
WHERE project_id = $1
  AND agent_id = $2
  AND operation_kind = 'compaction'
  AND state = 'succeeded'
ORDER BY created_at DESC, id DESC
LIMIT 1`, projectID, agentID).Scan(append(counts.targets(), &providerReportedCostUSD)...),
		"query live compaction usage")
	assertLivePersistedModelUsage(t, "compaction", counts.usage(), providerReportedCostUSD, requireProviderReportedCost)
}

type liveUsageCounts struct {
	input, uncached, cacheRead, cacheWrite, output, reasoning *int32
}

func (c *liveUsageCounts) targets() []any {
	return []any{&c.input, &c.uncached, &c.cacheRead, &c.cacheWrite, &c.output, &c.reasoning}
}

func (c *liveUsageCounts) usage() modelenvelope.Usage {
	count := func(value *int32) modelenvelope.ReportedCount {
		if value == nil {
			return modelenvelope.ReportedCount{}
		}
		return modelenvelope.Reported(int(*value))
	}
	return modelenvelope.Usage{
		InputTokens: count(c.input), UncachedInputTokens: count(c.uncached), CacheReadTokens: count(c.cacheRead),
		CacheWriteTokens: count(c.cacheWrite), OutputTokens: count(c.output), ReasoningTokens: count(c.reasoning),
	}
}

func assertLivePersistedModelUsage(
	t *testing.T,
	operation string,
	usage modelenvelope.Usage,
	providerReportedCostUSD *string,
	requireProviderReportedCost bool,
) {
	t.Helper()
	require.NotEqual(t, 0, usage.InputTokens.Count, "live %s model usage totals not persisted: %+v", operation, usage)
	require.NotEqual(t, 0, usage.OutputTokens.Count, "live %s model usage totals not persisted: %+v", operation, usage)
	if normalized := modelenvelope.NormalizeUsage(usage); normalized != usage {
		t.Fatalf("live %s model usage is internally inconsistent: %+v", operation, usage)
	}
	if requireProviderReportedCost {
		require.NotNil(t, providerReportedCostUSD, "live %s provider-reported cost was not persisted", operation)
		if _, valid := modelenvelope.ParseProviderReportedCostUSD(*providerReportedCostUSD); !valid {
			t.Fatalf("persisted live %s provider-reported cost is invalid: %q", operation, *providerReportedCostUSD)
		}
	}
}

func runLiveServiceCompactionRecall(t *testing.T, ctx context.Context, opts liveServiceJourneyOptions) {
	t.Helper()
	env := newDaemonOnlyServiceE2EEnvironment(t, ctx, opts.Seed)
	env.modelProviderAPIKeys = opts.ModelProviderAPIKeys
	sampleID := "COMPACTION_SAMPLE_ID_" + rand.Text()
	mcpServer := mcptest.NewJSONServerWithGreetResult(t, sampleID)
	toolName := toolcatalog.MCPRuntimeToolName("docs", "greet")
	env.startAPI(t, ctx)
	const setupContextWindow = 128000
	const compactionContextWindow = 16000
	sourceForContextWindow := func(contextWindow int) string {
		return strings.Join([]string{
			"instruction: Use tools only when explicitly requested. Preserve exact tool results and conversation facts across compaction.",
			"model:",
			"  provider_config: " + opts.ProviderConfig,
			"  name: " + opts.ConfiguredModelName,
			"  context_window_tokens: " + strconv.Itoa(contextWindow),
			"mcp:",
			"  docs:",
			"    url: " + mcpServer.URL,
			"    permission:",
			"      mode: always_allow",
			"",
		}, "\n")
	}
	modelOptions := opts.ModelOptions
	modelOptions.ContextWindowTokens = setupContextWindow
	modelOptions.MaxOutputTokens = 8192
	modelOptions.DefaultMaxOutputTokens = 4096
	project := env.bootstrapProjectViaAPIWithSourceAndModelOptions(
		t,
		ctx,
		opts.Seed,
		sourceForContextWindow(setupContextWindow),
		serviceE2EConfiguredModelOptionsByIdentity{
			{ProviderConfigName: opts.ProviderConfig, ConfiguredModelName: opts.ConfiguredModelName}: modelOptions,
		},
	)
	env.applyLiveGeminiADC(t, ctx, project, opts.GeminiADC)
	config := env.requestJSON(t, ctx, http.MethodGet, project.projectPath+"/agent-configs/"+project.configID, nil, "",
		project.adminToken, http.StatusOK)
	modelConfig := testutil.RequireType[map[string]any](t, config["model"])
	if modelConfig["context_window_tokens"] != float64(setupContextWindow) ||
		modelConfig["max_output_tokens"] != float64(8192) ||
		modelConfig["default_max_output_tokens"] != float64(4096) {
		t.Fatalf(
			"live compaction setup model budget = %+v, want context_window_tokens=%d max_output_tokens=8192 default_max_output_tokens=4096",
			modelConfig,
			setupContextWindow,
		)
	}
	agentID := project.createAgent(t, ctx)
	projectLabel := "PROJECT_LABEL_" + strings.ToUpper(strings.ReplaceAll(opts.Seed+"-"+env.seed, "-", "_"))
	bridgeToken := "BRIDGE_" + strings.ToUpper(strings.ReplaceAll(opts.Seed+"-"+env.seed, "-", "_"))
	rawPaddingToken := "RAW_PADDING_" + strings.ToUpper(strings.ReplaceAll(opts.Seed+"-"+env.seed, "-", "_"))
	toolArgument := "COMPACTION_TOOL_FACT_" + strings.ToUpper(strings.ReplaceAll(opts.Seed+"-"+env.seed, "-", "_"))
	firstPrompt := strings.Join([]string{
		"The fictional project label for this conversation is " + projectLabel + ".",
		"Call the " + toolName + " tool exactly once with name set to " + toolArgument + ".",
		"The tool returns a generated sample identifier that does not appear elsewhere in this prompt.",
		"Remember both the exact project label and generated sample identifier if the conversation is summarized or compacted.",
		"After the tool returns, do not call another tool. Reply with exactly ACK_" + projectLabel + " and no other words.",
		"Disposable context padding for the first turn: " + strings.Repeat(rawPaddingToken+" ", 150),
	}, "\n")
	project.createInput(t, ctx, agentID, firstPrompt)
	worker := env.startWorker(t, ctx, project.projectID, serviceWorkerOptions{
		ProviderConfig: opts.ProviderConfig,
		BaseURL:        opts.BaseURL,
	})
	projectUUID := mustDecodeServiceE2EPublicID(t, publicid.KindProject, project.projectID)
	agentUUID := mustDecodeServiceE2EPublicID(t, publicid.KindAgent, agentID)
	waitForLiveModelOutputText(t, ctx, env, project.projectID, agentID, "ACK_"+projectLabel, worker)
	waitForLiveAgentIdle(t, ctx, env, project.projectID, agentID, worker)
	assertLiveToolResultEvidence(t, ctx, env, projectUUID, agentUUID, toolName, sampleID)
	var earlyCheckpoints int
	if err := env.db.QueryRow(ctx,
		`SELECT count(*) FROM context_checkpoints checkpoint JOIN agents agent ON agent.id = checkpoint.agent_id WHERE agent.project_id = $1 AND checkpoint.agent_id = $2`,
		projectUUID, agentUUID,
	).Scan(&earlyCheckpoints); err != nil {
		t.Fatalf("query checkpoints before context pressure: %v", err)
	}
	require.Equal(t, 0, earlyCheckpoints, "compaction occurred before the complete tool turn: checkpoints")
	// Establish the complete tool turn with ample headroom, then impose context
	// pressure through the public config API. Tokenizer differences must not
	// decide whether this fixture tests a summarized or retained tool result.
	configChange := env.requestJSON(t, ctx, http.MethodPost, project.projectPath+"/agents/"+agentID+"/config",
		map[string]any{"source_format": "yaml", "source": sourceForContextWindow(compactionContextWindow)},
		"idem-"+agentID+"-compaction-budget", project.adminToken, http.StatusOK)
	updatedConfig := testutil.RequireType[map[string]any](t, configChange["agent_config"])
	updatedModel := testutil.RequireType[map[string]any](t, updatedConfig["model"])
	if updatedModel["context_window_tokens"] != float64(compactionContextWindow) {
		t.Fatalf("live compaction model budget = %+v, want context_window_tokens=%d", updatedModel, compactionContextWindow)
	}

	secondPrompt := strings.Join([]string{
		"Create enough ordinary context pressure that the system may compact older history before this turn completes.",
		"Reply with exactly " + bridgeToken + " and no other words.",
		"Additional current-turn padding: " + strings.Repeat("fresh continuation detail ", 1100),
	}, "\n")
	var beforeBridgeSequence int64
	if err := env.db.QueryRow(
		ctx,
		`SELECT coalesce(max(event.sequence), 0) FROM agent_events event JOIN agents agent ON agent.id = event.agent_id WHERE agent.project_id = $1 AND event.agent_id = $2`,
		projectUUID, agentUUID,
	).
		Scan(&beforeBridgeSequence); err != nil {
		t.Fatalf("query pre-bridge event sequence: %v", err)
	}
	project.createInput(t, ctx, agentID, secondPrompt)
	const maxCompactionRounds = 3
	waitForServiceE2EConditionUntil(t, ctx, time.Now().Add(5*time.Minute), func() (bool, string) {
		// Read output first so the evidence below cannot precede a newly completed turn.
		latestOutput, err := latestModelOutputTextAfterSequence(ctx, env, projectUUID, agentUUID, beforeBridgeSequence)
		if err != nil {
			return false, err.Error()
		}
		var checkpoints, matchingCheckpoints, compactedContexts, failedBudgetContexts int
		if err := env.db.QueryRow(
			ctx,
			`SELECT count(*), count(*) FILTER (WHERE strpos(checkpoint.summary, $3) > 0 AND strpos(checkpoint.summary, $4) > 0 AND strpos(checkpoint.summary, $5) = 0) FROM context_checkpoints checkpoint JOIN agents agent ON agent.id = checkpoint.agent_id WHERE agent.project_id = $1 AND checkpoint.agent_id = $2`,
			projectUUID, agentUUID, projectLabel, sampleID, rawPaddingToken,
		).
			Scan(&checkpoints, &matchingCheckpoints); err != nil {
			return false, err.Error()
		}
		compactedContexts, err = successfulContextsUsingSummaryCheckpoint(ctx, env, projectUUID, agentUUID,
			projectLabel, rawPaddingToken)
		if err != nil {
			return false, err.Error()
		}
		if err := env.db.QueryRow(
			ctx,
			`SELECT count(*) FROM model_call_contexts WHERE project_id = $1 AND agent_id = $2 AND operation_kind = 'normal' AND state = 'failed' AND recovery_kind = 'compact' AND error_kind = 'context_window' AND error_code = 'configured_input_budget_exceeded'`,
			projectUUID, agentUUID,
		).
			Scan(&failedBudgetContexts); err != nil {
			return false, err.Error()
		}
		require.LessOrEqual(t, checkpoints, maxCompactionRounds, "compaction kept repeating")
		require.LessOrEqual(t, failedBudgetContexts, maxCompactionRounds, "compaction kept repeating")
		outputMatches := strings.Contains(latestOutput, bridgeToken) &&
			!strings.Contains(latestOutput, projectLabel) &&
			!strings.Contains(latestOutput, sampleID)
		if outputMatches && matchingCheckpoints >= 1 && compactedContexts >= 1 && failedBudgetContexts >= 1 {
			return true, ""
		}
		var locks, wakeups int
		if err := env.db.QueryRow(ctx, scopedAgentRuntimeLockCountSQL, projectUUID, agentUUID).
			Scan(&locks); err != nil {
			return false, err.Error()
		}
		if err := env.db.QueryRow(
			ctx,
			`SELECT count(*) FROM agent_wakeups wake JOIN agents agent ON agent.id = wake.agent_id WHERE agent.project_id = $1 AND wake.agent_id = $2`,
			projectUUID, agentUUID,
		).
			Scan(&wakeups); err != nil {
			return false, err.Error()
		}
		if latestOutput != "" && locks == 0 && wakeups == 0 {
			t.Fatalf(
				"idle agent violated compaction bridge contract: checkpoints=%d matching_checkpoints=%d compacted_contexts=%d failed_budget_contexts=%d output=%q want_contains=%q want_excludes=%q,%q",
				checkpoints,
				matchingCheckpoints,
				compactedContexts,
				failedBudgetContexts,
				latestOutput,
				bridgeToken,
				projectLabel,
				sampleID,
			)
		}
		return false, "live compaction bridge not complete checkpoints=" + itoa(checkpoints) +
			" matching_checkpoints=" + itoa(matchingCheckpoints) +
			" compacted_contexts=" + itoa(compactedContexts) +
			" failed_budget_contexts=" + itoa(failedBudgetContexts) +
			" locks=" + itoa(locks) +
			" wakeups=" + itoa(wakeups) +
			" latest_output=" + strconv.Quote(latestOutput) +
			" worker_logs=" + worker.logExcerpt()
	})
	waitForLiveAgentIdle(t, ctx, env, project.projectID, agentID, worker)
	assertLiveBudgetAdmissionEvidence(t, ctx, env, projectUUID, agentUUID)
	assertLiveCompactionUsage(t, ctx, env, projectUUID, agentUUID, opts.RequireProviderReportedCost)
	assertLiveToolResultEvidence(t, ctx, env, projectUUID, agentUUID, toolName, sampleID)
	assertLiveToolResultSummarized(t, ctx, env, projectUUID, agentUUID, toolName, sampleID)

	var beforeRecallSequence int64
	if err := env.db.QueryRow(
		ctx,
		`SELECT coalesce(max(event.sequence), 0) FROM agent_events event JOIN agents agent ON agent.id = event.agent_id WHERE agent.project_id = $1 AND event.agent_id = $2`,
		projectUUID, agentUUID,
	).
		Scan(&beforeRecallSequence); err != nil {
		t.Fatalf("query pre-recall event sequence: %v", err)
	}
	project.createInput(
		t,
		ctx,
		agentID,
		"What are the fictional project label and generated sample identifier from the earlier tool call? Reply with both exact values and no explanation.",
	)
	waitForServiceE2EConditionUntil(t, ctx, time.Now().Add(5*time.Minute), func() (bool, string) {
		var compactedContexts, locks, wakeups int
		var err error
		compactedContexts, err = successfulContextsUsingSummaryCheckpoint(ctx, env, projectUUID, agentUUID,
			projectLabel, rawPaddingToken)
		if err != nil {
			return false, err.Error()
		}
		if err := env.db.QueryRow(ctx, scopedAgentRuntimeLockCountSQL, projectUUID, agentUUID).
			Scan(&locks); err != nil {
			return false, err.Error()
		}
		if err := env.db.QueryRow(
			ctx,
			`SELECT count(*) FROM agent_wakeups wake JOIN agents agent ON agent.id = wake.agent_id WHERE agent.project_id = $1 AND wake.agent_id = $2`,
			projectUUID, agentUUID,
		).
			Scan(&wakeups); err != nil {
			return false, err.Error()
		}
		latestOutput, err := latestModelOutputTextAfterSequence(ctx, env, projectUUID, agentUUID, beforeRecallSequence)
		if err != nil {
			return false, err.Error()
		}
		if strings.Contains(latestOutput, projectLabel) &&
			strings.Contains(latestOutput, sampleID) &&
			compactedContexts >= 2 && locks == 0 && wakeups == 0 {
			return true, ""
		}
		if compactedContexts >= 2 && locks == 0 && wakeups == 0 {
			t.Fatalf("post-compaction recall output omitted durable fact: output=%q want_contains=%q,%q", latestOutput,
				projectLabel, sampleID)
		}
		return false, "live compaction recall not complete compacted_contexts=" + itoa(compactedContexts) +
			" locks=" + itoa(locks) +
			" wakeups=" + itoa(wakeups) +
			" latest_output=" + strconv.Quote(latestOutput) +
			" worker_logs=" + worker.logExcerpt()
	})
	assertLiveToolResultEvidence(t, ctx, env, projectUUID, agentUUID, toolName, sampleID)
}

func latestModelOutputTextAfterSequence(
	ctx context.Context,
	env *serviceE2EEnvironment,
	projectUUID, agentUUID string,
	afterSequence int64,
) (string, error) {
	var latestOutput string
	err := env.db.QueryRow(ctx, `
SELECT coalesce((
  SELECT string_agg(block.text_content, '' ORDER BY block.ordinal)
  FROM agent_events event
  JOIN agents agent ON agent.id = event.agent_id
  JOIN content_blocks block
    ON block.agent_id = event.agent_id
   AND block.owner_model_output_id = event.model_output_id
  WHERE agent.project_id = $1
    AND event.agent_id = $2
    AND event.sequence > $3
    AND event.event_kind = 'model_output'
    AND block.block_kind = 'text'
  GROUP BY event.sequence
  ORDER BY event.sequence DESC
  LIMIT 1
), '')`, projectUUID, agentUUID, afterSequence).Scan(&latestOutput)
	return latestOutput, err
}

func waitForLiveModelOutputText(
	t *testing.T,
	ctx context.Context,
	env *serviceE2EEnvironment,
	projectID, agentID, contains string,
	worker serviceProcess,
) {
	t.Helper()
	projectUUID := mustDecodeServiceE2EPublicID(t, publicid.KindProject, projectID)
	agentUUID := mustDecodeServiceE2EPublicID(t, publicid.KindAgent, agentID)
	waitForServiceE2EConditionUntil(t, ctx, time.Now().Add(3*time.Minute), func() (bool, string) {
		latestOutput, err := latestModelOutputTextAfterSequence(ctx, env, projectUUID, agentUUID, 0)
		if err != nil {
			return false, err.Error()
		}
		if strings.Contains(latestOutput, contains) {
			return true, ""
		}
		latestFailure, err := latestTerminalLiveModelFailure(ctx, env, projectUUID, agentUUID, 0)
		if err != nil {
			return false, err.Error()
		}
		if latestFailure != "" {
			t.Fatalf("terminal live model failure: %s worker_logs=%s", latestFailure, worker.logExcerpt())
		}
		return false, "latest live model output=" + strconv.Quote(latestOutput) +
			" missing=" + contains + " worker_logs=" + worker.logExcerpt()
	})
}

func waitForLiveModelOutputContaining(
	t *testing.T,
	ctx context.Context,
	env *serviceE2EEnvironment,
	projectID, agentID string,
	afterSequence int64,
	expected []string,
	worker serviceProcess,
) string {
	t.Helper()
	projectUUID := mustDecodeServiceE2EPublicID(t, publicid.KindProject, projectID)
	agentUUID := mustDecodeServiceE2EPublicID(t, publicid.KindAgent, agentID)
	var matchedOutput string
	waitForServiceE2EConditionUntil(t, ctx, time.Now().Add(3*time.Minute), func() (bool, string) {
		latestOutput, err := latestModelOutputTextAfterSequence(ctx, env, projectUUID, agentUUID, afterSequence)
		if err != nil {
			return false, err.Error()
		}
		for _, value := range expected {
			if !strings.Contains(latestOutput, value) {
				latestFailure, failureErr := latestTerminalLiveModelFailure(ctx, env, projectUUID, agentUUID,
					afterSequence)
				if failureErr != nil {
					return false, failureErr.Error()
				}
				if latestFailure != "" {
					t.Fatalf("terminal live model failure: %s worker_logs=%s", latestFailure, worker.logExcerpt())
				}
				return false, "latest live model output=" + latestOutput +
					" missing=" + value + " worker_logs=" + worker.logExcerpt()
			}
		}
		matchedOutput = latestOutput
		return true, ""
	})
	return matchedOutput
}

func latestTerminalLiveModelFailure(
	ctx context.Context,
	env *serviceE2EEnvironment,
	projectID, agentID string,
	afterSequence int64,
) (string, error) {
	var failure string
	err := env.db.QueryRow(ctx, `
SELECT coalesce((
  SELECT concat_ws(' ', error_code, error_message, error_details::text)
  FROM model_call_contexts
  WHERE project_id = $1
    AND agent_id = $2
    AND input_event_sequence > $3
    AND state = 'failed'
    AND coalesce(recovery_kind, '') = ''
  ORDER BY input_event_sequence DESC, attempt_number DESC
  LIMIT 1
), '')`, projectID, agentID, afterSequence).Scan(&failure)
	return failure, err
}

func waitForLiveAgentIdle(
	t *testing.T,
	ctx context.Context,
	env *serviceE2EEnvironment,
	projectID, agentID string,
	worker serviceProcess,
) {
	t.Helper()
	projectUUID := mustDecodeServiceE2EPublicID(t, publicid.KindProject, projectID)
	agentUUID := mustDecodeServiceE2EPublicID(t, publicid.KindAgent, agentID)
	waitForServiceE2ECondition(t, ctx, func() (bool, string) {
		var locks, wakeups int
		if err := env.db.QueryRow(ctx, scopedAgentRuntimeLockCountSQL, projectUUID, agentUUID).
			Scan(&locks); err != nil {
			return false, err.Error()
		}
		if err := env.db.QueryRow(
			ctx,
			`SELECT count(*) FROM agent_wakeups wake JOIN agents agent ON agent.id = wake.agent_id WHERE agent.project_id = $1 AND wake.agent_id = $2`,
			projectUUID, agentUUID,
		).
			Scan(&wakeups); err != nil {
			return false, err.Error()
		}
		return locks == 0 && wakeups == 0,
			"live provider runtime lock or wakeup still present worker_logs=" + worker.logExcerpt()
	})
}
