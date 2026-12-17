//go:build integration

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/stretchr/testify/require"
)

func postDaemonSleepForTest(t *testing.T, url, token string) (int, map[string]any) {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, url, nil)
	require.NoError(t, err, "build sleep request")
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err, "post sleep")
	defer func() { _ = response.Body.Close() }()
	body := map[string]any{}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&body), "decode sleep response")
	return response.StatusCode, body
}

func TestDaemonSleepRouteJourney(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(integrationKeyWrapper()))
	server := mustNewServer(t, store)
	handler := newIntegrationHTTPHandler(server.Handler(), pool, store)
	httpServer := httptest.NewServer(handler)
	t.Cleanup(httpServer.Close)
	project := bootstrapPublicHTTPProject(t, handler, "daemon-sleep-route")
	now := time.Date(2026, 6, 2, 10, 0, 0, 0, time.UTC)
	fixture := createDaemonProcessFixture(t, ctx, pool, store, project, now, "daemon-sleep-route", "run_command")
	sleepURL := httpServer.URL + "/api/v1/daemon/runtimes/" + fixture.RuntimeID + "/sleep"

	status, body := postDaemonSleepForTest(t, sleepURL, fixture.Token)
	if status != http.StatusConflict || body["code"] != "pending_work" {
		t.Fatalf("sleep with queued process = %d %+v, want 409 pending_work", status, body)
	}

	if _, accepted, err := acceptDaemonProcessOfferForTest(ctx, store, fixture.authority(),
		fixture.ProcessUUID); err != nil || !accepted {
		t.Fatalf("accept process offer = %v/%v", accepted, err)
	}
	var sourceAt time.Time
	require.NoError(t, pool.QueryRow(ctx, `SELECT statement_timestamp()`).Scan(&sourceAt),
		"read database time after accepting process")
	exitCode := 0
	applyDaemonReportForTest(t, ctx, store, project, fixture, daemonReportedEvent{
		Type:      "process_finished",
		ProcessID: fixture.ProcessID,
		State:     "exited",
		ExitCode:  &exitCode,
		StartedAt: sourceAt,
		EndedAt:   sourceAt,
	})

	status, body = postDaemonSleepForTest(t, sleepURL, fixture.Token)
	if status != http.StatusConflict || body["code"] != "not_wake_capable" {
		t.Fatalf("sleep without sandbox url = %d %+v, want 409 not_wake_capable", status, body)
	}

	_, err := pool.Exec(ctx,
		`UPDATE machines SET sandbox_url = 'https://sleep-route.test/' WHERE org_id = $1 AND id = $2`, project.OrgUUID,
		fixture.MachineUUID)
	require.NoError(t, err, "set machine sandbox url")

	status, body = postDaemonSleepForTest(t, sleepURL, fixture.Token)
	if status != http.StatusOK || body["state"] != "ended" || body["state_reason_code"] != "machine_asleep" {
		t.Fatalf("sleep = %d %+v, want 200 ended/machine_asleep", status, body)
	}

	status, _ = postDaemonSleepForTest(t, sleepURL, fixture.Token)
	require.Equal(t, http.StatusGone, status, "sleep on ended runtime")
}
