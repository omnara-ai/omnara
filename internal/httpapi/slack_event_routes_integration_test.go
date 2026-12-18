//go:build integration

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	integrationruntime "github.com/omnara-ai/omnara/internal/integration"
	"github.com/omnara-ai/omnara/internal/integration/slack"
	"github.com/omnara-ai/omnara/internal/integrationdefinition"
	"github.com/omnara-ai/omnara/internal/interactionform"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/integrationblob"
	"github.com/omnara-ai/omnara/internal/testutil/integrationtest"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/stretchr/testify/require"
)

func TestSlackEventsIntegrationMentionCreatesIntegrationTargetInputAndDedupesMessageEvent(
	t *testing.T,
) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	slackServer := newSlackEventsTestServer(t)
	defer slackServer.Close()
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-mention")
	body := `{
		"type":"event_callback",
		"team_id":"T123",
		"api_app_id":"A123",
		"event_id":"Ev-app-mention-1",
		"authorizations":[{"team_id":"T123","user_id":"U_BOT","is_bot":true}],
		"event":{
			"type":"app_mention",
			"user":"U123",
			"user_profile":{"display_name":"Ada"},
			"text":"<@U_BOT> run",
			"channel":"C123",
			"channel_type":"channel",
			"ts":"111.222",
			"team":"T123"
		}
	}`
	response := requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, body, "", http.StatusOK,
		unitSlackSignedHeaders(body, "signing-secret"))
	var agentCount int
	require.NoError(
		t,
		pool.QueryRow(ctx, `SELECT count(*) FROM agents WHERE project_id=$1`, fixture.Project.ProjectUUID).
			Scan(&agentCount),
	)
	require.Zero(t, agentCount, "HTTP acknowledgement must not launch")
	var captured json.RawMessage
	var state string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT payload,state FROM integration_inbox WHERE project_id=$1 AND receipt_key=$2`,
		fixture.Project.ProjectUUID, "slack:Ev-app-mention-1").
		Scan(&captured, &state))
	require.Equal(t, body, string(captured), "capture must preserve exact signed bytes")
	require.Equal(t, "queued", state)
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("event response=%v want received", response)
	}
	integrationTarget, err := slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx,
		fixture.Project.ProjectUUID, fixture.Install.ID, "C123:111.222")
	require.NoError(t, err, "get integration target")
	input, found, err := fixture.Project.Store.Execution().GetIntegrationTargetInputByIdempotency(
		ctx,
		executionstore.GetIntegrationTargetInputByIdempotencyInput{
			IntegrationID:       fixture.Install.ID,
			IntegrationTargetID: integrationTarget.ID,
			IdempotencyKey:      "slack:message:T123:C123:111.222",
		},
	)
	require.NoError(t, err, "get integration target input")
	require.True(t, found, "unexpected integration input input=%+v", input)
	require.NotEqual(t, uuid.Nil, input.ActorID, "unexpected integration input input=%+v", input)
	require.Equal(t, integrationTarget.ID, input.IntegrationTargetID, "unexpected integration input input=%+v", input)
	actor, err := fixture.Project.Store.Execution().GetActor(ctx, fixture.Project.ProjectUUID, input.ActorID)
	require.NoError(t, err, "get producer actor")
	require.Equal(t, "slack:T123", actor.ProviderTenantID, "actor namespace")
	require.Equal(t, executionstore.ActorProviderIntegration, actor.Provider, "actor provider")
	require.JSONEq(t, `{"source_label":"Slack"}`, string(actor.Metadata))
	require.Equal(t, executionstore.DeliveryModeSteering, input.DeliveryMode, "integration input delivery mode")
	agent, err := fixture.Project.Store.Execution().GetAgentInProject(ctx, fixture.Project.ProjectUUID,
		integrationTarget.AgentID)
	require.NoError(t, err, "get launched agent")
	require.Equal(t, uuid.Nil, agent.InteractionTargetID, "receipt alone must not select an interaction target")

	messageCopy := `{
		"type":"event_callback",
		"team_id":"T123",
		"api_app_id":"A123",
		"event_id":"Ev-app-mention-1-message-copy",
		"authorizations":[{"team_id":"T123","user_id":"U_BOT","is_bot":true}],
		"event":{
			"type":"message",
			"user":"U123",
			"text":"<@U_BOT> run",
			"channel":"C123",
			"channel_type":"channel",
			"ts":"111.222",
			"team":"T123"
		}
	}`
	response = requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, messageCopy, "",
		http.StatusOK, unitSlackSignedHeaders(messageCopy, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("duplicate message response=%v want received", response)
	}
	if _, found, err := fixture.Project.Store.Execution().GetIntegrationTargetInputByIdempotency(
		ctx,
		executionstore.GetIntegrationTargetInputByIdempotencyInput{
			IntegrationID:       fixture.Install.ID,
			IntegrationTargetID: integrationTarget.ID,
			IdempotencyKey:      "Ev-app-mention-1-message-copy",
		},
	); err != nil {
		t.Fatalf("get duplicate input: %v", err)
	} else if found {
		t.Fatal("message duplicate of app_mention created an input")
	}

	response = requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, body, "", http.StatusOK,
		unitSlackSignedHeaders(body, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("redelivery response=%v want received", response)
	}
	claim, found, err := fixture.Project.Store.Execution().ClaimNextAgentWork(ctx, httpTestClaimInput())
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, executionstore.AgentWorkModel, claim.Kind)
	require.Len(t, claim.Model.AdmittedInputTurn.Inputs, 1, "mention copies and redelivery must not duplicate input")
	admitted := claim.Model.AdmittedInputTurn.Inputs[0]
	require.Equal(t, input.ID, admitted.ID)
	require.Equal(t, agent.ID, admitted.AgentID)
	require.Equal(t, integrationTarget.ID, admitted.IntegrationTargetID)
	agent, err = fixture.Project.Store.Execution().GetAgentInProject(ctx, fixture.Project.ProjectUUID, agent.ID)
	require.NoError(t, err)
	require.Equal(t, integrationTarget.ID, agent.InteractionTargetID, "admission selects the mention origin")

	threadBody := `{
		"type":"event_callback",
		"team_id":"T123",
		"api_app_id":"A123",
		"event_id":"Ev-thread-message-1",
		"authorizations":[{"team_id":"T123","user_id":"U_BOT","is_bot":true}],
		"event":{
			"type":"message",
			"user":"U123",
			"text":"more context without mention",
			"channel":"C123",
			"channel_type":"channel",
			"ts":"333.444",
			"thread_ts":"111.222",
			"team":"T123"
		}
	}`
	response = requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, threadBody, "",
		http.StatusOK, unitSlackSignedHeaders(threadBody, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("thread message response=%v want received", response)
	}
	threadInput, found, err := fixture.Project.Store.Execution().GetIntegrationTargetInputByIdempotency(
		ctx,
		executionstore.GetIntegrationTargetInputByIdempotencyInput{
			IntegrationID:       fixture.Install.ID,
			IntegrationTargetID: integrationTarget.ID,
			IdempotencyKey:      "slack:message:T123:C123:333.444",
		},
	)
	if err != nil {
		t.Fatalf("get thread input: %v", err)
	} else if !found {
		t.Fatal("mapped thread reply did not create input")
	}
	require.Equal(t, executionstore.DeliveryModeSteering, threadInput.DeliveryMode, "thread input delivery mode")

	unmappedThreadBody := `{
		"type":"event_callback",
		"team_id":"T123",
		"api_app_id":"A123",
		"event_id":"Ev-thread-message-unmapped",
		"authorizations":[{"team_id":"T123","user_id":"U_BOT","is_bot":true}],
		"event":{
			"type":"message",
			"user":"U123",
			"text":"unmapped thread",
			"channel":"C123",
			"channel_type":"channel",
			"ts":"999.111",
			"thread_ts":"999.000",
			"team":"T123"
		}
	}`
	response = requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, unmappedThreadBody, "",
		http.StatusOK, unitSlackSignedHeaders(unmappedThreadBody, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("unmapped thread response=%v want received", response)
	}
	_, err = slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx, fixture.Project.ProjectUUID,
		fixture.Install.ID, "C123:999.000")
	require.True(t, storeerr.IsNotFound(err), "unmapped thread reply should not create integration target, err=%v", err)
}

func setSlackExternalUsers(
	t *testing.T, project publicHTTPProject, install integrationstore.IntegrationRecord, enabled bool,
) {
	t.Helper()
	var settings map[string]any
	require.NoError(t, json.Unmarshal(install.Settings, &settings))
	settings["allow_external_users"] = enabled
	input := integrationstore.SaveIntegrationInput{
		OrgID: project.OrgUUID, ProjectID: project.ProjectUUID,
		Settings: json.RawMessage(integrationHTTPJSON(t, settings)),
	}
	_, err := project.Store.Integrations().UpdateIntegration(t.Context(), install.ID, input)
	require.NoError(t, err)
}

func TestSlackQueuedExternalMentionRechecksAccessBeforeLaunch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openIntegrationDB(t, ctx)
	provider := newSlackEventsTestServer(t)
	t.Cleanup(provider.Close)
	f := newSlackEventsIntegrationFixture(t, ctx, pool, provider, "slack-queued-external")
	setSlackExternalUsers(t, f.Project, f.Install, true)
	body := `{"type":"event_callback","team_id":"T123","api_app_id":"A123","event_id":"Ev-external",
		"authorizations":[{"team_id":"T123","user_id":"U_BOT","is_bot":true}],
		"event":{"type":"app_mention","user":"U_OTHER","text":"<@U_BOT> help","channel":"C123",
		"ts":"111.222","team":"T123"}}`
	response := requestJSONWithHeaders(t, f.Handler, http.MethodPost, slackEventsPath, body, "", http.StatusOK,
		unitSlackSignedHeaders(body, "signing-secret"))
	require.Equal(t, "received", response["ok"])
	setSlackExternalUsers(t, f.Project, f.Install, false)
	drainSlackJourney(t, ctx, f.Project, f.Slack)
	_, err := slackJourneyTarget(t, pool, f.Project.Store.Integrations(), ctx, f.Project.ProjectUUID,
		f.Install.ID, "C123:111.222")
	require.ErrorIs(t, err, storeerr.ErrNotFound)
}

func TestSlackConnectMentionUsesSenderWorkspace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openIntegrationDB(t, ctx)
	provider := newSlackEventsTestServer(t)
	t.Cleanup(provider.Close)
	f := newSlackEventsIntegrationFixture(t, ctx, pool, provider, "slack-connect-member")
	body := `{"type":"event_callback","team_id":"T_HOST","api_app_id":"A123","event_id":"Ev-member",
		"is_ext_shared_channel":true,"authorizations":[{"team_id":"T123","user_id":"U_BOT","is_bot":true}],
		"event":{"type":"app_mention","user":"U123","user_team":"T123","source_team":"T123","team":"T_HOST",
		"text":"<@U_BOT> help","channel":"C123","ts":"111.222"}}`
	response := requestJSONWithHeaders(t, f.Handler, http.MethodPost, slackEventsPath, body, "", http.StatusOK,
		unitSlackSignedHeaders(body, "signing-secret"))
	require.Equal(t, "received", response["ok"])
	drainSlackJourney(t, ctx, f.Project, f.Slack)
	_, err := slackJourneyTarget(t, pool, f.Project.Store.Integrations(), ctx, f.Project.ProjectUUID,
		f.Install.ID, "C123:111.222")
	require.NoError(t, err)
}

func TestSlackEventsThreadMentionAdmitsUnmentionedReplies(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	slackServer := newSlackEventsTestServer(t)
	defer slackServer.Close()
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-thread-mention")
	setSlackExternalUsers(t, fixture.Project, fixture.Install, true)
	mention := `{
		"type":"event_callback",
		"team_id":"T_HOST",
		"api_app_id":"A123",
		"event_id":"Ev-thread-mention",
		"is_ext_shared_channel":true,
		"authorizations":[{"team_id":"T123","user_id":"U_BOT","is_bot":true}],
		"event":{
			"type":"app_mention",
			"user":"U123",
			"text":"<@U_BOT> join this existing thread",
			"user_team":"TEXTERNAL",
			"channel":"C123",
			"channel_type":"channel",
			"ts":"222.333",
			"thread_ts":"111.222",
			"team":"T123"
		}
	}`
	response := requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, mention, "", http.StatusOK,
		unitSlackSignedHeaders(mention, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("thread mention response=%v want received", response)
	}
	integrationTarget, err := slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx,
		fixture.Project.ProjectUUID, fixture.Install.ID, "C123:111.222")
	require.NoError(t, err, "get integration target")

	reply := `{
		"type":"event_callback",
		"team_id":"T_HOST",
		"api_app_id":"A123",
		"event_id":"Ev-thread-unmentioned-reply",
		"is_ext_shared_channel":true,
		"authorizations":[{"team_id":"T123","user_id":"U_BOT","is_bot":true}],
		"event":{
			"type":"message",
			"user":"U123",
			"text":"follow up without mention",
			"source_team":"TEXTERNAL",
			"channel":"C123",
			"channel_type":"channel",
			"ts":"333.444",
			"thread_ts":"111.222",
			"team":"T123"
		}
	}`
	setSlackExternalUsers(t, fixture.Project, fixture.Install, false)
	blocked := requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, reply, "", http.StatusOK,
		unitSlackSignedHeaders(reply, "signing-secret"))
	require.Equal(t, "ignored", blocked["ok"], "disabling external access also covers existing threads")
	setSlackExternalUsers(t, fixture.Project, fixture.Install, true)
	response = requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, reply, "", http.StatusOK,
		unitSlackSignedHeaders(reply, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("unmentioned reply response=%v want received", response)
	}
	if _, found, err := fixture.Project.Store.Execution().GetIntegrationTargetInputByIdempotency(
		ctx,
		executionstore.GetIntegrationTargetInputByIdempotencyInput{
			IntegrationID:       fixture.Install.ID,
			IntegrationTargetID: integrationTarget.ID,
			IdempotencyKey:      "slack:message:T123:C123:333.444",
		},
	); err != nil {
		t.Fatalf("get unmentioned reply input: %v", err)
	} else if !found {
		t.Fatal("unmentioned reply in mapped thread did not create input")
	}
}

func TestSlackEventsReusesStoredDisplayNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	var mu sync.Mutex
	userLookups := map[string]int{}
	channelLookups := map[string]int{}
	slackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth.test", "/api/auth.test":
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true, "team_id": "T123", "user_id": "U_BOT", "bot_id": "B123",
			})
		case "/oauth.v2.access":
			writeJSON(w, http.StatusOK, slackOAuthTestResponse("xoxb-events-token"))
		case "/conversations.history", "/conversations.replies":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "messages": []any{}})
		case "/users.info":
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse users.info form: %v", err)
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			mu.Lock()
			userLookups[r.Form.Get("user")]++
			mu.Unlock()
			writeSlackLookupTestResponse(t, w, r)
			return
		case "/conversations.info":
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse conversations.info form: %v", err)
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			mu.Lock()
			channelLookups[r.Form.Get("channel")]++
			mu.Unlock()
			writeSlackLookupTestResponse(t, w, r)
			return
		case "/reactions.add":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			t.Errorf("unexpected slack test path %s", r.URL.Path)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
	}))
	defer slackServer.Close()
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-stored-names")
	mention := `{"type":"event_callback","team_id":"T123","api_app_id":"A123",` +
		`"event_id":"Ev-stored-names-mention","authorizations":[{"team_id":"T123",` +
		`"user_id":"U_BOT","is_bot":true}],"event":{"type":"app_mention","user":"U123",` +
		`"text":"<@U_BOT> start","channel":"C123","channel_type":"channel",` +
		`"ts":"111.222","user_team":"T123"}}`
	response := requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, mention, "", http.StatusOK,
		unitSlackSignedHeaders(mention, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("mention response=%v want received", response)
	}
	reply := `{"type":"event_callback","team_id":"T123","api_app_id":"A123",` +
		`"event_id":"Ev-stored-names-reply","authorizations":[{"team_id":"T123",` +
		`"user_id":"U_BOT","is_bot":true}],"event":{"type":"app_mention","user":"U123",` +
		`"text":"<@U_BOT> follow up","channel":"C123","channel_type":"channel",` +
		`"ts":"222.333","thread_ts":"111.222","user_team":"T123"}}`
	response = requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, reply, "", http.StatusOK,
		unitSlackSignedHeaders(reply, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("reply response=%v want received", response)
	}
	mu.Lock()
	got := userLookups["U123"]
	mu.Unlock()
	require.Equal(t, 1, got, "users.info calls for U123")
	mu.Lock()
	got = userLookups["U_BOT"]
	mu.Unlock()
	require.Equal(t, 1, got, "users.info calls for U_BOT")
	mu.Lock()
	got = channelLookups["C123"]
	mu.Unlock()
	require.Equal(t, 1, got, "conversations.info calls for C123")
	integrationTarget, err := slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx,
		fixture.Project.ProjectUUID, fixture.Install.ID, "C123:111.222")
	require.NoError(t, err, "get integration target")
	require.Equal(t, "general", integrationTarget.DisplayName, "stored conversation display name")
	input, found, err := fixture.Project.Store.Execution().GetIntegrationTargetInputByIdempotency(
		ctx,
		executionstore.GetIntegrationTargetInputByIdempotencyInput{
			IntegrationID:       fixture.Install.ID,
			IntegrationTargetID: integrationTarget.ID,
			IdempotencyKey:      "slack:message:T123:C123:222.333",
		},
	)
	if err != nil {
		t.Fatalf("get reply input: %v", err)
	} else if !found {
		t.Fatal("reply input missing")
	}
	assertAgentInputText(
		t,
		ctx,
		pool,
		input,
		"This message directly mentioned the agent inside a Slack thread that is already attached to this agent.\n\n"+
			"<@U123> (Ada) in <#C123> (#general), thread 111.222:\n"+
			"<@U_BOT> (Omnara) follow up",
		[]bool{true, false},
	)
}

func TestSlackEventsResolvesMentionedUserDisplayNameInMemory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	slackServer := newSlackEventsTestServer(t)
	defer slackServer.Close()
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-mentioned-user-label")
	body := `{"type":"event_callback","team_id":"T123","api_app_id":"A123",` +
		`"event_id":"Ev-mentioned-user-label","authorizations":[{"team_id":"T123",` +
		`"user_id":"U_BOT","is_bot":true}],"event":{"type":"app_mention","user":"U123",` +
		`"text":"<@U_BOT> ask <@U456> to review this","channel":"C123",` +
		`"channel_type":"channel","ts":"111.222","team":"T123"}}`
	response := requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, body, "", http.StatusOK,
		unitSlackSignedHeaders(body, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("mention response=%v want received", response)
	}
	integrationTarget, err := slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx,
		fixture.Project.ProjectUUID, fixture.Install.ID, "C123:111.222")
	require.NoError(t, err, "get integration target")
	input, found, err := fixture.Project.Store.Execution().GetIntegrationTargetInputByIdempotency(
		ctx,
		executionstore.GetIntegrationTargetInputByIdempotencyInput{
			IntegrationID:       fixture.Install.ID,
			IntegrationTargetID: integrationTarget.ID,
			IdempotencyKey:      "slack:message:T123:C123:111.222",
		},
	)
	if err != nil {
		t.Fatalf("get input: %v", err)
	} else if !found {
		t.Fatal("input missing")
	}
	assertAgentInputText(
		t,
		ctx,
		pool,
		input,
		"The agent was mentioned in a Slack channel, so this message starts a new Slack thread for communicating with the agent.\n\n"+
			"<@U123> (Ada) in <#C123> (#general), thread 111.222:\n"+
			"<@U_BOT> (Omnara) ask <@U456> (Ben) to review this",
		[]bool{true, false},
	)
	var displayText string
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT coalesce(metadata->>'omnara_display_text', '')
		FROM content_blocks
		WHERE agent_id = $1
		  AND owner_agent_input_id = $2
		  AND ordinal = 1
	`, input.AgentID, input.ID).Scan(&displayText), "load Slack input display text")
	require.Equal(t, "@Omnara ask @Ben to review this", displayText, "Slack input display text")
	mentionedNames, err := fixture.Project.Store.Execution().ListActorDisplayNames(ctx, fixture.Project.ProjectUUID,
		executionstore.ActorProviderIntegration, "slack:T123", []string{"U456"})
	require.NoError(t, err, "list mentioned user display names")
	require.Len(t, mentionedNames, 0, "mentioned user display names")
}

func TestSlackEventsMentionedMessageAndIntegrationMentionShareInput(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	slackServer := newSlackEventsTestServer(t)
	defer slackServer.Close()
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-mentioned-message-copy")
	start := `{
		"type":"event_callback",
		"team_id":"T123",
		"api_app_id":"A123",
		"event_id":"Ev-copy-start",
		"authorizations":[{"team_id":"T123","user_id":"U_BOT","is_bot":true}],
		"event":{
			"type":"app_mention",
			"user":"U123",
			"text":"<@U_BOT> start",
			"channel":"C123",
			"channel_type":"channel",
			"ts":"111.222",
			"team":"T123"
		}
	}`
	requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, start, "", http.StatusOK,
		unitSlackSignedHeaders(start, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	integrationTarget, err := slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx,
		fixture.Project.ProjectUUID, fixture.Install.ID, "C123:111.222")
	require.NoError(t, err, "get integration target")
	messageCopy := `{
		"type":"event_callback",
		"team_id":"T123",
		"api_app_id":"A123",
		"event_id":"Ev-mentioned-message-copy",
		"authorizations":[{"team_id":"T123","user_id":"U_BOT","is_bot":true}],
		"event":{
			"type":"message",
			"user":"U123",
			"text":"<@U_BOT> important follow up",
			"channel":"C123",
			"channel_type":"channel",
			"ts":"333.444",
			"thread_ts":"111.222",
			"team":"T123"
		}
	}`
	response := requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, messageCopy, "",
		http.StatusOK, unitSlackSignedHeaders(messageCopy, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("mentioned message copy response=%v want received", response)
	}
	if _, found, err := fixture.Project.Store.Execution().GetIntegrationTargetInputByIdempotency(
		ctx,
		executionstore.GetIntegrationTargetInputByIdempotencyInput{
			IntegrationID:       fixture.Install.ID,
			IntegrationTargetID: integrationTarget.ID,
			IdempotencyKey:      "slack:message:T123:C123:333.444",
		},
	); err != nil {
		t.Fatalf("get message copy input: %v", err)
	} else if !found {
		t.Fatal("first verified message callback did not create input")
	}
	integrationMention := `{
		"type":"event_callback",
		"team_id":"T123",
		"api_app_id":"A123",
		"event_id":"Ev-mentioned-app-mention",
		"authorizations":[{"team_id":"T123","user_id":"U_BOT","is_bot":true}],
		"event":{
			"type":"app_mention",
			"user":"U123",
			"text":"<@U_BOT> important follow up",
			"channel":"C123",
			"channel_type":"channel",
			"ts":"333.444",
			"thread_ts":"111.222",
			"team":"T123"
		}
	}`
	response = requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, integrationMention, "",
		http.StatusOK, unitSlackSignedHeaders(integrationMention, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("app mention response=%v want received", response)
	}
	input, found, err := fixture.Project.Store.Execution().GetIntegrationTargetInputByIdempotency(
		ctx,
		executionstore.GetIntegrationTargetInputByIdempotencyInput{
			IntegrationID:       fixture.Install.ID,
			IntegrationTargetID: integrationTarget.ID,
			IdempotencyKey:      "slack:message:T123:C123:333.444",
		},
	)
	if err != nil {
		t.Fatalf("get app mention input: %v", err)
	} else if !found {
		t.Fatal("app mention input missing")
	}
	assertAgentInputText(
		t,
		ctx,
		pool,
		input,
		"This message was routed to a Slack thread attached to this agent.\n\n"+
			"<@U123> (Ada) in <#C123> (#general), thread 111.222:\n"+
			"<@U_BOT> (Omnara) important follow up",
		[]bool{true, false},
	)
}

func TestSlackEventsOpenInteractionContinuesWithNewMessage(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"question", "permission"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			testSlackEventsOpenInteractionContinuesWithNewMessage(t, kind)
		})
	}
}

func testSlackEventsOpenInteractionContinuesWithNewMessage(t *testing.T, kind string) {
	t.Helper()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	reactionAttempts := make(chan struct{}, 2)
	dismissals := make(chan struct{}, 1)
	slackServer := newSlackEventsTestServerWithReactionAttempts(t, reactionAttempts, dismissals)
	defer slackServer.Close()
	seed := "slack-events-open-" + kind
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, seed)
	body := `{
		"type":"event_callback",
		"team_id":"T123",
		"api_app_id":"A123",
		"event_id":"Ev-open-source",
		"authorizations":[{"team_id":"T123","user_id":"U_BOT","is_bot":true}],
		"event":{
			"type":"app_mention",
			"user":"U123",
			"text":"<@U_BOT> run",
			"channel":"COPEN",
			"channel_type":"channel",
			"ts":"111.222",
			"team":"T123"
		}
	}`
	requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, body, "", http.StatusOK,
		unitSlackSignedHeaders(body, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	select {
	case <-reactionAttempts:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial slack reaction")
	}
	integrationTarget, err := slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx,
		fixture.Project.ProjectUUID, fixture.Install.ID, "COPEN:111.222")
	require.NoError(t, err, "get integration target")
	siblingProviderCallID := "call_" + seed + "-sibling"
	interaction := createInteractionForAgent(t, ctx, fixture.Project.Store, fixture.Project, integrationTarget.AgentID,
		seed, kind, model.ToolCall{ID: siblingProviderCallID, Name: "storage_read", Input: json.RawMessage(`{}`)})
	require.NoError(
		t,
		(integrationruntime.InteractionPresenter{Store: fixture.Project.Store, HTTPClient: fixture.Slack.HTTPClient}).Present(
			ctx,
			fixture.Project.ProjectUUID,
			integrationTarget.AgentID,
			interaction.ID,
		),
	)
	siblingToolCall, found, err := fixture.Project.Store.Execution().GetToolCallByProviderCall(ctx,
		fixture.Project.ProjectUUID, integrationTarget.AgentID, interaction.ModelCallContextID, siblingProviderCallID)
	require.NoError(t, err, "load sibling tool call")
	require.True(t, found, "sibling tool call missing from accepted proposal batch")
	siblingToolCallID := siblingToolCall.ID

	reply := `{
		"type":"event_callback",
		"team_id":"T123",
		"api_app_id":"A123",
		"event_id":"Ev-open-interaction",
		"authorizations":[{"team_id":"T123","user_id":"U_BOT","is_bot":true}],
		"event":{
			"type":"message",
			"user":"U123",
			"text":"answer while blocked",
			"channel":"COPEN",
			"channel_type":"channel",
			"ts":"222.333",
			"thread_ts":"111.222",
			"team":"T123"
		}
	}`
	response := requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, reply, "", http.StatusOK,
		unitSlackSignedHeaders(reply, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("open interaction response=%v want received", response)
	}
	input, found, err := fixture.Project.Store.Execution().GetIntegrationTargetInputByIdempotency(
		ctx,
		executionstore.GetIntegrationTargetInputByIdempotencyInput{
			IntegrationID:       fixture.Install.ID,
			IntegrationTargetID: integrationTarget.ID,
			IdempotencyKey:      "slack:message:T123:COPEN:222.333",
		},
	)
	require.NoError(t, err, "get steering input")
	if !found || input.State != "received" || input.DeliveryMode != executionstore.DeliveryModeSteering {
		t.Fatalf("steering input found=%v input=%+v", found, input)
	}
	canceled, found, err := fixture.Project.Store.Execution().GetAgentInteraction(ctx, fixture.Project.ProjectUUID,
		integrationTarget.AgentID, interaction.ID)
	require.NoError(t, err, "get canceled interaction")
	if !found || canceled.State != executionstore.AgentInteractionStateCanceled ||
		canceled.ResolvedByInputID != input.ID {
		t.Fatalf("canceled interaction found=%v interaction=%+v", found, canceled)
	}
	var resolution map[string]string
	require.NoError(t, json.Unmarshal(canceled.Resolution, &resolution), "decode canceled interaction resolution")
	require.Equal(t, "superseded_by_input", resolution["reason"], "canceled interaction resolution=%v", resolution)
	var resultTurnID uuid.UUID
	var resultSequence int64
	var resultReason string
	require.NoError(t, pool.QueryRow(
		ctx,
		`SELECT event.turn_id, event.sequence, block.structured_data->>'reason'
	FROM tool_call_results result
	JOIN tool_call_read_projection tool_call
	  ON tool_call.agent_id = result.agent_id
	 AND tool_call.id = result.tool_call_id
	JOIN agent_events event ON event.agent_id = result.agent_id
	  AND event.tool_call_result_id = result.id
	JOIN content_blocks block ON block.agent_id = result.agent_id
	  AND block.owner_tool_call_result_id = result.id
	  AND block.block_kind = 'structured_data'
	WHERE tool_call.project_id = $1 AND result.agent_id = $2 AND result.tool_call_id = $3`,
		fixture.Project.ProjectUUID,
		integrationTarget.AgentID,
		interaction.ToolCallID,
	).Scan(&resultTurnID, &resultSequence, &resultReason), "load superseded interaction result")
	require.Equal(t, interaction.TurnID, resultTurnID, "superseded result turn")
	require.Greater(t, resultSequence, int64(0), "superseded result turn")
	wantResultReason := kind + " interaction canceled"
	require.Equal(t, wantResultReason, resultReason, "superseded interaction result reason")
	select {
	case <-reactionAttempts:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for steering input slack reaction")
	}
	select {
	case <-dismissals:
	case <-time.After(time.Second):
		t.Fatal("consumer did not dismiss confirmed canceled prompt")
	}
	var runtimeCanceled bool
	require.NoError(t, pool.QueryRow(
		ctx,
		`SELECT runtime_lock.cancel_requested_at IS NOT NULL FROM agent_runtime_locks runtime_lock `+
			`JOIN agents agent ON agent.id = runtime_lock.agent_id `+
			`WHERE agent.project_id = $1 AND runtime_lock.agent_id = $2`,
		fixture.Project.ProjectUUID,
		integrationTarget.AgentID,
	).Scan(&runtimeCanceled), "query runtime cancellation")
	require.False(t, runtimeCanceled, "slack message canceled the active runtime")
	var stopEvents int
	require.NoError(t, pool.QueryRow(
		ctx,
		`SELECT count(*)::int FROM agent_events event
JOIN agent_inputs input ON input.agent_id = event.agent_id AND input.id = event.agent_input_id
JOIN agents agent ON agent.id = event.agent_id
WHERE agent.project_id = $1 AND event.agent_id = $2 AND input.input_kind = 'control' AND
input.control_type = 'cancel_current'`,
		fixture.Project.ProjectUUID,
		integrationTarget.AgentID,
	).Scan(&stopEvents), "query stop events")
	require.Equal(t, 0, stopEvents, "slack message created")
	var siblingState string
	var siblingResults int
	require.NoError(t, pool.QueryRow(
		ctx,
		`SELECT tool_call.state, count(result.id)::int
	FROM tool_call_read_projection tool_call
	LEFT JOIN tool_call_results result ON result.agent_id = tool_call.agent_id
  AND result.tool_call_id = tool_call.id
WHERE tool_call.project_id = $1 AND tool_call.agent_id = $2 AND tool_call.id = $3
GROUP BY tool_call.state`,
		fixture.Project.ProjectUUID,
		integrationTarget.AgentID,
		siblingToolCallID,
	).Scan(&siblingState, &siblingResults), "query sibling tool call")
	require.Equal(t, "ready", siblingState, "sibling tool call state")
	require.Equal(t, 0, siblingResults, "sibling tool call state")
}

func TestSlackEventsLifecycleDisablesInstall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	slackServer := newSlackEventsTestServer(t)
	defer slackServer.Close()
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-lifecycle")
	oauthOnly := `{
		"type":"event_callback",
		"team_id":"T123",
		"api_app_id":"A123",
		"event_id":"Ev-oauth-revoked",
		"authorizations":[{"team_id":"T123","user_id":"U_ADMIN","is_bot":false}],
		"event":{"type":"tokens_revoked","tokens":{"oauth":["U_ADMIN"],"bot":[]}}
	}`
	response := requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, oauthOnly, "",
		http.StatusOK, unitSlackSignedHeaders(oauthOnly, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "ignored" {
		t.Fatalf("oauth token revoked response=%v want ignored", response)
	}
	updated, err := fixture.Project.Store.Integrations().GetIntegration(ctx, fixture.Project.ProjectUUID,
		fixture.Install.ID)
	require.NoError(t, err, "get install")
	require.Equal(t, integrationstore.IntegrationStateActive, updated.State, "oauth-only revoke disabled install: %+v",
		updated)

	botRevoked := `{
		"type":"event_callback",
		"team_id":"T123",
		"api_app_id":"A123",
		"event_id":"Ev-bot-revoked",
		"authorizations":[{"team_id":"T123","user_id":"U_ADMIN","is_bot":false}],
		"event":{"type":"tokens_revoked","tokens":{"oauth":[],"bot":["U_BOT"]}}
	}`
	response = requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, botRevoked, "",
		http.StatusOK, unitSlackSignedHeaders(botRevoked, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "disabled" {
		t.Fatalf("bot token revoked response=%v want disabled", response)
	}
	updated, err = fixture.Project.Store.Integrations().GetIntegration(ctx, fixture.Project.ProjectUUID,
		fixture.Install.ID)
	require.NoError(t, err, "get disabled install")
	require.Equal(t, integrationstore.IntegrationStateDisconnected, updated.State, "install state")

	mention := `{
		"type":"event_callback",
		"team_id":"T123",
		"api_app_id":"A123",
		"event_id":"Ev-disabled-mention",
		"authorizations":[{"team_id":"T123","user_id":"U_BOT","is_bot":true}],
		"event":{
			"type":"app_mention",
			"user":"U123",
			"text":"<@U_BOT> run",
			"channel":"C123",
			"channel_type":"channel",
			"ts":"333.444",
			"team":"T123"
		}
	}`
	response = requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, mention, "", http.StatusOK,
		unitSlackSignedHeaders(mention, "signing-secret"))
	require.Equal(t, "ignored", response["ok"])
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	_, err = slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx, fixture.Project.ProjectUUID,
		fixture.Install.ID, "C123:333.444")
	require.True(t, storeerr.IsNotFound(err), "disabled runtime event should not create integration target, err=%v", err)
}

func TestSlackEventsAndActionsRouteByProviderIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	defer pool.Close()
	slackServer := newSlackEventsTestServer(t)
	defer slackServer.Close()
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-multiple-apps")
	secondInstall := createSlackHTTPInstall(t, ctx, fixture.Project, fixture.ProfileID, "A_SECOND", "T123",
		"U_SECOND_BOT", "second-signing-secret")
	body := `{
		"type":"event_callback",
		"team_id":"T123",
		"api_app_id":"A_SECOND",
		"event_id":"Ev-second-app-mention",
		"authorizations":[{"team_id":"T123","user_id":"U_SECOND_BOT","is_bot":true}],
		"event":{
			"type":"app_mention",
			"user":"U123",
			"text":"<@U_SECOND_BOT> run",
			"channel":"CSECOND",
			"channel_type":"channel",
			"ts":"555.111",
			"team":"T123"
		}
	}`
	response := requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, body, "", http.StatusOK,
		unitSlackSignedHeaders(body, "second-signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("second integration event response=%v want received", response)
	}
	integrationTarget, err := slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx,
		fixture.Project.ProjectUUID, secondInstall.ID, "CSECOND:555.111")
	require.NoError(t, err, "get second integration target")
	_, err = slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx, fixture.Project.ProjectUUID,
		fixture.Install.ID, "CSECOND:555.111")
	require.True(t, storeerr.IsNotFound(err), "second app integration was visible under first install, err=%v", err)
	interaction := createPermissionInteractionForAgent(t, ctx, fixture.Project.Store, fixture.Project,
		integrationTarget.AgentID, "slack-events-multiple-apps")
	require.NoError(
		t,
		(integrationruntime.InteractionPresenter{Store: fixture.Project.Store, HTTPClient: fixture.Slack.HTTPClient}).Present(
			ctx,
			fixture.Project.ProjectUUID,
			integrationTarget.AgentID,
			interaction.ID,
		),
	)
	actionBody := slackActionFormBody(t, slackActionPayloadInput{
		Install:   secondInstall,
		ChannelID: "CSECOND", MessageTS: "777.888", ThreadTS: "555.111",
		AgentID:             integrationTarget.AgentID,
		IntegrationTargetID: integrationTarget.ID,
		InteractionID:       interaction.ID,
		UserID:              "U_ACTION",
		OptionValue:         strconv.Itoa(toolpermission.AllowOptionIndex),
	})
	response = requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackActionsPath, actionBody, "",
		http.StatusOK, unitSlackSignedHeaders(actionBody, "second-signing-secret"))
	if response["ok"] != "resolved" {
		t.Fatalf("second app action response=%v want resolved", response)
	}
	resolved, found, err := fixture.Project.Store.Execution().GetAgentInteraction(ctx, fixture.Project.ProjectUUID,
		integrationTarget.AgentID, interaction.ID)
	require.NoError(t, err, "get second app resolved interaction")
	if !found || resolved.State != executionstore.AgentInteractionStateResolved {
		t.Fatalf("resolved interaction found=%v record=%+v", found, resolved)
	}
	uninstall := `{
		"type":"event_callback",
		"team_id":"T123",
		"api_app_id":"A_SECOND",
		"event_id":"Ev-second-app-uninstalled",
		"authorizations":[{"team_id":"T123","user_id":"U_ADMIN","is_bot":false}],
		"event":{"type":"app_uninstalled"}
	}`
	response = requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, uninstall, "",
		http.StatusOK, unitSlackSignedHeaders(uninstall, "second-signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "disabled" {
		t.Fatalf("second app uninstall response=%v want disabled", response)
	}
	first, err := fixture.Project.Store.Integrations().GetIntegration(ctx, fixture.Project.ProjectUUID,
		fixture.Install.ID)
	require.NoError(t, err, "get first install")
	second, err := fixture.Project.Store.Integrations().GetIntegration(ctx, fixture.Project.ProjectUUID,
		secondInstall.ID)
	require.NoError(t, err, "get second install")
	require.Equal(t, integrationstore.IntegrationStateActive, first.State, "install statees")
	require.Equal(t, integrationstore.IntegrationStateDisconnected, second.State, "install statees")
}

func TestSlackEventsRejectWrongSignedIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	slackServer := newSlackEventsTestServer(t)
	t.Cleanup(slackServer.Close)
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-wrong-identity")
	tests := []struct {
		name   string
		body   string
		status int
	}{
		{
			name: "wrong team",
			body: `{"type":"event_callback","team_id":"T999","api_app_id":"A123",` +
				`"event_id":"Ev-wrong-team","authorizations":[{"team_id":"T123",` +
				`"user_id":"U_BOT","is_bot":true}],"event":{"type":"app_mention","user":"U123",` +
				`"text":"<@U_BOT> run","channel":"C123","channel_type":"channel",` +
				`"ts":"111.222","team":"T999"}}`,
			status: http.StatusUnauthorized,
		},
		{
			name: "wrong app",
			body: `{"type":"event_callback","team_id":"T123","api_app_id":"A999",` +
				`"event_id":"Ev-wrong-app","authorizations":[{"team_id":"T123",` +
				`"user_id":"U_BOT","is_bot":true}],"event":{"type":"app_mention","user":"U123",` +
				`"text":"<@U_BOT> run","channel":"C123","channel_type":"channel",` +
				`"ts":"222.333","team":"T123"}}`,
			status: http.StatusUnauthorized,
		},
		{
			name: "wrong bot in a shared channel",
			body: `{"type":"event_callback","team_id":"T_HOST","is_ext_shared_channel":true,"api_app_id":"A123",` +
				`"event_id":"Ev-wrong-bot","authorizations":[{"team_id":"T123","user_id":"U_OTHER","is_bot":true}],` +
				`"event":{"type":"app_mention","user":"U123","channel":"C123","ts":"333.444"}}`,
			status: http.StatusForbidden,
		},
		{
			name: "wrong authorization team",
			body: `{"type":"event_callback","team_id":"T123","api_app_id":"A123",` +
				`"event_id":"Ev-wrong-authz","authorizations":[{"team_id":"T999",` +
				`"user_id":"U_BOT","is_bot":true}],"event":{"type":"app_mention","user":"U123",` +
				`"text":"<@U_BOT> run","channel":"C123","channel_type":"channel",` +
				`"ts":"333.444","team":"T123"}}`,
			status: http.StatusForbidden,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, tt.body, "", tt.status,
				unitSlackSignedHeaders(tt.body, "signing-secret"))
			drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
		})
	}
}

func TestSlackEventsStableCallbackUsesInstallSigningSecret(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	slackServer := newSlackEventsTestServer(t)
	defer slackServer.Close()
	handler := newIntegrationServer(pool, WithPublicURL("http://omnara.test"),
		WithSlackOAuth(SlackOAuthConfig{APIURL: slackServer.URL, HTTPClient: slackServer.Client()}))
	project := bootstrapPublicHTTPProject(t, handler, "slack-events-multi-install")
	profile := createSlackReadyHTTPProfile(t, handler, project, "slack-events-multi-install", project.AdminToken)
	profileID := mustPublicHTTPID(t, publicid.KindAgentProfile, testutil.RequireType[string](t, profile["id"]))
	installA := createSlackHTTPInstall(t, ctx, project, profileID, "A111", "T111", "U_BOT_A", "signing-secret-a")
	installB := createSlackHTTPInstall(t, ctx, project, profileID, "A222", "T222", "U_BOT_B", "signing-secret-b")
	body := `{
		"type":"event_callback",
		"team_id":"T222",
		"api_app_id":"A222",
		"event_id":"Ev-multi-install",
		"authorizations":[{"team_id":"T222","user_id":"U_BOT_B","is_bot":true}],
		"event":{
			"type":"app_mention",
			"user":"U123",
			"user_team":"T222",
			"text":"<@U_BOT_B> run",
			"channel":"C222",
			"channel_type":"channel",
			"ts":"111.222",
			"team":"T222"
		}
	}`
	requestJSONWithHeaders(t, handler, http.MethodPost, slackEventsPath, body, "", http.StatusUnauthorized,
		unitSlackSignedHeaders(body, "signing-secret-a"))
	drainSlackJourney(t, ctx, project, slack.OAuthConfig{APIURL: slackServer.URL, HTTPClient: slackServer.Client()})
	response := requestJSONWithHeaders(t, handler, http.MethodPost, slackEventsPath, body, "", http.StatusOK,
		unitSlackSignedHeaders(body, "signing-secret-b"))
	drainSlackJourney(t, ctx, project, slack.OAuthConfig{APIURL: slackServer.URL, HTTPClient: slackServer.Client()})
	if response["ok"] != "received" {
		t.Fatalf("event response=%v want received", response)
	}
	if _, err := slackJourneyTarget(t, pool, project.Store.Integrations(), ctx, project.ProjectUUID, installB.ID,
		"C222:111.222"); err != nil {
		t.Fatalf("get install B integration target: %v", err)
	}
	_, err := slackJourneyTarget(t, pool, project.Store.Integrations(), ctx, project.ProjectUUID, installA.ID,
		"C222:111.222")
	require.True(t, storeerr.IsNotFound(err), "install A should not receive install B event, err=%v", err)
}

func TestSlackEventsDMCreatesInputAndTarget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	reactionForms := make(chan map[string]string, 1)
	slackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth.test", "/api/auth.test":
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true, "team_id": "T123", "user_id": "U_BOT", "bot_id": "B123",
			})
		case "/oauth.v2.access":
			writeJSON(w, http.StatusOK, slackOAuthTestResponse("xoxb-events-token"))
		case "/users.info", "/conversations.info":
			writeSlackLookupTestResponse(t, w, r)
			return
		case "/reactions.add":
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse reaction form: %v", err)
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			reactionForms <- map[string]string{
				"authorization": r.Header.Get("Authorization"),
				"channel":       r.Form.Get("channel"),
				"timestamp":     r.Form.Get("timestamp"),
				"name":          r.Form.Get("name"),
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			t.Errorf("unexpected slack test path %s", r.URL.Path)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
	}))
	defer slackServer.Close()
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-dm")
	body := `{"type":"event_callback","team_id":"T123","api_app_id":"A123",` +
		`"event_id":"Ev-dm-1","authorizations":[{"team_id":"T123","user_id":"U_BOT",` +
		`"is_bot":true}],"event":{"type":"message","user":"U123","text":"hello from ` +
		`dm","channel":"D123","channel_type":"im","ts":"111.222","team":"T123",` +
		`"user_profile":{"display_name":"Asher"}}}`
	requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, body, "", http.StatusOK,
		unitSlackSignedHeaders(body, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	integrationTarget, err := slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx,
		fixture.Project.ProjectUUID, fixture.Install.ID, "D123")
	require.NoError(t, err, "get dm integration target")
	agent, err := fixture.Project.Store.Execution().GetAgentInProject(ctx, fixture.Project.ProjectUUID,
		integrationTarget.AgentID)
	require.NoError(t, err, "get dm agent")
	require.Equal(t, uuid.Nil, agent.InteractionTargetID, "receipt alone must not select an interaction target")
	claim, found, err := fixture.Project.Store.Execution().ClaimNextAgentWork(ctx, httpTestClaimInput())
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, executionstore.AgentWorkModel, claim.Kind)
	require.Len(t, claim.Model.AdmittedInputTurn.Inputs, 1)
	admitted := claim.Model.AdmittedInputTurn.Inputs[0]
	require.Equal(t, agent.ID, admitted.AgentID)
	require.Equal(t, integrationTarget.ID, admitted.IntegrationTargetID)
	agent, err = fixture.Project.Store.Execution().GetAgentInProject(ctx, fixture.Project.ProjectUUID, agent.ID)
	require.NoError(t, err)
	require.Equal(t, integrationTarget.ID, agent.InteractionTargetID, "admission selects the DM origin")
	var reactionForm map[string]string
	select {
	case reactionForm = <-reactionForms:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slack reaction")
	}
	require.Equal(t, "Bearer xoxb-events-token", reactionForm["authorization"], "unexpected reaction form: %+v",
		reactionForm)
	require.Equal(t, "D123", reactionForm["channel"], "unexpected reaction form: %+v", reactionForm)
	require.Equal(t, "111.222", reactionForm["timestamp"], "unexpected reaction form: %+v", reactionForm)
	require.Equal(t, slack.InboundReaction, reactionForm["name"], "unexpected reaction form: %+v", reactionForm)
}

func TestSlackEventsDMFileCreatesArtifactInput(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	var slackServer *httptest.Server
	slackServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth.test", "/api/auth.test":
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true, "team_id": "T123", "user_id": "U_BOT", "bot_id": "B123",
			})
		case "/oauth.v2.access":
			writeJSON(w, http.StatusOK, slackOAuthTestResponse("xoxb-events-token"))
		case "/users.info", "/conversations.info":
			writeSlackLookupTestResponse(t, w, r)
			return
		case "/files.info":
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse files.info form: %v", err)
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			if r.Header.Get("Authorization") != "Bearer xoxb-events-token" ||
				r.Form.Get("file") != "F123" {
				t.Errorf("unexpected files.info request auth=%q form=%v", r.Header.Get("Authorization"), r.Form)
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true,
				"file": map[string]any{
					"id":                   "F123",
					"name":                 "pixel.png",
					"mimetype":             "image/png",
					"size":                 len(testPNGBytes),
					"url_private_download": slackServer.URL + "/files/pixel.png",
				},
			})
		case "/files/pixel.png":
			if r.Header.Get("Authorization") != "Bearer xoxb-events-token" {
				t.Errorf("file download authorization = %q", r.Header.Get("Authorization"))
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(testPNGBytes)
		case "/reactions.add":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			t.Errorf("unexpected slack test path %s", r.URL.Path)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
	}))
	defer slackServer.Close()
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-dm-file")
	body := `{"type":"event_callback","team_id":"T123","api_app_id":"A123",` +
		`"event_id":"Ev-dm-file","authorizations":[{"team_id":"T123","user_id":"U_BOT",` +
		`"is_bot":true}],"event":{"type":"message","subtype":"file_share","user":"U123",` +
		`"text":"what is this?","channel":"DFILE","channel_type":"im","ts":"111.222",` +
		`"team":"T123","user_profile":{"display_name":"Asher"},"files":[` +
		`{"id":"F123","name":"stub","file_access":"check_file_info"}` +
		`]}}`
	response := requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, body, "", http.StatusOK,
		unitSlackSignedHeaders(body, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("dm file response=%v want received", response)
	}
	integrationTarget, err := slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx,
		fixture.Project.ProjectUUID, fixture.Install.ID, "DFILE")
	require.NoError(t, err, "get dm file integration target")
	input, found, err := fixture.Project.Store.Execution().GetIntegrationTargetInputByIdempotency(
		ctx,
		executionstore.GetIntegrationTargetInputByIdempotencyInput{
			IntegrationID:       fixture.Install.ID,
			IntegrationTargetID: integrationTarget.ID,
			IdempotencyKey: slackCurrentEventKey(slack.EventsEnvelope{
				TeamID: "T123",
				Event:  slack.Event{Channel: "DFILE", TS: "111.222", Files: []slack.File{{ID: "F123"}}},
			}),
		},
	)
	if err != nil {
		t.Fatalf("get dm file input: %v", err)
	} else if !found {
		t.Fatal("dm file input missing")
	}
	assertAgentInputText(t, ctx, pool, input, "<@U123> (Ada) in Slack DM:\nwhat is this?", []bool{true, false})
	artifactID := assertAgentInputArtifactBlock(t, ctx, pool, input)
	content, artifact, err := fixture.Project.Store.Artifacts().GetArtifactBlob(ctx, fixture.Project.ProjectUUID,
		integrationTarget.AgentID, artifactID)
	require.NoError(t, err, "get slack artifact blob")
	require.Equal(t, "image/png", artifact.ContentType, "artifact metadata=%+v want image/png pixel.png", artifact)
	require.Equal(t, "pixel.png", artifact.Filename, "artifact metadata=%+v want image/png pixel.png", artifact)
	require.Equal(t, string(testPNGBytes), string(content), "artifact bytes = %x, want %x", content, testPNGBytes)
}

func TestSlackEventsSkippedFileCreatesInputWithoutArtifact(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	slackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth.test", "/api/auth.test":
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true, "team_id": "T123", "user_id": "U_BOT", "bot_id": "B123",
			})
		case "/oauth.v2.access":
			writeJSON(w, http.StatusOK, slackOAuthTestResponse("xoxb-events-token"))
		case "/users.info", "/conversations.info":
			writeSlackLookupTestResponse(t, w, r)
			return
		case "/reactions.add":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			t.Errorf("unexpected slack test path %s", r.URL.Path)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
	}))
	defer slackServer.Close()
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-skipped-file")
	body := `{"type":"event_callback","team_id":"T123","api_app_id":"A123",` +
		`"event_id":"Ev-skipped-file","authorizations":[{"team_id":"T123","user_id":"U_BOT",` +
		`"is_bot":true}],"event":{"type":"message","subtype":"file_share","user":"U123",` +
		`"text":"please inspect","channel":"DSKIP","channel_type":"im","ts":"111.333",` +
		`"team":"T123","files":[{"id":"F_LARGE","name":"large.png","mimetype":"image/png",` +
		`"size":` + strconv.Itoa(maxAttachmentBytes+1) + `,` +
		`"url_private_download":"` + slackServer.URL + `/files/large.png"}]}}`
	response := requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, body, "", http.StatusOK,
		unitSlackSignedHeaders(body, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("skipped file response=%v want received", response)
	}
	integrationTarget, err := slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx,
		fixture.Project.ProjectUUID, fixture.Install.ID, "DSKIP")
	require.NoError(t, err, "get skipped file integration target")
	input, found, err := fixture.Project.Store.Execution().GetIntegrationTargetInputByIdempotency(
		ctx,
		executionstore.GetIntegrationTargetInputByIdempotencyInput{
			IntegrationID:       fixture.Install.ID,
			IntegrationTargetID: integrationTarget.ID,
			IdempotencyKey: slackCurrentEventKey(slack.EventsEnvelope{
				TeamID: "T123",
				Event:  slack.Event{Channel: "DSKIP", TS: "111.333", Files: []slack.File{{ID: "F_LARGE"}}},
			}),
		},
	)
	if err != nil {
		t.Fatalf("get skipped file input: %v", err)
	} else if !found {
		t.Fatal("skipped file input missing")
	}
	assertAgentInputText(t, ctx, pool, input,
		"<@U123> (Ada) in Slack DM:\nplease inspect\nSlack files not included:\n- large.png skipped: too large",
		[]bool{true, false, false})
	var artifactBlocks int64
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT count(*)::bigint
			FROM content_blocks block
			JOIN agent_inputs input
			  ON input.agent_id = block.agent_id
			 AND input.id = block.owner_agent_input_id
			WHERE input.project_id = $1
			  AND block.agent_id = $2
			  AND block.owner_agent_input_id = $3
			  AND block.block_kind = 'artifact'
	`, input.ProjectID, input.AgentID, input.ID).Scan(&artifactBlocks), "count skipped file artifact blocks")
	require.Equal(t, int64(0), artifactBlocks, "skipped file artifact blocks")
	var metadata map[string]any
	require.NoError(t, json.Unmarshal(input.Metadata, &metadata), "unmarshal skipped file metadata")
	files, ok := metadata["files"].([]any)
	if !ok || len(files) != 1 {
		t.Fatalf("metadata files = %#v, want one skipped file", metadata["files"])
	}
	file, ok := files[0].(map[string]any)
	if !ok {
		t.Fatalf("file metadata = %#v", files[0])
	}
	if file["id"] != "F_LARGE" ||
		file["name"] != "large.png" ||
		file["status"] != slack.EventFileStatusSkipped ||
		file["reason"] != "too_large" ||
		file["ordinal"] != float64(0) {
		t.Fatalf("file metadata = %#v, want skipped F_LARGE too_large", file)
	}
	_, ok = file["content"]
	require.False(t, ok, "file metadata serialized content: %#v", file)
}

func TestSlackEventsDelayedFileShareCreatesNeutralArtifactInput(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	slackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth.test", "/api/auth.test":
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true, "team_id": "T123", "user_id": "U_BOT", "bot_id": "B123",
			})
		case "/oauth.v2.access":
			writeJSON(w, http.StatusOK, slackOAuthTestResponse("xoxb-events-token"))
		case "/users.info", "/conversations.info":
			writeSlackLookupTestResponse(t, w, r)
			return
		case "/files/delayed.png":
			if r.Header.Get("Authorization") != "Bearer xoxb-events-token" {
				t.Errorf("file download authorization = %q", r.Header.Get("Authorization"))
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(testPNGBytes)
		case "/conversations.history", "/conversations.replies":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "messages": []any{}})
		case "/reactions.add":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			t.Errorf("unexpected slack test path %s", r.URL.Path)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
	}))
	defer slackServer.Close()
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-delayed-file")
	mention := `{"type":"event_callback","team_id":"T123","api_app_id":"A123",` +
		`"event_id":"Ev-delayed-mention","authorizations":[{"team_id":"T123",` +
		`"user_id":"U_BOT","is_bot":true}],"event":{"type":"app_mention","user":"U123",` +
		`"text":"<@U_BOT> inspect this","channel":"CDELAY","channel_type":"channel",` +
		`"ts":"222.333","team":"T123"}}`
	requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, mention, "", http.StatusOK,
		unitSlackSignedHeaders(mention, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	integrationTarget, err := slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx,
		fixture.Project.ProjectUUID, fixture.Install.ID, "CDELAY:222.333")
	require.NoError(t, err, "get delayed file integration target")
	fileShare := `{"type":"event_callback","team_id":"T123","api_app_id":"A123",` +
		`"event_id":"Ev-delayed-file","authorizations":[{"team_id":"T123",` +
		`"user_id":"U_BOT","is_bot":true}],"event":{"type":"message","subtype":"file_share",` +
		`"user":"U123","text":"inspect this","channel":"CDELAY",` +
		`"channel_type":"channel","ts":"222.333","team":"T123","files":[` +
		`{"id":"F_DELAY","name":"delayed.png","mimetype":"image/png","size":` +
		strconv.Itoa(len(testPNGBytes)) + `,"url_private_download":"` + slackServer.URL + `/files/delayed.png"}` +
		`]}}`
	response := requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, fileShare, "",
		http.StatusOK, unitSlackSignedHeaders(fileShare, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("delayed file response=%v want received", response)
	}
	input, found, err := fixture.Project.Store.Execution().GetIntegrationTargetInputByIdempotency(
		ctx,
		executionstore.GetIntegrationTargetInputByIdempotencyInput{
			IntegrationID:       fixture.Install.ID,
			IntegrationTargetID: integrationTarget.ID,
			IdempotencyKey: slackCurrentEventKey(slack.EventsEnvelope{
				TeamID: "T123",
				Event:  slack.Event{Channel: "CDELAY", TS: "222.333", Files: []slack.File{{ID: "F_DELAY"}}},
			}),
		},
	)
	if err != nil {
		t.Fatalf("get delayed file input: %v", err)
	} else if !found {
		t.Fatal("delayed file input missing")
	}
	assertAgentInputText(
		t,
		ctx,
		pool,
		input,
		"This Slack thread may include multiple participants, and not every message is necessarily directed at you. Use your judgment to decide whether to use your Slack messaging tool at all.\n\n"+
			"<@U123> (Ada) in <#CDELAY> (#delayed), thread 222.333:\n"+
			"Files for the previous Slack message.",
		[]bool{true},
	)
	assertAgentInputArtifactBlock(t, ctx, pool, input)
	response = requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, fileShare, "",
		http.StatusOK, unitSlackSignedHeaders(fileShare, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("delayed file replay response=%v want received", response)
	}
	var inputCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)::int
		FROM agent_inputs
		WHERE project_id = $1
		  AND agent_id = $2
		  AND integration_target_id = $3
	`, fixture.Project.ProjectUUID, integrationTarget.AgentID, integrationTarget.ID).Scan(&inputCount); err != nil {
		t.Fatalf("count delayed file inputs: %v", err)
	}
	require.Equal(t, 2, inputCount, "agent inputs")
}

func TestSlackEventsFileShareBeforeIntegrationMentionSuppressesMentionDuplicate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	slackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth.test", "/api/auth.test":
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true, "team_id": "T123", "user_id": "U_BOT", "bot_id": "B123",
			})
		case "/oauth.v2.access":
			writeJSON(w, http.StatusOK, slackOAuthTestResponse("xoxb-events-token"))
		case "/users.info", "/conversations.info":
			writeSlackLookupTestResponse(t, w, r)
			return
		case "/files/first.png":
			if r.Header.Get("Authorization") != "Bearer xoxb-events-token" {
				t.Errorf("file download authorization = %q", r.Header.Get("Authorization"))
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(testPNGBytes)
		case "/conversations.history", "/conversations.replies":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "messages": []any{}})
		case "/reactions.add":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			t.Errorf("unexpected slack test path %s", r.URL.Path)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
	}))
	defer slackServer.Close()
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-file-before-mention")
	fileShare := `{"type":"event_callback","team_id":"T123","api_app_id":"A123",` +
		`"event_id":"Ev-file-before-mention-file","authorizations":[{"team_id":"T123",` +
		`"user_id":"U_BOT","is_bot":true}],"event":{"type":"message","subtype":"file_share",` +
		`"user":"U123","text":"<@U_BOT> inspect this","channel":"CFILEFIRST",` +
		`"channel_type":"channel","ts":"222.333","team":"T123","files":[` +
		`{"id":"F_FIRST","name":"first.png","mimetype":"image/png","size":` +
		strconv.Itoa(len(testPNGBytes)) + `,"url_private_download":"` + slackServer.URL + `/files/first.png"}` +
		`]}}`
	response := requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, fileShare, "",
		http.StatusOK, unitSlackSignedHeaders(fileShare, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("file share response=%v want received", response)
	}
	integrationTarget, err := slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx,
		fixture.Project.ProjectUUID, fixture.Install.ID, "CFILEFIRST:222.333")
	require.NoError(t, err, "get file-first integration target")
	integrationMention := `{"type":"event_callback","team_id":"T123","api_app_id":"A123",` +
		`"event_id":"Ev-file-before-mention-app","authorizations":[{"team_id":"T123",` +
		`"user_id":"U_BOT","is_bot":true}],"event":{"type":"app_mention","user":"U123",` +
		`"text":"<@U_BOT> inspect this","channel":"CFILEFIRST","channel_type":"channel",` +
		`"ts":"222.333","team":"T123"}}`
	response = requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, integrationMention, "",
		http.StatusOK, unitSlackSignedHeaders(integrationMention, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("app mention duplicate response=%v want received", response)
	}
	var inputCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)::int
		FROM agent_inputs
		WHERE project_id = $1
		  AND agent_id = $2
		  AND integration_target_id = $3
	`, fixture.Project.ProjectUUID, integrationTarget.AgentID, integrationTarget.ID).Scan(&inputCount); err != nil {
		t.Fatalf("count file-first inputs: %v", err)
	}
	require.Equal(t, 1, inputCount, "agent inputs")
}

func TestSlackEventsMentionedThreadFileShareCreatesArtifactInput(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	slackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth.test", "/api/auth.test":
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true, "team_id": "T123", "user_id": "U_BOT", "bot_id": "B123",
			})
		case "/oauth.v2.access":
			writeJSON(w, http.StatusOK, slackOAuthTestResponse("xoxb-events-token"))
		case "/users.info", "/conversations.info":
			writeSlackLookupTestResponse(t, w, r)
			return
		case "/files/thread.png":
			if r.Header.Get("Authorization") != "Bearer xoxb-events-token" {
				t.Errorf("file download authorization = %q", r.Header.Get("Authorization"))
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(testPNGBytes)
		case "/conversations.replies":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "messages": []any{}})
		case "/reactions.add":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			t.Errorf("unexpected slack test path %s", r.URL.Path)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
	}))
	defer slackServer.Close()
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-mentioned-thread-file")
	body := `{"type":"event_callback","team_id":"T123","api_app_id":"A123",` +
		`"event_id":"Ev-mentioned-thread-file","authorizations":[{"team_id":"T123",` +
		`"user_id":"U_BOT","is_bot":true}],"event":{"type":"message","subtype":"file_share",` +
		`"user":"U123","text":"<@U_BOT> inspect this","channel":"CTHREADFILE",` +
		`"channel_type":"channel","ts":"333.444","thread_ts":"111.222","team":"T123",` +
		`"files":[{"id":"F_THREAD","name":"thread.png","mimetype":"image/png","size":` +
		strconv.Itoa(len(testPNGBytes)) + `,"url_private_download":"` + slackServer.URL + `/files/thread.png"}]}}`
	response := requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, body, "", http.StatusOK,
		unitSlackSignedHeaders(body, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("mentioned thread file response=%v want received", response)
	}
	integrationTarget, err := slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx,
		fixture.Project.ProjectUUID, fixture.Install.ID, "CTHREADFILE:111.222")
	require.NoError(t, err, "get mentioned thread file integration")
	input, found, err := fixture.Project.Store.Execution().GetIntegrationTargetInputByIdempotency(
		ctx,
		executionstore.GetIntegrationTargetInputByIdempotencyInput{
			IntegrationID:       fixture.Install.ID,
			IntegrationTargetID: integrationTarget.ID,
			IdempotencyKey: slackCurrentEventKey(slack.EventsEnvelope{
				TeamID: "T123",
				Event:  slack.Event{Channel: "CTHREADFILE", TS: "333.444", Files: []slack.File{{ID: "F_THREAD"}}},
			}),
		},
	)
	if err != nil {
		t.Fatalf("get mentioned thread file input: %v", err)
	} else if !found {
		t.Fatal("mentioned thread file input missing")
	}
	assertAgentInputText(
		t,
		ctx,
		pool,
		input,
		"This message was routed to a Slack thread attached to this agent.\n\n"+
			"<@U123> (Ada) in <#CTHREADFILE> (#thread-file), thread 111.222:\n"+
			"<@U_BOT> (Omnara) inspect this",
		[]bool{true, false},
	)
	artifactID := assertAgentInputArtifactBlock(t, ctx, pool, input)
	_, _, err = fixture.Project.Store.Artifacts().GetArtifactBlob(ctx, fixture.Project.ProjectUUID,
		integrationTarget.AgentID, artifactID)
	require.NoError(t, err, "get mentioned thread file artifact")
}

func TestSlackEventsReactionFailureStillAcceptsInput(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	reactionAttempts := make(chan struct{}, 1)
	slackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth.test", "/api/auth.test":
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true, "team_id": "T123", "user_id": "U_BOT", "bot_id": "B123",
			})
		case "/oauth.v2.access":
			writeJSON(w, http.StatusOK, slackOAuthTestResponse("xoxb-events-token"))
		case "/users.info", "/conversations.info":
			writeSlackLookupTestResponse(t, w, r)
			return
		case "/reactions.add":
			reactionAttempts <- struct{}{}
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "missing_scope"})
		default:
			t.Errorf("unexpected slack test path %s", r.URL.Path)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
	}))
	defer slackServer.Close()
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-reaction-failure")

	body := `{"type":"event_callback","team_id":"T123","api_app_id":"A123",` +
		`"event_id":"Ev-reaction-failure","authorizations":[{"team_id":"T123",` +
		`"user_id":"U_BOT","is_bot":true}],"event":{"type":"message","user":"U123",` +
		`"text":"hello from dm","channel":"D123","channel_type":"im","ts":"111.222",` +
		`"team":"T123","user_profile":{"display_name":"Asher"}}}`
	response := requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, body, "", http.StatusOK,
		unitSlackSignedHeaders(body, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("event response=%v want received", response)
	}
	select {
	case <-reactionAttempts:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slack reaction attempt")
	}
	integrationTarget, err := slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx,
		fixture.Project.ProjectUUID, fixture.Install.ID, "D123")
	require.NoError(t, err, "get dm integration target")
	if _, found, err := fixture.Project.Store.Execution().GetIntegrationTargetInputByIdempotency(
		ctx,
		executionstore.GetIntegrationTargetInputByIdempotencyInput{
			IntegrationID:       fixture.Install.ID,
			IntegrationTargetID: integrationTarget.ID,
			IdempotencyKey:      "slack:message:T123:D123:111.222",
		},
	); err != nil {
		t.Fatalf("get integration input: %v", err)
	} else if !found {
		t.Fatal("reaction failure event did not create input")
	}
}

func TestSlackEventsThreadStartHistoryFetchBoundsBeforeTrigger(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	var historyForm map[string]string
	historyCalls := 0
	slackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth.test", "/api/auth.test":
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true, "team_id": "T123", "user_id": "U_BOT", "bot_id": "B123",
			})
		case "/oauth.v2.access":
			writeJSON(w, http.StatusOK, slackOAuthTestResponse("xoxb-events-token"))
		case "/conversations.replies":
			historyCalls++
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse history form: %v", err)
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			historyForm = map[string]string{
				"channel":   r.Form.Get("channel"),
				"ts":        r.Form.Get("ts"),
				"latest":    r.Form.Get("latest"),
				"inclusive": r.Form.Get("inclusive"),
				"limit":     r.Form.Get("limit"),
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":       true,
				"messages": []any{map[string]string{"user": "U999", "text": "earlier", "ts": "111.100"}},
			})
		case "/users.info", "/conversations.info":
			writeSlackLookupTestResponse(t, w, r)
			return
		case "/reactions.add":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			t.Errorf("unexpected slack test path %s", r.URL.Path)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
	}))
	defer slackServer.Close()
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-thread-history")
	body := `{"type":"event_callback","team_id":"T123","api_app_id":"A123",` +
		`"event_id":"Ev-thread-history","authorizations":[{"team_id":"T123",` +
		`"user_id":"U_BOT","is_bot":true}],"event":{"type":"app_mention","user":"U123",` +
		`"text":"<@U_BOT> use the prior context","channel":"C123",` +
		`"channel_type":"channel","ts":"222.333","thread_ts":"111.222","team":"T123"}}`
	requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, body, "", http.StatusOK,
		unitSlackSignedHeaders(body, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if historyForm["channel"] != "C123" || historyForm["ts"] != "111.222" ||
		historyForm["latest"] != "222.333" ||
		historyForm["inclusive"] != "false" ||
		historyForm["limit"] != strconv.Itoa(slack.DefaultHistoryContextLimit) {
		t.Fatalf("unexpected conversations.replies form: %+v", historyForm)
	}
	requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, body, "", http.StatusOK,
		unitSlackSignedHeaders(body, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	require.Equal(t, 1, historyCalls, "replayed event fetched history")
	integrationTarget, err := slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx,
		fixture.Project.ProjectUUID, fixture.Install.ID, "C123:111.222")
	require.NoError(t, err, "get integration target")
	input, found, err := fixture.Project.Store.Execution().GetIntegrationTargetInputByIdempotency(
		ctx,
		executionstore.GetIntegrationTargetInputByIdempotencyInput{
			IntegrationID:       fixture.Install.ID,
			IntegrationTargetID: integrationTarget.ID,
			IdempotencyKey:      "slack:message:T123:C123:222.333",
		},
	)
	if err != nil {
		t.Fatalf("get history input: %v", err)
	} else if !found {
		t.Fatal("thread history event input missing")
	}
	assertAgentInputText(
		t,
		ctx,
		pool,
		input,
		"This message directly mentioned the agent inside an existing Slack thread.\n\n"+
			"Earlier Slack thread context (first page, oldest-first; newer replies may be omitted):\n"+
			"<@U999> (Grace): earlier\n\n"+
			"<@U123> (Ada) in <#C123> (#general), thread 111.222:\n"+
			"<@U_BOT> (Omnara) use the prior context",
		[]bool{true, false},
	)
}

func TestSlackEventsHistoryRateLimitContinues(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	slackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth.test", "/api/auth.test":
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true, "team_id": "T123", "user_id": "U_BOT", "bot_id": "B123",
			})
		case "/oauth.v2.access":
			writeJSON(w, http.StatusOK, slackOAuthTestResponse("xoxb-events-token"))
		case "/conversations.history":
			w.WriteHeader(http.StatusTooManyRequests)
		case "/users.info", "/conversations.info":
			writeSlackLookupTestResponse(t, w, r)
			return
		case "/reactions.add":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			t.Errorf("unexpected slack test path %s", r.URL.Path)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
	}))
	defer slackServer.Close()
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-history-rate-limit")
	body := `{"type":"event_callback","team_id":"T123","api_app_id":"A123",` +
		`"event_id":"Ev-history-rate-limit","authorizations":[{"team_id":"T123",` +
		`"user_id":"U_BOT","is_bot":true}],"event":{"type":"app_mention","user":"U123",` +
		`"text":"<@U_BOT> run","channel":"C123","channel_type":"channel",` +
		`"ts":"111.222","team":"T123"}}`
	requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, body, "", http.StatusOK,
		unitSlackSignedHeaders(body, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	integrationTarget, err := slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx,
		fixture.Project.ProjectUUID, fixture.Install.ID, "C123:111.222")
	require.NoError(t, err, "get integration target")
	input, found, err := fixture.Project.Store.Execution().GetIntegrationTargetInputByIdempotency(
		ctx,
		executionstore.GetIntegrationTargetInputByIdempotencyInput{
			IntegrationID:       fixture.Install.ID,
			IntegrationTargetID: integrationTarget.ID,
			IdempotencyKey:      "slack:message:T123:C123:111.222",
		},
	)
	require.NoError(t, err, "get history input")
	require.True(t, found, "history rate-limit input missing")
	var metadata map[string]any
	require.NoError(t, json.Unmarshal(input.Metadata, &metadata), "unmarshal metadata")
	if metadata["history_status"] != "rate_limited" {
		t.Fatalf("history_status=%v want rate_limited metadata=%v", metadata["history_status"], metadata)
	}
}

func TestSlackEventsPostsMessageOnlyAfterTerminalAgentLaunchFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	postedMessages := make(chan map[string]any, 1)
	expectedAttempts := integrationstore.IntegrationInboxMaxAttempts
	slackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth.test", "/api/auth.test":
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true, "team_id": "T123", "user_id": "U_BOT", "bot_id": "B123",
			})
		case "/oauth.v2.access":
			writeJSON(w, http.StatusOK, slackOAuthTestResponse("xoxb-events-token"))
		case "/users.info", "/conversations.info":
			writeSlackLookupTestResponse(t, w, r)
			return
		case "/conversations.history", "/conversations.replies":
			writeJSON(w, 200, map[string]any{"ok": true, "messages": []any{}})
		case "/chat.postMessage":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("decode slack launch failure message: %v", err)
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			var state string
			var attempts int
			var completed bool
			if err := pool.QueryRow(ctx, `
SELECT state,attempt_count,completed_at IS NOT NULL
FROM integration_inbox ORDER BY created_at DESC LIMIT 1
`).Scan(&state, &attempts, &completed); err != nil {
				t.Errorf("read receipt during failure notice: %v", err)
			} else if state != "failed" || attempts != expectedAttempts || !completed {
				t.Errorf("notice preceded terminal commit: state=%s attempts=%d completed=%v", state, attempts, completed)
			}
			select {
			case postedMessages <- payload:
			default:
				t.Error("unexpected duplicate failure notice")
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": "C123", "ts": "222.333"})
		default:
			t.Errorf("unexpected slack test path %s", r.URL.Path)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
	}))
	defer slackServer.Close()
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-launch-failure")

	one := 1
	memoryMB := 1024
	tx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin launch failure pool setup")
	if err := fixture.Project.Store.Execution().ProvisionOrganizationDefaultsTx(
		ctx,
		tx,
		fixture.Project.OrgUUID,
		fixture.Project.ProjectUUID,
		[]executionstore.DefaultMachinePoolTemplate{{
			Name:                          "Slack Launch Failure Pool",
			Provider:                      "unikraft",
			ProviderAuthEnvVar:            "TEST_UNIKRAFT_TOKEN",
			DefaultMachineCPU:             &one,
			DefaultMachineMemoryMB:        &memoryMB,
			DefaultMachineEnv:             json.RawMessage(`{}`),
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"test","metro":"sfo"}`),
			MaxTotalMachines:              0,
			MaxTotalCPU:                   &one,
			MaxTotalMemoryMB:              &memoryMB,
			MaxMachineCPU:                 &one,
			MaxMachineMemoryMB:            &memoryMB,
		}},
	); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("provision launch failure pool: %v", err)
	}
	require.NoError(t, tx.Commit(ctx), "commit launch failure pool setup")

	profileID, err := publicid.Encode(publicid.KindAgentProfile, fixture.ProfileID)
	require.NoError(t, err, "encode profile id")
	profile, err := fixture.Project.Store.Execution().GetAgentProfile(ctx, fixture.Project.ProjectUUID,
		fixture.ProfileID)
	require.NoError(t, err, "get agent profile")
	currentConfigID, err := publicid.Encode(publicid.KindAgentConfig, profile.CurrentConfigID)
	require.NoError(t, err, "encode current config id")
	sourceYAML := "instruction: Help the user make progress.\n" +
		"model:\n" +
		"  provider_config: openai-prod\n" +
		"  name: gpt-test\n" +
		"machine_sources:\n" +
		"  - machine_pool_name: Slack Launch Failure Pool\n" +
		"    max_machines: 1\n" +
		"    initial_num_machines: 1\n" +
		"tools:\n" +
		"  " + toolcatalog.IntegrationToolName(fixture.Install.Name, toolcatalog.IntegrationOperationPostMessage) + ": {}\n"
	config := createPublicHTTPAgentConfig(t, fixture.Handler, fixture.Project, "slack-events-launch-failure", "yaml",
		sourceYAML, fixture.Project.AdminToken, http.StatusCreated)
	requestJSONWithHeaders(
		t,
		fixture.Handler,
		http.MethodPost,
		fixture.Project.ProjectPath+"/agent-profiles/"+profileID+"/config",
		`{"config":"`+testutil.RequireType[string](t,
			config["id"])+`","expected_current_config_id":"`+currentConfigID+`"}`,
		"idem-slack-events-launch-failure-config",
		http.StatusOK,
		authHeaders(fixture.Project.AdminToken),
	)

	assertLaunchFailure := func(eventID, threadTS, expectedMessage string, maxAttempts int) {
		expectedAttempts = maxAttempts
		t.Helper()
		body := fmt.Sprintf(
			`{"type":"event_callback","team_id":"T123","api_app_id":"A123","event_id":"%s","authorizations":[{"team_id":"T123","user_id":"U_BOT","is_bot":true}],"event":{"type":"app_mention","user":"U123","text":"<@U_BOT> run","channel":"C123","channel_type":"channel","ts":"%s","team":"T123"}}`,
			eventID,
			threadTS,
		)
		response := requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, body, "",
			http.StatusOK, unitSlackSignedHeaders(body, "signing-secret"))
		require.Equal(t, "received", response["ok"])
		worker := slackJourneyWorker(fixture.Project, fixture.Slack)
		var frozenPlan json.RawMessage
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			if attempt > 1 {
				_, err := pool.Exec(ctx,
					`UPDATE integration_inbox SET next_attempt_at=now() WHERE project_id=$1 AND receipt_key=$2`,
					fixture.Project.ProjectUUID, "slack:"+eventID)
				require.NoError(t, err)
			}
			worked, consumeErr := worker.RunOnce(ctx)
			require.True(t, worked, "attempt %d", attempt)
			require.True(t,
				errors.Is(consumeErr, storeerr.ErrStateTransitionConflict) ||
					errors.Is(consumeErr, storeerr.ErrManagedWorkAdmissionDenied),
				"attempt %d: %v", attempt, consumeErr)
			var plan json.RawMessage
			var state, lastError string
			var attempts int
			var completed, retryScheduled bool
			require.NoError(t, pool.QueryRow(ctx, `
SELECT plan,state,last_error,attempt_count,completed_at IS NOT NULL,next_attempt_at > updated_at
FROM integration_inbox WHERE project_id=$1 AND receipt_key=$2
`, fixture.Project.ProjectUUID, "slack:"+eventID).Scan(
				&plan, &state, &lastError, &attempts, &completed, &retryScheduled))
			require.Equal(t, attempt, attempts)
			require.NotEmpty(t, lastError)
			require.NotEqual(t, "{}", string(plan))
			if attempt == 1 {
				frozenPlan = plan
			} else {
				require.JSONEq(t, string(frozenPlan), string(plan), "retries retain the frozen plan")
			}
			if attempt < maxAttempts {
				require.Equal(t, "queued", state)
				require.False(t, completed)
				require.True(t, retryScheduled, "retry keeps the existing backoff")
				select {
				case message := <-postedMessages:
					t.Fatalf("failure notice before terminal attempt %d: %v", attempt, message)
				default:
				}
			} else {
				require.Equal(t, "failed", state)
				require.True(t, completed, "terminal failure starts receipt retention")
			}
		}
		select {
		case message := <-postedMessages:
			require.Equal(t, "C123", message["channel"])
			require.Equal(t, threadTS, message["thread_ts"])
			require.Equal(t, expectedMessage, message["text"])
			require.NotContains(t, message, "metadata", "failure notice must not claim an accepted agent message")
		default:
			t.Fatal("terminal worker attempt did not post a failure notice")
		}
		requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath,
			body, "", http.StatusOK, unitSlackSignedHeaders(body, "signing-secret"))
		worked, retryErr := worker.RunOnce(ctx)
		require.NoError(t, retryErr)
		require.False(t, worked, "failed receipts must not be requeued")
		select {
		case message := <-postedMessages:
			t.Fatalf("repeated terminal failure notice: %v", message)
		default:
		}
		providerRef := "C123:" + threadTS
		_, targetErr := slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(),
			ctx, fixture.Project.ProjectUUID, fixture.Install.ID, providerRef)
		require.ErrorIs(t, targetErr, storeerr.ErrNotFound)
		var agentCount int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*) FROM agents WHERE project_id = $1`, fixture.Project.ProjectUUID).Scan(&agentCount))
		require.Zero(t, agentCount, "failed admission must not create agents")
	}

	assertLaunchFailure("Ev-launch-capacity-failure", "111.444",
		"I couldn't deliver this request to the agent. Please send your message again.",
		integrationstore.IntegrationInboxMaxAttempts)
	result, err := pool.Exec(ctx, `
UPDATE machine_pools
SET max_total_machines = 1,
    updated_at = transaction_timestamp()
WHERE org_id = $1 AND name = 'Slack Launch Failure Pool'
`, fixture.Project.OrgUUID)
	require.NoError(t, err, "open launch failure pool capacity")
	require.Equal(t, int64(1), result.RowsAffected(), "updated launch failure pools")
	_, err = pool.Exec(ctx, `
INSERT INTO org_managed_work_admission(org_id, new_managed_work_allowed)
VALUES ($1, false)
ON CONFLICT (org_id) DO UPDATE
SET new_managed_work_allowed = EXCLUDED.new_managed_work_allowed
`, fixture.Project.OrgUUID)
	require.NoError(t, err, "disable managed work admission")
	assertLaunchFailure("Ev-launch-admission-failure", "111.445",
		"The Omnara agent is unavailable. Please contact the integration owner.", 1)
}

func TestSlackEventsLauncherIndependentOfDisabledPostTool(
	t *testing.T,
) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	slackServer := newSlackEventsTestServer(t)
	defer slackServer.Close()
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-disabled-send-tool")

	profileID, err := publicid.Encode(publicid.KindAgentProfile, fixture.ProfileID)
	require.NoError(t, err, "encode profile id")
	profile, err := fixture.Project.Store.Execution().GetAgentProfile(ctx, fixture.Project.ProjectUUID,
		fixture.ProfileID)
	require.NoError(t, err, "get agent profile")
	currentConfigID, err := publicid.Encode(publicid.KindAgentConfig, profile.CurrentConfigID)
	require.NoError(t, err, "encode current config id")
	sourceYAML := "instruction: Help the user make progress.\n" +
		"model:\n" +
		"  provider_config: openai-prod\n" +
		"  name: gpt-test\n" +
		"tools:\n" +
		"  " + toolcatalog.IntegrationToolName(fixture.Install.Name, toolcatalog.IntegrationOperationPostMessage) + ":\n" +
		"    enabled: false\n"
	config := createPublicHTTPAgentConfig(t, fixture.Handler, fixture.Project, "slack-events-disabled-send-tool",
		"yaml", sourceYAML, fixture.Project.AdminToken, http.StatusCreated)
	requestJSONWithHeaders(
		t,
		fixture.Handler,
		http.MethodPost,
		fixture.Project.ProjectPath+"/agent-profiles/"+profileID+"/config",
		`{"config":"`+testutil.RequireType[string](t,
			config["id"])+`","expected_current_config_id":"`+currentConfigID+`"}`,
		"idem-slack-events-disabled-send-tool-config",
		http.StatusOK,
		authHeaders(fixture.Project.AdminToken),
	)
	body := `{"type":"event_callback","team_id":"T123","api_app_id":"A123","event_id":"Ev-disabled-send-tool","authorizations":[{"team_id":"T123","user_id":"U_BOT","is_bot":true}],"event":{"type":"app_mention","user":"U123","text":"<@U_BOT> run","channel":"C123","channel_type":"channel","ts":"111.333","team":"T123"}}`
	response := requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, body, "", http.StatusOK,
		unitSlackSignedHeaders(body, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("response=%v want received", response)
	}
	target, err := slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx, fixture.Project.ProjectUUID,
		fixture.Install.ID, "C123:111.333")
	require.NoError(t, err, "disabled post tool must not prevent integration launch")
	agent, err := fixture.Project.Store.Execution().GetAgentInProject(ctx, fixture.Project.ProjectUUID, target.AgentID)
	require.NoError(t, err)
	compiledConfig, _, err := fixture.Project.Store.Execution().GetAgentConfig(ctx, fixture.Project.ProjectUUID,
		agent.CurrentConfigID)
	require.NoError(t, err)
	var compiled agentconfig.Compiled
	require.NoError(t, json.Unmarshal(compiledConfig.CompiledDefinition, &compiled))
	require.False(t, compiled.Tools[toolcatalog.IntegrationToolName(fixture.Install.Name,
		toolcatalog.IntegrationOperationPostMessage)].Enabled)
	subscriptions, err := fixture.Project.Store.Integrations().ListIntegrationSubscriptions(
		ctx, integrationstore.ListIntegrationSubscriptionsInput{
			ProjectID: fixture.Project.ProjectUUID, IntegrationID: fixture.Install.ID, Limit: 100,
		})
	require.NoError(t, err)
	require.Len(t, subscriptions.Subscriptions, 1)
	require.Equal(t, agent.ID, subscriptions.Subscriptions[0].AgentID)
}

func TestSlackEventsNameUpdatesRefreshDisplayNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	slackServer := newSlackEventsTestServer(t)
	defer slackServer.Close()
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-name-updates")
	mention := `{"type":"event_callback","team_id":"T123","api_app_id":"A123",` +
		`"event_id":"Ev-name-update-mention","authorizations":[{"team_id":"T123",` +
		`"user_id":"U_BOT","is_bot":true}],"event":{"type":"app_mention","user":"U123",` +
		`"text":"<@U_BOT> start","channel":"C123","channel_type":"channel",` +
		`"ts":"111.222","team":"T123"}}`
	response := requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, mention, "", http.StatusOK,
		unitSlackSignedHeaders(mention, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("mention response=%v want received", response)
	}
	userChange := `{"type":"event_callback","team_id":"T123","api_app_id":"A123",` +
		`"event_id":"Ev-name-update-user","authorizations":[{"team_id":"T123",` +
		`"user_id":"U_BOT","is_bot":true}],"event":{"type":"user_profile_changed",` +
		`"user":{"id":"U123","name":"ada","profile":{"display_name":"Ada Lovelace"}}}}`
	response = requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, userChange, "",
		http.StatusOK, unitSlackSignedHeaders(userChange, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "updated" {
		t.Fatalf("user_profile_changed response=%v want updated", response)
	}
	names, err := fixture.Project.Store.Execution().ListActorDisplayNames(ctx, fixture.Project.ProjectUUID,
		executionstore.ActorProviderIntegration, "slack:T123", []string{"U123"})
	require.NoError(t, err, "list external user display names")
	require.Equal(t, "Ada Lovelace", names["U123"], "user display name")
	rename := `{"type":"event_callback","team_id":"T123","api_app_id":"A123",` +
		`"event_id":"Ev-name-update-channel","authorizations":[{"team_id":"T123",` +
		`"user_id":"U_BOT","is_bot":true}],"event":{"type":"channel_rename",` +
		`"channel":{"id":"C123","name":"general-renamed"}}}`
	response = requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, rename, "", http.StatusOK,
		unitSlackSignedHeaders(rename, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "updated" {
		t.Fatalf("channel_rename response=%v want updated", response)
	}
	integrationTarget, err := slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx,
		fixture.Project.ProjectUUID, fixture.Install.ID, "C123:111.222")
	require.NoError(t, err, "get integration target")
	require.Equal(t, "general-renamed", integrationTarget.DisplayName, "conversation display name")
}

func TestSlackEventsSlowLookupsStillAcceptInput(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	releaseSlowLookups := make(chan struct{})
	blockUntilReleased := func(r *http.Request) {
		select {
		case <-releaseSlowLookups:
		case <-r.Context().Done():
		}
	}
	slackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth.test", "/api/auth.test":
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true, "team_id": "T123", "user_id": "U_BOT", "bot_id": "B123",
			})
		case "/oauth.v2.access":
			writeJSON(w, http.StatusOK, slackOAuthTestResponse("xoxb-events-token"))
		case "/conversations.history", "/conversations.replies":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "messages": []any{}})
		case "/users.info":
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse users.info form: %v", err)
				http.Error(w, "test handler failed", http.StatusInternalServerError)
				return
			}
			if r.Form.Get("user") != "U_BOT" {
				blockUntilReleased(r)
			}
			writeSlackLookupTestResponse(t, w, r)
			return
		case "/conversations.info":
			blockUntilReleased(r)
			writeSlackLookupTestResponse(t, w, r)
			return
		case "/reactions.add":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			t.Errorf("unexpected slack test path %s", r.URL.Path)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
	}))
	defer slackServer.Close()
	defer close(releaseSlowLookups)
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-events-slow-lookups")
	body := `{"type":"event_callback","team_id":"T123","api_app_id":"A123",` +
		`"event_id":"Ev-slow-lookups","authorizations":[{"team_id":"T123",` +
		`"user_id":"U_BOT","is_bot":true}],"event":{"type":"app_mention","user":"U123",` +
		`"text":"<@U_BOT> hello","channel":"C123","channel_type":"channel",` +
		`"ts":"111.222","user_team":"T123"}}`
	started := time.Now()
	response := requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackEventsPath, body, "", http.StatusOK,
		unitSlackSignedHeaders(body, "signing-secret"))
	drainSlackJourney(t, ctx, fixture.Project, fixture.Slack)
	if response["ok"] != "received" {
		t.Fatalf("slow lookup response=%v want received", response)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("slow lookups delayed event handling by %s", elapsed)
	}
	integrationTarget, err := slackJourneyTarget(t, pool, fixture.Project.Store.Integrations(), ctx,
		fixture.Project.ProjectUUID, fixture.Install.ID, "C123:111.222")
	require.NoError(t, err, "get integration target")
	input, found, err := fixture.Project.Store.Execution().GetIntegrationTargetInputByIdempotency(
		ctx,
		executionstore.GetIntegrationTargetInputByIdempotencyInput{
			IntegrationID:       fixture.Install.ID,
			IntegrationTargetID: integrationTarget.ID,
			IdempotencyKey:      "slack:message:T123:C123:111.222",
		},
	)
	if err != nil {
		t.Fatalf("get input: %v", err)
	} else if !found {
		t.Fatal("input missing")
	}
	assertAgentInputText(
		t,
		ctx,
		pool,
		input,
		"The agent was mentioned in a Slack channel, so this message starts a new Slack thread for communicating with the agent.\n\n"+
			"<@U123> in <#C123>, thread 111.222:\n"+
			"<@U_BOT> (Omnara) hello",
		[]bool{true, false},
	)
}

func TestSlackActionsRejectMalformedOwnerReference(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	slackServer := newSlackEventsTestServer(t)
	defer slackServer.Close()
	fixture := newSlackEventsIntegrationFixture(t, ctx, pool, slackServer, "slack-actions-malformed-value")

	body := `payload={"type":"block_actions","api_app_id":"A123","team":{"id":"T123"},` +
		`"user":{"id":"U_ACTION","team_id":"T123"},` +
		`"actions":[{"action_id":"omnara_interaction","value":"{}"}]}`
	requestJSONWithHeaders(t, fixture.Handler, http.MethodPost, slackActionsPath, body, "", http.StatusNotFound,
		unitSlackSignedHeaders(body, "signing-secret"))
}

type slackEventsIntegrationFixture struct {
	Slack     slack.OAuthConfig
	ProfileID uuid.UUID
	Handler   http.Handler
	Project   publicHTTPProject
	Install   integrationstore.IntegrationRecord
}

func newSlackEventsIntegrationFixture(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	slackServer *httptest.Server,
	seed string,
	clients ...*http.Client,
) slackEventsIntegrationFixture {
	t.Helper()
	target, err := url.Parse(slackServer.URL)
	require.NoError(t, err)
	client := &http.Client{Transport: capturedTestTransport{base: slackServer.Client().Transport, target: target}}
	if len(clients) > 0 && clients[0] != nil {
		client = clients[0]
	}
	handler := newIntegrationServerWithStoreOptions(
		pool,
		[]storage.Option{storage.WithBlobStore(integrationblob.MustOpen(t, ctx))},
		WithPublicURL("https://omnara.test"),
		WithIntegrationHTTPClient(client),
		WithSlackOAuth(SlackOAuthConfig{
			AccessURL:  slackServer.URL + "/oauth.v2.access",
			APIURL:     slackServer.URL,
			HTTPClient: client,
		}),
	)
	project := bootstrapPublicHTTPProject(t, handler, seed)
	profile := createSlackReadyHTTPProfile(t, handler, project, seed, project.AdminToken)
	createBrowserSessionForHTTPTest(t, ctx, project.Store, project.AdminUserUUID, seed+"-browser", "slack-csrf")
	install := completeSlackOAuthInstall(t, handler, project, testutil.RequireType[string](t, profile["id"]),
		seed+"-browser", seed+"-code")
	return slackEventsIntegrationFixture{
		Slack:     slack.OAuthConfig{APIURL: slackServer.URL, HTTPClient: client},
		ProfileID: mustPublicHTTPID(t, publicid.KindAgentProfile, testutil.RequireType[string](t, profile["id"])),
		Handler:   handler,
		Project:   project,
		Install:   install,
	}
}

func newSlackEventsTestServer(t *testing.T) *httptest.Server {
	return newSlackEventsTestServerWithReactionAttempts(t, nil)
}

func newSlackEventsTestServerWithReactionAttempts(
	t *testing.T,
	reactionAttempts chan<- struct{},
	dismissals ...chan<- struct{},
) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth.test", "/api/auth.test":
			team, botUser := "T123", "U_BOT"
			switch r.Header.Get("Authorization") {
			case "Bearer xoxb-A_SECOND":
				botUser = "U_SECOND_BOT"
			case "Bearer xoxb-A111":
				team, botUser = "T111", "U_BOT_A"
			case "Bearer xoxb-A222":
				team, botUser = "T222", "U_BOT_B"
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true, "team_id": team, "user_id": botUser, "bot_id": "B123",
			})
		case "/oauth.v2.access":
			writeJSON(w, http.StatusOK, slackOAuthTestResponse("xoxb-events-token"))
		case "/conversations.history", "/conversations.replies":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "messages": []any{}})
		case "/users.info", "/conversations.info":
			writeSlackLookupTestResponse(t, w, r)
			return
		case "/api/chat.postMessage":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				http.Error(w, "invalid body", http.StatusBadRequest)
				return
			}
			writeJSON(w, 200, map[string]any{"ok": true, "channel": body["channel"], "ts": "777.888"})
		case "/api/chat.update":
			writeJSON(w, 200, map[string]any{"ok": true})
			if len(dismissals) > 0 {
				dismissals[0] <- struct{}{}
			}
		case "/reactions.add":
			if reactionAttempts != nil {
				reactionAttempts <- struct{}{}
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			t.Errorf("unexpected slack test path %s", r.URL.Path)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
	}))
}

func writeSlackLookupTestResponse(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	if err := r.ParseForm(); err != nil {
		t.Errorf("parse slack lookup form: %v", err)
		http.Error(w, "invalid lookup form", http.StatusBadRequest)
		return
	}
	switch r.URL.Path {
	case "/users.info":
		userID := r.Form.Get("user")
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true,
			"user": map[string]any{
				"id":      userID,
				"team_id": map[string]string{"U123": "T123", "U_OTHER": "TOTHER"}[userID],
				"name":    slackTestUserName(userID),
				"profile": map[string]string{"display_name": slackTestUserName(userID)},
			},
		})
	case "/conversations.info":
		channelID := r.Form.Get("channel")
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"channel": map[string]string{"id": channelID, "name": slackTestChannelName(channelID)},
		})
	default:
		t.Errorf("unexpected slack lookup path %s", r.URL.Path)
		http.Error(w, "unexpected lookup path", http.StatusNotFound)
	}
}

func slackTestUserName(userID string) string {
	switch userID {
	case "U123":
		return "Ada"
	case "U456":
		return "Ben"
	case "U999":
		return "Grace"
	case "U_BOT", "U_BOT_B", "U_MANIFEST_BOT":
		return "Omnara"
	default:
		return userID
	}
}

func slackTestChannelName(channelID string) string {
	switch channelID {
	case "C123":
		return "general"
	case "COPEN":
		return "open"
	case "CEMPTY":
		return "empty"
	case "CPERMISSION":
		return "permission"
	case "CDELAY":
		return "delayed"
	case "CFILEFIRST":
		return "file-first"
	case "CTHREADFILE":
		return "thread-file"
	default:
		return channelID
	}
}

func assertAgentInputText(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	input executionstore.AgentInputRecord,
	want string,
	wantHidden []bool,
) {
	t.Helper()
	var texts []string
	var hidden []bool
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT array_agg(text_content ORDER BY ordinal),
		       array_agg(coalesce(block.metadata->>'omnara_hidden' = 'true', false) ORDER BY ordinal)
			FROM content_blocks block
			JOIN agent_inputs owner
			  ON owner.agent_id = block.agent_id
			 AND owner.id = block.owner_agent_input_id
			WHERE owner.project_id = $1
			  AND block.agent_id = $2
			  AND block.owner_agent_input_id = $3
			  AND block.block_kind = 'text'
	`, input.ProjectID, input.AgentID, input.ID).Scan(&texts, &hidden), "load agent input text content")
	require.NotEqual(t, 0, len(hidden), "agent input has no text blocks")
	last := len(texts) - 1
	if raw, ok := strings.CutPrefix(texts[last], "Incoming integration conversation: "); ok {
		require.True(t, hidden[last])
		var captured struct {
			Integration string                      `json:"integration"`
			Address     integrationdefinition.Scope `json:"source_conversation"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &captured))
		var integrationName, kind, ref string
		require.NoError(t, pool.QueryRow(ctx, `SELECT integration.name, target.scope_kind, target.scope_ref
			FROM integration_targets target JOIN integrations integration ON integration.id=target.integration_id
			WHERE target.project_id=$1 AND target.id=$2`, input.ProjectID, input.IntegrationTargetID).
			Scan(&integrationName, &kind, &ref))
		require.Equal(t, integrationName, captured.Integration)
		actualKind, actualRef, err := captured.Address.Conversation()
		require.NoError(t, err)
		require.Equal(t, kind, actualKind)
		require.Equal(t, ref, actualRef)
		texts, hidden = texts[:last], hidden[:last]
	}
	got := strings.Join(texts, "")
	require.Equal(t, want, got, "agent input text")
	require.True(t, slices.Equal(hidden, wantHidden), "agent input text block visibility = %v, want %v", hidden,
		wantHidden)
}

func assertAgentInputArtifactBlock(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	input executionstore.AgentInputRecord,
) uuid.UUID {
	t.Helper()
	var artifactID uuid.UUID
	var blocks int64
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT artifact_id, count(*) OVER ()::bigint
			FROM content_blocks block
			JOIN agent_inputs owner
			  ON owner.agent_id = block.agent_id
			 AND owner.id = block.owner_agent_input_id
			WHERE owner.project_id = $1
			  AND block.agent_id = $2
			  AND block.owner_agent_input_id = $3
			  AND block.block_kind = 'artifact'
		ORDER BY ordinal
	`, input.ProjectID, input.AgentID, input.ID).Scan(&artifactID, &blocks), "load agent input artifact block")
	require.Equal(t, int64(1), blocks, "agent input artifact blocks")
	return artifactID
}

func createSlackHTTPInstall(
	t *testing.T,
	ctx context.Context,
	project publicHTTPProject,
	profileID uuid.UUID,
	appID, workspaceID, botUserID, signingSecret string,
) integrationstore.IntegrationRecord {
	t.Helper()
	credentialPayload, err := slack.CredentialPayload(slack.AppCredentials{
		BotToken:      "xoxb-" + appID,
		ClientID:      "client-id-" + appID,
		ClientSecret:  "client-secret-" + appID,
		SigningSecret: signingSecret,
	})
	require.NoError(t, err, "build Slack credential payload")
	credentialSecret := createSlackHTTPInstallSecret(t, ctx, project, appID+"-credentials-"+uuid.NewString()[:8],
		credentialPayload)
	integration, err := project.Store.Integrations().CreateIntegration(ctx, integrationstore.SaveIntegrationInput{
		OrgID: project.OrgUUID, ProjectID: project.ProjectUUID,
		Name: "slack-" + uuid.NewString()[:8], IntegrationKind: integrationdefinition.SlackThread,
		Settings: integrationtest.ChatSettings(profileID),
	})
	require.NoError(t, err)
	credential, err := project.Store.Secrets().GetSecret(ctx, project.OrgUUID, credentialSecret)
	require.NoError(t, err)
	install, err := project.Store.Integrations().ConfigureIntegration(ctx, integrationstore.ConfigureIntegrationInput{
		OrgID:                 project.OrgUUID,
		ProjectID:             project.ProjectUUID,
		IntegrationID:         integration.ID,
		ExpectedSetupRevision: integration.SetupRevision,
		InstalledByUserID:     project.AdminUserUUID,
		Provider:              integrationdefinition.ProviderSlack,
		ProviderTenantID:      workspaceID,
		ProviderAccountRef:    appID,
		CredentialSecretID:    credentialSecret,
		CredentialVersionID:   credential.CurrentVersionID,
		OAuthFlowID:           uuid.Must(uuid.NewV7()),
		ProviderIdentity:      json.RawMessage(fmt.Sprintf(`{"bot_user_id":%q}`, botUserID)),
	})
	require.NoError(t, err)
	return install
}

func createSlackHTTPInstallSecret(
	t *testing.T,
	ctx context.Context,
	project publicHTTPProject,
	name string,
	payload secrets.Payload,
) uuid.UUID {
	t.Helper()
	secret, _, err := project.Store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          project.OrgUUID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: project.ProjectUUID,
		Name:           name,
		Material:       secrets.SlackAppCredentialsMaterialFromPayload(payload),
		Actor:          httpUserPrincipal(project.AdminUserUUID),
	})
	require.NoError(t, err, "create Slack install secret %q", name)
	return secret.ID
}

type slackActionPayloadInput struct {
	ChannelID, MessageTS, ThreadTS string
	Install                        integrationstore.IntegrationRecord
	AgentID                        uuid.UUID
	IntegrationTargetID            uuid.UUID
	InteractionID                  uuid.UUID
	UserID                         string
	OptionValue                    string
	ResponseURL                    string
}

func slackActionFormBody(t *testing.T, input slackActionPayloadInput) string {
	t.Helper()
	value := slack.PromptActionValue{
		Type:                slack.PromptType,
		InteractionID:       testPublicID(t, publicid.KindAgentInteraction, input.InteractionID),
		AgentID:             testPublicID(t, publicid.KindAgent, input.AgentID),
		IntegrationTargetID: testPublicID(t, publicid.KindIntegrationTarget, input.IntegrationTargetID),
	}
	valueJSON := string(mustHTTPJSON(value))
	actionID := slack.PromptAction
	payload := map[string]any{
		"type":       "block_actions",
		"api_app_id": input.Install.ProviderAccountRef,
		"team":       map[string]string{"id": input.Install.ProviderTenantID},
		"user": map[string]string{
			"id":      input.UserID,
			"team_id": input.Install.ProviderTenantID,
			"name":    "Action User",
		},
		"actions": []map[string]string{{"action_id": actionID, "value": valueJSON}},
	}
	if input.ChannelID != "" {
		payload["channel"] = map[string]string{"id": input.ChannelID}
		payload["message"] = map[string]string{"ts": input.MessageTS, "thread_ts": input.ThreadTS}
	}
	if input.ResponseURL != "" {
		payload["response_url"] = input.ResponseURL
	}
	if input.OptionValue != "" {
		payload["state"] = map[string]any{"values": map[string]any{
			"omnara_question_0": map[string]any{
				slack.PromptAnswerAction: map[string]any{
					"type":            "radio_buttons",
					"selected_option": map[string]string{"value": input.OptionValue},
				},
			},
		}}
	}
	return "payload=" + url.QueryEscape(string(mustHTTPJSON(payload)))
}

func slackCurrentEventKey(envelope slack.EventsEnvelope) string {
	key, _ := slack.InputIdempotencyKeyPair(envelope)
	return key
}

func createPermissionInteractionForAgent(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	project publicHTTPProject,
	agentID uuid.UUID,
	seed string,
) executionstore.AgentInteractionRecord {
	t.Helper()
	return createInteractionForAgent(t, ctx, store, project, agentID, seed, "permission")
}

func createInteractionForAgent(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	project publicHTTPProject,
	agentID uuid.UUID,
	seed string,
	kind string,
	additionalToolCalls ...model.ToolCall,
) executionstore.AgentInteractionRecord {
	t.Helper()
	claim, found, err := store.Execution().ClaimNextAgentWork(ctx, httpTestClaimInput())
	require.NoError(t, err, "claim prompt input")
	if !found || claim.Kind != executionstore.AgentWorkModel {
		t.Fatalf("claim prompt input found=%v executable=%v", found, claim.Kind == executionstore.AgentWorkModel)
	}
	admitted := claim.Model.AdmittedInputTurn
	runtime := claim.RuntimeLock
	snapshot, err := store.Execution().CaptureAgentConfigForEventWatermark(ctx, project.ProjectUUID, agentID,
		admitted.Events[0].Sequence)
	require.NoError(t, err, "capture prompt config")
	modelCall := claimNormalModelCallForHTTPTest(t, ctx, store, project.ProjectUUID, agentID, runtime,
		[]uuid.UUID{admitted.Inputs[0].ID}, snapshot.AgentConfig.ID, admitted.Events[0].Sequence)
	modelContext := modelCall.Context
	providerResponseID := "resp_" + seed
	toolName := "ask_question"
	toolInput := json.RawMessage(`{"questions":[{"prompt":"Ship?","options":[` +
		`{"label":"Yes"},{"label":"No"}]}]}`)
	interactionFormValue, err := interactionform.New("Question", nil, []interactionform.Question{{
		Prompt:  "Ship?",
		Options: []interactionform.Option{{Label: "Yes"}, {Label: "No"}},
	}})
	require.NoError(t, err, "build question interaction form")
	var permissionRequest toolpermission.Request
	if kind == "permission" {
		toolName = "run_command"
		toolInput = json.RawMessage(`{"command":"echo hi"}`)
		authorization, err := toolpermission.NewAuthorization(toolName, toolInput)
		require.NoError(t, err, "build permission authorization")
		mode, ok := toolpermission.FindMode(toolpermission.CommonModeDescriptors(), toolpermission.ModeAlwaysAsk)
		require.True(t, ok, "always_ask permission mode missing")
		permissionForm, err := toolpermission.NewAllowDenyForm("Permission requested for run_command", nil)
		require.NoError(t, err, "build permission interaction form")
		permissionRequest, err = toolpermission.NewRequest(mode,
			toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk), authorization, permissionForm)
		require.NoError(t, err, "build permission request")
	}
	primaryToolCall := model.ToolCall{ID: "call_" + seed, Name: toolName, Input: toolInput}
	responseToolCalls := append([]model.ToolCall{primaryToolCall}, additionalToolCalls...)
	providerIdentity := loadModelCallProviderIdentityForHTTPTest(t, ctx, store, project.ProjectUUID, modelCall.Context)
	providerResponse, err := model.NewResponseEnvelopeForStorage(
		providerIdentity.Slug,
		providerIdentity.APIFormat,
		providerIdentity.APIVariant,
		model.Response{
			ID:         providerResponseID,
			StopReason: model.StopReasonToolUse,
			Content:    modeltest.ResponsePartsForToolCalls(responseToolCalls),
		},
	)
	require.NoError(t, err, "build prompt provider response envelope")
	providerToolCalls := model.ToolCallsFromEnvelope(providerResponse)
	bindings := make([]executionstore.ToolCallBindingInput, 0, len(providerToolCalls))
	for _, call := range providerToolCalls {
		bindings = append(bindings, executionstore.ToolCallBindingInput{
			ProviderCallID: call.ID,
			Type:           toolcatalog.ToolTypeBuiltIn,
		})
	}
	_, calls, err := storagetest.RecordToolCallSourceAndCompleteContext(
		ctx, store.Execution(),
		executionstore.RecordToolCallSourceAndCompleteContextInput{
			ProjectID:          project.ProjectUUID,
			AgentID:            agentID,
			RuntimeLockID:      runtime.ID,
			ModelCallContextID: modelContext.ID,
			ProviderResponse:   providerResponse,
			ToolCallBindings:   bindings,
		},
	)
	require.NoError(t, err, "record prompt tool calls")
	require.Len(t, calls, len(responseToolCalls), "record prompt tool calls")
	callsByProviderID := make(map[string]executionstore.ToolCallRecord, len(calls))
	for _, call := range calls {
		callsByProviderID[call.ProviderCallID] = call
	}
	primaryRecord, ok := callsByProviderID[primaryToolCall.ID]
	require.True(t, ok, "primary tool call %s missing from accepted proposal batch", primaryToolCall.ID)
	if kind == "question" {
		_, err := store.Execution().MarkToolCallReady(ctx, executionstore.MarkToolCallReadyInput{
			ProjectID:     project.ProjectUUID,
			AgentID:       agentID,
			ID:            primaryRecord.ID,
			RuntimeLockID: runtime.ID,
		})
		require.NoError(t, err, "allow prompt tool call")
	}
	for _, call := range additionalToolCalls {
		record, ok := callsByProviderID[call.ID]
		require.True(t, ok, "additional tool call %s missing from accepted proposal batch", call.ID)
		_, err := store.Execution().MarkToolCallReady(ctx, executionstore.MarkToolCallReadyInput{
			ProjectID:     project.ProjectUUID,
			AgentID:       agentID,
			ID:            record.ID,
			RuntimeLockID: runtime.ID,
		})
		require.NoError(t, err, "allow additional tool call %s", call.ID)
		if call.Name == toolcatalog.ToolNameSetInteractionHandler {
			var selection struct {
				Handler string          `json:"handler"`
				Args    json.RawMessage `json:"args"`
			}
			require.NoError(t, json.Unmarshal(call.Input, &selection))
			_, err := store.Execution().ExecuteToolCall(ctx, executionstore.ExecuteToolCallInput{
				ProjectID: project.ProjectUUID, AgentID: agentID, ToolCallID: record.ID, RuntimeLockID: runtime.ID,
			}, func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
				return executionstore.SetInteractionHandlerForToolCall(executionstore.SelectInteractionHandlerInput{
					HandlerKey: selection.Handler, Args: selection.Args,
				}, func(executionstore.InteractionSelection) (executionstore.ToolCallCompletionInput, error) {
					return executionstore.ToolCallCompletionInput{
						Outcome:            executionstore.ToolResultOutcomeSucceeded,
						ResultContentParts: json.RawMessage(`[{"type":"text","text":"selected"}]`),
					}, nil
				}), nil
			})
			require.NoError(t, err, "select explicit handler destination before creating the interaction")
		}
	}
	if kind == "permission" {
		interaction, err := store.Execution().CreatePermissionInteraction(
			ctx,
			executionstore.CreatePermissionInteractionInput{
				ProjectID:     project.ProjectUUID,
				AgentID:       agentID,
				ToolCallID:    primaryRecord.ID,
				RuntimeLockID: runtime.ID,
				Request:       permissionRequest,
			},
		)
		require.NoError(t, err, "create permission interaction")
		return interaction
	}
	execution, err := store.Execution().ExecuteToolCall(
		ctx,
		executionstore.ExecuteToolCallInput{
			ProjectID:     project.ProjectUUID,
			AgentID:       agentID,
			ToolCallID:    primaryRecord.ID,
			RuntimeLockID: runtime.ID,
		},
		func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			return executionstore.CreateQuestionForToolCall(
				executionstore.CreateQuestionInteractionInput{Form: interactionFormValue},
			), nil
		},
	)
	require.NoError(t, err, "create question interaction")
	interaction, ok := execution.CommandResult.(executionstore.AgentInteractionRecord)
	require.True(t, ok, "question command returned %T", execution.CommandResult)
	require.Equal(t, executionstore.ToolCallDispositionWaiting, execution.Disposition,
		"question must commit into durable waiting")
	return interaction
}

func slackJourneyTarget(
	t *testing.T,
	pool *pgxpool.Pool,
	integrations *integrationstore.Store,
	ctx context.Context,
	projectID, integrationID uuid.UUID,
	ref string,
) (integrationstore.IntegrationTargetRecord, error) {
	t.Helper()
	rows, err := pool.Query(
		ctx,
		`SELECT id FROM integration_targets WHERE project_id=$1 AND integration_id=$2 AND scope_ref=$3 AND deleted_at IS NULL ORDER BY id`,
		projectID,
		integrationID,
		ref,
	)
	if err != nil {
		return integrationstore.IntegrationTargetRecord{}, err
	}
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return integrationstore.IntegrationTargetRecord{}, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return integrationstore.IntegrationTargetRecord{}, err
	}
	if len(ids) == 0 {
		return integrationstore.IntegrationTargetRecord{}, storeerr.ErrNotFound
	}
	require.Len(t, ids, 1, "fixture expected one live target for %s", ref)
	return integrations.GetIntegrationTarget(ctx, projectID, ids[0])
}

func slackJourneyWorker(
	project publicHTTPProject,
	config slack.OAuthConfig,
) *integrationruntime.IntegrationInboxWorker {
	router := integrationruntime.NewIntegrationRouter(project.Store.Execution(), project.Store.Integrations())
	provider := integrationruntime.NewSlackIntegrationInboxProvider(config, project.Store.Secrets(),
		project.Store.Integrations(), project.Store.Execution())
	providers := map[integrationdefinition.Provider]integrationruntime.IntegrationInboxProvider{
		integrationdefinition.ProviderSlack: provider,
	}
	chatLauncher := integrationruntime.NewChatIntegrationLauncher(project.Store.Integrations(),
		project.Store.Execution(), providers)
	launchers := integrationruntime.NewIntegrationLaunchWorkflow(
		router,
		map[integrationdefinition.Kind]integrationruntime.IntegrationLauncher{
			integrationdefinition.SlackThread: chatLauncher.Decide,
		},
		providers,
	)
	consumer := integrationruntime.NewIntegrationInboxConsumer(router, project.Store.Integrations(),
		project.Store.Artifacts(), providers,
		integrationruntime.InteractionPresenter{Store: project.Store, HTTPClient: config.HTTPClient}, launchers)
	return integrationruntime.NewIntegrationInboxWorker(project.Store.Integrations(), consumer,
		integrationruntime.IntegrationInboxWorkerOptions{})
}

func drainSlackJourney(t *testing.T, ctx context.Context, project publicHTTPProject, config slack.OAuthConfig) {
	t.Helper()
	worker := slackJourneyWorker(project, config)
	for range 100 {
		worked, err := worker.RunOnce(ctx)
		require.NoError(t, err, "drain captured Slack receipt")
		if !worked {
			return
		}
	}
	t.Fatal("Slack inbox did not drain its bounded test workload")
}

func TestSlackSharedWebhookPersistsEachIntegrationAndRetriesPartialFailure(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"receipt", "unwrap"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			pool := openIntegrationDB(t, ctx)
			provider := newSlackEventsTestServer(t)
			t.Cleanup(provider.Close)
			f := newSlackEventsIntegrationFixture(t, ctx, pool, provider, "slack-integration-fanout")
			second := integrationHTTPSecondProject(t, f.Handler, f.Project)
			profile := createSlackReadyHTTPProfile(t, f.Handler, second, "second-profile", second.AdminToken)
			profileID := mustPublicHTTPID(t, publicid.KindAgentProfile, testutil.RequireType[string](t, profile["id"]))
			other := createSlackHTTPInstall(t, ctx, second, profileID, "A123", "T123", "U_BOT", "signing-secret")
			bad := createSlackHTTPInstall(t, ctx, second, profileID, "A123", "T123", "U_BOT", "different-signing-secret")
			body := `{"type":"event_callback","team_id":"T123","api_app_id":"A123","event_id":"Ev-fanout",
"authorizations":[{"team_id":"T123","user_id":"U_BOT","is_bot":true}],
"event":{"type":"app_mention","user":"U123","text":"<@U_BOT> help","channel":"C123","ts":"111.222","team":"T123"}}`
			var restore func()
			if failure == "receipt" {
				_, err := pool.Exec(ctx, fmt.Sprintf(
					`ALTER TABLE integration_inbox ADD CONSTRAINT test_integration_receipt_failure CHECK (integration_id <> '%s')`, other.ID))
				require.NoError(t, err)
				restore = func() {
					_, err := pool.Exec(ctx, `ALTER TABLE integration_inbox DROP CONSTRAINT test_integration_receipt_failure`)
					require.NoError(t, err)
				}
			} else {
				var version uuid.UUID
				var wrapped []byte
				require.NoError(t, pool.QueryRow(ctx, `SELECT version.id, version.encrypted_dek FROM secret_versions version
			JOIN secrets secret ON secret.current_version_id=version.id WHERE secret.id=$1`, other.CredentialSecretID).
					Scan(&version, &wrapped))
				require.NotEmpty(t, wrapped)
				corrupt := append([]byte(nil), wrapped...)
				corrupt[0] ^= 1
				_, err := pool.Exec(ctx, `UPDATE secret_versions SET encrypted_dek=$2 WHERE id=$1`, version, corrupt)
				require.NoError(t, err)
				restore = func() {
					_, err := pool.Exec(ctx, `UPDATE secret_versions SET encrypted_dek=$2 WHERE id=$1`, version, wrapped)
					require.NoError(t, err)
				}
			}
			requestJSONWithHeaders(t, f.Handler, http.MethodPost, slackEventsPath, body, "", http.StatusServiceUnavailable,
				unitSlackSignedHeaders(body, "signing-secret"))
			var count int
			require.NoError(t, pool.QueryRow(ctx,
				`SELECT count(*) FROM integration_inbox WHERE integration_id=$1`, f.Install.ID).Scan(&count))
			require.Equal(t, 1, count, "a failing sibling must not suppress healthy integration admission")
			restore()
			for range 2 {
				requestJSONWithHeaders(t, f.Handler, http.MethodPost, slackEventsPath, body, "", http.StatusOK,
					unitSlackSignedHeaders(body, "signing-secret"))
			}
			for _, integration := range []integrationstore.IntegrationRecord{f.Install, other} {
				var payload []byte
				require.NoError(t, pool.QueryRow(ctx,
					`SELECT count(*) FROM integration_inbox WHERE project_id=$1 AND integration_id=$2`, integration.ProjectID, integration.ID).Scan(&count))
				require.Equal(t, 1, count, "redelivery deduplicates independently for each integration")
				require.NoError(t, pool.QueryRow(ctx,
					`SELECT payload FROM integration_inbox WHERE integration_id=$1`, integration.ID).Scan(&payload))
				require.Equal(t, body, string(payload))
			}
			require.NoError(
				t,
				pool.QueryRow(ctx, `SELECT count(*) FROM integration_inbox WHERE integration_id=$1`, bad.ID).Scan(&count),
			)
			require.Zero(t, count, "a saved integration cannot borrow its sibling's signing secret")
		})
	}
}
