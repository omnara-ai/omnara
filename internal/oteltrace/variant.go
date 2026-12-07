package oteltrace

import (
	"encoding/json"
	"math"
	"strconv"

	"go.opentelemetry.io/collector/pdata/pcommon"
)

type Variant string

const (
	VariantOTel       Variant = "otel"
	VariantLangfuse   Variant = "langfuse"
	VariantBraintrust Variant = "braintrust"
	VariantLangSmith  Variant = "langsmith"
	VariantTraceRoot  Variant = "traceroot"
)

func ParseVariant(value string) (Variant, bool) {
	switch variant := Variant(value); variant {
	case VariantOTel, VariantLangfuse, VariantBraintrust, VariantLangSmith, VariantTraceRoot:
		return variant, true
	case "":
		return VariantOTel, true
	default:
		return "", false
	}
}

// joinsCallerTrace reports whether a turn opened with a W3C trace context is
// exported into the caller's trace. The vendor backends are not where the
// caller's spans are: without them LangSmith drops the turn and Braintrust
// hides it, and with them Langfuse renames the caller's trace after the agent.
// traceroot groups an agent's turns by session rather than by the caller's
// trace. Their turns stay their own traces.
func (variant Variant) joinsCallerTrace() bool {
	return variant == VariantOTel
}

type spanRole int

const (
	spanRoleAgent spanRole = iota
	spanRoleModel
	spanRoleTool
)

type spanContent struct {
	input, output             []message
	toolArguments, toolResult string
}

func (content spanContent) inputText() string {
	if content.toolArguments != "" {
		return content.toolArguments
	}
	return messagesText(content.input)
}

func (content spanContent) outputText() string {
	if content.toolResult != "" {
		return content.toolResult
	}
	return messagesText(content.output)
}

func (variant Variant) putAttributes(
	attributes pcommon.Map, role spanRole, turn Turn, content spanContent, costUSD string,
) {
	if len(content.input) > 0 {
		attributes.PutStr("gen_ai.input.messages", messagesJSON(content.input))
	}
	if len(content.output) > 0 {
		attributes.PutStr("gen_ai.output.messages", messagesJSON(content.output))
	}
	input, output := content.inputText(), content.outputText()
	switch variant {
	case VariantOTel:
	case VariantLangfuse:
		observationType := [...]string{spanRoleAgent: "agent", spanRoleModel: "generation", spanRoleTool: "tool"}[role]
		attributes.PutStr("langfuse.observation.type", observationType)
		attributes.PutStr("langfuse.session.id", turn.AgentID)
		if role == spanRoleAgent {
			attributes.PutStr("langfuse.trace.name", turn.AgentName)
		}
		if input != "" {
			attributes.PutStr("langfuse.observation.input", input)
		}
		// A model output can hold tool calls as well as text. The flattened text
		// would hide the calls, so a model span leaves the output to
		// gen_ai.output.messages, which Langfuse reads when this is absent.
		if output != "" && role != spanRoleModel {
			attributes.PutStr("langfuse.observation.output", output)
		}
		if costUSD != "" {
			attributes.PutStr("langfuse.observation.cost_details",
				jsonObject(map[string]any{"total": json.Number(costUSD)}))
		}
	case VariantBraintrust:
		spanType := [...]string{spanRoleAgent: "task", spanRoleModel: "llm", spanRoleTool: "tool"}[role]
		attributes.PutStr("braintrust.span_attributes", jsonObject(map[string]any{"type": spanType}))
		attributes.PutStr("braintrust.metadata", jsonObject(map[string]any{
			"agent_id": turn.AgentID, "root_agent_id": turn.RootAgentID, "turn_id": turn.PublicTurnID,
		}))
		if input != "" {
			attributes.PutStr("braintrust.input_json", jsonValue(input))
		}
		if output != "" {
			attributes.PutStr("braintrust.output_json", jsonValue(output))
		}
	case VariantLangSmith:
		runType := [...]string{spanRoleAgent: "chain", spanRoleModel: "llm", spanRoleTool: "tool"}[role]
		attributes.PutStr("langsmith.span.kind", runType)
		attributes.PutStr("langsmith.metadata.thread_id", turn.AgentID)
		if role == spanRoleAgent {
			attributes.PutStr("langsmith.trace.name", turn.AgentName)
		}
		if input != "" {
			attributes.PutStr("gen_ai.prompt", input)
		}
		if output != "" {
			attributes.PutStr("gen_ai.completion", output)
		}
	case VariantTraceRoot:
		spanType := [...]string{spanRoleAgent: "AGENT", spanRoleModel: "LLM", spanRoleTool: "TOOL"}[role]
		attributes.PutStr("traceroot.span.type", spanType)
		attributes.PutStr("traceroot.trace.session_id", turn.AgentID)
		// traceroot reads a reported cost only as a number and otherwise
		// prices the call from its token counts.
		if cost, err := strconv.ParseFloat(costUSD, 64); err == nil && cost >= 0 && !math.IsInf(cost, 1) {
			attributes.PutDouble("llm.cost.total", cost)
		}
	}
}

func jsonObject(value map[string]any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}

func jsonValue(text string) string {
	if json.Valid([]byte(text)) {
		return text
	}
	return jsonString(text)
}

func jsonString(text string) string {
	encoded, err := json.Marshal(text)
	if err != nil {
		return `""`
	}
	return string(encoded)
}
