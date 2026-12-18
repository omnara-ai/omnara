package apivariantbody

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOptionsAreOwnedByOneRequest(t *testing.T) {
	raw := json.RawMessage(`{"model":"override","tools":[],"temperature":0.2,"custom":{"id":9007199254740993}}`)
	options, err := Parse(raw)
	require.NoError(t, err)
	options.Exclude("model", "tools")
	body, err := json.Marshal(struct {
		Model   string   `json:"model"`
		Tools   []string `json:"tools,omitempty"`
		Options Options  `json:",embed"`
	}{Model: "gpt-test", Options: options})
	require.NoError(t, err)
	require.JSONEq(t, `{"model":"gpt-test","temperature":0.2,"custom":{"id":9007199254740993}}`, string(body))
	require.Contains(t, string(body), "9007199254740993")
	fresh, err := Parse(raw)
	require.NoError(t, err)
	require.Contains(t, fresh, "model")
}

func TestOptionsRequireObject(t *testing.T) {
	for _, raw := range []string{"", "null", "{}"} {
		options, err := Parse(json.RawMessage(raw))
		require.NoError(t, err)
		require.Empty(t, options)
	}
	_, err := Parse(json.RawMessage(`["invalid"]`))
	require.ErrorContains(t, err, "api_variant_options")
}
