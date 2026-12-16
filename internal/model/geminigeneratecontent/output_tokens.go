package geminigeneratecontent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/omnara-ai/omnara/internal/model"
)

var _ model.OutputTokenLimitProvider = Client{}

func (c Client) WithoutManualThinking() (model.Client, error) {
	_, enabled, err := geminiManualThinkingBudget(c.APIVariantOptions)
	if err != nil || !enabled {
		return c, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(c.APIVariantOptions, &fields); err != nil {
		return c, err
	}
	var gen map[string]json.RawMessage
	if err := json.Unmarshal(fields["generationConfig"], &gen); err != nil {
		return c, err
	}
	var thinking map[string]json.RawMessage
	if err := json.Unmarshal(gen["thinkingConfig"], &thinking); err != nil {
		return c, err
	}
	delete(thinking, "thinkingBudget")
	if len(thinking) == 0 {
		delete(gen, "thinkingConfig")
	} else {
		encodedThinking, err := json.Marshal(thinking)
		if err != nil {
			return c, err
		}
		gen["thinkingConfig"] = encodedThinking
	}
	if len(gen) == 0 {
		delete(fields, "generationConfig")
	} else {
		encodedGen, err := json.Marshal(gen)
		if err != nil {
			return c, err
		}
		fields["generationConfig"] = encodedGen
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return c, err
	}
	c.APIVariantOptions = encoded
	return c, nil
}

func (c Client) OutputTokenLimits() (model.OutputTokenLimits, error) {
	budget, enabled, err := geminiManualThinkingBudget(c.APIVariantOptions)
	if err != nil {
		return model.OutputTokenLimits{}, fmt.Errorf("invalid Gemini thinking configuration: %w", err)
	}
	// buildThinkingConfig drops thinkingConfig when reasoning is disabled, drops
	// thinkingBudget on non-2.5 models, and overwrites it when an effort is set.
	if !enabled ||
		!c.ModelCapabilities.SupportsReasoning ||
		!isGemini25Model(c.ProviderModelSlug) ||
		strings.TrimSpace(c.ModelCapabilities.DefaultReasoningEffort) != "" {
		return model.OutputTokenLimits{}, nil
	}
	return model.OutputTokenLimits{Minimum: budget + 1}, nil
}

func geminiManualThinkingBudget(options json.RawMessage) (int, bool, error) {
	options = bytes.TrimSpace(options)
	if len(options) == 0 || bytes.Equal(options, []byte("null")) {
		return 0, false, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(options, &fields); err != nil || fields == nil {
		if err == nil {
			err = errors.New("api_variant_options must be a JSON object")
		}
		return 0, false, err
	}
	if _, hasSnake := fields["generation_config"]; hasSnake {
		return 0, false, errors.New("api_variant_options must use camelCase generationConfig, not generation_config")
	}
	rawGen, found := fields["generationConfig"]
	if !found || bytes.Equal(bytes.TrimSpace(rawGen), []byte("null")) {
		return 0, false, nil
	}
	var gen map[string]json.RawMessage
	if err := json.Unmarshal(rawGen, &gen); err != nil || gen == nil {
		if err == nil {
			err = errors.New("api_variant_options.generationConfig must be a JSON object")
		}
		return 0, false, err
	}
	if _, hasSnake := gen["thinking_config"]; hasSnake {
		return 0, false, errors.New(
			"api_variant_options.generationConfig must use camelCase thinkingConfig, not thinking_config",
		)
	}
	rawThinking, found := gen["thinkingConfig"]
	if !found || bytes.Equal(bytes.TrimSpace(rawThinking), []byte("null")) {
		return 0, false, nil
	}
	var thinking map[string]json.RawMessage
	if err := json.Unmarshal(rawThinking, &thinking); err != nil || thinking == nil {
		if err == nil {
			err = errors.New("api_variant_options.generationConfig.thinkingConfig must be a JSON object")
		}
		return 0, false, err
	}
	if _, hasSnake := thinking["thinking_budget"]; hasSnake {
		return 0, false, errors.New(
			"api_variant_options.generationConfig.thinkingConfig must use camelCase thinkingBudget, not thinking_budget",
		)
	}
	rawBudget, found := thinking["thinkingBudget"]
	if !found || bytes.Equal(bytes.TrimSpace(rawBudget), []byte("null")) {
		return 0, false, nil
	}
	var budget int
	if err := json.Unmarshal(rawBudget, &budget); err != nil {
		return 0, false, fmt.Errorf("thinkingConfig.thinkingBudget must be an integer: %w", err)
	}
	if budget <= 0 {
		return 0, false, nil
	}
	if budget == math.MaxInt {
		return 0, false, errors.New("thinkingConfig.thinkingBudget is too large")
	}
	return budget, true, nil
}
