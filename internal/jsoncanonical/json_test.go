package jsoncanonical

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEqualComparesJSONValuesWithoutLosingNumberPrecision(t *testing.T) {
	require.True(t, Equal(
		json.RawMessage(`{"nested":[1.0,true,null],"small":1.230e-5,"large":9007199254740993}`),
		json.RawMessage(`{"large":9007199254740993,"small":0.00001230,"nested":[1,true,null]}`),
	), "semantically equal JSON values did not compare equal")
	require.False(t, Equal(json.RawMessage(`{"large":9007199254740993}`),
		json.RawMessage(`{"large":9007199254740992}`)), "different large integers compared equal")
	require.False(t, Equal(json.RawMessage(`{"value":1} trailing`), json.RawMessage(`{"value":1}`)),
		"invalid JSON compared equal")
	require.True(t, Equal(json.RawMessage(`1e1000`),
		json.RawMessage(`10e999`)), "equivalent numbers with large exponents did not compare equal")
}
