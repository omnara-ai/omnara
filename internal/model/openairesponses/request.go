package openairesponses

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/apivariantbody"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

func (p protocol) BuildPayload(input model.PrepareInput) (any, error) {
	c := p.client
	if c.ProviderModelSlug == "" {
		return nil, errors.New("openai-responses provider model slug is required")
	}
	supportsTools := c.ModelCapabilities.SupportsTools
	if input.Policy.SupportsTools != nil {
		supportsTools = input.Policy.SupportsTools
	}
	if supportsTools != nil && !*supportsTools && len(input.Context.ToolSpecs) > 0 {
		return nil, errors.New("openai-responses model does not support tools")
	}
	if err := validateToolResultProviderCallIDs(input.Context.ToolResults); err != nil {
		return nil, err
	}
	options, err := apivariantbody.Parse(c.APIVariantOptions)
	if err != nil {
		return nil, err
	}
	payload := responsesRequest{
		Stream:       true,
		Model:        c.ProviderModelSlug,
		Instructions: modelcontext.ProjectedSystemPrompt(input.Context),
		Tools:        buildTools(input.Context.ToolSpecs),
	}
	if len(payload.Tools) > 0 {
		payload.ToolChoice = "auto"
		payload.ParallelToolCalls = true
	}
	supportsReasoning := c.ModelCapabilities.SupportsReasoning
	if input.Policy.SupportsReasoning != nil {
		supportsReasoning = *input.Policy.SupportsReasoning
	}
	if supportsReasoning {
		payload.Include = []string{"reasoning.encrypted_content"}
		if raw := options["reasoning"]; raw != nil {
			if err := json.Unmarshal(raw, &payload.Reasoning); err != nil {
				return nil, fmt.Errorf("api_variant_options.reasoning must be an object: %w", err)
			}
		}
		if input.Policy.ReasoningEffort != "" {
			if payload.Reasoning == nil {
				payload.Reasoning = &responsesReasoning{}
			}
			// OpenRouter accepts either a reasoning budget or an effort level.
			delete(payload.Reasoning.Options, "max_tokens")
			payload.Reasoning.Effort = input.Policy.ReasoningEffort
		}
	}
	baseURL := c.endpoint().ResolvedBaseURL()
	payload.Input, err = buildInput(input, model.ProviderReplayIdentityForClient(c.ModelProviderConfigID, c))
	if err != nil {
		return nil, err
	}
	if input.Policy.MaxOutputTokens > 0 {
		payload.MaxOutputTokens = input.Policy.MaxOutputTokens
	}
	plan := model.PlanPromptCache(
		model.ProviderRoute{
			APIFormat:  modelprotocol.APIFormatOpenAIResponses,
			APIVariant: c.ModelAPIVariant(),
			BaseURL:    baseURL,
		},
		input.Context,
		input.Policy.CacheRetention,
	)
	if options["store"] == nil {
		payload.Store = new(false)
	}
	if options["prompt_cache_key"] == nil {
		payload.PromptCacheKey = plan.ConversationKey
	}
	ownedFields := responsesOwnedFields(supportsReasoning)
	if input.Context.SafetyIdentifier != "" && (model.IsOpenAIHost(baseURL) || model.IsOpenRouterHost(baseURL)) {
		payload.SafetyIdentifier = input.Context.SafetyIdentifier
		ownedFields = append(ownedFields, "safety_identifier")
	}
	options.Exclude(ownedFields...)
	payload.Options = options
	return payload, nil
}

func responsesOwnedFields(supportsReasoning bool) []string {
	fields := []string{
		"model",
		"stream",
		"instructions",
		"input",
		"tools",
		"tool_choice",
		"parallel_tool_calls",
		"max_output_tokens",
	}
	if supportsReasoning {
		fields = append(fields, "include", "reasoning")
	}
	return fields
}

func validateToolResultProviderCallIDs(results []modelcontext.ToolResultRef) error {
	for _, result := range results {
		if result.ProviderCallID == "" {
			return fmt.Errorf("tool result %s is missing provider call id", result.DurableID)
		}
	}
	return nil
}

type responsesRequest struct {
	Options           apivariantbody.Options `json:",embed"`
	Model             string                 `json:"model"`
	Stream            bool                   `json:"stream"`
	Instructions      string                 `json:"instructions,omitempty"`
	Input             []any                  `json:"input"`
	Tools             []responsesTool        `json:"tools,omitempty"`
	ToolChoice        string                 `json:"tool_choice,omitempty"`
	ParallelToolCalls bool                   `json:"parallel_tool_calls,omitempty"`
	MaxOutputTokens   int                    `json:"max_output_tokens,omitempty"`
	PromptCacheKey    string                 `json:"prompt_cache_key,omitempty"`
	SafetyIdentifier  string                 `json:"safety_identifier,omitempty"`
	Include           []string               `json:"include,omitempty"`
	Reasoning         *responsesReasoning    `json:"reasoning,omitempty"`
	Store             *bool                  `json:"store,omitempty"`
}

type responsesReasoning struct {
	Effort  string                 `json:"effort,omitempty"`
	Options apivariantbody.Options `json:",embed"`
}

type responsesTool struct {
	Type         string          `json:"type"`
	Name         string          `json:"name,omitempty"`
	Description  string          `json:"description,omitempty"`
	Parameters   json.RawMessage `json:"parameters"`
	Strict       *bool           `json:"strict,omitempty"`
	Execution    string          `json:"execution,omitempty"`
	DeferLoading bool            `json:"defer_loading,omitempty"`
}

func buildTools(specs []modelcontext.ToolSpec) []responsesTool {
	clientToolSearch := modelcontext.DeferredToolsEnabled(specs)
	var tools []responsesTool
	for _, spec := range specs {
		// Search runs locally. Even a deferred top-level function exposes its
		// name and description, so only send matches in tool_search_output.
		if spec.Deferred {
			continue
		}
		if clientToolSearch && spec.Name == toolcatalog.ToolNameToolSearch {
			tools = append(tools, responsesTool{
				Type:        "tool_search",
				Execution:   "client",
				Description: spec.Description,
				Parameters:  toolParameters(spec),
			})
			continue
		}
		tools = append(tools, responsesTool{
			Type:        "function",
			Name:        spec.Name,
			Description: spec.Description,
			Parameters:  toolParameters(spec),
			Strict:      new(false),
		})
	}
	return tools
}

func toolParameters(spec modelcontext.ToolSpec) json.RawMessage {
	if len(spec.InputSchema) == 0 {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return spec.InputSchema
}
