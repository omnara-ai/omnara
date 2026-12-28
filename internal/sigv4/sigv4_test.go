package sigv4

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/aws/smithy-go"
	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSignerApply(t *testing.T) {
	signer, err := NewSigner("bedrock-mantle", "us-west-2",
		credentials.NewStaticCredentialsProvider("AKIAEXAMPLE", "secret", "session-token"))
	require.NoError(t, err, "create signer")
	body := []byte(`{"model":"test"}`)
	request, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"https://bedrock-mantle.us-west-2.api.aws/v1/chat/completions", bytes.NewReader(body))
	require.NoError(t, err, "create request")
	require.NoError(t, signer.Apply(request), "sign request")
	authorization := request.Header.Get("Authorization")
	for _, want := range []string{
		"AWS4-HMAC-SHA256 Credential=AKIAEXAMPLE/",
		"/us-west-2/bedrock-mantle/aws4_request",
		"x-amz-content-sha256",
	} {
		assert.Contains(t, authorization, want, "Authorization header %q does not contain %q", authorization,
			want)
	}
	assert.Equal(t, "session-token", request.Header.Get("X-Amz-Security-Token"), "X-Amz-Security-Token")
	const expectedPayloadHash = "d50ed5ca99175e8e9191d49bd594c590623a297046d7cd095b6a7ee25734da06"
	assert.Equal(t, expectedPayloadHash, request.Header.Get("X-Amz-Content-Sha256"), "X-Amz-Content-Sha256")
	assert.NotContains(t, authorization, "content-length", "Authorization header signs content-length: %q",
		authorization)
	t.Run("expired credentials are not signed", func(t *testing.T) {
		provider := aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{
				AccessKeyID: "ASIAEXPIRED", SecretAccessKey: "expired-secret",
				CanExpire: true, Expires: time.Now().Add(-time.Hour),
			}, nil
		})
		expiredSigner, err := NewSigner("bedrock-mantle", "us-west-2", provider)
		require.NoError(t, err)
		request, err := http.NewRequest(http.MethodPost,
			"https://bedrock-mantle.us-west-2.api.aws/v1/chat/completions", nil)
		require.NoError(t, err)
		require.ErrorContains(t, expiredSigner.Apply(request), "expired")
		require.Empty(t, request.Header.Get("Authorization"))
	})

	gotBody, err := io.ReadAll(request.Body)
	require.NoError(t, err, "read request body")
	require.True(t, bytes.Equal(gotBody, body), "signed body = %s, want %s", gotBody, body)
}

func TestSignerApplyRejectsNonReplayableBody(t *testing.T) {
	signer, err := NewSigner("bedrock-mantle", "us-west-2",
		credentials.NewStaticCredentialsProvider("AKIAEXAMPLE", "secret", ""))
	require.NoError(t, err, "create signer")
	request, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"https://bedrock-mantle.us-west-2.api.aws/v1/chat/completions",
		io.NopCloser(strings.NewReader(`{"model":"test"}`)))
	require.NoError(t, err, "create request")
	if err := signer.Apply(request); err == nil || !strings.Contains(err.Error(), "must be replayable") {
		t.Fatalf("sign non-replayable request error = %v", err)
	}
}

func TestAssumeRoleCredentialProvider(t *testing.T) {
	expires := time.Now().Add(time.Hour)
	client := assumeRoleClientFunc(func(
		_ context.Context,
		input *sts.AssumeRoleInput,
		_ ...func(*sts.Options),
	) (*sts.AssumeRoleOutput, error) {
		require.Equal(t, "arn:aws:iam::123456789012:role/ReadOnly", aws.ToString(input.RoleArn), "role ARN")
		require.Equal(t, "omnara", aws.ToString(input.RoleSessionName), "role session name")
		require.Equal(t, "external", aws.ToString(input.ExternalId), "external ID")
		return &sts.AssumeRoleOutput{Credentials: &types.Credentials{
			AccessKeyId:     aws.String("ASIAASSUMED"),
			SecretAccessKey: aws.String("assumed-secret"),
			SessionToken:    aws.String("assumed-session"),
			Expiration:      &expires,
		}}, nil
	})
	provider := newAssumeRoleCredentialProvider(client, "arn:aws:iam::123456789012:role/ReadOnly", "external")
	resolved, err := provider.Retrieve(context.Background())
	require.NoError(t, err, "assume role")
	require.Equal(t, "ASIAASSUMED", resolved.AccessKeyID, "resolved credentials = %+v", resolved)
	require.Equal(t, "assumed-secret", resolved.SecretAccessKey, "resolved credentials = %+v", resolved)
	require.Equal(t, "assumed-session", resolved.SessionToken, "resolved credentials = %+v", resolved)
	require.True(t, resolved.CanExpire, "resolved credentials = %+v", resolved)
	require.True(t, resolved.Expires.Equal(expires), "resolved credentials = %+v", resolved)
	for _, stsErr := range []error{
		errors.New("STS is unavailable"),
		&smithy.GenericAPIError{Code: "AccessDeniedException", Message: "STS denied the role"},
	} {
		t.Run(stsErr.Error(), func(t *testing.T) {
			calls := 0
			client := assumeRoleClientFunc(func(context.Context, *sts.AssumeRoleInput,
				...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
				calls++
				if calls == 2 {
					return nil, stsErr
				}
				accessKey, expires := "ASIAEXPIRED", time.Now().Add(-time.Hour)
				if calls >= 3 {
					accessKey, expires = "ASIARECOVERED", time.Now().Add(time.Hour)
				}
				return &sts.AssumeRoleOutput{Credentials: &types.Credentials{
					AccessKeyId: aws.String(accessKey), SecretAccessKey: aws.String("assumed-secret"),
					SessionToken: aws.String("assumed-session"), Expiration: &expires,
				}}, nil
			})
			provider := aws.NewCredentialsCache(newAssumeRoleCredentialProvider(client,
				"arn:aws:iam::123456789012:role/ReadOnly", "external"), func(options *aws.CredentialsCacheOptions) {
				options.ExpiryWindow = 30 * time.Second
			})
			resolved, err := provider.Retrieve(context.Background())
			require.NoError(t, err)
			require.True(t, resolved.Expired())
			signer, err := NewSigner("bedrock-mantle", "us-west-2", provider)
			require.NoError(t, err)
			request, err := http.NewRequest(http.MethodPost,
				"https://bedrock-mantle.us-west-2.api.aws/v1/chat/completions", nil)
			require.NoError(t, err)
			err = signer.Apply(request)
			require.ErrorIs(t, err, stsErr)
			require.Contains(t, err.Error(), stsErr.Error())
			require.Empty(t, request.Header.Get("Authorization"))
			require.Equal(t, 2, calls)
			require.NoError(t, signer.Apply(request))
			require.Contains(t, request.Header.Get("Authorization"), "Credential=ASIARECOVERED/")
			require.Equal(t, 3, calls)
			require.NoError(t, signer.Apply(request))
			require.Equal(t, 3, calls)
		})
	}
}

func TestResolveCredentialProviderScopesSecretVersionByRegion(t *testing.T) {
	cache := newTestCredentialCache(t)
	secretID := uuid.New()
	versionID := uuid.New()
	payload := testAssumeRolePayload()
	first, err := ResolveCredentialProvider(cache, secretID, versionID, "us-west-2", payload)
	require.NoError(t, err, "get first provider")
	sameRegion, err := ResolveCredentialProvider(cache, secretID, versionID, "us-west-2", payload)
	require.NoError(t, err, "get same-region provider")
	if first != sameRegion {
		t.Fatal("same secret version and region returned different providers")
	}
	differentRegion, err := ResolveCredentialProvider(cache, secretID, versionID, "us-east-1", payload)
	require.NoError(t, err, "get different-region provider")
	if first == differentRegion {
		t.Fatal("same secret version in different regions returned the same provider")
	}
}

func TestResolveCredentialProviderRequiresCacheForAssumeRole(t *testing.T) {
	_, err := ResolveCredentialProvider(nil, uuid.New(), uuid.New(), "us-west-2", testAssumeRolePayload())
	require.Error(t, err, "resolve role provider error")
	require.Contains(t, err.Error(), "credential cache is required", "resolve role provider error")
}

func TestResolveCredentialProviderReplacesRotatedSecret(t *testing.T) {
	cache := newTestCredentialCache(t)
	secretID := uuid.New()
	payload := testAssumeRolePayload()
	first, err := ResolveCredentialProvider(cache, secretID, uuid.New(), "us-west-2", payload)
	require.NoError(t, err, "get first provider")
	second, err := ResolveCredentialProvider(cache, secretID, uuid.New(), "us-west-2", payload)
	require.NoError(t, err, "get rotated provider")
	if first == second {
		t.Fatal("rotated secret version reused the previous provider")
	}
}

func TestResolveCredentialProviderEvictsLeastRecentlyUsed(t *testing.T) {
	cache := newTestCredentialCache(t)
	payload := testAssumeRolePayload()
	resolve := func(secretID, versionID uuid.UUID) aws.CredentialsProvider {
		t.Helper()
		provider, err := ResolveCredentialProvider(cache, secretID, versionID, "us-west-2", payload)
		require.NoError(t, err, "resolve provider")
		return provider
	}
	firstSecretID, firstVersionID := uuid.New(), uuid.New()
	first := resolve(firstSecretID, firstVersionID)
	secondSecretID, secondVersionID := uuid.New(), uuid.New()
	second := resolve(secondSecretID, secondVersionID)
	for range maxCredentialCacheEntries - 2 {
		resolve(uuid.New(), uuid.New())
	}
	resolve(firstSecretID, firstVersionID)
	resolve(uuid.New(), uuid.New())
	if got := resolve(firstSecretID, firstVersionID); got != first {
		t.Fatal("recently used provider was evicted")
	}
	if got := resolve(secondSecretID, secondVersionID); got == second {
		t.Fatal("least recently used provider was not evicted")
	}
	require.Equal(t, maxCredentialCacheEntries, cache.entries.Len(), "cache entries")
}

func newTestCredentialCache(t *testing.T) *CredentialCache {
	t.Helper()
	cache, err := NewCredentialCache()
	require.NoError(t, err, "create SigV4 credential cache")
	return cache
}

func testAssumeRolePayload() secrets.Payload {
	return secrets.Payload{
		secrets.KeyAWSAccessKeyID:     "AKIAEXAMPLE",
		secrets.KeyAWSSecretAccessKey: "secret",
		secrets.KeyAWSRoleARN:         "arn:aws:iam::123456789012:role/ReadOnly",
		secrets.KeyAWSExternalID:      "external",
	}
}

type assumeRoleClientFunc func(
	context.Context,
	*sts.AssumeRoleInput,
	...func(*sts.Options),
) (*sts.AssumeRoleOutput, error)

func (f assumeRoleClientFunc) AssumeRole(
	ctx context.Context,
	input *sts.AssumeRoleInput,
	options ...func(*sts.Options),
) (*sts.AssumeRoleOutput, error) {
	return f(ctx, input, options...)
}
