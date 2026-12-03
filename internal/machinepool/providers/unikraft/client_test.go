package unikraft

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUnikraftRESTClientCreatePayloadAndDelete(t *testing.T) {
	var sawCreate bool
	var sawDelete bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("authorization header = %q", r.Header.Get("Authorization"))
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/instances":
			sawCreate = true
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode create body: %v", err)
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			if _, ok := body["scale_to_zero"]; ok {
				t.Errorf("create body must omit scale_to_zero: %+v", body)
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			if _, ok := body["timeout_s"]; ok {
				t.Errorf("create body must omit timeout_s: %+v", body)
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			if body["restart_policy"] != "never" {
				t.Errorf("restart_policy = %v", body["restart_policy"])
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			if body["vcpus"] != float64(1) || body["cpu"] != nil {
				t.Errorf("create body cpu fields = %+v, want vcpus only", body)
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			if body["volumes"] != nil {
				t.Errorf("create body must omit volumes: %+v", body)
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"status":"success","data":{"instances":[{"uuid":"uuid-1","name":"omnara-test"}]}}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/instances/uuid-1":
			sawDelete = true
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read delete body: %v", err)
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			if len(raw) != 0 {
				t.Errorf("delete body = %s, want empty", raw)
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"status":"success","data":{"instances":[{"uuid":"uuid-1"}]}}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
	}))
	defer server.Close()

	client, err := newTestRESTClient(server.URL, "test-token", server.Client())
	require.NoError(t, err, "new rest client")
	_, err = client.CreateInstance(context.Background(), createInstanceRequest{
		Name:          "omnara-test",
		Image:         "image",
		Args:          []string{},
		Env:           map[string]string{"X": "Y"},
		MemoryMB:      1024,
		VCPUs:         1,
		Autostart:     true,
		RestartPolicy: "never",
	})
	require.NoError(t, err, "create instance")
	require.NoError(t, client.DeleteInstanceByUUID(context.Background(), "uuid-1"), "delete instance")
	require.True(t, sawCreate, "saw create")
	require.True(t, sawDelete, "saw create")
}

func TestUnikraftRESTClientValidatesBaseURL(t *testing.T) {
	tests := []struct {
		name    string
		baseURL string
		wantErr bool
	}{
		{name: "origin", baseURL: "https://api.example.test"},
		{name: "origin with trailing slash", baseURL: "https://api.example.test/"},
		{name: "local http origin", baseURL: "http://127.0.0.1:1234", wantErr: true},
		{name: "remote http origin", baseURL: "http://api.example.test", wantErr: true},
		{name: "path", baseURL: "https://api.example.test/v1", wantErr: true},
		{name: "query", baseURL: "https://api.example.test?debug=1", wantErr: true},
		{name: "fragment", baseURL: "https://api.example.test#frag", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := normalizeAPIBaseURL(tt.baseURL)
			if tt.wantErr && err == nil {
				t.Fatal("expected error")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("normalize api base url: %v", err)
			}
		})
	}
}

func TestUnikraftRESTClientNameLookupUsesExactServerSideFilter(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/instances" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		if got := r.URL.Query().Get("details"); got != "false" {
			t.Errorf("details query = %q, want false", got)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read lookup body: %v", err)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		var lookup []struct {
			Name string `json:"name,omitempty"`
		}
		if err := json.Unmarshal(raw, &lookup); err != nil {
			t.Errorf("decode lookup body: %v", err)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		if len(lookup) != 1 || lookup[0].Name != "omnara-wanted" {
			t.Errorf("lookup body = %+v, want exact name lookup", lookup)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(
			`{"status":"success","data":{"instances":[{"status":"success","uuid":"uuid-wanted","name":"omnara-wanted"}]}}`,
		))
	}))
	defer server.Close()

	client, err := newTestRESTClient(server.URL, "test-token", server.Client())
	require.NoError(t, err, "new rest client")
	instance, found, err := client.GetInstanceByName(context.Background(), "omnara-wanted")
	require.NoError(t, err, "get instance by name")
	require.True(t, found, "lookup = %+v", instance)
	require.Equal(t, "uuid-wanted", instance.UUID, "lookup = %+v", instance)
}

func TestUnikraftRESTClientNameLookupTreatsItemNotFoundAsMissing(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/instances" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"status":"error","message":"Failed to perform all operations",` +
			`"data":{"instances":[{"status":"error","name":"omnara-missing","error":8}]}}`))
	}))
	defer server.Close()

	client, err := newTestRESTClient(server.URL, "test-token", server.Client())
	require.NoError(t, err, "new rest client")
	_, found, err := client.GetInstanceByName(context.Background(), "omnara-missing")
	require.NoError(t, err, "get instance by name")
	require.False(t, found, "expected missing instance to be classified as not found")
}

func TestUnikraftRESTClientNameLookupRejectsTopLevelErrors(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/instances" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"status":"error","errors":[{"status":404}],` +
			`"data":{"instances":[{"status":"error","name":"omnara-missing","error":8}]}}`))
	}))
	defer server.Close()

	client, err := newTestRESTClient(server.URL, "test-token", server.Client())
	require.NoError(t, err, "new rest client")
	_, found, err := client.GetInstanceByName(context.Background(), "omnara-missing")
	require.Error(t, err, "lookup with top-level errors = found")
	require.False(t, found, "lookup with top-level errors = found")
}

func TestUnikraftRESTClientNameLookupRejectsAmbiguousResponses(t *testing.T) {
	tests := []struct {
		name     string
		response string
	}{
		{name: "success envelope with no item", response: `{"status":"success","data":{"instances":[]}}`},
		{name: "error envelope with no item", response: `{"status":"error","data":{"instances":[]}}`},
		{
			name: "duplicate exact matches",
			response: `{"status":"success","data":{"instances":[` +
				`{"status":"success","uuid":"first","name":"omnara-duplicate"},` +
				`{"status":"success","uuid":"second","name":"omnara-duplicate"}]}}`,
		},
		{
			name: "success row with a different name",
			response: `{"status":"success","data":{"instances":[` +
				`{"status":"success","uuid":"uuid-1","name":"another-name"}]}}`,
		},
		{
			name: "not found row with a different name",
			response: `{"status":"error","data":{"instances":[` +
				`{"status":"error","name":"another-name","error":8}]}}`,
		},
		{
			name: "not found row without a name",
			response: `{"status":"error","data":{"instances":[` +
				`{"status":"error","error":8}]}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v1/instances" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
					http.Error(w, "test handler failed", http.StatusInternalServerError)
					return
				}
				_, _ = w.Write([]byte(tt.response))
			}))
			defer server.Close()

			client, err := newTestRESTClient(server.URL, "test-token", server.Client())
			require.NoError(t, err, "new rest client")
			_, found, err := client.GetInstanceByName(context.Background(), "omnara-duplicate")
			require.Error(t, err, "ambiguous lookup = found")
			require.False(t, found, "ambiguous lookup = found")
		})
	}
}

func TestUnikraftRESTClientRuntimeBatchLookupRequestsStateAndPreservesPartialResults(
	t *testing.T,
) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/instances" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		if got := r.URL.Query().Get("details"); got != "true" {
			t.Errorf("details query = %q, want true", got)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		var lookups []instanceUUIDLookup
		if err := json.NewDecoder(r.Body).Decode(&lookups); err != nil {
			t.Errorf("decode batch lookup: %v", err)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		if len(lookups) != 2 || lookups[0].UUID != "uuid-running" ||
			lookups[1].UUID != "uuid-missing" {
			t.Errorf("batch lookup = %+v", lookups)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"status":"partial_success","data":{"instances":[` +
			`{"status":"success","uuid":"uuid-running","name":"owned","state":"running"},` +
			`{"status":"error","uuid":"uuid-missing","error":8}]}}`))
	}))
	defer server.Close()

	client, err := newTestRESTClient(server.URL, "test-token", server.Client())
	require.NoError(t, err, "new rest client")
	batch, err := client.GetInstancesByUUIDs(context.Background(), []string{"uuid-running", "uuid-missing"})
	require.NoError(t, err, "get instances by uuid")
	require.False(t, batch.cleanEnvelope(), "partial-success batch must not be authoritative for exact confirmation")
	require.True(t, batch.successfulItemsAuthoritative(),
		"partial-success batch must preserve authoritative per-item results")
	if batch.EnvelopeStatus != responseStatusPartialSuccess || batch.HasEnvelopeErrors {
		t.Fatalf("batch envelope = %+v, want partial success without envelope errors", batch)
	}
	require.Len(t, batch.Instances, 2, "batch results")
	require.Equal(t, instanceState("running"), batch.Instances[0].State, "batch results")
	require.Equal(t, responseStatus("success"), batch.Instances[0].Status, "batch results")
	require.Equal(t, instanceNotFoundErrorCode, batch.Instances[1].Error, "batch results")
}

func TestUnikraftRESTClientRuntimeBatchPreservesMalformedErrorEnvelopeForFailOpenHandling(
	t *testing.T,
) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"error","data":{"instances":[` +
			`{"status":"success","uuid":"uuid-standby","name":"owned","state":"standby"}` +
			`]}}`))
	}))
	defer server.Close()

	client, err := newTestRESTClient(server.URL, "test-token", server.Client())
	require.NoError(t, err, "new rest client")
	batch, err := client.GetInstancesByUUIDs(context.Background(), []string{"uuid-standby"})
	require.NoError(t, err, "get instances by uuid")
	require.False(t, batch.cleanEnvelope(), "error batch unexpectedly authoritative: %+v", batch)
	require.False(t, batch.successfulItemsAuthoritative(), "error batch unexpectedly authoritative: %+v", batch)
	require.Len(t, batch.Instances, 1, "batch results")
	require.Equal(t, instanceStateStandby, batch.Instances[0].State, "batch results")
}

func TestUnikraftRESTClientUUIDLookupTreatsTypedErrorNotFoundAsMissing(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/instances/uuid-missing" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"status":"error","data":{"instances":[` +
			`{"status":"error","uuid":"uuid-missing","error":8}]}}`))
	}))
	defer server.Close()

	client, err := newTestRESTClient(server.URL, "test-token", server.Client())
	require.NoError(t, err, "new rest client")
	_, found, err := client.GetInstanceByUUID(context.Background(), "uuid-missing")
	require.NoError(t, err, "get instance by uuid")
	require.False(t, found, "typed per-item not-found must be classified as missing")
}

func TestUnikraftRESTClientUUIDLookupRejectsAmbiguousSuccess(t *testing.T) {
	tests := []struct {
		name string
		data string
	}{
		{name: "missing result", data: `{"instances":[]}`},
		{
			name: "duplicate results",
			data: `{"instances":[` +
				`{"status":"success","uuid":"uuid-1"},` +
				`{"status":"success","uuid":"uuid-1"}]}`,
		},
		{name: "missing uuid", data: `{"instances":[{"status":"success","state":"running"}]}`},
		{
			name: "mismatched uuid",
			data: `{"instances":[` +
				`{"status":"success","uuid":"uuid-2","state":"running"}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"status":"success","data":` + tt.data + `}`))
			}))
			defer server.Close()

			client, err := newTestRESTClient(server.URL, "test-token", server.Client())
			require.NoError(t, err, "new rest client")
			_, _, err = client.GetInstanceByUUID(context.Background(), "uuid-1")
			require.Error(t, err, "ambiguous uuid lookup must fail open with an error")
		})
	}
}

func TestUnikraftRESTClientUUIDLookupRejectsMismatchedNotFoundIdentity(t *testing.T) {
	tests := []struct {
		name     string
		response string
	}{
		{
			name: "mismatched uuid",
			response: `{"status":"error","data":{"instances":[` +
				`{"status":"error","uuid":"uuid-other","error":8}]}}`,
		},
		{
			name: "missing uuid",
			response: `{"status":"error","data":{"instances":[` +
				`{"status":"error","error":8}]}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v1/instances/uuid-wanted" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
					http.Error(w, "test handler failed", http.StatusInternalServerError)
					return
				}
				_, _ = w.Write([]byte(tt.response))
			}))
			defer server.Close()

			client, err := newTestRESTClient(server.URL, "test-token", server.Client())
			require.NoError(t, err, "new rest client")
			_, found, err := client.GetInstanceByUUID(context.Background(), "uuid-wanted")
			require.Error(t, err, "ambiguous not-found lookup = found")
			require.False(t, found, "ambiguous not-found lookup = found")
		})
	}
}

func TestUnikraftRESTClientRejectsLogicalErrorEnvelope(t *testing.T) {
	tests := []struct {
		name string
		call func(*restClient) error
	}{
		{
			name: "create",
			call: func(client *restClient) error {
				_, err := client.CreateInstance(context.Background(), createInstanceRequest{
					Name:          "omnara-test",
					Image:         "image",
					Args:          []string{},
					Env:           map[string]string{},
					MemoryMB:      1024,
					VCPUs:         1,
					Autostart:     true,
					RestartPolicy: "never",
				})
				return err
			},
		},
		{
			name: "delete",
			call: func(client *restClient) error {
				return client.DeleteInstanceByUUID(context.Background(), "uuid-1")
			},
		},
		{
			name: "get",
			call: func(client *restClient) error {
				_, _, err := client.GetInstanceByUUID(context.Background(), "uuid-1")
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(
					`{"status":"error","message":"bad env OMNARA_MACHINE_TOKEN=secret","errors":[{"status":409,"message":"secret"}]}`,
				))
			}))
			defer server.Close()

			client, err := newTestRESTClient(server.URL, "test-token", server.Client())
			require.NoError(t, err, "new rest client")
			err = tt.call(client)
			require.Error(t, err, "expected logical error envelope to fail")
			require.ErrorContains(t, err, "status 409", "error = %v, want sanitized provider status", err)
			require.NotContains(t, err.Error(), "secret", "provider error leaked response text: %v", err)
			require.NotContains(t, err.Error(), "OMNARA_MACHINE_TOKEN", "provider error leaked response text: %v", err)
		})
	}
}

func TestUnikraftAPIErrorDoesNotExposeProviderMessage(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(
			`{"status":"error","message":"bad env OMNARA_MACHINE_TOKEN=secret","errors":[{"status":400,"message":"secret"}]}`,
		))
	}))
	defer server.Close()

	client, err := newTestRESTClient(server.URL, "test-token", server.Client())
	require.NoError(t, err, "new rest client")
	err = client.DeleteInstanceByUUID(context.Background(), "uuid-1")
	require.Error(t, err, "expected error")
	require.NotContains(t, err.Error(), "secret", "provider error leaked response text: %v", err)
	require.NotContains(t, err.Error(), "OMNARA_MACHINE_TOKEN", "provider error leaked response text: %v", err)
}
