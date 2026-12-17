// Package apivariantbody handles the provider-specific options embedded into
// the request by each adapter. Only the small options object is decoded.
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

// Exclude removes adapter-owned keys, including optional fields deliberately
// omitted by the adapter. Each request owns its parsed options.
func (options Options) Exclude(keys ...string) {
	for _, key := range keys {
		delete(options, key)
	}
}
