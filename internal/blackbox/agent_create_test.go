//go:build blackbox

package blackbox

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test 1: the happy path. Creating an agent from the suite profile and config
// returns the full launch state, and the agent is immediately readable.
func TestCreateAgentHappyPath(t *testing.T) {
	launched := createAgentForTest(t, "create agent", map[string]any{
		"profile": fx.profileID,
		"config":  fx.configID,
	}, uniqueKey(t, "create"))

	agentID := getString(t, launched, "agent.id")
	assert.True(t, strings.HasPrefix(agentID, "agt_"), "agent id %q does not have the agt_ public-id prefix", agentID)
	assert.Equal(t, "active", getString(t, launched, "agent.state"), "new agent state")
	assert.Equal(t, fx.orgID, getString(t, launched, "agent.org_id"), "agent org_id")
	assert.Equal(t, fx.projectID, getString(t, launched, "agent.project_id"), "agent project_id")
	assert.Equal(t, fx.configID, getString(t, launched, "agent_config.id"), "agent_config.id")
	if _, ok := launched["machine_bindings"].([]any); !ok {
		t.Errorf("machine_bindings missing or not an array: %v", launched["machine_bindings"])
	}

	fetched := api(t, "read agent back", http.MethodGet, fx.projectPath+"/agents/"+agentID, nil).
		requireStatus(t, http.StatusOK).json(t)
	assert.Equal(t, agentID, getString(t, fetched, "agent.id"), "GET returned agent id")
	assert.Equal(t, "active", getString(t, fetched, "agent.state"), "GET agent state")
}

// Test 2: creating an agent with an initial message queues that message as
// the agent's first input.
func TestCreateAgentWithInitialMessage(t *testing.T) {
	const message = "Blackbox suite initial message. Do not act on this."
	launched := createAgentForTest(t, "create agent with initial message",
		map[string]any{"profile": fx.profileID, "config": fx.configID, "message": message}, uniqueKey(t, "create"))

	agentInput, ok := launched["agent_input"].(map[string]any)
	if !ok {
		t.Fatalf("launch response has no agent_input object: %v", launched["agent_input"])
	}
	if inputID := getString(t, agentInput, "id"); !strings.HasPrefix(inputID, "ain_") {
		t.Errorf("agent_input.id %q does not have the ain_ public-id prefix", inputID)
	}
	assert.Equal(t, getString(t, launched, "agent.id"), getString(t, agentInput, "agent_id"), "agent_input.agent_id")
}

// Test 3: replaying the same create request with the same idempotency key
// returns 200 (not 201) with the same agent, and no duplicate is created.
func TestCreateAgentIdempotentReplay(t *testing.T) {
	key := uniqueKey(t, "replay")
	body := map[string]any{"profile": fx.profileID, "config": fx.configID}

	launched := createAgentForTest(t, "create agent", body, key)
	agentID := getString(t, launched, "agent.id")

	replayed := apiIdem(t, "repeat identical request (replay)", http.MethodPost, fx.projectPath+"/agents", body, key).
		requireStatus(t, http.StatusOK).json(t)
	assert.Equal(t, agentID, getString(t, replayed, "agent.id"), "replay returned agent")
	assert.Len(t, replayed, 1, "replay returned launch-only fields")
}

// Test 4: the first launch associated with an idempotency key wins. Reusing
// that key returns the current agent without applying a changed body.
func TestCreateAgentIdempotencyKeyFirstWriteWins(t *testing.T) {
	key := uniqueKey(t, "conflict")
	launched := createAgentForTest(t, "create agent",
		map[string]any{"profile": fx.profileID, "config": fx.configID}, key)

	conflicting := map[string]any{
		"profile": fx.profileID,
		"config":  fx.configID,
		"message": "different body under the same idempotency key",
	}
	replayed := apiIdem(t, "reuse key with different body",
		http.MethodPost, fx.projectPath+"/agents", conflicting, key).
		requireStatus(t, http.StatusOK).json(t)
	if got, want := getString(t, replayed, "agent.id"), getString(t, launched, "agent.id"); got != want {
		t.Errorf("changed replay returned agent %q, want original agent %q", got, want)
	}
	assert.Len(t, replayed, 1, "changed replay returned launch-only fields")
}

// Test 5: malformed create requests are rejected with 400 and a structured
// error body, before any agent is created. These are deployment spot checks
// only; the exhaustive validation matrix (field types, ID shapes, every
// route) is covered in-repo by the internal/httpapi strict-validation and
// OpenAPI contract tests.
func TestCreateAgentValidation(t *testing.T) {
	cases := []struct {
		name string
		body any
	}{
		{"missing config", map[string]any{"profile": fx.profileID}},
		{"malformed json", `{"config": `},
		{"unknown field", map[string]any{"config": fx.configID, "bogus_field": true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := apiIdem(t, "create with "+tc.name,
				http.MethodPost, fx.projectPath+"/agents", tc.body, uniqueKey(t, "validation"))
			res.requireStatus(t, http.StatusBadRequest)
			res.errorMessage(t)
		})
	}
}

// Test 6: a well-formed config ID that does not exist yields 404, not a
// server error or a silently misconfigured agent.
func TestCreateAgentUnknownConfig(t *testing.T) {
	// Flip one character in the middle of the real config ID. The result is
	// still a valid public ID (so it passes request validation) but refers to
	// a config that does not exist.
	missingConfigID := flipPublicIDChar(t, fx.configID)
	apiIdem(t, "create with nonexistent config id", http.MethodPost, fx.projectPath+"/agents",
		map[string]any{"config": missingConfigID}, uniqueKey(t, "missing")).
		requireStatus(t, http.StatusNotFound).errorMessage(t)
}

// Test 7: agent creation requires a valid bearer token.
func TestCreateAgentAuthentication(t *testing.T) {
	body := map[string]any{"profile": fx.profileID, "config": fx.configID}

	t.Run("no token", func(t *testing.T) {
		apiWith(t, http.MethodPost, fx.projectPath+"/agents", body,
			requestOptions{useAuth: false, note: "create without auth header"}).
			requireStatus(t, http.StatusUnauthorized).errorMessage(t)
	})
	t.Run("invalid token", func(t *testing.T) {
		apiWith(t, http.MethodPost, fx.projectPath+"/agents", body, requestOptions{
			useAuth:       true,
			tokenOverride: "not-an-omnara-token",
			note:          "create with invalid token",
		}).
			requireStatus(t, http.StatusUnauthorized).errorMessage(t)
	})
}

// Test 8: a config from one project cannot be used to launch an agent in a
// different project, even within the same org.
func TestCreateAgentProjectScoping(t *testing.T) {
	otherProject := apiIdem(t, "create second project", http.MethodPost, fx.orgPath+"/projects",
		map[string]any{"name": "Blackbox scoping " + fx.runID}, uniqueKey(t, "project")).
		requireStatus(t, http.StatusCreated).json(t)
	otherProjectPath := fx.orgPath + "/projects/" + getString(t, otherProject, "id")

	apiIdem(t, "create agent there with other project's config", http.MethodPost, otherProjectPath+"/agents",
		map[string]any{"config": fx.configID}, uniqueKey(t, "cross")).
		requireStatus(t, http.StatusNotFound).errorMessage(t)
}

// Test 9: the create/archive lifecycle. Archiving returns the agent, keeps it
// readable, and repeat archives are idempotent no-ops.
func TestCreateAgentArchiveLifecycle(t *testing.T) {
	launched := createAgentForTest(t, "create agent", map[string]any{
		"profile": fx.profileID,
		"config":  fx.configID,
	}, uniqueKey(t, "create"))
	agentID := getString(t, launched, "agent.id")
	agentPath := fx.projectPath + "/agents/" + agentID

	archived := api(t, "archive agent", http.MethodPost, agentPath+"/archive", nil).
		requireStatus(t, http.StatusOK).json(t)
	assert.Equal(t, "archived", getString(t, archived, "agent.state"), "archive response = %v, want state archived",
		archived)

	read := api(t, "read archived agent", http.MethodGet, agentPath, nil).
		requireStatus(t, http.StatusOK).json(t)
	assert.Equal(t, "archived", getString(t, read, "agent.state"), "archived agent read = %v, want state archived", read)

	rearchived := api(t, "archive again (idempotent)", http.MethodPost, agentPath+"/archive", nil).
		requireStatus(t, http.StatusOK).json(t)
	assert.Equal(t, "archived", getString(t, rearchived, "agent.state"),
		"repeat archive response = %v, want state archived", rearchived)

	// A well-formed agent ID that never existed still yields 404.
	api(t, "archive nonexistent agent id",
		http.MethodPost, fx.projectPath+"/agents/"+flipPublicIDChar(t, agentID)+"/archive", nil).
		requireStatus(t, http.StatusNotFound).errorMessage(t)
}

// flipPublicIDChar swaps one base32 character in the middle of a public ID so
// the result stays well-formed but points at a nonexistent resource.
func flipPublicIDChar(t *testing.T, id string) string {
	t.Helper()
	prefix, token, ok := strings.Cut(id, "_")
	require.True(t, ok, "unexpected public id shape: %q", id)
	require.GreaterOrEqual(t, len(token), 10, "unexpected public id shape: %q", id)
	chars := []byte(token)
	// Position 10 is mid-token: far from the base32 tail, so flipping it keeps
	// the decoded payload 16 bytes and non-nil.
	if chars[10] == 'a' {
		chars[10] = 'b'
	} else {
		chars[10] = 'a'
	}
	return prefix + "_" + string(chars)
}

// Test 10: concurrent creates with distinct idempotency keys all succeed and
// produce distinct agents that show up in the project listing.
func TestCreateAgentConcurrent(t *testing.T) {
	const workers = 8
	step(t, "launch %d parallel creates", workers)

	// Requests run on worker goroutines, so they collect errors instead of
	// failing the test directly, and all testing.T interaction (uniqueKey
	// calls t.Helper) happens on the test goroutine before workers start.
	type outcome struct {
		agentID string
		err     error
	}
	keys := make([]string, workers)
	scopes := make([]string, workers)
	for i := range workers {
		keys[i] = uniqueKey(t, fmt.Sprintf("worker-%d", i))
		scopes[i] = fmt.Sprintf("%s/worker-%d", t.Name(), i)
	}
	results := make([]outcome, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			res, err := fx.client.do(ctx, http.MethodPost, fx.projectPath+"/agents",
				map[string]any{"profile": fx.profileID, "config": fx.configID},
				requestOptions{
					useAuth:        true,
					idempotencyKey: keys[i],
					scope:          scopes[i],
					note:           "parallel create",
				})
			if err != nil {
				results[i].err = err
				return
			}
			if res.status != http.StatusCreated {
				results[i].err = fmt.Errorf("expected status 201, got %d\n%s", res.status, res.describe())
				return
			}
			var decoded struct {
				Agent struct {
					ID string `json:"id"`
				} `json:"agent"`
			}
			if err := json.Unmarshal(res.body, &decoded); err != nil {
				results[i].err = fmt.Errorf("decode launch response: %w\n%s", err, res.describe())
				return
			}
			if decoded.Agent.ID == "" {
				results[i].err = fmt.Errorf("launch response is missing agent ID\n%s", res.describe())
				return
			}
			results[i].agentID = decoded.Agent.ID
		}()
	}
	wg.Wait()

	seen := map[string]bool{}
	for i, r := range results {
		if r.err != nil {
			t.Errorf("concurrent create %d failed: %v", i, r.err)
			continue
		}
		registerAgentCleanup(t, r.agentID)
		if seen[r.agentID] {
			t.Errorf("concurrent create %d returned duplicate agent id %s", i, r.agentID)
		}
		seen[r.agentID] = true
	}
	if t.Failed() {
		return
	}

	listed := api(t, "list agents, verify all present", http.MethodGet, fx.projectPath+"/agents?limit=100", nil).
		requireStatus(t, http.StatusOK).json(t)
	inList := map[string]bool{}
	for _, raw := range testutil.RequireType[[]any](t, listed["data"]) {
		agent := testutil.RequireType[map[string]any](t, raw)
		if id, ok := agent["id"].(string); ok {
			inList[id] = true
		}
	}
	for id := range seen {
		if !inList[id] {
			t.Errorf("agent %s created concurrently is missing from the project agent list", id)
		}
	}
}
