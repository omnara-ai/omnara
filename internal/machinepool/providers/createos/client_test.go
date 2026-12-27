package createos

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func newTestRESTClient(t *testing.T, handler http.HandlerFunc) *restClient {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	return newRESTClient(server.URL, "test-token", server.Client())
}

func TestCreateOSRESTClientSendsTheAPIKeyAndUnwrapsTheEnvelope(t *testing.T) {
	client := newTestRESTClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "test-token" {
			t.Errorf("api key header = %q", r.Header.Get("X-Api-Key"))
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		if r.URL.Path != "/v1/shapes" {
			t.Errorf("shapes path = %q", r.URL.Path)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"data":[{"id":"s-1vcpu-1gb","vcpu":1,"mem_mib":1024}]}}`))
	})
	shapes, err := client.ListShapes(context.Background())
	require.NoError(t, err, "list shapes")
	if len(shapes) != 1 || shapes[0].ID != "s-1vcpu-1gb" || shapes[0].VCPU != 1 || shapes[0].MemMiB != 1024 {
		t.Fatalf("shapes = %+v, want the catalog entry", shapes)
	}
}

func TestCreateOSRESTClientCreatesSandboxesWithTheRequestedShape(t *testing.T) {
	var received map[string]json.RawMessage
	client := newTestRESTClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/sandboxes" {
			t.Errorf("create request = %s %s", r.Method, r.URL.Path)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Errorf("decode create request: %v", err)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"id":"sb-123","name":"omnara-abc"}}`))
	})
	created, err := client.CreateSandbox(context.Background(), createSandboxRequest{
		Shape:  "s-1vcpu-1gb",
		RootFS: "devbox:1",
		Name:   "omnara-abc",
		Envs:   map[string]string{"OMNARA_API_URL": "https://api.omnara.test/v1"},
	})
	require.NoError(t, err, "create sandbox")
	require.Equal(t, "sb-123", created.ID, "created sandbox = %+v, want sb-123", created)
	if _, ok := received["region"]; ok {
		t.Fatalf("create request = %s, want region omitted", received["region"])
	}
	if _, ok := received["bandwidth_quota_bytes"]; ok {
		t.Fatalf("create request = %s, want bandwidth quota omitted", received["bandwidth_quota_bytes"])
	}
	var shape string
	var envs map[string]string
	require.NoError(t, json.Unmarshal(received["shape"], &shape), "decode shape")
	require.NoError(t, json.Unmarshal(received["envs"], &envs), "decode envs")
	require.Equal(t, "s-1vcpu-1gb", shape, "create request = %+v, want the shape and env carried through", received)
	require.NotEmpty(t, envs["OMNARA_API_URL"], "create request = %+v, want the shape and env carried through", received)
}

func TestCreateOSRESTClientPagesThroughSandboxes(t *testing.T) {
	client := newTestRESTClient(t, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("status") != "running" || query.Get("limit") != "500" || query.Get("offset") != "1000" {
			t.Errorf("list query = %q", r.URL.RawQuery)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"data":[{"id":"sb-1"}],"pagination":{"total":1001}}}`))
	})
	items, total, err := client.ListSandboxes(context.Background(), sandboxStatusRunning, 500, 1000)
	require.NoError(t, err, "list sandboxes")
	require.Len(t, items, 1, "list sandboxes")
	require.Equal(t, 1001, total, "list sandboxes")
}

func TestCreateOSRESTClientTreatsAMissingSandboxAsAbsent(t *testing.T) {
	client := newTestRESTClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	target, found, err := client.GetSandbox(context.Background(), "sb-gone")
	require.NoError(t, err, "get sandbox")
	require.False(t, found, "get sandbox = %+v", target)
	require.Empty(t, target.ID, "get sandbox = %+v", target)
}

func TestCreateOSRESTClientDeletingAMissingSandboxSucceeds(t *testing.T) {
	client := newTestRESTClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("delete method = %s", r.Method)
		}
		w.WriteHeader(http.StatusNotFound)
	})
	require.NoError(t, client.DeleteSandbox(context.Background(), "sb-gone"), "delete sandbox")
}

func TestCreateOSRESTClientResumesSandboxes(t *testing.T) {
	client := newTestRESTClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/sandboxes/sb-123/resume" {
			t.Errorf("resume request = %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"status":"success","data":{"id":"sb-123","status":"resuming"}}`))
	})
	require.NoError(t, client.ResumeSandbox(context.Background(), "sb-123"), "resume sandbox")
}

func TestCreateOSRESTClientExecRequiresASuccessfulExit(t *testing.T) {
	for body, wantErr := range map[string]bool{
		`{"status":"success","data":{"result":{"exit_code":0}}}`:                             false,
		`{"status":"success","data":{"result":{"exit_code":7}}}`:                             true,
		`{"status":"success","data":{"result":{"exit_code":0,"error":"exec format error"}}}`: true,
		`{"status":"success","data":{}}`:                                                     true,
	} {
		var received commandRequest
		client := newTestRESTClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/v1/sandboxes/sb-123/exec" {
				t.Errorf("exec request = %s %s", r.Method, r.URL.Path)
			}
			if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
				t.Errorf("decode exec request: %v", err)
			}
			_, _ = w.Write([]byte(body))
		})
		err := client.Exec(context.Background(), "sb-123", commandRequest{Command: "curl", Args: []string{"-q"}})
		require.Equal(t, wantErr, err != nil, "exec with %s error = %v request = %+v", body, err, received)
		require.Equal(t, "curl", received.Command, "exec with %s error = %v request = %+v", body, err, received)
	}
}

func TestCreateOSRESTClientReportsAPIFailures(t *testing.T) {
	client := newTestRESTClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	_, err := client.ListShapes(context.Background())
	var apiErr apiError
	require.ErrorAs(t, err, &apiErr, "list shapes error")
	require.Equal(t, http.StatusInternalServerError, apiErr.StatusCode, "list shapes error")
}

func TestCreateOSRESTClientEscapesSandboxIDsInPaths(t *testing.T) {
	var path string
	client := newTestRESTClient(t, func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.EscapedPath()
		_, _ = w.Write([]byte(`{"status":"success","data":{"id":"sb-1"}}`))
	})
	_, _, err := client.GetSandbox(context.Background(), "sb/../secret")
	require.NoError(t, err, "get sandbox")
	require.Equal(t, "/v1/sandboxes/sb%2F..%2Fsecret", path, "request path")
}

func TestCreateOSRESTClientListsProcesses(t *testing.T) {
	client := newTestRESTClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/sandboxes/sb-123/processes" {
			t.Errorf("processes path = %q", r.URL.Path)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(
			`{"status":"success","data":{"processes":[{"process_id":"proc-1","state":"running","leader_exited":false}]}}`,
		))
	})
	processes, err := client.ListProcesses(context.Background(), "sb-123")
	require.NoError(t, err, "list processes")
	if len(processes) != 1 || processes[0].ID != "proc-1" || processes[0].State != "running" {
		t.Fatalf("processes = %+v, want the running daemon", processes)
	}
}

func TestCreateOSRESTClientStartsProcesses(t *testing.T) {
	var received commandRequest
	client := newTestRESTClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("create process method = %s", r.Method)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Errorf("decode create process request: %v", err)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"process_id":"proc-1","state":"starting"}}`))
	})
	created, err := client.CreateProcess(context.Background(), "sb-123", commandRequest{
		Command: "/bin/sh",
		Args:    []string{"-c", "true"},
	})
	require.NoError(t, err, "create process")
	require.Equal(t, "proc-1", created.ID, "created process = %+v, want proc-1", created)
	if received.Command != "/bin/sh" || len(received.Args) != 2 {
		t.Fatalf("create process request = %+v, want the command and args carried through", received)
	}
}
