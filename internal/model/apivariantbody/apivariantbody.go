// Package apivariantbody merges provider options without decoding the full request.
package apivariantbody

import (
	"bytes"
	"encoding/json"
	"fmt"
)

type Options map[string]json.RawMessage

func Parse(raw json.RawMessage) (Options, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return Options{}, nil
	}
	var options Options
	if err := json.Unmarshal(raw, &options); err != nil {
		return nil, fmt.Errorf("api_variant_options must be a JSON object: %w", err)
	}
	return options, nil
}

func (options Options) Exclude(keys ...string) {
	for _, key := range keys {
		delete(options, key)
	}
}
