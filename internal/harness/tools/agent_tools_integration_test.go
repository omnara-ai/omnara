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
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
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

func agentCaller(
	t *testing.T, base integrationToolFixture, access agentconfig.AgentAccess[string], names ...string,
) integrationToolFixture {
	t.Helper()
	tools := map[string]agentconfig.AgentConfigToolSource{}
	for _, name := range names {
		tools[name] = agentconfig.AgentConfigToolSource{}
	}
	return agentCallerWithTools(t, base, access, tools)
}

func agentCallerWithTools(
	t *testing.T, base integrationToolFixture, access agentconfig.AgentAccess[string],
	tools map[string]agentconfig.AgentConfigToolSource,
) integrationToolFixture {
	t.Helper()
	ctx := t.Context()
	source, err := agentconfig.ParseSource(
		agentconfig.SourceFormat(base.AgentConfig.SourceFormat), []byte(base.AgentConfig.Source),
	)
	require.NoError(t, err)
	source.Tools, source.Agents = tools, &access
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
			InputSchema: tool.InputSchema}
	}
	return caller
}

func TestProjectAgentMessageApprovalRechecksAccess(t *testing.T) {
	for _, change := range []string{
		"unchanged", "profile", "removed", "restored", "custom", "revoked", "permission", "disabled", "archived",
	} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			base := newIntegrationToolFixture(t, ctx, "project-agent-approval")
			targetID := projectAgentID(t, base.Agent.ID)
			permission := toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)
			f := agentCallerWithTools(
				t, base, agentconfig.AgentAccess[string]{AgentIDs: []string{targetID}},
				map[string]agentconfig.AgentConfigToolSource{"send_agent_message": {Permission: &permission}},
			)
			call := f.recordPendingToolCall(t, ctx, "send", "send_agent_message",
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
				source.Agents = &agentconfig.AgentAccess[string]{AgentProfileIDs: []string{profile}}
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
				source.Agents = nil
			case "archived":
				_, _, err := f.Store.Execution().ArchiveAgent(
					ctx, toolsTestProjectID, base.Agent.ID, toolsTestUserPrincipal(f.User.ID),
				)
				require.NoError(t, err)
			case "permission":
				permission := toolpermission.DefaultSelection(toolpermission.ModeAlwaysDeny)
				entry.Permission = &permission
				source.Tools[call.Name] = entry
			case "disabled":
				entry.Enabled = new(false)
				source.Tools[call.Name] = entry
			}
			if change != "archived" {
				changeIntegrationToolConfig(t, ctx, f, source)
			}
			_, err = executor.Dispatch(ctx, f.turn(), call)
			require.NoError(t, err)
			record, err := f.Store.Execution().GetToolCall(ctx, toolsTestProjectID, f.Agent.ID, f.toolCallID(t, ctx, call.ID))
			require.NoError(t, err)
			var count int
			require.NoError(t,
				f.Pool.QueryRow(ctx, `SELECT count(*) FROM agent_inputs WHERE source_link_kind='message_from'`).Scan(&count),
			)
			if change == "unchanged" || change == "restored" || change == "profile" {
				require.Equal(t, executionstore.ToolResultOutcomeSucceeded, record.Outcome)
				require.Equal(t, 1, count)
			} else {
				require.Equal(t, executionstore.ToolResultOutcomeFailed, record.Outcome)
				require.Zero(t, count)
				if change == "archived" {
					require.Contains(t, string(record.ResultContentParts), "agent is archived")
				}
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
	f := agentCaller(
		t, base, agentconfig.AgentAccess[string]{AllProjectAgents: true},
		"list_agents", "read_agent", "send_agent_message", "stop_agent",
	)
	archived := launchProjectAgentTarget(t, base, base.Profile.ID, false)
	_, _, err = f.Store.Execution().ArchiveAgent(ctx, toolsTestProjectID, archived, toolsTestUserPrincipal(base.User.ID))
	require.NoError(t, err)
	ownChild := projectAgentID(t, launchProjectAgentTarget(t, f, base.Profile.ID, true))
	callerID := projectAgentID(t, f.Agent.ID)
	var callerTurnID uuid.UUID
	require.NoError(t,
		f.Pool.QueryRow(ctx, `SELECT id FROM agent_turns WHERE agent_id=$1`, f.Agent.ID).Scan(&callerTurnID),
	)
	turnID, err := publicid.Encode(publicid.KindAgentTurn, callerTurnID)
	require.NoError(t, err)
	calls := []model.ToolCall{
		{ID: "list", Name: "list_agents", Input: json.RawMessage(`{}`)},
		{ID: "list_subagent", Name: "list_agents", Input: json.RawMessage(`{"relation":"subagent","limit":1}`)},
		{ID: "list_peer", Name: "list_agents", Input: json.RawMessage(`{"relation":"peer","limit":1}`)},
		{ID: "read_archived", Name: "read_agent",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q}`, projectAgentID(t, archived)))},
		{ID: "stop_peer", Name: "stop_agent", Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q}`, targetID))},
		{ID: "read", Name: "read_agent", Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q}`, targetID))},
		{ID: "send", Name: "send_agent_message",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"Please check the build."}`, targetID))},
		{ID: "child_send", Name: "send_agent_message",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"Denied"}`, childID))},
		{ID: "child_read", Name: "read_agent", Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q}`, childID))},
		{ID: "foreign", Name: "send_agent_message",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"Denied"}`, foreignID))},
		{ID: "self", Name: "send_agent_message",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"Denied"}`, callerID))},
		{ID: "unlisted", Name: "read_agent", Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q}`, foreignID))},
		{ID: "wrong_turn", Name: "read_agent",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"turn_id":%q}`, targetID, turnID))},
	}
	f.recordToolCalls(t, ctx, calls, f.Now)
	executor := Executor{Store: f.Store}
	for _, call := range calls {
		result, err := executor.Dispatch(ctx, f.turn(), call)
		require.NoError(t, err, call.ID)
		require.Equal(t, DispatchCompleted, result.Disposition, call.ID)
		switch call.ID {
		case "list", "list_subagent", "list_peer":
			var page struct {
				Agents []agentSummary
				Next   string `json:"next_cursor"`
			}
			require.NoError(t, json.Unmarshal(firstStructuredValue(t, result.ContentParts), &page))
			require.Empty(t, page.Next)
			relations := map[string]string{}
			for _, agent := range page.Agents {
				relations[agent.AgentID] = agent.Relation
				if agent.Relation == "subagent" {
					require.Equal(t, "child", agent.Key)
				}
			}
			expected := map[string]string{}
			if call.ID != "list_subagent" {
				expected[targetID] = "peer"
			}
			if call.ID != "list_peer" {
				expected[ownChild] = "subagent"
			}
			require.Equal(t, expected, relations)
		case "read_archived":
			var timeline struct{ Agent agentSummary }
			require.NoError(t, json.Unmarshal(firstStructuredValue(t, result.ContentParts), &timeline))
			require.Equal(t, "archived", timeline.Agent.State)
		case "read":
			var timeline struct{ Agent agentSummary }
			require.NoError(t, json.Unmarshal(firstStructuredValue(t, result.ContentParts), &timeline))
			require.Equal(t, "peer", timeline.Agent.Relation)
			require.Contains(t, string(result.ContentParts), "send an integration reply")
		case "send":
			requireMatchesOutputSchema(t, builtInOutputSchema(t, call.Name), firstStructuredValue(t, result.ContentParts))
			require.Equal(t, "peer", toolResultMapFromTestParts(t, result.ContentParts)["relation"])
			require.Equal(t, true, toolResultMapFromTestParts(t, result.ContentParts)["delivered"])
			require.Contains(t, toolResultMapFromTestParts(t, result.ContentParts)["message"], "explicitly messages you")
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
		f.Pool.QueryRow(ctx, `SELECT count(*) FROM agent_inputs WHERE source_link_kind='message_from'`).Scan(&count),
	)
	require.Equal(t, 1, count)
	require.NoError(t, f.Pool.QueryRow(ctx, `SELECT input.delivery_mode, actor.provider_user_id, block.text_content,
input.source_link_kind, input.source_tool_call_id
FROM agent_inputs input JOIN actors actor ON actor.id=input.actor_id
JOIN content_blocks block ON block.owner_agent_input_id=input.id
WHERE input.agent_id=$1 AND input.source_link_kind='message_from'`, base.Agent.ID).
		Scan(&mode, &actor, &text, &sourceLinkKind, &sourceToolCallID))
	require.Equal(t, "steering", mode)
	require.Equal(t, callerID, actor)
	require.Equal(t, "message_from", sourceLinkKind)
	require.Equal(t, f.toolCallID(t, ctx, "send"), sourceToolCallID)
	require.Contains(t, text, f.Agent.Name)
	require.Contains(t, text, callerID)
	require.Contains(t, text, "Your final response is not forwarded")
	require.Contains(t, text, "send_agent_message with their agent_id if you have access")
	require.Contains(t, text, "Please check the build.")
	interaction, found, err := f.Store.Execution().GetAgentInteractionByToolCallKind(ctx, toolsTestProjectID,
		base.Agent.ID, base.toolCallID(t, ctx, "question"), executionstore.AgentInteractionKindQuestion)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, executionstore.AgentInteractionStateCanceled, interaction.State)
}

func TestSubagentToolsOnlyReachDirectChildren(t *testing.T) {
	ctx := t.Context()
	peer := newIntegrationToolFixture(t, ctx, "subagent-scope")
	ask := toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)
	parent := agentCallerWithTools(t, peer, agentconfig.AgentAccess[string]{AllProjectAgents: true},
		map[string]agentconfig.AgentConfigToolSource{"send_agent_message": {Permission: &ask}})

	// Use the parent's config directly to exercise the caller rule even when the stored config grants peers.
	launch, err := parent.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID: toolsTestProjectID, AgentConfigID: parent.AgentConfig.ID,
		LaunchedBy: toolsTestUserPrincipal(parent.User.ID), Message: "Coordinate your child.",
		Subagent: &executionstore.SubagentLaunch{ParentAgentID: parent.Agent.ID, Key: "reporter", MaxDepth: 4},
	})
	require.NoError(t, err)
	caller := claimProjectAgentCaller(t, parent, launch.Agent, parent.AgentConfig)
	childID := projectAgentID(t, launchProjectAgentTarget(t, caller, peer.Profile.ID, true))
	read := func(id string) json.RawMessage { return json.RawMessage(fmt.Sprintf(`{"agent_id":%q}`, id)) }
	send := func(id string) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"Hello"}`, id))
	}
	calls := []model.ToolCall{
		{ID: "list", Name: "list_agents", Input: json.RawMessage(`{}`)},
		{ID: "peers", Name: "list_agents", Input: json.RawMessage(`{"relation":"peer"}`)},
		{ID: "read_peer", Name: "read_agent", Input: read(projectAgentID(t, peer.Agent.ID))},
		{ID: "send_parent", Name: "send_agent_message", Input: send(projectAgentID(t, parent.Agent.ID))},
		{ID: "read_child", Name: "read_agent", Input: read(childID)},
		{ID: "send_child", Name: "send_agent_message", Input: send(childID)},
	}
	caller.recordPendingToolCalls(t, ctx, calls, caller.Now)
	executor, turn := Executor{Store: caller.Store}, caller.turn()
	for _, call := range calls {
		require.NoError(t, executor.PrepareToolCallPermission(ctx, turn, call))
		if call.Name == "send_agent_message" {
			interaction, found, err := caller.Store.Execution().GetAgentInteractionByToolCallKind(ctx, toolsTestProjectID,
				caller.Agent.ID, caller.toolCallID(t, ctx, call.ID), executionstore.AgentInteractionKindPermission)
			require.NoError(t, err)
			require.Equal(t, call.ID == "send_child", found)
			if found {
				approveToolPermissionForTest(t, ctx, caller.Store.Execution(), interaction, caller.User.ID)
				require.NoError(t, executor.PrepareToolCallPermission(ctx, turn, call))
			}
		}
		result, err := executor.Dispatch(ctx, turn, call)
		require.NoError(t, err, call.ID)
		switch call.ID {
		case "list":
			var page struct{ Agents []agentSummary }
			require.NoError(t, json.Unmarshal(firstStructuredValue(t, result.ContentParts), &page))
			require.Len(t, page.Agents, 1)
			require.Equal(t, childID, page.Agents[0].AgentID)
		case "peers":
			require.JSONEq(t, `{"agents":[]}`, string(firstStructuredValue(t, result.ContentParts)))
		case "read_peer", "send_parent":
			require.Contains(t, string(result.ContentParts), "agent is unavailable")
		case "read_child":
			var timeline struct{ Agent agentSummary }
			require.NoError(t, json.Unmarshal(firstStructuredValue(t, result.ContentParts), &timeline))
			require.Equal(t, childID, timeline.Agent.AgentID)
		case "send_child":
			require.Equal(t, true, toolResultMapFromTestParts(t, result.ContentParts)["delivered"])
		}
	}
}

func TestProjectAgentMessageWithNULFailsBeforeApprovalOrDelivery(t *testing.T) {
	ctx := t.Context()
	base := newIntegrationToolFixture(t, ctx, "project-agent-invalid-message")
	target := projectAgentID(t, base.Agent.ID)
	permission := toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)
	f := agentCallerWithTools(
		t, base, agentconfig.AgentAccess[string]{AgentIDs: []string{target}},
		map[string]agentconfig.AgentConfigToolSource{"send_agent_message": {Permission: &permission}},
	)
	part := model.NewToolCallPart("send", "send_agent_message", json.RawMessage(fmt.Sprintf(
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
	_, records, err := storagetest.RecordToolCallSourceAndCompleteContext(ctx, store, input)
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
		SELECT 1 FROM agent_inputs WHERE agent_id=$1 AND source_link_kind='message_from')`, base.Agent.ID).Scan(&delivered)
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
	f := agentCaller(t, base, agentconfig.AgentAccess[string]{AgentIDs: []string{targetID}}, "send_agent_message")
	args := fmt.Sprintf(`{"agent_id":%q,"message":"Hello"}`, targetID)
	call := f.recordToolCall(t, ctx, "send", "send_agent_message", args, f.Now)
	callID := f.toolCallID(t, ctx, call.ID)
	injected := errors.New("sender completion failed")
	var attemptedTarget uuid.UUID
	command := executionstore.SendAgentMessageForToolCall(
		executionstore.SendAgentMessageInput{TargetAgentID: target.ID, Message: "Hello"},
		func(target executionstore.AgentRecord) (executionstore.ToolCallCompletionInput, error) {
			attemptedTarget = target.ID
			return executionstore.ToolCallCompletionInput{}, injected
		})
	_, err = store.IntegrationExecuteToolCallOnce(ctx, executionstore.ExecuteToolCallInput{
		ProjectID: toolsTestProjectID, AgentID: f.Agent.ID, ToolCallID: callID, RuntimeLockID: f.Lock.ID,
	}, command)
	require.ErrorIs(t, err, injected)
	require.Equal(t, target.ID, attemptedTarget)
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
	staleProposal := record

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
	require.Equal(t, "tool_call:"+callID.String(), admitted.Inputs[0].InputIdempotencyKey)
	senderInputs := func() int {
		t.Helper()
		var count int
		require.NoError(t, f.Pool.QueryRow(ctx,
			`SELECT count(*) FROM agent_inputs WHERE agent_id=$1`, f.Agent.ID).Scan(&count))
		return count
	}
	beforeReply := senderInputs()
	modelCall := claimNormalModelCallForToolsTest(t, ctx, f.Store, toolsTestProjectID, target.ID, claim.RuntimeLock,
		[]uuid.UUID{admitted.Inputs[0].ID}, target.CurrentConfigID, admitted.Events[0].Sequence, uuid.Nil)
	response, err := model.NewResponseEnvelopeForStorage("gpt-test", modelprotocol.APIFormatOpenAIResponses,
		modelprotocol.APIVariantDefault, model.Response{ID: "peer-final", StopReason: model.StopReasonEndTurn,
			Content: []model.ResponsePart{{Type: "text", Text: "Finished the peer task."}}})
	require.NoError(t, err)
	_, err = store.RecordModelOutputAndCompleteContext(ctx, executionstore.RecordModelOutputAndCompleteContextInput{
		ProjectID: toolsTestProjectID, AgentID: target.ID, ModelCallContextID: modelCall.Context.ID,
		RuntimeLockID: claim.RuntimeLock.ID, ProviderResponse: response,
	})
	require.NoError(t, err)
	require.Equal(t, beforeReply, senderInputs())

	source, err := agentconfig.ParseSource(
		agentconfig.SourceFormat(f.AgentConfig.SourceFormat), []byte(f.AgentConfig.Source),
	)
	require.NoError(t, err)
	source.Agents = nil
	changeIntegrationToolConfig(t, ctx, f, source)
	_, _, err = store.ArchiveAgent(ctx, toolsTestProjectID, target.ID, toolsTestUserPrincipal(f.User.ID))
	require.NoError(t, err)
	replay, err := executor.Dispatch(ctx, f.turn(), call)
	require.NoError(t, err)
	require.Equal(t, DispatchCompleted, replay.Disposition)
	require.JSONEq(t, string(record.ResultContentParts), string(replay.ContentParts))
	replay, err = executor.DispatchRecordedToolCall(ctx, f.turn(), staleProposal)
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
	f := agentCaller(t, base, agentconfig.AgentAccess[string]{AgentIDs: []string{targetID}}, "send_agent_message")
	calls := []model.ToolCall{
		{ID: "first", Name: "send_agent_message",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"First"}`, targetID))},
		{ID: "second", Name: "send_agent_message",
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
		f.Pool.QueryRow(ctx, `SELECT count(*) FROM agent_inputs WHERE source_link_kind='message_from'`).Scan(&count),
	)
	require.Equal(t, 2, count)
}

func TestAgentToolsEnforceOriginalAndCurrentScope(t *testing.T) {
	ctx := t.Context()
	base := newIntegrationToolFixture(t, ctx, "project-agent-revoke")
	targetID := projectAgentID(t, base.Agent.ID)
	peerID := projectAgentID(t, launchProjectAgentTarget(t, base, base.Profile.ID, false))
	originalOnly := projectAgentID(t, launchProjectAgentTarget(t, base, uuid.Nil, false))
	profile, err := publicid.Encode(publicid.KindAgentProfile, base.Profile.ID)
	require.NoError(t, err)
	f := agentCaller(
		t, base, agentconfig.AgentAccess[string]{AgentIDs: []string{originalOnly, peerID}},
		"list_agents", "read_agent", "send_agent_message",
	)
	calls := []model.ToolCall{
		{ID: "list", Name: "list_agents", Input: json.RawMessage(`{}`)},
		{ID: "send", Name: "send_agent_message",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"Must not arrive"}`, targetID))},
		{ID: "read", Name: "read_agent", Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q}`, peerID))},
	}
	f.recordToolCalls(t, ctx, calls, f.Now)
	source, err := agentconfig.ParseSource(
		agentconfig.SourceFormat(f.AgentConfig.SourceFormat), []byte(f.AgentConfig.Source),
	)
	require.NoError(t, err)
	source.Agents = &agentconfig.AgentAccess[string]{AgentProfileIDs: []string{profile}}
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
			require.Contains(t, string(result.ContentParts), peerID)
		}
	}
	var count int
	require.NoError(t,
		f.Pool.QueryRow(ctx, `SELECT count(*) FROM agent_inputs WHERE source_link_kind='message_from'`).Scan(&count),
	)
	require.Zero(t, count)
}

func TestProjectAgentGrantIntersectionIncludesExactMatch(t *testing.T) {
	for _, change := range []string{"profile to ID", "all to ID", "ID to all"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			base := newIntegrationToolFixture(t, ctx, "profile-grants")
			profile, err := publicid.Encode(publicid.KindAgentProfile, base.Profile.ID)
			require.NoError(t, err)
			other := launchProjectAgentTarget(t, base, base.Profile.ID, false)
			target := projectAgentID(t, base.Agent.ID)
			exact := agentconfig.AgentAccess[string]{AgentIDs: []string{target}}
			all := agentconfig.AgentAccess[string]{AllProjectAgents: true}
			original := agentconfig.AgentAccess[string]{AgentProfileIDs: []string{profile}}
			current := exact
			switch change {
			case "all to ID":
				original = all
			case "ID to all":
				original, current = exact, all
			}
			f := agentCaller(t, base, original, "list_agents", "read_agent")
			calls := []model.ToolCall{
				{ID: "list", Name: "list_agents", Input: json.RawMessage(`{}`)},
				{ID: "read", Name: "read_agent", Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q}`, target))},
			}
			f.recordToolCalls(t, ctx, calls, f.Now)
			source, err := agentconfig.ParseSource(
				agentconfig.SourceFormat(f.AgentConfig.SourceFormat), []byte(f.AgentConfig.Source),
			)
			require.NoError(t, err)
			source.Agents = &current
			changeIntegrationToolConfig(t, ctx, f, source)
			ex := Executor{Store: f.Store}
			result, err := ex.Dispatch(ctx, f.turn(), calls[0])
			require.NoError(t, err)
			require.Contains(t, string(result.ContentParts), target)
			require.NotContains(t, string(result.ContentParts), projectAgentID(t, other))
			result, err = ex.Dispatch(ctx, f.turn(), calls[1])
			require.NoError(t, err)
			require.Contains(t, string(result.ContentParts), "send an integration reply")
		})
	}
}

func TestProjectAgentReadRechecksAccessBeforeCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, tool string
		handler    transactionalToolHandler
		revokeNext bool
	}{
		{"revoke listed agent", "list_agents", listAgents, false},
		{"revoke next agent", "list_agents", listAgents, true},
		{"revoke timeline agent", "read_agent", readAgent, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			base := newIntegrationToolFixture(t, ctx, "project-agent-read-race")
			firstID := projectAgentID(t, base.Agent.ID)
			nextID := projectAgentID(t, launchProjectAgentTarget(t, base, uuid.Nil, false))
			f := agentCaller(t, base, agentconfig.AgentAccess[string]{AgentIDs: []string{firstID, nextID}}, tc.tool)
			input := `{"limit":1}`
			if tc.tool == "read_agent" {
				input = fmt.Sprintf(`{"agent_id":%q}`, firstID)
			}
			call := f.recordToolCall(t, ctx, "read", tc.tool, input, f.Now)
			source, err := agentconfig.ParseSource(
				agentconfig.SourceFormat(f.AgentConfig.SourceFormat), []byte(f.AgentConfig.Source),
			)
			require.NoError(t, err)
			source.Agents.AgentIDs = []string{nextID}
			if tc.revokeNext {
				source.Agents.AgentIDs = []string{firstID}
			}
			result, err := f.Store.Execution().ExecuteToolCall(ctx, executionstore.ExecuteToolCallInput{
				ProjectID: toolsTestProjectID, AgentID: f.Agent.ID,
				ToolCallID: f.toolCallID(t, ctx, call.ID), RuntimeLockID: f.Lock.ID,
			}, func(reader *executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
				phase, err := tc.handler(ctx, transactionalToolContext{Reader: reader, Turn: f.turn(), Call: call})
				require.NoError(t, err)
				command := testutil.RequireType[executeCommandTransaction](t, phase)
				changeIntegrationToolConfig(t, ctx, f, source)
				return command.command, nil
			})
			if tc.revokeNext {
				require.NoError(t, err)
				require.NotNil(t, result.Completed)
				var page struct {
					Agents []agentSummary
					Next   string `json:"next_cursor"`
				}
				require.NoError(t, json.Unmarshal(firstStructuredValue(t, result.Completed.ResultContentParts), &page))
				require.Len(t, page.Agents, 1)
				require.Equal(t, firstID, page.Agents[0].AgentID)
				require.NotEmpty(t, page.Next)
				return
			}
			require.ErrorIs(t, err, storeerr.ErrInvalidRequest)
			retry, err := (Executor{Store: f.Store}).Dispatch(ctx, f.turn(), call)
			require.NoError(t, err)
			require.NotContains(t, string(retry.ContentParts), firstID)
		})
	}
}

func TestProjectAgentMessageArchivedAndFull(t *testing.T) {
	for _, archived := range []bool{false, true} {
		t.Run(fmt.Sprint(archived), func(t *testing.T) {
			ctx := t.Context()
			base := newIntegrationToolFixture(t, ctx, "project-agent-unavailable")
			targetID := projectAgentID(t, base.Agent.ID)
			f := agentCaller(t, base, agentconfig.AgentAccess[string]{AgentIDs: []string{targetID}}, "send_agent_message")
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
			call := f.recordToolCall(t, ctx, "send", "send_agent_message",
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
	f := agentCallerWithTools(t, base, agentconfig.AgentAccess[string]{}, map[string]agentconfig.AgentConfigToolSource{
		"send_agent_message": custom, "run_command": custom,
	})
	calls := []model.ToolCall{
		{ID: "message", Name: "send_agent_message", Input: json.RawMessage(`{"ticket":7}`)},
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
			ProjectID: toolsTestProjectID, AgentID: f.Agent.ID, ID: record.ID, Caller: record.Caller,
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
	f := agentCaller(t, base, agentconfig.AgentAccess[string]{}, "run_command")
	call := f.recordToolCall(t, ctx, "command", "run_command", `{"command":"ignored"}`, f.Now)
	id := f.toolCallID(t, ctx, call.ID)
	_, err := f.Store.Execution().CompleteCustomToolCall(ctx, executionstore.CompleteCustomToolCallInput{
		ProjectID: toolsTestProjectID, AgentID: f.Agent.ID, ID: id, Caller: "model",
		Outcome:       executionstore.ToolResultOutcomeSucceeded,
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
	archived := launchProjectAgentTarget(t, base, uuid.Nil, false)
	_, _, err := base.Store.Execution().ArchiveAgent(
		ctx, toolsTestProjectID, archived, toolsTestUserPrincipal(base.User.ID),
	)
	require.NoError(t, err)
	archivedID := projectAgentID(t, archived)
	f := agentCallerWithTools(
		t, base, agentconfig.AgentAccess[string]{AgentIDs: []string{missing, target, archivedID}},
		map[string]agentconfig.AgentConfigToolSource{
			"read_agent": {Permission: &permission}, "send_agent_message": {Permission: &permission},
		})
	turnID, err := publicid.Encode(publicid.KindAgentTurn, uuid.New())
	require.NoError(t, err)
	calls := []model.ToolCall{
		{ID: "missing", Name: "read_agent", Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q}`, missing))},
		{ID: "read", Name: "read_agent",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q}`, projectAgentID(t, f.Agent.ID)))},
		{ID: "missing-turn", Name: "read_agent",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"turn_id":%q}`, target, turnID))},
		{ID: "send", Name: "send_agent_message",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"hello"}`, missing))},
		{ID: "send-archived", Name: "send_agent_message",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"hello"}`, archivedID))},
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
		switch call.ID {
		case "missing-turn":
			require.Contains(t, string(record.ResultContentParts), "turn_id does not belong")
		case "send-archived":
			require.Contains(t, string(record.ResultContentParts), "agent is archived")
		default:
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
	grant := agentconfig.AgentAccess[string]{
		AgentIDs:        []string{projectAgentID(t, base.Agent.ID), projectAgentID(t, exact), projectAgentID(t, child)},
		AgentProfileIDs: []string{profile},
	}
	ask := toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)
	f := agentCallerWithTools(
		t, base, grant, map[string]agentconfig.AgentConfigToolSource{
			"list_agents": {}, "send_agent_message": {Permission: &ask}, "read_agent": {Permission: &ask},
		},
	)
	ownChild := launchProjectAgentTarget(t, f, base.Profile.ID, true)
	ex := Executor{Store: f.Store}
	var ids []string
	var cursor string
	var opening []uuid.UUID
	require.NoError(t, f.Pool.QueryRow(ctx,
		`SELECT opening_input_ids FROM model_call_contexts WHERE id=$1`, f.ModelCallContextID).Scan(&opening))
	for page := range 2 {
		args, err := json.Marshal(map[string]any{"relation": "peer", "limit": 2, "cursor": cursor})
		require.NoError(t, err)
		call := f.recordToolCall(t, ctx, fmt.Sprint("page", page), "list_agents", string(args), f.Now)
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
			require.Equal(t, "peer", agent.Relation)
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
	wantApproval := make(map[string]bool)
	for _, id := range []uuid.UUID{peer, child, ownChild} {
		target := projectAgentID(t, id)
		wantApproval["read"+target] = id != child
		wantApproval["send"+target] = id != child
		calls = append(calls,
			model.ToolCall{ID: "read" + target, Name: "read_agent",
				Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q}`, target))},
			model.ToolCall{ID: "send" + target, Name: "send_agent_message",
				Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"Hello"}`, target))},
		)
	}
	f.recordPendingToolCalls(t, ctx, calls, f.Now)
	for _, call := range calls {
		require.NoError(t, ex.PrepareToolCallPermission(ctx, f.turn(), call))
		id := f.toolCallID(t, ctx, call.ID)
		_, asked, err := store.GetAgentInteractionByToolCallKind(
			ctx, toolsTestProjectID, f.Agent.ID, id, executionstore.AgentInteractionKindPermission,
		)
		require.NoError(t, err)
		require.Equal(t, wantApproval[call.ID], asked, call.ID)
		if !asked {
			stored, err := store.GetToolCall(ctx, toolsTestProjectID, f.Agent.ID, id)
			require.NoError(t, err)
			require.Equal(t, executionstore.ToolResultOutcomeFailed, stored.Outcome)
			require.Contains(t, string(stored.ResultContentParts), "unavailable")
		}
	}
}

func TestListAgentsCursorBelongsToCallerAndRelation(t *testing.T) {
	ctx := t.Context()
	base := newIntegrationToolFixture(t, ctx, "list-cursor")
	grant := agentconfig.AgentAccess[string]{AllProjectAgents: true}
	caller := agentCaller(t, base, grant, "list_agents")
	ask := toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)
	other := agentCallerWithTools(t, base, grant, map[string]agentconfig.AgentConfigToolSource{
		"list_agents": {Permission: &ask},
	})
	ex := Executor{Store: base.Store}
	first := caller.recordToolCall(t, ctx, "first", "list_agents", `{"limit":1}`, caller.Now)
	result, err := ex.Dispatch(ctx, caller.turn(), first)
	require.NoError(t, err)
	type listPage struct {
		Agents []agentSummary
		Next   string `json:"next_cursor"`
	}
	var page listPage
	require.NoError(t, json.Unmarshal(firstStructuredValue(t, result.ContentParts), &page))
	require.Len(t, page.Agents, 1)
	require.NotEmpty(t, page.Next)
	cursor := page.Next
	var opening []uuid.UUID
	require.NoError(t, caller.Pool.QueryRow(ctx,
		`SELECT opening_input_ids FROM model_call_contexts WHERE id=$1`, caller.ModelCallContextID).Scan(&opening))
	next := claimNormalModelCallForToolsTest(t, ctx, caller.Store, toolsTestProjectID, caller.Agent.ID,
		caller.Lock, opening, caller.AgentConfig.ID, 0, caller.ModelCallContextID)
	caller.ModelCallContextID, caller.ModelOutputEventID = next.Context.ID, uuid.Nil
	calls := []model.ToolCall{
		{ID: "changed-filter", Name: "list_agents",
			Input: json.RawMessage(fmt.Sprintf(`{"relation":"peer","cursor":%q}`, cursor))},
		{ID: "continue", Name: "list_agents",
			Input: json.RawMessage(fmt.Sprintf(`{"relation":"all","cursor":%q,"limit":10}`, cursor))},
	}
	caller.recordToolCalls(t, ctx, calls, caller.Now)
	result, err = ex.Dispatch(ctx, caller.turn(), calls[0])
	require.NoError(t, err)
	require.Equal(t, DispatchCompleted, result.Disposition)
	failed, err := ex.Store.Execution().GetToolCall(ctx, toolsTestProjectID, caller.Agent.ID,
		caller.toolCallID(t, ctx, calls[0].ID))
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolResultOutcomeFailed, failed.Outcome)
	require.Contains(t, string(failed.ResultContentParts), "cursor belongs to a different list")
	result, err = ex.Dispatch(ctx, caller.turn(), calls[1])
	require.NoError(t, err)
	var continued listPage
	require.NoError(t, json.Unmarshal(firstStructuredValue(t, result.ContentParts), &continued))
	require.Len(t, continued.Agents, 1)
	require.ElementsMatch(t, []string{projectAgentID(t, base.Agent.ID), projectAgentID(t, other.Agent.ID)},
		[]string{page.Agents[0].AgentID, continued.Agents[0].AgentID})
	require.Empty(t, continued.Next)

	foreign := other.recordPendingToolCall(t, ctx, "foreign", "list_agents", string(calls[1].Input), other.Now)
	require.NoError(t, ex.PrepareToolCallPermission(ctx, other.turn(), foreign))
	id := other.toolCallID(t, ctx, foreign.ID)
	failed, err = ex.Store.Execution().GetToolCall(ctx, toolsTestProjectID, other.Agent.ID, id)
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolResultOutcomeFailed, failed.Outcome)
	require.Contains(t, string(failed.ResultContentParts), "cursor belongs to a different list")
	_, asked, err := ex.Store.Execution().GetAgentInteractionByToolCallKind(
		ctx, toolsTestProjectID, other.Agent.ID, id, executionstore.AgentInteractionKindPermission)
	require.NoError(t, err)
	require.False(t, asked)
}
