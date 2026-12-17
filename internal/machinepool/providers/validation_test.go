package providers

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDecodeStrictJSONRejectsTrailingValue(t *testing.T) {
	var value struct {
		Name string `json:"name"`
	}
	require.Error(t, DecodeStrictJSON(json.RawMessage(`{"name":"value"} {}`), &value),
		"expected trailing JSON value to fail")
}
