package jsonschema

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReferencesStayInsideTheSubmittedSchema(t *testing.T) {
	t.Parallel()
	externalSchemaPath := filepath.Join(t.TempDir(), "schema.json")
	require.NoError(t, os.WriteFile(externalSchemaPath, []byte(`{"type":"string"}`), 0o600), "write external schema")
	externalSchemaURL := url.URL{Scheme: "file", Path: filepath.ToSlash(externalSchemaPath)}
	if runtime.GOOS == "windows" {
		externalSchemaURL.Path = "/" + externalSchemaURL.Path
	}
	externalSchemaRef, err := json.Marshal(map[string]string{"$ref": externalSchemaURL.String()})
	require.NoError(t, err, "marshal external schema reference")

	local := json.RawMessage(`{"$defs":{"value":{"type":"string"}},"$ref":"#/$defs/value"}`)
	require.NoError(t, Validate(local, json.RawMessage(`"ok"`)), "validate local reference")
	for name, schema := range map[string]json.RawMessage{
		"missing local target": json.RawMessage(`{"$ref":"#/$defs/missing"}`),
		"network target":       json.RawMessage(`{"$ref":"https://example.com/schema.json"}`),
		"local file target":    externalSchemaRef,
	} {
		err := ValidateSchema(schema)
		require.Error(t, err, "%s schema unexpectedly compiled", name)
	}
}

func TestCompiledValidatorCanBeReused(t *testing.T) {
	t.Parallel()
	validator, err := Compile(json.RawMessage(
		`{"type":"object","required":["name"],"properties":{"name":{"type":"string"}}}`,
	))
	require.NoError(t, err, "compile schema")
	require.NoError(t, validator.Validate(json.RawMessage(`{"name":"Omnara"}`)), "validate matching value")
	require.Error(t, validator.Validate(json.RawMessage(`{}`)), "schema-invalid value was accepted")
}
