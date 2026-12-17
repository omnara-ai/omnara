package geminiinteractions

import (
	"bytes"
	"context"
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

var toolNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.:-]{0,63}$`)

var unsupportedTopLevelOptions = []string{
	"previous_interaction_id",
	"background",
	"response_modalities",
	"response_mime_type",
	"environment",
	"webhook_config",
	"agent",
	"agent_config",
	"continuation_token",
}

func (p protocol) BuildRequest(ctx context.Context, input model.PrepareInput) (json.RawMessage, error) {
	_ = ctx
	c := p.client
	providerModelSlug := normalizedModelSlug(c.RequestedProviderModelSlug())
	if providerModelSlug == "" {
		return nil, errors.New("gemini-interactions provider model slug is required")
	}
	supportsTools := c.ModelCapabilities.SupportsTools
	if input.Policy.SupportsTools != nil {
		supportsTools = input.Policy.SupportsTools
	}
	if supportsTools != nil && !*supportsTools && len(input.Context.ToolSpecs) > 0 {
		return nil, errors.New("gemini-interactions model does not support tools")
	}
	if err := validateToolNames(input.Context.ToolSpecs); err != nil {
		return nil, err
	}
	options, err := decodeAPIVariantOptions(c.APIVariantOptions)
	if err != nil {
		return nil, err
	}
	supportsReasoning := c.ModelCapabilities.SupportsReasoning
	if input.Policy.SupportsReasoning != nil {
		supportsReasoning = *input.Policy.SupportsReasoning
	}
	steps, err := c.buildInputSteps(
		input.Context,
		input.Policy,
		model.ProviderReplayIdentityForClient(c.ModelProviderConfigID, c),
	)
	if err != nil {
		return nil, err
	}
	payload := interactionRequest{
		Model:             providerModelSlug,
		Store:             false,
		SystemInstruction: strings.TrimSpace(modelcontext.ProjectedSystemPrompt(input.Context)),
		Input:             steps,
		Tools:             buildTools(input.Context.ToolSpecs),
	}
	generationConfig, err := buildGenerationConfig(
		providerModelSlug,
		options["generation_config"],
		input.Policy,
		supportsReasoning,
	)
	if err != nil {
		return nil, err
	}
	if len(generationConfig) > 0 {
		payload.GenerationConfig = generationConfig
	}
	ownedFields := append([]string{
		"model",
		"store",
		"stream",
		"system_instruction",
		"input",
		"tools",
		"generation_config",
	}, unsupportedTopLevelOptions...)
	return apivariantbody.MarshalWithAPIVariantOptions(c.APIVariantOptions, payload, ownedFields...)
}

type interactionRequest struct {
	Model             string                     `json:"model"`
	Store             bool                       `json:"store"`
	SystemInstruction string                     `json:"system_instruction,omitempty"`
	Input             []any                      `json:"input"`
	Tools             []interactionTool          `json:"tools,omitempty"`
	GenerationConfig  map[string]json.RawMessage `json:"generation_config,omitempty"`
}

type interactionTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

type userInputStep struct {
	Type    string `json:"type"`
	Content []any  `json:"content"`
}

type modelOutputStep struct {
	Type    string `json:"type"`
	Content []any  `json:"content"`
}

type functionCallStep struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type thoughtStep struct {
	Type      string `json:"type"`
	Signature string `json:"signature"`
}

type functionResultStep struct {
	Type    string `json:"type"`
	CallID  string `json:"call_id"`
	Name    string `json:"name,omitempty"`
	IsError bool   `json:"is_error,omitempty"`
	Result  any    `json:"result"`
}

func validateToolNames(specs []modelcontext.ToolSpec) error {
	for _, spec := range specs {
		if !toolNamePattern.MatchString(spec.Name) {
			return fmt.Errorf("tool name %q is invalid for gemini-interactions", spec.Name)
		}
	}
	return nil
}

func buildTools(specs []modelcontext.ToolSpec) []interactionTool {
	loaded := modelcontext.LoadedToolSpecs(specs)
	deferred := modelcontext.DeferredToolSpecs(specs)
	capacity := len(loaded)
	if len(deferred) > 0 {
		capacity++
	}
	if capacity == 0 {
		return nil
	}
	tools := make([]interactionTool, 0, capacity)
	for _, spec := range loaded {
		tools = append(tools, interactionTool{
			Type:        "function",
			Name:        spec.Name,
			Description: spec.Description,
			Parameters:  toolInputSchema(spec),
		})
	}
	if len(deferred) > 0 {
		tools = append(tools, callDeferredToolDefinition())
	}
	return tools
}

func toolInputSchema(spec modelcontext.ToolSpec) json.RawMessage {
	if len(bytes.TrimSpace(spec.InputSchema)) == 0 {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return spec.InputSchema
}

func decodeAPIVariantOptions(raw json.RawMessage) (map[string]json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	options := map[string]json.RawMessage{}
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return options, nil
	}
	if err := json.Unmarshal(raw, &options); err != nil || options == nil {
		return nil, fmt.Errorf("api_variant_options must be a JSON object: %w", err)
	}
	for _, forbidden := range unsupportedTopLevelOptions {
		if _, found := options[forbidden]; found {
			return nil, fmt.Errorf("api_variant_options.%s is not supported for gemini-interactions", forbidden)
		}
	}
	if raw, found := options["response_format"]; found {
		if err := validateResponseFormat(raw); err != nil {
			return nil, err
		}
	}
	return options, nil
}

func validateResponseFormat(raw json.RawMessage) error {
	raw = bytes.TrimSpace(raw)
	formats := []json.RawMessage{raw}
	if len(raw) > 0 && raw[0] == '[' {
		if err := json.Unmarshal(raw, &formats); err != nil || len(formats) == 0 {
			return errors.New("api_variant_options.response_format must be a non-empty text response format")
		}
	}
	for _, format := range formats {
		var decoded map[string]json.RawMessage
		if json.Unmarshal(format, &decoded) != nil || decoded == nil {
			return errors.New("api_variant_options.response_format entries must be JSON objects")
		}
		if formatType := jsonFieldText(decoded["type"]); formatType != "text" {
			return fmt.Errorf(
				"api_variant_options.response_format type %q is not supported for gemini-interactions; only text is supported",
				formatType,
			)
		}
	}
	return nil
}

func buildGenerationConfig(
	modelSlug string,
	rawExisting json.RawMessage,
	policy model.RequestPolicy,
	supportsReasoning bool,
) (map[string]json.RawMessage, error) {
	config := map[string]json.RawMessage{}
	if raw := bytes.TrimSpace(rawExisting); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		if err := json.Unmarshal(raw, &config); err != nil || config == nil {
			return nil, errors.New("api_variant_options.generation_config must be a JSON object")
		}
	}
	if policy.MaxOutputTokens > 0 {
		encoded, err := json.Marshal(policy.MaxOutputTokens)
		if err != nil {
			return nil, err
		}
		config["max_output_tokens"] = encoded
	} else {
		delete(config, "max_output_tokens")
	}
	if !supportsReasoning {
		delete(config, "thinking_level")
		delete(config, "thinking_summaries")
		return config, nil
	}
	effort := strings.ToLower(strings.TrimSpace(policy.ReasoningEffort))
	if effort == "" {
		if !isNonThinkingGeminiModel(modelSlug) {
			if _, hasSummaries := config["thinking_summaries"]; !hasSummaries {
				config["thinking_summaries"] = json.RawMessage(`"auto"`)
			}
		}
		return config, nil
	}
	if effort == "none" && !thinksByDefault(modelSlug) {
		delete(config, "thinking_level")
		config["thinking_summaries"] = json.RawMessage(`"none"`)
		return config, nil
	}
	level, err := geminiThinkingLevel(modelSlug, effort)
	if err != nil {
		return nil, err
	}
	encodedLevel, err := json.Marshal(level)
	if err != nil {
		return nil, err
	}
	config["thinking_level"] = encodedLevel
	if effort == "none" {
		config["thinking_summaries"] = json.RawMessage(`"none"`)
	} else {
		config["thinking_summaries"] = json.RawMessage(`"auto"`)
	}
	return config, nil
}

type toolCallRef struct {
	id   string
	name string
}

func (c Client) buildInputSteps(
	bundle modelcontext.Bundle,
	policy model.RequestPolicy,
	replayIdentity modelenvelope.ProviderReplayIdentity,
) ([]any, error) {
	history, err := modelcontext.CanonicalHistory(bundle)
	if err != nil {
		return nil, fmt.Errorf("build gemini-interactions history: %w", err)
	}
	media := c.renderableMedia(bundle.ResolvedMedia)
	deferredNames := deferredToolNames(bundle.ToolSpecs)

	capacity := len(bundle.Messages) + len(bundle.ToolResults)*2
	if bundle.ContextCheckpoint != nil {
		capacity++
	}
	steps := make([]any, 0, capacity)
	if checkpoint := bundle.ContextCheckpoint; checkpoint != nil {
		steps = append(steps, userInputStep{
			Type:    "user_input",
			Content: []any{textContent{Type: "text", Text: modelcontext.ProjectedCheckpointContent(*checkpoint)}},
		})
	}
	for _, entry := range history {
		if entry.Message.Role == modelprotocol.RoleAssistant {
			modelSteps, callRefs, buildErr := modelStepsForEntry(
				entry.Message,
				entry.AssistantContent,
				entry.ToolResults,
				replayIdentity,
				policy,
				deferredNames,
			)
			if buildErr != nil {
				return nil, buildErr
			}
			steps = append(steps, modelSteps...)
			for _, result := range entry.ToolResults {
				ref, ok := callRefs[result.ProviderCallID]
				if !ok {
					name := result.Name
					if deferredNames[name] {
						name = callDeferredToolName()
					}
					ref = toolCallRef{id: result.ProviderCallID, name: name}
				}
				steps = append(steps, buildFunctionResultStep(
					result,
					ref,
					bundle.ToolSpecs,
					media,
				))
			}
			continue
		}
		userContent := renderUserContentBlocks(entry.Message.Content, media)
		if len(userContent) > 0 {
			steps = append(steps, userInputStep{
				Type:    "user_input",
				Content: userContent,
			})
		}
	}
	if len(steps) == 0 {
		steps = append(steps, userInputStep{
			Type:    "user_input",
			Content: []any{textContent{Type: "text", Text: "Continue."}},
		})
	}
	return steps, nil
}

func renderUserContentBlocks(
	raw json.RawMessage,
	media map[string]modelcontext.ResolvedMedia,
) []any {
	var parts []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil
	}
	out := make([]any, 0, len(parts))
	for _, part := range parts {
		partType := jsonFieldText(part["type"])
		if partType == "media_ref" {
			artifactID := jsonFieldText(part["artifact_id"])
			if resolved, ok := media[artifactID]; ok {
				if rendered, ok := interactionMediaContent(resolved, false); ok {
					if ref := modelcontext.ArtifactPublicID(artifactID); ref != "" {
						out = append(out, textContent{Type: "text", Text: "artifact_id: " + ref})
					}
					out = append(out, rendered)
					continue
				}
			}
			if text := modelcontext.MediaRefText(part); text != "" {
				out = append(out, textContent{Type: "text", Text: text})
			}
			continue
		}
		if text := textFromPart(part, partType); strings.TrimSpace(text) != "" {
			out = append(out, textContent{Type: "text", Text: text})
		}
	}
	return out
}

func buildFunctionResultStep(
	result modelcontext.ToolResultRef,
	ref toolCallRef,
	specs []modelcontext.ToolSpec,
	media map[string]modelcontext.ResolvedMedia,
) functionResultStep {
	isErr := result.Outcome == executionstore.ToolResultOutcomeFailed
	if search, ok := modelcontext.ToolSearchResultFromToolResult(result); ok {
		return functionResultStep{
			Type:    "function_result",
			CallID:  ref.id,
			Name:    ref.name,
			IsError: isErr,
			Result:  toolSearchResultText(specs, search),
		}
	}
	blocks, textOnly := toolResultBlocks(result.ContentParts, media)
	if len(blocks) == 0 {
		fallback := ""
		if isErr {
			fallback = "Tool execution failed."
		}
		return functionResultStep{
			Type:    "function_result",
			CallID:  ref.id,
			Name:    ref.name,
			IsError: isErr,
			Result:  fallback,
		}
	}
	if textOnly {
		var combined strings.Builder
		for i, block := range blocks {
			if i > 0 {
				combined.WriteByte('\n')
			}
			if textBlock, ok := block.(textContent); ok {
				combined.WriteString(textBlock.Text)
			}
		}
		return functionResultStep{
			Type:    "function_result",
			CallID:  ref.id,
			Name:    ref.name,
			IsError: isErr,
			Result:  combined.String(),
		}
	}
	return functionResultStep{
		Type:    "function_result",
		CallID:  ref.id,
		Name:    ref.name,
		IsError: isErr,
		Result:  blocks,
	}
}

func toolResultBlocks(
	raw json.RawMessage,
	media map[string]modelcontext.ResolvedMedia,
) ([]any, bool) {
	var parts []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, true
	}
	var blocks []any
	textOnly := true
	for _, part := range parts {
		partType := jsonFieldText(part["type"])
		if partType == "media_ref" {
			artifactID := jsonFieldText(part["artifact_id"])
			if resolved, ok := media[artifactID]; ok && resolved.Kind != modelcontext.AttachmentKindAudio {
				if rendered, ok := interactionMediaContent(resolved, true); ok {
					if ref := modelcontext.ArtifactPublicID(artifactID); ref != "" {
						blocks = append(blocks, textContent{Type: "text", Text: "artifact_id: " + ref})
					}
					if _, isText := rendered.(textContent); !isText {
						textOnly = false
					}
					blocks = append(blocks, rendered)
					continue
				}
			}
			if text := modelcontext.MediaRefText(part); text != "" {
				blocks = append(blocks, textContent{Type: "text", Text: text})
			}
			continue
		}
		if text := textFromPart(part, partType); strings.TrimSpace(text) != "" {
			blocks = append(blocks, textContent{Type: "text", Text: text})
		}
	}
	return blocks, textOnly
}

func textFromPart(part map[string]json.RawMessage, partType string) string {
	if partType == "reasoning" {
		return ""
	}
	if text := jsonFieldText(part["text"]); strings.TrimSpace(text) != "" {
		return text
	}
	if partType == "structured_data" {
		if value := part["value"]; len(value) != 0 {
			return modelcontext.StructuredDataText(value)
		}
	}
	switch partType {
	case "status", "error", "summary", "agent_ref", "tool_call_ref", "tool_result_ref", "interaction_ref":
		body, err := json.Marshal(map[string]any{"type": partType, "payload": part})
		if err == nil {
			return modelcontext.StructuredDataText(body)
		}
	}
	return ""
}

func modelStepsForEntry(
	source modelcontext.Message,
	entries []modelcontext.AssistantContentEntry,
	results []modelcontext.ToolResultRef,
	replayIdentity modelenvelope.ProviderReplayIdentity,
	policy model.RequestPolicy,
	deferredNames map[string]bool,
) ([]any, map[string]toolCallRef, error) {
	if policy.AllowsProviderReplay(source.Sequence) {
		if steps, callRefs, ok := completeInteractionsReplay(
			source,
			entries,
			replayIdentity,
		); ok {
			return steps, callRefs, nil
		}
	}
	steps := make([]any, 0, len(entries)+1)
	callRefs := make(map[string]toolCallRef, len(results))
	for _, entry := range entries {
		if _, ok := entry.(modelcontext.AssistantToolCallEntry); ok {
			steps = append(steps, thoughtStep{Type: "thought", Signature: model.GeminiSkipThoughtSignature})
			break
		}
	}
	var pendingOutput []any
	flushModelOutput := func() {
		if len(pendingOutput) == 0 {
			return
		}
		steps = append(steps, modelOutputStep{
			Type:    "model_output",
			Content: pendingOutput,
		})
		pendingOutput = nil
	}
	for _, entry := range entries {
		switch entry := entry.(type) {
		case modelcontext.AssistantToolCallEntry:
			flushModelOutput()
			wireName := entry.ToolCall.Name
			wireArgs := entry.ToolCall.Input
			if deferredNames[wireName] {
				wrapped, err := wrapDeferredToolCall(wireName, wireArgs)
				if err != nil {
					return nil, nil, err
				}
				wireName = callDeferredToolName()
				wireArgs = wrapped
			}
			if len(bytes.TrimSpace(wireArgs)) == 0 {
				wireArgs = json.RawMessage(`{}`)
			}
			steps = append(steps, functionCallStep{
				Type:      "function_call",
				ID:        entry.ToolCall.ProviderCallID,
				Name:      wireName,
				Arguments: wireArgs,
			})
			callRefs[entry.ToolCall.ProviderCallID] = toolCallRef{
				id:   entry.ToolCall.ProviderCallID,
				name: wireName,
			}
		case modelcontext.AssistantBlockEntry:
			raw, err := json.Marshal([]json.RawMessage{entry.Content})
			if err != nil {
				return nil, nil, err
			}
			pendingOutput = append(pendingOutput, renderUserContentBlocks(raw, nil)...)
		default:
			return nil, nil, fmt.Errorf("unsupported assistant content entry %T", entry)
		}
	}
	flushModelOutput()
	return steps, callRefs, nil
}

func callDeferredToolName() string {
	return callDeferredToolDefinition().Name
}

type interactionReplaySemantic struct {
	kind       string
	text       string
	callID     string
	name       string
	wireCallID string
	wireName   string
	input      json.RawMessage
}

func completeInteractionsReplay(
	source modelcontext.Message,
	entries []modelcontext.AssistantContentEntry,
	target modelenvelope.ProviderReplayIdentity,
) ([]any, map[string]toolCallRef, bool) {
	if !interactionsReplayCompatible(source.ProviderReplaySource, target) {
		return nil, nil, false
	}
	var rawSteps []json.RawMessage
	if err := json.Unmarshal(source.ProviderReplay, &rawSteps); err != nil || len(rawSteps) == 0 {
		return nil, nil, false
	}
	replayed, ok := interactionReplaySemantics(rawSteps)
	if !ok {
		return nil, nil, false
	}
	canonical, ok := canonicalInteractionSemantics(entries)
	if !ok || !sameInteractionSemantics(replayed, canonical) {
		return nil, nil, false
	}
	steps := make([]any, 0, len(rawSteps))
	for _, raw := range rawSteps {
		steps = append(steps, raw)
	}
	callRefs := make(map[string]toolCallRef)
	for index := range canonical {
		if canonical[index].kind == "tool_call" {
			callRefs[canonical[index].callID] = toolCallRef{
				id:   replayed[index].wireCallID,
				name: replayed[index].wireName,
			}
		}
	}
	return steps, callRefs, true
}

func interactionsReplayCompatible(source, target modelenvelope.ProviderReplayIdentity) bool {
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

func interactionReplaySemantics(rawSteps []json.RawMessage) ([]interactionReplaySemantic, bool) {
	semantics := make([]interactionReplaySemantic, 0, len(rawSteps))
	appendTextSemantic := func(kind, text string) {
		if len(semantics) > 0 && semantics[len(semantics)-1].kind == kind {
			semantics[len(semantics)-1].text += text
			return
		}
		semantics = append(semantics, interactionReplaySemantic{kind: kind, text: text})
	}
	for _, raw := range rawSteps {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil || len(obj) == 0 {
			return nil, false
		}
		var step responseStep
		if json.Unmarshal(raw, &step) != nil {
			return nil, false
		}
		switch step.Type {
		case "function_call":
			if strings.TrimSpace(step.Name) == "" {
				return nil, false
			}
			args := step.Arguments
			if len(bytes.TrimSpace(args)) == 0 {
				args = json.RawMessage(`{}`)
			}
			if modelenvelope.ValidateToolInput(args) != nil {
				return nil, false
			}
			name, input, _ := unwrapDeferredToolCall(step.Name, args)
			if modelenvelope.ValidateToolInput(input) != nil {
				return nil, false
			}
			semantics = append(semantics, interactionReplaySemantic{
				kind:       "tool_call",
				callID:     step.ID,
				name:       name,
				wireCallID: step.ID,
				wireName:   step.Name,
				input:      input,
			})
		case "thought":
			if summary := thoughtSummaryText(step.Summary); summary != "" {
				appendTextSemantic("reasoning", summary)
			}
		case "model_output":
			for _, block := range step.Content {
				if block.Type == "text" && block.Text != "" {
					appendTextSemantic("text", block.Text)
				}
			}
		default:
			return nil, false
		}
	}
	filtered := semantics[:0]
	for _, entry := range semantics {
		if entry.kind == "text" && strings.TrimSpace(entry.text) == "" {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered, true
}

func canonicalInteractionSemantics(
	entries []modelcontext.AssistantContentEntry,
) ([]interactionReplaySemantic, bool) {
	semantics := make([]interactionReplaySemantic, 0, len(entries))
	for _, entry := range entries {
		switch entry := entry.(type) {
		case modelcontext.AssistantToolCallEntry:
			input := entry.ToolCall.Input
			if modelenvelope.ValidateToolInput(input) != nil {
				return nil, false
			}
			semantics = append(semantics, interactionReplaySemantic{
				kind:   "tool_call",
				callID: entry.ToolCall.ProviderCallID,
				name:   entry.ToolCall.Name,
				input:  input,
			})
		case modelcontext.AssistantBlockEntry:
			var part map[string]json.RawMessage
			if json.Unmarshal(entry.Content, &part) != nil {
				return nil, false
			}
			switch jsonFieldText(part["type"]) {
			case "text":
				semantics = append(semantics, interactionReplaySemantic{
					kind: "text",
					text: jsonFieldText(part["text"]),
				})
			case "reasoning":
				semantics = append(semantics, interactionReplaySemantic{
					kind: "reasoning",
					text: jsonFieldText(part["text"]),
				})
			case "media_ref":
				semantics = append(semantics, interactionReplaySemantic{kind: "media"})
			default:
				return nil, false
			}
		default:
			return nil, false
		}
	}
	return semantics, true
}

func sameInteractionSemantics(replayed, canonical []interactionReplaySemantic) bool {
	if len(replayed) != len(canonical) {
		return false
	}
	for index := range replayed {
		if replayed[index].kind != canonical[index].kind ||
			replayed[index].text != canonical[index].text ||
			replayed[index].name != canonical[index].name {
			return false
		}
		if replayed[index].kind == "tool_call" {
			if replayed[index].callID != "" && replayed[index].callID != canonical[index].callID {
				return false
			}
			if !jsoncanonical.Equal(replayed[index].input, canonical[index].input) {
				return false
			}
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
