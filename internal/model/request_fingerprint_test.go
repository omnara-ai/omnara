package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRequestInputFingerprintUsesOnlyStableInput(t *testing.T) {
	const endpoint = "https://example.org/v1/responses"
	const normalized = `{"input":[{"metadata":"a","user":"\u003chello\u003e"}],` +
		`"n":9007199254740993,"tool":{"max_tokens":2}}`
	hash := sha256.Sum256([]byte("model-input-v2\x00" + endpoint + "\x00" + normalized))
	want := hex.EncodeToString(hash[:])
	for _, body := range []string{normalized,
		`{"input":[{"user":"<hello>","metadata":"a"}],"max_output_tokens":1024,"n":9007199254740993,"tool":{"max_tokens":2}}`,
		`{"max_tokens":4,"tool":{"max_tokens":2},"n":9007199254740993,"max_completion_tokens":4,"input":[{"metadata":"a","user":"<hello>"}]}`,
	} {
		require.Equal(t, want, RequestInputFingerprint(json.RawMessage(body), endpoint))
	}
	for _, body := range []string{
		`{"user":"id","input":[{"metadata":"a","user":"<hello>"}],"n":9007199254740993,"tool":{"max_tokens":2}}`,
		`{"metadata":{"user_id":"id"},"input":[{"metadata":"a","user":"<hello>"}],"n":9007199254740993,"tool":{"max_tokens":2}}`,
		`{"safety_identifier":"id","input":[{"metadata":"a","user":"<hello>"}],"n":9007199254740993,"tool":{"max_tokens":2}}`,
		`{"input":[{"metadata":"a","user":"<hello>"}],"n":9007199254740992,"tool":{"max_tokens":2}}`,
		`{"input":[{"metadata":"a","user":"<hello>"}],"n":9007199254740993,"tool":{"max_tokens":3}}`,
		`{"input":[{"user":"<hello>"}],"n":9007199254740993,"tool":{"max_tokens":2}}`,
	} {
		require.NotEqual(t, want, RequestInputFingerprint(json.RawMessage(body), endpoint))
	}
	require.NotEqual(t, want, RequestInputFingerprint(json.RawMessage(normalized), endpoint+"/other"))
	for _, body := range []string{"", "null", "[]", "{}{}", `{"x":1,"x":2}`} {
		require.Empty(t, RequestInputFingerprint(json.RawMessage(body), endpoint))
	}
}

func TestRequestInputFingerprintRejectsLegacyMeasurementWithoutIdentity(t *testing.T) {
	const endpoint = "https://example.org/v1/responses"
	// The old format dropped safety_identifier, so an identified request
	// produced the same digest as this anonymous one.
	const anonymous = `{"input":"hello"}`
	legacy := sha256.Sum256([]byte(endpoint + "\x00" + anonymous))
	current := RequestInputFingerprint(json.RawMessage(anonymous), endpoint)
	require.NotEmpty(t, current)
	require.NotEqual(t, hex.EncodeToString(legacy[:]), current)
}
