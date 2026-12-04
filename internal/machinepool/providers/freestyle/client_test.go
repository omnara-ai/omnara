package freestyle

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/stretchr/testify/require"
)

func TestRESTClientUsesFreestyleVMLifecycle(t *testing.T) {
	paths := make([]string, 0, 6)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		paths = append(paths, r.Method+" "+r.URL.Path)
		switch r.Method + " " + r.URL.Path {
		case "POST /vms":
			var request createVMRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode create request: %v", err)
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			if request.SnapshotID != "snapshot-1" || request.Slug != "machine-1" ||
				request.AutoDeleteSeconds != -1 || !request.AutomaticRestart {
				t.Errorf("create request = %+v", request)
			}
			_ = json.NewEncoder(w).Encode(vm{ID: "vm-1", Slug: "machine-1", State: "starting"})
		case "GET /vms/vm-1":
			_ = json.NewEncoder(w).Encode(vm{ID: "vm-1", Slug: "machine-1", State: "running"})
		case "POST /vms/vm-1/resize":
			var request resizeVMRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil ||
				request.CPU != 2 || request.MemoryMB != 4096 {
				t.Errorf("resize request = %+v, error %v", request, err)
			}
			_ = json.NewEncoder(w).Encode(vm{ID: "vm-1", Resources: vmResources{CPU: 2, MemoryMB: 4096}})
		case "POST /vms/vm-1/start":
			_ = json.NewEncoder(w).Encode(vm{ID: "vm-1", State: "starting"})
		case "POST /vms/vm-1/exec-await":
			var request execVMRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil ||
				request.Command != "true" || request.LinuxUser != "root" || request.TimeoutMS != 30000 {
				t.Errorf("exec request = %+v, error %v", request, err)
			}
			statusCode := 0
			_ = json.NewEncoder(w).Encode(execVMResponse{StatusCode: &statusCode})
		case "DELETE /vms/vm-1":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := newRESTClient(server.URL, "test-token", server.Client())
	created, err := client.CreateVM(context.Background(), createVMRequest{
		SnapshotID:        "snapshot-1",
		Slug:              "machine-1",
		AutoDeleteSeconds: -1,
		AutomaticRestart:  true,
	})
	require.NoError(t, err, "create VM = %+v", created)
	require.Equal(t, "vm-1", created.ID, "create VM = %+v", created)
	current, found, err := client.GetVM(context.Background(), "vm-1")
	if err != nil || !found || current.State != "running" {
		t.Fatalf("get VM = %+v, found %v, error %v", current, found, err)
	}
	require.NoError(t, client.ResizeVM(context.Background(), "vm-1", resizeVMRequest{CPU: 2, MemoryMB: 4096}), "resize VM")
	_, err = client.StartVM(context.Background(), "vm-1")
	require.NoError(t, err, "start VM")
	_, err = client.ExecVM(context.Background(), "vm-1", execVMRequest{
		Command: "true", LinuxUser: "root", TimeoutMS: 30000,
	})
	require.NoError(t, err, "exec VM")
	require.NoError(t, client.DeleteVM(context.Background(), "vm-1"), "delete VM")
	require.Len(t, paths, 6, "request paths")
}

func TestRESTClientTreatsNotFoundAsAbsentAndSanitizesErrors(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/vms/missing" {
			w.Header().Set("Retry-After", "1")
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Retry-After", "3")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"code":"rate_limited","message":"provider secret"}`))
	}))
	defer server.Close()
	client := newRESTClient(server.URL, "test-token", server.Client())

	if _, found, err := client.GetVM(context.Background(), "missing"); err != nil || found {
		t.Fatalf("missing VM found = %v, error %v", found, err)
	}
	err := client.DeleteVM(context.Background(), "limited")
	require.Error(t, err, "sanitized API error")
	require.Contains(t, err.Error(), "rate_limited", "sanitized API error")
	require.NotContains(t, err.Error(), "provider secret", "sanitized API error")
	if delay, ok := providers.RetryAfter(err); !ok || delay != 3*time.Second {
		t.Fatalf("retry-after = %s, found %v", delay, ok)
	}
}

func TestRESTClientListsVMsByMetadata(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/vms" ||
			query.Get("metadata") != "omnara-installation:inst_x" ||
			query.Get("limit") != "100" || query.Get("offset") != "200" {
			t.Errorf("list request = %s %s", r.Method, r.URL.String())
		}
		_ = json.NewEncoder(w).Encode(vmList{VMs: []vm{{ID: "vm-1", State: "running"}}, TotalCount: 201})
	}))
	defer server.Close()

	page, err := newRESTClient(server.URL, "test-token", server.Client()).
		ListVMs(context.Background(), "omnara-installation:inst_x", 100, 200)
	if err != nil || len(page.VMs) != 1 || page.VMs[0].ID != "vm-1" || page.TotalCount != 201 {
		t.Fatalf("list VMs = %+v, error %v", page, err)
	}
}
