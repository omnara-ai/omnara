package geminigeneratecontent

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

const skipThoughtSignatureValidator = "skip_thought_signature_validator"

func (p protocol) BuildRequest(ctx context.Context, input model.PrepareInput) (json.RawMessage, error) {
	_ = ctx
	c := p.client
	providerModelSlug := normalizedModelSlug(c.RequestedProviderModelSlug())
	if providerModelSlug == "" {
		return nil, errors.New("gemini-generate-content provider model slug is required")
	}
	supportsTools := c.ModelCapabilities.SupportsTools
	if input.Policy.SupportsTools != nil {
		supportsTools = input.Policy.SupportsTools
	}
	if supportsTools != nil && !*supportsTools && len(input.Context.ToolSpecs) > 0 {
		return nil, errors.New("gemini-generate-content model does not support tools")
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
	contents, err := c.buildContents(
		input.Context,
		input.Policy,
		model.ProviderReplayIdentityForClient(c.ModelProviderConfigID, c),
		supportsReasoning,
	)
	if err != nil {
		return nil, err
	}
	payload := generateContentRequest{
		SystemInstruction: buildSystemInstruction(input.Context),
		Contents:          contents,
		Tools:             buildTools(input.Context.ToolSpecs),
	}
	if len(payload.Tools) > 0 {
		payload.ToolConfig = &toolConfig{
			FunctionCallingConfig: &functionCallingConfig{Mode: "AUTO"},
		}
	}
	generationConfig, err := buildGenerationConfig(
		providerModelSlug,
		options["generationConfig"],
		input.Policy,
		supportsReasoning,
	)
	if err != nil {
		return nil, err
	}
	if len(generationConfig) > 0 {
		payload.GenerationConfig = generationConfig
	}
	ownedFields := []string{
		"systemInstruction",
		"system_instruction",
		"contents",
		"tools",
		"toolConfig",
		"tool_config",
		"generationConfig",
		"generation_config",
	}
	return apivariantbody.MarshalWithAPIVariantOptions(c.APIVariantOptions, payload, ownedFields...)
}

type generateContentRequest struct {
	SystemInstruction *content                   `json:"systemInstruction,omitempty"`
	Contents          []content                  `json:"contents"`
	Tools             []geminiTool               `json:"tools,omitempty"`
	ToolConfig        *toolConfig                `json:"toolConfig,omitempty"`
	GenerationConfig  map[string]json.RawMessage `json:"generationConfig,omitempty"`
}

type geminiRole string

const (
	geminiRoleUser  geminiRole = "user"
	geminiRoleModel geminiRole = "model"
)

type content struct {
	Role  geminiRole `json:"role,omitempty"`
	Parts []any      `json:"parts"`
}

type textPart struct {
	Text string `json:"text"`
}

type functionCallPart struct {
	FunctionCall     functionCallPayload `json:"functionCall"`
	ThoughtSignature string              `json:"thoughtSignature,omitempty"`
}

type functionCallPayload struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

type functionResponsePart struct {
	FunctionResponse functionResponsePayload `json:"functionResponse"`
}

type functionResponsePayload struct {
	ID       string           `json:"id,omitempty"`
	Name     string           `json:"name"`
	Response map[string]any   `json:"response"`
	Parts    []inlineDataPart `json:"parts,omitempty"`
}

type geminiTool struct {
	FunctionDeclarations []functionDeclaration `json:"functionDeclarations"`
}

type functionDeclaration struct {
	Name                 string          `json:"name"`
	Description          string          `json:"description,omitempty"`
	ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema"`
}

type toolConfig struct {
	FunctionCallingConfig *functionCallingConfig `json:"functionCallingConfig,omitempty"`
}

type functionCallingConfig struct {
	Mode string `json:"mode"`
}

func validateToolNames(specs []modelcontext.ToolSpec) error {
	for _, spec := range specs {
		if !toolNamePattern.MatchString(spec.Name) {
			return fmt.Errorf("tool name %q is invalid for gemini-generate-content", spec.Name)
		}
	}
	return nil
}

func buildSystemInstruction(bundle modelcontext.Bundle) *content {
	prompt := modelcontext.ProjectedSystemPrompt(bundle)
	if strings.TrimSpace(prompt) == "" {
		return nil
	}
	return &content{
		Parts: []any{textPart{Text: prompt}},
	}
}

func buildTools(specs []modelcontext.ToolSpec) []geminiTool {
	loaded := modelcontext.LoadedToolSpecs(specs)
	deferred := modelcontext.DeferredToolSpecs(specs)
	capacity := len(loaded)
	if len(deferred) > 0 {
		capacity++
	}
	if capacity == 0 {
		return nil
	}
	declarations := make([]functionDeclaration, 0, capacity)
	for _, spec := range loaded {
		declarations = append(declarations, functionDeclaration{
			Name:                 spec.Name,
			Description:          spec.Description,
			ParametersJSONSchema: toolInputSchema(spec),
		})
	}
	if len(deferred) > 0 {
		declarations = append(declarations, callDeferredToolDeclaration())
	}
	return []geminiTool{{FunctionDeclarations: declarations}}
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
	for _, forbidden := range []string{"generation_config", "system_instruction", "tool_config"} {
		if _, found := options[forbidden]; found {
			return nil, fmt.Errorf("api_variant_options must use camelCase rather than %q", forbidden)
		}
	}
	return options, nil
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
			return nil, errors.New("api_variant_options.generationConfig must be a JSON object")
		}
	}
	for _, forbidden := range []string{"max_output_tokens", "candidate_count", "thinking_config"} {
		if _, found := config[forbidden]; found {
			return nil, fmt.Errorf("api_variant_options.generationConfig must use camelCase rather than %q", forbidden)
		}
	}
	if rawCandidateCount, ok := config["candidateCount"]; ok &&
		!bytes.Equal(bytes.TrimSpace(rawCandidateCount), []byte("null")) {
		var candidateCount int
		if err := json.Unmarshal(rawCandidateCount, &candidateCount); err != nil || candidateCount != 1 {
			return nil, errors.New("api_variant_options.generationConfig.candidateCount must be 1")
		}
	}
	if policy.MaxOutputTokens > 0 {
		encoded, err := json.Marshal(policy.MaxOutputTokens)
		if err != nil {
			return nil, err
		}
		config["maxOutputTokens"] = encoded
	}
	if supportsReasoning {
		thinkingConfig, err := buildThinkingConfig(modelSlug, config["thinkingConfig"], policy.ReasoningEffort)
		if err != nil {
			return nil, err
		}
		if len(thinkingConfig) > 0 {
			encoded, err := json.Marshal(thinkingConfig)
			if err != nil {
				return nil, err
			}
			config["thinkingConfig"] = encoded
		}
	} else {
		delete(config, "thinkingConfig")
	}
	return config, nil
}

func buildThinkingConfig(
	modelSlug string,
	rawExisting json.RawMessage,
	effort string,
) (map[string]json.RawMessage, error) {
	thinking := map[string]json.RawMessage{}
	if raw := bytes.TrimSpace(rawExisting); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		if err := json.Unmarshal(raw, &thinking); err != nil || thinking == nil {
			return nil, errors.New("api_variant_options.generationConfig.thinkingConfig must be a JSON object")
		}
	}
	for _, forbidden := range []string{"thinking_budget", "thinking_level", "include_thoughts"} {
		if _, found := thinking[forbidden]; found {
			return nil, fmt.Errorf(
				"api_variant_options.generationConfig.thinkingConfig must use camelCase rather than %q",
				forbidden,
			)
		}
	}
	effort = strings.ToLower(strings.TrimSpace(effort))
	if effort == "" {
		if isNonThinkingGeminiModel(modelSlug) {
			return thinking, nil
		}
		if _, hasInclude := thinking["includeThoughts"]; !hasInclude {
			thinking["includeThoughts"] = json.RawMessage(`true`)
		}
		return thinking, nil
	}
	if isGemini25Model(modelSlug) {
		delete(thinking, "thinkingLevel")
		budget, err := gemini25ThinkingBudget(modelSlug, effort)
		if err != nil {
			return nil, err
		}
		encodedBudget, err := json.Marshal(budget)
		if err != nil {
			return nil, err
		}
		thinking["thinkingBudget"] = encodedBudget
		if effort == "none" {
			thinking["includeThoughts"] = json.RawMessage(`false`)
		} else {
			thinking["includeThoughts"] = json.RawMessage(`true`)
		}
		return thinking, nil
	}
	delete(thinking, "thinkingBudget")
	level, err := geminiThinkingLevel(modelSlug, effort)
	if err != nil {
		return nil, err
	}
	encodedLevel, err := json.Marshal(level)
	if err != nil {
		return nil, err
	}
	thinking["thinkingLevel"] = encodedLevel
	if effort == "none" {
		thinking["includeThoughts"] = json.RawMessage(`false`)
	} else {
		thinking["includeThoughts"] = json.RawMessage(`true`)
	}
	return thinking, nil
}

func isGemini25Model(slug string) bool {
	name := strings.ToLower(normalizedModelSlug(slug))
	return strings.HasPrefix(name, "gemini-2.5") || strings.Contains(name, "/gemini-2.5")
}

func isNonThinkingGeminiModel(slug string) bool {
	name := strings.ToLower(normalizedModelSlug(slug))
	if strings.Contains(name, "thinking") {
		return false
	}
	return strings.HasPrefix(name, "gemini-1.") || strings.Contains(name, "/gemini-1.") ||
		strings.HasPrefix(name, "gemini-2.0") || strings.Contains(name, "/gemini-2.0") ||
		strings.HasPrefix(name, "gemma") || strings.Contains(name, "/gemma")
}

func needsThoughtSignatureFallback(slug string, supportsReasoning bool) bool {
	if isNonThinkingGeminiModel(slug) || isGemini25Model(slug) {
		return false
	}
	if supportsReasoning {
		return true
	}
	name := strings.ToLower(normalizedModelSlug(slug))
	return strings.HasPrefix(name, "gemini-3") || strings.Contains(name, "/gemini-3") ||
		strings.HasPrefix(name, "gemini-4") || strings.Contains(name, "/gemini-4")
}

func gemini25ThinkingBudget(slug, effort string) (int, error) {
	name := strings.ToLower(normalizedModelSlug(slug))
	isFlash := strings.Contains(name, "flash")
	switch effort {
	case "none":
		if isFlash {
			return 0, nil
		}
		return 1024, nil
	case "minimal":
		return 1024, nil
	case "low":
		return 4096, nil
	case "medium":
		return 12288, nil
	case "high":
		return 24576, nil
	case "xhigh", "max":
		if isFlash {
			return 24576, nil
		}
		return 32768, nil
	default:
		return 0, fmt.Errorf("unsupported gemini-generate-content reasoning effort %q", effort)
	}
}

func geminiThinkingLevel(slug, effort string) (string, error) {
	name := strings.ToLower(normalizedModelSlug(slug))
	isGemini3 := strings.HasPrefix(name, "gemini-3") || strings.Contains(name, "/gemini-3")
	isGemini3Pro := isGemini3 && strings.Contains(name, "pro")
	isGemini4 := strings.HasPrefix(name, "gemini-4") || strings.Contains(name, "/gemini-4")
	isGemini4Carbon := isGemini4 && strings.Contains(name, "carbon")
	isGemini4Neon := isGemini4 && strings.Contains(name, "neon")

	minIsLow := isGemini3Pro || isGemini4Neon
	maxIsHigh := isGemini3 || isGemini4Carbon

	switch effort {
	case "none", "minimal":
		if minIsLow {
			return "LOW", nil
		}
		return "MINIMAL", nil
	case "low":
		return "LOW", nil
	case "medium":
		return "MEDIUM", nil
	case "high":
		return "HIGH", nil
	case "xhigh", "max":
		if maxIsHigh {
			return "HIGH", nil
		}
		return "XHIGH", nil
	default:
		return "", fmt.Errorf("unsupported gemini-generate-content reasoning effort %q", effort)
	}
}

type toolCallRef struct {
	id   string
	name string
}

func (c Client) buildContents(
	bundle modelcontext.Bundle,
	policy model.RequestPolicy,
	replayIdentity modelenvelope.ProviderReplayIdentity,
	supportsReasoning bool,
) ([]content, error) {
	history, err := modelcontext.CanonicalHistory(bundle)
	if err != nil {
		return nil, fmt.Errorf("build gemini-generate-content history: %w", err)
	}
	media := c.renderableMedia(bundle.ResolvedMedia)
	deferredNames := deferredToolNames(bundle.ToolSpecs)
	allowToolResultMedia := c.supportsMultimodalFunctionResponse()
	useSignatureFallback := needsThoughtSignatureFallback(c.ProviderModelSlug, supportsReasoning)

	capacity := len(bundle.Messages) + len(bundle.ToolResults)*2
	if bundle.ContextCheckpoint != nil {
		capacity++
	}
	contents := make([]content, 0, capacity)
	if checkpoint := bundle.ContextCheckpoint; checkpoint != nil {
		contents = appendContentParts(contents, geminiRoleUser, []any{
			textPart{Text: modelcontext.ProjectedCheckpointContent(*checkpoint)},
		})
	}
	for _, entry := range history {
		if entry.Message.Role == modelprotocol.RoleAssistant {
			modelParts, callRefs, buildErr := modelTurnForEntry(
				entry.Message,
				entry.AssistantContent,
				entry.ToolResults,
				replayIdentity,
				policy,
				deferredNames,
				useSignatureFallback,
			)
			if buildErr != nil {
				return nil, buildErr
			}
			if len(modelParts) > 0 {
				contents = appendContentParts(contents, geminiRoleModel, modelParts)
			}
			if len(entry.ToolResults) > 0 {
				responseParts := make([]any, 0, len(entry.ToolResults))
				for _, result := range entry.ToolResults {
					ref, ok := callRefs[result.ProviderCallID]
					if !ok {
						name := result.Name
						if deferredNames[name] {
							name = callDeferredToolName()
						}
						ref = toolCallRef{id: result.ProviderCallID, name: name}
					}
					responseParts = append(responseParts, buildFunctionResponsePart(
						result,
						ref,
						bundle.ToolSpecs,
						media,
						allowToolResultMedia,
					))
				}
				contents = appendContentParts(contents, geminiRoleUser, responseParts)
			}
			continue
		}
		userParts := renderUserContentParts(entry.Message.Content, media)
		if len(userParts) > 0 {
			contents = appendContentParts(contents, geminiRoleUser, userParts)
		}
	}
	if len(contents) > 0 && contents[0].Role == geminiRoleModel {
		contents = append(
			[]content{{Role: geminiRoleUser, Parts: []any{textPart{Text: "Continue."}}}},
			contents...,
		)
	}
	if len(contents) == 0 {
		contents = append(contents, content{
			Role:  geminiRoleUser,
			Parts: []any{textPart{Text: "Continue."}},
		})
	}
	return contents, nil
}

func appendContentParts(contents []content, role geminiRole, parts []any) []content {
	if len(parts) == 0 {
		return contents
	}
	// Append distinct turns rather than mutating the previous content entry so
	// trailing user turns and retry notices preserve the prior prompt prefix.
	return append(contents, content{Role: role, Parts: parts})
}

func renderUserContentParts(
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
				if rendered, ok := geminiMediaPart(resolved); ok {
					if ref := modelcontext.ArtifactPublicID(artifactID); ref != "" {
						out = append(out, textPart{Text: "artifact_id: " + ref})
					}
					out = append(out, rendered)
				}
				continue
			}
			if text := modelcontext.MediaRefText(part); text != "" {
				out = append(out, textPart{Text: text})
			}
			continue
		}
		if text := textFromPart(part, partType); strings.TrimSpace(text) != "" {
			out = append(out, textPart{Text: text})
		}
	}
	return out
}

func buildFunctionResponsePart(
	result modelcontext.ToolResultRef,
	ref toolCallRef,
	specs []modelcontext.ToolSpec,
	media map[string]modelcontext.ResolvedMedia,
	allowInlineMedia bool,
) functionResponsePart {
	if search, ok := modelcontext.ToolSearchResultFromToolResult(result); ok {
		return functionResponsePart{
			FunctionResponse: functionResponsePayload{
				ID:       ref.id,
				Name:     ref.name,
				Response: toolSearchResponseObject(specs, search),
			},
		}
	}
	text, inlineParts := toolResultResponseContent(result.ContentParts, media, allowInlineMedia)
	responseMap := map[string]any{}
	if result.Outcome == executionstore.ToolResultOutcomeFailed {
		if strings.TrimSpace(text) == "" {
			text = "Tool execution failed."
		}
		responseMap["error"] = text
	} else {
		responseMap["output"] = text
	}
	return functionResponsePart{
		FunctionResponse: functionResponsePayload{
			ID:       ref.id,
			Name:     ref.name,
			Response: responseMap,
			Parts:    inlineParts,
		},
	}
}

func toolResultResponseContent(
	raw json.RawMessage,
	media map[string]modelcontext.ResolvedMedia,
	allowInlineMedia bool,
) (string, []inlineDataPart) {
	var parts []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", nil
	}
	var textBuilder strings.Builder
	emitText := func(value string) {
		if textBuilder.Len() > 0 {
			textBuilder.WriteByte('\n')
		}
		textBuilder.WriteString(value)
	}
	var inlineParts []inlineDataPart
	for _, part := range parts {
		partType := jsonFieldText(part["type"])
		if partType == "media_ref" {
			artifactID := jsonFieldText(part["artifact_id"])
			if resolved, ok := media[artifactID]; ok && resolved.Kind != modelcontext.AttachmentKindAudio {
				if rendered, ok := geminiMediaPart(resolved); ok {
					switch typed := rendered.(type) {
					case inlineDataPart:
						if allowInlineMedia {
							if ref := modelcontext.ArtifactPublicID(artifactID); ref != "" {
								emitText("artifact_id: " + ref)
							}
							inlineParts = append(inlineParts, typed)
							continue
						}
					case textPart:
						if ref := modelcontext.ArtifactPublicID(artifactID); ref != "" {
							emitText("artifact_id: " + ref)
						}
						emitText(typed.Text)
						continue
					}
				}
			}
			if text := modelcontext.MediaRefText(part); text != "" {
				emitText(text)
			}
			continue
		}
		if text := textFromPart(part, partType); strings.TrimSpace(text) != "" {
			emitText(text)
		}
	}
	return textBuilder.String(), inlineParts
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

func modelTurnForEntry(
	source modelcontext.Message,
	entries []modelcontext.AssistantContentEntry,
	results []modelcontext.ToolResultRef,
	replayIdentity modelenvelope.ProviderReplayIdentity,
	policy model.RequestPolicy,
	deferredNames map[string]bool,
	useSignatureFallback bool,
) ([]any, map[string]toolCallRef, error) {
	if policy.AllowsProviderReplay(source.Sequence) {
		if parts, callRefs, ok := completeGeminiReplay(
			source,
			entries,
			replayIdentity,
		); ok {
			return parts, callRefs, nil
		}
	}
	parts := make([]any, 0, len(entries))
	callRefs := make(map[string]toolCallRef, len(results))
	firstToolCall := true
	for _, entry := range entries {
		switch entry := entry.(type) {
		case modelcontext.AssistantToolCallEntry:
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
			fcPart := functionCallPart{
				FunctionCall: functionCallPayload{
					ID:   entry.ToolCall.ProviderCallID,
					Name: wireName,
					Args: wireArgs,
				},
			}
			if useSignatureFallback && firstToolCall {
				fcPart.ThoughtSignature = skipThoughtSignatureValidator
			}
			firstToolCall = false
			parts = append(parts, fcPart)
			callRefs[entry.ToolCall.ProviderCallID] = toolCallRef{
				id:   entry.ToolCall.ProviderCallID,
				name: wireName,
			}
		case modelcontext.AssistantBlockEntry:
			raw, err := json.Marshal([]json.RawMessage{entry.Content})
			if err != nil {
				return nil, nil, err
			}
			parts = append(parts, renderUserContentParts(raw, nil)...)
		default:
			return nil, nil, fmt.Errorf("unsupported assistant content entry %T", entry)
		}
	}
	return parts, callRefs, nil
}

func callDeferredToolName() string {
	return callDeferredToolDeclaration().Name
}

type geminiReplaySemantic struct {
	kind       string
	text       string
	callID     string
	name       string
	wireCallID string
	wireName   string
	input      json.RawMessage
}

func completeGeminiReplay(
	source modelcontext.Message,
	entries []modelcontext.AssistantContentEntry,
	target modelenvelope.ProviderReplayIdentity,
) ([]any, map[string]toolCallRef, bool) {
	if !source.ProviderReplaySource.Matches(target) {
		return nil, nil, false
	}
	var rawParts []json.RawMessage
	if err := json.Unmarshal(source.ProviderReplay, &rawParts); err != nil || len(rawParts) == 0 {
		return nil, nil, false
	}
	replayed, ok := geminiReplaySemantics(rawParts)
	if !ok {
		return nil, nil, false
	}
	canonical, ok := canonicalGeminiSemantics(entries)
	if !ok || !sameGeminiSemantics(replayed, canonical) {
		return nil, nil, false
	}
	parts := make([]any, 0, len(rawParts))
	for _, raw := range rawParts {
		parts = append(parts, raw)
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
	return parts, callRefs, true
}

func geminiReplaySemantics(rawParts []json.RawMessage) ([]geminiReplaySemantic, bool) {
	semantics := make([]geminiReplaySemantic, 0, len(rawParts))
	appendTextSemantic := func(kind, text string) {
		if len(semantics) > 0 && semantics[len(semantics)-1].kind == kind {
			semantics[len(semantics)-1].text += text
			return
		}
		semantics = append(semantics, geminiReplaySemantic{kind: kind, text: text})
	}
	for _, raw := range rawParts {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil || len(obj) == 0 {
			return nil, false
		}
		var part responsePart
		if json.Unmarshal(raw, &part) != nil {
			return nil, false
		}
		switch {
		case part.FunctionCall != nil:
			if strings.TrimSpace(part.FunctionCall.Name) == "" {
				return nil, false
			}
			args := part.FunctionCall.Args
			if len(bytes.TrimSpace(args)) == 0 {
				args = json.RawMessage(`{}`)
			}
			if modelenvelope.ValidateToolInput(args) != nil {
				return nil, false
			}
			name, input, _ := unwrapDeferredToolCall(part.FunctionCall.Name, args)
			if modelenvelope.ValidateToolInput(input) != nil {
				return nil, false
			}
			semantics = append(semantics, geminiReplaySemantic{
				kind:       "tool_call",
				callID:     part.FunctionCall.ID,
				name:       name,
				wireCallID: part.FunctionCall.ID,
				wireName:   part.FunctionCall.Name,
				input:      input,
			})
		case part.Thought:
			if part.Text != nil && *part.Text != "" {
				appendTextSemantic("reasoning", *part.Text)
			}
		case part.Text != nil:
			if *part.Text != "" {
				appendTextSemantic("text", *part.Text)
			}
		default:
			// Signature-only and unrecognized provider parts (e.g. executableCode, inlineData)
			// remain opaque in ProviderReplay without discarding signatures for the turn.
		}
	}
	// Strip whitespace-only text semantics to match parseResponse's visible text filtering.
	filtered := semantics[:0]
	for _, entry := range semantics {
		if entry.kind == "text" && strings.TrimSpace(entry.text) == "" {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered, true
}

func canonicalGeminiSemantics(
	entries []modelcontext.AssistantContentEntry,
) ([]geminiReplaySemantic, bool) {
	semantics := make([]geminiReplaySemantic, 0, len(entries))
	for _, entry := range entries {
		switch entry := entry.(type) {
		case modelcontext.AssistantToolCallEntry:
			input := entry.ToolCall.Input
			if modelenvelope.ValidateToolInput(input) != nil {
				return nil, false
			}
			semantics = append(semantics, geminiReplaySemantic{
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
				semantics = append(semantics, geminiReplaySemantic{
					kind: "text",
					text: jsonFieldText(part["text"]),
				})
			case "reasoning":
				semantics = append(semantics, geminiReplaySemantic{
					kind: "reasoning",
					text: jsonFieldText(part["text"]),
				})
			case "media_ref":
				semantics = append(semantics, geminiReplaySemantic{kind: "media"})
			default:
				return nil, false
			}
		default:
			return nil, false
		}
	}
	return semantics, true
}

func sameGeminiSemantics(replayed, canonical []geminiReplaySemantic) bool {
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
			// Gemini 2.x functionCall parts may omit id; when present, it must match.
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
