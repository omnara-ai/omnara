package kubernetes

import (
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/stretchr/testify/require"
)

func serverCA(server *httptest.Server) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
}

func credentialJSON(t *testing.T, ca, token string) string {
	t.Helper()
	raw, err := json.Marshal(providerCredential{CA: ca, Token: token})
	require.NoError(t, err)
	return string(raw)
}

func TestKubernetesClientSendsTokenOnlyToListedPrivateHosts(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good-token" {
			http.Error(w, `{"message":"Unauthorized"}`, http.StatusUnauthorized)
			return
		}
		if r.URL.String() != "/api/v1/namespaces/omnara-machines/pods?limit=1" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"kind":"PodList","items":[]}`))
	}))
	defer server.Close()
	listed, err := ssrf.ParseAllowlist([]string{server.Listener.Addr().String()})
	require.NoError(t, err)
	check := func(token string, allowlist *ssrf.Allowlist) error {
		machineProvider, err := newProvider(json.RawMessage(`{"api_base_url":"`+server.URL+`"}`), providers.RuntimeConfig{
			ProviderAuthToken: credentialJSON(t, serverCA(server), token),
			EndpointAllowlist: allowlist,
		})
		require.NoError(t, err)
		return machineProvider.CheckConnection(t.Context(), testMachineProvisioning(t, testImage, 1, 1024))
	}

	require.NoError(t, check("good-token", listed))
	require.ErrorIs(t, check("good-token", nil), ssrf.ErrBlockedAddress)
	require.EqualError(t, check("old-token", listed), "kubernetes ServiceAccount token is expired or invalid")
}

func TestKubernetesClientRejectsWebPages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<!doctype html>"))
	}))
	defer server.Close()
	client := &restClient{baseURL: server.URL, namespace: defaultNamespace, httpClient: server.Client()}
	_, err := client.ListPods(t.Context(), nil)
	require.ErrorContains(t, err, "decode kubernetes response")
}

func TestKubernetesClientPatchesOnlySecretOwner(t *testing.T) {
	var method, path, contentType, body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		method, path, contentType, body = r.Method, r.URL.Path, r.Header.Get("Content-Type"), string(raw)
		_, _ = w.Write([]byte(`{"kind":"Secret"}`))
	}))
	defer server.Close()
	client := &restClient{baseURL: server.URL, namespace: defaultNamespace, httpClient: server.Client()}
	owner := ownerReference{APIVersion: "v1", Kind: "Pod", Name: "machine", UID: "pod-1"}
	meta := objectMeta{Name: "machine-env", UID: "secret-1", ResourceVersion: "13"}
	require.NoError(t, client.SetSecretOwner(t.Context(), meta, owner))
	require.Equal(t, http.MethodPatch, method)
	require.Equal(t, "/api/v1/namespaces/omnara-machines/secrets/machine-env", path)
	require.Equal(t, "application/merge-patch+json", contentType)
	require.JSONEq(t, `{"metadata":{"uid":"secret-1","resourceVersion":"13","ownerReferences":[
		{"apiVersion":"v1","kind":"Pod","name":"machine","uid":"pod-1"}
	]}}`, body)
}

func TestKubernetesClientTreatsOnlyNotFoundAsMissing(t *testing.T) {
	for _, test := range []struct {
		status  int
		body    string
		missing bool
	}{
		{http.StatusNotFound, `{"kind":"Status","reason":"NotFound","message":"details"}`, true},
		{http.StatusNotFound, "404 page not found", false},
		{http.StatusInternalServerError, `{"reason":"NotFound"}`, false},
		{http.StatusForbidden, `{"kind":"Status","reason":"Forbidden","message":"details"}`, false},
		{http.StatusInternalServerError, `{"kind":"Status","reason":"InternalError","message":"details"}`, false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(test.status)
			_, _ = w.Write([]byte(test.body))
		}))
		client := &restClient{baseURL: server.URL, namespace: defaultNamespace, httpClient: server.Client()}
		_, podFound, podErr := client.InspectPod(t.Context(), "machine")
		_, secretFound, secretErr := client.InspectSecret(t.Context(), "machine-env")
		meta := objectMeta{Name: "machine", UID: "uid", ResourceVersion: "1"}
		deletePodErr := client.DeletePod(t.Context(), meta)
		deleteSecretErr := client.DeleteSecret(t.Context(), meta)
		server.Close()
		require.False(t, podFound || secretFound)
		for _, err := range []error{podErr, secretErr, deletePodErr, deleteSecretErr} {
			require.Equal(t, test.missing, err == nil, "HTTP %d %s: %v", test.status, test.body, err)
		}
	}
}

func TestKubernetesDeleteUsesPreconditionsAndPodGrace(t *testing.T) {
	meta := objectMeta{Name: "machine", UID: "id", ResourceVersion: "13"}
	var requests []string
	var bodies [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests = append(requests, r.Method+" "+r.URL.String())
		bodies = append(bodies, body)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()
	client := &restClient{baseURL: server.URL, namespace: defaultNamespace, httpClient: server.Client()}
	require.NoError(t, client.DeletePod(t.Context(), meta))
	require.NoError(t, client.DeleteSecret(t.Context(), meta))
	require.Error(t, client.DeleteSecret(t.Context(), objectMeta{Name: "machine", UID: "id"}))
	require.Error(t, client.DeletePod(t.Context(), objectMeta{Name: "machine", ResourceVersion: "13"}))
	require.Equal(t, []string{
		"DELETE /api/v1/namespaces/omnara-machines/pods/machine",
		"DELETE /api/v1/namespaces/omnara-machines/secrets/machine",
	}, requests)
	require.JSONEq(t, `{"preconditions":{"uid":"id","resourceVersion":"13"},"gracePeriodSeconds":2}`, string(bodies[0]))
	require.JSONEq(t, `{"preconditions":{"uid":"id","resourceVersion":"13"}}`, string(bodies[1]))
}
