package modelprovider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/omnara-ai/omnara/internal/model/anthropicmessages"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
)

type DiscoveredModel struct {
	Slug                      string
	DisplayName               string
	ContextWindowTokens       *int
	MaxOutputTokens           *int
	SupportsReasoning         *bool
	SupportedReasoningEfforts []string
	Pricing                   *DiscoveredModelPricing
}

type DiscoveredModelPricing struct {
	InputUSDPerMillion           string
	CacheReadInputUSDPerMillion  string
	CacheWriteInputUSDPerMillion string
	OutputUSDPerMillion          string
}

type DiscoverFunc func(
	ctx context.Context,
	providerConfig modelstore.ModelProviderConfigRecord,
	apiKey string,
	headers map[string]string,
) ([]DiscoveredModel, error)

const (
	discoveryRequestTimeout  = 10 * time.Second
	discoveryMaxResponseSize = 1024 * 1024
	discoveryPageLimit       = "1000"
)

func discoverModels(
	ctx context.Context,
	client *http.Client,
	providerConfig modelstore.ModelProviderConfigRecord,
	apiKey string,
	headers map[string]string,
) ([]DiscoveredModel, error) {
	auth, err := routeAuthForProviderConfig(providerConfig, apiKey)
	if err != nil {
		return nil, err
	}
	endpoint := providerConfig.BedrockEndpoint()
	defaultVariant := providerConfig.APIVariant == modelprotocol.APIVariantDefault
	mantle := defaultVariant && endpoint.Service == "bedrock-mantle"
	bedrock := providerConfig.APIVariant == modelprotocol.APIVariantBedrock
	gateway := endpoint.GatewayPrefix != "" && (defaultVariant || bedrock)
	manualBedrock := bedrock && !gateway
	headerAuth, ok := auth.(route.HeaderAuth)
	if manualBedrock ||
		(mantle && ok && strings.EqualFold(headerAuth.Header, "x-api-key")) {
		auth = route.BearerToken{Token: apiKey}
	} else if providerConfig.APIFormat == modelprotocol.APIFormatAnthropicMessages {
		auth = route.Chain{auth, route.Headers{"Anthropic-Version": anthropicmessages.APIVersion}}
	}
	if len(headers) > 0 {
		auth = route.Chain{route.Headers(headers), auth}
	}
	ctx, cancel := context.WithTimeout(ctx, discoveryRequestTimeout)
	defer cancel()
	if providerConfig.APIFormat == modelprotocol.APIFormatGeminiGenerateContent {
		return discoverGeminiModels(ctx, client, providerConfig.BaseURL, auth)
	}
	if providerConfig.APIVariant == modelprotocol.APIVariantOpenRouter {
		body, err := getDiscoveryEndpoint(
			ctx, client, providerConfig.BaseURL, "/key", "OpenRouter key endpoint",
			auth, discoveryMaxResponseSize,
		)
		if err != nil {
			return nil, err
		}
		var decoded struct {
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(body, &decoded); err != nil || !jsonObject(decoded.Data) {
			return nil, errors.New("OpenRouter key endpoint returned an unrecognized response")
		}
	}
	modelsBaseURL := providerConfig.BaseURL
	modelsPath := "/models"
	switch {
	case manualBedrock || mantle:
		parsed, err := url.Parse(modelsBaseURL)
		if err != nil {
			return nil, err
		}
		parsed.Path = "/v1"
		modelsBaseURL = parsed.String()
	case gateway:
		operation := modelstore.DefaultModelProviderEndpointPath(providerConfig.APIFormat)
		if base, ok := strings.CutSuffix(modelsBaseURL+providerConfig.EndpointPath, operation); ok {
			modelsBaseURL = base
		}
	case providerConfig.APIFormat == modelprotocol.APIFormatAnthropicMessages:
		modelsPath += "?limit=" + discoveryPageLimit
	}
	entries, err := fetchModelEntries(
		ctx, client, modelsBaseURL, modelsPath, "models endpoint",
		auth, discoveryMaxResponseSize,
	)
	if err != nil {
		return nil, err
	}
	if manualBedrock {
		return nil, nil
	}
	type rankedModel struct {
		model     DiscoveredModel
		createdAt int64
	}
	ranked := make([]rankedModel, 0, len(entries))
	for _, entry := range entries {
		entry.ID = strings.TrimSpace(entry.ID)
		if entry.ID == "" || !entry.supportsTextAndTools(mantle || gateway) {
			continue
		}
		if mantle {
			var status string
			if len(entry.Status) > 0 && json.Unmarshal(entry.Status, &status) == nil && status == "unavailable" {
				continue
			}
		}
		contextWindowTokens := entry.contextWindowTokens()
		maxOutputTokens := clampedMaxOutput(contextWindowTokens, entry.maxOutputTokens())
		displayName := entry.DisplayName
		if displayName == "" {
			displayName = entry.Name
		}
		supportsReasoning, reasoningEfforts := entry.reasoning()
		if providerConfig.APIFormat == modelprotocol.APIFormatAnthropicMessages {
			supportsReasoning, reasoningEfforts = entry.anthropicReasoning(supportsReasoning)
		}
		ranked = append(ranked, rankedModel{
			model: DiscoveredModel{
				Slug:                      entry.ID,
				DisplayName:               displayName,
				ContextWindowTokens:       contextWindowTokens,
				MaxOutputTokens:           maxOutputTokens,
				SupportsReasoning:         supportsReasoning,
				SupportedReasoningEfforts: reasoningEfforts,
				Pricing:                   entry.pricing(),
			},
			createdAt: entry.createdAtUnix(),
		})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		return ranked[i].createdAt > ranked[j].createdAt
	})
	models := make([]DiscoveredModel, 0, len(ranked))
	seenSlugs := make(map[string]struct{}, len(ranked))
	for _, entry := range ranked {
		if _, seen := seenSlugs[entry.model.Slug]; seen {
			continue
		}
		seenSlugs[entry.model.Slug] = struct{}{}
		models = append(models, entry.model)
	}
	return models, nil
}

func discoverGeminiModels(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	auth route.Auth,
) ([]DiscoveredModel, error) {
	const maxGeminiDiscoveryPages = 20
	var (
		models     []DiscoveredModel
		seenSlugs  = make(map[string]struct{})
		seenTokens = make(map[string]struct{})
		pageToken  string
	)
	for range maxGeminiDiscoveryPages {
		path := "/models?pageSize=" + discoveryPageLimit
		if pageToken != "" {
			path += "&pageToken=" + url.QueryEscape(pageToken)
		}
		body, err := getDiscoveryEndpoint(
			ctx, client, baseURL, path, "models endpoint",
			auth, discoveryMaxResponseSize,
		)
		if err != nil {
			return nil, err
		}
		var decoded struct {
			Models        []geminiDiscoveredModel `json:"models"`
			NextPageToken string                  `json:"nextPageToken"`
		}
		if err := json.Unmarshal(body, &decoded); err != nil || decoded.Models == nil {
			return nil, errors.New("models endpoint returned an unrecognized response")
		}
		for _, entry := range decoded.Models {
			if !slices.Contains(entry.SupportedGenerationMethods, "generateContent") {
				continue
			}
			slug := strings.TrimPrefix(strings.TrimSpace(entry.Name), "models/")
			if slug == "" {
				slug = strings.TrimSpace(entry.BaseModelID)
			}
			if slug == "" || !geminiModelSupportsChat(slug) {
				continue
			}
			if _, seen := seenSlugs[slug]; seen {
				continue
			}
			seenSlugs[slug] = struct{}{}
			var contextWindowTokens *int
			if entry.InputTokenLimit >= 2 && entry.InputTokenLimit <= math.MaxInt32 {
				value := entry.InputTokenLimit
				contextWindowTokens = &value
			}
			var rawMaxOutput *int
			if entry.OutputTokenLimit > 0 && entry.OutputTokenLimit <= math.MaxInt32 {
				value := entry.OutputTokenLimit
				rawMaxOutput = &value
			}
			maxOutputTokens := clampedMaxOutput(contextWindowTokens, rawMaxOutput)
			displayName := strings.TrimSpace(entry.DisplayName)
			if displayName == "" {
				displayName = slug
			}
			var supportsReasoning *bool
			var reasoningEfforts []string
			if entry.Thinking != nil {
				value := *entry.Thinking
				supportsReasoning = &value
				if value {
					reasoningEfforts = geminiSupportedReasoningEfforts(slug)
				}
			}
			models = append(models, DiscoveredModel{
				Slug:                      slug,
				DisplayName:               displayName,
				ContextWindowTokens:       contextWindowTokens,
				MaxOutputTokens:           maxOutputTokens,
				SupportsReasoning:         supportsReasoning,
				SupportedReasoningEfforts: reasoningEfforts,
			})
		}
		nextPageToken := strings.TrimSpace(decoded.NextPageToken)
		if nextPageToken == "" {
			return models, nil
		}
		if _, repeated := seenTokens[nextPageToken]; repeated {
			return nil, errors.New("models endpoint returned a repeated pagination token")
		}
		seenTokens[nextPageToken] = struct{}{}
		pageToken = nextPageToken
	}
	return nil, errors.New("models endpoint exceeded the maximum number of discovery pages")
}

type geminiDiscoveredModel struct {
	Name                       string   `json:"name"`
	BaseModelID                string   `json:"baseModelId"`
	DisplayName                string   `json:"displayName"`
	InputTokenLimit            int      `json:"inputTokenLimit"`
	OutputTokenLimit           int      `json:"outputTokenLimit"`
	SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
	Thinking                   *bool    `json:"thinking"`
}

func geminiModelSupportsChat(slug string) bool {
	lower := strings.ToLower(slug)
	for _, marker := range nonChatModelMarkers {
		if strings.Contains(lower, marker) {
			return false
		}
	}
	for _, marker := range []string{
		"imagen",
		"veo",
		"lyria",
		"aqa",
		"deep-research",
		"gemma",
		"nano-banana",
		"image",
		"robotics",
		"computer-use",
		"native-audio",
		"tts",
		"live",
	} {
		if strings.Contains(lower, marker) {
			return false
		}
	}
	return true
}

func geminiSupportedReasoningEfforts(slug string) []string {
	name := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(slug), "models/"))
	switch {
	case strings.HasPrefix(name, "gemini-2.5") || strings.Contains(name, "/gemini-2.5"):
		if strings.Contains(name, "flash") {
			return []string{"none", "minimal", "low", "medium", "high"}
		}
		return []string{"minimal", "low", "medium", "high", "max"}
	case (strings.HasPrefix(name, "gemini-3") || strings.Contains(name, "/gemini-3")) &&
		strings.Contains(name, "pro"):
		return []string{"low", "medium", "high"}
	case strings.HasPrefix(name, "gemini-3") || strings.Contains(name, "/gemini-3"):
		return []string{"minimal", "low", "medium", "high"}
	case (strings.HasPrefix(name, "gemini-4") || strings.Contains(name, "/gemini-4")) &&
		strings.Contains(name, "carbon"):
		return []string{"minimal", "low", "medium", "high"}
	case (strings.HasPrefix(name, "gemini-4") || strings.Contains(name, "/gemini-4")) &&
		strings.Contains(name, "neon"):
		return []string{"low", "medium", "high", "xhigh"}
	default:
		return []string{"minimal", "low", "medium", "high", "xhigh"}
	}
}

func fetchModelEntries(
	ctx context.Context,
	client *http.Client,
	baseURL, path, name string,
	auth route.Auth,
	maxResponseSize int,
) ([]discoveredModelEntry, error) {
	body, err := getDiscoveryEndpoint(ctx, client, baseURL, path, name, auth, maxResponseSize)
	if err != nil {
		return nil, err
	}
	var decoded struct {
		Data []discoveredModelEntry `json:"data"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil || decoded.Data == nil {
		return nil, fmt.Errorf("%s returned an unrecognized response", name)
	}
	return decoded.Data, nil
}

func getDiscoveryEndpoint(
	ctx context.Context,
	client *http.Client,
	baseURL, path, name string,
	auth route.Auth,
	maxResponseSize int,
) ([]byte, error) {
	endpoint, err := route.StaticEndpoint{BaseURL: baseURL, Path: path}.URL()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if auth != nil {
		if err := auth.Apply(req); err != nil {
			return nil, err
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s request failed: %w", name, err)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxResponseSize)+1))
	closeErr := resp.Body.Close()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("read %s response: %w", name, err), closeErr)
	}
	if len(body) > maxResponseSize {
		return nil, errors.Join(fmt.Errorf("%s response exceeds the byte limit", name), closeErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, discoveryStatusError(name, resp.StatusCode, body)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close %s response: %w", name, closeErr)
	}
	return body, nil
}

func jsonObject(value json.RawMessage) bool {
	var object map[string]json.RawMessage
	return json.Unmarshal(value, &object) == nil && object != nil
}

type discoveredModelEntry struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"` // Anthropic
	Name        string `json:"name"`         // OpenRouter
	Created     int64  `json:"created"`      // OpenAI, OpenRouter (unix seconds)
	CreatedAt   string `json:"created_at"`   // Anthropic (RFC 3339)

	ContextLength  json.RawMessage `json:"context_length"`   // OpenRouter
	MaxInputTokens json.RawMessage `json:"max_input_tokens"` // Anthropic
	ContextWindow  json.RawMessage `json:"context_window"`   // Vercel AI Gateway

	MaxOutputTokens     json.RawMessage `json:"max_output_tokens"`
	MaxCompletionTokens json.RawMessage `json:"max_completion_tokens"`
	MaxTokens           json.RawMessage `json:"max_tokens"` // Anthropic, Vercel AI Gateway

	Architecture *struct {
		OutputModalities []string `json:"output_modalities"`
	} `json:"architecture"`
	Pricing *struct {
		Prompt          json.RawMessage `json:"prompt"`
		Completion      json.RawMessage `json:"completion"`
		InputCacheRead  json.RawMessage `json:"input_cache_read"`
		InputCacheWrite json.RawMessage `json:"input_cache_write"`
	} `json:"pricing"`
	SupportedParameters []string `json:"supported_parameters"`
	TopProvider         *struct {
		ContextLength       json.RawMessage `json:"context_length"`
		MaxCompletionTokens json.RawMessage `json:"max_completion_tokens"`
	} `json:"top_provider"`
	Capabilities json.RawMessage `json:"capabilities"`
	Reasoning    json.RawMessage `json:"reasoning"`
	Status       json.RawMessage `json:"status"`
}

func (e discoveredModelEntry) anthropicReasoning(supported *bool) (*bool, []string) {
	var capabilities struct {
		Effort   map[string]json.RawMessage `json:"effort"`
		Thinking struct {
			Supported json.RawMessage            `json:"supported"`
			Types     map[string]json.RawMessage `json:"types"`
		} `json:"thinking"`
	}
	_ = json.Unmarshal(e.Capabilities, &capabilities)
	adaptive, reported := capabilities.Thinking.Types["adaptive"]
	if string(capabilities.Thinking.Supported) == "false" ||
		string(capabilities.Effort["supported"]) == "false" ||
		reported && !capabilitySupported(adaptive) {
		return new(false), nil
	}
	var efforts []string
	for _, effort := range modelstore.AnthropicMessagesReasoningEfforts {
		if capabilitySupported(capabilities.Effort[effort]) {
			efforts = append(efforts, effort)
		}
	}
	if efforts == nil && !reported {
		return supported, nil
	}
	return new(true), efforts
}

func capabilitySupported(raw json.RawMessage) bool {
	var capability struct {
		Supported bool `json:"supported"`
	}
	return json.Unmarshal(raw, &capability) == nil && capability.Supported
}

func (e discoveredModelEntry) reasoning() (*bool, []string) {
	if e.SupportedParameters == nil {
		return nil, nil
	}
	if !slices.Contains(e.SupportedParameters, "reasoning") {
		return new(false), nil
	}
	var reasoning struct {
		SupportedEfforts []string `json:"supported_efforts"`
	}
	if json.Unmarshal(e.Reasoning, &reasoning) != nil {
		return new(true), nil
	}
	return new(true), reasoning.SupportedEfforts
}

func (e discoveredModelEntry) pricing() *DiscoveredModelPricing {
	if e.Pricing == nil {
		return nil
	}
	input, inputOK := usdPerMillionFromPerToken(e.Pricing.Prompt)
	output, outputOK := usdPerMillionFromPerToken(e.Pricing.Completion)
	if !inputOK || !outputOK {
		return nil
	}
	cacheRead, _ := usdPerMillionFromPerToken(e.Pricing.InputCacheRead)
	cacheWrite, _ := usdPerMillionFromPerToken(e.Pricing.InputCacheWrite)
	return &DiscoveredModelPricing{
		InputUSDPerMillion:           input,
		CacheReadInputUSDPerMillion:  cacheRead,
		CacheWriteInputUSDPerMillion: cacheWrite,
		OutputUSDPerMillion:          output,
	}
}

var tokensPerMillion = big.NewRat(1_000_000, 1)

func usdPerMillionFromPerToken(raw json.RawMessage) (string, bool) {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		var number json.Number
		if err := json.Unmarshal(raw, &number); err != nil {
			return "", false
		}
		text = number.String()
	}
	perToken, ok := new(big.Rat).SetString(strings.TrimSpace(text))
	if !ok || perToken.Sign() < 0 {
		return "", false
	}
	perMillion := new(big.Rat).Mul(perToken, tokensPerMillion)
	formatted := perMillion.FloatString(6)
	if strings.Contains(formatted, ".") {
		formatted = strings.TrimRight(strings.TrimRight(formatted, "0"), ".")
	}
	return formatted, true
}

func (e discoveredModelEntry) contextWindowTokens() *int {
	for _, raw := range []json.RawMessage{e.ContextLength, e.MaxInputTokens, e.ContextWindow} {
		if value := modelTokenCount(raw); value != nil && *value >= 2 {
			return value
		}
	}
	if e.TopProvider != nil {
		if value := modelTokenCount(e.TopProvider.ContextLength); value != nil && *value >= 2 {
			return value
		}
	}
	return nil
}

func (e discoveredModelEntry) maxOutputTokens() *int {
	for _, raw := range []json.RawMessage{e.MaxOutputTokens, e.MaxCompletionTokens, e.MaxTokens} {
		if value := modelTokenCount(raw); value != nil {
			return value
		}
	}
	if e.TopProvider != nil {
		return modelTokenCount(e.TopProvider.MaxCompletionTokens)
	}
	return nil
}

func clampedMaxOutput(contextWindow, maxOutput *int) *int {
	if contextWindow != nil && maxOutput != nil && *maxOutput >= *contextWindow {
		return nil
	}
	return maxOutput
}

func modelTokenCount(raw json.RawMessage) *int {
	var value int
	if json.Unmarshal(raw, &value) != nil || value <= 0 || value > math.MaxInt32 {
		return nil
	}
	return &value
}

func (e discoveredModelEntry) createdAtUnix() int64 {
	if e.Created > 0 {
		return e.Created
	}
	if e.CreatedAt != "" {
		if createdAt, err := time.Parse(time.RFC3339, e.CreatedAt); err == nil {
			return createdAt.Unix()
		}
	}
	return 0
}

func (e discoveredModelEntry) supportsTextAndTools(bedrock bool) bool {
	if bedrock {
		return (e.Architecture == nil || e.Architecture.OutputModalities == nil ||
			slices.Contains(e.Architecture.OutputModalities, "text")) &&
			(e.SupportedParameters == nil || slices.Contains(e.SupportedParameters, "tools"))
	}

	if e.Architecture != nil {
		if !slices.Contains(e.Architecture.OutputModalities, "text") {
			return false
		}
		return slices.Contains(e.SupportedParameters, "tools")
	}
	slug := strings.ToLower(e.ID)
	for _, marker := range nonChatModelMarkers {
		if strings.Contains(slug, marker) {
			return false
		}
	}
	return true
}

var nonChatModelMarkers = []string{
	"whisper",
	"tts",
	"transcribe",
	"audio",
	"realtime",
	"dall-e",
	"image",
	"sora",
	"embedding",
	"moderation",
	"davinci",
	"babbage",
	"-instruct",
}

func discoveryStatusError(endpoint string, statusCode int, body []byte) error {
	message := providerErrorMessage(body)
	if message == "" {
		return fmt.Errorf("%s returned status %d", endpoint, statusCode)
	}
	return fmt.Errorf("%s returned status %d: %s", endpoint, statusCode, message)
}

func providerErrorMessage(body []byte) string {
	var decoded struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return ""
	}
	message := strings.TrimSpace(decoded.Error.Message)
	const maxMessageLength = 200
	if len(message) > maxMessageLength {
		message = message[:maxMessageLength]
	}
	return message
}
