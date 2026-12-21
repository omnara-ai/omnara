//go:build integration

package tools

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/httpapi/publicevents"
	"github.com/omnara-ai/omnara/internal/jsoncanonical"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/artifactstore"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil/integrationblob"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/stretchr/testify/require"
)

func TestAlternatingPeerTimelineReadsStayWithinByteBudget(t *testing.T) {
	ctx := t.Context()
	base := newIntegrationToolFixture(t, ctx, "peer-timeline")
	store := base.Store.Execution()
	peer, err := store.CreateAgentFixture(ctx, executionstore.AgentFixtureInput{
		ProjectID: toolsTestProjectID, CurrentConfigID: base.AgentConfig.ID, Name: "Peer",
	})
	require.NoError(t, err)
	first := agentCaller(t, base,
		agentconfig.AgentAccess[string]{AgentIDs: []string{projectAgentID(t, peer.ID)}}, "read_agent")
	source, err := agentconfig.ParseSource(agentconfig.SourceFormatJSON, []byte(first.AgentConfig.Source))
	require.NoError(t, err)
	source.Agents = &agentconfig.AgentAccess[string]{AgentIDs: []string{projectAgentID(t, first.Agent.ID)}}
	change := integrationToolConfigChangeInput(t, base, source)
	change.AgentID = peer.ID
	config, err := store.ChangeAgentConfig(ctx, change)
	require.NoError(t, err)
	actor, err := executionstore.OmnaraActorParams(toolsTestOrgID, toolsTestUserPrincipal(base.User.ID))
	require.NoError(t, err)
	seed, err := json.Marshal([]map[string]string{
		{"type": "text", "text": strings.Repeat("x", executionstore.ToolResultInlineBudgetBytes)},
	})
	require.NoError(t, err)
	_, _, _, err = store.CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID: toolsTestProjectID, AgentID: peer.ID, Actor: actor, ContentBlocks: seed,
	})
	require.NoError(t, err)
	peers := [2]integrationToolFixture{first, claimProjectAgentCaller(t, base, peer, config.AgentConfig)}
	const readsPerPeer = 5
	var calls [2][]model.ToolCall
	for i := range peers {
		target := peers[1-i].Agent.ID
		turnsPage, err := store.ListAgentTurnsForRead(
			ctx, toolsTestProjectID, target, 0, executionstore.HistoryPageRequest{Limit: 1},
		)
		require.NoError(t, err)
		turns := turnsPage.Turns
		require.Len(t, turns, 1)
		turnID, err := publicid.Encode(publicid.KindAgentTurn, turns[0].ID)
		require.NoError(t, err)
		args := json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"turn_id":%q}`, projectAgentID(t, target), turnID))
		for j := range readsPerPeer {
			calls[i] = append(calls[i], model.ToolCall{ID: fmt.Sprintf("read-%d", j), Name: "read_agent", Input: args})
		}
		peers[i].recordToolCalls(t, ctx, calls[i], base.Now)
	}

	var previous json.RawMessage
	var paginated bool
	for step := range 2 * readsPerPeer {
		i := step % 2
		caller, call := &peers[i], calls[i][step/2]
		result, err := (Executor{Store: base.Store}).Dispatch(ctx, caller.turn(), call)
		require.NoError(t, err)
		require.Equal(t, DispatchCompleted, result.Disposition)
		record, err := store.GetToolCall(ctx, toolsTestProjectID, caller.Agent.ID, caller.toolCallID(t, ctx, call.ID))
		require.NoError(t, err)
		require.Equal(t, executionstore.ToolResultOutcomeSucceeded, record.Outcome)
		canonical, err := jsoncanonical.Canonical(record.ResultContentParts)
		require.NoError(t, err)
		require.LessOrEqual(t, len(canonical), executionstore.ToolResultInlineBudgetBytes, "read %d", step)
		var blocks []struct{ Value json.RawMessage }
		require.NoError(t, json.Unmarshal(canonical, &blocks))
		require.Len(t, blocks, 1)
		var page readAgentTurnEventsResult
		require.NoError(t, json.Unmarshal(blocks[0].Value, &page))
		require.NotEmpty(t, page.Events)
		if step == 0 {
			require.Contains(t, string(blocks[0].Value), `"preview_type":"text"`)
			require.Contains(t, string(blocks[0].Value), `"truncated":true`)
		} else {
			var latest struct {
				EventKind     string `json:"event_kind"`
				Truncated     bool
				ContentBlocks []struct{ Value json.RawMessage } `json:"content_blocks"`
			}
			require.NoError(t, json.Unmarshal(page.Events[len(page.Events)-1], &latest))
			require.Equal(t, "tool_result", latest.EventKind)
			if step == 1 || !latest.Truncated {
				require.Len(t, latest.ContentBlocks, 1)
				require.True(t, jsoncanonical.Equal(previous, latest.ContentBlocks[0].Value), "nested result of read %d", step-1)
			}
		}
		if page.NextBeforeSequence != nil {
			require.Less(t, len(page.Events), int(readAgentDefaultEventLimit))
			paginated = true
		}
		previous = blocks[0].Value
	}
	require.True(t, paginated, "the nested results should force a byte-limited page")
}

func TestReadAgentDispatchReturnsCompactTimeline(t *testing.T) {
	ctx := t.Context()
	fixture := newIntegrationToolFixtureWithOptions(t, ctx, "read-child", toolFixtureOptions{withSubagents: true},
		storage.WithBlobStore(integrationblob.MustOpen(t, ctx)))
	child, err := fixture.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID: toolsTestProjectID, AgentConfigID: fixture.AgentConfig.ID,
		LaunchedBy: toolsTestUserPrincipal(fixture.User.ID),
		Subagent:   &executionstore.SubagentLaunch{ParentAgentID: fixture.Agent.ID, Key: "fork", MaxDepth: 4},
		InitialInput: &executionstore.LaunchInitialInput{
			ContentBlocks: json.RawMessage(`[{"type":"text","text":"Investigate the failing build"}]`),
		},
	})
	require.NoError(t, err)
	claim, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, toolsTestClaimInput())
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, child.Agent.ID, claim.RuntimeLock.AgentID)
	admitted := claim.Model.AdmittedInputTurn
	inputIDs := make([]uuid.UUID, 0, len(admitted.Inputs))
	for _, input := range admitted.Inputs {
		inputIDs = append(inputIDs, input.ID)
	}
	modelCall := claimNormalModelCallForToolsTest(t, ctx, fixture.Store, toolsTestProjectID, child.Agent.ID,
		claim.RuntimeLock, inputIDs, child.AgentConfig.ID, admitted.Events[0].Sequence, uuid.Nil)
	childFixture := fixture
	childFixture.Agent, childFixture.Lock = child.Agent, claim.RuntimeLock
	childFixture.ModelCallContextID, childFixture.ModelOutputEventID = modelCall.Context.ID, uuid.Nil
	hiddenArtifact, err := fixture.Store.Artifacts().CreateArtifact(ctx, artifactstore.CreateArtifactInput{
		ProjectID: toolsTestProjectID, AgentID: child.Agent.ID,
		ContentType: "text/plain", Content: []byte("internal bookkeeping"),
	})
	require.NoError(t, err)
	hiddenArtifactID, err := publicid.Encode(publicid.KindArtifact, hiddenArtifact.ID)
	require.NoError(t, err)
	childFixture.recordToolCalls(t, ctx, []model.ToolCall{{ID: "read_file", Name: "storage_read", Input: json.RawMessage(`{"path":"/memory/notes/build.txt"}`)}}, fixture.Now)
	_, err = fixture.Store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID: toolsTestProjectID, AgentID: child.Agent.ID,
		ID: childFixture.toolCallID(t, ctx, "read_file"), RuntimeLockID: claim.RuntimeLock.ID,
		Outcome: executionstore.ToolResultOutcomeSucceeded,
		ResultContentParts: json.RawMessage(`[{
			"type":"text","text":"Visible build details"
		},{"type":"structured_data","value":{"digest":"hidden-bookkeeping"},"exclude_from_model_context":true},
		{"type":"media_ref","artifact_id":"` + hiddenArtifact.ID.String() + `","exclude_from_model_context":true}]`),
	})
	require.NoError(t, err)
	turnsPage, err := fixture.Store.Execution().ListAgentTurnsForRead(
		ctx, toolsTestProjectID, child.Agent.ID, 0, executionstore.HistoryPageRequest{Limit: 10},
	)
	require.NoError(t, err)
	turns := turnsPage.Turns
	require.NotEmpty(t, turns)
	childID, err := publicid.Encode(publicid.KindAgent, child.Agent.ID)
	require.NoError(t, err)
	turnID, err := publicid.Encode(publicid.KindAgentTurn, turns[0].ID)
	require.NoError(t, err)
	parentID, err := publicid.Encode(publicid.KindAgent, fixture.Agent.ID)
	require.NoError(t, err)
	calls := []model.ToolCall{
		{ID: "read_turns", Name: "read_agent", Input: json.RawMessage(`{"agent_id":"` + childID + `"}`)},
		{ID: "read_events", Name: "read_agent", Input: json.RawMessage(
			`{"agent_id":"` + childID + `","turn_id":"` + turnID + `"}`)},
		{ID: "read_non_child", Name: "read_agent", Input: json.RawMessage(`{"agent_id":"` + parentID + `"}`)},
	}
	storedEventsPage, err := fixture.Store.Execution().ListTurnEventsForRead(
		ctx, toolsTestProjectID, child.Agent.ID, turns[0].ID, 0, executionstore.HistoryPageRequest{Limit: 20})
	require.NoError(t, err)
	storedEvents := storedEventsPage.Events
	var publicJSON []byte
	for _, event := range storedEvents {
		public, err := publicevents.EventFromReadRecord(event)
		require.NoError(t, err)
		raw, err := json.Marshal(public)
		require.NoError(t, err)
		var timeline struct {
			ContentBlocks []struct {
				Type    string `json:"type"`
				Exclude *bool  `json:"exclude_from_model_context"`
			} `json:"content_blocks"`
		}
		require.NoError(t, json.Unmarshal(raw, &timeline))
		for _, block := range timeline.ContentBlocks {
			if block.Type == "structured_data" {
				require.Nil(t, block.Exclude, "public structured data keeps its existing shape")
			}
		}
		publicJSON = append(publicJSON, raw...)
	}
	require.Contains(t, string(publicJSON), "hidden-bookkeeping")
	require.Contains(t, string(publicJSON), hiddenArtifactID)
	fixture.recordToolCalls(t, ctx, calls, fixture.Now.Add(20*time.Second))
	turn := fixture.turn()
	turn.Tools["read_agent"] = ToolSpec{Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow)}
	for _, call := range calls {
		t.Run(call.ID, func(t *testing.T) {
			result, err := (Executor{Store: fixture.Store}).Dispatch(ctx, turn, call)
			require.NoError(t, err)
			require.Equal(t, DispatchCompleted, result.Disposition)
			var blocks []struct {
				Type  string `json:"type"`
				Value struct {
					Agent agentSummary `json:"agent"`
					Turns []struct {
						ID            string                       `json:"id"`
						OpeningEvents []map[string]json.RawMessage `json:"opening_events"`
					} `json:"turns"`
					TurnID    string                       `json:"turn_id"`
					Events    []map[string]json.RawMessage `json:"events"`
					ErrorCode string                       `json:"error_code"`
				} `json:"value"`
			}
			require.NoError(t, json.Unmarshal(result.ContentParts, &blocks))
			require.Len(t, blocks, 1)
			require.Equal(t, "structured_data", blocks[0].Type)
			value := blocks[0].Value
			if call.ID == "read_non_child" {
				require.Equal(t, "read_agent_failed", value.ErrorCode)
				return
			}
			require.Equal(t, childID, value.Agent.AgentID)
			require.Contains(t, string(result.ContentParts), "Visible build details")
			require.NotContains(t, string(result.ContentParts), "hidden-bookkeeping")
			require.NotContains(t, string(result.ContentParts), hiddenArtifactID)
			require.Equal(t, 1, strings.Count(string(result.ContentParts), "Investigate the failing build"))
			events := value.Events
			if call.ID == "read_turns" {
				require.NotEmpty(t, value.Turns)
				require.Equal(t, turnID, value.Turns[0].ID)
				events = value.Turns[0].OpeningEvents
			} else {
				require.Equal(t, turnID, value.TurnID)
			}
			require.NotEmpty(t, events)
			var previous int64
			for _, event := range events {
				for _, field := range []string{"sequence", "event_kind", "content_blocks", "created_at"} {
					require.Contains(t, event, field)
				}
				var sequence int64
				require.NoError(t, json.Unmarshal(event["sequence"], &sequence))
				require.Greater(t, sequence, previous)
				previous = sequence
			}
		})
	}
}
