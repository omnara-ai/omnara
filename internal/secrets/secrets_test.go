package secrets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
)

func TestEncryptDecryptPayloadRoundTrip(t *testing.T) {
	keyWrapper := testWrapper(t)
	aad := testAAD()
	aad.Kind = KindOAuthTokenSet
	payload := Payload{
		KeyAccessToken:   "access",
		KeyRefreshToken:  "refresh",
		KeyTokenEndpoint: "https://example.com/token",
		KeyClientID:      "client-id",
		KeyResource:      "https://example.com/resource",
		KeyIDToken:       "id",
	}

	encrypted, err := EncryptPayload(context.Background(), keyWrapper, KindOAuthTokenSet, payload, aad)
	require.NoError(t, err, "encrypt")
	require.False(t, bytes.Contains(encrypted.Ciphertext, []byte("access")), "encrypted envelope contains plaintext")
	require.False(t, bytes.Contains(encrypted.EncryptedDEK, []byte("access")), "encrypted envelope contains plaintext")
	decrypted, err := DecryptPayload(context.Background(), keyWrapper, encrypted, aad)
	require.NoError(t, err, "decrypt")
	require.Equal(t, "", cmp.Diff(payload, decrypted), "decrypted payload mismatch (-want +got)")
}

func TestAssociatedDataWireFormatGolden(t *testing.T) {
	got, err := aadBytes(testAAD())
	require.NoError(t, err, "aad bytes")
	want := `{"schema_version":1,"org_id":"org","secret_id":"secret","version_id":"version",` +
		`"version_number":1,"kind":"generic","payload_keys":["value"]}`
	require.Equal(t, want, string(got), "AAD bytes changed:\ngot  %s", got)
}

func TestDecryptRejectsTampering(t *testing.T) {
	keyWrapper := testWrapper(t)
	aad := testAAD()
	encrypted, err := EncryptPayload(context.Background(), keyWrapper, KindGeneric, Payload{KeyValue: "secret"}, aad)
	require.NoError(t, err, "encrypt")
	cases := []struct {
		name   string
		mutate func(*EncryptedPayload, *AssociatedData)
	}{
		{name: "ciphertext", mutate: func(e *EncryptedPayload, _ *AssociatedData) { e.Ciphertext[0] ^= 0xff }},
		{name: "nonce", mutate: func(e *EncryptedPayload, _ *AssociatedData) { e.Nonce[0] ^= 0xff }},
		{name: "wrapped dek", mutate: func(e *EncryptedPayload, _ *AssociatedData) { e.EncryptedDEK[0] ^= 0xff }},
		{name: "wrapped dek nonce", mutate: func(e *EncryptedPayload, _ *AssociatedData) { e.EncryptedDEKNonce[0] ^= 0xff }},
		{name: "aad org", mutate: func(_ *EncryptedPayload, a *AssociatedData) { a.OrgID = "different" }},
		{name: "aad secret", mutate: func(_ *EncryptedPayload, a *AssociatedData) { a.SecretID = "different" }},
		{name: "aad version", mutate: func(_ *EncryptedPayload, a *AssociatedData) { a.VersionID = "different" }},
		{name: "aad version number", mutate: func(_ *EncryptedPayload, a *AssociatedData) { a.VersionNumber++ }},
		{name: "aad kind", mutate: func(_ *EncryptedPayload, a *AssociatedData) { a.Kind = KindOAuthTokenSet }},
		{
			name:   "payload keys",
			mutate: func(e *EncryptedPayload, _ *AssociatedData) { e.PayloadKeys = []string{KeyAccessToken} },
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			clone := cloneEnvelope(encrypted)
			cloneAAD := aad
			tt.mutate(&clone, &cloneAAD)
			_, err := DecryptPayload(context.Background(), keyWrapper, clone, cloneAAD)
			require.Error(t, err, "expected decrypt to reject tampering")
		})
	}
}

func TestDecryptRejectsEnvelopeRelocationAcrossVersions(t *testing.T) {
	keyWrapper := testWrapper(t)
	firstAAD := testAAD()
	secondAAD := testAAD()
	secondAAD.VersionID = "version-2"
	secondAAD.VersionNumber = 2
	first, err := EncryptPayload(context.Background(), keyWrapper, KindGeneric, Payload{KeyValue: "first"}, firstAAD)
	require.NoError(t, err, "encrypt first")
	second, err := EncryptPayload(context.Background(), keyWrapper, KindGeneric, Payload{KeyValue: "second"}, secondAAD)
	require.NoError(t, err, "encrypt second")
	relocated := first
	relocated.Ciphertext = second.Ciphertext
	relocated.Nonce = second.Nonce
	_, err = DecryptPayload(context.Background(), keyWrapper, relocated, firstAAD)
	require.Error(t, err, "expected relocated payload ciphertext to fail decrypt")
}

func TestValidatePayloadByKind(t *testing.T) {
	cases := []struct {
		name    string
		kind    Kind
		payload Payload
		wantErr bool
	}{
		{name: "generic", kind: KindGeneric, payload: Payload{KeyValue: "secret"}},
		{name: "generic extra", kind: KindGeneric, payload: Payload{KeyValue: "secret", KeyAccessToken: "no"}, wantErr: true},
		{name: "oauth access only", kind: KindOAuthTokenSet, payload: Payload{KeyAccessToken: "access"}},
		{
			name: "slack app credentials",
			kind: KindSlackAppCredentials,
			payload: Payload{
				KeyAccessToken:   "xoxb-token",
				KeyClientID:      "client-id",
				KeyClientSecret:  "client-secret",
				KeySigningSecret: "signing-secret",
			},
		},
		{
			name: "slack app credentials missing signing secret",
			kind: KindSlackAppCredentials,
			payload: Payload{
				KeyAccessToken:  "xoxb-token",
				KeyClientID:     "client-id",
				KeyClientSecret: "client-secret",
			},
			wantErr: true,
		},
		{
			name: "slack app credentials extra key",
			kind: KindSlackAppCredentials,
			payload: Payload{
				KeyAccessToken:   "xoxb-token",
				KeyClientID:      "client-id",
				KeyClientSecret:  "client-secret",
				KeySigningSecret: "signing-secret",
				KeyRefreshToken:  "refresh-token",
			},
			wantErr: true,
		},
		{
			name: "aws credentials",
			kind: KindAWSCredentials,
			payload: Payload{
				KeyAWSAccessKeyID:     "AKIAEXAMPLE",
				KeyAWSSecretAccessKey: "secret",
				KeyAWSSessionToken:    "session-token",
				KeyAWSRoleARN:         "arn:aws:iam::123456789012:role/ReadOnly",
				KeyAWSExternalID:      "external",
			},
		},
		{
			name:    "aws credentials missing secret key",
			kind:    KindAWSCredentials,
			payload: Payload{KeyAWSAccessKeyID: "AKIAEXAMPLE"},
			wantErr: true,
		},
		{
			name: "aws external id without role",
			kind: KindAWSCredentials,
			payload: Payload{
				KeyAWSAccessKeyID:     "AKIAEXAMPLE",
				KeyAWSSecretAccessKey: "secret",
				KeyAWSExternalID:      "external",
			},
			wantErr: true,
		},
		{
			name:    "oauth refresh without access",
			kind:    KindOAuthTokenSet,
			payload: Payload{KeyRefreshToken: "refresh"},
			wantErr: true,
		},
		{
			name:    "oversized value",
			kind:    KindGeneric,
			payload: Payload{KeyValue: strings.Repeat("x", MaxPayloadValueBytes+1)},
			wantErr: true,
		},
		{name: "unknown kind", kind: "api_key", payload: Payload{KeyValue: "secret"}, wantErr: true},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ValidatePayload(tt.kind, tt.payload)
			require.Equal(t, tt.wantErr, err != nil, "ValidatePayload error = %v", err)
		})
	}
}

func TestDecryptRejectsUnknownKey(t *testing.T) {
	keyWrapper := testWrapper(t)
	aad := testAAD()
	encrypted, err := EncryptPayload(context.Background(), keyWrapper, KindGeneric, Payload{KeyValue: "secret"}, aad)
	require.NoError(t, err, "encrypt")
	encrypted.KeyID = "missing"
	_, err = DecryptPayload(context.Background(), keyWrapper, encrypted, aad)
	require.Error(t, err, "expected unknown key error")
}

func TestDecryptRejectsWrongKeyMaterial(t *testing.T) {
	keyWrapper := testWrapper(t)
	aad := testAAD()
	encrypted, err := EncryptPayload(context.Background(), keyWrapper, KindGeneric, Payload{KeyValue: "secret"}, aad)
	require.NoError(t, err, "encrypt")
	wrongWrapper, err := NewLocalKeyWrapper("test-key",
		map[string][]byte{"test-key": []byte("abcdef0123456789abcdef0123456789")})
	require.NoError(t, err, "new wrong keyWrapper")
	_, err = DecryptPayload(context.Background(), wrongWrapper, encrypted, aad)
	require.Error(t, err, "expected wrong key material to fail decrypt")
}

func TestDecryptRejectsUnsupportedEnvelopeFields(t *testing.T) {
	keyWrapper := testWrapper(t)
	aad := testAAD()
	encrypted, err := EncryptPayload(context.Background(), keyWrapper, KindGeneric, Payload{KeyValue: "secret"}, aad)
	require.NoError(t, err, "encrypt")
	cases := []struct {
		name   string
		mutate func(*EncryptedPayload)
	}{
		{name: "scheme", mutate: func(e *EncryptedPayload) { e.EncryptionScheme = "other" }},
		{name: "dek wrapper", mutate: func(e *EncryptedPayload) { e.DEKWrappedBy = "kms" }},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			clone := cloneEnvelope(encrypted)
			tt.mutate(&clone)
			_, err := DecryptPayload(context.Background(), keyWrapper, clone, aad)
			require.Error(t, err, "expected unsupported envelope field to fail decrypt")
		})
	}
}

func TestDecryptRejectsMalformedNonceLengths(t *testing.T) {
	keyWrapper := testWrapper(t)
	aad := testAAD()
	encrypted, err := EncryptPayload(context.Background(), keyWrapper, KindGeneric, Payload{KeyValue: "secret"}, aad)
	require.NoError(t, err, "encrypt")
	cases := []struct {
		name   string
		mutate func(*EncryptedPayload)
	}{
		{name: "payload nonce", mutate: func(e *EncryptedPayload) { e.Nonce = []byte("short") }},
		{name: "wrapped dek nonce", mutate: func(e *EncryptedPayload) { e.EncryptedDEKNonce = []byte("short") }},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			clone := cloneEnvelope(encrypted)
			tt.mutate(&clone)
			_, err := DecryptPayload(context.Background(), keyWrapper, clone, aad)
			require.Error(t, err, "expected malformed nonce length to fail decrypt")
		})
	}
}

func TestDecryptRejectsConfusedOrTruncatedEnvelopeFields(t *testing.T) {
	keyWrapper := testWrapper(t)
	aad := testAAD()
	encrypted, err := EncryptPayload(context.Background(), keyWrapper, KindGeneric, Payload{KeyValue: "secret"}, aad)
	require.NoError(t, err, "encrypt")
	cases := []struct {
		name   string
		mutate func(*EncryptedPayload)
	}{
		{name: "swap ciphertext and wrapped dek", mutate: func(e *EncryptedPayload) {
			e.Ciphertext, e.EncryptedDEK = e.EncryptedDEK, e.Ciphertext
		}},
		{name: "swap nonces", mutate: func(e *EncryptedPayload) {
			e.Nonce, e.EncryptedDEKNonce = e.EncryptedDEKNonce, e.Nonce
		}},
		{name: "empty ciphertext", mutate: func(e *EncryptedPayload) { e.Ciphertext = nil }},
		{name: "truncated ciphertext", mutate: func(e *EncryptedPayload) { e.Ciphertext = e.Ciphertext[:1] }},
		{name: "empty wrapped dek", mutate: func(e *EncryptedPayload) { e.EncryptedDEK = nil }},
		{name: "truncated wrapped dek", mutate: func(e *EncryptedPayload) { e.EncryptedDEK = e.EncryptedDEK[:1] }},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			clone := cloneEnvelope(encrypted)
			tt.mutate(&clone)
			_, err := DecryptPayload(context.Background(), keyWrapper, clone, aad)
			require.Error(t, err, "expected confused or truncated envelope to fail decrypt")
		})
	}
}

func TestDecryptRejectsPayloadKeyEnvelopeMismatch(t *testing.T) {
	keyWrapper := testWrapper(t)
	dataKey := bytes.Repeat([]byte{9}, 32)
	aad := testAAD()
	for _, payloadKeys := range [][]string{{KeyAccessToken, KeyValue}, {KeyValue, KeyValue}} {
		envelopeAAD := aad
		envelopeAAD.PayloadKeys = payloadKeys
		associatedData, err := aadBytes(envelopeAAD)
		require.NoError(t, err, "aad bytes")
		wrapped, err := keyWrapper.WrapDataKey(context.Background(), dataKey, associatedData)
		require.NoError(t, err, "wrap data key")
		payloadBody, err := json.Marshal(Payload{KeyValue: "secret"})
		require.NoError(t, err, "marshal payload")
		payloadAEAD, err := newAESGCM(dataKey)
		require.NoError(t, err, "payload AEAD")
		nonce := bytes.Repeat([]byte{4}, aesGCMNonceSize)
		encrypted := EncryptedPayload{
			EncryptionScheme:  EncryptionSchemeAES256GCMEnvelopeV1,
			KeyID:             wrapped.KeyID,
			DEKWrappedBy:      wrapped.WrappedBy,
			EncryptedDEK:      wrapped.Ciphertext,
			EncryptedDEKNonce: wrapped.Nonce,
			Nonce:             nonce,
			Ciphertext:        payloadAEAD.Seal(nil, nonce, payloadBody, associatedData),
			PayloadKeys:       envelopeAAD.PayloadKeys,
		}
		_, err = DecryptPayload(context.Background(), keyWrapper, encrypted, aad)
		require.Error(t, err, "expected payload key mismatch to fail decrypt for keys %v", payloadKeys)
	}
}

func TestPayloadKeysAreOrderInsensitive(t *testing.T) {
	keyWrapper := testWrapper(t)
	aad := testAAD()
	aad.Kind = KindOAuthTokenSet
	payload := Payload{
		KeyAccessToken:   "access",
		KeyRefreshToken:  "refresh",
		KeyTokenEndpoint: "https://example.com/token",
		KeyClientID:      "client-id",
		KeyResource:      "https://example.com/resource",
	}
	encrypted, err := EncryptPayload(context.Background(), keyWrapper, KindOAuthTokenSet, payload, aad)
	require.NoError(t, err, "encrypt")
	encrypted.PayloadKeys = []string{KeyTokenEndpoint, KeyResource, KeyRefreshToken, KeyClientID, KeyAccessToken}
	decrypted, err := DecryptPayload(context.Background(), keyWrapper, encrypted, aad)
	require.NoError(t, err, "decrypt reversed payload keys")
	require.Equal(t, "", cmp.Diff(payload, decrypted), "decrypted payload mismatch (-want +got)")
}

func TestRejectsMalformedAssociatedData(t *testing.T) {
	keyWrapper := testWrapper(t)
	aad := testAAD()
	encrypted, err := EncryptPayload(context.Background(), keyWrapper, KindGeneric, Payload{KeyValue: "secret"}, aad)
	require.NoError(t, err, "encrypt")
	cases := []struct {
		name string
		aad  AssociatedData
	}{
		{
			name: "empty org",
			aad: AssociatedData{
				SecretID:      "secret",
				VersionID:     "version",
				VersionNumber: 1,
				Kind:          KindGeneric,
				PayloadKeys:   []string{KeyValue},
			},
		},
		{
			name: "empty secret",
			aad: AssociatedData{
				OrgID:         "org",
				VersionID:     "version",
				VersionNumber: 1,
				Kind:          KindGeneric,
				PayloadKeys:   []string{KeyValue},
			},
		},
		{
			name: "empty version",
			aad: AssociatedData{
				OrgID:         "org",
				SecretID:      "secret",
				VersionNumber: 1,
				Kind:          KindGeneric,
				PayloadKeys:   []string{KeyValue},
			},
		},
		{
			name: "zero version number",
			aad: AssociatedData{
				OrgID:       "org",
				SecretID:    "secret",
				VersionID:   "version",
				Kind:        KindGeneric,
				PayloadKeys: []string{KeyValue},
			},
		},
		{
			name: "empty kind",
			aad: AssociatedData{
				OrgID:         "org",
				SecretID:      "secret",
				VersionID:     "version",
				VersionNumber: 1,
				PayloadKeys:   []string{KeyValue},
			},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			_, err := DecryptPayload(context.Background(), keyWrapper, encrypted, tt.aad)
			require.Error(t, err, "expected malformed AAD to fail decrypt")
			_, err = RewrapPayloadKey(context.Background(), keyWrapper, encrypted, tt.aad)
			require.Error(t, err, "expected malformed AAD to fail rewrap")
		})
	}
}

func TestLocalWrapperBindsAssociatedData(t *testing.T) {
	keyWrapper := testWrapper(t)
	dataKey := bytes.Repeat([]byte{7}, 32)
	wrapped, err := keyWrapper.WrapDataKey(context.Background(), dataKey, []byte("aad-a"))
	require.NoError(t, err, "wrap data key")
	_, err = keyWrapper.UnwrapDataKey(context.Background(), wrapped, []byte("aad-b"))
	require.Error(t, err, "expected unwrap with different associated data to fail")
}

func TestEncryptAndRewrapUseDistinctNonces(t *testing.T) {
	oldWrapper, err := NewLocalKeyWrapper("old-key",
		map[string][]byte{"old-key": []byte("0123456789abcdef0123456789abcdef")})
	require.NoError(t, err, "new old wrapper")
	rotatedWrapper, err := NewLocalKeyWrapper("new-key", map[string][]byte{
		"old-key": []byte("0123456789abcdef0123456789abcdef"),
		"new-key": []byte("abcdef0123456789abcdef0123456789"),
	})
	require.NoError(t, err, "new rotated wrapper")
	payloadNonces := map[string]bool{}
	dekNonces := map[string]bool{}
	for i := 1; i <= 1000; i++ {
		aad := testAAD()
		aad.VersionID = "version-" + strconv.Itoa(i)
		aad.VersionNumber = int32(i)
		encrypted, err := EncryptPayload(context.Background(), oldWrapper, KindGeneric, Payload{KeyValue: "secret"}, aad)
		require.NoError(t, err, "encrypt %d", i)
		if payloadNonces[string(encrypted.Nonce)] {
			t.Fatalf("duplicate payload nonce at iteration %d", i)
		}
		payloadNonces[string(encrypted.Nonce)] = true
		if dekNonces[string(encrypted.EncryptedDEKNonce)] {
			t.Fatalf("duplicate wrapped DEK nonce at iteration %d", i)
		}
		dekNonces[string(encrypted.EncryptedDEKNonce)] = true
		rewrapped, err := RewrapPayloadKey(context.Background(), rotatedWrapper, encrypted, aad)
		require.NoError(t, err, "rewrap %d", i)
		if dekNonces[string(rewrapped.EncryptedDEKNonce)] {
			t.Fatalf("duplicate rewrapped DEK nonce at iteration %d", i)
		}
		dekNonces[string(rewrapped.EncryptedDEKNonce)] = true
	}
}

func TestLocalWrapperSupportsKeyRotation(t *testing.T) {
	oldWrapper, err := NewLocalKeyWrapper("old-key",
		map[string][]byte{"old-key": []byte("0123456789abcdef0123456789abcdef")})
	require.NoError(t, err, "new old keyWrapper")
	aad := testAAD()
	payload := Payload{KeyValue: "secret"}
	oldEncrypted, err := EncryptPayload(context.Background(), oldWrapper, KindGeneric, payload, aad)
	require.NoError(t, err, "encrypt old")
	require.Equal(t, "old-key", oldEncrypted.KeyID, "old key id")

	rotatedWrapper, err := NewLocalKeyWrapper("new-key", map[string][]byte{
		"old-key": []byte("0123456789abcdef0123456789abcdef"),
		"new-key": []byte("abcdef0123456789abcdef0123456789"),
	})
	require.NoError(t, err, "new rotated keyWrapper")
	decrypted, err := DecryptPayload(context.Background(), rotatedWrapper, oldEncrypted, aad)
	require.NoError(t, err, "decrypt old with rotated keyWrapper")
	require.Equal(t, "", cmp.Diff(payload, decrypted), "decrypted payload mismatch (-want +got)")
	newEncrypted, err := EncryptPayload(context.Background(), rotatedWrapper, KindGeneric, payload, aad)
	require.NoError(t, err, "encrypt new")
	require.Equal(t, "new-key", newEncrypted.KeyID, "new key id")
}

func TestRewrapPayloadKeyReturnsUnchangedEnvelopeForActiveKey(t *testing.T) {
	keyWrapper := testWrapper(t)
	aad := testAAD()
	encrypted, err := EncryptPayload(context.Background(), keyWrapper, KindGeneric, Payload{KeyValue: "secret"}, aad)
	require.NoError(t, err, "encrypt")
	rewrapped, err := RewrapPayloadKey(context.Background(), keyWrapper, encrypted, aad)
	require.NoError(t, err, "rewrap active key")
	require.Equal(t, "", cmp.Diff(encrypted, rewrapped), "active-key rewrapped envelope mismatch (-want +got)")
}

func TestRewrapPayloadKeyRotatesEnvelopeWithoutReencryptingPayload(t *testing.T) {
	oldWrapper, err := NewLocalKeyWrapper("old-key",
		map[string][]byte{"old-key": []byte("0123456789abcdef0123456789abcdef")})
	require.NoError(t, err, "new old keyWrapper")
	aad := testAAD()
	payload := Payload{KeyValue: "secret"}
	encrypted, err := EncryptPayload(context.Background(), oldWrapper, KindGeneric, payload, aad)
	require.NoError(t, err, "encrypt")
	rotatedWrapper, err := NewLocalKeyWrapper("new-key", map[string][]byte{
		"old-key": []byte("0123456789abcdef0123456789abcdef"),
		"new-key": []byte("abcdef0123456789abcdef0123456789"),
	})
	require.NoError(t, err, "new rotated keyWrapper")
	rewrapped, err := RewrapPayloadKey(context.Background(), rotatedWrapper, encrypted, aad)
	require.NoError(t, err, "rewrap")
	require.Equal(t, "new-key", rewrapped.KeyID, "rewrapped key id")
	require.True(t, bytes.Equal(rewrapped.Ciphertext, encrypted.Ciphertext), "rewrap changed payload ciphertext")
	require.True(t, bytes.Equal(rewrapped.Nonce, encrypted.Nonce), "rewrap changed payload ciphertext")
	require.False(t, bytes.Equal(rewrapped.EncryptedDEK, encrypted.EncryptedDEK), "rewrap reused wrapped DEK or nonce")
	require.False(t, bytes.Equal(rewrapped.EncryptedDEKNonce, encrypted.EncryptedDEKNonce),
		"rewrap reused wrapped DEK or nonce")
	decrypted, err := DecryptPayload(context.Background(), rotatedWrapper, rewrapped, aad)
	require.NoError(t, err, "decrypt rewrapped")
	require.Equal(t, "", cmp.Diff(payload, decrypted), "decrypted payload mismatch (-want +got)")
	newOnlyWrapper, err := NewLocalKeyWrapper("new-key",
		map[string][]byte{"new-key": []byte("abcdef0123456789abcdef0123456789")})
	require.NoError(t, err, "new-only keyWrapper")
	_, err = DecryptPayload(context.Background(), newOnlyWrapper, rewrapped, aad)
	require.NoError(t, err, "decrypt rewrapped without old key")
}

func TestLocalWrapperRequiresConfiguredKey(t *testing.T) {
	_, err := NewLocalKeyWrapper("", map[string][]byte{"key": bytes.Repeat([]byte{1}, 32)})
	require.Error(t, err, "expected missing key id error")
	_, err = NewLocalKeyWrapper("key", map[string][]byte{"key": []byte("short")})
	require.Error(t, err, "expected short key error")
	_, err = NewLocalKeyWrapper("missing", map[string][]byte{"key": bytes.Repeat([]byte{1}, 32)})
	require.Error(t, err, "expected missing active key error")
	_, err = NewLocalKeyWrapper("key-a",
		map[string][]byte{"key-a": bytes.Repeat([]byte{1}, 32), "key-b": bytes.Repeat([]byte{1}, 32)})
	require.Error(t, err, "expected duplicate key material error")
	var keyWrapper *LocalKeyWrapper
	_, err = keyWrapper.ActiveKeyID(context.Background())
	require.Error(t, err, "expected nil keyWrapper error")
	_, err = keyWrapper.WrapDataKey(context.Background(), bytes.Repeat([]byte{1}, 32), []byte("aad"))
	require.Error(t, err, "expected nil keyWrapper wrap error")
	_, err = keyWrapper.UnwrapDataKey(
		context.Background(),
		WrappedDataKey{
			KeyID:      "key",
			WrappedBy:  DEKWrappedByLocal,
			Ciphertext: []byte("ciphertext"),
			Nonce:      bytes.Repeat([]byte{1}, 12),
		},
		[]byte("aad"),
	)
	require.Error(t, err, "expected nil keyWrapper unwrap error")
	wrapper, err := NewLocalKeyWrapper("key", map[string][]byte{"key": bytes.Repeat([]byte{1}, 32)})
	require.NoError(t, err, "new keyWrapper")
	_, err = wrapper.WrapDataKey(context.Background(), []byte("short"), []byte("aad"))
	require.Error(t, err, "expected short data key error")
	_, err = wrapper.UnwrapDataKey(
		context.Background(),
		WrappedDataKey{
			KeyID:      "missing",
			WrappedBy:  DEKWrappedByLocal,
			Ciphertext: []byte("ciphertext"),
			Nonce:      bytes.Repeat([]byte{1}, 12),
		},
		[]byte("aad"),
	)
	require.Error(t, err, "expected unknown key unwrap error")
	_, err = EncryptPayload(context.Background(), nil, KindGeneric, Payload{KeyValue: "secret"}, testAAD())
	require.Error(t, err, "expected nil keyWrapper encrypt error")
	_, err = DecryptPayload(context.Background(), nil,
		EncryptedPayload{EncryptionScheme: EncryptionSchemeAES256GCMEnvelopeV1}, testAAD())
	require.Error(t, err, "expected nil keyWrapper decrypt error")
	_, err = RewrapPayloadKey(context.Background(), nil,
		EncryptedPayload{EncryptionScheme: EncryptionSchemeAES256GCMEnvelopeV1}, testAAD())
	require.Error(t, err, "expected nil keyWrapper rewrap error")
}

func TestDecryptAndRewrapRejectShortUnwrappedDataKey(t *testing.T) {
	goodWrapper := testWrapper(t)
	aad := testAAD()
	encrypted, err := EncryptPayload(context.Background(), goodWrapper, KindGeneric, Payload{KeyValue: "secret"}, aad)
	require.NoError(t, err, "encrypt")
	badWrapper := shortDataKeyWrapper{activeKeyID: "new-key"}
	_, err = DecryptPayload(context.Background(), badWrapper, encrypted, aad)
	require.Error(t, err, "expected short unwrapped data key to fail decrypt")
	_, err = RewrapPayloadKey(context.Background(), badWrapper, encrypted, aad)
	require.Error(t, err, "expected short unwrapped data key to fail rewrap")
}

func TestEncryptAndRewrapRejectNonInvertibleWrapper(t *testing.T) {
	goodWrapper := testWrapper(t)
	aad := testAAD()
	encrypted, err := EncryptPayload(context.Background(), goodWrapper, KindGeneric, Payload{KeyValue: "secret"}, aad)
	require.NoError(t, err, "encrypt")
	badWrapper := nonInvertibleWrapper{base: goodWrapper, activeKeyID: "new-key"}
	_, err = EncryptPayload(context.Background(), badWrapper, KindGeneric, Payload{KeyValue: "secret"}, aad)
	require.Error(t, err, "expected non-invertible wrapper to fail encrypt")
	_, err = RewrapPayloadKey(context.Background(), badWrapper, encrypted, aad)
	require.Error(t, err, "expected non-invertible wrapper to fail rewrap")
}

func testWrapper(t *testing.T) *LocalKeyWrapper {
	t.Helper()
	keyWrapper, err := NewLocalKeyWrapper("test-key",
		map[string][]byte{"test-key": []byte("0123456789abcdef0123456789abcdef")})
	require.NoError(t, err, "new keyWrapper")
	return keyWrapper
}

type shortDataKeyWrapper struct {
	activeKeyID string
}

func (w shortDataKeyWrapper) ActiveKeyID(context.Context) (string, error) {
	return w.activeKeyID, nil
}

func (w shortDataKeyWrapper) WrapDataKey(context.Context, []byte, []byte) (WrappedDataKey, error) {
	return WrappedDataKey{}, errors.New("wrap should not be called")
}

func (w shortDataKeyWrapper) UnwrapDataKey(context.Context, WrappedDataKey, []byte) ([]byte, error) {
	return []byte("sixteen-byte-key"), nil
}

type nonInvertibleWrapper struct {
	base        KeyWrapper
	activeKeyID string
}

func (w nonInvertibleWrapper) ActiveKeyID(context.Context) (string, error) {
	return w.activeKeyID, nil
}

func (w nonInvertibleWrapper) WrapDataKey(
	ctx context.Context,
	dataKey []byte,
	associatedData []byte,
) (WrappedDataKey, error) {
	wrapped, err := w.base.WrapDataKey(ctx, dataKey, associatedData)
	if err != nil {
		return WrappedDataKey{}, err
	}
	wrapped.KeyID = w.activeKeyID
	return wrapped, nil
}

func (w nonInvertibleWrapper) UnwrapDataKey(
	ctx context.Context,
	wrapped WrappedDataKey,
	associatedData []byte,
) ([]byte, error) {
	if wrapped.KeyID != w.activeKeyID {
		return w.base.UnwrapDataKey(ctx, wrapped, associatedData)
	}
	return bytes.Repeat([]byte{3}, dataKeySize), nil
}

func testAAD() AssociatedData {
	return AssociatedData{
		OrgID:         "org",
		SecretID:      "secret",
		VersionID:     "version",
		VersionNumber: 1,
		Kind:          KindGeneric,
		PayloadKeys:   []string{KeyValue},
	}
}

func cloneEnvelope(encrypted EncryptedPayload) EncryptedPayload {
	encrypted.EncryptedDEK = append([]byte(nil), encrypted.EncryptedDEK...)
	encrypted.EncryptedDEKNonce = append([]byte(nil), encrypted.EncryptedDEKNonce...)
	encrypted.Nonce = append([]byte(nil), encrypted.Nonce...)
	encrypted.Ciphertext = append([]byte(nil), encrypted.Ciphertext...)
	encrypted.PayloadKeys = append([]string(nil), encrypted.PayloadKeys...)
	return encrypted
}

func TestStoredOAuthTokenEndpointPolicyAppliesOnWrite(t *testing.T) {
	wrapper := testWrapper(t)
	aad := testAAD()
	aad.Kind = KindOAuthTokenSet
	payload := Payload{
		KeyAccessToken: "access", KeyRefreshToken: "refresh", KeyClientID: "client",
		KeyTokenEndpoint: "https://issuer.example/token#", KeyResource: "https://mcp.example",
	}
	encrypted, err := EncryptPayload(t.Context(), wrapper, aad.Kind, payload, aad)
	require.NoError(t, err)
	decrypted, err := DecryptPayload(t.Context(), wrapper, encrypted, aad)
	require.NoError(t, err)
	require.Equal(t, payload, decrypted)
	material, err := OAuthTokenSetMaterialFromPayload(decrypted, OAuthAccessTokenLifetime{})
	require.NoError(t, err)
	_, err = CanonicalizeMaterial(material)
	require.ErrorIs(t, err, ErrInvalidOAuthTokenEndpoint)
	material.Refresh.TokenEndpoint = "https://issuer.example/token"
	_, err = CanonicalizeMaterial(material)
	require.NoError(t, err)
}
