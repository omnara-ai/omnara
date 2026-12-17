//go:build integration

package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/bearertoken"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestMachineFailureRoute(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	store := newIntegrationStore(pool)
	handler := newIntegrationHTTPHandler(mustNewServer(t, store).Handler(), pool, store)
	project := bootstrapPublicHTTPProject(t, handler, "machine-failure-report")
	now := time.Now().UTC()

	var machinePoolID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO machine_pools(
			org_id, name, management_kind, provider, default_machine_memory_mb,
			provider_auth_env_var, max_total_machines, max_total_memory_mb,
			max_machine_memory_mb, created_at, updated_at
		)
		VALUES ($1, 'machine-failure-report', 'cluster', 'test', 1024,
			'TEST_PROVIDER_TOKEN', 1, 1024, 1024, $2, $2)
		RETURNING id
	`, project.OrgUUID, now).Scan(&machinePoolID), "insert machine pool fixture")
	var machineID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO machines(
			org_id, machine_pool_id, source_kind, display_name, provider, lifecycle_state,
			lifecycle_changed_at, memory_mb, cwd, env, secret_env, provider_options, metadata,
			next_reconcile_after, provision_attempts, created_at, updated_at
		)
		VALUES ($1, $2, 'pool', 'failure report machine', 'test', 'provisioning',
			$3, 1024, '', '{}'::jsonb, '{}'::jsonb, '{}'::jsonb, '{}'::jsonb,
			$3, 1, $3, $3)
		RETURNING id
	`, project.OrgUUID, machinePoolID, now).Scan(&machineID), "insert provisioning machine fixture")
	provisioning, err := store.Execution().BeginPoolMachineProviderProvisioning(
		ctx,
		executionstore.BeginPoolMachineProviderProvisioningInput{
			OrgID:            project.OrgUUID,
			MachineID:        machineID,
			ProvisionAttempt: 1,
			TokenName:        "failure reporter",
		},
	)
	require.NoError(t, err, "begin provider provisioning")
	path := "/api/v1/daemon/failures"
	requestFailure := func(
		stage string,
		exitStatus, captureStatus int,
		output string,
		headers map[string]string,
		wantStatus int,
	) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost,
			fmt.Sprintf("%s?stage=%s&exit_status=%d&capture_status=%d", path, stage, exitStatus, captureStatus),
			strings.NewReader(output))
		req.Header.Set("Content-Type", "text/plain")
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, wantStatus, rec.Code, "failure request status body=%s", rec.Body.String())
	}
	firstOutput := "zfirst\x00\xff" + strings.Repeat("x",
		executionstore.MaxMachineFailureReportOutputBytes-len("first\x00\xff"))
	requestFailure("startup_script", 7, 0, firstOutput, authHeaders(provisioning.DaemonToken.Token), http.StatusNoContent)
	var firstFailure []byte
	require.NoError(t, pool.QueryRow(ctx, `SELECT failure_report FROM machines WHERE org_id = $1 AND id = $2`,
		project.OrgUUID, machineID).Scan(&firstFailure), "load failure report")
	var stored struct {
		Stage           string    `json:"stage"`
		ExitStatus      int       `json:"exit_status"`
		OutputTail      string    `json:"output_tail"`
		OutputTruncated bool      `json:"output_truncated"`
		ReportedAt      time.Time `json:"reported_at"`
	}
	require.NoError(t, json.Unmarshal(firstFailure, &stored), "decode failure report")
	if stored.Stage != "startup_script" || stored.ExitStatus != 7 ||
		len(stored.OutputTail) != executionstore.MaxMachineFailureReportOutputBytes ||
		!strings.HasPrefix(stored.OutputTail, "first??") || strings.ContainsRune(stored.OutputTail, '\x00') ||
		!stored.OutputTruncated || stored.ReportedAt.IsZero() {
		t.Fatalf("stored failure report = %+v", stored)
	}

	tokenHeaders := func(bearer, machineToken string) map[string]string {
		headers := map[string]string{}
		if bearer != "" {
			headers["Authorization"] = "Bearer " + bearer
		}
		if machineToken != "" {
			headers[daemonprotocol.MachineTokenHeader] = machineToken
		}
		return headers
	}
	requestFailure("daemon_install", 9, 0, "",
		tokenHeaders(daemonprotocol.ProviderInjectedMachineToken, provisioning.DaemonToken.Token), http.StatusNoContent)
	var replayedFailure []byte
	require.NoError(t, pool.QueryRow(ctx, `SELECT failure_report FROM machines WHERE org_id = $1 AND id = $2`,
		project.OrgUUID, machineID).Scan(&replayedFailure), "load replayed failure report")
	require.NoError(t, json.Unmarshal(replayedFailure, &stored), "decode replayed failure report")
	if stored.Stage != "daemon_install" || stored.ExitStatus != 9 || stored.OutputTail != "" ||
		stored.OutputTruncated {
		t.Fatalf("stored replayed failure report = %+v", stored)
	}

	requestFailure("startup_script", 7, 0, strings.Repeat("x", executionstore.MaxMachineFailureReportOutputBytes+2),
		authHeaders(provisioning.DaemonToken.Token), http.StatusBadRequest)
	requestFailure("bogus", 7, 0, "tail", authHeaders(provisioning.DaemonToken.Token), http.StatusBadRequest)
	requestFailure("startup_script", 7, 0, "tail", authHeaders("invalid-machine-token"), http.StatusUnauthorized)
	marker := daemonprotocol.ProviderInjectedMachineToken
	machineToken := provisioning.DaemonToken.Token
	requestFailure("bogus", 7, 0, "tail", tokenHeaders(marker, machineToken), http.StatusBadRequest)
	requestFailure("bogus", 7, 0, "tail", tokenHeaders(marker, ""), http.StatusUnauthorized)
	requestFailure("bogus", 7, 0, "tail", tokenHeaders(marker, "invalid-machine-token"), http.StatusUnauthorized)
	requestFailure("daemon_install", 9, 0, "", tokenHeaders(project.AdminToken, machineToken), http.StatusForbidden)
	unknownPAT, err := bearertoken.Generate(bearertoken.KindPersonalAccess)
	require.NoError(t, err)
	requestFailure("daemon_install", 9, 0, "", tokenHeaders(unknownPAT, machineToken), http.StatusUnauthorized)
	requestFailure("daemon_install", 9, 0, "", tokenHeaders("", machineToken), http.StatusUnauthorized)

	_, err = store.Execution().RecordPoolMachineProvisioningResource(
		ctx,
		executionstore.RecordPoolMachineProvisioningResourceInput{
			OrgID:              project.OrgUUID,
			MachineID:          machineID,
			ProviderResourceID: "bootstrap-failure-resource",
			ProvisionAttempt:   1,
		},
	)
	require.NoError(t, err, "record provider resource")
	require.NoError(t, store.Execution().CompletePoolMachineProvisioning(ctx, project.OrgUUID, machineID,
		"bootstrap-failure-resource", "", 1), "complete provisioning")
	var activeFailure []byte
	require.NoError(t, pool.QueryRow(ctx, `SELECT failure_report FROM machines WHERE org_id = $1 AND id = $2`,
		project.OrgUUID, machineID).Scan(&activeFailure), "load active machine failure report")
	require.Equal(t, string(replayedFailure), string(activeFailure),
		"provisioning completion changed failure report: before=%s after=%s", replayedFailure, activeFailure)

	byoMachine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          project.OrgUUID,
		DisplayName:    "BYO failure report machine",
		IdempotencyKey: "byo-failure-report-machine",
	})
	require.NoError(t, err, "create BYO machine")
	byoTokenRecord, err := store.Execution().CreateBYOMachineDaemonToken(
		ctx,
		executionstore.CreateBYOMachineDaemonTokenInput{
			OrgID:     project.OrgUUID,
			MachineID: byoMachine.ID,
			Name:      "failure reporter",
		},
	)
	require.NoError(t, err, "create BYO machine token")
	byoToken := byoTokenRecord.Token
	requestFailure("daemon_install", 11, 0, "BYO install failed", authHeaders(byoToken), http.StatusNoContent)
	var byoFailure []byte
	require.NoError(t, pool.QueryRow(ctx, `SELECT failure_report FROM machines WHERE org_id = $1 AND id = $2`,
		project.OrgUUID, byoMachine.ID).Scan(&byoFailure), "load BYO machine failure report")
	require.NoError(t, json.Unmarshal(byoFailure, &stored), "decode BYO machine failure report")
	if stored.Stage != "daemon_install" || stored.ExitStatus != 11 ||
		stored.OutputTail != "BYO install failed" || stored.OutputTruncated || stored.ReportedAt.IsZero() {
		t.Fatalf("stored BYO machine failure report = %+v", stored)
	}

	requestRawFailure := func(query, output, token string, wantStatus int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path+"?"+query, strings.NewReader(output))
		req.Header.Set("Content-Type", "text/plain")
		for key, value := range authHeaders(token) {
			req.Header.Set(key, value)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, wantStatus, rec.Code, "failure request status body=%s", rec.Body.String())
	}
	requestRawFailure("stage=daemon_update&daemon_version=1.2.3&target_version=1.3.0", "staging: checksum mismatch",
		byoToken, http.StatusNoContent)
	var updateFailure []byte
	require.NoError(t, pool.QueryRow(ctx, `SELECT failure_report FROM machines WHERE org_id = $1 AND id = $2`,
		project.OrgUUID, byoMachine.ID).Scan(&updateFailure), "load daemon update failure report")
	var updateStored map[string]any
	require.NoError(t, json.Unmarshal(updateFailure, &updateStored), "decode daemon update failure report")
	if updateStored["stage"] != "daemon_update" ||
		updateStored["daemon_version"] != "1.2.3" ||
		updateStored["target_version"] != "1.3.0" ||
		updateStored["output_tail"] != "staging: checksum mismatch" {
		t.Fatalf("stored daemon update failure report = %+v", updateStored)
	}
	_, present := updateStored["exit_status"]
	require.False(t, present, "daemon update failure report has exit_status: %+v", updateStored)
	requestRawFailure("stage=daemon_update&daemon_version=1.2.3&exit_status=7", "detail", byoToken,
		http.StatusBadRequest)
	requestRawFailure("stage=daemon_update", "detail", byoToken, http.StatusBadRequest)
	requestRawFailure("stage=daemon_update&daemon_version=bogus", "detail", byoToken, http.StatusBadRequest)
	requestRawFailure("stage=startup_script&capture_status=0", "detail", byoToken, http.StatusBadRequest)

	_, err = store.Execution().RegisterDaemonRuntimeWithReconciliation(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            project.OrgUUID,
		MachineID:        byoMachine.ID,
		DaemonTokenID:    byoTokenRecord.Record.ID,
		DaemonInstanceID: httpTestID("machine-failure-still-failing"),
		DaemonVersion:    "1.2.3",
		LeaseTimeout:     time.Hour,
	})
	require.NoError(t, err, "register same-version daemon runtime")
	var keptFailure []byte
	require.NoError(t, pool.QueryRow(ctx, `SELECT failure_report FROM machines WHERE org_id = $1 AND id = $2`,
		project.OrgUUID, byoMachine.ID).Scan(&keptFailure), "load kept daemon update failure report")
	require.Equal(t, string(updateFailure), string(keptFailure),
		"same-version registration changed failure report: before=%s after=%s", updateFailure, keptFailure)
	updated, err := store.Execution().RegisterDaemonRuntimeWithReconciliation(
		ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            project.OrgUUID,
			MachineID:        byoMachine.ID,
			DaemonTokenID:    byoTokenRecord.Record.ID,
			DaemonInstanceID: httpTestID("machine-failure-updated"),
			DaemonVersion:    "1.3.0",
			LeaseTimeout:     time.Hour,
		},
	)
	require.NoError(t, err, "register updated daemon runtime")
	var clearedFailure []byte
	require.NoError(t, pool.QueryRow(ctx, `SELECT failure_report FROM machines WHERE org_id = $1 AND id = $2`,
		project.OrgUUID, byoMachine.ID).Scan(&clearedFailure), "load cleared daemon update failure report")
	require.Nil(t, clearedFailure, "updated-version registration kept failure report")
	requestRawFailure("stage=daemon_uninstalled", "", byoToken, http.StatusForbidden)
	requestRawFailure("stage=daemon_uninstalled", "detail", byoToken, http.StatusBadRequest)
	requestRawFailure("stage=daemon_uninstalled&capture_status=1", "", byoToken, http.StatusBadRequest)
	readFailure := func() []byte {
		t.Helper()
		var report []byte
		require.NoError(t, pool.QueryRow(ctx, `SELECT failure_report FROM machines WHERE org_id = $1 AND id = $2`,
			project.OrgUUID, byoMachine.ID).Scan(&report))
		return report
	}
	requestRawFailure("stage=daemon_runtime&capture_status=1", "fatal daemon output\nsignal: killed", byoToken,
		http.StatusNoContent)
	runtimeFailure := readFailure()
	var storedRuntimeFailure struct {
		Stage         string    `json:"stage"`
		OutputTail    string    `json:"output_tail"`
		Truncated     bool      `json:"output_truncated"`
		ReportedAt    time.Time `json:"reported_at"`
		DaemonVersion *string   `json:"daemon_version"`
	}
	require.NoError(t, json.Unmarshal(runtimeFailure, &storedRuntimeFailure))
	require.Equal(t, "daemon_runtime", storedRuntimeFailure.Stage)
	require.Equal(t, "fatal daemon output\nsignal: killed", storedRuntimeFailure.OutputTail)
	require.True(t, storedRuntimeFailure.Truncated)
	require.False(t, storedRuntimeFailure.ReportedAt.IsZero())
	require.Nil(t, storedRuntimeFailure.DaemonVersion)
	for _, invalidQuery := range []string{"exit_status=7", "daemon_version=1.3.0", "target_version=1.4.0"} {
		requestRawFailure("stage=daemon_runtime&"+invalidQuery, "invalid", byoToken, http.StatusBadRequest)
		require.JSONEq(t, string(runtimeFailure), string(readFailure()))
	}
	_, err = store.Execution().RegisterDaemonRuntimeWithReconciliation(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            project.OrgUUID,
		MachineID:        byoMachine.ID,
		DaemonTokenID:    byoTokenRecord.Record.ID,
		DaemonInstanceID: httpTestID("machine-runtime-failure-restarted"),
		DaemonVersion:    "1.4.0",
		LeaseTimeout:     time.Hour,
	})
	require.NoError(t, err)
	require.JSONEq(t, string(runtimeFailure), string(readFailure()))
	for _, report := range []struct {
		stage  string
		detail string
	}{{stage: "daemon_uninstall", detail: "remove service: permission denied"}, {stage: "daemon_uninstalled"}} {
		requestRawFailure("stage="+report.stage, report.detail, byoToken, http.StatusNoContent)
		var stored struct {
			Stage      string `json:"stage"`
			OutputTail string `json:"output_tail"`
		}
		require.NoError(t, json.Unmarshal(readFailure(), &stored))
		require.Equal(t, report.stage, stored.Stage, "stored daemon uninstall report = %+v", stored)
		require.Equal(t, report.detail, stored.OutputTail, "stored daemon uninstall report = %+v", stored)
		updated, err = store.Execution().RegisterDaemonRuntimeWithReconciliation(
			ctx,
			executionstore.RegisterDaemonRuntimeInput{
				OrgID:            project.OrgUUID,
				MachineID:        byoMachine.ID,
				DaemonTokenID:    byoTokenRecord.Record.ID,
				DaemonInstanceID: httpTestID("machine-" + report.stage + "-cleared"),
				DaemonVersion:    "1.3.0",
				LeaseTimeout:     time.Hour,
			},
		)
		require.NoError(t, err)
		require.Nil(t, readFailure(), "runtime registration kept daemon uninstall report")
		if report.stage == "daemon_uninstall" {
			_, err := store.Execution().EndDaemonRuntime(ctx, executionstore.DaemonRuntimeAuthority{
				OrgID:           project.OrgUUID,
				MachineID:       byoMachine.ID,
				DaemonRuntimeID: updated.Runtime.ID,
				DaemonTokenID:   byoTokenRecord.Record.ID,
			})
			require.NoError(t, err)
		}
	}

	machineRead, err := store.Execution().GetMachine(ctx, project.OrgUUID, byoMachine.ID)
	require.NoError(t, err, "get online machine")
	require.Equal(t, executionstore.MachineConnectionStateOnline, machineRead.ConnectionState, "machine connection")
	require.Empty(t, machineRead.ConnectionStateReason, "machine connection")
	_, err = pool.Exec(
		ctx,
		`UPDATE daemon_runtimes
		 SET state = 'ended', ended_at = statement_timestamp(),
		     state_reason_code = 'daemon_lease_expired'
		 WHERE org_id = $1 AND id = $2`,
		project.OrgUUID,
		updated.Runtime.ID,
	)
	require.NoError(t, err, "expire daemon runtime lease")
	machineRead, err = store.Execution().GetMachine(ctx, project.OrgUUID, byoMachine.ID)
	require.NoError(t, err, "get offline machine")
	require.Equal(t, executionstore.MachineConnectionStateOffline, machineRead.ConnectionState, "machine connection")
	require.Equal(t, "daemon_lease_expired", machineRead.ConnectionStateReason, "machine connection")
	replayed, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          project.OrgUUID,
		DisplayName:    "BYO failure report machine",
		IdempotencyKey: "byo-failure-report-machine",
	})
	require.NoError(t, err, "replay create BYO machine")
	require.False(t, replayed.Created, "replay created new machine")
	require.Equal(t, byoMachine.ID, replayed.ID, "replay created new machine")
	require.Equal(t, executionstore.MachineConnectionStateOffline, replayed.ConnectionState, "replayed machine connection")
	require.Equal(t, "daemon_lease_expired", replayed.ConnectionStateReason, "replayed machine connection")
}
