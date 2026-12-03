package bearertoken

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGoldenVectors(t *testing.T) {
	type vector struct {
		Kind   Kind   `json:"kind"`
		Secret string `json:"secret"`
		Token  string `json:"token"`
	}
	var fixture struct {
		Alphabet                string `json:"alphabet"`
		SecretLength            int    `json:"secret_length"`
		ChecksumLength          int    `json:"checksum_length"`
		ChecksumEncodingVectors []struct {
			Value   uint32 `json:"value"`
			Encoded string `json:"encoded"`
		} `json:"checksum_encoding_vectors"`
		Vectors []vector `json:"vectors"`
	}
	body, err := os.ReadFile("../../testdata/bearer-token-v1.json")
	require.NoError(t, err, "read shared golden vectors")
	require.NoError(t, json.Unmarshal(body, &fixture), "decode shared golden vectors")
	if fixture.Alphabet != alphabet || fixture.SecretLength != secretLength ||
		fixture.ChecksumLength != checksumLength {
		t.Fatalf("shared token parameters do not match implementation: %+v", fixture)
	}
	require.Equal(t, 16, len(fixture.Vectors), "golden vector count")
	for _, test := range fixture.Vectors {
		got, err := format(test.Kind, test.Secret)
		require.NoError(t, err, "format %s token", test.Kind)
		require.Equal(t, test.Token, got, "format %s", test.Kind)
		parsed, err := Parse(got)
		require.NoError(t, err, "parse")
		require.Equal(t, test.Kind, parsed, "parse")
	}
	for _, test := range fixture.ChecksumEncodingVectors {
		require.Equal(t, test.Encoded, encodeChecksum(test.Value), "encode checksum %d", test.Value)
	}
}

func TestGenerateProducesCanonicalDistinctTokens(t *testing.T) {
	for _, kind := range []Kind{KindPersonalAccess, KindOrganization, KindDaemon, KindOAuthAccess} {
		t.Run(string(kind), func(t *testing.T) {
			seen := make(map[string]struct{}, 128)
			for range 128 {
				token, err := Generate(kind)
				require.NoError(t, err, "generate token")
				require.NoError(t, Validate(token, kind), "validate generated token %q", token)
				_, duplicate := seen[token]
				require.False(t, duplicate, "generated duplicate token %q", token)
				seen[token] = struct{}{}
			}
		})
	}
}

func TestParseRejectsMalformedTokens(t *testing.T) {
	valid, err := format(KindPersonalAccess, strings.Repeat("A", secretLength))
	require.NoError(t, err)
	secretEnd := len(personalAccessPrefix) + secretLength
	tests := []struct {
		name  string
		token string
	}{
		{name: "empty"},
		{name: "legacy", token: "omnara_pat_id_secret"},
		{name: "wrong version", token: strings.Replace(valid, "_v1_", "_v2_", 1)},
		{name: "short secret", token: valid[:secretEnd-1] + valid[secretEnd:]},
		{name: "long secret", token: valid[:secretEnd] + "A" + valid[secretEnd:]},
		{name: "secret underscore", token: valid[:len(personalAccessPrefix)+5] + "_" + valid[len(personalAccessPrefix)+6:]},
		{name: "secret hyphen", token: valid[:len(personalAccessPrefix)+5] + "-" + valid[len(personalAccessPrefix)+6:]},
		{name: "missing separator", token: valid[:secretEnd] + "A" + valid[secretEnd+1:]},
		{name: "checksum alphabet", token: valid[:len(valid)-1] + "-"},
		{name: "checksum mismatch", token: valid[:len(valid)-1] + differentBase62(valid[len(valid)-1])},
		{name: "non ascii", token: valid[:len(personalAccessPrefix)+5] + "é" + valid[len(personalAccessPrefix)+6:]},
		{name: "trailing data", token: valid + "A"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := Parse(test.token)
			require.ErrorIs(t, err, ErrInvalid, "Parse(%q)", test.token)
			if _, err := Parse(test.token); test.token != "" && err != nil && strings.Contains(err.Error(), test.token) {
				t.Fatalf("Parse error disclosed token %q: %v", test.token, err)
			}
		})
	}
}

func TestValidateRejectsWrongKind(t *testing.T) {
	token, err := format(KindOrganization, strings.Repeat("B", secretLength))
	require.NoError(t, err)
	require.ErrorIs(t, Validate(token, KindPersonalAccess), ErrInvalid, "Validate wrong kind error")
}

func TestFormatRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name   string
		kind   Kind
		secret string
	}{
		{name: "kind", kind: "unknown", secret: strings.Repeat("A", secretLength)},
		{name: "short", kind: KindDaemon, secret: strings.Repeat("A", secretLength-1)},
		{name: "non base62", kind: KindDaemon, secret: strings.Repeat("A", secretLength-1) + "_"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := format(test.kind, test.secret)
			require.ErrorIs(t, err, ErrInvalid, "Format error = %v, want ErrInvalid", err)
		})
	}
}

func TestGenerateSecretUsesRejectionSampling(t *testing.T) {
	source := []byte{248, 249, 250, 251, 252, 253, 254, 255, 0, 61, 62, 247}
	for len(source) < secretLength+8 {
		source = append(source, 0)
	}
	secret, err := generateSecret(strings.NewReader(string(source)))
	require.NoError(t, err, "generate secret")
	require.Equal(t, secretLength, len(secret), "secret length")
	want := "0z0z"
	require.Equal(t, want, secret[:len(want)], "secret begins")
}

func TestGenerateSecretAcceptsFinalBytesWithEOF(t *testing.T) {
	secret, err := generateSecret(&finalEOFReader{data: make([]byte, secretLength)})
	require.NoError(t, err, "generate secret from final EOF read")
	require.Equal(t, strings.Repeat("0", secretLength), secret, "secret")
}

func TestChecksumEncodingBoundaries(t *testing.T) {
	require.Equal(t, "000000", encodeChecksum(0), "encode zero checksum")
	require.Equal(t, "4gfFC3", encodeChecksum(^uint32(0)), "encode max checksum")
}

func TestGenerateSecretRejectsStalledOrFailedReader(t *testing.T) {
	_, err := generateSecret(stalledReader{})
	require.ErrorIs(t, err, io.ErrNoProgress, "stalled reader error = %v, want io.ErrNoProgress", err)
	want := errors.New("entropy unavailable")
	_, err = generateSecret(errorReader{err: want})
	require.ErrorIs(t, err, want, "failed reader error = %v, want %v", err, want)
}

func differentBase62(value byte) string {
	if value == '0' {
		return "1"
	}
	return "0"
}

type stalledReader struct{}

func (stalledReader) Read([]byte) (int, error) { return 0, nil }

type errorReader struct{ err error }

func (r errorReader) Read([]byte) (int, error) { return 0, r.err }

type finalEOFReader struct {
	data []byte
	done bool
}

func (r *finalEOFReader) Read(target []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	r.done = true
	return copy(target, r.data), io.EOF
}
