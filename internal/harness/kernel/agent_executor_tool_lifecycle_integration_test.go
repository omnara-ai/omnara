//go:build integration

package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/omnara-ai/omnara/internal/webaccess"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/harness/tools"
	"github.com/omnara-ai/omnara/internal/interactionform"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/skillstore"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/stretchr/testify/require"
)

type requeueingToolWorkExecutor struct {
	tools.Executor
	requeueProviderCallID string
	dispatches            map[string]int
}

func TestAgentExecutorDefaultsSkillStoreForPromptAndExecution(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	skill, err := fixture.Store.Skills().CreateSkillRevision(ctx, skillstore.CreateSkillInput{
		OrgID:          kernelTestOrgID,
		OwnerKind:      skillstore.SkillOwnerProject,
		OwnerProjectID: kernelTestProjectID,
		Name:           "release-checklist",
		Description:    "Verify a release before shipping.",
		SkillMd:        "# Release checklist\nConfirm the default skill store is available.",
		ArchiveBytes:   []byte("release checklist archive"),
		Actor:          kernelTestUserPrincipal(kernelTestUserID),
	})
	require.NoError(t, err, "create skill")
	skillPublicID, err := publicid.Encode(publicid.KindSkill, skill.ID)
	require.NoError(t, err, "encode skill id")
	profile := fixture.createConfigAndProfileBookmark(
		t,
		ctx,
		"Kernel Skill Defaults",
		"kernel-skill-defaults",
		fmt.Sprintf(`instruction: Use attached skills.
model:
  provider_config: openai-prod
  name: kernel-skill-defaults
skills:
  - %s
`, skillPublicID),
	)
	launch, err := fixture.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      kernelTestProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     kernelTestUserPrincipal(kernelTestUserID),
		IdempotencyKey: "kernel-skill-defaults-launch",
	})
	require.NoError(t, err, "launch skill agent")
	modelClient := &sequenceKernelModel{
		providerModelSlug: "kernel-skill-defaults",
		responses: []model.Response{{
			ID:         "resp_skill_defaults",
			StopReason: model.StopReasonToolUse,
			Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{{
				ID:    "call_skill_defaults",
				Name:  toolcatalog.ToolNameSkill,
				Input: json.RawMessage(`{"name":"release-checklist"}`),
			}}),
		}},
	}
	input := fixture.admitContentInputTurn(t, ctx, launch.Agent.ID, kernelTestUserID, "check the release",
		fixture.Now.Add(time.Second))
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		Now:           func() time.Time { return fixture.Now.Add(2 * time.Second) },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, input), "execute skill-enabled model work")
	require.Equal(t, 1, modelClient.preparedCount(), "expected one skill-enabled model prepare")
	requireKernelToolNames(t, modelClient.prepared[0].ToolSpecs, toolcatalog.ToolNameStorageList,
		toolcatalog.ToolNameStorageRead, toolcatalog.ToolNameStorageSearch, toolcatalog.ToolNameSkill)
	scope := executeNextToolWork(t, ctx, fixture, executor, input)
	<-scope.Done()
	require.NoError(t, scope.Err(), "execute skill tool")
	completed, err := storagetest.ListCompletedToolCallsForTurn(ctx, fixture.Store, kernelTestProjectID,
		launch.Agent.ID, input.TurnID)
	require.NoError(t, err, "list completed skill calls")
	require.Len(t, completed, 1, "completed skill calls")
	require.Equal(t, "call_skill_defaults", completed[0].ProviderCallID, "completed skill calls")
	require.Equal(t, executionstore.ToolResultOutcomeSucceeded, completed[0].Outcome, "completed skill calls")
	require.Contains(t, string(completed[0].ResultContentParts), "Confirm the default skill store is available.",
		"completed skill calls")
}

func (e *requeueingToolWorkExecutor) DispatchRecordedToolCall(
	ctx context.Context, turn tools.Turn, record executionstore.ToolCallRecord,
) (tools.Result, error) {
	return e.Dispatch(ctx, turn, modelToolCallFromRecord(record))
}

func (e *requeueingToolWorkExecutor) Dispatch(
	ctx context.Context,
	turn tools.Turn,
	call model.ToolCall,
) (tools.Result, error) {
	e.dispatches[call.ID]++
	if call.ID != e.requeueProviderCallID || e.dispatches[call.ID] > 1 {
		return e.Executor.Dispatch(ctx, turn, call)
	}
	record, found, err := e.Store.Execution().GetToolCallByProviderCall(ctx, turn.ProjectID, turn.AgentID,
		turn.ModelCallContextID, call.ID)
	if err != nil {
		return tools.Result{}, err
	}
	if !found {
		return tools.Result{}, fmt.Errorf("tool call %q not found", call.ID)
	}
	if _, err := e.Store.Execution().ExecuteToolCall(
		ctx,
		executionstore.ExecuteToolCallInput{
			RootAgentID: turn.RootAgentID, Authorize: turn.AuthorizeOnDispatch, BatchOutputID: turn.BatchOutputID,
			ProjectID:     turn.ProjectID,
			AgentID:       turn.AgentID,
			ToolCallID:    record.ID,
			RuntimeLockID: turn.RuntimeLockID,
		},
		func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			return executionstore.StartToolCallAsync(), nil
		},
	); err != nil {
		return tools.Result{}, err
	}
	if err := e.Store.Execution().RequeueRuntimeToolCall(ctx, executionstore.RequeueRuntimeToolCallInput{
		ProjectID:     turn.ProjectID,
		AgentID:       turn.AgentID,
		ToolCallID:    record.ID,
		RuntimeLockID: turn.RuntimeLockID,
	}); err != nil {
		return tools.Result{}, err
	}
	return tools.Result{ToolCallID: call.ID, Name: call.Name, Disposition: tools.DispatchDeferred}, nil
}

func TestToolWorkDefersRequeuedAsyncCallToNextClaim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	agentID, userID := fixture.createAgent(t, ctx, "openai/kernel-test", fixture.Now, "list_processes")
	modelClient := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		responses: []model.Response{{
			ID:         "resp_requeued_tool_work",
			StopReason: model.StopReasonToolUse,
			Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{
				{
					ID:    "call_requeued_between_dispatch_and_reload",
					Name:  "list_processes",
					Input: json.RawMessage(`{}`),
				},
				{ID: "call_sibling_after_requeue", Name: "list_processes", Input: json.RawMessage(`{}`)},
			}),
		}},
	}
	input := fixture.admitContentInputTurn(t, ctx, agentID, userID, "exercise a preflight requeue",
		fixture.Now.Add(time.Second))
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		Now:           func() time.Time { return fixture.Now.Add(2 * time.Second) },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, input), "persist tool work")
	work := nextToolWorkExecution(t, ctx, fixture, input)
	coordinator := &requeueingToolWorkExecutor{
		Executor:              tools.Executor{Store: fixture.Store},
		requeueProviderCallID: "call_requeued_between_dispatch_and_reload",
		dispatches:            make(map[string]int),
	}
	require.NoError(t, executor.executeToolWork(ctx, work, coordinator), "execute tool work")
	require.Equal(t, 1, coordinator.dispatches["call_requeued_between_dispatch_and_reload"], "requeued tool dispatches")
	require.Equal(t, 1, coordinator.dispatches["call_sibling_after_requeue"], "sibling tool dispatches")
	var requeuedState, siblingState string
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT
  max(call.state) FILTER (
    WHERE call.provider_call_id = 'call_requeued_between_dispatch_and_reload'
  ),
  max(call.state) FILTER (
    WHERE call.provider_call_id = 'call_sibling_after_requeue'
  )
FROM tool_call_read_projection call
WHERE call.project_id = $1
  AND call.agent_id = $2
  AND call.model_output_id = $3
`, input.ProjectID, input.AgentID, work.ModelOutputID).Scan(&requeuedState, &siblingState), "load tool call states")
	require.Equal(t, "ready", requeuedState, "requeued tool state")
	require.Equal(t, "completed", siblingState, "sibling tool state")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, input.ProjectID, input.AgentID,
		work.RuntimeLockID), "release first tool-work claim")
	claim := claimNextAgentWorkForKernelTest(t, ctx, fixture, work.AgentID, executionstore.AgentWorkTool)
	if claim.ProjectID != work.ProjectID ||
		claim.AgentID != work.AgentID ||
		claim.Tool.TurnID != work.TurnID ||
		claim.Tool.ModelCallContextID != work.ModelCallContextID ||
		claim.Tool.ModelOutputID != work.ModelOutputID ||
		claim.Tool.SourceEventID != work.SourceEventID ||
		claim.RuntimeLock.ID == work.RuntimeLockID {
		t.Fatalf("next claim=%+v, want same tool frontier under a new runtime", claim)
	}
	nextWork := ToolWorkExecution{
		Prepared:           claim.Tool.Prepared,
		ProjectID:          claim.ProjectID,
		AgentID:            claim.AgentID,
		TurnID:             claim.Tool.TurnID,
		ModelCallContextID: claim.Tool.ModelCallContextID,
		ModelOutputID:      claim.Tool.ModelOutputID,
		SourceEventID:      claim.Tool.SourceEventID,
		RuntimeLockID:      claim.RuntimeLock.ID,
		Now:                work.Now.Add(2 * time.Second),
	}
	require.NoError(t, executor.executeToolWork(ctx, nextWork, coordinator), "execute next tool-work claim")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, nextWork.ProjectID, nextWork.AgentID,
		nextWork.RuntimeLockID), "release second tool-work claim")
	require.Equal(t, 2, coordinator.dispatches["call_requeued_between_dispatch_and_reload"],
		"requeued tool dispatches across claims")
	require.Equal(t, 1, coordinator.dispatches["call_sibling_after_requeue"], "sibling tool dispatches across claims")
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT call.state
FROM tool_call_read_projection call
WHERE call.project_id = $1
  AND call.agent_id = $2
  AND call.provider_call_id = 'call_requeued_between_dispatch_and_reload'
`, input.ProjectID, input.AgentID).Scan(&requeuedState), "load requeued tool after next claim")
	require.Equal(t, "completed", requeuedState, "requeued tool state after next claim")
}

func TestAgentExecutorStreamsTurnIDAndPreMintedToolCallIdentity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ label, name string }{
		{"unknown", "not_a_tool"}, {"empty", ""}, {"whitespace", " \t"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()

			name := tc.name
			ctx := context.Background()
			fixture := newKernelFixture(t, ctx)
			agentID, userID := fixture.createAgent(t, ctx, "openai/kernel-test", fixture.Now, "run_command")
			toolCall := model.ToolCall{ID: "call_streamed_tool", Name: name, Input: json.RawMessage(`{}`)}
			modelClient := &sequenceKernelModel{
				providerModelSlug: "kernel-test",
				streamEvents: []model.StreamEvent{
					{
						Kind:       model.StreamEventBlockStart,
						BlockIndex: 0,
						Block: &model.StreamBlock{
							Kind:       model.StreamBlockToolUse,
							ToolCallID: toolCall.ID,
							ToolName:   toolCall.Name,
						},
					},
					{Kind: model.StreamEventToolArgsDelta, BlockIndex: 0, Delta: `{}`},
					{Kind: model.StreamEventBlockStop, BlockIndex: 0},
				},
				responses: []model.Response{
					{
						ID:         "resp_streamed_tool",
						StopReason: model.StopReasonToolUse,
						Content:    []model.ResponsePart{model.NewToolCallPart(toolCall.ID, toolCall.Name, toolCall.Input)},
					},
					{
						ID:         "resp_streamed_final",
						Content:    []model.ResponsePart{{Type: "text", Text: "streamed tool continued"}},
						StopReason: model.StopReasonEndTurn,
					},
				},
			}
			turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "exercise streamed tool identity",
				fixture.Now.Add(time.Second))
			publisher := &capturingStreamPublisher{}
			executor := AgentExecutor{
				Store:           fixture.Store,
				ModelResolver:   liveTestModelResolver(fixture.Store, modelClient),
				ToolExecutor:    tools.Executor{Store: fixture.Store},
				StreamPublisher: publisher,
				Now:             func() time.Time { return fixture.Now.Add(2 * time.Second) },
			}
			require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute turn")

			wantTurnID, err := publicid.Encode(publicid.KindAgentTurn, turn.TurnID)
			require.NoError(t, err, "encode public turn id")
			envelopes := publisher.envelopes(t)
			require.NotEqual(t, 0, len(envelopes), "expected published stream delta envelopes")
			var framePublicToolCallID string
			for _, envelope := range envelopes {
				require.Equal(t, wantTurnID, envelope.TurnID, "envelope turn id")
				if envelope.Event.Block != nil && envelope.Event.Block.Kind == model.StreamBlockToolUse {
					framePublicToolCallID = envelope.Event.Block.ToolCallID
					wantName := name
					if strings.TrimSpace(wantName) == "" {
						wantName = model.UnparseableToolCallName
					}
					require.Equal(t, wantName, envelope.Event.Block.ToolName, "streamed tool name")
				}
			}
			require.NotEmpty(t, framePublicToolCallID, "no tool_use block_start frame published: %+v", envelopes)
			frameToolCallID, err := publicid.Decode(publicid.KindToolCall, framePublicToolCallID)
			require.NoError(t, err, "frame tool call id %q is not a public tool call id", framePublicToolCallID)
			var matched int
			require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM tool_call_read_projection
WHERE project_id = $1
  AND agent_id = $2
  AND provider_call_id = $3
  AND id = $4
`, kernelTestProjectID, agentID, toolCall.ID, frameToolCallID).Scan(&matched), "count pre-minted tool call rows")
			require.Equal(t, 1, matched, "tool_calls rows with pre-minted id %s", frameToolCallID)
			if strings.TrimSpace(name) == "" {
				call, err := fixture.Store.Execution().GetToolCall(ctx, kernelTestProjectID, agentID, frameToolCallID)
				if err != nil || call.State != executionstore.ToolCallStateCompleted ||
					call.Outcome != executionstore.ToolResultOutcomeFailed || call.Name != model.UnparseableToolCallName {
					t.Fatalf("nameless call=%+v err=%v, want paired failed placeholder", call, err)
				}
			}
		})
	}
}

func TestAgentExecutorCompletesInvalidToolCallsAndContinues(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		toolCall model.ToolCall
	}{
		{
			name:     "unsupported",
			toolCall: model.ToolCall{ID: "call_unsupported_tool", Name: "not_a_tool", Input: json.RawMessage(`{}`)},
		},
		{
			name:     "malformed",
			toolCall: model.ToolCall{ID: "call_malformed_tool", Name: "run_command", Input: json.RawMessage(`{}`)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			fixture := newKernelFixture(t, ctx)
			agentID, userID := fixture.createAgent(t, ctx, "openai/kernel-test", fixture.Now, "run_command")
			modelClient := &sequenceKernelModel{
				providerModelSlug: "kernel-test",
				responses: []model.Response{
					{
						ID:         "resp_" + tt.name + "_tool",
						StopReason: model.StopReasonToolUse,
						Content:    modeltest.ResponsePartsForToolCalls([]model.ToolCall{tt.toolCall}),
					},
					{
						ID:         "resp_" + tt.name + "_final",
						Content:    []model.ResponsePart{{Type: "text", Text: tt.name + " tool result continued"}},
						StopReason: model.StopReasonEndTurn,
					},
				},
			}
			turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "exercise "+tt.name+" tool call",
				fixture.Now.Add(time.Second))
			executor := AgentExecutor{
				Store:         fixture.Store,
				ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
				ToolExecutor:  tools.Executor{Store: fixture.Store},
				Now:           func() time.Time { return fixture.Now.Add(2 * time.Second) },
			}
			require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute turn")
			scope := executeNextToolWork(t, ctx, fixture, executor, turn)
			<-scope.Done()
			require.NoError(t, scope.Err(), "execute invalid tool work")
			executeNextModelWork(t, ctx, fixture, executor, turn)
			require.Equal(t, 2, modelClient.preparedCount(), "prepared")
			var resultEvents int
			require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM tool_call_read_projection call
JOIN tool_call_results result
  ON result.agent_id = call.agent_id
 AND result.tool_call_id = call.id
JOIN agent_events event
  ON event.agent_id = result.agent_id
 AND event.tool_call_result_id = result.id
JOIN content_blocks block
  ON block.agent_id = result.agent_id
 AND block.owner_tool_call_result_id = result.id
 AND block.block_kind = 'structured_data'
WHERE call.project_id = $1
	  AND call.agent_id = $2
	  AND call.provider_call_id = $3
	  AND call.state = 'completed'
	  AND result.outcome = 'failed'
	  AND coalesce(block.structured_data->>'error', '') <> ''
	  AND event.event_kind = 'tool_result'
`, kernelTestProjectID, agentID, tt.toolCall.ID).Scan(&resultEvents), "count invalid tool result events")
			require.Equal(t, 1, resultEvents, "invalid tool result events")
			var finalOutputs int
			require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM agent_events event
JOIN content_blocks block
  ON block.agent_id = event.agent_id
 AND block.owner_model_output_id = event.model_output_id
JOIN agents agent ON agent.id = event.agent_id
WHERE agent.project_id = $1
  AND event.agent_id = $2
  AND event.event_kind = 'model_output'
  AND block.block_kind = 'text'
  AND block.text_content = $3
`, kernelTestProjectID, agentID, tt.name+" tool result continued").Scan(&finalOutputs), "count final output")
			require.Equal(t, 1, finalOutputs, "final outputs")
		})
	}
}

func TestAgentExecutorUsesConfigChangedDuringInFlightModelCallForNextRound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	agentID, userID := fixture.createAgent(t, ctx, "openai/kernel-test", fixture.Now)
	configManager, err := storagetest.CreateVerifiedUser(ctx, fixture.Pool, storagetest.CreateVerifiedUserInput{
		Email:       "kernel-config-manager@example.com",
		DisplayName: "Kernel Config Manager",
	})
	require.NoError(t, err, "create config manager")
	_, err = fixture.Store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: kernelTestOrgID, UserID: configManager.ID, Role: "member"})
	require.NoError(t, err, "add config manager org membership")
	_, err = fixture.Store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID:     kernelTestOrgID,
		ProjectID: kernelTestProjectID,
		UserID:    configManager.ID,
		Role:      "developer",
	})
	require.NoError(t, err, "add config manager project membership")
	nextConfig := fixture.kernelAgentConfigInput(t, ctx, "Kernel Test", "kernel-test-next")
	currentConfig := fixture.currentAgentConfig(t, ctx, agentID)
	currentRevisionID := currentRevisionIDForKernelConfig(t, ctx, fixture.Store, currentConfig)
	nextRevisionID := currentRevisionIDForKernelConfiguredModelID(t, ctx, fixture.Store, nextConfig.ConfiguredModelID)
	var changeResult executionstore.ChangeAgentConfigResult
	var changeErr error
	changed := false
	firstModel := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		responses: []model.Response{
			{
				ID:         "resp_inflight_config_tool",
				StopReason: model.StopReasonToolUse,
				Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{{
					ID:    "call_inflight_config_unsupported",
					Name:  toolcatalog.MCPRuntimeToolName("missing", "not_a_tool"),
					Input: json.RawMessage(`{}`),
				}}),
			},
		},
		afterRespond: func(model.Response) {
			if changed {
				return
			}
			changed = true
			changeResult, changeErr = fixture.Store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
				CreateAgentConfigInput: nextConfig,
				AgentID:                agentID,
				ActorType:              identitystore.PrincipalTypeUser,
				ActorID:                configManager.ID,
				Reason:                 "user_update",
				IdempotencyKey:         "kernel-inflight-config-change",
			})
		},
	}
	secondModel := &sequenceKernelModel{
		providerModelSlug: "kernel-test-next",
		responses: []model.Response{
			{
				ID:         "resp_inflight_config_final",
				Content:    []model.ResponsePart{{Type: "text", Text: "continued with changed config"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "change config while first model call is in flight",
		fixture.Now.Add(time.Second))
	executor := AgentExecutor{
		Store: fixture.Store,
		ModelResolver: staticTestModelResolver{Clients: []model.ResolvedClient{
			{Client: firstModel, ConfiguredModelRevisionID: currentRevisionID.String()},
			{Client: secondModel, ConfiguredModelRevisionID: nextRevisionID.String()},
		}},
		ToolExecutor: tools.Executor{Store: fixture.Store},
		Now:          func() time.Time { return fixture.Now.Add(2 * time.Second) },
	}
	if err := executor.ExecuteModelWork(ctx, turn); err != nil {
		require.NoError(t, changeErr, "change config from in-flight hook")
		t.Fatalf("execute turn: %v", err)
	}
	scope := executeNextToolWork(t, ctx, fixture, executor, turn)
	<-scope.Done()
	require.NoError(t, scope.Err(), "execute unsupported tool work")
	var unsupportedToolType string
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT type
FROM tool_call_read_projection
WHERE project_id = $1
  AND agent_id = $2
  AND provider_call_id = 'call_inflight_config_unsupported'
`, kernelTestProjectID, agentID).Scan(&unsupportedToolType), "load unsupported mcp tool call")
	require.Equal(t, toolcatalog.ToolTypeMCP, unsupportedToolType, "unsupported mcp tool type")
	executeNextModelWork(t, ctx, fixture, executor, turn)
	require.NoError(t, changeErr, "change config from in-flight hook")
	require.True(t, changed, "model hook did not change the agent config")
	require.Equal(t, 1, firstModel.preparedCount(), "first model prepared count")
	require.Equal(t, 1, secondModel.preparedCount(), "second model prepared count")
	rows, err := fixture.Pool.Query(ctx, `
	SELECT context.input_event_sequence, provider_config.api_format, revision.provider_model_slug, context.agent_config_id
	FROM model_call_contexts context
	JOIN configured_model_revisions revision
	  ON revision.org_id = context.org_id
	 AND revision.id = context.configured_model_revision_id
	JOIN model_provider_configs provider_config
	  ON provider_config.org_id = revision.org_id
	 AND provider_config.id = revision.model_provider_config_id
	WHERE context.project_id = $1
  AND context.agent_id = $2
ORDER BY context.input_event_sequence, context.attempt_number
`, kernelTestProjectID, agentID)
	require.NoError(t, err, "query model contexts")
	defer rows.Close()
	type contextConfig struct {
		sequence          int64
		apiFormat         string
		providerModelSlug string
		configID          uuid.UUID
	}
	var contexts []contextConfig
	for rows.Next() {
		var row contextConfig
		require.NoError(t, rows.Scan(&row.sequence, &row.apiFormat, &row.providerModelSlug, &row.configID),
			"scan model context")
		contexts = append(contexts, row)
	}
	require.NoError(t, rows.Err(), "iterate model contexts")
	require.Len(t, contexts, 2, "model contexts")
	if contexts[0].sequence >= contexts[1].sequence || contexts[0].apiFormat != "openai-responses" ||
		contexts[0].providerModelSlug != "kernel-test" {
		t.Fatalf("first model context = %+v, want launch config provider model slug", contexts[0])
	}
	if contexts[1].apiFormat != "openai-responses" ||
		contexts[1].providerModelSlug != "kernel-test-next" {
		t.Fatalf("second model context = %+v, want changed config provider model slug", contexts[1])
	}
	if contexts[0].configID == changeResult.AgentConfig.ID {
		t.Fatalf("first model context used changed config: %+v change=%+v", contexts[0], changeResult)
	}
	if contexts[1].configID != changeResult.AgentConfig.ID {
		t.Fatalf("second model context config = %+v, want changed config %s", contexts[1], changeResult.AgentConfig.ID)
	}
	var finalOutputs int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM agent_events event
JOIN content_blocks block
  ON block.agent_id = event.agent_id
 AND block.owner_model_output_id = event.model_output_id
JOIN agents agent ON agent.id = event.agent_id
WHERE agent.project_id = $1
  AND event.agent_id = $2
  AND event.event_kind = 'model_output'
  AND block.block_kind = 'text'
  AND block.text_content = 'continued with changed config'
`, kernelTestProjectID, agentID).Scan(&finalOutputs), "count changed-config final output")
	require.Equal(t, 1, finalOutputs, "changed-config final outputs")
}

func (f kernelFixture) kernelAgentConfigInput(
	t *testing.T,
	ctx context.Context,
	name, configuredModelName string,
) executionstore.CreateAgentConfigInput {
	t.Helper()
	sourceYAML := "instruction: Help the user make progress.\nmodel:\n  provider_config: openai-prod\n  name: " +
		configuredModelName +
		"\n"
	compiled := f.compileAgentYAMLResolved(t, ctx, sourceYAML)
	return executionstore.CreateAgentConfigInput{
		ProjectID:               kernelTestProjectID,
		Source:                  sourceYAML,
		SourceFormat:            "yaml",
		ConfiguredModelID:       parseConfiguredModelID(t, compiled),
		CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
		EffectiveDefinitionHash: compiled.Hash,
	}
}

func TestAgentExecutorBlocksForCustomToolAndContinuesAfterResult(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	sourceYAML := `instruction: Use the custom tool when needed.
model:
  provider_config: openai-prod
  name: kernel-test
tools:
  run_command:
    permission:
      mode: always_allow
      parameters: {}
  lookup_customer:
    type: custom
    permission:
      mode: always_ask
      parameters: {}
    description: Look up a customer by email.
    input_schema:
      type: object
      properties:
        email:
          type: string
      required: [email]
  notify_sales:
    type: custom
    timeout_seconds: 30
    permission:
      mode: always_allow
      parameters: {}
    description: Notify sales about a customer lookup.
    input_schema:
      type: object
  announce:
    type: custom
    description: Show a notice.
    input_schema: {type: object}
    timeout_seconds: 0
  confirm:
    type: custom
    permission: {mode: always_ask}
    description: Show a notice after approval.
    input_schema: {type: object}
    timeout_seconds: 0
  await_reply:
    type: custom
    description: Wait briefly for a reply.
    input_schema: {type: object}
    timeout_seconds: 30
`
	compiled := fixture.compileAgentYAMLResolved(t, ctx, sourceYAML)
	config, err := fixture.Store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID:               kernelTestProjectID,
		Source:                  sourceYAML,
		SourceFormat:            "yaml",
		ConfiguredModelID:       parseConfiguredModelID(t, compiled),
		CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
		EffectiveDefinitionHash: compiled.Hash,
	})
	require.NoError(t, err, "create custom tool config")
	agent, err := fixture.Store.Execution().CreateAgentProfile(ctx, executionstore.CreateAgentProfileInput{
		ProjectID:       kernelTestProjectID,
		Name:            "Kernel Custom Tool Test",
		CurrentConfigID: config.ID,
		IdempotencyKey:  "kernel-custom-tool-agent",
	})
	require.NoError(t, err, "create custom tool agent")
	launch, err := fixture.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      kernelTestProjectID,
		ProfileID:      agent.ID,
		AgentConfigID:  agent.CurrentConfigID,
		LaunchedBy:     kernelTestUserPrincipal(kernelTestUserID),
		IdempotencyKey: "kernel-custom-tool-launch",
	})
	require.NoError(t, err, "launch agent")
	runtimeAgent := launch.Agent
	modelClient := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		responses: []model.Response{
			{
				ID:         "resp_custom_tool",
				StopReason: model.StopReasonToolUse,
				Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{
					{
						ID:    "call_lookup_customer",
						Name:  "lookup_customer",
						Input: json.RawMessage(`{"email":"ada@example.com"}`),
					},
					{ID: "call_notify_sales", Name: "notify_sales", Input: json.RawMessage(`{}`)},
					{ID: "call_run_command", Name: "run_command", Input: json.RawMessage(`{}`)},
					{ID: "call_announce", Name: "announce", Input: json.RawMessage(`{}`)},
					{ID: "call_confirm", Name: "confirm", Input: json.RawMessage(`{}`)},
					{ID: "call_reply", Name: "await_reply", Input: json.RawMessage(`{}`)},
				}),
			},
			{
				ID:         "resp_custom_tool_final",
				Content:    []model.ResponsePart{{Type: "text", Text: "customer lookup finished"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	turn := fixture.admitContentInputTurn(t, ctx, runtimeAgent.ID, kernelTestUserID, "look up Ada",
		fixture.Now.Add(time.Second))
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return fixture.Now.Add(2 * time.Second) },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "persist custom tool output")
	scope := executeNextToolWork(t, ctx, fixture, executor, turn)
	<-scope.Done()
	require.NoError(t, scope.Err(), "execute custom tool work")
	store := fixture.Store.Execution()
	customCall := func(name string, state executionstore.ToolCallState) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		var callName, callType, callState string
		require.NoError(t, fixture.Pool.QueryRow(ctx, `
			SELECT id, name, type, state FROM tool_call_read_projection
			WHERE project_id = $1 AND agent_id = $2 AND provider_call_id = $3
		`, kernelTestProjectID, runtimeAgent.ID, "call_"+name).Scan(&id, &callName, &callType, &callState))
		require.Equal(t, name, callName)
		require.Equal(t, toolcatalog.ToolTypeCustom, callType)
		require.Equal(t, string(state), callState, name)
		return id
	}
	callID := customCall("lookup_customer", executionstore.ToolCallStateAwaitingPermission)
	fallbackCallID := customCall("notify_sales", executionstore.ToolCallStateReady)
	confirmID := customCall("confirm", executionstore.ToolCallStateAwaitingPermission)
	customCall("announce", executionstore.ToolCallStateCompleted)
	var builtInOrdinal int
	var builtInState string
	if err := fixture.Pool.QueryRow(ctx, `
SELECT coalesce(block.ordinal, -1), call.state
FROM tool_call_read_projection call
LEFT JOIN content_blocks block
  ON block.agent_id = call.agent_id
 AND block.tool_call_id = call.id
WHERE call.project_id = $1
  AND call.agent_id = $2
  AND call.provider_call_id = 'call_run_command'
	`, kernelTestProjectID, runtimeAgent.ID).Scan(&builtInOrdinal, &builtInState); err != nil {
		t.Fatalf("load built-in tool call after custom call: %v", err)
	}
	require.Equal(t, 2, builtInOrdinal, "built-in call ordinal")
	require.Equal(t, "completed", builtInState, "built-in call state")
	for _, id := range []uuid.UUID{callID, confirmID} {
		interaction, found, err := store.GetAgentInteractionByToolCallKind(ctx, kernelTestProjectID,
			runtimeAgent.ID, id, "permission")
		require.NoError(t, err)
		require.True(t, found)
		_, err = store.ResolveAgentInteraction(ctx, executionstore.ResolveAgentInteractionInput{
			ProjectID: kernelTestProjectID, AgentID: runtimeAgent.ID, ID: interaction.ID,
			Resolution: interactionform.Resolution{Answers: []interactionform.Answer{{
				OptionIndices: []int{toolpermission.AllowOptionIndex},
			}}},
			Actor: kernelTestOmnaraActorParams(t, kernelTestUserID),
		})
		require.NoError(t, err)
	}
	customCall("confirm", executionstore.ToolCallStateCompleted)
	customCall("lookup_customer", executionstore.ToolCallStateReady)
	customCall("notify_sales", executionstore.ToolCallStateReady)
	_, err = fixture.Store.Execution().CompleteCustomToolCall(ctx, executionstore.CompleteCustomToolCallInput{
		ProjectID:     kernelTestProjectID,
		AgentID:       runtimeAgent.ID,
		ID:            callID,
		Caller:        "model",
		Outcome:       executionstore.ToolResultOutcomeSucceeded,
		ContentBlocks: json.RawMessage(`[{"type":"text","text":"Customer found."}]`),
	})
	require.NoError(t, err, "complete custom tool call")
	_, err = fixture.Store.Execution().CompleteCustomToolCall(ctx, executionstore.CompleteCustomToolCallInput{
		ProjectID:     kernelTestProjectID,
		AgentID:       runtimeAgent.ID,
		ID:            fallbackCallID,
		Caller:        "model",
		Outcome:       executionstore.ToolResultOutcomeSucceeded,
		ContentBlocks: json.RawMessage(`[{"type":"text","text":"Sales notified."}]`),
	})
	require.NoError(t, err, "complete fallback custom tool call")
	_, err = fixture.Pool.Exec(ctx, `
UPDATE tool_calls SET expires_at = statement_timestamp() - interval '1 second'
WHERE agent_id = $1 AND expires_at IS NOT NULL`, runtimeAgent.ID)
	require.NoError(t, err)
	expired, _, err := fixture.Store.Execution().ExpireCustomToolCalls(ctx, 10)
	require.NoError(t, err)
	require.EqualValues(t, 1, expired)
	executeNextModelWork(t, ctx, fixture, executor, turn)
	require.Equal(t, 2, modelClient.preparedCount(), "prepared")
	request := string(modelClient.prepared[1].ProviderRequest)
	require.Contains(t, request, "No result was submitted within 30 seconds.")
	require.Equal(t, 2, strings.Count(request, "Sent. This tool does not wait for a result."))
	require.Contains(t, request, "Sales notified.")
	var finalOutputs int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM agent_events event
JOIN content_blocks block
  ON block.agent_id = event.agent_id
 AND block.owner_model_output_id = event.model_output_id
JOIN agents agent ON agent.id = event.agent_id
WHERE agent.project_id = $1
  AND event.agent_id = $2
  AND event.event_kind = 'model_output'
  AND block.block_kind = 'text'
  AND block.text_content = 'customer lookup finished'
	`, kernelTestProjectID, runtimeAgent.ID).Scan(&finalOutputs), "count final output")
	require.Equal(t, 1, finalOutputs, "final outputs")
}

func TestAgentExecutorPersistsInterleavedToolCallOrdinals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	agentID, userID := fixture.createAgent(t, ctx, "openai/kernel-test", fixture.Now, "run_command")
	firstCallID := "call_run_first"
	secondCallID := "call_run_second"
	modelClient := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		responses: []model.Response{
			{
				ID:         "resp_interleaved_tool_calls",
				StopReason: model.StopReasonToolUse,
				Content: []model.ResponsePart{
					{Type: "text", Text: "thinking before first call"},
					{
						Type:           "tool_call",
						ProviderCallID: firstCallID,
						ToolName:       "run_command",
						ToolInput:      json.RawMessage(`{"command":"first"}`),
					},
					{Type: "text", Text: "thinking between calls"},
					{
						Type:           "tool_call",
						ProviderCallID: secondCallID,
						ToolName:       "run_command",
						ToolInput:      json.RawMessage(`{"command":"second"}`),
					},
				},
			},
			{
				ID:         "resp_interleaved_final",
				Content:    []model.ResponsePart{{Type: "text", Text: "interleaved tool calls done"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "exercise interleaved tool ordinals",
		fixture.Now.Add(time.Second))
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return fixture.Now.Add(2 * time.Second) },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute interleaved turn")
	rows, err := fixture.Pool.Query(ctx, `
SELECT block.ordinal, block.block_kind, coalesce(block.text_content, ''), coalesce(call.provider_call_id, '')
FROM agent_events event
JOIN content_blocks block
  ON block.agent_id = event.agent_id
 AND block.owner_model_output_id = event.model_output_id
LEFT JOIN tool_calls call
  ON call.agent_id = block.agent_id
 AND call.id = block.tool_call_id
JOIN agents agent ON agent.id = event.agent_id
WHERE agent.project_id = $1
  AND event.agent_id = $2
  AND event.event_kind = 'model_output'
ORDER BY block.ordinal ASC
`, kernelTestProjectID, agentID)
	require.NoError(t, err, "query interleaved blocks")
	defer rows.Close()
	type blockRow struct {
		Ordinal        int32
		BlockKind      string
		TextContent    string
		ProviderCallID string
	}
	var got []blockRow
	for rows.Next() {
		var b blockRow
		require.NoError(t, rows.Scan(&b.Ordinal, &b.BlockKind, &b.TextContent, &b.ProviderCallID), "scan interleaved block")
		got = append(got, b)
	}
	require.NoError(t, rows.Err(), "iterate interleaved blocks")
	want := []blockRow{
		{Ordinal: 0, BlockKind: "text", TextContent: "thinking before first call"},
		{Ordinal: 1, BlockKind: "tool_call", ProviderCallID: firstCallID},
		{Ordinal: 2, BlockKind: "text", TextContent: "thinking between calls"},
		{Ordinal: 3, BlockKind: "tool_call", ProviderCallID: secondCallID},
	}
	require.Len(t, got, len(want), "interleaved blocks want %+v", want)
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("block[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

type mixedBatchSearch struct {
	started chan struct{}
	release chan struct{}
}

func (s *mixedBatchSearch) Search(ctx context.Context, _ webaccess.SearchRequest) (webaccess.SearchResponse, error) {
	close(s.started)
	select {
	case <-ctx.Done():
		return webaccess.SearchResponse{}, ctx.Err()
	case <-s.release:
		return webaccess.SearchResponse{Provider: "test"}, nil
	}
}

func TestToolWorkMixedBatchRetainsAsyncAndDeferredOwnership(t *testing.T) {
	ctx := t.Context()
	f := newKernelFixture(t, ctx)
	profile := f.createConfigAndProfileBookmark(t, ctx, "Mixed Batch", "mixed-batch", `instruction: Use tools.
model:
  provider_config: openai-prod
  name: mixed-batch
subagents:
  fork:
    type: self
tools:
  list_processes:
    type: built_in
    permission:
      mode: always_allow
  web_search:
    type: built_in
    permission:
      mode: always_allow
  list_interaction_handlers:
    type: built_in
    permission:
      mode: always_ask
`)
	launch, err := f.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID: kernelTestProjectID, ProfileID: profile.ID, AgentConfigID: profile.CurrentConfigID,
		LaunchedBy: kernelTestUserPrincipal(kernelTestUserID), IdempotencyKey: "mixed-batch",
	})
	require.NoError(t, err)
	input := f.admitContentInputTurn(t, ctx, launch.Agent.ID, kernelTestUserID, "use tools", f.Now)
	modelClient := &sequenceKernelModel{providerModelSlug: "mixed-batch", responses: []model.Response{{
		ID: "mixed-response", StopReason: model.StopReasonToolUse,
		Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{
			{ID: "deferred", Name: "list_processes", Input: json.RawMessage(`{}`)},
			{ID: "async", Name: "web_search", Input: json.RawMessage(`{"query":"test"}`)},
			{ID: "database", Name: "list_agents", Input: json.RawMessage(`{}`)},
			{ID: "permission", Name: "list_interaction_handlers", Input: json.RawMessage(`{}`)},
		}),
	}}}
	search := &mixedBatchSearch{started: make(chan struct{}), release: make(chan struct{})}
	executor := AgentExecutor{Store: f.Store, ModelResolver: liveTestModelResolver(f.Store, modelClient)}
	require.NoError(t, executor.ExecuteModelWork(ctx, input))
	work := nextToolWorkExecution(t, ctx, f, input)
	work.RootAgentID = launch.Agent.ID
	work.finishClaim = true
	disposition := executionstore.StepRetained
	work.disposition = &disposition
	work.Completion = &executionstore.StepCompletion{}
	scope := tools.NewAsyncExecutionScope(tools.NewAsyncExecutionLimiter(1))
	coordinator := &requeueingToolWorkExecutor{
		Executor:              tools.Executor{Store: f.Store, WebSearch: search},
		requeueProviderCallID: "deferred", dispatches: make(map[string]int),
	}
	require.NoError(t, executor.executeToolWork(tools.WithAsyncExecutionScope(ctx, scope), work, coordinator))
	scope.Seal()
	select {
	case <-search.started:
	case <-time.After(3 * time.Second):
		t.Fatal("async handler did not start")
	}
	require.Equal(t, executionstore.StepRetained, disposition)
	require.True(t, scope.Started())
	select {
	case <-scope.Done():
		t.Fatal("scope completed before async persistence")
	default:
	}
	for provider, state := range map[string]string{
		"deferred": "ready", "async": "running", "database": "completed", "permission": "awaiting_permission",
	} {
		var actual string
		require.NoError(t, f.Pool.QueryRow(ctx,
			`SELECT state FROM tool_calls WHERE agent_id=$1 AND provider_call_id=$2`, launch.Agent.ID, provider).Scan(&actual))
		require.Equal(t, state, actual, provider)
	}
	_, err = f.Store.Execution().RenewAgentRuntimeLock(ctx, work.ProjectID, work.AgentID, work.RuntimeLockID, time.Minute)
	require.NoError(t, err)
	close(search.release)
	select {
	case <-scope.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("async persistence did not finish")
	}
	require.NoError(t, scope.Err())
	var state string
	require.NoError(t, f.Pool.QueryRow(ctx,
		`SELECT state FROM tool_calls WHERE agent_id=$1 AND provider_call_id='async'`, launch.Agent.ID).Scan(&state))
	require.Equal(t, "completed", state)
	require.NoError(t, f.Store.Execution().ReleaseAgentRuntimeLock(ctx, work.ProjectID, work.AgentID, work.RuntimeLockID))
	claim := claimNextAgentWorkForKernelTest(t, ctx, f, work.AgentID, executionstore.AgentWorkTool)
	require.Equal(t, "deferred", claim.Tool.Prepared.FirstCall.ProviderCallID)
	require.Equal(t, 1, coordinator.dispatches["deferred"])
}
