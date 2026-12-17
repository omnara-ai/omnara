//go:build integration

package executionstore_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/processresult"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

type countingSecretKeyWrapper struct {
	secrets.KeyWrapper
	unwrapCalls int
}

func (w *countingSecretKeyWrapper) UnwrapDataKey(
	ctx context.Context,
	wrapped secrets.WrappedDataKey,
	associatedData []byte,
) ([]byte, error) {
	w.unwrapCalls++
	return w.KeyWrapper.UnwrapDataKey(ctx, wrapped, associatedData)
}

func TestDaemonTerminalReportAllowsRegisteredOfflineRuntimeAndReplay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "report_registered_offline_runtime")

	process, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		ToolCallID: createToolCallForProcessTest(t, ctx, fixture, "report_registered_offline_runtime_start",
			"run_command"),
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("echo hi", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start process")
	fixture.mustAcceptProcess(t, ctx, uuid.Nil)
	expireDaemonRuntimeForTest(t, ctx, fixture)
	exitCode := 0
	input := executionstore.CompleteDaemonProcessInput{
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              process.ID,
		Authority:       fixture.authority(),
		State:           executionstore.ProcessStateExited,
		ExitCode:        &exitCode,
		Result:          json.RawMessage(`{}`),
		SourceStartedAt: fixture.Now.Add(time.Second),
		SourceEndedAt:   fixture.Now.Add(2 * time.Second),
	}
	_, err = fixture.Store.Execution().CompleteDaemonProcess(ctx, input)
	require.NoError(t, err, "complete daemon process from registered offline runtime")
	_, err = fixture.Store.Execution().HeartbeatDaemonRuntime(ctx, executionstore.DaemonRuntimeLeaseInput{
		Authority:        fixture.authority(),
		DaemonInstanceID: fixture.DaemonID,
		LeaseTimeout:     time.Hour,
	})
	require.NoError(t, err, "restore runtime freshness")
	_, err = fixture.Store.Execution().CompleteDaemonProcess(ctx, input)
	require.NoError(t, err, "complete daemon process after restoring runtime freshness")
	expireDaemonRuntimeForTest(t, ctx, fixture)
	replay, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, input)
	require.NoError(t, err, "duplicate terminal report should replay even after runtime is stale")
	require.Equal(t, process.ID, replay.Process.ID, "replayed process = %+v", replay)
	require.Equal(t, executionstore.ProcessStateExited, replay.Process.State, "replayed process = %+v", replay)
}

func TestDaemonProcessStartedReportAllowsRegisteredOfflineRuntime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "started_registered_offline_runtime")

	process, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		ToolCallID: createToolCallForProcessTest(t, ctx, fixture, "started_registered_offline_runtime_start",
			"run_command"),
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("sleep 1", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start process")
	fixture.mustAcceptProcess(t, ctx, uuid.Nil)
	expireDaemonRuntimeForTest(t, ctx, fixture)
	fixture.mustMarkProcessStarted(t, ctx, process.ID, fixture.Now.Add(2*time.Second))
}

func TestAcceptDaemonProcessRechecksLeaseAfterProcessLockWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "accept_process_post_lock_lease")
	process, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    createToolCallForProcessTest(t, ctx, fixture, "accept_process_post_lock_lease", "run_command"),
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("sleep 1", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
	})
	require.NoError(t, err, "start process")

	blockingTx, err := fixture.Store.pool.Begin(ctx)
	require.NoError(t, err, "begin process accept blocker")
	defer func() { _ = blockingTx.Rollback(ctx) }()
	var blockingPID int32
	require.NoError(t, blockingTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockingPID),
		"get process accept blocker backend")
	_, err = blockingTx.Exec(ctx, `
SELECT id
FROM processes
WHERE org_id = $1 AND machine_id = $2 AND id = $3
FOR UPDATE
`, fixture.OrgID, fixture.MachineID, process.ID)
	require.NoError(t, err, "lock process before daemon accept")
	_, err = fixture.Store.pool.Exec(ctx, `
UPDATE daemon_runtimes
SET last_seen_at = statement_timestamp(),
    lease_expires_at = statement_timestamp() + interval '250 milliseconds',
    updated_at = statement_timestamp()
WHERE org_id = $1 AND machine_id = $2 AND id = $3
`, fixture.OrgID, fixture.MachineID, fixture.RuntimeID)
	require.NoError(t, err, "shorten daemon runtime lease")

	type acceptResult struct {
		found bool
		err   error
	}
	done := make(chan acceptResult, 1)
	go func() {
		_, found, acceptErr := fixture.Store.Execution().AcceptDaemonProcess(context.Background(),
			executionstore.AcceptDaemonProcessInput{Authority: fixture.authority(), ProcessID: process.ID})
		done <- acceptResult{found: found, err: acceptErr}
	}()
	integrationdb.WaitForLockWaitBlockedBy(t, ctx, fixture.Store.pool, "-- name: LockDaemonProcessForAccept",
		blockingPID)
	_, err = blockingTx.Exec(ctx, `SELECT pg_sleep(0.3)`)
	require.NoError(t, err, "wait for daemon runtime lease expiry")
	require.NoError(t, blockingTx.Commit(ctx), "release process accept blocker")
	result := <-done
	require.NoError(t, result.err, "accept daemon process after lease expiry")
	require.False(t, result.found,
		"daemon process was accepted after its runtime lease expired during the process lock wait")
	current, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process after rejected accept")
	if current.ExecutionGrantedAt != nil || current.State != process.State {
		t.Fatalf("process after rejected accept = %+v, want unchanged ungranted process", current)
	}
}

func TestSupersededDaemonRuntimeCannotReportGrantedProcessAtStorageBoundary(
	t *testing.T,
) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "superseded_runtime_report")

	process, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    createToolCallForProcessTest(t, ctx, fixture, "superseded_runtime_report_start", "run_command"),
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("sleep 1", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start process")
	grant, found, err := acceptDaemonProcessForTest(ctx, fixture.Store, fixture.OrgID, fixture.MachineID,
		fixture.RuntimeID, process.ID)

	require.NoError(t, err, "accept process")
	if !found || grant.Process.ExecutionGrantedAt == nil {
		t.Fatalf("accepted process = found %t %+v, want durable execution grant", found, grant)
	}
	replacement, err := fixture.Store.Execution().RegisterDaemonRuntimeWithReconciliation(
		ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            fixture.OrgID,
			MachineID:        fixture.MachineID,
			DaemonTokenID:    fixture.TokenID,
			DaemonInstanceID: testID(t.Name() + "-replacement"),
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     time.Hour,
			ProcessClaims: []executionstore.ProcessReconciliationClaim{
				liveProcessReconciliationClaimForTest(process.ID),
			},
		},
	)
	require.NoError(t, err, "register replacement runtime")
	_, err = fixture.Store.Execution().MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              process.ID,
		Authority:       fixture.authority(),
		SourceStartedAt: fixture.Now.Add(3 * time.Second),
	})
	require.ErrorIs(t, err, storeerr.ErrDaemonRuntimeUnregistered, "started report from superseded runtime error")
	_, err = fixture.Store.Execution().MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		Authority:       fixture.authorityForRuntime(replacement.Runtime.ID),
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              process.ID,
		SourceStartedAt: fixture.Now.Add(3 * time.Second),
	})
	require.NoError(t, err, "started report from current runtime")
	exitCode := 0
	_, err = fixture.Store.Execution().CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ID:            process.ID,
		Authority:     fixture.authority(),
		State:         executionstore.ProcessStateExited,
		ExitCode:      &exitCode,
		SourceEndedAt: fixture.Now.Add(4 * time.Second),
	})
	require.ErrorIs(t, err, storeerr.ErrDaemonRuntimeUnregistered, "terminal report from superseded runtime error")
	updated, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process after rejected reports")
	if updated.State != executionstore.ProcessStateRunning ||
		updated.ExecutionGrantedAt == nil ||
		!updated.ExecutionGrantedAt.Equal(*grant.Process.ExecutionGrantedAt) {
		t.Fatalf("process after rejected reports = %+v, want unchanged granted running process", updated)
	}
	expireDaemonRuntimeLeaseForTest(t, ctx, fixture.Store, fixture.OrgID, fixture.MachineID, replacement.Runtime.ID)
	ended, err := fixture.Store.Execution().EndExpiredDaemonRuntimes(ctx, 10)
	require.NoError(t, err, "end expired replacement runtime")
	require.Len(t, ended, 1, "ended replacement runtimes")
	require.Equal(t, replacement.Runtime.ID, ended[0].ID, "ended replacement runtimes")
	_, err = fixture.Store.Execution().CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
		Authority:     fixture.authority(),
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ID:            process.ID,
		State:         executionstore.ProcessStateExited,
		ExitCode:      &exitCode,
		SourceEndedAt: fixture.Now.Add(4 * time.Second),
	})
	require.ErrorIs(t, err, storeerr.ErrDaemonRuntimeUnregistered, "superseded runtime after replacement expiry error")
	_, err = fixture.Store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            fixture.OrgID,
		MachineID:        fixture.MachineID,
		DaemonTokenID:    fixture.TokenID,
		DaemonInstanceID: fixture.DaemonID,
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     time.Hour,
	})
	require.ErrorIs(t, err, storeerr.ErrDaemonInstanceSuperseded, "superseded daemon instance registration error")
	_, err = fixture.Store.Execution().CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
		Authority:     fixture.authorityForRuntime(replacement.Runtime.ID),
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ID:            process.ID,
		State:         executionstore.ProcessStateExited,
		ExitCode:      &exitCode,
		SourceEndedAt: fixture.Now.Add(4 * time.Second),
	})
	require.NoError(t, err, "terminal report from current expired runtime")
}

func TestStartProcessOmitsUnavailableEnvironmentSecrets(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"deleted_before_creation", "deleted_after_creation", "grant_revoked"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			fixture := newProcessDaemonFixture(t, ctx, "unavailable_secret_"+scenario)
			user := mustCreateProjectDeveloperUser(t, ctx, fixture.Store, "unavailable-secret@example.com",
				"Secret Tester")
			secretIDs := make(map[string]uuid.UUID)
			secretRefs := make(map[string]string)
			var grantID uuid.UUID
			for _, name := range []string{"unavailable", "retained"} {
				input := secretstore.CreateSecretInput{
					OrgID:          testOrgID,
					OwnerKind:      secretstore.SecretOwnerProject,
					OwnerProjectID: testProjectID,
					Name:           name,
					Material:       secrets.GenericMaterial{Value: name + "-value"},
					Actor:          userPrincipal(user.ID),
				}
				if scenario == "grant_revoked" && name == "unavailable" {
					input.OwnerKind = secretstore.SecretOwnerUser
					input.OwnerProjectID = uuid.Nil
					input.OwnerUserID = user.ID
				}
				secret, _, err := fixture.Store.Secrets().CreateSecret(ctx, input)
				require.NoError(t, err, "create %s secret", name)
				if input.OwnerKind == secretstore.SecretOwnerUser {
					grant, err := fixture.Store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
						OrgID:           testOrgID,
						SecretID:        secret.ID,
						TargetProjectID: testProjectID,
						Actor:           userPrincipal(user.ID),
					})
					require.NoError(t, err, "grant secret to project")
					grantID = grant.ID
				}
				secretIDs[name] = secret.ID
				secretRefs[name] = secret.ID.String()
			}
			_, err := fixture.Store.pool.Exec(ctx, `
				UPDATE agent_machine_bindings
				SET env_overlay = '{"APP_ENV":"test"}'::jsonb,
				    secret_env_overlay = jsonb_build_object(
				        'UNAVAILABLE', $1::text, 'UNAVAILABLE_COPY', $1::text, 'RETAINED', $2::text)
				WHERE id = $3
			`, secretRefs["unavailable"], secretRefs["retained"], fixture.BindingID)
			require.NoError(t, err, "set binding environment")
			removeAccess := func() {
				t.Helper()
				var err error
				if scenario == "grant_revoked" {
					_, err = fixture.Store.Secrets().DeleteSecretGrant(ctx, secretstore.DeleteSecretGrantInput{
						OrgID:    testOrgID,
						SecretID: secretIDs["unavailable"],
						GrantID:  grantID,
						Actor:    userPrincipal(user.ID),
					})
				} else {
					_, err = fixture.Store.Secrets().DeleteSecret(ctx, secretstore.DeleteSecretInput{
						OrgID:    testOrgID,
						SecretID: secretIDs["unavailable"],
						Actor:    userPrincipal(user.ID),
					})
				}
				require.NoError(t, err, "remove secret access")
			}
			if scenario != "deleted_after_creation" {
				removeAccess()
			}
			process, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
				ProjectID:     testProjectID,
				AgentID:       fixture.AgentID,
				ToolCallID:    createToolCallForProcessTest(t, ctx, fixture, "unavailable_secret_process", "run_command"),
				RuntimeLockID: fixture.Lock.ID,
			}, executionstore.CreateProcessInput{
				ExecutionSpec:         processcmd.ForShell("echo ok", "", ""),
				AgentMachineBindingID: fixture.BindingID,
			})
			require.NoError(t, err, "start process")
			if scenario == "deleted_after_creation" {
				removeAccess()
			}
			offers, err := fixture.Store.Execution().ListDaemonProcessOffers(ctx, executionstore.DaemonWorkInput{
				Authority: fixture.authority(),
				Limit:     10,
			})
			require.NoError(t, err, "list process offers")
			require.Len(t, offers, 1, "process offers")
			require.Equal(t, process.ID, offers[0].Process.ID, "process offers")
			offer := offers[0]
			require.Empty(t, offer.PreparationError, "process preparation failed")
			require.NoError(t, offer.RetryError, "process preparation failed")
			if len(offer.Env) != 2 || offer.Env["APP_ENV"] != "test" || offer.Env["RETAINED"] != "retained-value" {
				t.Fatalf("process environment = %+v, want literal and retained secret only", offer.Env)
			}
		})
	}
}

func TestStartProcessSnapshotsExecutionConfig(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "shell_command_intent")
	secretUser := mustCreateProjectDeveloperUser(t, ctx, fixture.Store, "shell-command-env@example.com",
		"Shell Command Env")

	secret, _, err := fixture.Store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          testOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: testProjectID,
		Name:           "shell-command-env",
		Material:       secrets.GenericMaterial{Value: "secret-value"},
		Actor:          userPrincipal(secretUser.ID),
	})
	require.NoError(t, err, "create process environment secret")
	secretID := secret.ID.String()
	_, err = fixture.Store.pool.Exec(ctx, `
		UPDATE agent_machine_bindings
		SET env_overlay = '{"APP_ENV":"test"}'::jsonb,
		    secret_env_overlay = jsonb_build_object('API_TOKEN', $1::text, 'API_TOKEN_COPY', $1::text)
		WHERE id = $2
	`, secretID, fixture.BindingID)
	require.NoError(t, err, "set process binding environment")
	countingWrapper := &countingSecretKeyWrapper{KeyWrapper: newIntegrationKeyWrapper()}
	fixture.Store = newIntegrationStore(fixture.Store.pool, storage.WithSecretKeyWrapper(countingWrapper))
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "shell_command_intent_process", "run_command")

	process, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    toolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("echo ok", "default", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "src",
		InitialWaitMS:         750,
	})
	require.NoError(t, err, "start process")
	require.Equal(t, "echo ok", process.ExecutionSpec.Shell.Command, "stored command intent")
	require.Equal(t, processcmd.ShellSelector("default"), process.ExecutionSpec.Shell.Shell, "stored command intent")
	require.Equal(t, 750, process.InitialWaitMS, "stored command intent")
	offers, err := fixture.Store.Execution().ListDaemonProcessOffers(ctx, executionstore.DaemonWorkInput{
		Authority: fixture.authority(),
		Limit:     10,
	})
	require.NoError(t, err, "list process offers")
	if len(offers) != 1 || offers[0].Env["APP_ENV"] != "test" || offers[0].Env["API_TOKEN"] != "secret-value" ||
		offers[0].Env["API_TOKEN_COPY"] != "secret-value" ||
		offers[0].Process.InitialWaitMS != 750 {
		t.Fatalf("process offers = %+v, want resolved binding environment", offers)
	}
	require.Equal(t, 1, countingWrapper.unwrapCalls, "secret payload unwrap calls")
	configuredStore := fixture.Store
	fixture.Store = NewStore(fixture.Store.pool)
	offers, err = fixture.Store.Execution().ListDaemonProcessOffers(ctx, executionstore.DaemonWorkInput{
		Authority: fixture.authority(),
		Limit:     10,
	})
	fixture.Store = configuredStore
	require.NoError(t, err, "list process offers with unavailable secret key wrapper")
	if len(offers) != 1 || offers[0].RetryError == nil ||
		!strings.Contains(offers[0].RetryError.Error(), "secret key wrapper is required") {
		t.Fatalf("process offers with unavailable secret key wrapper = %+v", offers)
	}
	queuedProcess, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process after transient environment resolution failure")
	require.Equal(t, executionstore.ProcessStateQueued, queuedProcess.State,
		"process state after transient environment resolution failure")
	nulSecret, _, err := fixture.Store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          testOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: testProjectID,
		Name:           "shell-command-nul-env",
		Material:       secrets.GenericMaterial{Value: "invalid\x00value"},
		Actor:          userPrincipal(secretUser.ID),
	})
	require.NoError(t, err, "create NUL process environment secret")
	nulSecretID := nulSecret.ID.String()
	_, err = fixture.Store.pool.Exec(ctx, `
		UPDATE agent_machine_bindings
		SET secret_env_overlay = jsonb_build_object('API_TOKEN', $1::text)
		WHERE id = $2
	`, nulSecretID, fixture.BindingID)
	require.NoError(t, err, "set NUL process environment secret")
	offers, err = fixture.Store.Execution().ListDaemonProcessOffers(ctx, executionstore.DaemonWorkInput{
		Authority: fixture.authority(),
		Limit:     10,
	})
	require.NoError(t, err, "list process offers after binding environment change")
	require.Len(t, offers, 1, "process offers changed with binding environment")
	require.Equal(t, "secret-value", offers[0].Env["API_TOKEN"], "process offers changed with binding environment")
	require.Equal(t, "secret-value", offers[0].Env["API_TOKEN_COPY"], "process offers changed with binding environment")
	_, err = fixture.Store.pool.Exec(ctx, `
		UPDATE processes
		SET secret_env = jsonb_build_object('API_TOKEN', $1::text)
		WHERE id = $2
	`, nulSecretID, process.ID)
	require.NoError(t, err, "set NUL process environment snapshot")
	offers, err = fixture.Store.Execution().ListDaemonProcessOffers(ctx, executionstore.DaemonWorkInput{
		Authority: fixture.authority(),
		Limit:     10,
	})
	require.NoError(t, err, "list process offers with NUL environment secret")
	if len(offers) != 1 || offers[0].Process.ID != process.ID ||
		offers[0].PreparationError != "process environment could not be resolved" || offers[0].Env != nil {
		t.Fatalf("process offers with NUL environment secret = %+v", offers)
	}
	accept, found, err := acceptDaemonProcessForTest(ctx, fixture.Store, testOrgID, fixture.MachineID,
		fixture.RuntimeID, uuid.Nil)

	require.NoError(t, err, "accept process")
	require.True(t, found, "expected process accept")
	if accept.Process.ExecutionSpec.Shell.Command != "echo ok" || accept.Process.ExecutionSpec.Shell.Shell != "default" ||
		accept.Process.InitialWaitMS != 750 {
		t.Fatalf("accept process = %+v", accept.Process)
	}
	require.Equal(t, "/work/src", accept.Process.Cwd, "accept process cwd")
}

func TestMachineExecutionDefaultUpdatesApplyOnlyToNewProcesses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "machine_execution_default_snapshots")
	binding := getAgentMachineBindingForTest(t, ctx, fixture.Store, testProjectID, fixture.AgentID, fixture.BindingID)
	_, err := fixture.Store.q.UpdateAttachedAgentMachineBindingConfig(
		ctx,
		dbsqlc.UpdateAttachedAgentMachineBindingConfigParams{
			Description:      binding.Description,
			EnvOverlay:       binding.EnvOverlay,
			SecretEnvOverlay: binding.SecretEnvOverlay,
			ProjectID:        testProjectID,
			AgentID:          fixture.AgentID,
			ID:               fixture.BindingID,
		},
	)
	require.NoError(t, err, "clear binding cwd")
	initialCwd := "/initial"
	initialEnv := json.RawMessage(`{"BASE":"initial"}`)
	_, err = fixture.Store.Execution().UpdateMachine(ctx, executionstore.UpdateMachineInput{
		OrgID:     testOrgID,
		MachineID: fixture.MachineID,
		Cwd:       &initialCwd,
		Env:       &initialEnv,
	})
	require.NoError(t, err, "set initial machine defaults")
	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"machine_execution_default_snapshots",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("machine_defaults_first", "run_command"),
			builtInProcessToolCallBatchItem("machine_defaults_second", "run_command"),
		},
	)
	firstTransaction := executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    toolCallIDs[0],
		RuntimeLockID: fixture.Lock.ID,
	}
	firstInput := executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("echo first", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
	}
	first, err := startProcessForTest(ctx, fixture.Store, firstTransaction, firstInput)
	require.NoError(t, err, "start first process")
	changedCwd := "/changed"
	changedEnv := json.RawMessage(`{"BASE":"changed"}`)
	_, err = fixture.Store.Execution().UpdateMachine(ctx, executionstore.UpdateMachineInput{
		OrgID:     testOrgID,
		MachineID: fixture.MachineID,
		Cwd:       &changedCwd,
		Env:       &changedEnv,
	})
	require.NoError(t, err, "change machine defaults")
	replayed, err := startProcessForTest(ctx, fixture.Store, firstTransaction, firstInput)
	require.NoError(t, err, "replay first process after machine defaults change")
	require.Equal(t, first.ID, replayed.ID, "replayed first process = %+v", replayed)
	require.Equal(t, initialCwd, replayed.Cwd, "replayed first process = %+v", replayed)
	second, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    toolCallIDs[1],
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("echo second", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
	})
	require.NoError(t, err, "start second process")
	var firstCwd, secondCwd string
	var firstEnv, secondEnv json.RawMessage
	require.NoError(t, fixture.Store.pool.QueryRow(ctx,
		`SELECT cwd, env FROM processes WHERE project_id = $1 AND agent_id = $2 AND id = $3`, testProjectID,
		fixture.AgentID, first.ID).Scan(&firstCwd, &firstEnv), "load first process snapshot")
	require.NoError(t, fixture.Store.pool.QueryRow(ctx,
		`SELECT cwd, env FROM processes WHERE project_id = $1 AND agent_id = $2 AND id = $3`, testProjectID,
		fixture.AgentID, second.ID).Scan(&secondCwd, &secondEnv), "load second process snapshot")
	require.Equal(t, initialCwd, firstCwd, "first process snapshot = cwd env %s", firstEnv)
	require.True(t, sameJSON(firstEnv, initialEnv), "first process snapshot = cwd env %s", firstEnv)
	require.Equal(t, changedCwd, secondCwd, "second process snapshot = cwd env %s", secondEnv)
	require.True(t, sameJSON(secondEnv, changedEnv), "second process snapshot = cwd env %s", secondEnv)
}

func TestStartProcessRejectsOversizedLiteralEnvironment(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "oversized_literal_environment")
	values := map[string]string{}
	for index := range executionstore.MaxResolvedEnvironmentBytes/executionstore.MaxEnvironmentEntryBytes + 1 {
		values[fmt.Sprintf("VALUE_%d", index)] = strings.Repeat("x",
			executionstore.MaxEnvironmentEntryBytes-len("VALUE_0="))
	}
	envOverlay, err := json.Marshal(values)
	require.NoError(t, err, "marshal oversized environment")
	_, err = fixture.Store.pool.Exec(ctx, `
		UPDATE agent_machine_bindings
		SET env_overlay = $1::jsonb
		WHERE id = $2
	`, envOverlay, fixture.BindingID)
	require.NoError(t, err, "set oversized binding environment")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "oversized_literal_environment_process", "run_command")
	if _, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    toolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("echo ok", "default", ""),
		AgentMachineBindingID: fixture.BindingID,
	}); err == nil || !strings.Contains(err.Error(), "process environment exceeds size limit") {
		t.Fatalf("start process error = %v, want environment size rejection", err)
	}
	var processCount int
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, "SELECT count(*) FROM processes WHERE tool_call_id = $1",
		toolCallID).Scan(&processCount), "count oversized environment processes")
	require.Equal(t, 0, processCount, "oversized environment process count")
}

func TestDaemonProcessAcceptGrantsQueuedProcessOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "process_accept")
	toolCallIDs := createToolCallBatchForProcessTest(t, ctx, fixture, "process_accept", []processToolCallBatchItem{
		builtInProcessToolCallBatchItem("process_accept_start", "run_command"),
		builtInProcessToolCallBatchItem("process_accept_queued_after_grant", "run_command"),
	})
	toolCallID, queuedToolCallID := toolCallIDs[0], toolCallIDs[1]

	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 1")
	require.Equal(t, executionstore.ProcessStateQueued, process.State,
		"new process = %+v, want queued without an execution grant", process)
	require.Nil(t, process.ExecutionGrantedAt, "new process = %+v, want queued without an execution grant", process)
	accept, found, err := acceptDaemonProcessForTest(ctx, fixture.Store, testOrgID, fixture.MachineID,
		fixture.RuntimeID, uuid.Nil)

	require.NoError(t, err, "accept process")
	require.True(t, found, "expected queued process to accept")
	require.Equal(t, process.ID, accept.Process.ID, "unexpected accept: %+v", accept)
	require.Equal(t, executionstore.ProcessStateStarting, accept.Process.State, "unexpected accept: %+v", accept)
	require.NotNil(t, accept.Process.ExecutionGrantedAt, "unexpected accept: %+v", accept)
	require.True(t, accept.Process.StateChangedAt.Equal(*accept.Process.ExecutionGrantedAt), "unexpected accept: %+v",
		accept)
	require.True(t, accept.Process.UpdatedAt.Equal(*accept.Process.ExecutionGrantedAt), "unexpected accept: %+v", accept)
	queued := fixture.mustStartShellProcess(t, ctx, queuedToolCallID, "echo queued")
	offers, err := fixture.Store.Execution().ListDaemonProcessOffers(ctx,
		executionstore.DaemonWorkInput{Authority: fixture.authority(), Limit: 1})
	require.NoError(t, err, "list process offers after an earlier grant")
	require.Len(t, offers, 1, "offers after an earlier grant")
	require.Equal(t, queued.ID, offers[0].Process.ID, "offers after an earlier grant")
	_, found, err = acceptDaemonProcessForTest(ctx, fixture.Store, testOrgID, fixture.MachineID, fixture.RuntimeID,
		process.ID)

	require.NoError(t, err, "repeat process accept")
	require.False(t, found, "accepted process should not accept a second time")
	started, err := fixture.Store.Execution().MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              process.ID,
		Authority:       fixture.authority(),
		SourceStartedAt: fixture.Now.Add(1500 * time.Millisecond),
	})
	require.NoError(t, err, "mark process started")
	require.True(t, started.ToolResultCommitted, "first started report was not committed: %+v", started)
	startedReplay, err := fixture.Store.Execution().MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              process.ID,
		Authority:       fixture.authority(),
		SourceStartedAt: fixture.Now.Add(2 * time.Second),
	})
	require.NoError(t, err, "replay process started")
	require.True(t, startedReplay.ToolResultCommitted, "started replay = %+v", startedReplay)
	require.NotNil(t, started.Process.SourceStartedAt, "started replay = %+v", startedReplay)
	require.NotNil(t, startedReplay.Process.SourceStartedAt, "started replay = %+v", startedReplay)
	require.Equal(t, started.Process.ID, startedReplay.Process.ID, "started replay = %+v", startedReplay)
	require.Equal(t, executionstore.ProcessStateRunning, startedReplay.Process.State, "started replay = %+v",
		startedReplay)
	require.True(t, startedReplay.Process.SourceStartedAt.Equal(*started.Process.SourceStartedAt), "started replay = %+v",
		startedReplay)
	if _, found, err = acceptDaemonProcessForTest(ctx, fixture.Store, testOrgID, fixture.MachineID, fixture.RuntimeID,
		process.ID); err != nil {
		t.Fatalf("repeat process accept after start: %v", err)
	} else if found {
		t.Fatal("process accept should be claimed exactly once")
	}
	if _, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    toolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("echo conflict", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	}); !errors.Is(err, storeerr.ErrIdempotencyConflict) {
		t.Fatalf("conflicting process start should return ErrIdempotencyConflict, got %v", err)
	}
}

func TestToolCompletionAuthoritiesStayTypeScoped(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("process completion only touches built-in calls", func(t *testing.T) {
		t.Parallel()
		fixture := newProcessDaemonFixture(t, ctx, "running_tool_authority_process")
		toolCallIDs := createToolCallBatchForProcessTest(
			t,
			ctx,
			fixture,
			"running_tool_authority_process",
			[]processToolCallBatchItem{
				customProcessToolCallBatchItem("running_scope_custom_process", "lookup_customer"),
				builtInProcessToolCallBatchItem("running_scope_builtin_process", "run_command"),
			},
		)
		customProcessID, builtInProcessID := toolCallIDs[0], toolCallIDs[1]
		process := fixture.mustStartShellProcess(t, ctx, builtInProcessID, "echo done")
		fixture.mustAcceptProcess(t, ctx, uuid.Nil)
		exitCode := 0
		_, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
			ProjectID:       testProjectID,
			AgentID:         fixture.AgentID,
			ID:              process.ID,
			Authority:       fixture.authority(),
			State:           executionstore.ProcessStateExited,
			ExitCode:        &exitCode,
			Result:          json.RawMessage(`{"output":"done\n","cursor":0,"next_cursor":5,"truncated":false}`),
			SourceStartedAt: fixture.Now.Add(2 * time.Second),
			SourceEndedAt:   fixture.Now.Add(3 * time.Second),
		})
		require.NoError(t, err, "complete built-in process")
		assertToolCallStateForTest(t, ctx, fixture, builtInProcessID, "built_in", "completed")
		assertToolCallStateForTest(t, ctx, fixture, customProcessID, "custom", "ready")
	})

	t.Run("process completion rejects a linked custom call", func(t *testing.T) {
		t.Parallel()
		fixture := newProcessDaemonFixture(t, ctx, "running_tool_authority_mislinked")
		toolCallIDs := createToolCallBatchForProcessTest(
			t,
			ctx,
			fixture,
			"running_tool_authority_mislinked",
			[]processToolCallBatchItem{
				builtInProcessToolCallBatchItem("running_scope_mislinked_builtin", "run_command"),
				customProcessToolCallBatchItem("running_scope_mislinked_custom", "lookup_customer"),
			},
		)
		mislinkedBuiltInID, mislinkedCustomID := toolCallIDs[0], toolCallIDs[1]
		mislinkedProcess := fixture.mustStartShellProcess(t, ctx, mislinkedBuiltInID, "echo wrong")
		fixture.mustAcceptProcess(t, ctx, uuid.Nil)
		_, err := fixture.Store.pool.Exec(ctx, `
UPDATE processes
SET tool_call_id = $1
WHERE project_id = $2
  AND agent_id = $3
  AND id = $4
	`, mislinkedCustomID, testProjectID, fixture.AgentID, mislinkedProcess.ID)
		require.NoError(t, err, "mislink process to custom tool call")
		exitCode := 0
		_, err = fixture.Store.Execution().CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
			ProjectID:       testProjectID,
			AgentID:         fixture.AgentID,
			ID:              mislinkedProcess.ID,
			Authority:       fixture.authority(),
			State:           executionstore.ProcessStateExited,
			ExitCode:        &exitCode,
			Result:          json.RawMessage(`{"output":"wrong\n","cursor":0,"next_cursor":6,"truncated":false}`),
			SourceStartedAt: fixture.Now.Add(2 * time.Second),
			SourceEndedAt:   fixture.Now.Add(3 * time.Second),
		})
		require.Error(t, err, "mislinked process completed custom tool call; want type guard rejection")
		assertToolCallStateForTest(t, ctx, fixture, mislinkedCustomID, "custom", "ready")
	})
}

func TestRunCommandStartCompletesLinkedToolCallWhenAddressable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "run_command_start_complete")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "run_command_start_complete", "run_command")

	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 1")
	accept, found, err := acceptDaemonProcessForTest(ctx, fixture.Store, testOrgID, fixture.MachineID,
		fixture.RuntimeID, uuid.Nil)

	require.NoError(t, err, "accept process")
	require.True(t, found, "unexpected accept found accept=%+v", accept)
	require.Equal(t, process.ID, accept.Process.ID, "unexpected accept found accept=%+v", accept)
	started, err := fixture.Store.Execution().MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              process.ID,
		Authority:       fixture.authority(),
		SourceStartedAt: fixture.Now.Add(2 * time.Second),
	})
	require.NoError(t, err, "mark process started")
	require.Equal(t, executionstore.ProcessStateRunning, started.Process.State, "started state")
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get tool call")
	if toolCall.State != "completed" || toolCall.CompletedAt == nil {
		t.Fatalf("tool call was not completed by started process: %+v", toolCall)
	}
	publicProcessID, err := publicid.Encode(publicid.KindProcess, process.ID)
	require.NoError(t, err, "encode process id")
	completed := completedToolCallForTest(t, fixture.Store, fixture.AgentID, toolCall.TurnID, toolCall.ID)
	typedBody := string(completed.ResultContentParts)
	require.Contains(t, typedBody, publicProcessID, "typed started tool result missing process handle/state")
	require.Contains(t, typedBody, `"state": "running"`, "typed started tool result missing process handle/state")
	var wakeupBefore time.Time
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT wake.logical_ready_at
FROM agent_execution_state wake
JOIN agents agent ON agent.id = wake.agent_id
WHERE agent.project_id = $1 AND wake.agent_id = $2
`, testProjectID, fixture.AgentID).Scan(&wakeupBefore), "load started-process wakeup")
	exitCode := 0
	fixture.mustCompleteProcess(t, ctx, process.ID, executionstore.ProcessStateExited, &exitCode,
		json.RawMessage(`{"state":"exited","output":"done\n","cursor":0,"next_cursor":5,"truncated":false,"done":true}`),
		fixture.Now.Add(3*time.Second))
	var wakeupAfter time.Time
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT wake.logical_ready_at
FROM agent_execution_state wake
JOIN agents agent ON agent.id = wake.agent_id
WHERE agent.project_id = $1 AND wake.agent_id = $2
`, testProjectID, fixture.AgentID).Scan(&wakeupAfter), "load terminal-report wakeup")
	require.Len(t, processNotificationTexts(t, ctx, fixture), 1, "exit notifications")
	require.False(t, wakeupAfter.Before(wakeupBefore), "terminal report moved readiness back before=%s after=%s",
		wakeupBefore, wakeupAfter)
	require.Equal(t, 0, countAgentWakeups(t, ctx, fixture.Store, fixture.AgentID), "owned agent has")
}

func TestFileTransferWaitsForTerminalResult(t *testing.T) {
	t.Parallel()
	memoryOutput := `{"path":"/memory/team/screenshot.png","digest":"sha256:` + strings.Repeat("a", 64) + `"}` + "\n"
	downloadOutput := `{"digest":"sha256:` + strings.Repeat("a", 64) + `"}`
	conflict := `{"code":"file_content_conflict","error":"file changed","current_digest":"sha256:` + strings.Repeat("b",
		64) + `"}`
	const memoryFailureOutput = "upload file: memory changed; read it and retry\n"
	for _, test := range []struct {
		name              string
		toolName          string
		direction         processcmd.FileTransferDirection
		input             json.RawMessage
		terminalResult    json.RawMessage
		wantMetadata      json.RawMessage
		createArtifact    bool
		artifactReport    string
		unrelatedArtifact bool
		wantError         string
		wantAPIError      json.RawMessage
		skipStart         bool
		exitCode          int
		wantOutcome       executionstore.ToolResultOutcome
		view              bool
		contentType       string
	}{
		{
			name:           "viewed_artifact",
			artifactReport: "valid",
			toolName:       "storage_upload",
			direction:      processcmd.FileTransferUpload,
			input:          json.RawMessage(`{"path":"/artifacts","source":"screenshot.png","view":true}`),
			createArtifact: true,
			view:           true,
			wantOutcome:    executionstore.ToolResultOutcomeSucceeded,
		},
		{
			name:           "viewed_non_image",
			artifactReport: "valid",
			toolName:       "storage_upload",
			direction:      processcmd.FileTransferUpload,
			input:          json.RawMessage(`{"path":"/artifacts","source":"screenshot.png","view":true}`),
			createArtifact: true,
			view:           true,
			contentType:    "image/svg+xml",
			wantOutcome:    executionstore.ToolResultOutcomeSucceeded,
		},
		{
			name:           "stored_artifact",
			artifactReport: "valid",
			toolName:       "storage_upload",
			direction:      processcmd.FileTransferUpload,
			input:          json.RawMessage(`{"path":"/artifacts","source":"screenshot.png"}`),
			createArtifact: true,
			wantOutcome:    executionstore.ToolResultOutcomeSucceeded,
		},
		{
			name:           "missing_artifact",
			artifactReport: "valid",
			wantError:      "upload completed without an artifact",
			toolName:       "storage_upload",
			direction:      processcmd.FileTransferUpload,
			input:          json.RawMessage(`{"path":"/artifacts","source":"screenshot.png"}`),
			wantOutcome:    executionstore.ToolResultOutcomeFailed,
		},
		{
			name: "artifact_missing_metadata", toolName: "storage_upload",
			direction: processcmd.FileTransferUpload, createArtifact: true,
			input:     json.RawMessage(`{"path":"/artifacts","source":"screenshot.png"}`),
			wantError: "upload completed without valid file metadata", wantOutcome: executionstore.ToolResultOutcomeFailed,
		},
		{
			name: "artifact_wrong_path", toolName: "storage_upload",
			direction: processcmd.FileTransferUpload, createArtifact: true,
			input: json.RawMessage(`{"path":"/artifacts","source":"screenshot.png"}`), artifactReport: "wrong_path",
			wantError: "upload completed without valid file metadata", wantOutcome: executionstore.ToolResultOutcomeFailed,
		},
		{
			name: "artifact_wrong_digest", toolName: "storage_upload",
			direction: processcmd.FileTransferUpload, createArtifact: true,
			input: json.RawMessage(`{"path":"/artifacts","source":"screenshot.png"}`), artifactReport: "wrong_digest",
			wantError: "upload completed without valid file metadata", wantOutcome: executionstore.ToolResultOutcomeFailed,
		},
		{
			name: "unrelated_artifact", toolName: "storage_upload",
			direction: processcmd.FileTransferUpload, createArtifact: true,
			input: json.RawMessage(`{"path":"/artifacts","source":"screenshot.png"}`), artifactReport: "valid",
			unrelatedArtifact: true,
			wantError:         "upload completed without an artifact", wantOutcome: executionstore.ToolResultOutcomeFailed,
		},
		{
			name:      "memory",
			toolName:  "storage_upload",
			direction: processcmd.FileTransferUpload,
			input:     json.RawMessage(`{"path":"/memory/team/screenshot.png","source":"screenshot.png"}`),
			terminalResult: mustTestRawJSON(t, map[string]any{
				"output": "warning: log truncated", "cursor": 0, "next_cursor": 12345,
				"state": "exited", "done": true, "truncated": true,
				"file_transfer": json.RawMessage(memoryOutput),
			}),
			wantMetadata: json.RawMessage(memoryOutput),
			wantOutcome:  executionstore.ToolResultOutcomeSucceeded,
		},
		{
			name:      "memory_failure",
			toolName:  "storage_upload",
			direction: processcmd.FileTransferUpload,
			input:     json.RawMessage(`{"path":"/memory/team/screenshot.png","source":"screenshot.png"}`),
			terminalResult: mustTestRawJSON(t, map[string]any{
				"output": memoryFailureOutput, "cursor": 0, "next_cursor": len(memoryFailureOutput),
				"state": "exited", "done": true, "truncated": false,
			}),
			exitCode:    1,
			wantOutcome: executionstore.ToolResultOutcomeFailed,
		},
		{
			name: "api_conflict", toolName: "storage_upload", direction: processcmd.FileTransferUpload,
			input: json.RawMessage(`{"path":"/memory/team/screenshot.png","source":"screenshot.png"}`),
			terminalResult: mustTestRawJSON(t, map[string]any{
				"output": "truncated diagnostics", "cursor": 0, "next_cursor": 12345, "truncated": true,
				"file_transfer": map[string]any{"error": json.RawMessage(conflict)},
			}),
			exitCode: 1, wantOutcome: executionstore.ToolResultOutcomeFailed, wantAPIError: json.RawMessage(conflict),
		},
		{
			name: "memory_download", toolName: "storage_download", direction: processcmd.FileTransferDownload,
			input: json.RawMessage(`{"path":"/memory/team/screenshot.png","destination":"screenshot.png"}`),
			terminalResult: mustTestRawJSON(t, map[string]any{
				"output": "warning: log truncated", "cursor": 0, "next_cursor": 12345,
				"state": "exited", "done": true, "truncated": true,
				"file_transfer": json.RawMessage(downloadOutput),
			}),
			wantMetadata: json.RawMessage(downloadOutput),
			wantOutcome:  executionstore.ToolResultOutcomeSucceeded,
		},
		{
			name: "fast_artifact_download", toolName: "storage_download",
			direction: processcmd.FileTransferDownload, skipStart: true,
			input: mustTestRawJSON(t, map[string]string{
				"path": "/artifacts/" + publicResourceID(publicid.KindArtifact, uuid.New()), "destination": "screenshot.png",
			}),
			terminalResult: mustTestRawJSON(t, map[string]any{
				"output": "", "cursor": 0, "next_cursor": 0,
				"state": "exited", "done": true, "truncated": false,
				"file_transfer": json.RawMessage(downloadOutput),
			}),
			wantMetadata: json.RawMessage(downloadOutput),
			wantOutcome:  executionstore.ToolResultOutcomeSucceeded,
		},
		{
			name: "download_failure", toolName: "storage_download", direction: processcmd.FileTransferDownload,
			input: json.RawMessage(`{"path":"/memory/team/screenshot.png","destination":"screenshot.png"}`),
			terminalResult: mustTestRawJSON(t, map[string]any{
				"output": "permission denied\n", "cursor": 0, "next_cursor": len("permission denied\n"),
				"state": "exited", "done": true, "truncated": false,
			}),
			exitCode: 1, wantOutcome: executionstore.ToolResultOutcomeFailed,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			fixture := newProcessDaemonFixture(t, ctx, "file_transfer_terminal_"+test.name)
			toolCallIDs := createToolCallBatchForProcessTest(
				t,
				ctx,
				fixture,
				"file_transfer_terminal_"+test.name,
				[]processToolCallBatchItem{{
					TestName: test.name,
					ToolName: test.toolName,
					ToolType: toolcatalog.ToolTypeBuiltIn,
					Allowed:  true,
					Input:    test.input,
				}},
			)
			toolCallID := toolCallIDs[0]
			transfer := processcmd.FileTransfer{
				Direction: test.direction, LocalPath: "screenshot.png",
			}
			var request struct {
				Path string `json:"path"`
			}
			require.NoError(t, json.Unmarshal(test.input, &request))
			if strings.HasPrefix(request.Path, "/memory/") {
				storeID := uuid.New()
				storeName := "transfer-" + strings.ReplaceAll(storeID.String(), "-", "")
				_, err := fixture.Store.pool.Exec(ctx,
					`INSERT INTO memory_stores(id, project_id, name) VALUES ($1, $2, $3)`, storeID, testProjectID, storeName)
				require.NoError(t, err)
				test.terminalResult = json.RawMessage(strings.ReplaceAll(string(test.terminalResult), "/memory/team/",
					"/memory/"+storeName+"/"))
				test.wantMetadata = json.RawMessage(strings.ReplaceAll(string(test.wantMetadata), "/memory/team/",
					"/memory/"+storeName+"/"))
				transfer.Target.Memory = &processcmd.MemoryTarget{StoreID: storeID, Path: "screenshot.png"}
			} else {
				target := &processcmd.ArtifactTarget{View: test.view}
				if test.direction == processcmd.FileTransferDownload {
					id, err := publicid.Decode(publicid.KindArtifact, strings.TrimPrefix(request.Path, "/artifacts/"))
					require.NoError(t, err)
					target.ID = id
				}
				transfer.Target.Artifact = target
			}
			transaction := executionstore.ExecuteToolCallInput{
				ProjectID:     testProjectID,
				AgentID:       fixture.AgentID,
				ToolCallID:    toolCallID,
				RuntimeLockID: fixture.Lock.ID,
			}
			input := executionstore.CreateProcessInput{
				ExecutionSpec:         processcmd.ForFileTransfer(transfer),
				AgentMachineBindingID: fixture.BindingID,
				Cwd:                   "/work",
			}
			process, err := startProcessForTest(ctx, fixture.Store, transaction, input)
			require.NoError(t, err, "start process")
			replayedProcess, err := startProcessForTest(ctx, fixture.Store, transaction, input)
			require.NoError(t, err, "replayed transfer = %+v", replayedProcess)
			require.Equal(t, process.ID, replayedProcess.ID, "replayed transfer = %+v", replayedProcess)
			changed := transfer
			changed.LocalPath = "other.png"
			input.ExecutionSpec = processcmd.ForFileTransfer(changed)
			_, replayErr := startProcessForTest(ctx, fixture.Store, transaction, input)
			require.ErrorIs(t, replayErr, storeerr.ErrIdempotencyConflict, "changed transfer replay error = %v", replayErr)
			if accepted, found, err := acceptDaemonProcessForTest(ctx, fixture.Store, testOrgID, fixture.MachineID,
				fixture.RuntimeID, process.ID); err != nil {
				t.Fatalf("accept process: %v", err)
			} else if !found {
				t.Fatal("expected process accept")
			} else if accepted.Process.ExecutionSpec.FileTransfer == nil ||
				!reflect.DeepEqual(*accepted.Process.ExecutionSpec.FileTransfer, transfer) ||
				accepted.Process.ExecutionSpec.Shell != nil {
				t.Fatalf("accepted transfer = %+v", accepted)
			}
			if !test.skipStart {
				started, err := fixture.Store.Execution().MarkProcessStarted(
					ctx,
					executionstore.MarkProcessStartedInput{
						ProjectID:       testProjectID,
						AgentID:         fixture.AgentID,
						ID:              process.ID,
						Authority:       fixture.authority(),
						SourceStartedAt: fixture.Now.Add(time.Second),
						Result:          json.RawMessage(`{"output":"warning\n","cursor":0,"next_cursor":8,"truncated":false}`),
					},
				)
				require.NoError(t, err, "mark process started")
				require.False(t, started.ToolResultCommitted, "started file transfer completed its linked tool call")
			}
			toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
			require.NoError(t, err, "get waiting tool call")
			if toolCall.State != executionstore.ToolCallStateWaiting || toolCall.CompletedAt != nil {
				t.Fatalf("file transfer tool call = %+v, want waiting", toolCall)
			}

			artifactID := uuid.New()
			filename := "screenshot.png"
			sizeBytes := int64(2048)
			digest := "sha256:" + strings.Repeat("a", 64)
			contentType := cmp.Or(test.contentType, "image/png")
			if test.createArtifact {
				idempotencyKey := executionstore.UploadArtifactIdempotencyKey(toolCallID)
				if test.unrelatedArtifact {
					idempotencyKey = executionstore.UploadArtifactIdempotencyKey(uuid.New())
				}
				_, err := fixture.Store.q.InsertArtifact(ctx, dbsqlc.InsertArtifactParams{
					ID:             artifactID,
					ProjectID:      testProjectID,
					AgentID:        fixture.AgentID,
					ContentType:    contentType,
					Filename:       &filename,
					Digest:         &digest,
					SizeBytes:      &sizeBytes,
					IdempotencyKey: &idempotencyKey,
				})
				require.NoError(t, err, "insert uploaded artifact")
			}

			completionInput := executionstore.CompleteDaemonProcessInput{
				ProjectID:       testProjectID,
				AgentID:         fixture.AgentID,
				ID:              process.ID,
				Authority:       fixture.authority(),
				State:           executionstore.ProcessStateExited,
				ExitCode:        &test.exitCode,
				Result:          json.RawMessage(`{"output":"not json","cursor":0,"next_cursor":100,"truncated":true}`),
				SourceStartedAt: fixture.Now.Add(time.Second),
				SourceEndedAt:   fixture.Now.Add(2 * time.Second),
			}
			if test.terminalResult != nil {
				completionInput.Result = test.terminalResult
			}
			if test.artifactReport != "" {
				path := "/artifacts/" + publicResourceID(publicid.KindArtifact, artifactID)
				reportedDigest := digest
				if test.artifactReport == "wrong_path" {
					path = "/artifacts/" + publicResourceID(publicid.KindArtifact, uuid.New())
				}
				if test.artifactReport == "wrong_digest" {
					reportedDigest = "sha256:" + strings.Repeat("b", 64)
				}
				completionInput.Result = mustTestRawJSON(t, map[string]any{
					"output": "warning: truncated logs", "cursor": 0, "truncated": true, "next_cursor": 12345,
					"file_transfer": map[string]string{"path": path, "digest": reportedDigest},
				})
			}
			if test.exitCode != 0 {
				completionInput.State = executionstore.ProcessStateFailed
				completionInput.StateReasonCode = "nonzero_exit"
			}

			completed, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, completionInput)
			require.NoError(t, err, "complete file transfer")
			require.True(t, completed.ToolResultCommitted, "terminal file transfer did not commit its tool result")
			toolCall, err = fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
			require.NoError(t, err, "get completed tool call")
			result := completedToolCallForTest(t, fixture.Store, fixture.AgentID, toolCall.TurnID, toolCall.ID)
			if test.createArtifact && test.wantOutcome == executionstore.ToolResultOutcomeSucceeded {
				publicArtifactID := publicResourceID(publicid.KindArtifact, artifactID)
				metadataPart := `{"type":"structured_data","value":{"path":"/artifacts/` + publicArtifactID + `"}}`
				// Stored results keep the digest for memory read tracking; model context drops it.
				digestPart := `{"type":"structured_data","value":{"digest":"` + digest + `"}}`
				eventDigestPart := `{"type":"structured_data","value":{"digest":"` + digest +
					`"},"exclude_from_model_context":true}`
				mediaPart := `{"type":"media_ref","artifact_id":"` + artifactID.String() + `"}`
				excludedMediaPart := `{"type":"media_ref","artifact_id":"` + artifactID.String() +
					`","exclude_from_model_context":true}`
				wantExcluded := true
				contentPrefix := metadataPart + `,` + excludedMediaPart
				wantModelContent := []byte(`[` + metadataPart + `]`)
				switch test.name {
				case "viewed_artifact":
					wantExcluded = false
					contentPrefix = metadataPart + `,` + mediaPart
					wantModelContent = []byte(`[` + metadataPart + `,` + mediaPart + `]`)
				case "viewed_non_image":
					notePart := `{"type":"text","text":"not shown: image/svg+xml is not a PNG, JPEG, GIF, or WebP image"}`
					contentPrefix = metadataPart + `,` + notePart + `,` + excludedMediaPart
					wantModelContent = []byte(`[` + metadataPart + `,` + notePart + `]`)
				}
				wantContent := []byte(`[` + contentPrefix + `,` + digestPart + `]`)
				wantEventContent := []byte(`[` + contentPrefix + `,` + eventDigestPart + `]`)
				require.True(t, sameJSON(toolCall.ResultContentParts, wantContent), "GetToolCall content = %s, want %s",
					toolCall.ResultContentParts, wantContent)
				toolCallByProvider, found, err := fixture.Store.Execution().GetToolCallByProviderCall(ctx,
					testProjectID, fixture.AgentID, toolCall.ModelCallContextID, toolCall.ProviderCallID)
				require.NoError(t, err, "get completed tool call by provider call")
				require.True(t, found, "GetToolCallByProviderCall content = %s want %s", toolCallByProvider.ResultContentParts,
					wantContent)
				require.True(t, sameJSON(toolCallByProvider.ResultContentParts, wantContent),
					"GetToolCallByProviderCall content = %s want %s", toolCallByProvider.ResultContentParts, wantContent)
				require.Equal(t, test.wantOutcome, result.Outcome, "upload model result = %+v, want %s", result, wantModelContent)
				require.True(t, sameJSON(result.ResultContentParts, wantModelContent), "upload model result = %+v, want %s", result,
					wantModelContent)
				var blockKind string
				var storedArtifactID uuid.UUID
				var excludeFromModelContext bool
				require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT block.block_kind, block.artifact_id, block.exclude_from_model_context
FROM content_blocks block
JOIN tool_call_results result ON result.agent_id = block.agent_id
  AND result.id = block.owner_tool_call_result_id
WHERE result.agent_id = $1 AND result.tool_call_id = $2
  AND block.block_kind = 'artifact'
`, fixture.AgentID, toolCallID).Scan(&blockKind, &storedArtifactID,
					&excludeFromModelContext), "load upload artifact content block")
				require.Equal(t, "artifact", blockKind, "upload artifact block kind")
				require.Equal(t, artifactID, storedArtifactID, "upload artifact block artifact id")
				require.Equal(t, wantExcluded, excludeFromModelContext, "upload artifact block model-context exclusion")
				eventsPage, err := fixture.Store.Execution().ListAgentEventsForRead(ctx, testProjectID, fixture.AgentID, 0,
					executionstore.HistoryPageRequest{Limit: 100})
				require.NoError(t, err, "list upload events")
				events := eventsPage.Events
				foundEvent := false
				for _, event := range events {
					if event.ToolCallID == toolCallID {
						foundEvent = sameJSON(event.ContentBlocks, wantEventContent)
					}
				}
				require.True(t, foundEvent, "upload event missing content %s: %+v", wantEventContent, events)
				compactionEvents, err := fixture.Store.Execution().ListCompactionSourceEvents(ctx, testProjectID,
					fixture.AgentID, 0, 100)
				require.NoError(t, err, "list upload compaction events")
				foundCompactionResult := false
				for _, event := range compactionEvents {
					if event.ToolName == test.toolName &&
						event.ToolOutcome == string(executionstore.ToolResultOutcomeSucceeded) {
						foundCompactionResult = sameJSON(event.ContentParts, wantModelContent)
					}
				}
				require.True(t, foundCompactionResult, "upload artifact compaction result = %+v, want %s", compactionEvents,
					wantModelContent)
			} else {
				var wantValue map[string]any
				wantValueJSON := completionInput.Result
				if test.wantOutcome == executionstore.ToolResultOutcomeSucceeded {
					wantValueJSON = test.wantMetadata
				}
				require.NoError(t, json.Unmarshal(wantValueJSON, &wantValue))
				var wantStoredParts []map[string]any
				if test.wantOutcome == executionstore.ToolResultOutcomeSucceeded {
					digestPart := map[string]any{"type": "structured_data", "value": map[string]any{"digest": wantValue["digest"]}}
					wantValue = map[string]any{"path": wantValue["path"]}
					if test.direction == processcmd.FileTransferDownload {
						wantValue = map[string]any{"destination": "screenshot.png"}
					}
					wantStoredParts = append(wantStoredParts, digestPart)
				}
				if test.wantOutcome == executionstore.ToolResultOutcomeFailed {
					wantValue["process_id"] = publicResourceID(publicid.KindProcess, process.ID)
					processresult.PublicOutputRange(wantValue)
					if test.wantError != "" {
						delete(wantValue, "file_transfer")
						wantValue["error"] = test.wantError
					}
					if test.wantAPIError != nil {
						var fields map[string]any
						require.NoError(t, json.Unmarshal(test.wantAPIError, &fields))
						delete(wantValue, "file_transfer")
						fields["error_code"] = fields["code"]
						delete(fields, "code")
						delete(fields, "current_digest")
						for key, value := range fields {
							wantValue[key] = value
						}
					}
				}
				wantResult, err := json.Marshal([]map[string]any{{"type": "structured_data", "value": wantValue}})
				require.NoError(t, err)
				if result.Outcome != test.wantOutcome || !sameJSON(result.ResultContentParts, wantResult) {
					t.Fatalf("file transfer tool result = %+v, want %s", result, wantResult)
				}
				wantStored, err := json.Marshal(append(
					[]map[string]any{{"type": "structured_data", "value": wantValue}}, wantStoredParts...,
				))
				require.NoError(t, err)
				require.True(t, sameJSON(toolCall.ResultContentParts, wantStored), "stored file transfer result = %s, want %s",
					toolCall.ResultContentParts, wantStored)
				var terminal struct {
					NextCursor int64 `json:"next_cursor"`
				}
				require.NoError(t, json.Unmarshal(completionInput.Result, &terminal))
				require.Equal(t, terminal.NextCursor, completed.Process.DefaultOutputCursor, "output cursor")
			}
			replayed, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, completionInput)
			require.NoError(t, err, "replay file transfer completion")
			require.True(t, replayed.ToolResultCommitted,
				"replayed file transfer completion did not recognize its durable result")
		})
	}
}

func TestDaemonProcessQueuedWorkCancelsBeforeAccept(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "process_accept_stopped")

	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "process_accept_stopped_start", "run_command")
	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 1")
	queuedToolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get queued run command")
	if queuedToolCall.State != "waiting" || queuedToolCall.Outcome != "" {
		t.Fatalf("queued process lacks unresolved waiting tool call: %+v", queuedToolCall)
	}
	appendStopEventForProcessTest(t, ctx, fixture)
	if _, found, err := acceptDaemonProcessForTest(ctx, fixture.Store, testOrgID, fixture.MachineID, fixture.RuntimeID,
		uuid.Nil); err != nil {
		t.Fatalf("accept process after stop: %v", err)
	} else if found {
		t.Fatal("queued process remained acceptable after agent cancel")
	}
	updated, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get canceled queued process")
	require.Equal(t, executionstore.ProcessStateFailed, updated.State, "canceled queued process = %+v", updated)
	require.Equal(t, "agent_canceled_before_grant", updated.StateReasonCode, "canceled queued process = %+v", updated)
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get canceled run command")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall, "canceled")
}

func TestStartProcessAcceptsPTYIOMode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "pty_accepted")
	toolCallID := createToolCallForProcessActionTest(t, ctx, fixture, "pty_accepted_process")

	process, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    toolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("vim", "sh", "pty"),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start pty process")
	require.Equal(t, processcmd.IOMode("pty"), process.ExecutionSpec.IOMode(), "io mode")
}

func TestProcessAcceptUsesReplacementGrantAfterGrantRotation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "grant_rotation")
	toolCallIDs := createToolCallBatchForProcessTest(t, ctx, fixture, "grant_rotation", []processToolCallBatchItem{
		builtInProcessToolCallBatchItem("grant_rotation_original", "run_command"),
		builtInProcessToolCallBatchItem("grant_rotation_replacement", "run_command"),
	})
	originalToolCallID, replacementToolCallID := toolCallIDs[0], toolCallIDs[1]

	process := fixture.mustStartShellProcess(t, ctx, originalToolCallID, "cat")
	require.Equal(t, fixture.BindingID, process.AgentMachineBindingID, "process binding")
	_, err := fixture.Store.Execution().DeleteProjectMachineGrant(ctx, testOrgID, testProjectID, fixture.GrantID)
	require.NoError(t, err, "revoke original grant")
	current, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get revoked-grant process")
	if current.State != executionstore.ProcessStateFailed || current.StateReasonCode != "project_machine_grant_revoked" ||
		current.SourceEndedAt != nil {
		t.Fatalf("revoked-grant process = %+v, want failed/project_machine_grant_revoked", current)
	}
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, originalToolCallID)
	require.NoError(t, err, "get revoked-grant tool call")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall, "project_machine_grant_revoked")
	newGrant, _, err := fixture.Store.Execution().CreateProjectMachineGrant(
		ctx,
		executionstore.CreateProjectMachineGrantInput{
			OrgID:     testOrgID,
			ProjectID: testProjectID,
			MachineID: fixture.MachineID,
		},
	)
	require.NoError(t, err, "create replacement grant")
	require.NotEqual(t, fixture.GrantID, newGrant.ID, "replacement grant reused revoked grant id")
	replacementProcess := fixture.mustStartShellProcess(t, ctx, replacementToolCallID, "pwd")
	require.Equal(t, fixture.BindingID, replacementProcess.AgentMachineBindingID, "replacement process binding")
	accept, found, err := acceptDaemonProcessForTest(ctx, fixture.Store, testOrgID, fixture.MachineID,
		fixture.RuntimeID, uuid.Nil)

	require.NoError(t, err, "accept process after grant rotation")
	require.True(t, found, "expected replacement-grant process to accept")
	require.Equal(t, replacementProcess.ID, accept.Process.ID,
		"accepted process revoked-grant process %s must remain unaccepted", process.ID)
}

func TestRevokeProjectMachineGrantTerminatesActiveDaemonProcess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "revoke_grant_active_process")
	publisher := &recordingPostCommitPublisher{}
	fixture.Store = newIntegrationStore(fixture.Store.pool, storage.WithPostCommitPublisher(publisher))
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "revoke_grant_active_process", "run_command")
	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 3600")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	markProcessStartedForTest(t, ctx, fixture, process, fixture.Now.Add(1500*time.Millisecond))

	_, err := fixture.Store.Execution().DeleteProjectMachineGrant(ctx, testOrgID, testProjectID, fixture.GrantID)
	require.NoError(t, err, "revoke project machine grant")
	current, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get revoked-grant process")
	if current.State != executionstore.ProcessStateUnknown || current.StateReasonCode != "project_machine_grant_revoked" ||
		current.SourceEndedAt != nil {
		t.Fatalf("revoked-grant process = %+v, want unknown/project_machine_grant_revoked", current)
	}
	require.True(t, publisher.hasProcessTermination(fixture.MachineID, process.ID),
		"grant revoke did not publish daemon process termination for process %s", process.ID)
}

func TestRevokeProjectMachineGrantResolvesTerminalProcessActions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "revoke_grant_terminal_actions")
	results := createTerminalProcessActionsForLifecycleTest(t, ctx, fixture, []terminalProcessActionTestInput{
		{
			Name:     "revoke_grant_terminal_read",
			ToolName: "read_process",
			Kind:     executionstore.ProcessActionKindRead,
		},
		{
			Name:     "revoke_grant_terminal_write",
			ToolName: "write_process",
			Kind:     executionstore.ProcessActionKindWrite,
			Accepted: true,
		},
	})
	read, readToolCallID := results[0].Action, results[0].ToolCallID
	write, writeToolCallID := results[1].Action, results[1].ToolCallID
	_, err := fixture.Store.Execution().DeleteProjectMachineGrant(ctx, testOrgID, testProjectID, fixture.GrantID)
	require.NoError(t, err, "revoke project machine grant")
	for _, expected := range []struct {
		action     executionstore.ProcessActionRecord
		toolCallID uuid.UUID
		state      executionstore.ProcessActionState
	}{
		{action: read, toolCallID: readToolCallID, state: executionstore.ProcessActionStateFailed},
		{action: write, toolCallID: writeToolCallID, state: executionstore.ProcessActionStateUnknown},
	} {
		action, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
			expected.toolCallID)
		require.NoError(t, err, "get terminal process action")
		require.True(t, found, "terminal action after grant revoke = found %+v", action)
		require.Equal(t, expected.action.ID, action.ID, "terminal action after grant revoke = found %+v", action)
		require.Equal(t, expected.state, action.State, "terminal action after grant revoke = found %+v", action)
		require.Equal(t, "project_machine_grant_revoked", action.StateReasonCode,
			"terminal action after grant revoke = found %+v", action)
		toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, expected.toolCallID)
		require.NoError(t, err, "get terminal action tool call")
		assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall, "project_machine_grant_revoked")
	}
}

func TestArchiveAgentMarksActiveProcessUnknown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "archive_active_process")
	publisher := &recordingPostCommitPublisher{}
	fixture.Store = newIntegrationStore(fixture.Store.pool, storage.WithPostCommitPublisher(publisher))
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "archive_active_process", "run_command")
	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 3600")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	markProcessStartedForTest(t, ctx, fixture, process, fixture.Now.Add(1500*time.Millisecond))
	_, _, err := fixture.Store.Execution().ArchiveAgent(ctx, testProjectID, fixture.AgentID,
		userPrincipal(fixture.UserID))
	require.NoError(t, err, "archive agent")
	current, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get archived-agent process")
	if current.State != executionstore.ProcessStateUnknown || current.StateReasonCode != "agent_archived" ||
		current.SourceEndedAt != nil {
		t.Fatalf("archived-agent process = %+v, want unknown/agent_archived", current)
	}
	require.True(t, publisher.hasProcessTermination(fixture.MachineID, process.ID),
		"archive did not publish daemon process termination for process %s", process.ID)
}

func assertToolCallStateForTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	toolCallID uuid.UUID,
	wantType, wantState string,
) {
	t.Helper()
	var gotType, gotState string
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT call.type, call.state
FROM tool_call_read_projection call
WHERE call.project_id = $1
  AND call.agent_id = $2
  AND call.id = $3
	`, testProjectID, fixture.AgentID, toolCallID).Scan(&gotType, &gotState), "load tool call state")
	require.Equal(t, wantType, gotType, "tool call %s", toolCallID)
	require.Equal(t, wantState, gotState, "tool call %s", toolCallID)
}
