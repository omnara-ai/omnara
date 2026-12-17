package anthropicmessages

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/omnara-ai/omnara/internal/jsoncanonical"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/apivariantbody"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

var toolNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func (p protocol) BuildPayload(input model.PrepareInput) (any, error) {
	c := p.client
	providerModelSlug := c.RequestedProviderModelSlug()
	if providerModelSlug == "" {
		return nil, errors.New("anthropic-messages provider model slug is required")
	}
	supportsTools := c.ModelCapabilities.SupportsTools
	if input.Policy.SupportsTools != nil {
		supportsTools = input.Policy.SupportsTools
	}
	if supportsTools != nil && !*supportsTools && len(input.Context.ToolSpecs) > 0 {
		return nil, errors.New("anthropic-messages model does not support tools")
	}
	maxTokens := input.Policy.MaxOutputTokens
	if maxTokens <= 0 {
		return nil, errors.New("anthropic-messages max output tokens are required")
	}
	if err := validateToolNames(input.Context.ToolSpecs); err != nil {
		return nil, err
	}
	control := CacheControlFor(model.PlanPromptCache(
		model.ProviderRoute{
			APIFormat:         modelprotocol.APIFormatAnthropicMessages,
			APIVariant:        c.APIVariant,
			ProviderModelSlug: providerModelSlug,
		},
		input.Context,
		input.Policy.CacheRetention,
	))
	supportsReasoning := c.ModelCapabilities.SupportsReasoning
	if input.Policy.SupportsReasoning != nil {
		supportsReasoning = *input.Policy.SupportsReasoning
	}
	options, err := apivariantbody.Parse(c.APIVariantOptions)
	if err != nil {
		return nil, err
	}
	steering, err := c.effortSteering(input.Policy, options, supportsReasoning)
	if err != nil {
		return nil, err
	}
	messages, err := buildMessages(
		input,
		model.ProviderReplayIdentityForClient(c.ModelProviderConfigID, c),
		control,
		&steering,
	)
	if err != nil {
		return nil, err
	}
	payload := messagesRequest{
		Stream:    true,
		Model:     providerModelSlug,
		MaxTokens: maxTokens,
		System:    systemContent(input.Context, control),
		Messages:  messages.wire,
		Tools:     buildTools(input.Context.ToolSpecs, control, messages.referencedTools),
	}
	if len(payload.Tools) > 0 {
		payload.ToolChoice = map[string]string{"type": "auto"}
	}
	ownedFields := []string{
		"model",
		"stream",
		"max_tokens",
		"system",
		"messages",
		"tools",
		"tool_choice",
	}
	baseURL := c.endpoint().ResolvedBaseURL()
	switch id := input.Context.SafetyIdentifier; {
	case id == "":
	case model.IsAnthropicHost(baseURL):
		payload.Metadata = map[string]string{"user_id": id}
		ownedFields = append(ownedFields, "metadata")
	case model.IsOpenRouterHost(baseURL):
		payload.User = id
		ownedFields = append(ownedFields, "user")
	}
	if supportsReasoning && input.Policy.ReasoningEffort != "" {
		payload.OutputConfig, err = outputConfigWithEffort(options["output_config"], input.Policy.ReasoningEffort)
		if err != nil {
			return nil, err
		}
		ownedFields = append(ownedFields, "output_config")
		thinkingOff, err := thinkingDisabled(options["thinking"])
		if err != nil {
			return nil, err
		}
		if thinkingOff {
			payload.Thinking = map[string]json.RawMessage{"type": json.RawMessage(`"adaptive"`)}
			ownedFields = append(ownedFields, "thinking")
		}
	}
	if c.supportsThinkingBindingControls() {
		thinking := payload.Thinking
		if thinking == nil {
			thinking, err = decodeThinkingConfig(options["thinking"])
			if err != nil {
				return nil, err
			}
			// Spell out the default so the binding policy below applies to it.
			if _, ok := thinking["type"]; !ok && model.ClaudeThinksAdaptivelyByDefault(c.ProviderModelSlug) {
				thinking["type"] = json.RawMessage(`"adaptive"`)
			}
		}
		if dropPrefixMismatchedThinking(thinking) {
			if payload.Thinking == nil {
				ownedFields = append(ownedFields, "thinking")
			}
			payload.Thinking = thinking
		}
	}
	options.Exclude(ownedFields...)
	payload.Options = options
	return payload, nil
}

func (c Client) effortSteering(
	policy model.RequestPolicy,
	options map[string]json.RawMessage,
	supportsReasoning bool,
) (model.EffortSteering, error) {
	if !supportsReasoning || !c.supportsPerMessageEffort() {
		return model.EffortSteering{}, nil
	}
	thinkingType := ""
	if policy.ReasoningEffort != "" {
		off, err := thinkingDisabled(options["thinking"])
		if err != nil {
			return model.EffortSteering{}, err
		}
		if off {
			thinkingType = "adaptive"
		}
	}
	if thinkingType == "" {
		thinking, err := decodeThinkingConfig(options["thinking"])
		if err != nil {
			return model.EffortSteering{}, err
		}
		_ = json.Unmarshal(thinking["type"], &thinkingType)
	}
	// Some models reject an effort change in these modes.
	if thinkingType == "disabled" || thinkingType == "between_tools" {
		return model.EffortSteering{}, nil
	}
	base, err := c.topLevelEffort(policy, options["output_config"])
	if err != nil {
		return model.EffortSteering{}, err
	}
	return model.NewEffortSteering(base, c.ModelCapabilities.SupportedReasoningEfforts), nil
}

func (c Client) topLevelEffort(policy model.RequestPolicy, rawOutputConfig json.RawMessage) (string, error) {
	if policy.ReasoningEffort != "" {
		return policy.ReasoningEffort, nil
	}
	if raw := bytes.TrimSpace(rawOutputConfig); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		var config struct {
			Effort string `json:"effort"`
		}
		if err := json.Unmarshal(raw, &config); err != nil {
			return "", fmt.Errorf("api_variant_options.output_config must be a JSON object: %w", err)
		}
		if config.Effort != "" {
			return config.Effort, nil
		}
	}
	return model.ClaudeDefaultReasoningEffort(c.ProviderModelSlug), nil
}

func outputConfigWithEffort(raw json.RawMessage, effort string) (map[string]json.RawMessage, error) {
	config := map[string]json.RawMessage{}
	if len(raw) > 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if err := json.Unmarshal(raw, &config); err != nil || config == nil {
			return nil, fmt.Errorf("api_variant_options.output_config must be a JSON object")
		}
	}
	encodedEffort, err := json.Marshal(effort)
	if err != nil {
		return nil, err
	}
	config["effort"] = encodedEffort
	return config, nil
}

func thinkingDisabled(raw json.RawMessage) (bool, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return true, nil
	}
	var thinking struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &thinking); err != nil {
		return false, fmt.Errorf("api_variant_options.thinking must be a JSON object: %w", err)
	}
	return thinking.Type == "disabled", nil
}

type messagesRequest struct {
	Options      apivariantbody.Options     `json:",embed"`
	Model        string                     `json:"model"`
	Stream       bool                       `json:"stream"`
	MaxTokens    int                        `json:"max_tokens"`
	System       any                        `json:"system,omitempty"`
	Messages     []message                  `json:"messages"`
	Tools        []any                      `json:"tools,omitempty"`
	ToolChoice   map[string]string          `json:"tool_choice,omitempty"`
	Metadata     map[string]string          `json:"metadata,omitempty"`
	User         string                     `json:"user,omitempty"`
	OutputConfig map[string]json.RawMessage `json:"output_config,omitempty"`
	Thinking     map[string]json.RawMessage `json:"thinking,omitempty"`
}

const prefixMismatchDropBlockBinding = `{"prefix_mismatch_behavior":"drop_block"}`

func decodeThinkingConfig(raw json.RawMessage) (map[string]json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return map[string]json.RawMessage{}, nil
	}
	var thinking map[string]json.RawMessage
	if err := json.Unmarshal(raw, &thinking); err != nil || thinking == nil {
		return nil, errors.New("api_variant_options.thinking must be a JSON object")
	}
	return thinking, nil
}

func dropPrefixMismatchedThinking(thinking map[string]json.RawMessage) bool {
	var thinkingType string
	_ = json.Unmarshal(thinking["type"], &thinkingType)
	if thinkingType != "adaptive" {
		return false
	}
	if _, ok := thinking["block_binding"]; ok {
		return false
	}
	thinking["block_binding"] = json.RawMessage(prefixMismatchDropBlockBinding)
	return true
}

type anthropicRole string

const (
	anthropicRoleUser      anthropicRole = "user"
	anthropicRoleAssistant anthropicRole = "assistant"
	anthropicRoleSystem    anthropicRole = "system"
)

type message struct {
	Role         anthropicRole     `json:"role"`
	Content      any               `json:"content"`
	OutputConfig map[string]string `json:"output_config,omitempty"`
}

type textBlock struct {
	Type         string        `json:"type"`
	Text         string        `json:"text"`
	CacheControl *CacheControl `json:"cache_control,omitempty"`
}

type toolUseBlock struct {
	CacheControl *CacheControl   `json:"cache_control,omitempty"`
	Type         string          `json:"type"`
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Input        json.RawMessage `json:"input"`
}

type toolResultBlock struct {
	CacheControl *CacheControl `json:"cache_control,omitempty"`
	Type         string        `json:"type"`
	ToolUseID    string        `json:"tool_use_id"`
	Content      any           `json:"content"`
	IsError      bool          `json:"is_error,omitempty"`
}

type toolDefinition struct {
	Name         string          `json:"name"`
	Description  string          `json:"description,omitempty"`
	InputSchema  json.RawMessage `json:"input_schema"`
	DeferLoading bool            `json:"defer_loading,omitempty"`
	CacheControl *CacheControl   `json:"cache_control,omitempty"`
}

type toolReferenceBlock struct {
	Type     string `json:"type"`
	ToolName string `json:"tool_name"`
}

func toolReferenceBlocks(
	specs []modelcontext.ToolSpec,
	search modelcontext.ToolSearchResult,
	referenced map[string]bool,
) []any {
	definitions := modelcontext.DeferredToolSearchDefinitions(specs, search)
	blocks := make([]any, 0, len(definitions))
	for _, definition := range definitions {
		referenced[definition.Name] = true
		blocks = append(blocks, toolReferenceBlock{Type: "tool_reference", ToolName: definition.Name})
	}
	return blocks
}

func validateToolNames(specs []modelcontext.ToolSpec) error {
	for _, spec := range specs {
		if !toolNamePattern.MatchString(spec.Name) {
			return fmt.Errorf("tool name %q is invalid for anthropic-messages", spec.Name)
		}
	}
	return nil
}

func systemContent(bundle modelcontext.Bundle, control *CacheControl) any {
	prompt := modelcontext.ProjectedSystemPrompt(bundle)
	if control == nil {
		return prompt
	}
	return []textBlock{{Type: "text", Text: prompt, CacheControl: control}}
}

type requestMessages struct {
	wire            []message
	referencedTools map[string]bool
}

func buildMessages(
	input model.PrepareInput,
	replayIdentity modelenvelope.ProviderReplayIdentity,
	control *CacheControl,
	steering *model.EffortSteering,
) (requestMessages, error) {
	referencedTools := map[string]bool{}
	bundle, policy := input.Context, input.Policy
	history, err := input.History()
	if err != nil {
		return requestMessages{}, fmt.Errorf("build anthropic-messages history: %w", err)
	}
	messageCapacity := len(bundle.Messages) + len(bundle.ToolResults)*2
	if bundle.ContextCheckpoint != nil {
		messageCapacity++
	}
	messages := make([]message, 0, messageCapacity)
	if checkpoint := bundle.ContextCheckpoint; checkpoint != nil {
		block := textBlock{
			Type:         "text",
			Text:         modelcontext.ProjectedCheckpointContent(*checkpoint),
			CacheControl: control,
		}
		messages = appendMessageBlocks(messages, anthropicRoleUser, []any{block})
	}
	usedIDs := map[string]bool{}
	historyAdded := false
	for _, entry := range history {
		if entry.Message.Role == modelprotocol.RoleAssistant {
			assistantBlocks, toolUseIDByCallID, buildErr := assistantTurnForEntry(
				entry.Message,
				entry.AssistantContent,
				entry.ToolResults,
				replayIdentity,
				policy,
				usedIDs,
			)
			if buildErr != nil {
				return requestMessages{}, buildErr
			}
			if len(assistantBlocks) > 0 {
				historyAdded = true
				messages = appendMessageBlocks(
					messages,
					anthropicRoleAssistant,
					assistantBlocks,
				)
			}
			if len(entry.ToolResults) > 0 {
				resultContent := make([]any, 0, len(entry.ToolResults))
				for _, result := range entry.ToolResults {
					content := renderAnthropicContent(result.Blocks)
					if search, ok := result.ToolSearchResult(); ok {
						if references := toolReferenceBlocks(bundle.ToolSpecs, search, referencedTools); len(references) > 0 {
							content = references
						}
					}
					resultContent = append(resultContent, toolResultBlock{
						Type:      "tool_result",
						ToolUseID: toolUseIDByCallID[result.ProviderCallID],
						Content:   content,
						IsError:   result.Outcome == executionstore.ToolResultOutcomeFailed,
					})
				}
				messages = appendMessageBlocks(messages, anthropicRoleUser, resultContent)
				historyAdded = true
			}
			// After the reply and its tool results, so a tool_result still
			// directly follows its tool_use.
			if len(assistantBlocks) > 0 || len(entry.ToolResults) > 0 {
				if effort, ok := steering.Restore(); ok {
					messages = append(messages, effortMessage(effort))
				}
			}
			continue
		}
		blocks := renderAnthropicContent(entry.UserContent)
		if len(blocks) > 0 {
			messages = appendMessageBlocks(messages, anthropicRoleUser, blocks)
			historyAdded = true
		}
		if effort, ok := steering.Lower(entry.ReasoningEffortReduction); ok {
			messages = append(messages, effortMessage(effort))
		}
	}
	return requestMessages{
		wire:            finishMessages(messages, control, historyAdded),
		referencedTools: referencedTools,
	}, nil
}

func finishMessages(messages []message, control *CacheControl, historyAdded bool) []message {
	if historyAdded {
		messages = markLastMessageCacheBreakpoint(messages, control)
	}
	if len(messages) > 0 && messages[0].Role == anthropicRoleAssistant {
		messages = append(
			[]message{{Role: anthropicRoleUser, Content: []any{textBlock{Type: "text", Text: "Continue."}}}},
			messages...)
	}
	if len(messages) == 0 {
		messages = append(
			messages,
			message{Role: anthropicRoleUser, Content: []any{textBlock{Type: "text", Text: "Continue."}}},
		)
	}
	return messages
}

func effortMessage(effort string) message {
	return message{Role: anthropicRoleSystem, Content: []any{}, OutputConfig: map[string]string{"effort": effort}}
}

func markLastMessageCacheBreakpoint(messages []message, control *CacheControl) []message {
	if control == nil {
		return messages
	}
	for index := len(messages) - 1; index >= 0; index-- {
		blocks, ok := messages[index].Content.([]any)
		if !ok {
			continue
		}
		for blockIndex := len(blocks) - 1; blockIndex >= 0; blockIndex-- {
			block, ok := withCacheControl(blocks[blockIndex], control)
			if !ok {
				continue
			}
			blocks[blockIndex] = block
			messages[index].Content = blocks
			return messages
		}
	}
	return messages
}

func withCacheControl(value any, control *CacheControl) (any, bool) {
	switch block := value.(type) {
	case textBlock:
		block.CacheControl = control
		return block, strings.TrimSpace(block.Text) != ""
	case toolResultBlock:
		block.CacheControl = control
		return block, true
	case toolUseBlock:
		block.CacheControl = control
		return block, true
	case mediaBlock:
		block.CacheControl = control
		return block, true
	case modelcontext.AccountedValue:
		marked, ok := withCacheControl(block.Value, control)
		block.Value = marked
		return block, ok
	case json.RawMessage:
		// Preserve provider-only fields on replayed text and tool calls.
		var fields map[string]json.RawMessage
		if json.Unmarshal(block, &fields) != nil {
			return nil, false
		}
		switch jsonFieldText(fields["type"]) {
		case "text":
			if strings.TrimSpace(jsonFieldText(fields["text"])) == "" {
				return nil, false
			}
		case "tool_use":
		default:
			return nil, false
		}
		encoded, err := json.Marshal(control)
		if err != nil {
			return nil, false
		}
		fields["cache_control"] = encoded
		return fields, true
	default:
		return nil, false
	}
}

func appendMessageBlocks(messages []message, role anthropicRole, blocks []any) []message {
	if len(messages) > 0 && messages[len(messages)-1].Role == role {
		if existing, ok := messages[len(messages)-1].Content.([]any); ok {
			messages[len(messages)-1].Content = append(existing, blocks...)
			return messages
		}
	}
	return append(messages, message{Role: role, Content: append([]any(nil), blocks...)})
}

func renderAnthropicContent(parts []modelcontext.ContentBlock) []any {
	blocks := make([]any, 0, len(parts))
	for _, part := range parts {
		if part.Media != nil {
			if block, ok := anthropicMediaBlock(*part.Media); ok {
				if ref := modelcontext.ArtifactPublicID(part.ArtifactID); ref != "" {
					blocks = append(blocks, textBlock{Type: "text", Text: "artifact_id: " + ref})
				}
				blocks = append(blocks, block)
				continue
			}
		}
		if text := part.VisibleText(); text != "" {
			blocks = append(blocks, textBlock{Type: "text", Text: text})
		}
	}
	return blocks
}

func assistantTurnForEntry(
	source modelcontext.Message,
	content []modelcontext.AssistantContentEntry,
	group []modelcontext.HistoryToolResult,
	replayIdentity modelenvelope.ProviderReplayIdentity,
	policy model.RequestPolicy,
	usedIDs map[string]bool,
) ([]any, map[string]string, error) {
	if policy.AllowsProviderReplay(source.Sequence) {
		if blocks, replay, ok := completeAnthropicReplay(
			source,
			content,
			replayIdentity,
			usedIDs,
		); ok {
			// Claude can accept another model's signed blocks even when its
			// tokenizer or thinking retention differs from the source.
			if replay.hasThinking && source.ProviderReplaySource.Matches(replayIdentity) {
				if tokens := modelcontext.ReplayOutput(source.Usage); tokens > 0 {
					for i, block := range blocks {
						blocks[i] = modelcontext.AccountedValue{Value: block, Tokens: tokens}
						tokens = 0
					}
				}
			}
			return blocks, replay.toolUseIDs, nil
		}
	}
	blocks := make([]any, 0, len(content))
	toolUseIDs := make(map[string]string, len(group))
	for _, entry := range content {
		switch entry := entry.(type) {
		case modelcontext.AssistantToolCallEntry:
			id := anthropicToolUseID(entry.ToolCall, usedIDs)
			blocks = append(blocks, rebuiltToolUse(entry.ToolCall, id))
			toolUseIDs[entry.ToolCall.ProviderCallID] = id
		case modelcontext.AssistantBlockEntry:
			if text := entry.VisibleText(); text != "" {
				blocks = append(blocks, textBlock{Type: "text", Text: text})
			}
		default:
			return nil, nil, fmt.Errorf("unsupported assistant content entry %T", entry)
		}
	}
	return blocks, toolUseIDs, nil
}

func completeAnthropicReplay(
	source modelcontext.Message,
	content []modelcontext.AssistantContentEntry,
	target modelenvelope.ProviderReplayIdentity,
	usedIDs map[string]bool,
) ([]any, anthropicReplayDetails, bool) {
	if !anthropicReplayCompatible(source.ProviderReplaySource, target) {
		return nil, anthropicReplayDetails{}, false
	}
	var rawBlocks []json.RawMessage
	if err := json.Unmarshal(source.ProviderReplay, &rawBlocks); err != nil || len(rawBlocks) == 0 {
		return nil, anthropicReplayDetails{}, false
	}
	replayed, ok := anthropicReplaySemantics(rawBlocks, usedIDs)
	if !ok {
		return nil, anthropicReplayDetails{}, false
	}
	canonical, ok := canonicalAnthropicSemantics(content)
	if !ok || !sameAnthropicSemantics(replayed.semantics, canonical) {
		return nil, anthropicReplayDetails{}, false
	}
	blocks := make([]any, 0, len(rawBlocks))
	for _, raw := range rawBlocks {
		blocks = append(blocks, raw)
	}
	for id := range replayed.toolUseIDs {
		usedIDs[id] = true
	}
	return blocks, replayed, true
}

func anthropicReplayCompatible(source, target modelenvelope.ProviderReplayIdentity) bool {
	if source.Matches(target) {
		return true
	}
	sameModel := target
	sameModel.RequestedProviderModelSlug = source.RequestedProviderModelSlug
	return source.Matches(sameModel) && model.ProviderReplaySlugsCompatible(
		source.APIFormat,
		source.RequestedProviderModelSlug,
		target.RequestedProviderModelSlug,
	)
}

type anthropicReplaySemantic struct {
	kind   string
	text   string
	callID string
	name   string
	input  json.RawMessage
}

type anthropicReplayDetails struct {
	semantics   []anthropicReplaySemantic
	toolUseIDs  map[string]string
	hasThinking bool
}

func anthropicReplaySemantics(
	rawBlocks []json.RawMessage,
	usedIDs map[string]bool,
) (anthropicReplayDetails, bool) {
	semantics := make([]anthropicReplaySemantic, 0, len(rawBlocks))
	toolUseIDs := make(map[string]string)
	hasThinking := false
	for _, raw := range rawBlocks {
		var block contentBlock
		if json.Unmarshal(raw, &block) != nil {
			return anthropicReplayDetails{}, false
		}
		switch block.Type {
		case "text":
			if strings.TrimSpace(block.Text) != "" {
				semantics = append(semantics, anthropicReplaySemantic{
					kind: "text",
					text: block.Text,
				})
			}
		case "thinking":
			if block.Signature == "" {
				return anthropicReplayDetails{}, false
			}
			hasThinking = true
			if block.Thinking != "" {
				semantics = append(semantics, anthropicReplaySemantic{
					kind: "reasoning",
					text: block.Thinking,
				})
			}
		case "redacted_thinking":
			if block.Data == "" {
				return anthropicReplayDetails{}, false
			}
			hasThinking = true
		case "tool_use":
			if block.ID == "" || block.Name == "" || usedIDs[block.ID] ||
				modelenvelope.ValidateToolInput(block.Input) != nil {
				return anthropicReplayDetails{}, false
			}
			if _, duplicate := toolUseIDs[block.ID]; duplicate {
				return anthropicReplayDetails{}, false
			}
			toolUseIDs[block.ID] = block.ID
			semantics = append(semantics, anthropicReplaySemantic{
				kind:   "tool_call",
				callID: block.ID,
				name:   block.Name,
				input:  block.Input,
			})
		default:
			return anthropicReplayDetails{}, false
		}
	}
	return anthropicReplayDetails{semantics: semantics, toolUseIDs: toolUseIDs, hasThinking: hasThinking}, true
}

func canonicalAnthropicSemantics(
	content []modelcontext.AssistantContentEntry,
) ([]anthropicReplaySemantic, bool) {
	semantics := make([]anthropicReplaySemantic, 0, len(content))
	for _, entry := range content {
		switch entry := entry.(type) {
		case modelcontext.AssistantToolCallEntry:
			input := entry.ToolCall.Input
			if modelenvelope.ValidateToolInput(input) != nil {
				return nil, false
			}
			semantics = append(semantics, anthropicReplaySemantic{
				kind:   "tool_call",
				callID: entry.ToolCall.ProviderCallID,
				name:   entry.ToolCall.Name,
				input:  input,
			})
		case modelcontext.AssistantBlockEntry:
			switch entry.Type {
			case modelcontext.BlockText:
				semantics = append(semantics, anthropicReplaySemantic{
					kind: "text",
					text: entry.Text,
				})
			case modelcontext.BlockReasoning:
				semantics = append(semantics, anthropicReplaySemantic{
					kind: "reasoning",
					text: entry.Text,
				})
			case modelcontext.BlockMediaRef:
				semantics = append(semantics, anthropicReplaySemantic{kind: "media"})
			default:
				return nil, false
			}
		default:
			return nil, false
		}
	}
	return semantics, true
}

func sameAnthropicSemantics(left, right []anthropicReplaySemantic) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index].kind != right[index].kind ||
			left[index].text != right[index].text ||
			left[index].callID != right[index].callID ||
			left[index].name != right[index].name {
			return false
		}
		if left[index].kind == "tool_call" &&
			!jsoncanonical.Equal(left[index].input, right[index].input) {
			return false
		}
	}
	return true
}

func jsonFieldText(raw json.RawMessage) string {
	var value string
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value
}

func rebuiltToolUse(result modelcontext.ToolResultRef, id string) toolUseBlock {
	return toolUseBlock{
		Type:  "tool_use",
		ID:    id,
		Name:  result.Name,
		Input: result.Input,
	}
}

func anthropicToolUseID(result modelcontext.ToolResultRef, used map[string]bool) string {
	providerCallID := result.ProviderCallID
	base := sanitizeID(result.ModelCallContextID + "_" + providerCallID)
	if base == "" {
		base = sanitizeID(result.ToolCallID)
	}
	if base == "" {
		base = "toolu"
	}
	sum := sha256.Sum256([]byte(
		result.ModelCallContextID + ":" +
			result.ToolCallID + ":" +
			providerCallID,
	))
	suffix := hex.EncodeToString(sum[:])[:8]
	maxBase := 64 - len(suffix) - 1
	if len(base) > maxBase {
		base = base[:maxBase]
	}
	id := base + "_" + suffix
	for index := 1; used[id]; index++ {
		extra := fmt.Sprintf("_%d", index)
		maxBase = 64 - len(suffix) - len(extra) - 1
		if len(base) > maxBase {
			base = base[:maxBase]
		}
		id = base + "_" + suffix + extra
	}
	used[id] = true
	return id
}

func sanitizeID(value string) string {
	var b strings.Builder
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		}
	}
	return b.String()
}

func buildTools(specs []modelcontext.ToolSpec, control *CacheControl, referenced map[string]bool) []any {
	loaded := modelcontext.LoadedToolSpecs(specs)
	deferred := modelcontext.DeferredToolSpecs(specs)
	tools := make([]any, 0, len(specs))
	for index, spec := range loaded {
		def := toolDefinition{Name: spec.Name, Description: spec.Description, InputSchema: toolInputSchema(spec)}
		if index == len(loaded)-1 && control != nil {
			def.CacheControl = control
		}
		tools = append(tools, def)
	}
	for _, spec := range deferred {
		def := toolDefinition{
			Name:         spec.Name,
			Description:  spec.Description,
			InputSchema:  toolInputSchema(spec),
			DeferLoading: true,
		}
		if referenced[spec.Name] {
			tools = append(tools, def)
		} else {
			tools = append(tools, modelcontext.AccountedValue{Value: def})
		}
	}
	return tools
}

func toolInputSchema(spec modelcontext.ToolSpec) json.RawMessage {
	if len(spec.InputSchema) == 0 {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return spec.InputSchema
}
