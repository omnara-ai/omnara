//go:build integration

package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/executionpolicy"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func TestAgentInputBacklogFullHTTP(t *testing.T) {
	t.Parallel()
	handler, _ := newMediaIntegrationHandler(t, t.Context())
	project := bootstrapPublicHTTPProject(t, handler, "backlog-cap")
	launch := launchPublicHTTPAgent(t, handler, project, "backlog-cap", project.AdminToken, http.StatusCreated)
	id := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, launch["agent"])["id"])
	path := project.ProjectPath + "/agents/" + id + "/inputs"
	body := `{"content_blocks":[{"type":"text","text":"pending"}]}`
	var last map[string]any
	for i := range 50 {
		last = requestJSONWithHeaders(t, handler, http.MethodPost, path, body, fmt.Sprintf("pending-%d", i),
			http.StatusCreated, authHeaders(project.AdminToken))
	}
	rejected := requestJSONWithHeaders(t, handler, http.MethodPost, path, body, "overflow",
		http.StatusConflict, authHeaders(project.AdminToken))
	require.Equal(t, storeerr.AgentBacklogFullCode, rejected["code"])
	require.Equal(t, "This agent already has 50 pending messages. "+
		"Wait for messages to be processed or cancel a pending message, then try again.", rejected["error"])
	replay := requestJSONWithHeaders(t, handler, http.MethodPost, path, body, "pending-49", http.StatusOK,
		authHeaders(project.AdminToken))
	require.NotNil(t, last["agent_input"])
	require.Equal(t, last["agent_input"], replay["agent_input"])
}

func TestAgentInputRechecksLastSlotAfterPreflightHTTP(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, secondKey string
		wantStatus      int
	}{
		{"same key replays", "first", http.StatusOK},
		{"different key conflicts", "second", http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			handler, pool := newMediaIntegrationHandler(t, ctx)
			project := bootstrapPublicHTTPProject(t, handler, "last-slot")
			launch := launchPublicHTTPAgent(t, handler, project, "last-slot", project.AdminToken, http.StatusCreated)
			id := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, launch["agent"])["id"])
			agentID, err := publicid.Decode(publicid.KindAgent, id)
			require.NoError(t, err)
			path := project.ProjectPath + "/agents/" + id + "/inputs"
			for i := range executionpolicy.MaxPendingAgentContentInputs - 1 {
				requestJSONWithHeaders(t, handler, http.MethodPost, path,
					`{"content_blocks":[{"type":"text","text":"pending"}]}`, fmt.Sprintf("seed-%d", i),
					http.StatusCreated, authHeaders(project.AdminToken))
			}

			// Use separate API replicas so both reach the row lock before either can fill
			// the last slot before the other has finished its unlocked preflight.
			blocker := integrationdb.BeginTx(t, ctx, pool)
			_, err = blocker.Exec(ctx, "SELECT id FROM agents WHERE id=$1 FOR UPDATE", agentID)
			require.NoError(t, err)
			replica := mediaHandlerForPool(t, ctx, pool)
			submit := func(handler http.Handler, key, text string) <-chan integrationdb.AsyncResult[*httptest.ResponseRecorder] {
				body := fmt.Sprintf(`{"content_blocks":[{"type":"text","text":%q}]}`, text)
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+project.AdminToken)
				req.Header.Set("Idempotency-Key", key)
				return integrationdb.RunAsync(func() (*httptest.ResponseRecorder, error) {
					return performRequest(handler, req), nil
				})
			}
			first := submit(handler, "first", "original")
			integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockAgentInProject", 1)
			second := submit(replica, tc.secondKey, "different")
			integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockAgentInProject", 2)
			require.NoError(t, blocker.Commit(ctx))

			created := integrationdb.AwaitSuccess(t, first, "first input")
			retried := integrationdb.AwaitSuccess(t, second, "second input")
			require.Equal(t, http.StatusCreated, created.Code, created.Body.String())
			require.Equal(t, tc.wantStatus, retried.Code, retried.Body.String())
			if tc.wantStatus == http.StatusOK {
				require.JSONEq(t, created.Body.String(), retried.Body.String())
			} else {
				require.Equal(t, storeerr.AgentBacklogFullCode, decodeJSONBody(t, retried)["code"])
			}
			var pending int
			require.NoError(t, pool.QueryRow(ctx,
				`SELECT count(*) FROM agent_inputs WHERE agent_id=$1 AND state='received' AND input_kind='content'`,
				agentID).Scan(&pending))
			require.Equal(t, executionpolicy.MaxPendingAgentContentInputs, pending)
		})
	}
}
