//go:build integration

package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/integrationblob"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestCustomToolResultAfterTimeout(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openIntegrationDB(t, ctx)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(integrationKeyWrapper()),
		storage.WithBlobStore(integrationblob.MustOpen(t, ctx)))
	handler := newIntegrationHTTPHandler(mustNewServer(t, store).Handler(), pool, store)
	project := bootstrapPublicHTTPProject(t, handler, "custom-timeout")
	launch := createHTTPRuntimeAgent(t, ctx, store, project.OrgUUID, project.ProjectUUID,
		project.AdminUserUUID, "custom-timeout")
	toolCall, runtime := recordHTTPToolCallForAgent(
		t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID, launch.Agent,
		"lookup_customer", toolcatalog.ToolTypeCustom, json.RawMessage(`{"email":"ada@example.com"}`), new(45),
	)
	ready, err := store.Execution().MarkToolCallReady(ctx, executionstore.MarkToolCallReadyInput{
		ProjectID: project.ProjectUUID, AgentID: launch.Agent.ID, ID: toolCall.ID, RuntimeLockID: runtime.ID,
	})
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolCallStateReady, ready.State)
	path := project.ProjectPath + "/agents/" + testPublicID(t, publicid.KindAgent, launch.Agent.ID) +
		"/tool-calls/" + testPublicID(t, publicid.KindToolCall, toolCall.ID)
	waiting := requestJSONWithHeaders(t, handler, http.MethodGet, path, "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	require.EqualValues(t, 45, waiting["timeout_seconds"])
	left := testutil.RequireType[float64](t, waiting["expires_in_ms"])
	require.Positive(t, left)
	require.LessOrEqual(t, left, float64(45_000))
	_, err = pool.Exec(ctx,
		`UPDATE tool_calls SET expires_at = statement_timestamp() - interval '1 second' WHERE id = $1`, toolCall.ID)
	require.NoError(t, err)

	late := requestJSONWithHeaders(t, handler, http.MethodPost, path+"/result",
		`{"outcome":"succeeded","content_blocks":[{"type":"text","text":"Too late."}]}`, "", http.StatusConflict,
		authHeaders(project.AdminToken))
	require.Equal(t, "tool_call_already_completed", late["code"])
	fetched := requestJSONWithHeaders(t, handler, http.MethodGet, path, "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	require.Equal(t, "completed", fetched["state"])
	require.NotContains(t, fetched, "expires_in_ms")
	record, err := store.Execution().GetToolCall(ctx, project.ProjectUUID, launch.Agent.ID, toolCall.ID)
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolResultOutcomeFailed, record.Outcome)
	require.JSONEq(t, `[{"type":"text","text":"No result was submitted within 45 seconds."}]`,
		string(record.ResultContentParts))
}
