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
	fingerprint := func(body, url string) string {
		t.Helper()
		got, err := RequestInputFingerprint(json.RawMessage(body), url)
		require.NoError(t, err)
		return got
	}
	for _, body := range []string{normalized,
		`{"input":[{"user":"<hello>","metadata":"a"}],"max_output_tokens":1024,"n":9007199254740993,"tool":{"max_tokens":2}}`,
		`{"max_tokens":4,"tool":{"max_tokens":2},"n":9007199254740993,"max_completion_tokens":4,"input":[{"metadata":"a","user":"<hello>"}]}`,
	} {
		require.Equal(t, want, fingerprint(body, endpoint))
	}
	for _, body := range []string{
		`{"user":"id","input":[{"metadata":"a","user":"<hello>"}],"n":9007199254740993,"tool":{"max_tokens":2}}`,
		`{"metadata":{"user_id":"id"},"input":[{"metadata":"a","user":"<hello>"}],"n":9007199254740993,"tool":{"max_tokens":2}}`,
		`{"safety_identifier":"id","input":[{"metadata":"a","user":"<hello>"}],"n":9007199254740993,"tool":{"max_tokens":2}}`,
		`{"input":[{"metadata":"a","user":"<hello>"}],"n":9007199254740992,"tool":{"max_tokens":2}}`,
		`{"input":[{"metadata":"a","user":"<hello>"}],"n":9007199254740993,"tool":{"max_tokens":3}}`,
		`{"input":[{"user":"<hello>"}],"n":9007199254740993,"tool":{"max_tokens":2}}`,
	} {
		require.NotEqual(t, want, fingerprint(body, endpoint))
	}
	require.NotEqual(t, want, fingerprint(normalized, endpoint+"/other"))
}

func TestRequestInputFingerprintRejectsLegacyMeasurementWithoutIdentity(t *testing.T) {
	const endpoint = "https://example.org/v1/responses"
	const anonymous = `{"input":"hello"}`
	legacy := sha256.Sum256([]byte(endpoint + "\x00" + anonymous))
	current, err := RequestInputFingerprint(json.RawMessage(anonymous), endpoint)
	require.NoError(t, err)
	require.NotEmpty(t, current)
	require.NotEqual(t, hex.EncodeToString(legacy[:]), current)
}

func TestRequestInputFingerprintIgnoresNestedOutputLimit(t *testing.T) {
	fingerprint := func(body string) string {
		t.Helper()
		got, err := RequestInputFingerprint(json.RawMessage(body), "https://example.org/v1/interactions")
		require.NoError(t, err)
		return got
	}
	bare := fingerprint(`{"input":"hello"}`)
	require.Equal(t, bare, fingerprint(`{"generation_config":{"max_output_tokens":5},"input":"hello"}`))

	high := fingerprint(`{"generation_config":{"thinking_level":"high"},"input":"hello"}`)
	require.NotEqual(t, bare, high)
	require.Equal(t, high,
		fingerprint(`{"input":"hello","generation_config":{"thinking_level":"high","max_output_tokens":5}}`))
	require.NotEqual(t, high,
		fingerprint(`{"input":"hello","generation_config":{"thinking_level":"low","max_output_tokens":5}}`))
}
