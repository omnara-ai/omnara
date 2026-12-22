package openairesponses

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/omnara-ai/omnara/internal/jsoncanonical"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

type responsesRole string

const (
	responsesRoleUser      responsesRole = "user"
	responsesRoleAssistant responsesRole = "assistant"
)

func buildInput(
	input model.PrepareInput,
	replayIdentity modelenvelope.ProviderReplayIdentity,
) ([]any, error) {
	bundle, policy := input.Context, input.Policy
	history, err := input.History()
	if err != nil {
		return nil, fmt.Errorf("build openai-responses history: %w", err)
	}
	capacity := len(bundle.Messages) + len(bundle.ToolResults)
	if bundle.ContextCheckpoint != nil {
		capacity++
	}
	items := make([]any, 0, capacity)
	search := responseToolSearch{
		enabled: modelcontext.DeferredToolsEnabled(bundle.ToolSpecs),
		loaded:  make(map[string]bool),
	}
	if checkpoint := bundle.ContextCheckpoint; checkpoint != nil {
		items = append(
			items,
			map[string]any{
				"role":    responsesRoleUser,
				"content": modelcontext.ProjectedCheckpointContent(*checkpoint),
			},
		)
	}
	for _, entry := range history {
		switch entry.Message.Role {
		case modelprotocol.RoleAssistant:
			var replay responseReplay
			replayOK := false
			if policy.AllowsProviderReplay(entry.Message.Sequence) {
				replay, replayOK = completeResponseReplay(entry.Message, entry.AssistantContent, replayIdentity, search)
			}
			if replayOK {
				tokens := 0
				if replay.hasReasoning {
					tokens = modelcontext.ReplayOutput(entry.Message.Usage)
				}
				measured := tokens > 0
				for _, item := range replay.items {
					if measured && !item.providerOnly {
						items = append(items, modelcontext.AccountedValue{Value: item.value, Tokens: tokens})
						tokens = 0
					} else {
						items = append(items, item.value)
					}
				}
			} else {
				items, err = appendCanonicalAssistantResponse(items, entry.AssistantContent, search)
				if err != nil {
					return nil, err
				}
			}
		case modelprotocol.RoleUser:
			items = append(items, map[string]any{
				"role":    responsesRoleUser,
				"content": renderOpenAIContent(entry.UserContent, responsesContentTypeInputText),
			})
		default:
			return nil, fmt.Errorf("unsupported canonical message role %q", entry.Message.Role)
		}
		for _, result := range entry.ToolResults {
			if search.enabled && result.IsNativeToolSearch() {
				var loaded []modelcontext.ToolSearchDefinition
				if result.ToolSearch != nil {
					loaded = result.ToolSearch.Tools
				}
				items = append(items, search.outputItem(result.ProviderCallID, loaded))
				if len(loaded) == 0 {
					items = append(items, map[string]any{
						"role":    responsesRoleUser,
						"content": renderOpenAIContent(result.Blocks, responsesContentTypeInputText),
					})
				}
				continue
			}
			items = append(
				items,
				map[string]any{
					"type":    "function_call_output",
					"call_id": result.ProviderCallID,
					"output":  renderOpenAIContent(result.Blocks, responsesContentTypeInputText),
				},
			)
		}
	}
	return items, nil
}

type responseToolSearch struct {
	enabled bool
	loaded  map[string]bool
}

func (s responseToolSearch) namespace(name string) string {
	if s.loaded[name] {
		return name
	}
	return ""
}

func (s responseToolSearch) replayFunctionCall(raw json.RawMessage, item responsesOutputItem) (any, bool) {
	namespace := s.namespace(item.Name)
	if item.Namespace == namespace {
		return raw, true
	}
	if item.Namespace != "" && item.Namespace != item.Name {
		return nil, false
	}
	var call map[string]json.RawMessage
	if json.Unmarshal(raw, &call) != nil {
		return nil, false
	}
	if namespace == "" {
		delete(call, "namespace")
	} else {
		call["namespace"] = call["name"]
	}
	return call, true
}

func (s responseToolSearch) outputItem(callID string, loaded []modelcontext.ToolSearchDefinition) map[string]any {
	tools := make([]responsesTool, 0, len(loaded))
	for _, definition := range loaded {
		s.loaded[definition.Name] = true
		tools = append(tools, responsesTool{
			Type:         "function",
			Name:         definition.Name,
			Description:  definition.Description,
			Parameters:   definition.InputSchema,
			Strict:       new(false),
			DeferLoading: true,
		})
	}
	return map[string]any{
		"type":      "tool_search_output",
		"execution": "client",
		"call_id":   callID,
		"status":    "completed",
		"tools":     tools,
	}
}

func appendCanonicalAssistantResponse(
	items []any,
	content []modelcontext.AssistantContentEntry,
	search responseToolSearch,
) ([]any, error) {
	pending := make([]modelcontext.ContentBlock, 0, len(content))
	flush := func() {
		if len(pending) == 0 {
			return
		}
		rendered := renderOpenAIContent(pending, responsesContentTypeOutputText)
		if len(rendered) > 0 {
			items = append(items, map[string]any{
				"role":    responsesRoleAssistant,
				"content": rendered,
			})
		}
		pending = pending[:0]
	}
	for _, entry := range content {
		switch entry := entry.(type) {
		case modelcontext.AssistantBlockEntry:
			pending = append(pending, entry.ContentBlock)
		case modelcontext.AssistantToolCallEntry:
			flush()
			if search.enabled && entry.ToolCall.IsNativeToolSearch() {
				items = append(items, map[string]any{
					"type":      "tool_search_call",
					"execution": "client",
					"call_id":   entry.ToolCall.ProviderCallID,
					"status":    "completed",
					"arguments": entry.ToolCall.Input,
				})
				continue
			}
			call := map[string]any{
				"type":      "function_call",
				"call_id":   entry.ToolCall.ProviderCallID,
				"name":      entry.ToolCall.Name,
				"arguments": toolArguments(entry.ToolCall),
			}
			if namespace := search.namespace(entry.ToolCall.Name); namespace != "" {
				call["namespace"] = namespace
			}
			items = append(items, call)
		default:
			return nil, fmt.Errorf("unsupported assistant content entry %T", entry)
		}
	}
	flush()
	return items, nil
}

type responseReplaySemantic struct {
	kind           string
	text           string
	callID         string
	name           string
	arguments      json.RawMessage
	toolSearchItem bool
}

type replayItem struct {
	value        any
	providerOnly bool
}

type responseReplay struct {
	items        []replayItem
	hasReasoning bool
	semantics    []responseReplaySemantic
}

func completeResponseReplay(
	source modelcontext.Message,
	content []modelcontext.AssistantContentEntry,
	target modelenvelope.ProviderReplayIdentity,
	search responseToolSearch,
) (responseReplay, bool) {
	if !source.ProviderReplaySource.Matches(target) {
		return responseReplay{}, false
	}
	var items []json.RawMessage
	if json.Unmarshal(source.ProviderReplay, &items) != nil || len(items) == 0 {
		return responseReplay{}, false
	}
	replayed, ok := parseResponseReplay(search, items)
	if !ok {
		return responseReplay{}, false
	}
	canonical, ok := canonicalResponseSemantics(content, search)
	if !ok || !sameResponseSemantics(replayed.semantics, canonical) {
		return responseReplay{}, false
	}
	return replayed, true
}

func parseResponseReplay(search responseToolSearch, items []json.RawMessage) (responseReplay, bool) {
	parsed := responseReplay{items: make([]replayItem, len(items))}
	semantics := make([]responseReplaySemantic, 0, len(items))
	reasoningNeedsContinuation := false
	for i, raw := range items {
		parsed.items[i].value = raw
		var item responsesOutputItem
		if json.Unmarshal(raw, &item) != nil {
			return responseReplay{}, false
		}
		switch item.Type {
		case "message":
			reasoningNeedsContinuation = false
			for _, content := range item.Content {
				switch content.Type {
				case "output_text", "text":
					if content.Text != "" {
						semantics = append(semantics, responseReplaySemantic{
							kind: "text",
							text: content.Text,
						})
					}
				case "refusal":
					if content.Refusal != "" {
						semantics = append(semantics, responseReplaySemantic{
							kind: "text",
							text: content.Refusal,
						})
					}
				default:
					return responseReplay{}, false
				}
			}
		case "reasoning":
			parsed.hasReasoning = true
			if item.EncryptedContent == "" {
				return responseReplay{}, false
			}
			reasoningNeedsContinuation = true
			if summary := reasoningSummaryText(item); summary != "" {
				semantics = append(semantics, responseReplaySemantic{
					kind: "reasoning",
					text: summary,
				})
			}
		case "function_call":
			if strings.TrimSpace(item.CallID) == "" || strings.TrimSpace(item.Name) == "" ||
				modelenvelope.ValidateToolInput(json.RawMessage(item.Arguments)) != nil {
				return responseReplay{}, false
			}
			call, ok := search.replayFunctionCall(raw, item)
			if !ok {
				return responseReplay{}, false
			}
			parsed.items[i].value = call
			reasoningNeedsContinuation = false
			semantics = append(semantics, responseReplaySemantic{
				kind:      "tool_call",
				callID:    item.CallID,
				name:      item.Name,
				arguments: json.RawMessage(item.Arguments),
			})
		case "tool_search_call":
			if strings.TrimSpace(item.CallID) == "" {
				if !validProviderOnlyResponseItem(item) {
					return responseReplay{}, false
				}
				parsed.items[i].providerOnly = true
				reasoningNeedsContinuation = false
				continue
			}
			arguments := toolSearchCallArguments(raw)
			if modelenvelope.ValidateToolInput(arguments) != nil {
				return responseReplay{}, false
			}
			reasoningNeedsContinuation = false
			semantics = append(semantics, responseReplaySemantic{
				kind:           "tool_call",
				callID:         item.CallID,
				name:           toolcatalog.ToolNameToolSearch,
				arguments:      arguments,
				toolSearchItem: true,
			})
		default:
			parsed.items[i].providerOnly = true
			if !validProviderOnlyResponseItem(item) {
				return responseReplay{}, false
			}
			reasoningNeedsContinuation = false
		}
	}
	if reasoningNeedsContinuation {
		return responseReplay{}, false
	}
	parsed.semantics = semantics
	return parsed, true
}

func validProviderOnlyResponseItem(item responsesOutputItem) bool {
	if item.ID == "" {
		return false
	}
	switch item.Type {
	case "file_search_call",
		"function_call_output",
		"web_search_call",
		"computer_call",
		"computer_call_output",
		"tool_search_call",
		"tool_search_output",
		"compaction",
		"code_interpreter_call",
		"local_shell_call",
		"local_shell_call_output",
		"shell_call",
		"shell_call_output",
		"apply_patch_call",
		"apply_patch_call_output",
		"mcp_call",
		"mcp_list_tools",
		"mcp_approval_request",
		"mcp_approval_response",
		"custom_tool_call",
		"custom_tool_call_output":
		return true
	default:
		return false
	}
}

func canonicalResponseSemantics(
	content []modelcontext.AssistantContentEntry,
	search responseToolSearch,
) ([]responseReplaySemantic, bool) {
	semantics := make([]responseReplaySemantic, 0, len(content))
	for _, entry := range content {
		switch entry := entry.(type) {
		case modelcontext.AssistantToolCallEntry:
			arguments := json.RawMessage(toolArguments(entry.ToolCall))
			if modelenvelope.ValidateToolInput(arguments) != nil {
				return nil, false
			}
			semantics = append(semantics, responseReplaySemantic{
				kind:           "tool_call",
				callID:         entry.ToolCall.ProviderCallID,
				name:           entry.ToolCall.Name,
				arguments:      arguments,
				toolSearchItem: search.enabled && entry.ToolCall.IsNativeToolSearch(),
			})
		case modelcontext.AssistantBlockEntry:
			switch entry.Type {
			case modelcontext.BlockText:
				semantics = append(semantics, responseReplaySemantic{
					kind: "text",
					text: entry.Text,
				})
			case modelcontext.BlockReasoning:
				semantics = append(semantics, responseReplaySemantic{
					kind: "reasoning",
					text: entry.Text,
				})
			case modelcontext.BlockMediaRef:
				return nil, false
			default:
				return nil, false
			}
		default:
			return nil, false
		}
	}
	return semantics, true
}

func sameResponseSemantics(left, right []responseReplaySemantic) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index].kind != right[index].kind ||
			left[index].text != right[index].text ||
			left[index].callID != right[index].callID ||
			left[index].name != right[index].name ||
			left[index].toolSearchItem != right[index].toolSearchItem {
			return false
		}
		if left[index].kind == "tool_call" &&
			!jsoncanonical.Equal(left[index].arguments, right[index].arguments) {
			return false
		}
	}
	return true
}

func toolArguments(result modelcontext.ToolResultRef) string {
	return string(result.Input)
}

func toolSearchCallArguments(raw json.RawMessage) json.RawMessage {
	var item struct {
		Arguments json.RawMessage `json:"arguments"`
	}
	if json.Unmarshal(raw, &item) != nil || len(item.Arguments) == 0 {
		return json.RawMessage(`{}`)
	}
	var encoded string
	if json.Unmarshal(item.Arguments, &encoded) == nil {
		return json.RawMessage(encoded)
	}
	return item.Arguments
}
