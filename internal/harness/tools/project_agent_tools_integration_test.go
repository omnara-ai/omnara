//go:build integration

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/interactionform"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/stretchr/testify/require"
)

func projectAgentID(t *testing.T, id uuid.UUID) string {
	t.Helper()
	value, err := publicid.Encode(publicid.KindAgent, id)
	require.NoError(t, err)
	return value
}

func projectAgentCaller(t *testing.T, base integrationToolFixture, targets map[string][]string) integrationToolFixture {
	t.Helper()
	tools := map[string]agentconfig.AgentConfigToolSource{}
	for name, ids := range targets {
		config, err := json.Marshal(agentconfig.AgentToolConfig{AgentIDs: ids})
		require.NoError(t, err)
		tools[name] = agentconfig.AgentConfigToolSource{Config: config}
	}
	return projectAgentCallerWithTools(t, base, tools)
}

func projectAgentCallerWithTools(
	t *testing.T, base integrationToolFixture, tools map[string]agentconfig.AgentConfigToolSource,
) integrationToolFixture {
	t.Helper()
	ctx := t.Context()
	source, err := agentconfig.ParseSource(
		agentconfig.SourceFormat(base.AgentConfig.SourceFormat), []byte(base.AgentConfig.Source),
	)
	require.NoError(t, err)
	source.Tools = tools
	config, err := base.Store.Execution().CreateAgentConfig(
		ctx, integrationToolConfigChangeInput(t, base, source).CreateAgentConfigInput,
	)
	require.NoError(t, err)
	launch, err := base.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID: toolsTestProjectID, AgentConfigID: config.ID, Name: new("Coordinator"),
		LaunchedBy: toolsTestUserPrincipal(base.User.ID), Message: "Coordinate the project agents.",
	})
	require.NoError(t, err)
	return claimProjectAgentCaller(t, base, launch.Agent, config)
}

func claimProjectAgentCaller(
	t *testing.T, base integrationToolFixture, agent executionstore.AgentRecord, config executionstore.AgentConfigRecord,
) integrationToolFixture {
	t.Helper()
	ctx := t.Context()
	claim, found, err := base.Store.Execution().ClaimNextAgentWork(ctx, toolsTestClaimInput())
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, agent.ID, claim.AgentID)
	admitted := claim.Model.AdmittedInputTurn
	inputIDs := make([]uuid.UUID, len(admitted.Inputs))
	for i, input := range admitted.Inputs {
		inputIDs[i] = input.ID
	}
	modelCall := claimNormalModelCallForToolsTest(t, ctx, base.Store, toolsTestProjectID, agent.ID,
		claim.RuntimeLock, inputIDs, config.ID, admitted.Events[0].Sequence, uuid.Nil)
	caller := base
	caller.Agent, caller.AgentConfig, caller.Lock = agent, config, claim.RuntimeLock
	caller.ModelCallContextID, caller.ModelOutputEventID = modelCall.Context.ID, uuid.Nil
	contract, err := agentconfig.RuntimeContractFromCompiled(config.CompiledDefinition, config.EffectiveDefinitionHash)
	require.NoError(t, err)
	caller.IntegrationTools = map[string]ToolSpec{}
	for _, tool := range contract.Tools {
		caller.IntegrationTools[tool.Name] = ToolSpec{Type: tool.Type, Permission: tool.Permission,
			InputSchema: tool.InputSchema, Config: tool.Config}
	}
	return caller
}

func TestProjectAgentMessageApprovalRechecksAccess(t *testing.T) {
	for _, change := range []string{
		"unchanged", "profile", "removed", "restored", "custom", "revoked", "permission", "disabled",
	} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			base := newIntegrationToolFixture(t, ctx, "project-agent-approval")
			targetID := projectAgentID(t, base.Agent.ID)
			permission := toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)
			f := projectAgentCallerWithTools(t, base, map[string]agentconfig.AgentConfigToolSource{
				"message_agent": {Permission: &permission, Config: json.RawMessage(fmt.Sprintf(`{"agent_ids":[%q]}`, targetID))},
			})
			call := f.recordPendingToolCall(t, ctx, "send", "message_agent",
				fmt.Sprintf(`{"agent_id":%q,"message":"Approved message"}`, targetID), f.Now)
			executor := Executor{Store: f.Store}
			require.NoError(t, executor.PrepareToolCallPermission(ctx, f.turn(), call))
			interaction := integrationToolInteraction(
				t, ctx, f, f.toolCallID(t, ctx, call.ID), executionstore.AgentInteractionKindPermission,
			)
			actor, err := executionstore.OmnaraActorParams(toolsTestOrgID, toolsTestUserPrincipal(f.User.ID))
			require.NoError(t, err)
			_, err = f.Store.Execution().ResolveAgentInteraction(ctx, executionstore.ResolveAgentInteractionInput{
				ProjectID: toolsTestProjectID, AgentID: f.Agent.ID, ID: interaction.ID, Actor: actor,
				Resolution: interactionform.Resolution{
					Answers: []interactionform.Answer{{OptionIndices: []int{toolpermission.AllowOptionIndex}}},
				},
			})
			require.NoError(t, err)
			require.NoError(t, executor.PrepareToolCallPermission(ctx, f.turn(), call))
			source, err := agentconfig.ParseSource(
				agentconfig.SourceFormat(f.AgentConfig.SourceFormat), []byte(f.AgentConfig.Source),
			)
			require.NoError(t, err)
			entry := source.Tools[call.Name]
			switch change {
			case "unchanged":
				source.Instruction += " Be concise."
			case "profile":
				profile, err := publicid.Encode(publicid.KindAgentProfile, base.Profile.ID)
				require.NoError(t, err)
				entry.Config = json.RawMessage(fmt.Sprintf(`{"agent_profile_ids":[%q]}`, profile))
				source.Tools[call.Name] = entry
			case "removed", "restored":
				delete(source.Tools, call.Name)
				if change == "restored" {
					changeIntegrationToolConfig(t, ctx, f, source)
					source.Tools[call.Name] = entry
				}
			case "custom":
				source.Tools[call.Name] = agentconfig.AgentConfigToolSource{
					Type: toolcatalog.ToolTypeCustom, Description: "External delivery", Permission: entry.Permission,
					InputSchema: json.RawMessage(`{"type":"object"}`),
				}
			case "revoked":
				entry.Config = json.RawMessage(fmt.Sprintf(`{"agent_ids":[%q]}`, projectAgentID(t, uuid.New())))
				source.Tools[call.Name] = entry
			case "permission":
				permission := toolpermission.DefaultSelection(toolpermission.ModeAlwaysDeny)
				entry.Permission = &permission
				source.Tools[call.Name] = entry
			case "disabled":
				entry.Enabled = new(false)
				source.Tools[call.Name] = entry
			}
			changeIntegrationToolConfig(t, ctx, f, source)
			_, err = executor.Dispatch(ctx, f.turn(), call)
			require.NoError(t, err)
			record, err := f.Store.Execution().GetToolCall(ctx, toolsTestProjectID, f.Agent.ID, f.toolCallID(t, ctx, call.ID))
			require.NoError(t, err)
			var count int
			require.NoError(t,
				f.Pool.QueryRow(ctx, `SELECT count(*) FROM agent_inputs WHERE idempotency_scope='agent_message'`).Scan(&count),
			)
			if change == "unchanged" || change == "restored" || change == "profile" {
				require.Equal(t, executionstore.ToolResultOutcomeSucceeded, record.Outcome)
				require.Equal(t, 1, count)
			} else {
				require.Equal(t, executionstore.ToolResultOutcomeFailed, record.Outcome)
				require.Zero(t, count)
			}
		})
	}
}

func foreignProjectAgent(t *testing.T, base integrationToolFixture) executionstore.AgentRecord {
	t.Helper()
	ctx := t.Context()
	projectID := uuid.New()
	_, err := base.Pool.Exec(ctx,
		`INSERT INTO projects(id, org_id, name, created_at, updated_at)
 VALUES ($1, $2, 'Other project', now(), now())`, projectID, toolsTestOrgID)
	require.NoError(t, err)
	_, err = base.Store.Models().CreateProjectModelGrant(ctx, modelstore.CreateProjectModelGrantInput{
		OrgID: toolsTestOrgID, ProjectID: projectID, ConfiguredModelID: base.AgentConfig.ConfiguredModelID,
	})
	require.NoError(t, err)
	config, err := base.Store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID: projectID, Source: base.AgentConfig.Source, SourceFormat: base.AgentConfig.SourceFormat,
		ConfiguredModelID: base.AgentConfig.ConfiguredModelID, CompiledDefinition: base.AgentConfig.CompiledDefinition,
		EffectiveDefinitionHash: base.AgentConfig.EffectiveDefinitionHash,
	})
	require.NoError(t, err)
	launch, err := base.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID: projectID, AgentConfigID: config.ID, LaunchedBy: toolsTestUserPrincipal(base.User.ID),
	})
	require.NoError(t, err)
	return launch.Agent
}

func launchProjectAgentTarget(t *testing.T, base integrationToolFixture, profile uuid.UUID, child bool) uuid.UUID {
	t.Helper()
	input := executionstore.LaunchAgentInput{
		ProjectID: toolsTestProjectID, ProfileID: profile, AgentConfigID: base.AgentConfig.ID,
		LaunchedBy: toolsTestUserPrincipal(base.User.ID),
	}
	if child {
		input.Subagent = &executionstore.SubagentLaunch{ParentAgentID: base.Agent.ID, Key: "child", MaxDepth: 4}
	}
	result, err := base.Store.Execution().LaunchAgent(t.Context(), input)
	require.NoError(t, err)
	return result.Agent.ID
}

func TestProjectAgentToolsScopeAndDelivery(t *testing.T) {
	ctx := t.Context()
	base := newIntegrationToolFixture(t, ctx, "project-agent-tools")
	question := base.recordToolCall(t, ctx, "question", "ask_question",
		`{"questions":[{"prompt":"Proceed?","options":[{"label":"Yes"},{"label":"No"}]}]}`, base.Now)
	_, err := (Executor{Store: base.Store}).Dispatch(ctx, base.turn(), question)
	require.NoError(t, err)
	foreign := foreignProjectAgent(t, base)
	targetID, foreignID := projectAgentID(t, base.Agent.ID), projectAgentID(t, foreign.ID)
	childID := projectAgentID(t, launchProjectAgentTarget(t, base, base.Profile.ID, true))
	f := projectAgentCaller(t, base, map[string][]string{
		"list_project_agents": {targetID, foreignID, childID},
		"read_agent_events":   {targetID, childID},
		"message_agent":       {targetID, foreignID, childID},
	})
	callerID := projectAgentID(t, f.Agent.ID)
	var callerTurnID uuid.UUID
	require.NoError(t,
		f.Pool.QueryRow(ctx, `SELECT id FROM agent_turns WHERE agent_id=$1`, f.Agent.ID).Scan(&callerTurnID),
	)
	turnID, err := publicid.Encode(publicid.KindAgentTurn, callerTurnID)
	require.NoError(t, err)
	calls := []model.ToolCall{
		{ID: "list", Name: "list_project_agents", Input: json.RawMessage(`{}`)},
		{ID: "read", Name: "read_agent_events", Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q}`, targetID))},
		{ID: "send", Name: "message_agent",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"Please check the build."}`, targetID))},
		{ID: "child_send", Name: "message_agent",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"Denied"}`, childID))},
		{ID: "child_read", Name: "read_agent_events", Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q}`, childID))},
		{ID: "foreign", Name: "message_agent",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"Denied"}`, foreignID))},
		{ID: "self", Name: "message_agent",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"Denied"}`, callerID))},
		{ID: "unlisted", Name: "read_agent_events", Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q}`, foreignID))},
		{ID: "wrong_turn", Name: "read_agent_events",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"turn_id":%q}`, targetID, turnID))},
		{ID: "forged", Name: "message_agent",
			Input: json.RawMessage(fmt.Sprintf(
				`{"agent_id":%q,"message":"Denied","config":{"agent_ids":[%q]}}`, foreignID, foreignID,
			))},
	}
	f.recordToolCalls(t, ctx, calls, f.Now)
	executor := Executor{Store: f.Store}
	for _, call := range calls {
		result, err := executor.Dispatch(ctx, f.turn(), call)
		require.NoError(t, err, call.ID)
		require.Equal(t, DispatchCompleted, result.Disposition, call.ID)
		switch call.ID {
		case "list":
			require.Contains(t, string(result.ContentParts), targetID)
			require.NotContains(t, string(result.ContentParts), foreignID)
			require.NotContains(t, string(result.ContentParts), childID)
			require.NotContains(t, string(result.ContentParts), callerID)
		case "read":
			require.Contains(t, string(result.ContentParts), "send an integration reply")
		case "send":
			requireMatchesOutputSchema(t, builtInOutputSchema(t, call.Name), firstStructuredValue(t, result.ContentParts))
			require.Contains(t, string(result.ContentParts), `"queued"`)
			replayed, err := executor.Dispatch(ctx, f.turn(), call)
			require.NoError(t, err)
			require.JSONEq(t, string(result.ContentParts), string(replayed.ContentParts))
		default:
			record, err := f.Store.Execution().GetToolCall(ctx, toolsTestProjectID, f.Agent.ID, f.toolCallID(t, ctx, call.ID))
			require.NoError(t, err)
			require.Equal(t, executionstore.ToolResultOutcomeFailed, record.Outcome, call.ID)
		}
	}
	var count int
	var mode, actor, text, sourceLinkKind string
	var sourceToolCallID uuid.UUID
	require.NoError(t,
		f.Pool.QueryRow(ctx, `SELECT count(*) FROM agent_inputs WHERE idempotency_scope='agent_message'`).Scan(&count),
	)
	require.Equal(t, 1, count)
	require.NoError(t, f.Pool.QueryRow(ctx, `SELECT input.delivery_mode, actor.provider_user_id, block.text_content,
input.source_link_kind, input.source_tool_call_id
FROM agent_inputs input JOIN actors actor ON actor.id=input.actor_id
JOIN content_blocks block ON block.owner_agent_input_id=input.id
WHERE input.agent_id=$1 AND input.idempotency_scope='agent_message'`, base.Agent.ID).
		Scan(&mode, &actor, &text, &sourceLinkKind, &sourceToolCallID))
	require.Equal(t, "queued", mode)
	require.Equal(t, callerID, actor)
	require.Equal(t, "message_from", sourceLinkKind)
	require.Equal(t, f.toolCallID(t, ctx, "send"), sourceToolCallID)
	require.Contains(t, text, callerID)
	require.Contains(t, text, "Please check the build.")
	interaction, found, err := f.Store.Execution().GetAgentInteractionByToolCallKind(ctx, toolsTestProjectID,
		base.Agent.ID, base.toolCallID(t, ctx, "question"), executionstore.AgentInteractionKindQuestion)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, executionstore.AgentInteractionStateOpen, interaction.State)
}

func TestProjectAgentMessageWithNULFailsBeforeApprovalOrDelivery(t *testing.T) {
	ctx := t.Context()
	base := newIntegrationToolFixture(t, ctx, "project-agent-invalid-message")
	target := projectAgentID(t, base.Agent.ID)
	permission := toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)
	f := projectAgentCallerWithTools(t, base, map[string]agentconfig.AgentConfigToolSource{
		"message_agent": {Permission: &permission, Config: json.RawMessage(fmt.Sprintf(`{"agent_ids":[%q]}`, target))},
	})
	part := model.NewToolCallPart("send", "message_agent", json.RawMessage(fmt.Sprintf(
		`{"agent_id":%q,"message":"before\u0000after"}`, target,
	)))
	response, err := model.NewResponseEnvelopeForStorage("gpt-test",
		modelprotocol.APIFormatOpenAIResponses, modelprotocol.APIVariantDefault,
		model.Response{ID: "invalid-message", StopReason: model.StopReasonToolUse, Content: []model.ResponsePart{part}})
	require.NoError(t, err)
	store := f.Store.Execution()
	input := executionstore.RecordToolCallSourceAndCompleteContextInput{
		ProjectID: toolsTestProjectID, AgentID: f.Agent.ID, RuntimeLockID: f.Lock.ID,
		ModelCallContextID: f.ModelCallContextID, ProviderResponse: response,
		ToolCallBindings: []executionstore.ToolCallBindingInput{
			{ProviderCallID: part.ProviderCallID, Type: toolcatalog.ToolTypeBuiltIn},
		},
	}
	_, records, err := store.RecordToolCallSourceAndCompleteContext(ctx, input)
	require.NoError(t, err)
	require.Len(t, records, 1)
	record := records[0]
	require.Equal(t, executionstore.ToolCallStateCompleted, record.State)
	require.Equal(t, executionstore.ToolResultOutcomeFailed, record.Outcome)
	failure := toolResultMapFromTestParts(t, record.ResultContentParts)
	require.Equal(t, "malformed", failure["error_code"])
	require.Contains(t, failure["error"], "unsupported characters")

	executor := Executor{Store: f.Store}
	call := model.ToolCallsFromEnvelope(response)[0]
	require.NoError(t, executor.PrepareToolCallPermission(ctx, f.turn(), call))
	replayed, err := executor.Dispatch(ctx, f.turn(), call)
	require.NoError(t, err)
	require.Equal(t, DispatchCompleted, replayed.Disposition)
	require.JSONEq(t, string(record.ResultContentParts), string(replayed.ContentParts))
	_, found, err := store.GetAgentInteractionByToolCallKind(ctx, toolsTestProjectID, f.Agent.ID, record.ID,
		executionstore.AgentInteractionKindPermission)
	require.NoError(t, err)
	require.False(t, found)
	var delivered bool
	err = f.Pool.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM agent_inputs WHERE agent_id=$1 AND idempotency_scope='agent_message')`, base.Agent.ID).Scan(&delivered)
	require.NoError(t, err)
	require.False(t, delivered)
}

func TestProjectAgentMessageRollsBackBeforeSenderCompletion(t *testing.T) {
	ctx := t.Context()
	base := newIntegrationToolFixture(t, ctx, "peer-send-rollback")
	store := base.Store.Execution()
	target, err := store.CreateAgentFixture(ctx, executionstore.AgentFixtureInput{
		ProjectID: toolsTestProjectID, CurrentConfigID: base.AgentConfig.ID, Name: "Recipient",
	})
	require.NoError(t, err)
	targetID := projectAgentID(t, target.ID)
	f := projectAgentCaller(t, base, map[string][]string{"message_agent": {targetID}})
	args := fmt.Sprintf(`{"agent_id":%q,"message":"Hello"}`, targetID)
	call := f.recordToolCall(t, ctx, "send", "message_agent", args, f.Now)
	callID := f.toolCallID(t, ctx, call.ID)
	injected := errors.New("sender completion failed")
	var attemptedInput uuid.UUID
	command := executionstore.MessageAgentForToolCall(
		executionstore.MessageAgentInput{TargetAgentID: target.ID, Message: "Hello"},
		func(input executionstore.AgentInputRecord) (executionstore.ToolCallCompletionInput, error) {
			attemptedInput = input.ID
			return executionstore.ToolCallCompletionInput{}, injected
		})
	_, err = store.IntegrationExecuteToolCallOnce(ctx, executionstore.ExecuteToolCallInput{
		ProjectID: toolsTestProjectID, AgentID: f.Agent.ID, ToolCallID: callID, RuntimeLockID: f.Lock.ID,
	}, command)
	require.ErrorIs(t, err, injected)
	require.NotEqual(t, uuid.Nil, attemptedInput)
	assertRecipientCounts := func(inputs, events int) {
		t.Helper()
		var storedInputs, inputEvents int
		err := f.Pool.QueryRow(ctx, `SELECT count(DISTINCT input.id), count(event.id)
			FROM agent_inputs input LEFT JOIN agent_events event ON event.agent_input_id=input.id
			WHERE input.agent_id=$1 AND input.input_kind='content'`, target.ID).Scan(&storedInputs, &inputEvents)
		require.NoError(t, err)
		require.Equal(t, inputs, storedInputs)
		require.Equal(t, events, inputEvents)
	}
	assertRecipientCounts(0, 0)
	record, err := store.GetToolCall(ctx, toolsTestProjectID, f.Agent.ID, callID)
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolCallStateReady, record.State)
	require.Nil(t, record.CompletedAt)

	executor := Executor{Store: f.Store}
	sent, err := executor.Dispatch(ctx, f.turn(), call)
	require.NoError(t, err)
	require.Equal(t, DispatchCompleted, sent.Disposition)
	assertRecipientCounts(1, 0)
	record, err = store.GetToolCall(ctx, toolsTestProjectID, f.Agent.ID, callID)
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolResultOutcomeSucceeded, record.Outcome)
	claim, found, err := store.ClaimNextAgentWork(ctx, toolsTestClaimInput())
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, target.ID, claim.AgentID)
	admitted := claim.Model.AdmittedInputTurn
	require.Len(t, admitted.Inputs, 1)
	inputID, err := publicid.Encode(publicid.KindAgentInput, admitted.Inputs[0].ID)
	require.NoError(t, err)
	require.Equal(t, inputID, toolResultMapFromTestParts(t, sent.ContentParts)["input_id"])
	replay, err := executor.Dispatch(ctx, f.turn(), call)
	require.NoError(t, err)
	require.Equal(t, DispatchCompleted, replay.Disposition)
	require.JSONEq(t, string(record.ResultContentParts), string(replay.ContentParts))
	assertRecipientCounts(1, 1)
}

func TestProjectAgentMessageConcurrentRetries(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	base := newIntegrationToolFixture(t, ctx, "project-agent-concurrent")
	targetID := projectAgentID(t, base.Agent.ID)
	f := projectAgentCaller(t, base, map[string][]string{"message_agent": {targetID}})
	calls := []model.ToolCall{
		{ID: "first", Name: "message_agent",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"First"}`, targetID))},
		{ID: "second", Name: "message_agent",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"Second"}`, targetID))},
	}
	f.recordToolCalls(t, ctx, calls, f.Now)
	executor, turn := Executor{Store: f.Store}, f.turn()
	results := make(chan error, 4)
	for range 2 {
		for _, call := range calls {
			go func() {
				result, err := executor.Dispatch(ctx, turn, call)
				if err == nil && result.Disposition != DispatchCompleted {
					err = fmt.Errorf("unexpected disposition: %v", result.Disposition)
				}
				results <- err
			}()
		}
	}
	for range 4 {
		require.NoError(t, <-results)
	}
	var count int
	require.NoError(t,
		f.Pool.QueryRow(ctx, `SELECT count(*) FROM agent_inputs WHERE idempotency_scope='agent_message'`).Scan(&count),
	)
	require.Equal(t, 2, count)
}

func TestProjectAgentToolsRevocationAndIndependentScopes(t *testing.T) {
	ctx := t.Context()
	base := newIntegrationToolFixture(t, ctx, "project-agent-revoke")
	targetID := projectAgentID(t, base.Agent.ID)
	peerID := projectAgentID(t, launchProjectAgentTarget(t, base, base.Profile.ID, false))
	originalOnly := projectAgentID(t, launchProjectAgentTarget(t, base, uuid.Nil, false))
	profile, err := publicid.Encode(publicid.KindAgentProfile, base.Profile.ID)
	require.NoError(t, err)
	f := projectAgentCaller(t, base, map[string][]string{
		"list_project_agents": {originalOnly, peerID}, "read_agent_events": {targetID}, "message_agent": {targetID},
	})
	calls := []model.ToolCall{
		{ID: "list", Name: "list_project_agents", Input: json.RawMessage(`{}`)},
		{ID: "send", Name: "message_agent",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"Must not arrive"}`, targetID))},
		{ID: "read", Name: "read_agent_events", Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q}`, targetID))},
	}
	f.recordToolCalls(t, ctx, calls, f.Now)
	source, err := agentconfig.ParseSource(
		agentconfig.SourceFormat(f.AgentConfig.SourceFormat), []byte(f.AgentConfig.Source),
	)
	require.NoError(t, err)
	source.Tools["list_project_agents"] = agentconfig.AgentConfigToolSource{
		Config: json.RawMessage(fmt.Sprintf(`{"agent_profile_ids":[%q]}`, profile)),
	}
	source.Tools["message_agent"] = agentconfig.AgentConfigToolSource{
		Config: json.RawMessage(fmt.Sprintf(`{"agent_ids":[%q]}`, originalOnly)),
	}
	changeIntegrationToolConfig(t, ctx, f, source)
	for _, call := range calls {
		result, err := (Executor{Store: f.Store}).Dispatch(ctx, f.turn(), call)
		require.NoError(t, err)
		switch call.ID {
		case "list":
			require.Contains(t, string(result.ContentParts), peerID)
			require.NotContains(t, string(result.ContentParts), originalOnly)
			require.NotContains(t, string(result.ContentParts), targetID)
		case "send":
			require.Contains(t, string(result.ContentParts), "agent is unavailable")
		case "read":
			require.Contains(t, string(result.ContentParts), "send an integration reply")
		}
	}
	var count int
	require.NoError(t,
		f.Pool.QueryRow(ctx, `SELECT count(*) FROM agent_inputs WHERE idempotency_scope='agent_message'`).Scan(&count),
	)
	require.Zero(t, count)
}

func TestProfileGrantSurvivesAnExactGrantForTheSameAgent(t *testing.T) {
	ctx := t.Context()
	base := newIntegrationToolFixture(t, ctx, "profile-grants")
	profile, err := publicid.Encode(publicid.KindAgentProfile, base.Profile.ID)
	require.NoError(t, err)
	grant := agentconfig.AgentConfigToolSource{Config: json.RawMessage(fmt.Sprintf(`{"agent_profile_ids":[%q]}`, profile))}
	other := launchProjectAgentTarget(t, base, base.Profile.ID, false)
	f := projectAgentCallerWithTools(t, base, map[string]agentconfig.AgentConfigToolSource{
		"list_project_agents": grant, "read_agent_events": grant,
	})
	target := projectAgentID(t, base.Agent.ID)
	calls := []model.ToolCall{
		{ID: "list", Name: "list_project_agents", Input: json.RawMessage(`{}`)},
		{ID: "read", Name: "read_agent_events", Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q}`, target))},
	}
	f.recordToolCalls(t, ctx, calls, f.Now)
	source, err := agentconfig.ParseSource(
		agentconfig.SourceFormat(f.AgentConfig.SourceFormat), []byte(f.AgentConfig.Source),
	)
	require.NoError(t, err)
	source.Tools["list_project_agents"] = agentconfig.AgentConfigToolSource{
		Config: json.RawMessage(fmt.Sprintf(`{"agent_ids":[%q]}`, target)),
	}
	changeIntegrationToolConfig(t, ctx, f, source)
	ex := Executor{Store: f.Store}
	result, err := ex.Dispatch(ctx, f.turn(), calls[0])
	require.NoError(t, err)
	require.Contains(t, string(result.ContentParts), target)
	require.NotContains(t, string(result.ContentParts), projectAgentID(t, other))
	result, err = ex.Dispatch(ctx, f.turn(), calls[1])
	require.NoError(t, err)
	require.Contains(t, string(result.ContentParts), "send an integration reply")
}

func TestProjectAgentReadRechecksAccessBeforeCompletion(t *testing.T) {
	for _, name := range []string{"list_project_agents", "read_agent_events"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			base := newIntegrationToolFixture(t, ctx, "project-agent-read-race")
			targetID := projectAgentID(t, base.Agent.ID)
			f := projectAgentCaller(t, base, map[string][]string{name: {targetID}})
			input := `{}`
			if name == "read_agent_events" {
				input = fmt.Sprintf(`{"agent_id":%q}`, targetID)
			}
			call := f.recordToolCall(t, ctx, "read", name, input, f.Now)
			source, err := agentconfig.ParseSource(
				agentconfig.SourceFormat(f.AgentConfig.SourceFormat), []byte(f.AgentConfig.Source),
			)
			require.NoError(t, err)
			source.Tools[name] = agentconfig.AgentConfigToolSource{
				Config: json.RawMessage(fmt.Sprintf(`{"agent_ids":[%q]}`, projectAgentID(t, uuid.New()))),
			}
			_, err = f.Store.Execution().ExecuteToolCall(ctx, executionstore.ExecuteToolCallInput{
				ProjectID: toolsTestProjectID, AgentID: f.Agent.ID,
				ToolCallID: f.toolCallID(t, ctx, call.ID), RuntimeLockID: f.Lock.ID,
			}, func(reader *executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
				if name == "list_project_agents" {
					_, err := reader.ListConfiguredToolAgents(ctx, listing.KeysetCursor{}, 10)
					require.NoError(t, err)
				} else {
					_, _, err := reader.ReadConfiguredAgentTurns(ctx, base.Agent.ID, 0, 10)
					require.NoError(t, err)
				}
				changeIntegrationToolConfig(t, ctx, f, source)
				completion := executionstore.ToolCallCompletionInput{
					Outcome:            executionstore.ToolResultOutcomeSucceeded,
					ResultContentParts: json.RawMessage(`[{"type":"text","text":"Private timeline"}]`),
				}
				return executionstore.CompleteAgentToolRead(completion), nil
			})
			require.ErrorIs(t, err, storeerr.ErrInvalidRequest)
			result, err := (Executor{Store: f.Store}).Dispatch(ctx, f.turn(), call)
			require.NoError(t, err)
			require.NotContains(t, string(result.ContentParts), "Private timeline")
		})
	}
}

func TestProjectAgentMessageArchivedAndFull(t *testing.T) {
	for _, archived := range []bool{false, true} {
		t.Run(fmt.Sprint(archived), func(t *testing.T) {
			ctx := t.Context()
			base := newIntegrationToolFixture(t, ctx, "project-agent-unavailable")
			targetID := projectAgentID(t, base.Agent.ID)
			f := projectAgentCaller(t, base, map[string][]string{"message_agent": {targetID}})
			if archived {
				_, _, err := f.Store.Execution().ArchiveAgent(
					ctx, toolsTestProjectID, base.Agent.ID, toolsTestUserPrincipal(base.User.ID),
				)
				require.NoError(t, err)
			} else {
				for range 50 {
					_, _, _, err := f.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
						ProjectID: toolsTestProjectID, AgentID: base.Agent.ID,
						ContentBlocks: json.RawMessage(`[{"type":"text","text":"pending"}]`),
					})
					require.NoError(t, err)
				}
			}
			call := f.recordToolCall(t, ctx, "send", "message_agent",
				fmt.Sprintf(`{"agent_id":%q,"message":"Denied"}`, targetID), time.Now())
			result, err := (Executor{Store: f.Store}).Dispatch(ctx, f.turn(), call)
			require.NoError(t, err)
			if archived {
				require.Contains(t, string(result.ContentParts), "archived")
			} else {
				require.Contains(t, string(result.ContentParts), "agent_backlog_full")
			}
		})
	}
}

func TestCustomOverridesUseExternalCompletion(t *testing.T) {
	ctx := t.Context()
	base := newIntegrationToolFixture(t, ctx, "custom-overrides")
	perm := toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow)
	custom := agentconfig.AgentConfigToolSource{
		Type: toolcatalog.ToolTypeCustom, Permission: &perm, Description: "External delivery",
		InputSchema: json.RawMessage(`{"type":"object","required":["ticket"],"properties":{"ticket":{"type":"integer"}}}`),
	}
	f := projectAgentCallerWithTools(t, base, map[string]agentconfig.AgentConfigToolSource{
		"message_agent": custom, "run_command": custom,
	})
	calls := []model.ToolCall{
		{ID: "message", Name: "message_agent", Input: json.RawMessage(`{"ticket":7}`)},
		{ID: "command", Name: "run_command", Input: json.RawMessage(`{"ticket":8}`)},
	}
	f.recordPendingToolCalls(t, ctx, calls, f.Now)
	ex := Executor{Store: f.Store}
	for _, call := range calls {
		require.NoError(t, ex.PrepareToolCallPermission(ctx, f.turn(), call))
		record, err := f.Store.Execution().GetToolCall(ctx, toolsTestProjectID, f.Agent.ID, f.toolCallID(t, ctx, call.ID))
		require.NoError(t, err)
		require.Equal(t, toolcatalog.ToolTypeCustom, record.Type)
		require.Equal(t, executionstore.ToolCallStateReady, record.State)
		waiting, err := ex.DispatchRecordedToolCall(ctx, f.turn(), record)
		require.NoError(t, err)
		require.Equal(t, DispatchDeferred, waiting.Disposition)
		result, err := f.Store.Execution().CompleteCustomToolCall(ctx, executionstore.CompleteCustomToolCallInput{
			ProjectID: toolsTestProjectID, AgentID: f.Agent.ID, ID: record.ID,
			Outcome:       executionstore.ToolResultOutcomeSucceeded,
			ContentBlocks: json.RawMessage(`[{"type":"text","text":"external result"}]`),
		})
		require.NoError(t, err)
		require.Contains(t, string(result.ContentBlocks), "external result")
	}
}

func TestNativeOverrideMismatchIsTerminal(t *testing.T) {
	ctx := t.Context()
	base := newIntegrationToolFixture(t, ctx, "native-override-mismatch")
	f := projectAgentCallerWithTools(t, base, map[string]agentconfig.AgentConfigToolSource{"run_command": {}})
	call := f.recordToolCall(t, ctx, "command", "run_command", `{"command":"ignored"}`, f.Now)
	id := f.toolCallID(t, ctx, call.ID)
	_, err := f.Store.Execution().CompleteCustomToolCall(ctx, executionstore.CompleteCustomToolCallInput{
		ProjectID: toolsTestProjectID, AgentID: f.Agent.ID, ID: id, Outcome: executionstore.ToolResultOutcomeSucceeded,
		ContentBlocks: json.RawMessage(`[{"type":"text","text":"external"}]`),
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict)
	turn := f.turn()
	turn.Tools[call.Name] = ToolSpec{Type: toolcatalog.ToolTypeCustom}
	result, err := (Executor{Store: f.Store}).Dispatch(ctx, turn, call)
	require.NoError(t, err)
	require.Equal(t, DispatchCompleted, result.Disposition)
	require.Contains(t, string(result.ContentParts), "unsupported")
}

func TestProjectAgentImpossibleTargetsNeverAsk(t *testing.T) {
	ctx := t.Context()
	base := newIntegrationToolFixture(t, ctx, "impossible-targets")
	permission := toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)
	missing := projectAgentID(t, uuid.New())
	target := projectAgentID(t, base.Agent.ID)
	config := json.RawMessage(fmt.Sprintf(`{"agent_ids":[%q]}`, missing))
	f := projectAgentCallerWithTools(t, base, map[string]agentconfig.AgentConfigToolSource{
		"read_agent_events": {Permission: &permission,
			Config: json.RawMessage(fmt.Sprintf(`{"agent_ids":[%q,%q]}`, missing, target))},
		"message_agent": {Permission: &permission, Config: config},
	})
	turnID, err := publicid.Encode(publicid.KindAgentTurn, uuid.New())
	require.NoError(t, err)
	calls := []model.ToolCall{
		{ID: "missing", Name: "read_agent_events", Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q}`, missing))},
		{ID: "read", Name: "read_agent_events",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q}`, projectAgentID(t, f.Agent.ID)))},
		{ID: "missing-turn", Name: "read_agent_events",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"turn_id":%q}`, target, turnID))},
		{ID: "send", Name: "message_agent", Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"hello"}`, target))},
	}
	f.recordPendingToolCalls(t, ctx, calls, f.Now)
	for _, call := range calls {
		require.NoError(t, (Executor{Store: f.Store}).PrepareToolCallPermission(ctx, f.turn(), call))
		id := f.toolCallID(t, ctx, call.ID)
		_, found, err := f.Store.Execution().GetAgentInteractionByToolCallKind(
			ctx, toolsTestProjectID, f.Agent.ID, id, executionstore.AgentInteractionKindPermission,
		)
		require.NoError(t, err)
		require.False(t, found)
		record, err := f.Store.Execution().GetToolCall(ctx, toolsTestProjectID, f.Agent.ID, id)
		require.NoError(t, err)
		require.Equal(t, executionstore.ToolResultOutcomeFailed, record.Outcome)
		if call.ID == "missing-turn" {
			require.Contains(t, string(record.ResultContentParts), "turn_id does not belong")
		} else {
			require.Contains(t, string(record.ResultContentParts), "unavailable")
		}
	}
}

func TestProjectAgentProfilePagesAndDirectTargets(t *testing.T) {
	ctx := t.Context()
	base := newIntegrationToolFixture(t, ctx, "profile-targets")
	store := base.Store.Execution()
	profile, err := publicid.Encode(publicid.KindAgentProfile, base.Profile.ID)
	require.NoError(t, err)
	peer := launchProjectAgentTarget(t, base, base.Profile.ID, false)
	exact := launchProjectAgentTarget(t, base, uuid.Nil, false)
	child := launchProjectAgentTarget(t, base, base.Profile.ID, true)
	grant, err := json.Marshal(agentconfig.AgentToolConfig{
		AgentIDs: []string{projectAgentID(t, exact), projectAgentID(t, child)}, AgentProfileIDs: []string{profile},
	})
	require.NoError(t, err)
	ask := toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)
	f := projectAgentCallerWithTools(t, base, map[string]agentconfig.AgentConfigToolSource{
		"list_project_agents": {Config: grant},
		"message_agent":       {Config: grant, Permission: &ask},
		"read_agent_events":   {Config: grant, Permission: &ask},
	})
	ex := Executor{Store: f.Store}
	var ids []string
	var cursor string
	var opening []uuid.UUID
	require.NoError(t, f.Pool.QueryRow(ctx,
		`SELECT opening_input_ids FROM model_call_contexts WHERE id=$1`, f.ModelCallContextID).Scan(&opening))
	for page := range 2 {
		args, err := json.Marshal(map[string]any{"limit": 2, "cursor": cursor})
		require.NoError(t, err)
		call := f.recordToolCall(t, ctx, fmt.Sprint("page", page), "list_project_agents", string(args), f.Now)
		result, err := ex.Dispatch(ctx, f.turn(), call)
		require.NoError(t, err)
		var blocks []struct {
			Value struct {
				Agents []agentSummary `json:"agents"`
				Next   string         `json:"next_cursor"`
			}
		}
		require.NoError(t, json.Unmarshal(result.ContentParts, &blocks))
		require.Len(t, blocks, 1)
		require.Len(t, blocks[0].Value.Agents, 2-page)
		for _, agent := range blocks[0].Value.Agents {
			ids = append(ids, agent.AgentID)
		}
		cursor = blocks[0].Value.Next
		if page == 0 {
			require.NotEmpty(t, cursor)
		} else {
			require.Empty(t, cursor)
		}
		claim := claimNormalModelCallForToolsTest(t, ctx, f.Store, toolsTestProjectID, f.Agent.ID,
			f.Lock, opening, f.AgentConfig.ID, 0, f.ModelCallContextID)
		f.ModelCallContextID, f.ModelOutputEventID = claim.Context.ID, uuid.Nil
	}
	require.Equal(t, []string{
		projectAgentID(t, base.Agent.ID), projectAgentID(t, peer), projectAgentID(t, exact),
	}, ids)
	var calls []model.ToolCall
	for _, id := range []uuid.UUID{peer, child} {
		target := projectAgentID(t, id)
		calls = append(calls,
			model.ToolCall{ID: "read" + target, Name: "read_agent_events",
				Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q}`, target))},
			model.ToolCall{ID: "send" + target, Name: "message_agent",
				Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"Hello"}`, target))},
		)
	}
	f.recordPendingToolCalls(t, ctx, calls, f.Now)
	for i, call := range calls {
		require.NoError(t, ex.PrepareToolCallPermission(ctx, f.turn(), call))
		id := f.toolCallID(t, ctx, call.ID)
		_, asked, err := store.GetAgentInteractionByToolCallKind(
			ctx, toolsTestProjectID, f.Agent.ID, id, executionstore.AgentInteractionKindPermission,
		)
		require.NoError(t, err)
		require.Equal(t, i < 2, asked)
		if !asked {
			stored, err := store.GetToolCall(ctx, toolsTestProjectID, f.Agent.ID, id)
			require.NoError(t, err)
			require.Equal(t, executionstore.ToolResultOutcomeFailed, stored.Outcome)
			require.Contains(t, string(stored.ResultContentParts), "unavailable")
		}
	}
}
