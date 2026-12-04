//go:build integration

package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/crontrigger"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestCronTriggerFiringAndCascade(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newIntegrationServer(pool)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(integrationKeyWrapper()))
	service := crontrigger.NewService(store.Execution(), nil, testLogger())

	project := bootstrapPublicHTTPProject(t, handler, "cron-fire")
	profile := createPublicHTTPAgent(t, handler, project, "cron-fire-profile", project.AdminToken)
	profileID := testutil.RequireType[string](t, profile["id"])
	launch := launchPublicHTTPAgent(t, handler, project, "cron-fire-agent", project.AdminToken, http.StatusCreated)
	agentID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, launch["agent"])["id"])
	triggersPath := project.ProjectPath + "/cron-triggers"

	profileTrigger := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		triggersPath,
		`{"name":"daily-triage","target":{"type":"profile","agent_profile_id":"`+profileID+`"},`+
			`"cron":"0 9 * * *","message_template":"Triage {{ .trigger.name }} since [{{ .trigger.last_fired_at }}]."}`,
		"idem-cron-fire-profile-trigger",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	)
	profileTriggerID := testutil.RequireType[string](t, profileTrigger["id"])
	agentTrigger := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		triggersPath,
		`{"name":"agent-nudge","target":{"type":"agent","agent_id":"`+agentID+`"},`+
			`"cron":"0 9 * * *","message_template":"Nudge {{ .trigger.name }}."}`,
		"idem-cron-fire-agent-trigger",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	)
	agentTriggerID := testutil.RequireType[string](t, agentTrigger["id"])
	if testutil.RequireType[map[string]any](t, agentTrigger["target"])["delivery_mode"] != "queued" {
		t.Fatalf("expected default agent delivery_mode queued: %+v", agentTrigger)
	}

	idleStats, err := service.FireDueTriggers(ctx)
	require.NoError(t, err, "fire with nothing due")
	require.Equal(t, 0, idleStats.Claimed, "expected no due triggers before backdating, got %+v", idleStats)

	for _, publicTriggerID := range []string{profileTriggerID, agentTriggerID} {
		triggerUUID := mustPublicHTTPID(t, publicid.KindCronTrigger, publicTriggerID)
		_, err := pool.Exec(ctx,
			"UPDATE cron_triggers SET next_fire_after = transaction_timestamp() - interval '1 minute' WHERE id = $1",
			triggerUUID)
		require.NoError(t, err, "backdate cron trigger %s", publicTriggerID)
	}

	stats, err := service.FireDueTriggers(ctx)
	require.NoError(t, err, "fire due triggers")
	if stats.Claimed != 2 || stats.Launched != 1 || stats.Inputs != 1 ||
		stats.Failures != 0 || stats.Disabled != 0 {
		t.Fatalf("unexpected fire stats: %+v", stats)
	}

	fired := requestJSONWithHeaders(t, handler, http.MethodGet, triggersPath+"/"+profileTriggerID, "", "",
		http.StatusOK, authHeaders(project.AdminToken))
	if fired["last_fired_at"] == nil {
		t.Fatalf("fired trigger should have last_fired_at: %+v", fired)
	}
	if fired["next_fire_at"] == nil {
		t.Fatalf("fired trigger should have next_fire_at rescheduled: %+v", fired)
	}

	assertCronBacklogMessage(t, ctx, pool, handler, project, agentID, "Nudge agent-nudge.")

	agents := requestJSONWithHeaders(t, handler, http.MethodGet, project.ProjectPath+"/agents", "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	agentRows := testutil.RequireType[[]any](t, agents["data"])
	require.Len(t, agentRows, 2, "profile trigger should launch one new agent")
	launchedAgentID := ""
	for _, raw := range agentRows {
		row := testutil.RequireType[map[string]any](t, raw)
		if row["id"] != agentID {
			launchedAgentID = testutil.RequireType[string](t, row["id"])
		}
	}
	require.NotEmpty(t, launchedAgentID, "could not find cron-launched agent in %+v", agentRows)
	assertCronBacklogMessage(t, ctx, pool, handler, project, launchedAgentID, "Triage daily-triage since [].")

	repeatStats, err := service.FireDueTriggers(ctx)
	require.NoError(t, err, "refire after claim")
	require.Equal(t, 0, repeatStats.Claimed, "claimed triggers must not refire before their next schedule: %+v",
		repeatStats)

	profileTriggerUUID := mustPublicHTTPID(t, publicid.KindCronTrigger, profileTriggerID)
	_, err = pool.Exec(
		ctx,
		"UPDATE cron_triggers SET next_fire_after = transaction_timestamp() - interval '1 minute',"+
			" claimed_until = transaction_timestamp() + interval '5 minutes' WHERE id = $1",
		profileTriggerUUID,
	)
	require.NoError(t, err, "lease cron trigger")
	leasedStats, err := service.FireDueTriggers(ctx)
	require.NoError(t, err, "fire with active lease")
	require.Equal(t, 0, leasedStats.Claimed, "leased trigger must not be claimable: %+v", leasedStats)
	_, err = pool.Exec(ctx,
		"UPDATE cron_triggers SET claimed_until = transaction_timestamp() - interval '1 second' WHERE id = $1",
		profileTriggerUUID)
	require.NoError(t, err, "expire cron trigger lease")
	expiredStats, err := service.FireDueTriggers(ctx)
	require.NoError(t, err, "fire after lease expiry")
	require.Equal(t, 1, expiredStats.Claimed, "expired lease must be reclaimed and fired: %+v", expiredStats)
	require.Equal(t, 1, expiredStats.Launched, "expired lease must be reclaimed and fired: %+v", expiredStats)
	var claimedUntil *string
	require.NoError(t, pool.QueryRow(ctx, "SELECT claimed_until::text FROM cron_triggers WHERE id = $1",
		profileTriggerUUID).Scan(&claimedUntil), "load cron trigger lease")
	if claimedUntil != nil {
		t.Fatalf("completed firing must clear the claim lease, got %q", *claimedUntil)
	}

	agentTriggerUUID := mustPublicHTTPID(t, publicid.KindCronTrigger, agentTriggerID)
	beforeFailure := requestJSONWithHeaders(t, handler, http.MethodGet, triggersPath+"/"+agentTriggerID, "", "",
		http.StatusOK, authHeaders(project.AdminToken))
	_, err = pool.Exec(
		ctx,
		"UPDATE cron_triggers SET message_template = '{{ .missing }}',"+
			" next_fire_after = transaction_timestamp() - interval '1 minute' WHERE id = $1",
		agentTriggerUUID,
	)
	require.NoError(t, err, "corrupt cron trigger template")
	renderFailStats, err := service.FireDueTriggers(ctx)
	require.NoError(t, err, "fire trigger with broken template")
	if renderFailStats.Claimed != 1 || renderFailStats.Failures != 1 || renderFailStats.Inputs != 0 {
		t.Fatalf("broken template must fail without sending a message: %+v", renderFailStats)
	}
	renderFailed := requestJSONWithHeaders(t, handler, http.MethodGet, triggersPath+"/"+agentTriggerID, "", "",
		http.StatusOK, authHeaders(project.AdminToken))
	renderReport, ok := renderFailed["failure_report"].(map[string]any)
	require.True(t, ok, "render failure must be recorded in failure_report: %+v", renderFailed)
	require.Contains(t, testutil.RequireType[string](t, renderReport["message"]), "invalid message template",
		"unexpected failure report message: %+v", renderReport)
	if renderReport["will_retry"] != false || renderReport["failed_at"] == nil {
		t.Fatalf("render failure must be permanent with a timestamp: %+v", renderReport)
	}
	if renderFailed["next_fire_at"] == nil {
		t.Fatalf("permanent failure must still reschedule the trigger: %+v", renderFailed)
	}
	if renderFailed["last_fired_at"] != beforeFailure["last_fired_at"] {
		t.Fatalf("failed firing must not update last_fired_at: %v -> %v", beforeFailure["last_fired_at"],
			renderFailed["last_fired_at"])
	}
	assertCronBacklogMessage(t, ctx, pool, handler, project, agentID, "Nudge agent-nudge.")

	_, err = pool.Exec(
		ctx,
		"UPDATE cron_triggers SET message_template = 'Recovered {{ .trigger.name }}.',"+
			" next_fire_after = transaction_timestamp() - interval '3 minutes' WHERE id = $1",
		agentTriggerUUID,
	)
	require.NoError(t, err, "repair cron trigger template")
	recoveredStats, err := service.FireDueTriggers(ctx)
	require.NoError(t, err, "fire trigger with repaired template")
	if recoveredStats.Claimed != 1 || recoveredStats.Inputs != 1 || recoveredStats.Failures != 0 {
		t.Fatalf("repaired template must fire cleanly: %+v", recoveredStats)
	}
	recovered := requestJSONWithHeaders(t, handler, http.MethodGet, triggersPath+"/"+agentTriggerID, "", "",
		http.StatusOK, authHeaders(project.AdminToken))
	if recovered["failure_report"] != nil {
		t.Fatalf("successful firing must clear failure_report: %+v", recovered)
	}

	_, err = pool.Exec(
		ctx,
		"UPDATE cron_triggers SET cron_expression = '61 0 * * *',"+
			" next_fire_after = transaction_timestamp() - interval '1 minute' WHERE id = $1",
		agentTriggerUUID,
	)
	require.NoError(t, err, "corrupt cron trigger expression")
	disableStats, err := service.FireDueTriggers(ctx)
	require.NoError(t, err, "fire trigger with broken schedule")
	require.Equal(t, 0, disableStats.Claimed, "broken schedule must disable the trigger: %+v", disableStats)
	require.Equal(t, 1, disableStats.Disabled, "broken schedule must disable the trigger: %+v", disableStats)
	disabled := requestJSONWithHeaders(t, handler, http.MethodGet, triggersPath+"/"+agentTriggerID, "", "",
		http.StatusOK, authHeaders(project.AdminToken))
	if disabled["enabled"] != false || disabled["next_fire_at"] != nil {
		t.Fatalf("broken schedule must leave the trigger disabled: %+v", disabled)
	}
	disableReport, ok := disabled["failure_report"].(map[string]any)
	require.True(t, ok, "disable must be recorded in failure_report: %+v", disabled)
	if !strings.Contains(testutil.RequireType[string](t, disableReport["message"]), "invalid cron expression") ||
		disableReport["will_retry"] != false {
		t.Fatalf("unexpected disable failure report: %+v", disableReport)
	}

	requestJSONWithHeaders(t, handler, http.MethodDelete, project.ProjectPath+"/agent-profiles/"+profileID, "", "",
		http.StatusNoContent, authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodGet, triggersPath+"/"+profileTriggerID, "", "", http.StatusNotFound,
		authHeaders(project.AdminToken))

	requestJSONWithHeaders(t, handler, http.MethodPost, project.ProjectPath+"/agents/"+agentID+"/archive", "", "",
		http.StatusOK, authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodGet, triggersPath+"/"+agentTriggerID, "", "", http.StatusNotFound,
		authHeaders(project.AdminToken))

	requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		triggersPath,
		`{"name":"archived-target","target":{"type":"agent","agent_id":"`+agentID+`"},`+
			`"cron":"0 9 * * *","message_template":"Archived target."}`,
		"idem-cron-fire-archived-target",
		http.StatusBadRequest,
		authHeaders(project.AdminToken),
	)
}

func TestCronTriggerFiringSteeringDelivery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newIntegrationServer(pool)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(integrationKeyWrapper()))
	service := crontrigger.NewService(store.Execution(), nil, testLogger())

	project := bootstrapPublicHTTPProject(t, handler, "cron-steer")
	launch := launchPublicHTTPAgent(t, handler, project, "cron-steer-agent", project.AdminToken, http.StatusCreated)
	agentID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, launch["agent"])["id"])
	triggersPath := project.ProjectPath + "/cron-triggers"

	trigger := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		triggersPath,
		`{"name":"steer-nudge","target":{"type":"agent","agent_id":"`+agentID+`","delivery_mode":"steering"},`+
			`"cron":"0 9 * * *","message_template":"Steer {{ .trigger.name }}."}`,
		"idem-cron-steer-trigger",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	)
	triggerUUID := mustPublicHTTPID(t, publicid.KindCronTrigger, testutil.RequireType[string](t, trigger["id"]))
	_, err := pool.Exec(ctx,
		"UPDATE cron_triggers SET next_fire_after = transaction_timestamp() - interval '1 minute' WHERE id = $1",
		triggerUUID)
	require.NoError(t, err, "backdate cron trigger")

	stats, err := service.FireDueTriggers(ctx)
	require.NoError(t, err, "fire due triggers")
	if stats.Claimed != 1 || stats.Inputs != 1 || stats.Failures != 0 {
		t.Fatalf("unexpected fire stats: %+v", stats)
	}

	agentUUID := mustPublicHTTPID(t, publicid.KindAgent, agentID)
	var deliveryMode, text string
	require.NoError(t, pool.QueryRow(
		ctx,
		"SELECT input.delivery_mode, block.text_content FROM agent_inputs input"+
			" JOIN content_blocks block ON block.owner_agent_input_id = input.id AND block.block_kind = 'text'"+
			" WHERE input.agent_id = $1 AND input.input_kind = 'content'",
		agentUUID,
	).Scan(&deliveryMode, &text), "load cron input")
	require.Equal(t, "steering", deliveryMode, "cron input")
	require.Equal(t, "Steer steer-nudge.", text, "cron input")
}

func TestCronTriggerClaimFencing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newIntegrationServer(pool)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(integrationKeyWrapper()))

	project := bootstrapPublicHTTPProject(t, handler, "cron-fence")
	launch := launchPublicHTTPAgent(t, handler, project, "cron-fence-agent", project.AdminToken, http.StatusCreated)
	agentID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, launch["agent"])["id"])

	trigger := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		project.ProjectPath+"/cron-triggers",
		`{"name":"fence","target":{"type":"agent","agent_id":"`+agentID+`"},`+
			`"cron":"0 9 * * *","message_template":"Fence."}`,
		"idem-cron-fence-trigger",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	)
	triggerUUID := mustPublicHTTPID(t, publicid.KindCronTrigger, testutil.RequireType[string](t, trigger["id"]))

	_, err := pool.Exec(ctx,
		"UPDATE cron_triggers SET next_fire_after = transaction_timestamp() - interval '1 minute' WHERE id = $1",
		triggerUUID)
	require.NoError(t, err, "backdate cron trigger")
	firstClaim, err := store.Execution().ClaimDueCronTriggers(ctx, 10)
	require.NoError(t, err, "first claim")
	require.Len(t, firstClaim.Claimed, 1, "expected one claimed trigger, got %+v", firstClaim)
	stale := firstClaim.Claimed[0]

	_, err = pool.Exec(ctx,
		"UPDATE cron_triggers SET claimed_until = transaction_timestamp() - interval '1 second' WHERE id = $1",
		triggerUUID)
	require.NoError(t, err, "expire cron trigger lease")
	secondClaim, err := store.Execution().ClaimDueCronTriggers(ctx, 10)
	require.NoError(t, err, "second claim")
	require.Len(t, secondClaim.Claimed, 1, "expected the expired lease to be reclaimed, got %+v", secondClaim)
	current := secondClaim.Claimed[0]
	require.NotEqual(t, stale.ClaimToken, current.ClaimToken, "reclaim must mint a fresh claim token")

	staleDelivery := store.Execution().CreateCronTriggerAgentInput(ctx, executionstore.CreateCronTriggerAgentInputInput{
		Trigger:        stale,
		ContentBlocks:  []byte(`[{"type":"text","text":"Stale delivery."}]`),
		IdempotencyKey: "cron-fence-stale-input",
	})
	require.ErrorIs(t, staleDelivery, storeerr.ErrConflict, "stale delivery must conflict, got %v", staleDelivery)
	var inputCount int
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT count(*) FROM agent_inputs WHERE agent_id = $1 AND input_kind = 'content'", stale.Target.ID,
	).Scan(&inputCount), "count inputs after stale delivery")
	require.Equal(t, 0, inputCount, "stale claim must not deliver an input")

	staleComplete := store.Execution().CompleteCronTriggerFiring(ctx, executionstore.CompleteCronTriggerFiringInput{
		ProjectID:  stale.ProjectID,
		TriggerID:  stale.TriggerID,
		ClaimToken: stale.ClaimToken,
		Fired:      true,
	})
	require.ErrorIs(t, staleComplete, storeerr.ErrConflict, "stale completion must conflict, got %v", staleComplete)
	staleFailure := store.Execution().RecordCronTriggerFailure(ctx, executionstore.CronTriggerFailureParams{
		ProjectID:  stale.ProjectID,
		TriggerID:  stale.TriggerID,
		ClaimToken: stale.ClaimToken,
		Message:    "stale worker failure",
		WillRetry:  true,
	})
	require.ErrorIs(t, staleFailure, storeerr.ErrConflict, "stale failure recording must conflict, got %v", staleFailure)
	var claimHeld, fireRecorded bool
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT claimed_until IS NOT NULL, last_fired_at IS NOT NULL FROM cron_triggers WHERE id = $1",
		triggerUUID).Scan(&claimHeld, &fireRecorded), "load cron trigger claim state")
	require.True(t, claimHeld, "stale writes must not touch the active claim")
	require.False(t, fireRecorded, "stale writes must not touch the active claim")

	require.NoError(t, store.Execution().CompleteCronTriggerFiring(ctx, executionstore.CompleteCronTriggerFiringInput{
		ProjectID:  current.ProjectID,
		TriggerID:  current.TriggerID,
		ClaimToken: current.ClaimToken,
		Fired:      true,
	}), "current claim completion")
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT claimed_until IS NOT NULL, last_fired_at IS NOT NULL FROM cron_triggers WHERE id = $1",
		triggerUUID).Scan(&claimHeld, &fireRecorded), "load cron trigger completion state")
	require.False(t, claimHeld, "holder completion must clear the claim and record the firing")
	require.True(t, fireRecorded, "holder completion must clear the claim and record the firing")
}

func assertCronBacklogMessage(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	handler http.Handler,
	project publicHTTPProject,
	agentPublicID string,
	wantText string,
) {
	t.Helper()
	backlog := requestJSONWithHeaders(t, handler, http.MethodGet,
		project.ProjectPath+"/agents/"+agentPublicID+"/inputs/backlog", "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	data := testutil.RequireType[[]any](t, backlog["data"])
	require.Len(t, data, 1, "expected 1 queued cron input for %s", agentPublicID)
	inputUUID := mustPublicHTTPID(t, publicid.KindAgentInput,
		testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, data[0])["id"]))
	var text string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT text_content FROM content_blocks WHERE owner_agent_input_id = $1 AND block_kind = 'text'",
		inputUUID).Scan(&text), "load cron input content block")
	require.Equal(t, wantText, text, "cron input text")
}
