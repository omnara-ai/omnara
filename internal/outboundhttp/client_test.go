package outboundhttp

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/stretchr/testify/require"
)

func TestPublicClientBlocksPrivateDestinations(t *testing.T) {
	client := NewPublicClient(PublicClientOptions{Timeout: time.Second})
	_, err := client.Get("http://127.0.0.1:1")
	require.ErrorIs(t, err, ssrf.ErrBlockedAddress, "request error = %v, want ErrBlockedAddress", err)
}

func TestPublicClientDoesNotUseAmbientProxy(t *testing.T) {
	client := NewPublicClient(PublicClientOptions{})
	cloner, ok := client.Transport.(interface{ Clone() *http.Transport })
	if !ok {
		t.Fatalf("transport type = %T, want an http.Transport", client.Transport)
	}
	require.Nil(t, cloner.Clone().Proxy, "public client uses an ambient proxy")
}

func TestPublicClientDoesNotFollowRedirects(t *testing.T) {
	var redirectedRequests atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirectedRequests.Add(1)
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()

	client := NewPublicClient(PublicClientOptions{AllowLoopback: true, Timeout: time.Second})
	response, err := client.Get(source.URL)
	require.NoError(t, err, "request")
	defer func() { _ = response.Body.Close() }()
	require.Equal(t, http.StatusTemporaryRedirect, response.StatusCode, "status")
	require.Equal(t, int32(0), redirectedRequests.Load(), "redirected requests")
}

func TestRejectedRedirectsReturnTypedError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/target", http.StatusTemporaryRedirect)
	}))
	defer server.Close()

	client := CloneRejectingRedirects(server.Client())
	response, err := client.Get(server.URL)
	if response != nil {
		_ = response.Body.Close()
	}
	require.ErrorIs(t, err, ErrRedirect, "request error = %v, want ErrRedirect", err)
}

func TestCloneWithoutRedirectsDoesNotMutateInput(t *testing.T) {
	client := &http.Client{Timeout: time.Second}
	secured := CloneWithoutRedirects(client)
	require.Nil(t, client.CheckRedirect, "input client was mutated")
	if secured == client || secured.Timeout != client.Timeout {
		t.Fatal("secured client must be a policy-preserving clone")
	}
}
