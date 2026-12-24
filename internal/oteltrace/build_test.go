package oteltrace

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/events"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
)

func attribute(t *testing.T, span ptrace.Span, key string) string {
	t.Helper()
	value, ok := span.Attributes().Get(key)
	if !ok {
		return ""
	}
	return value.AsString()
}

func buildSpans(turn Turn, variant Variant) []ptrace.Span {
	var spans []ptrace.Span
	for _, span := range Build(turn, variant).ResourceSpans().At(0).ScopeSpans().At(0).Spans().All() {
		spans = append(spans, span)
	}
	return spans
}

func testTurn() Turn {
	start := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	at := func(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }
	failed, first, second := uuid.MustParse("00000000-0000-7000-8000-0000000000a0"),
		uuid.MustParse("00000000-0000-7000-8000-0000000000a1"), uuid.MustParse("00000000-0000-7000-8000-0000000000a2")
	tool := uuid.MustParse("00000000-0000-7000-8000-0000000000b1")
	return Turn{
		TurnID: uuid.MustParse("01938a5c-0000-7000-8000-00000000abcd"), TurnSequence: 3, AgentName: "researcher",
		OrgID: "org_1", ProjectID: "proj_1", AgentID: "agt_1", RootAgentID: "agt_root", PublicTurnID: "trn_1",
		ModelCalls: []ModelCall{
			{ID: failed, Operation: "normal", Attempt: 1, State: "failed", APIFormat: "anthropic-messages",
				RequestModel: "claude", ErrorKind: "provider_overloaded", ErrorMessage: "overloaded",
				StartedAt: at(1), CompletedAt: at(2)},
			{ID: first, Operation: "normal", Attempt: 2, State: "succeeded", APIFormat: "anthropic-messages",
				RequestModel: "claude", ResponseModel: "claude-served", ResponseID: "msg_1", StopReason: "tool_use",
				CostUSD: "0.0125", StartedAt: at(2), CompletedAt: at(4),
				InputTokens: new(int64(100)), CacheReadTokens: new(int64(40)), OutputTokens: new(int64(20))},
			{ID: second, Operation: "normal", Attempt: 1, State: "succeeded", APIFormat: "openai-responses",
				RequestModel: "claude", StopReason: "end_turn", StartedAt: at(6), CompletedAt: at(8)},
		},
		ToolCalls: []ToolCall{{ID: tool, Name: "search", ProviderCallID: "call_1", Input: json.RawMessage(`{"q":"otel"}`),
			Outcome: "succeeded", StartedAt: at(4), CompletedAt: at(6)}},
		Events: []Event{
			{Kind: events.KindAgentInput, IsOpening: true, CreatedAt: at(0),
				ContentBlocks: json.RawMessage(`[{"type":"text","text":"find otel docs"}]`)},
			{Kind: events.KindModelOutput, ModelCallID: first, StopReason: "tool_use", CreatedAt: at(4),
				ContentBlocks: json.RawMessage(`[{"type":"tool_call","tool_call_id":"` + tool.String() +
					`","name":"search","input":{"q":"otel"}}]`)},
			{Kind: events.KindToolResult, ToolCallID: tool, CreatedAt: at(6),
				ContentBlocks: json.RawMessage(`[{"type":"text","text":"3 results"}]`)},
			{Kind: events.KindModelOutput, ModelCallID: second, StopReason: "end_turn", CreatedAt: at(8),
				ContentBlocks: json.RawMessage(`[{"type":"text","text":"here they are"}]`)},
		},
	}
}

func TestBuildRendersTurnAsOneTrace(t *testing.T) {
	turn := testTurn()
	spans := buildSpans(turn, VariantOTel)
	require.Equal(t, 5, len(spans), "expected root, three chat and one tool span")
	root := spans[0]
	if root.TraceID().String() != "01938a5c00007000800000000000abcd" || root.SpanID().IsEmpty() ||
		!root.ParentSpanID().IsEmpty() {
		t.Fatalf("unexpected root identity: %s", root.Name())
	}
	require.Equal(t, "invoke_agent researcher", root.Name(), "unexpected root span")
	require.Equal(t, ptrace.SpanKindInternal, root.Kind(), "unexpected root span")
	wantInput := `[{"role":"user","parts":[{"type":"text","content":"find otel docs"}]}]`
	require.Equal(t, wantInput, attribute(t, root, "gen_ai.input.messages"), "unexpected root input")
	seen := map[pcommon.SpanID]bool{}
	for _, span := range spans {
		if span.TraceID() != root.TraceID() || seen[span.SpanID()] {
			t.Fatalf("span %s has a wrong trace or duplicate ID", span.Name())
		}
		seen[span.SpanID()] = true
		if span.SpanID() != root.SpanID() && span.ParentSpanID() != root.SpanID() {
			t.Fatalf("span %s is not parented to the root", span.Name())
		}
	}

	failed, chat, tool := spans[1], spans[2], spans[4]
	if failed.Status().Code() != ptrace.StatusCodeError || failed.Status().Message() != "overloaded" ||
		attribute(t, failed, "error.type") != "provider_overloaded" {
		t.Fatalf("unexpected failed attempt span: %s", failed.Name())
	}
	require.Equal(t, "chat claude", chat.Name(), "unexpected chat span")
	require.Equal(t, ptrace.SpanKindClient, chat.Kind(), "unexpected chat span")
	for key, want := range map[string]string{
		"gen_ai.provider.name": "anthropic", "gen_ai.response.model": "claude-served",
		"gen_ai.usage.input_tokens": "100", "gen_ai.usage.cache_read.input_tokens": "40",
		"gen_ai.usage.output_tokens": "20", "omnara.model_call.cost_usd": "0.0125", "omnara.turn.id": "trn_1",
		"gen_ai.output.messages": `[{"role":"assistant","parts":[{"type":"tool_call","id":"call_1","name":"search","arguments":{"q":"otel"}}]}]`,
	} {
		require.Equal(t, want, attribute(t, chat, key), "chat %s", key)
	}
	require.Equal(t, "execute_tool search", tool.Name(), "unexpected tool span")
	require.Equal(t, "call_1", attribute(t, tool, "gen_ai.tool.call.id"), "unexpected tool span")
	require.Equal(t, `{"q":"otel"}`, attribute(t, tool, "gen_ai.tool.call.arguments"), "unexpected tool span")
	require.Equal(t, "3 results", attribute(t, tool, "gen_ai.tool.call.result"), "unexpected tool span")
	require.Equal(t, pcommon.Timestamp(1794830404000000000), tool.StartTimestamp(), "unexpected tool times")
	require.Equal(t, pcommon.Timestamp(1794830406000000000), tool.EndTimestamp(), "unexpected tool times")
}

func TestBuildRendersRunningTurnSoFar(t *testing.T) {
	turn := testTurn()
	turn.Events = turn.Events[:3]
	turn.ModelCalls = turn.ModelCalls[:2]
	spans := buildSpans(turn, VariantOTel)
	if len(spans) != 4 || attribute(t, spans[0], "gen_ai.output.messages") != "" {
		t.Fatalf("a running turn has no final output on its root yet: %s", spans[0].Name())
	}
	require.Equal(t, spans[3].EndTimestamp(), spans[0].EndTimestamp(), "root should end with the tool result")
}

func TestVariantsAddVendorAttributes(t *testing.T) {
	turn := testTurn()
	tests := []struct {
		variant    Variant
		role       int
		key, value string
	}{
		{VariantLangfuse, 0, "langfuse.observation.type", "agent"},
		{VariantLangfuse, 0, "langfuse.session.id", "agt_1"},
		{VariantLangfuse, 2, "langfuse.observation.type", "generation"},
		{VariantLangfuse, 2, "langfuse.observation.cost_details", `{"total":0.0125}`},
		{VariantLangfuse, 4, "langfuse.observation.output", "3 results"},
		{VariantBraintrust, 2, "braintrust.span_attributes", `{"type":"llm"}`},
		{VariantBraintrust, 4, "braintrust.input_json", `{"q":"otel"}`},
		{VariantBraintrust, 0, "braintrust.output_json", `"here they are"`},
		{VariantLangSmith, 4, "langsmith.span.kind", "tool"},
		{VariantLangSmith, 0, "gen_ai.prompt", "find otel docs"},
		{VariantLangSmith, 0, "langsmith.metadata.thread_id", "agt_1"},
		{VariantTraceRoot, 0, "traceroot.span.type", "AGENT"},
		{VariantTraceRoot, 2, "traceroot.span.type", "LLM"},
		{VariantTraceRoot, 4, "traceroot.span.type", "TOOL"},
		{VariantTraceRoot, 2, "llm.cost.total", "0.0125"},
	}
	for _, test := range tests {
		spans := buildSpans(turn, test.variant)
		assert.Equal(t, test.value, attribute(t, spans[test.role], test.key), "%s span %d %s", test.variant, test.role,
			test.key)
	}
	// A Langfuse model span leaves its output to gen_ai.output.messages, so a
	// tool call beside the text is not flattened away.
	model := buildSpans(turn, VariantLangfuse)[2]
	assert.Equal(t, "", attribute(t, model, "langfuse.observation.output"), "langfuse model span output")
	assert.NotEmpty(t, attribute(t, model, "gen_ai.output.messages"), "langfuse model span has no gen_ai.output.messages")
}

func TestBuildSkipsTurnWithNothingToPlace(t *testing.T) {
	turn := testTurn()
	turn.Events, turn.ModelCalls, turn.ToolCalls = nil, nil, nil
	require.Equal(t, 0, Build(turn, VariantOTel).SpanCount(), "a turn with no events or calls has no spans")
}

func TestBuildKeepsTruncatedTurnConsistent(t *testing.T) {
	turn := testTurn()
	// Only the final output survived truncation; the calls are all still loaded.
	turn.Events, turn.Truncated = turn.Events[3:], true
	spans := buildSpans(turn, VariantOTel)
	require.Equal(t, 5, len(spans), "truncation must not drop call spans")
	root, tool := spans[0], spans[4]
	if attribute(t, root, "omnara.trace.truncated") != "true" {
		t.Fatalf("root must be marked truncated: %s", root.Name())
	}
	require.Equal(t, spans[1].StartTimestamp(), root.StartTimestamp(), "root must cover its children")
	require.Equal(t, spans[3].EndTimestamp(), root.EndTimestamp(), "root must cover its children")
	if tool.Name() != "execute_tool search" || attribute(t, tool, "gen_ai.tool.call.result") != "" {
		t.Fatalf("tool span without its result event keeps its identity only: %s", tool.Name())
	}
}

func TestBuildDoesNotCloseTurnOnTruncatedOutput(t *testing.T) {
	turn := testTurn()
	turn.Events[3].StopReason = "max_tokens"
	require.Equal(t, "", attribute(t, buildSpans(turn, VariantOTel)[0], "gen_ai.output.messages"),
		"a max_tokens output is continued, not final")
}

func TestBuildLinksTurnsAcrossAgents(t *testing.T) {
	turn := testTurn()
	spawnCall, parentTurn := uuid.MustParse("00000000-0000-7000-8000-0000000000c1"),
		uuid.MustParse("00000000-0000-7000-8000-0000000000c2")
	childTurn := uuid.MustParse("00000000-0000-7000-8000-0000000000c3")
	turn.Links = []Link{{
		Kind: LinkSpawnedBy, AgentID: "agt_parent", TurnID: parentTurn, PublicTurnID: "trn_parent", ToolCallID: spawnCall,
	}}
	turn.ToolCalls[0].Links = []Link{{
		Kind: LinkSpawned, AgentID: "agt_child", TurnID: childTurn, PublicTurnID: "trn_child",
	}}
	spans := buildSpans(turn, VariantOTel)
	root, chat, tool := spans[0], spans[2], spans[4]
	require.Equal(t, 1, root.Links().Len(), "links belong on the root and the sending tool call")
	require.Equal(t, 0, chat.Links().Len(), "links belong on the root and the sending tool call")
	require.Equal(t, 1, tool.Links().Len(), "links belong on the root and the sending tool call")
	// A received input links to the tool call that sent it, in the sender's trace.
	received := root.Links().At(0)
	require.Equal(t, TraceID(parentTurn), received.TraceID(), "unexpected link target")
	require.Equal(t, spanID("tool_call", spawnCall), received.SpanID(), "unexpected link target")
	kind, _ := received.Attributes().Get("omnara.link.kind")
	require.Equal(t, LinkSpawnedBy, kind.AsString(), "unexpected link kind")
	agent, _ := received.Attributes().Get("omnara.link.agent.id")
	require.Equal(t, "agt_parent", agent.AsString(), "unexpected linked agent")
	linkedTurn, _ := received.Attributes().Get("omnara.link.turn.id")
	require.Equal(t, "trn_parent", linkedTurn.AsString(), "unexpected linked turn")
	wantSummary := `[{"kind":"spawned_by","agent_id":"agt_parent","turn_id":"trn_parent","trace_id":"` + TraceID(parentTurn).String() +
		`","span_id":"` + spanID("tool_call", spawnCall).String() + `"}]`
	require.Equal(t, wantSummary, attribute(t, root, "omnara.links"),
		"links are repeated as an attribute for backends that drop them")
	require.Equal(t, "", attribute(t, chat, "omnara.links"), "a span without links carries no links attribute")
	// A sent input links to the root span of the turn that received it.
	sent := tool.Links().At(0)
	require.Equal(t, TraceID(childTurn), sent.TraceID(), "unexpected sent link target")
	require.Equal(t, spanID("turn", childTurn), sent.SpanID(), "unexpected sent link target")
}

func TestVariantSessionsAreTheAgentNotItsRoot(t *testing.T) {
	turn := testTurn()
	for variant, key := range map[Variant]string{
		VariantLangfuse: "langfuse.session.id", VariantLangSmith: "langsmith.metadata.thread_id",
		VariantTraceRoot: "traceroot.trace.session_id",
	} {
		assert.Equal(t, "agt_1", attribute(t, buildSpans(turn, variant)[0], key), "%s %s", variant, key)
	}
}

func TestBuildOmitsUsageTheProviderDidNotReport(t *testing.T) {
	turn := testTurn()
	turn.ModelCalls[1].InputTokens, turn.ModelCalls[1].OutputTokens = nil, new(int64(0))
	chat := buildSpans(turn, VariantOTel)[2]
	for _, key := range []string{"gen_ai.usage.input_tokens", "gen_ai.usage.cache_write.input_tokens",
		"gen_ai.usage.reasoning.output_tokens"} {
		_, ok := chat.Attributes().Get(key)
		assert.False(t, ok, "%s was not reported, so it must not be exported as zero", key)
	}
	output, ok := chat.Attributes().Get("gen_ai.usage.output_tokens")
	assert.True(t, ok, "a reported zero is exported")
	assert.Equal(t, int64(0), output.Int())
}

func TestBuildDoesNotCloseTurnOnOutputThatCallsTools(t *testing.T) {
	turn := testTurn()
	// A provider may report end_turn on an output that still calls tools.
	turn.Events, turn.ModelCalls = turn.Events[:3], turn.ModelCalls[:2]
	turn.Events[1].StopReason = "end_turn"
	require.Equal(t, "", attribute(t, buildSpans(turn, VariantOTel)[0], "gen_ai.output.messages"),
		"an output that calls tools is followed by another model call")
}

func TestBuildKeepsStructuredAndMediaContent(t *testing.T) {
	turn := testTurn()
	turn.Events[2].ContentBlocks = json.RawMessage(
		`[{"type":"structured_data","value":{"hits":3}},{"type":"media_ref","artifact_id":"art_1"}]`)
	turn.ToolCalls[0].Outcome = "failed"
	tool := buildSpans(turn, VariantOTel)[4]
	require.Equal(t, "{\"hits\":3}\n[media art_1]", tool.Status().Message(),
		"a failed tool keeps its structured explanation and media references")
}

func TestBuildBoundsContentAndReportsIt(t *testing.T) {
	turn := testTurn()
	long, err := json.Marshal(strings.Repeat("é", maxContentValueBytes))
	require.NoError(t, err)
	turn.Events[2].ContentBlocks = json.RawMessage(`[{"type":"text","text":` + string(long) + `}]`)
	spans := buildSpans(turn, VariantOTel)
	result := attribute(t, spans[4], "gen_ai.tool.call.result")
	if len(result) > maxContentValueBytes || !utf8.ValidString(result) || result == "" {
		t.Fatalf("content must be cut to a valid bounded value, got %d bytes", len(result))
	}
	require.Equal(t, "true", attribute(t, spans[0], "omnara.trace.content_truncated"),
		"cut content must be reported on the root span")
	_, ok := buildSpans(testTurn(), VariantOTel)[0].Attributes().Get("omnara.trace.content_truncated")
	require.False(t, ok, "an uncut trace must not be marked")
}

func TestBuildIncludesAllOpeningInputs(t *testing.T) {
	turn := testTurn()
	secondOpening := Event{
		Kind: events.KindAgentInput, IsOpening: true, CreatedAt: turn.Events[0].CreatedAt.Add(100 * time.Millisecond),
		ContentBlocks: json.RawMessage(`[{"type":"text","text":"also check Langfuse"}]`),
	}
	turn.Events = append([]Event{turn.Events[0], secondOpening}, turn.Events[1:]...)

	root := buildSpans(turn, VariantOTel)[0]
	want := `[{"role":"user","parts":[{"type":"text","content":"find otel docs"}]},` +
		`{"role":"user","parts":[{"type":"text","content":"also check Langfuse"}]}]`
	require.Equal(t, want, attribute(t, root, "gen_ai.input.messages"), "root input messages")
	langfuseRoot := buildSpans(turn, VariantLangfuse)[0]
	require.Equal(t, "find otel docs\nalso check Langfuse", attribute(t, langfuseRoot, "langfuse.observation.input"),
		"langfuse root input")
	langsmithRoot := buildSpans(turn, VariantLangSmith)[0]
	require.Equal(t, "find otel docs\nalso check Langfuse", attribute(t, langsmithRoot, "gen_ai.prompt"),
		"langsmith root input")
}

func TestBuildJoinsTheCallersTrace(t *testing.T) {
	turn := testTurn()
	parent, ok := ParseRemoteParent(testTraceParent)
	if !ok {
		t.Fatal("test traceparent parses")
	}
	turn.Parent = parent
	linkedTurn := uuid.MustParse("00000000-0000-7000-8000-0000000000c2")
	turn.Links = []Link{{Kind: LinkMessageFrom, AgentID: "agt_other", TurnID: linkedTurn, TraceID: parent.TraceID}}
	spans := buildSpans(turn, VariantOTel)
	root := spans[0]
	if root.ParentSpanID() != parent.SpanID {
		t.Fatalf("the root is a child of the calling span, got parent %s", root.ParentSpanID())
	}
	// W3C sampled flag, has-is-remote, and on the root alone is-remote.
	if root.Flags() != 0x301 {
		t.Fatalf("unexpected root flags: %#x", root.Flags())
	}
	for _, span := range spans {
		if span.TraceID() != parent.TraceID {
			t.Fatalf("span %q is outside the caller's trace: %s", span.Name(), span.TraceID())
		}
		if span.SpanID() != root.SpanID() && (span.ParentSpanID() != root.SpanID() || span.Flags() != 0x101) {
			t.Fatalf("span %q is not a local child of the root", span.Name())
		}
	}
	// A link to a turn that joined a caller's trace points into that trace.
	if link := root.Links().At(0); link.TraceID() != parent.TraceID || link.SpanID() != spanID("turn", linkedTurn) {
		t.Fatalf("unexpected link target: %s %s", link.TraceID(), link.SpanID())
	}

	// Without a caller's trace the turn is its own, as before.
	own := buildSpans(testTurn(), VariantOTel)[0]
	if own.TraceID() != TraceID(testTurn().TurnID) || !own.ParentSpanID().IsEmpty() || own.Flags() != 0 {
		t.Fatalf("a turn without a remote parent must be its own trace root")
	}

	// The vendor backends do not hold the caller's spans, so their variants
	// keep the turn its own trace, links to joined turns included.
	for _, variant := range []Variant{VariantLangfuse, VariantBraintrust, VariantLangSmith, VariantTraceRoot} {
		root := buildSpans(turn, variant)[0]
		if root.TraceID() != TraceID(turn.TurnID) || !root.ParentSpanID().IsEmpty() || root.Flags() != 0 {
			t.Fatalf("%s: the turn must stay its own trace root", variant)
		}
		if link := root.Links().At(0); link.TraceID() != TraceID(linkedTurn) {
			t.Fatalf("%s: unexpected link trace: %s", variant, link.TraceID())
		}
	}
}

func TestBuildNestsCommandToolCallsUnderTheirRunCommand(t *testing.T) {
	turn := testTurn()
	at := func(seconds int) time.Time {
		return turn.ToolCalls[0].StartedAt.Add(time.Duration(seconds) * time.Second)
	}
	runCommand := uuid.MustParse("00000000-0000-7000-8000-0000000000c1")
	fetch, failed := uuid.MustParse("00000000-0000-7000-8000-0000000000c2"),
		uuid.MustParse("00000000-0000-7000-8000-0000000000c3")
	orphan := uuid.MustParse("00000000-0000-7000-8000-0000000000c4")
	turn.ToolCalls = append(turn.ToolCalls,
		ToolCall{ID: runCommand, Name: "run_command", ProviderCallID: "call_2", Input: json.RawMessage(`{}`),
			Outcome: "succeeded", StartedAt: at(0), CompletedAt: at(1)},
		ToolCall{ID: fetch, Name: "web_fetch", ProviderCallID: "key-1", Input: json.RawMessage(`{"url":"u"}`),
			Outcome: "succeeded", StartedAt: at(0), CompletedAt: at(3600), ParentToolCallID: runCommand,
			ResultContentBlocks: json.RawMessage(`[{"type":"structured_data","value":{"status":200}}]`)},
		ToolCall{ID: failed, Name: "mcp__acme__search", ProviderCallID: "key-2", Input: json.RawMessage(`{}`),
			Outcome: "failed", StartedAt: at(1), CompletedAt: at(2), ParentToolCallID: runCommand,
			ResultContentBlocks: json.RawMessage(`[{"type":"text","text":"server error"}]`)},
		ToolCall{ID: orphan, Name: "web_search", ProviderCallID: "key-3", Input: json.RawMessage(`{}`),
			Outcome: "succeeded", StartedAt: at(1), CompletedAt: at(2), ParentToolCallID: uuid.New()},
	)
	spans := map[string]ptrace.Span{}
	var root ptrace.Span
	for _, span := range buildSpans(turn, VariantOTel) {
		spans[span.Name()] = span
		if span.ParentSpanID().IsEmpty() {
			root = span
		}
	}
	parent := spans["execute_tool run_command"]
	if parent.ParentSpanID() != root.SpanID() {
		t.Fatalf("run_command span is not under the turn")
	}
	child := spans["execute_tool web_fetch"]
	if child.ParentSpanID() != parent.SpanID() || child.TraceID() != root.TraceID() {
		t.Fatalf("command call span is not nested under its run_command span")
	}
	if attribute(t, child, "omnara.tool_call.caller") != "program" ||
		attribute(t, child, "gen_ai.tool.call.result") != `{"status":200}` ||
		attribute(t, child, "gen_ai.tool.call.arguments") != `{"url":"u"}` {
		t.Fatalf("unexpected command call span attributes: %v", child.Attributes().AsRaw())
	}
	wantRootEnd := pcommon.NewTimestampFromTime(turn.ModelCalls[2].CompletedAt)
	if root.EndTimestamp() != wantRootEnd {
		t.Fatalf("background command call stretched root end to %d, want %d", root.EndTimestamp(), wantRootEnd)
	}
	failing := spans["execute_tool mcp__acme__search"]
	if failing.ParentSpanID() != parent.SpanID() || failing.Status().Code() != ptrace.StatusCodeError ||
		failing.Status().Message() != "server error" {
		t.Fatalf("unexpected failed command call span")
	}
	if spans["execute_tool web_search"].ParentSpanID() != root.SpanID() {
		t.Fatalf("a call whose run_command span is missing should stay under the turn")
	}
	if attribute(t, spans["execute_tool search"], "omnara.tool_call.caller") != "" {
		t.Fatalf("model tool calls should not be marked as command calls")
	}
}

func TestTraceRootCostIsANumberOnlyWhenReported(t *testing.T) {
	spans := buildSpans(testTurn(), VariantTraceRoot)
	cost, ok := spans[2].Attributes().Get("llm.cost.total")
	require.True(t, ok, "a model span with a reported cost carries llm.cost.total")
	require.Equal(t, pcommon.ValueTypeDouble, cost.Type(), "traceroot reads llm.cost.total only as a number")
	for _, role := range []int{0, 4} {
		_, ok := spans[role].Attributes().Get("llm.cost.total")
		assert.False(t, ok, "span %d has no reported cost", role)
	}
}
