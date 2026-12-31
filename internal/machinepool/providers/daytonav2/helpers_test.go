package daytonav2

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil"
)

func testInstallationID() uuid.UUID {
	return uuid.MustParse("00000000-0000-0000-0000-000000000002")
}

func testMachineName(t *testing.T, machineID uuid.UUID) string {
	t.Helper()
	name, err := providers.MachineAllocationName(testInstallationID(), machineID)
	require.NoError(t, err, "machine allocation name")
	return name
}

func testProvisioning(t *testing.T, options map[string]string) executionstore.MachineProvisioningConfig {
	t.Helper()
	rawOptions := make(map[string]json.RawMessage, len(options))
	for name, value := range options {
		rawOptions[name] = testutil.MustRawJSON(t, value)
	}
	return executionstore.MachineProvisioningConfig{
		CPU: new(3), MemoryMB: new(4096), ProviderOptions: rawOptions,
	}
}

func testProvider(t *testing.T, cloud *fakeCloud, config string) *provider {
	t.Helper()
	t.Setenv("DAYTONA_V2_API_URL", cloud.url)
	p, err := newProvider(json.RawMessage(config), providers.RuntimeConfig{
		ProviderAuthToken: "test-key", OmnaraAPIURL: "https://api.omnara.test/v1",
	}, &http.Client{})
	require.NoError(t, err)
	return p
}

// fakeCloud serves the parts of the Daytona v2 API that the provider uses. Like
// the API, it returns the same sandbox for the same name until that sandbox is
// deleted, and refuses to delete a secret while a sandbox uses it.
type fakeCloud struct {
	url string

	mu            sync.Mutex
	status        string // the status of new sandboxes
	reason        string // why new sandboxes failed
	queuedReads   int    // reads that still see new sandboxes queued
	slowDeletion  bool
	refusals      map[string]fakeRefusal
	sandboxes     []*fakeSandbox
	secrets       map[string]fakeSecret
	calls         []string
	createRequest map[string]any
	searchLimit   string
}

type fakeRefusal struct {
	status     int
	code       string
	retryAfter string
}

type fakeSecret struct {
	Value          string   `json:"value"`
	AllowedDomains []string `json:"allowed_domains"`
}

type fakeProcess struct {
	Name         string            `json:"name"`
	ShellCommand string            `json:"shellCommand"`
	Env          map[string]string `json:"env"`
}

type fakeSandbox struct {
	id, name       string
	status, reason string
	labels         map[string]string
	request        []byte
	released       bool
	processes      []fakeProcess
}

func newFakeCloud(t *testing.T) *fakeCloud {
	t.Helper()
	cloud := &fakeCloud{status: "running", refusals: map[string]fakeRefusal{}, secrets: map[string]fakeSecret{}}
	mux := http.NewServeMux()
	for pattern, route := range map[string]struct {
		operation string
		handle    func(*http.Request, []byte) (int, any)
	}{
		"PUT /secrets/{name}":               {"set-secret", cloud.setSecret},
		"DELETE /secrets/{name}":            {"delete-secret", cloud.deleteSecret},
		"POST /sandboxes":                   {"create", cloud.create},
		"GET /sandboxes/search":             {"search", cloud.search},
		"GET /sandboxes/batch-wait":         {"wait", cloud.wait},
		"GET /sandboxes/{id}":               {"get", cloud.get},
		"DELETE /sandboxes/{id}":            {"delete", cloud.delete},
		"POST /sandboxes/{id}/access-token": {"access-token", cloud.accessToken},
		"POST /toolbox/{id}/processes":      {"start-process", cloud.startProcess},
	} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read %s request: %v", route.operation, err)
			}
			want := "Bearer test-key"
			if route.operation == "start-process" {
				want = "Bearer sandbox-token"
			}
			if got := r.Header.Get("Authorization"); got != want {
				t.Errorf("%s authorization = %q, want %q", route.operation, got, want)
			}
			cloud.mu.Lock()
			defer cloud.mu.Unlock()
			cloud.calls = append(cloud.calls, route.operation)
			var status int
			var response any
			if refusal, ok := cloud.refusals[route.operation]; ok {
				if refusal.retryAfter != "" {
					w.Header().Set("Retry-After", refusal.retryAfter)
				}
				status, response = refuse(refusal.status, refusal.code)
			} else {
				status, response = route.handle(r, body)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			if response != nil {
				_ = json.NewEncoder(w).Encode(response)
			}
		})
	}
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	cloud.url = server.URL
	return cloud
}

func refuse(status int, code string) (int, any) {
	return status, map[string]string{"code": code, "message": "refused by the fake", "source": "DAYTONA_API"}
}

func (c *fakeCloud) add(name, status string) *fakeSandbox {
	sandbox := &fakeSandbox{
		id: fmt.Sprintf("sbx_%d", len(c.sandboxes)+1), name: name, status: status,
		labels: map[string]string{"name": name, machineLabel: name},
	}
	c.sandboxes = append(c.sandboxes, sandbox)
	return sandbox
}

func (c *fakeCloud) find(id string) *fakeSandbox {
	if index := slices.IndexFunc(c.sandboxes, func(s *fakeSandbox) bool { return s.id == id }); index >= 0 {
		return c.sandboxes[index]
	}
	return nil
}

func (c *fakeCloud) called(operation string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	count := 0
	for _, call := range c.calls {
		if call == operation {
			count++
		}
	}
	return count
}

func (c *fakeCloud) record(sandbox *fakeSandbox) map[string]any {
	return map[string]any{
		"id": sandbox.id, "name": sandbox.name, "status": sandbox.status, "error": sandbox.reason,
		"class": "linux", "region_id": "us-east", "labels": sandbox.labels, "port_map": []any{},
		"cpu": 1.5, "cores_max": 1.5, "memory_mib": 4096, "disk_mib": 10240,
		"toolbox_proxy_url": c.url + "/toolbox", "access_token": "sandbox-token",
		"access_token_expires_at": timestamp(time.Hour),
	}
}

func timestamp(offset time.Duration) string {
	return time.Now().Add(offset).UTC().Format(time.RFC3339)
}

func (c *fakeCloud) setSecret(r *http.Request, body []byte) (int, any) {
	name := r.PathValue("name")
	if _, exists := c.secrets[name]; exists && r.Header.Get("If-None-Match") == "*" {
		return refuse(http.StatusPreconditionFailed, "SECRET_ALREADY_EXISTS")
	}
	var secret fakeSecret
	if err := json.Unmarshal(body, &secret); err != nil {
		return refuse(http.StatusBadRequest, "BAD_REQUEST")
	}
	c.secrets[name] = secret
	return http.StatusOK, map[string]any{
		"name": name, "allowed_domains": secret.AllowedDomains, "created_at": timestamp(0), "updated_at": timestamp(0),
	}
}

func (c *fakeCloud) deleteSecret(r *http.Request, _ []byte) (int, any) {
	name := r.PathValue("name")
	if _, exists := c.secrets[name]; !exists {
		return refuse(http.StatusNotFound, "NOT_FOUND")
	}
	for _, sandbox := range c.sandboxes {
		if sandbox.name != name || sandbox.status == "deleted" {
			continue
		}
		if sandbox.status == "deleting" {
			sandbox.status = "deleted"
		}
		return refuse(http.StatusConflict, "CONFLICT")
	}
	delete(c.secrets, name)
	return http.StatusNoContent, nil
}

func (c *fakeCloud) create(r *http.Request, body []byte) (int, any) {
	var request map[string]any
	if err := json.Unmarshal(body, &request); err != nil {
		return refuse(http.StatusBadRequest, "BAD_REQUEST")
	}
	c.createRequest = request
	name, _ := request["name"].(string)
	if r.Header.Get("Idempotency-Key") == "" {
		return refuse(http.StatusBadRequest, "BAD_REQUEST")
	}
	for _, sandbox := range c.sandboxes {
		if sandbox.name != name || sandbox.released {
			continue
		}
		if !bytes.Equal(sandbox.request, body) {
			return refuse(http.StatusConflict, "CONFLICT")
		}
		return http.StatusOK, c.record(sandbox)
	}
	sandbox := c.add(name, c.status)
	sandbox.reason, sandbox.request = c.reason, body
	if c.queuedReads > 0 {
		sandbox.status = "queued"
	}
	return http.StatusAccepted, c.record(sandbox)
}

func (c *fakeCloud) search(r *http.Request, _ []byte) (int, any) {
	c.searchLimit = r.URL.Query().Get("limit")
	var labels map[string]string
	if raw := r.URL.Query().Get("labels"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &labels); err != nil {
			return refuse(http.StatusBadRequest, "BAD_REQUEST")
		}
	}
	rows := []any{}
	for _, sandbox := range c.sandboxes {
		if labels["name"] == "" || sandbox.labels["name"] == labels["name"] {
			rows = append(rows, c.record(sandbox))
		}
	}
	return http.StatusOK, map[string]any{"sandboxes": rows, "total": len(rows), "total_relation": "eq"}
}

func (c *fakeCloud) wait(r *http.Request, _ []byte) (int, any) {
	rows := []any{}
	for id := range strings.SplitSeq(r.URL.Query().Get("ids"), ",") {
		if sandbox := c.find(id); sandbox != nil {
			if c.queuedReads--; sandbox.status == "queued" && c.queuedReads <= 0 {
				sandbox.status = c.status
			}
			rows = append(rows, c.record(sandbox))
		}
	}
	return http.StatusOK, map[string]any{"sandboxes": rows}
}

func (c *fakeCloud) get(r *http.Request, _ []byte) (int, any) {
	if sandbox := c.find(r.PathValue("id")); sandbox != nil {
		return http.StatusOK, c.record(sandbox)
	}
	return refuse(http.StatusNotFound, "NOT_FOUND")
}

func (*fakeCloud) accessToken(*http.Request, []byte) (int, any) {
	return http.StatusOK, map[string]any{
		"access_token": "sandbox-token", "token_type": "Bearer", "expires_at": timestamp(time.Hour),
		"operations": []string{},
	}
}

func (c *fakeCloud) delete(r *http.Request, _ []byte) (int, any) {
	sandbox := c.find(r.PathValue("id"))
	if sandbox == nil {
		return refuse(http.StatusNotFound, "NOT_FOUND")
	}
	sandbox.status, sandbox.released = "deleted", true
	if c.slowDeletion {
		sandbox.status = "deleting"
	}
	return http.StatusAccepted, c.record(sandbox)
}

func (c *fakeCloud) startProcess(r *http.Request, body []byte) (int, any) {
	sandbox := c.find(r.PathValue("id"))
	if sandbox == nil {
		return refuse(http.StatusNotFound, "NOT_FOUND")
	}
	var process fakeProcess
	if err := json.Unmarshal(body, &process); err != nil {
		return refuse(http.StatusBadRequest, "BAD_REQUEST")
	}
	for _, current := range sandbox.processes {
		if current.Name == process.Name {
			return refuse(http.StatusConflict, "NAME_CONFLICT")
		}
	}
	sandbox.processes = append(sandbox.processes, process)
	return http.StatusCreated, map[string]any{
		"id": "p_1", "kind": "exec", "state": "running", "cwd": "/root", "name": process.Name,
		"createdAt": timestamp(0), "stdin": "closed", "keepLogs": "on_exit_ttl",
		"truncatedHead": false,
	}
}
