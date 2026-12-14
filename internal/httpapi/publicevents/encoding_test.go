package publicevents

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestEventPageDiscriminators(t *testing.T) {
	agentID := uuid.New()
	base := executionstore.AgentEventReadRecord{
		OrgID: uuid.New(), ProjectID: uuid.New(), AgentID: agentID, RootAgentID: agentID,
		TurnID: uuid.New(), TurnSequence: 1,
	}
	input, output, result, checkpoint := base, base, base, base
	toolID := uuid.New()
	const textAndMedia = `{"type":"text","text":"a < b & c"},` +
		`{"type":"media_ref","artifact_id":"183e63ce-0e49-4b70-bf78-a153922227c8"}`
	input.EventKind, input.AgentInputID, input.InputKind = "agent_input", uuid.New(), "content"
	input.IsOpeningEvent = true
	input.ContentBlocks = json.RawMessage("[" + textAndMedia + "]")
	output.EventKind, output.ModelCallContextID, output.ModelStopReason = "model_output", uuid.New(), "tool_use"
	output.ContentBlocks = json.RawMessage("[" + textAndMedia + `,
		{"type":"reasoning","text":"thinking"},
		{"type":"tool_call","tool_call_id":"` + toolID.String() + `",
		 "name":"lookup","tool_type":"built_in","input":{"id":9007199254740993}},
		{"type":"error","text":"failed"}]`)
	result.EventKind, result.ToolCallID, result.ToolOutcome = "tool_result", toolID, "succeeded"
	result.ContentBlocks = json.RawMessage("[" + textAndMedia + `,{"type":"structured_data","value":null}]`)
	checkpoint.EventKind, checkpoint.ContextCheckpointID = "context_checkpoint", uuid.New()
	checkpoint.SummarizedThroughEventSequence, checkpoint.CheckpointSummary = 3, "summary"
	records := []executionstore.AgentEventReadRecord{input, output, result, checkpoint}
	for i := range records {
		records[i].ID = uuid.New()
		records[i].Sequence = int64(i + 1)
	}
	events, err := EventsFromReadRecords(records)
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	page := openapi.ListEvents200JSONResponse{Data: events, NextAfterSequence: 4}
	require.NoError(t, page.VisitListEventsResponse(rec))
	require.Contains(t, rec.Body.String(), `"input":{"id":9007199254740993}`)
	require.Contains(t, rec.Body.String(), `"value":null`)

	var decoded openapi.ListAgentEventsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &decoded))
	require.Len(t, decoded.Data, len(records))
	for i, event := range decoded.Data {
		kind, err := event.Discriminator()
		require.NoError(t, err)
		require.Equal(t, records[i].EventKind, kind)
		value, err := event.ValueByDiscriminator()
		require.NoError(t, err)
		switch v := value.(type) {
		case openapi.AgentInputEvent:
			requireBlockTypes(t, v.ContentBlocks, openapi.TextContentBlock{}, openapi.MediaRefContentBlock{})
			text, err := v.ContentBlocks[0].AsTextContentBlock()
			require.NoError(t, err)
			require.Equal(t, "a < b & c", text.Text)
		case openapi.ModelOutputEvent:
			requireBlockTypes(t, v.ContentBlocks, openapi.TextContentBlock{}, openapi.MediaRefContentBlock{},
				openapi.ReasoningContentBlock{}, openapi.ModelToolCallContentBlock{}, openapi.ErrorContentBlock{})
		case openapi.ToolResultEvent:
			requireBlockTypes(t, v.ContentBlocks, openapi.TextContentBlock{}, openapi.MediaRefContentBlock{},
				openapi.StructuredDataContentBlock{})
		case openapi.ContextCheckpointEvent:
			require.Equal(t, checkpoint.CheckpointSummary, v.Summary)
		default:
			t.Fatalf("unexpected event %T", value)
		}
	}
}

func requireBlockTypes[T interface{ ValueByDiscriminator() (any, error) }](t *testing.T, blocks []T, want ...any) {
	t.Helper()
	require.Len(t, blocks, len(want))
	for i, block := range blocks {
		value, err := block.ValueByDiscriminator()
		require.NoError(t, err)
		require.IsType(t, want[i], value)
	}
}

func BenchmarkListEventsResponse(b *testing.B) {
	orgID, projectID, agentID := uuid.New(), uuid.New(), uuid.New()
	content := json.RawMessage(`[{"type":"text","text":"` + strings.Repeat("hello ", 256) + `"}]`)
	sizes := []int32{1, executionstore.DefaultAgentEventsReadPageLimit, executionstore.MaxAgentEventsReadPageLimit}
	for _, size := range sizes {
		b.Run(fmt.Sprintf("events=%d", size), func(b *testing.B) {
			records := make([]executionstore.AgentEventReadRecord, size)
			for i := range records {
				records[i] = executionstore.AgentEventReadRecord{
					ID: uuid.New(), OrgID: orgID, ProjectID: projectID, AgentID: agentID, RootAgentID: agentID,
					TurnID: uuid.New(), TurnSequence: int64(i + 1), Sequence: int64(i + 1), EventKind: "model_output",
					ModelCallContextID: uuid.New(), ModelStopReason: "end_turn", ContentBlocks: content,
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				events, err := EventsFromReadRecords(records)
				if err != nil {
					b.Fatal(err)
				}
				page := openapi.ListEvents200JSONResponse{Data: events, NextAfterSequence: int64(size)}
				if err := page.VisitListEventsResponse(httptest.NewRecorder()); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
