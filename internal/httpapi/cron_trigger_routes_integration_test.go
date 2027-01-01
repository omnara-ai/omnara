//go:build integration

package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestCronTriggerRoutes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)

	handler := newIntegrationServer(pool)

	project := bootstrapPublicHTTPProject(t, handler, "cron-triggers")
	profile := createPublicHTTPAgent(t, handler, project, "cron-triggers-profile", project.AdminToken)
	profileID := testutil.RequireType[string](t, profile["id"])
	triggersPath := project.ProjectPath + "/cron-triggers"

	created := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		triggersPath,
		`{"name":"daily-triage","target":{"type":"profile","agent_profile_id":"`+profileID+`"},`+
			`"cron":"0 9 * * 1-5","message_template":"Triage issues."}`,
		"idem-cron-trigger-create",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	)
	triggerID := testutil.RequireType[string](t, created["id"])
	if created["name"] != "daily-triage" {
		t.Fatalf("unexpected name: %+v", created)
	}
	if created["cron"] != "0 9 * * 1-5" {
		t.Fatalf("unexpected cron: %+v", created)
	}
	if created["timezone"] != "UTC" {
		t.Fatalf("expected default timezone UTC, got %+v", created)
	}
	if created["enabled"] != true {
		t.Fatalf("expected trigger enabled by default: %+v", created)
	}
	_, ok := created["delivery_mode"]
	require.False(t, ok, "delivery_mode must not be a top-level field: %+v", created)
	if created["last_fired_at"] != nil {
		t.Fatalf("expected null last_fired_at: %+v", created)
	}
	if created["next_fire_at"] == nil {
		t.Fatalf("expected next_fire_at for enabled trigger: %+v", created)
	}
	target := testutil.RequireType[map[string]any](t, created["target"])
	if target["type"] != "profile" || target["agent_profile_id"] != profileID {
		t.Fatalf("unexpected target: %+v", target)
	}

	_, ok = target["delivery_mode"]
	require.False(t, ok, "profile target must not expose delivery_mode: %+v", target)

	replayed := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		triggersPath,
		`{"name":"daily-triage","target":{"type":"profile","agent_profile_id":"`+profileID+`"},`+
			`"cron":"0 9 * * 1-5","message_template":"Triage issues."}`,
		"idem-cron-trigger-create",
		http.StatusOK,
		authHeaders(project.AdminToken),
	)
	if replayed["id"] != triggerID {
		t.Fatalf("idempotent replay returned different trigger: %v vs %v", replayed["id"], triggerID)
	}

	requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		triggersPath,
		`{"name":"daily-triage","target":{"type":"profile","agent_profile_id":"`+profileID+`"},`+
			`"cron":"0 10 * * *","message_template":"Duplicate name."}`,
		"idem-cron-trigger-duplicate-name",
		http.StatusConflict,
		authHeaders(project.AdminToken),
	)
	requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		triggersPath,
		`{"name":"bad-cron","target":{"type":"profile","agent_profile_id":"`+profileID+`"},`+
			`"cron":"not a cron","message_template":"Bad cron."}`,
		"idem-cron-trigger-bad-cron",
		http.StatusBadRequest,
		authHeaders(project.AdminToken),
	)
	requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		triggersPath,
		`{"name":"bad-timezone","target":{"type":"profile","agent_profile_id":"`+profileID+`"},`+
			`"cron":"0 9 * * *","timezone":"Not/AZone","message_template":"Bad timezone."}`,
		"idem-cron-trigger-bad-timezone",
		http.StatusBadRequest,
		authHeaders(project.AdminToken),
	)

	requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		triggersPath,
		`{"name":"profile-steering","target":{"type":"profile","agent_profile_id":"`+profileID+`","delivery_mode":"steering"},`+
			`"cron":"0 9 * * *","message_template":"Profile steering."}`,
		"idem-cron-trigger-profile-steering",
		http.StatusBadRequest,
		authHeaders(project.AdminToken),
	)
	requestJSONWithHeaders(t, handler, http.MethodPatch, triggersPath+"/"+triggerID,
		`{"target":{"type":"profile","agent_profile_id":"`+profileID+`","delivery_mode":"steering"}}`, "",
		http.StatusBadRequest, authHeaders(project.AdminToken))

	otherProject := bootstrapPublicHTTPProject(t, handler, "cron-triggers-foreign")
	foreignProfile := createPublicHTTPAgent(t, handler, otherProject, "cron-triggers-foreign-profile",
		otherProject.AdminToken)
	requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		triggersPath,
		`{"name":"foreign-target","target":{"type":"profile","agent_profile_id":"`+
			testutil.RequireType[string](t, foreignProfile["id"])+`"},`+
			`"cron":"0 9 * * *","message_template":"Foreign target."}`,
		"idem-cron-trigger-foreign-target",
		http.StatusNotFound,
		authHeaders(project.AdminToken),
	)

	launch := launchPublicHTTPAgent(t, handler, project, "cron-triggers-agent", project.AdminToken, http.StatusCreated)
	agentID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, launch["agent"])["id"])
	agentCreateBody := `{"name":"agent-nudge","target":{"type":"agent","agent_id":"` + agentID + `","delivery_mode":"steering"},` +
		`"cron":"30 8 * * *","timezone":"America/New_York","message_template":"Check the queue.",` +
		`"enabled":false}`
	agentTrigger := requestJSONWithHeaders(t, handler, http.MethodPost, triggersPath, agentCreateBody,
		"idem-cron-trigger-agent", http.StatusCreated, authHeaders(project.AdminToken))
	agentTriggerID := testutil.RequireType[string](t, agentTrigger["id"])
	agentReplay := requestJSONWithHeaders(t, handler, http.MethodPost, triggersPath,
		agentCreateBody, "idem-cron-trigger-agent", http.StatusOK, authHeaders(project.AdminToken))
	if agentReplay["id"] != agentTriggerID ||
		testutil.RequireType[map[string]any](t, agentReplay["target"])["delivery_mode"] != "steering" {
		t.Fatalf("idempotent replay must preserve target delivery mode: %+v", agentReplay)
	}
	requestJSONWithHeaders(t, handler, http.MethodPost, triggersPath,
		strings.Replace(agentCreateBody, `"steering"`, `"queued"`, 1),
		"idem-cron-trigger-agent", http.StatusConflict, authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodPost, triggersPath,
		strings.Replace(agentCreateBody, `"target":`, `"delivery_mode":"steering","target":`, 1),
		"", http.StatusBadRequest, authHeaders(project.AdminToken))
	if agentTrigger["timezone"] != "America/New_York" {
		t.Fatalf("unexpected timezone: %+v", agentTrigger)
	}
	if agentTrigger["enabled"] != false {
		t.Fatalf("expected disabled trigger: %+v", agentTrigger)
	}
	if agentTrigger["next_fire_at"] != nil {
		t.Fatalf("disabled trigger should have null next_fire_at: %+v", agentTrigger)
	}
	agentTarget := testutil.RequireType[map[string]any](t, agentTrigger["target"])
	if agentTarget["type"] != "agent" || agentTarget["agent_id"] != agentID {
		t.Fatalf("unexpected agent target: %+v", agentTarget)
	}
	if agentTarget["delivery_mode"] != "steering" {
		t.Fatalf("expected steering delivery_mode: %+v", agentTrigger)
	}
	_, ok = agentTrigger["delivery_mode"]
	require.False(t, ok, "delivery_mode must only appear on the agent target: %+v", agentTrigger)
	for _, body := range []string{
		`{"message_template":"Check the queue."}`,
		`{"target":{"type":"agent","agent_id":"` + agentID + `"}}`,
	} {
		preserved := requestJSONWithHeaders(t, handler, http.MethodPatch, triggersPath+"/"+agentTriggerID,
			body, "", http.StatusOK, authHeaders(project.AdminToken))
		if testutil.RequireType[map[string]any](t, preserved["target"])["delivery_mode"] != "steering" {
			t.Fatalf("patch without delivery_mode must preserve steering: %+v", preserved)
		}
	}
	otherLaunch := launchPublicHTTPAgent(t, handler, project, "other-cron-agent", project.AdminToken, http.StatusCreated)
	otherAgentID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, otherLaunch["agent"])["id"])
	for _, body := range []string{
		`{"delivery_mode":"queued"}`,
		`{"target":{"type":"profile","agent_profile_id":"` + profileID + `"}}`,
		`{"target":{"type":"agent","agent_id":"` + otherAgentID + `","delivery_mode":"queued"}}`,
		`{"message_template":"before\u0000after"}`,
		`{"message_template":"{{if .trigger.last_fired_at}}{{range 1000000000000000}}{{end}}{{end}}"}`,
	} {
		requestJSONWithHeaders(t, handler, http.MethodPatch, triggersPath+"/"+agentTriggerID,
			body, "", http.StatusBadRequest, authHeaders(project.AdminToken))
	}
	unchanged := requestJSONWithHeaders(t, handler, http.MethodGet, triggersPath+"/"+agentTriggerID,
		"", "", http.StatusOK, authHeaders(project.AdminToken))
	if unchanged["message_template"] != "Check the queue." {
		t.Fatalf("rejected patches must not change the trigger: %+v", unchanged)
	}
	requeued := requestJSONWithHeaders(t, handler, http.MethodPatch, triggersPath+"/"+agentTriggerID,
		`{"target":{"type":"agent","agent_id":"`+agentID+`","delivery_mode":"queued"}}`, "", http.StatusOK,
		authHeaders(project.AdminToken))
	if testutil.RequireType[map[string]any](t, requeued["target"])["delivery_mode"] != "queued" {
		t.Fatalf("expected delivery_mode patched to queued: %+v", requeued)
	}
	requestJSONWithHeaders(t, handler, http.MethodPatch, triggersPath+"/"+agentTriggerID,
		`{"target":{"type":"agent","agent_id":"`+agentID+`","delivery_mode":"immediate"}}`, "", http.StatusBadRequest,
		authHeaders(project.AdminToken))

	listed := requestJSONWithHeaders(t, handler, http.MethodGet, triggersPath, "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	require.Len(t, testutil.RequireType[[]any](t, listed["data"]), 2, "expected 2 cron triggers")
	if listed["next_cursor"] != nil {
		t.Fatalf("single full page should have null next_cursor, got %v", listed["next_cursor"])
	}

	byAgent := requestJSONWithHeaders(t, handler, http.MethodGet, triggersPath+"?agent_id="+agentID, "", "",
		http.StatusOK, authHeaders(project.AdminToken))
	agentRows := testutil.RequireType[[]any](t, byAgent["data"])
	if len(agentRows) != 1 || testutil.RequireType[map[string]any](t, agentRows[0])["id"] != agentTriggerID {
		t.Fatalf("agent_id filter returned wrong rows: %+v", agentRows)
	}
	byProfile := requestJSONWithHeaders(t, handler, http.MethodGet, triggersPath+"?agent_profile_id="+profileID, "", "",
		http.StatusOK, authHeaders(project.AdminToken))
	profileRows := testutil.RequireType[[]any](t, byProfile["data"])
	if len(profileRows) != 1 || testutil.RequireType[map[string]any](t, profileRows[0])["id"] != triggerID {
		t.Fatalf("agent_profile_id filter returned wrong rows: %+v", profileRows)
	}

	fetched := requestJSONWithHeaders(t, handler, http.MethodGet, triggersPath+"/"+triggerID, "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	if fetched["id"] != triggerID || fetched["message_template"] != "Triage issues." {
		t.Fatalf("unexpected trigger fetch: %+v", fetched)
	}

	renamed := requestJSONWithHeaders(t, handler, http.MethodPatch, triggersPath+"/"+triggerID,
		`{"name":"daily-triage-renamed"}`, "", http.StatusOK, authHeaders(project.AdminToken))
	if renamed["next_fire_at"] != fetched["next_fire_at"] {
		t.Fatalf("name-only patch must not reschedule: %v -> %v", fetched["next_fire_at"], renamed["next_fire_at"])
	}

	updated := requestJSONWithHeaders(t, handler, http.MethodPatch, triggersPath+"/"+triggerID,
		`{"cron":"0 7 * * *","enabled":false}`, "", http.StatusOK, authHeaders(project.AdminToken))
	if updated["cron"] != "0 7 * * *" {
		t.Fatalf("expected updated cron: %+v", updated)
	}
	if updated["enabled"] != false || updated["next_fire_at"] != nil {
		t.Fatalf("disabling should clear next_fire_at: %+v", updated)
	}
	if updatedTarget := testutil.RequireType[map[string]any](t,
		updated["target"]); updatedTarget["agent_profile_id"] != profileID {
		t.Fatalf("update must not change the target: %+v", updatedTarget)
	}

	reenabled := requestJSONWithHeaders(t, handler, http.MethodPatch, triggersPath+"/"+triggerID, `{"enabled":true}`,
		"", http.StatusOK, authHeaders(project.AdminToken))
	if reenabled["enabled"] != true || reenabled["next_fire_at"] == nil {
		t.Fatalf("re-enabling should schedule next_fire_at: %+v", reenabled)
	}

	requestJSONWithHeaders(t, handler, http.MethodPatch, triggersPath+"/"+triggerID, `{"cron":"still not a cron"}`, "",
		http.StatusBadRequest, authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodPatch, triggersPath+"/"+triggerID, `{"name":"agent-nudge"}`, "",
		http.StatusConflict, authHeaders(project.AdminToken))

	otherOrg := bootstrapPublicHTTPProject(t, handler, "cron-triggers-other-org")
	requestJSONWithHeaders(t, handler, http.MethodGet, triggersPath+"/"+triggerID, "", "", http.StatusNotFound,
		authHeaders(otherOrg.AdminToken))

	requestJSONWithHeaders(t, handler, http.MethodDelete, triggersPath+"/"+triggerID, "", "", http.StatusNoContent,
		authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodGet, triggersPath+"/"+triggerID, "", "", http.StatusNotFound,
		authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodDelete, triggersPath+"/"+triggerID, "", "", http.StatusNotFound,
		authHeaders(project.AdminToken))

	recreated := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		triggersPath,
		`{"name":"daily-triage","target":{"type":"profile","agent_profile_id":"`+profileID+`"},`+
			`"cron":"0 9 * * 1-5","message_template":"Triage issues."}`,
		"idem-cron-trigger-recreate",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	)
	if recreated["id"] == triggerID {
		t.Fatalf("recreate after delete should mint a new trigger id")
	}

	recreatedUUID := mustPublicHTTPID(t, publicid.KindCronTrigger, testutil.RequireType[string](t, recreated["id"]))
	requestJSONWithHeaders(t, handler, http.MethodDelete, project.ProjectPath, "", "", http.StatusNoContent,
		authHeaders(project.AdminToken))
	var triggerDeleted bool
	require.NoError(t, pool.QueryRow(ctx, "SELECT deleted_at IS NOT NULL FROM cron_triggers WHERE id = $1",
		recreatedUUID).Scan(&triggerDeleted), "load cron trigger after project deletion")
	require.True(t, triggerDeleted, "project deletion must soft delete its cron triggers")
}

func TestCronTriggerRunRoute(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	handler := newIntegrationServer(openIntegrationDB(t, ctx))
	project := bootstrapPublicHTTPProject(t, handler, "cron-run")
	profile := createPublicHTTPAgent(t, handler, project, "cron-run-profile", project.AdminToken)
	launch := launchPublicHTTPAgent(t, handler, project, "cron-run-agent", project.AdminToken, http.StatusCreated)
	agentID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, launch["agent"])["id"])
	triggersPath := project.ProjectPath + "/cron-triggers"
	create := func(name, target string) string {
		created := requestJSONWithHeaders(t, handler, http.MethodPost, triggersPath,
			`{"name":"`+name+`","target":`+target+`,"cron":"0 9 * * *","message_template":"Run.","enabled":false}`,
			"idem-"+name, http.StatusCreated, authHeaders(project.AdminToken))
		return testutil.RequireType[string](t, created["id"])
	}
	profileTriggerID := create("run-profile",
		`{"type":"profile","agent_profile_id":"`+testutil.RequireType[string](t, profile["id"])+`"}`)
	agentTriggerID := create("run-agent", `{"type":"agent","agent_id":"`+agentID+`"}`)

	ran := requestJSONWithHeaders(t, handler, http.MethodPost, triggersPath+"/"+profileTriggerID+"/run", "",
		"idem-run-profile", http.StatusOK, authHeaders(project.AdminToken))
	launchedID := testutil.RequireType[string](t, ran["agent_id"])
	if launchedID == agentID {
		t.Fatalf("profile run must launch a new agent: %+v", ran)
	}
	replayed := requestJSONWithHeaders(t, handler, http.MethodPost, triggersPath+"/"+profileTriggerID+"/run", "",
		"idem-run-profile", http.StatusOK, authHeaders(project.AdminToken))
	if replayed["agent_id"] != launchedID {
		t.Fatalf("replayed run returned %v, want %s", replayed["agent_id"], launchedID)
	}
	trigger := requestJSONWithHeaders(t, handler, http.MethodGet, triggersPath+"/"+profileTriggerID, "", "",
		http.StatusOK, authHeaders(project.AdminToken))
	if trigger["enabled"] != false || trigger["last_fired_at"] != nil || trigger["next_fire_at"] != nil {
		t.Fatalf("run must not change the schedule: %+v", trigger)
	}

	ran = requestJSONWithHeaders(t, handler, http.MethodPost, triggersPath+"/"+agentTriggerID+"/run", "",
		"idem-run-agent", http.StatusOK, authHeaders(project.AdminToken))
	if ran["agent_id"] != agentID {
		t.Fatalf("agent run returned %v, want %s", ran["agent_id"], agentID)
	}

	otherProject := bootstrapPublicHTTPProject(t, handler, "cron-run-foreign")
	requestJSONWithHeaders(t, handler, http.MethodPost,
		otherProject.ProjectPath+"/cron-triggers/"+profileTriggerID+"/run", "", "", http.StatusNotFound,
		authHeaders(otherProject.AdminToken))
	missing, err := publicid.Encode(publicid.KindCronTrigger, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	requestJSONWithHeaders(t, handler, http.MethodPost, triggersPath+"/"+missing+"/run", "", "",
		http.StatusNotFound, authHeaders(project.AdminToken))
}
