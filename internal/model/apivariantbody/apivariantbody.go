package apivariantbody

import (
	"bytes"
	"encoding/json"
	"fmt"
)

const apiVariantOptionsObjectMergeError = "api_variant_options must be a JSON object " +
	"to merge into a provider request"

func MarshalWithAPIVariantOptions(
	apiVariantOptions json.RawMessage,
	payload any,
	adapterOwnedFields ...string,
) (json.RawMessage, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	apiVariantOptions = bytes.TrimSpace(apiVariantOptions)
	if len(apiVariantOptions) == 0 || bytes.Equal(apiVariantOptions, []byte("null")) {
		return body, nil
	}
	var merged map[string]json.RawMessage
	if err := json.Unmarshal(body, &merged); err != nil {
		return nil, err
	}
	var extra map[string]json.RawMessage
	if err := json.Unmarshal(apiVariantOptions, &extra); err != nil {
		return nil, fmt.Errorf("%s: %w", apiVariantOptionsObjectMergeError, err)
	}
	if extra == nil {
		return nil, fmt.Errorf("%s", apiVariantOptionsObjectMergeError)
	}
	if merged == nil {
		merged = make(map[string]json.RawMessage)
	}
	owned := make(map[string]bool, len(adapterOwnedFields))
	for _, key := range adapterOwnedFields {
		owned[key] = true
	}
	for key, value := range extra {
		if owned[key] {
			continue
		}
		merged[key] = value
	}
	return json.Marshal(merged)
}

func Sets(apiVariantOptions json.RawMessage, keys ...string) bool {
	var options map[string]json.RawMessage
	if json.Unmarshal(apiVariantOptions, &options) != nil {
		return false
	}
	for _, key := range keys {
		if _, ok := options[key]; ok {
			return true
		}
	}
	return false
}
