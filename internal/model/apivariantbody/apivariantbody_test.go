package apivariantbody

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMarshalWithAPIVariantOptionsRejectsNonObjectAtRequestBuild(t *testing.T) {
	_, err := MarshalWithAPIVariantOptions(json.RawMessage(`["runtime","will","decide"]`), struct {
		Model string `json:"model"`
	}{Model: "gpt-test"})
	require.Error(t, err, "non-object api_variant_options was accepted")
	require.ErrorContains(t, err, "api_variant_options", "error %q does not name api_variant_options",
		err)
}

func TestMarshalWithAPIVariantOptionsTreatsNullAsNoop(t *testing.T) {
	body, err := MarshalWithAPIVariantOptions(json.RawMessage(`null`), struct {
		Model string `json:"model"`
	}{Model: "gpt-test"})
	require.NoError(t, err, "marshal with null api_variant_options")
	require.Equal(t, `{"model":"gpt-test"}`, string(body), "body = %s, want base payload", body)
}

func TestMarshalWithAPIVariantOptionsLetsUnownedOptionsOverrideBase(t *testing.T) {
	body, err := MarshalWithAPIVariantOptions(json.RawMessage(`{"store":true,"temperature":0.2}`), struct {
		Model string `json:"model"`
		Store bool   `json:"store"`
	}{Model: "gpt-test", Store: false})
	require.NoError(t, err, "marshal with api_variant_options")
	var payload map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &payload), "decode payload")
	if string(payload["store"]) != `true` {
		t.Fatalf("store = %s, want passthrough override", payload["store"])
	}
	if string(payload["temperature"]) != `0.2` {
		t.Fatalf("temperature = %s, want passthrough option", payload["temperature"])
	}
	if string(payload["model"]) != `"gpt-test"` {
		t.Fatalf("model = %s, want base model", payload["model"])
	}
}

func TestMarshalWithAPIVariantOptionsKeepsOwnedBaseFields(t *testing.T) {
	body, err := MarshalWithAPIVariantOptions(
		json.RawMessage(`{"model":"override","stream":true,"temperature":0.2}`),
		struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}{Model: "gpt-test", Stream: false},
		"model",
		"stream",
	)
	require.NoError(t, err, "marshal with api_variant_options")
	var payload map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &payload), "decode payload")
	require.Equal(t, `"gpt-test"`, string(payload["model"]), "owned fields were overwritten: %s", body)
	require.Equal(t, `false`, string(payload["stream"]), "owned fields were overwritten: %s", body)
	if string(payload["temperature"]) != `0.2` {
		t.Fatalf("temperature = %s, want passthrough option", payload["temperature"])
	}
}

func TestMarshalWithAPIVariantOptionsSkipsOwnedFieldsAbsentFromBase(t *testing.T) {
	body, err := MarshalWithAPIVariantOptions(
		json.RawMessage(`{"tools":[{"type":"function"}],"temperature":0.2}`),
		struct {
			Model string `json:"model"`
		}{Model: "gpt-test"},
		"tools",
	)
	require.NoError(t, err, "marshal with api_variant_options")
	var payload map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &payload), "decode payload")
	_, ok := payload["tools"]
	require.False(t, ok, "owned absent field was injected: %s", body)
	if string(payload["temperature"]) != `0.2` {
		t.Fatalf("temperature = %s, want passthrough option", payload["temperature"])
	}
}

func TestSetsReportsTopLevelKeys(t *testing.T) {
	options := json.RawMessage(`{"provider":{"only":["moonshotai"]},"prompt_cache_key":"pinned"}`)
	require.True(t, Sets(options, "session_id", "prompt_cache_key"), "expected prompt_cache_key to be reported as set")
	if Sets(options, "session_id") || Sets(nil, "provider") || Sets(json.RawMessage(`[]`), "provider") {
		t.Fatal("unset, empty, and non-object options must not report keys")
	}
}

func TestMarshalWithAPIVariantOptionsMergesIntoNullPayload(t *testing.T) {
	body, err := MarshalWithAPIVariantOptions(json.RawMessage(`{"store":true,"model":"ignored"}`), nil, "model")
	require.NoError(t, err)
	require.JSONEq(t, `{"store":true}`, string(body))
}
