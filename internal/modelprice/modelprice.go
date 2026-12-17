package modelprice

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	genai "github.com/pydantic/genai-prices/packages/go"

	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	log "github.com/omnara-ai/omnara/observability/wideevent"
)

const (
	FetchTimeout     = 30 * time.Second
	maxDataBytes     = 16 * 1024 * 1024
	builtinSource    = "builtin"
	minPricedModels  = 50
	priceCheckTokens = 1_000_000
)

// genai-prices prices mistral-large-latest as legacy Mistral Large ($2/$6), but Mistral points it at
// mistral-large-2512 ($0.50/$1.50). Remove an entry once the bundled price data maps it correctly.
var knownBadAliases = map[string]bool{
	"mistral-large-latest": true,
}

type Input struct {
	BaseURL         string
	APIFormat       modelprotocol.APIFormat
	APIVariant      modelprotocol.APIVariant
	ConfiguredModel string
	ServedModel     string
	Usage           modelenvelope.Usage
	Metadata        modelenvelope.ProviderMetadata
	CreatedAt       time.Time
}

type Estimator interface {
	Estimate(ctx context.Context, input Input) modelenvelope.ProviderReportedCostUSD
	Prices(input Input) bool
}

func CanPrice(estimator Estimator, pricing *Pricing, input Input) bool {
	return pricing != nil || input.APIVariant == modelprotocol.APIVariantOpenRouter ||
		(estimator != nil && estimator.Prices(input))
}

func EffectiveCost(
	ctx context.Context,
	estimator Estimator,
	pricing *Pricing,
	reported modelenvelope.ProviderReportedCostUSD,
	input Input,
) (modelenvelope.ProviderReportedCostUSD, string) {
	if !input.Usage.HasReportedTokens() && reported == "" {
		return "", ""
	}
	if pricing != nil {
		if pricing.Free() {
			return "0", "custom"
		}
		if cost := pricing.Cost(input); cost != "" {
			return cost, "custom"
		}
	}
	if reported != "" {
		return reported, "provider_reported"
	}
	if estimator != nil {
		if cost := estimator.Estimate(ctx, input); cost != "" {
			return cost, "estimated"
		}
	}
	return "", ""
}

type Result struct {
	CostUSD    modelenvelope.ProviderReportedCostUSD
	Provider   string
	Model      string
	Assumption string
	Reason     string
}

type priceCalculator interface {
	Calculate(request genai.PriceRequest) (genai.PriceCalculation, error)
}

type snapshot struct {
	calculator   priceCalculator
	source       string
	pricedModels int
}

type Pricer struct {
	current atomic.Pointer[snapshot]
}

func New() (*Pricer, error) {
	calculator, err := genai.NewCalculator()
	if err != nil {
		return nil, fmt.Errorf("load built-in model prices: %w", err)
	}
	pricer := &Pricer{}
	pricer.current.Store(&snapshot{calculator: calculator, source: builtinSource})
	return pricer, nil
}

func (p *Pricer) Version() string {
	return p.current.Load().source
}

func (p *Pricer) Load(data []byte) error {
	next, err := parseSnapshot(data, 0)
	if err != nil {
		return err
	}
	p.current.Store(next)
	return nil
}

type Source struct {
	URL    string
	Client *http.Client
}

func (s Source) fetch(ctx context.Context) ([]byte, error) {
	dataURL := s.URL
	if dataURL == "" {
		dataURL = genai.RemoteDataURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dataURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDataBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxDataBytes {
		return nil, fmt.Errorf("price data exceeds %d bytes", maxDataBytes)
	}
	return data, nil
}

func (s Source) Refresh(
	ctx context.Context,
	current func(context.Context) (string, []byte, error),
	save func(ctx context.Context, data []byte, version, expectedVersion string) (bool, error),
) (string, int, error) {
	stored, storedData, err := current(ctx)
	if err != nil {
		return "", 0, err
	}
	data, err := s.fetch(ctx)
	if err != nil {
		return "", 0, err
	}
	previousPricedModels := 0
	if storedData != nil {
		if _, count, err := validate(storedData, 0); err == nil {
			previousPricedModels = count
		}
	}
	version, pricedModels, err := validate(data, previousPricedModels)
	if err != nil || version == stored {
		return "", 0, err
	}
	saved, err := save(ctx, data, version, stored)
	if err != nil || !saved {
		return "", 0, err
	}
	return version, pricedModels, nil
}

func validate(data []byte, previousPricedModels int) (version string, pricedModels int, err error) {
	next, err := parseSnapshot(data, previousPricedModels)
	if err != nil {
		return "", 0, err
	}
	return next.source, next.pricedModels, nil
}

func parseSnapshot(data []byte, previousPricedModels int) (next *snapshot, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			next, err = nil, fmt.Errorf("price data panicked: %v", recovered)
		}
	}()
	calculator, err := genai.NewCalculatorFromJSON(data)
	if err != nil {
		return nil, err
	}
	priced, err := countPricedModels(calculator, data)
	if err != nil {
		return nil, err
	}
	if priced < minPricedModels {
		return nil, fmt.Errorf("price data has %d priced models, want at least %d", priced, minPricedModels)
	}
	if priced*2 < previousPricedModels {
		return nil, fmt.Errorf("price data shrank from %d to %d priced models", previousPricedModels, priced)
	}
	digest := sha256.Sum256(data)
	return &snapshot{calculator: calculator, source: hex.EncodeToString(digest[:6]), pricedModels: priced}, nil
}

func countPricedModels(calculator *genai.Calculator, data []byte) (int, error) {
	var providers []struct {
		ID     string `json:"id"`
		Models []struct {
			ID string `json:"id"`
		} `json:"models"`
	}
	if err := json.Unmarshal(data, &providers); err != nil {
		return 0, err
	}
	usage := priceCheckUsage()
	now := time.Now()
	count := 0
	for _, provider := range providers {
		for _, model := range provider.Models {
			result, err := calculator.Calculate(genai.PriceRequest{
				ProviderID: provider.ID, Model: model.ID, Usage: usage, Timestamp: now,
			})
			if err == nil && validPrice(result.TotalPrice) {
				count++
			}
		}
	}
	return count, nil
}

func (p *Pricer) Estimate(ctx context.Context, input Input) modelenvelope.ProviderReportedCostUSD {
	current := p.current.Load()
	result := estimate(current.calculator, input)
	fields := log.Fields{"model_response.estimated_cost_usd.price_data": current.source}
	if result.CostUSD == "" {
		fields["model_response.estimated_cost_usd.unavailable_reason"] = result.Reason
	} else {
		fields["model_response.estimated_cost_usd.provider"] = result.Provider
		fields["model_response.estimated_cost_usd.model"] = result.Model
		if result.Assumption != "" {
			fields["model_response.estimated_cost_usd.assumption"] = result.Assumption
		}
	}
	log.Attach(ctx, fields)
	return result.CostUSD
}

func priceCheckUsage() genai.Usage {
	return genai.Usage{genai.UsageInputTokens: priceCheckTokens, genai.UsageOutputTokens: priceCheckTokens}
}

func (p *Pricer) Prices(input Input) bool {
	count := modelenvelope.Reported(priceCheckTokens)
	input.Usage = modelenvelope.Usage{InputTokens: count, UncachedInputTokens: count, OutputTokens: count}
	input.CreatedAt = time.Now()
	return estimate(p.current.Load().calculator, input).CostUSD != ""
}

func estimate(calculator priceCalculator, input Input) (result Result) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result = Result{Reason: "price_lookup_panic"}
		}
	}()
	counts, reason := genaiUsage(input)
	if reason != "" {
		return Result{Reason: reason}
	}
	usage := input.Usage
	request := genai.PriceRequest{
		Timestamp: input.CreatedAt, PriceContext: priceContext(input.Metadata), Usage: counts,
	}
	if input.APIVariant == modelprotocol.APIVariantBedrock {
		request.ProviderID = "aws"
	} else {
		request.ProviderAPIURL = input.BaseURL
	}
	if oneHour := input.Metadata.Anthropic.CacheWrite1hInputTokens; oneHour != nil && usage.CacheWriteTokens.Count > 0 {
		request.Usage[genai.UsageCacheWrite1HTokens] = float64(*oneHour)
	}
	total := int(counts[genai.UsageInputTokens])
	if audio := min(input.Metadata.Gemini.InputAudioTokens, total); audio > 0 {
		cachedAudioRead := max(audio-(total-usage.CacheReadTokens.Count), 0)
		if reported := input.Metadata.Gemini.CachedAudioTokens; reported != nil {
			cachedAudioRead = max(*reported, cachedAudioRead)
		} else if usage.CacheReadTokens.Count > 0 {
			result.Assumption = "cache_audio_split_missing_priced_as_uncached"
		}
		cachedAudioRead = min(cachedAudioRead, audio, usage.CacheReadTokens.Count)
		request.Usage[genai.UsageInputAudioTokens] = float64(audio)
		request.Usage[genai.UsageCacheAudioReadTokens] = float64(cachedAudioRead)
	} else if audio := min(input.Metadata.OpenAI.InputAudioTokens, total); audio > 0 {
		maxUncached := total - usage.CacheReadTokens.Count - usage.CacheWriteTokens.Count
		cachedAudio := max(audio-maxUncached, 0)
		cachedAudioRead := min(cachedAudio, usage.CacheReadTokens.Count)
		request.Usage[genai.UsageInputAudioTokens] = float64(audio)
		request.Usage[genai.UsageCacheAudioReadTokens] = float64(cachedAudioRead)
		request.Usage[genai.UsageCacheAudioWriteTokens] = float64(cachedAudio - cachedAudioRead)
		if usage.CacheReadTokens.Count+usage.CacheWriteTokens.Count > 0 {
			result.Assumption = "cache_audio_split_missing_priced_as_uncached"
		}
	}

	reason = "unknown_model"
	for _, name := range candidateNames(input) {
		if knownBadAliases[name] {
			reason = "known_bad_alias"
			continue
		}
		request.Model = name
		calculation, err := calculator.Calculate(request)
		if errors.Is(err, genai.ErrModelNotFound) {
			continue
		}
		if errors.Is(err, genai.ErrProviderNotFound) {
			return Result{Reason: "unknown_provider"}
		}
		if err != nil {
			return Result{Reason: "price_lookup_error"}
		}
		cost, ok := decimalCost(calculation.TotalPrice)
		if calculation.TotalPrice == 0 {
			request.Usage = priceCheckUsage()
			probe, err := calculator.Calculate(request)
			if err != nil {
				return Result{Reason: "price_lookup_error"}
			}
			cost, ok = "0", validPrice(probe.TotalPrice)
		}
		if !ok {
			return Result{Reason: "zero_price"}
		}
		result.CostUSD = cost
		result.Provider = calculation.ProviderID
		result.Model = calculation.ModelID
		return result
	}
	return Result{Reason: reason}
}

func genaiUsage(input Input) (genai.Usage, string) {
	usage := input.Usage
	if usage.Incomplete {
		return nil, "incomplete_usage"
	}
	if !usage.HasReportedTokens() {
		return nil, "no_usage"
	}
	if !usage.OutputTokens.Reported {
		return nil, "incomplete_usage"
	}
	total := usage.InputTokens.Count
	if !usage.InputTokens.Reported {
		uncached := usage.UncachedInputTokens
		reads, writes := usage.CacheReadTokens.Count, usage.CacheWriteTokens.Count
		if input.APIFormat != modelprotocol.APIFormatAnthropicMessages || !uncached.Reported ||
			uncached.Count > math.MaxInt32-reads-writes {
			return nil, "incomplete_usage"
		}
		total = uncached.Count + reads + writes
	}
	out := genai.Usage{
		genai.UsageInputTokens:  float64(total),
		genai.UsageOutputTokens: float64(usage.OutputTokens.Count),
	}
	if usage.CacheReadTokens.Reported {
		out[genai.UsageCacheReadTokens] = float64(usage.CacheReadTokens.Count)
	}
	if usage.CacheWriteTokens.Reported {
		out[genai.UsageCacheWriteTokens] = float64(usage.CacheWriteTokens.Count)
	}
	if usage.ReasoningTokens.Reported {
		out[genai.UsageOutputReasoningTokens] = float64(usage.ReasoningTokens.Count)
	}
	return out, ""
}

func priceContext(metadata modelenvelope.ProviderMetadata) map[string]string {
	context := map[string]string{
		"speed":         metadata.Anthropic.Speed,
		"inference_geo": metadata.Anthropic.InferenceGeo,
		"service_tier": cmp.Or(
			metadata.OpenAI.ServiceTier,
			metadata.Anthropic.ServiceTier,
			metadata.Gemini.ServiceTier,
		),
	}
	maps.DeleteFunc(context, func(_, value string) bool { return value == "" })
	return context
}

func candidateNames(input Input) []string {
	served := normalizedName(input.ServedModel)
	configured := normalizedName(input.ConfiguredModel)
	names := []string{served, configured}
	if input.APIVariant == modelprotocol.APIVariantBedrock {
		names = []string{configured, served}
	}
	if index := strings.LastIndex(configured, "/"); index >= 0 {
		names = append(names, configured[index+1:])
	}
	out := make([]string, 0, len(names))
	for _, name := range names {
		if name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

func normalizedName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

func validPrice(value float64) bool {
	return value > 0 && !math.IsInf(value, 0) && !math.IsNaN(value)
}

func decimalCost(value float64) (modelenvelope.ProviderReportedCostUSD, bool) {
	if !validPrice(value) {
		return "", false
	}
	cost, ok := modelenvelope.ParseProviderReportedCostUSD(strconv.FormatFloat(value, 'f', -1, 64))
	if !ok || cost == "0" {
		return "", false
	}
	return cost, true
}
