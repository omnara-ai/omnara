package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

type Selection struct {
	OrgID                     string
	ProjectID                 string
	ConfiguredModelRevisionID string
	Overrides                 agentconfig.ModelOverrides
}

type Capabilities struct {
	ContextWindowTokens       int            `json:"context_window_tokens"`
	MaxOutputTokens           *int           `json:"max_output_tokens"`
	DefaultMaxOutputTokens    int            `json:"default_max_output_tokens"`
	DefaultCacheRetention     CacheRetention `json:"default_cache_retention"`
	SupportsTools             *bool          `json:"supports_tools,omitempty"`
	SupportsReasoning         bool           `json:"supports_reasoning"`
	DefaultReasoningEffort    string         `json:"default_reasoning_effort,omitempty"`
	SupportedReasoningEfforts []string       `json:"supported_reasoning_efforts,omitempty"`
	InputModalities           []string       `json:"input_modalities,omitempty"`
	OutputModalities          []string       `json:"output_modalities,omitempty"`
}

type Request struct {
	ProviderRequest             json.RawMessage
	DeltaSink                   StreamSink
	SaveGenerationID            SaveGenerationIDFunc
	ClearGenerationID           ClearGenerationIDFunc
	ResendsWithAffordableOutput bool
}

type Client interface {
	RequestedProviderModelSlug() string
	APIFormat() modelprotocol.APIFormat
	ModelAPIVariant() modelprotocol.APIVariant
	Capabilities() Capabilities
	Project(ctx context.Context, input PrepareInput) (PreparedRequest, error)
	Prepare(ctx context.Context, input PrepareInput) (PreparedRequest, error)
	Respond(ctx context.Context, input Request) (Response, error)
}

type OutputTokenLimits struct {
	Minimum  int
	Required bool
}

// OutputTokenLimitProvider reports constraints imposed by fixed provider
// options that are not part of model capabilities.
type OutputTokenLimitProvider interface {
	OutputTokenLimits() (OutputTokenLimits, error)
}

var ErrOutputTokenLimitIncompatible = errors.New("output token limit is incompatible with provider options")

const (
	OutputTokenLimitIncompatibleCode    = "output_token_limit_incompatible"
	InvalidOutputTokenConfigurationCode = "invalid_output_token_configuration"
	OutputTokenLimitRequiredCode        = "output_token_limit_required"
)

func APIFormatForClient(client Client) modelprotocol.APIFormat {
	if client == nil {
		return ""
	}
	return client.APIFormat()
}

func MediaProjectorForClient(client Client) modelcontext.MediaProjector {
	projector, ok := client.(modelcontext.MediaProjector)
	if !ok {
		return nil
	}
	return modalityMediaProjector{projector: projector, capabilities: CapabilitiesForClient(client)}
}

// modalityMediaProjector omits historical media whose input modality the model
// does not allow, so a conversation survives a switch to a model with fewer
// modalities. Opening media is kept so that sending it reports the unsupported
// modality instead of silently dropping what the user just attached.
type modalityMediaProjector struct {
	projector    modelcontext.MediaProjector
	capabilities Capabilities
}

func (p modalityMediaProjector) ProjectRenderedMedia(bundle modelcontext.Bundle) []modelcontext.RenderedMedia {
	return slices.DeleteFunc(p.projector.ProjectRenderedMedia(bundle), func(media modelcontext.RenderedMedia) bool {
		modality := media.InputModality()
		return modality != "" && !p.capabilities.AllowsInputModality(modality) && !media.Opening
	})
}

func APIVariantForClient(client Client) modelprotocol.APIVariant {
	if client == nil {
		return ""
	}
	return client.ModelAPIVariant()
}

func APIIdentityForClient(
	client Client,
) (modelprotocol.APIFormat, modelprotocol.APIVariant, bool) {
	apiFormat := APIFormatForClient(client)
	apiVariant := APIVariantForClient(client)
	if apiFormat == "" || apiVariant == "" {
		return "", "", false
	}
	return apiFormat, apiVariant, true
}

func ProviderReplayIdentityForClient(
	modelProviderConfigID string,
	client Client,
) modelenvelope.ProviderReplayIdentity {
	if client == nil {
		return modelenvelope.ProviderReplayIdentity{}
	}
	apiFormat, apiVariant, _ := APIIdentityForClient(client)
	return modelenvelope.ProviderReplayIdentity{
		ModelProviderConfigID:      modelProviderConfigID,
		RequestedProviderModelSlug: client.RequestedProviderModelSlug(),
		APIFormat:                  apiFormat,
		APIVariant:                 apiVariant,
	}
}

// GeminiSkipThoughtSignature is the documented placeholder signature that lets
// Gemini accept a function call whose original thought signature is unavailable.
const GeminiSkipThoughtSignature = "skip_thought_signature_validator"

// ProviderReplaySlugsCompatible reports whether replay produced under one model
// slug can be sent to another on the same provider route. Claude models accept
// each other's signed thinking, and Gemini models accept each other's signed
// thought steps, so a conversation's replay outlives a switch.
func ProviderReplaySlugsCompatible(apiFormat modelprotocol.APIFormat, source, target string) bool {
	if source == target {
		return true
	}
	switch apiFormat {
	case modelprotocol.APIFormatAnthropicMessages:
		return IsClaudeFamilyModelSlug(source) && IsClaudeFamilyModelSlug(target)
	case modelprotocol.APIFormatGeminiInteractions:
		return isGeminiFamilyModelSlug(source) && isGeminiFamilyModelSlug(target)
	default:
		return false
	}
}

func isGeminiFamilyModelSlug(providerModelSlug string) bool {
	return strings.HasPrefix(normalizedProviderModelName(providerModelSlug), "gemini-")
}

func CapabilitiesForClient(client Client) Capabilities {
	if client == nil {
		return Capabilities{}
	}
	return client.Capabilities()
}

type Resolver interface {
	Resolve(context.Context, Selection) (ResolvedClient, error)
}

type ResolvedClient struct {
	Client                    Client
	ConfiguredModelRevisionID string
	BaseURL                   string
}

type PrepareInput struct {
	history *modelcontext.HistoryBuilder
	Context modelcontext.Bundle
	Policy  RequestPolicy
}

func (in PrepareInput) History() ([]modelcontext.HistoryEntry, error) {
	return in.history.Build(in.Context)
}

type PreparedRequest struct {
	Body                   json.RawMessage
	InputFingerprint       string
	InputTokenEstimate     int
	InputBudget            InputBudgetAssessment
	MaxOutputTokens        int
	RenderedMedia          []modelcontext.RenderedMedia
	MediaOmissions         MediaOmissions
	UsesProviderInputUsage bool

	// MayReportAffordableOutput lets the caller retain the exact input for a
	// smaller resend only when the route can return AffordableOutputTokens.
	MayReportAffordableOutput bool
}

type PrepareForSendInput struct {
	Context     modelcontext.Bundle
	Policy      RequestPolicy
	ErrorSource string
	// ReserveFullOutputAllowance preserves the complete summary allowance during compaction.
	ReserveFullOutputAllowance bool
	// AllowEstimatedFit permits a local estimate for requests guaranteed to fit
	// with their full output allowance. Leave this off when consuming the count.
	AllowEstimatedFit bool
}

type InputBudgetAssessment struct {
	EstimatedInputTokens int `json:"estimated_input_tokens"`
	UsableInputTokens    int `json:"usable_input_tokens"`
}

func (a InputBudgetAssessment) Fits() bool {
	return a.EstimatedInputTokens > 0 &&
		a.EstimatedInputTokens <= a.UsableInputTokens
}

func (a InputBudgetAssessment) OverBudget() bool {
	return !a.Fits()
}

func PrepareForSend(
	ctx context.Context,
	client Client,
	input PrepareForSendInput,
) (PreparedRequest, error) {
	if client == nil {
		return PreparedRequest{}, errors.New("model client is required")
	}
	limits, err := OutputTokenLimitsForClient(client, input.ErrorSource)
	if err != nil {
		return PreparedRequest{}, err
	}
	if err := limits.Validate(input.Policy.MaxOutputTokens, input.ErrorSource); err != nil {
		return PreparedRequest{}, err
	}
	capabilities := CapabilitiesForClient(client)
	if err := capabilities.validateRequestModalities(input.Context.RenderedMedia, input.ErrorSource); err != nil {
		return PreparedRequest{}, err
	}
	window := workingInputWindow(capabilities, input.Policy, limits)
	if input.ReserveFullOutputAllowance {
		window.OutputReserveTokens = input.Policy.MaxOutputTokens
	}
	if capabilities.ContextWindowTokens-window.SafetyMarginTokens-limits.Minimum <= 0 && limits.Minimum > 0 {
		return PreparedRequest{}, ProviderError{
			Kind: ErrorKindInvalidRequest, Source: input.ErrorSource, Code: InvalidOutputTokenConfigurationCode,
			Message: "The configured context window cannot accommodate the provider's minimum output allowance. " +
				"Increase the context window or reduce the configured thinking budget.",
		}
	}
	render := PrepareInput{Context: input.Context, Policy: input.Policy, history: &modelcontext.HistoryBuilder{}}
	prepared, err := prepareRequest(ctx, client, render, input.ErrorSource)
	if err != nil {
		return PreparedRequest{}, err
	}
	measurement := latestInputMeasurement(client, input.Context)
	if !input.AllowEstimatedFit ||
		!measurement.guaranteedFit(window, input.Policy.MaxOutputTokens, prepared.InputTokenEstimate) {
		measurement.apply(ctx, &prepared, client, render)
	}
	usable := window.UsableInputTokens()
	if !input.ReserveFullOutputAllowance && input.Policy.MaxOutputTokens > 0 && prepared.InputTokenEstimate <= usable {
		remaining := capabilities.ContextWindowTokens - window.SafetyMarginTokens - prepared.InputTokenEstimate
		if remaining < input.Policy.MaxOutputTokens {
			usable = prepared.InputTokenEstimate
			render.Policy.MaxOutputTokens = remaining
			measured := prepared
			prepared, err = prepareRequest(ctx, client, render, input.ErrorSource)
			if err != nil {
				return PreparedRequest{}, err
			}
			if measured.UsesProviderInputUsage && measured.InputFingerprint == prepared.InputFingerprint {
				prepared.InputTokenEstimate = measured.InputTokenEstimate
				prepared.UsesProviderInputUsage = true
			} else {
				measurement.apply(ctx, &prepared, client, render)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return PreparedRequest{}, err
	}
	if err := capabilities.validateMedia(prepared.RenderedMedia, input.ErrorSource); err != nil {
		return PreparedRequest{}, err
	}
	prepared.MaxOutputTokens = render.Policy.MaxOutputTokens
	prepared.InputBudget = InputBudgetAssessment{
		EstimatedInputTokens: prepared.InputTokenEstimate, UsableInputTokens: usable,
	}
	return prepared, nil
}

func prepareRequest(ctx context.Context, client Client, input PrepareInput, source string) (PreparedRequest, error) {
	prepared, err := client.Prepare(ctx, input)
	if err != nil {
		return PreparedRequest{}, err
	}
	if len(prepared.Body) == 0 {
		return PreparedRequest{}, ProviderError{
			Kind: ErrorKindInvalidRequest, Source: source, Code: "empty_prepared_request",
			Message: "The configured model produced an empty provider request.",
		}
	}
	if prepared.InputFingerprint == "" {
		prepared.InputFingerprint, err = RequestInputFingerprint(prepared.Body, "")
		if err != nil {
			return PreparedRequest{}, ProviderError{
				Kind: ErrorKindInvalidRequest, Source: source, Code: "invalid_prepared_request",
				Message: "The configured model produced an invalid provider request.", Cause: err,
			}
		}
	}
	if prepared.InputTokenEstimate <= 0 {
		prepared.InputTokenEstimate = modelcontext.EstimateSerializedTextTokens(prepared.Body)
	}
	return prepared, nil
}

func (l OutputTokenLimits) Validate(maxOutputTokens int, errorSource string) error {
	if l.Required && maxOutputTokens == 0 {
		return ProviderError{
			Kind: ErrorKindInvalidRequest, Source: errorSource, Code: OutputTokenLimitRequiredCode,
			Message: "This provider requires an output token allowance. Configure the model's output capacity, " +
				"or set default_max_output_tokens on the model, project grant, or agent.",
		}
	}
	if l.Minimum <= 0 || maxOutputTokens >= l.Minimum {
		return nil
	}
	cause := fmt.Errorf(
		"%w: max output tokens (%d) must be at least %d",
		ErrOutputTokenLimitIncompatible,
		maxOutputTokens,
		l.Minimum,
	)
	return ProviderError{
		Kind:    ErrorKindInvalidRequest,
		Source:  errorSource,
		Code:    OutputTokenLimitIncompatibleCode,
		Message: cause.Error() + ". Configure a larger output allowance or reduce the thinking budget.",
		Cause:   cause,
	}
}

func OutputTokenLimitsForClient(
	client Client,
	errorSource string,
) (OutputTokenLimits, error) {
	provider, ok := client.(OutputTokenLimitProvider)
	if !ok {
		return OutputTokenLimits{}, nil
	}
	limits, err := provider.OutputTokenLimits()
	if err == nil && limits.Minimum < 0 {
		err = errors.New("minimum output token limit cannot be negative")
	}
	if err == nil {
		return limits, nil
	}
	if _, classified := ClassifyError(err); classified {
		return OutputTokenLimits{}, err
	}
	return OutputTokenLimits{}, ProviderError{
		Kind:    ErrorKindInvalidRequest,
		Source:  errorSource,
		Code:    InvalidOutputTokenConfigurationCode,
		Message: err.Error(),
		Cause:   err,
	}
}

func (c Capabilities) validateMedia(media []modelcontext.RenderedMedia, source string) error {
	for _, item := range media {
		if modality := item.InputModality(); modality != "" && !c.AllowsInputModality(modality) {
			return ProviderError{
				Kind: ErrorKindInvalidRequest, Source: source, Code: "unsupported_input_modality",
				Message: "The live model grant does not allow " + modality + " input required by this agent request.",
			}
		}
	}
	return nil
}

func (c Capabilities) validateRequestModalities(media []modelcontext.RenderedMedia, source string) error {
	if !c.AllowsInputModality(modelcontext.InputModalityText) {
		return ProviderError{
			Kind:    ErrorKindInvalidRequest,
			Source:  source,
			Code:    "unsupported_input_modality",
			Message: "The live model grant does not allow the text input required by this agent request.",
		}
	}
	if err := c.validateMedia(media, source); err != nil {
		return err
	}
	if len(c.OutputModalities) > 0 && !containsModality(c.OutputModalities, modelcontext.InputModalityText) {
		return ProviderError{
			Kind:    ErrorKindInvalidRequest,
			Source:  source,
			Code:    "unsupported_output_modality",
			Message: "The live model grant does not allow the text output required by this agent runtime.",
		}
	}
	return nil
}

func containsModality(values []string, want string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), want) {
			return true
		}
	}
	return false
}

func (c Capabilities) AllowsInputModality(modality string) bool {
	return len(c.InputModalities) == 0 || containsModality(c.InputModalities, modality)
}

// DeclaresInputModality reports whether the modality is listed explicitly;
// unspecified modalities do not count.
func (c Capabilities) DeclaresInputModality(modality string) bool {
	return containsModality(c.InputModalities, modality)
}

type RequestPolicy struct {
	MaxOutputTokens                   int            `json:"max_output_tokens,omitempty"`
	CacheRetention                    CacheRetention `json:"cache_retention,omitempty"`
	SupportsTools                     *bool          `json:"supports_tools,omitempty"`
	SupportsReasoning                 *bool          `json:"supports_reasoning,omitempty"`
	ReasoningEffort                   string         `json:"reasoning_effort,omitempty"`
	ProviderReplayCutoffEventSequence int64          `json:"provider_replay_cutoff_event_sequence,omitempty"`
}

// AllowsProviderReplay reports whether replay is newer than the inclusive cutoff.
func (p RequestPolicy) AllowsProviderReplay(eventSequence int64) bool {
	return p.ProviderReplayCutoffEventSequence <= 0 ||
		eventSequence > p.ProviderReplayCutoffEventSequence
}

func RequestPolicyFromCapabilities(capabilities Capabilities) RequestPolicy {
	supportsReasoning := capabilities.SupportsReasoning
	maxOutputTokens := capabilities.DefaultMaxOutputTokens
	if maxOutputTokens == 0 && capabilities.MaxOutputTokens != nil {
		maxOutputTokens = *capabilities.MaxOutputTokens
	}
	return RequestPolicy{
		MaxOutputTokens:   maxOutputTokens,
		CacheRetention:    capabilities.DefaultCacheRetention,
		SupportsTools:     capabilities.SupportsTools,
		SupportsReasoning: &supportsReasoning,
		ReasoningEffort:   capabilities.DefaultReasoningEffort,
	}
}

// Normal admission reserves useful generation headroom independently of a
// model's maximum output capacity. The wire allowance uses the remaining window.
const normalOutputHeadroomTokens = 32_768

func modelWindowForRequest(capabilities Capabilities, policy RequestPolicy) modelcontext.ModelWindow {
	reserve := min(normalOutputHeadroomTokens, capabilities.ContextWindowTokens/2)
	if policy.MaxOutputTokens > 0 {
		reserve = min(reserve, policy.MaxOutputTokens)
	}
	return modelcontext.ModelWindow{
		ContextTokens:       capabilities.ContextWindowTokens,
		OutputReserveTokens: reserve,
		SafetyMarginTokens:  modelcontext.DefaultSafetyMarginTokens(capabilities.ContextWindowTokens),
	}
}

func UsableInputTokensForRequest(capabilities Capabilities, policy RequestPolicy) int {
	return modelWindowForRequest(capabilities, policy).UsableInputTokens()
}

func TextAttachmentBudgetTokens(client Client) int {
	capabilities := CapabilitiesForClient(client)
	return UsableInputTokensForRequest(capabilities, RequestPolicyFromCapabilities(capabilities)) / 4
}

func workingInputWindow(
	capabilities Capabilities, policy RequestPolicy, limits OutputTokenLimits,
) modelcontext.ModelWindow {
	window := modelWindowForRequest(capabilities, policy)
	window.OutputReserveTokens = max(window.OutputReserveTokens, limits.Minimum)
	return window
}
