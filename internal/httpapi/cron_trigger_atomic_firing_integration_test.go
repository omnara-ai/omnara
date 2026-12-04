//go:build integration

package httpapi

import (
	"context"
	"net/http"
	"testing"

	"github.com/omnara-ai/omnara/internal/crontrigger"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestCronTriggerAgentInputCompletionIsAtomic(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(integrationKeyWrapper()))
	service := crontrigger.NewService(store.Execution(), nil, testLogger())
	project := bootstrapPublicHTTPProject(t, handler, "cron-atomic")
	launch := launchPublicHTTPAgent(t, handler, project, "cron-atomic-agent", project.AdminToken, http.StatusCreated)
	agentID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, launch["agent"])["id"])
	agentUUID := mustPublicHTTPID(t, publicid.KindAgent, agentID)
	triggersPath := project.ProjectPath + "/cron-triggers"
	trigger := requestJSONWithHeaders(t, handler, http.MethodPost, triggersPath,
		`{"name":"atomic-nudge","target":{"type":"agent","agent_id":"`+agentID+`"},`+
			`"cron":"0 9 * * *","message_template":"Original message."}`,
		"idem-cron-atomic", http.StatusCreated, authHeaders(project.AdminToken))
	triggerID := testutil.RequireType[string](t, trigger["id"])
	triggerUUID := mustPublicHTTPID(t, publicid.KindCronTrigger, triggerID)
	_, err := pool.Exec(ctx,
		"UPDATE cron_triggers SET next_fire_after = transaction_timestamp() - interval '1 minute' WHERE id = $1",
		triggerUUID)
	require.NoError(t, err, "backdate cron trigger")
	// Fail at commit, after both the input and completion have been written.
	// Separate delivery/completion transactions would leave the input committed.
	_, err = pool.Exec(ctx, `
CREATE FUNCTION fail_cron_completion_commit() RETURNS trigger LANGUAGE plpgsql AS $function$
BEGIN
    IF OLD.claim_token IS NOT NULL AND NEW.claim_token IS NULL
       AND NEW.last_fired_at IS DISTINCT FROM OLD.last_fired_at THEN
        RAISE EXCEPTION 'injected cron completion commit failure';
    END IF;
    RETURN NEW;
END
$function$;
CREATE CONSTRAINT TRIGGER cron_completion_commit_failure
AFTER UPDATE ON cron_triggers DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION fail_cron_completion_commit();
`)
	require.NoError(t, err, "install completion commit failure")
	stats, err := service.FireDueTriggers(ctx)
	require.NoError(t, err, "fire with completion failure")
	if stats.Claimed != 1 || stats.Failures != 1 || stats.Inputs != 0 {
		t.Fatalf("failed commit must not count as delivery: %+v", stats)
	}
	var inputCount int
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT count(*) FROM agent_inputs WHERE agent_id = $1 AND input_kind = 'content'", agentUUID,
	).Scan(&inputCount), "count rolled-back inputs")
	require.Equal(t, 0, inputCount, "completion failure must roll back input delivery")
	var claimHeld, fireRecorded bool
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT claim_token IS NOT NULL, last_fired_at IS NOT NULL FROM cron_triggers WHERE id = $1", triggerUUID,
	).Scan(&claimHeld, &fireRecorded), "load failed firing state")
	require.True(t, claimHeld, "failed commit must preserve the unfinished occurrence")
	require.False(t, fireRecorded, "failed commit must preserve the unfinished occurrence")
	_, err = pool.Exec(ctx, "DROP TRIGGER cron_completion_commit_failure ON cron_triggers")
	require.NoError(t, err, "remove completion commit failure")
	requestJSONWithHeaders(t, handler, http.MethodPatch, triggersPath+"/"+triggerID,
		`{"target":{"type":"agent","agent_id":"`+agentID+`","delivery_mode":"steering"},`+
			`"message_template":"Updated message."}`,
		"", http.StatusOK, authHeaders(project.AdminToken))
	_, err = pool.Exec(ctx,
		"UPDATE cron_triggers SET claimed_until = transaction_timestamp() - interval '1 second' WHERE id = $1",
		triggerUUID)
	require.NoError(t, err, "expire failed claim")
	stats, err = service.FireDueTriggers(ctx)
	require.NoError(t, err, "retry edited trigger")
	if stats.Claimed != 1 || stats.Inputs != 1 || stats.Failures != 0 {
		t.Fatalf("edited trigger must retry without an idempotency conflict: %+v", stats)
	}
	var mode, message string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT input.delivery_mode, block.text_content FROM agent_inputs input"+
			" JOIN content_blocks block ON block.owner_agent_input_id = input.id AND block.block_kind = 'text'"+
			" WHERE input.agent_id = $1 AND input.input_kind = 'content'", agentUUID,
	).Scan(&mode, &message), "load retried input")
	require.Equal(t, "steering", mode, "retried input")
	require.Equal(t, "Updated message.", message, "retried input")
	completed := requestJSONWithHeaders(t, handler, http.MethodGet, triggersPath+"/"+triggerID,
		"", "", http.StatusOK, authHeaders(project.AdminToken))
	if completed["last_fired_at"] == nil || completed["failure_report"] != nil {
		t.Fatalf("successful delivery must complete the occurrence and clear its failure: %+v", completed)
	}
	stats, err = service.FireDueTriggers(ctx)
	require.NoError(t, err, "delivered occurrence must not be retried: stats=%+v", stats)
	require.Equal(t, 0, stats.Claimed, "delivered occurrence must not be retried: stats=%+v", stats)
}
