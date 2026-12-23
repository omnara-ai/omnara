// Package geminioptions holds the api_variant_options rules for the
// gemini-interactions API format, shared by config writes and request building.
package geminioptions

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

var unsupportedTopLevelFields = []string{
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

// UnsupportedTopLevelFields returns the top-level fields api_variant_options may not set.
func UnsupportedTopLevelFields() []string {
	return slices.Clone(unsupportedTopLevelFields)
}

// ValidateAPIVariantOptions reports whether raw is usable for gemini-interactions.
// Empty and null values are valid.
func ValidateAPIVariantOptions(raw json.RawMessage) error {
	_, err := DecodeAPIVariantOptions(raw)
	return err
}

// DecodeAPIVariantOptions validates raw and returns its top-level fields. The
// result is never nil when the error is nil.
func DecodeAPIVariantOptions(raw json.RawMessage) (map[string]json.RawMessage, error) {
	options, err := decodeObject(raw)
	if err != nil {
		return nil, fmt.Errorf("api_variant_options must be a JSON object: %w", err)
	}
	for _, field := range unsupportedTopLevelFields {
		if _, found := options[field]; found {
			return nil, fmt.Errorf("api_variant_options.%s is not supported for gemini-interactions", field)
		}
	}
	if _, err := DecodeGenerationConfig(options["generation_config"]); err != nil {
		return nil, err
	}
	if format, found := options["response_format"]; found {
		if err := validateResponseFormat(format); err != nil {
			return nil, err
		}
	}
	return options, nil
}

// DecodeGenerationConfig validates the generation_config option and returns its
// fields as a map the caller may modify. Empty and null values decode to an empty map.
func DecodeGenerationConfig(raw json.RawMessage) (map[string]json.RawMessage, error) {
	config, err := decodeObject(raw)
	if err != nil {
		return nil, fmt.Errorf("api_variant_options.generation_config must be a JSON object: %w", err)
	}
	// Omnara controls how the agent uses tools.
	if _, found := config["tool_choice"]; found {
		return nil, errors.New(
			"api_variant_options.generation_config.tool_choice is not supported for gemini-interactions",
		)
	}
	return config, nil
}

func decodeObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	object := map[string]json.RawMessage{}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return object, nil
	}
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, err
	}
	return object, nil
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
		var formatType string
		if json.Unmarshal(decoded["type"], &formatType) != nil || formatType != "text" {
			return fmt.Errorf(
				"api_variant_options.response_format type %q is not supported for gemini-interactions; only text is supported",
				formatType,
			)
		}
	}
	return nil
}
