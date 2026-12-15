package modal

import (
	"context"
	"encoding/base64"
	"errors"
	"maps"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"
	pb "github.com/modal-labs/modal-client/go/proto/modal_proto"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

func TestProviderProvisionCreatesSandbox(t *testing.T) {
	for _, region := range []string{"", "us-east"} {
		t.Run("region="+region, func(t *testing.T) {
			rpc := newFakeControlPlane()
			machineID := uuid.New()
			result, err := testProvider(t, rpc).ProvisionMachine(context.Background(), testInstallationID(), machineID,
				testProvisioning(t, region), "machine-token", map[string]string{"APP_ENV": "production"}, true)
			require.NoError(t, err, "provision modal machine")
			name := testSandboxName(t, machineID)
			require.Equal(t, fakeSandboxID(name), result.ProviderResourceID, "provider resource id")
			require.Equal(t, "agents", rpc.app.GetAppName(), "incorrect app request: %v", rpc.app)
			require.Equal(t, "staging", rpc.app.GetEnvironmentName(), "incorrect app request: %v", rpc.app)
			require.Equal(t, pb.ObjectCreationType_OBJECT_CREATION_TYPE_CREATE_IF_MISSING, rpc.app.GetObjectCreationType(),
				"incorrect app request: %v", rpc.app)
			require.Empty(t, cmp.Diff([]string{"FROM registry.example/daemon:latest"},
				rpc.image.GetImage().GetDockerfileCommands()))
			sources := rpc.create.GetSecretSources()
			require.Len(t, sources, 1, "create secret sources")
			env := sources[0].GetEnv().GetContents()
			require.Equal(t, "production", env["APP_ENV"], "create env = %+v", env)
			require.Equal(t, daemonprotocol.ProviderInjectedMachineToken, env["OMNARA_MACHINE_TOKEN"], "create env = %+v", env)
			require.NotEmpty(t, env[providers.ManagedBootstrapScriptEnvVar], "create env = %+v", env)
			policy := rpc.create.GetDefinition().GetOutboundPolicy()
			require.True(t, policy.GetTlsDecryption().GetAllowed())
			routes := policy.GetRoutes()
			require.Len(t, routes, 2)
			require.Equal(t, []string{"api.omnara.test"}, routes[0].GetHttps().GetDomains())
			require.NotNil(t, routes[1].GetAny())
			require.Nil(t, routes[1].GetAny().GetRedirect())
			replacements := routes[0].GetHttps().GetHeaderReplacements()
			if len(replacements) != 1 ||
				replacements[0].GetSecretId() != "" ||
				!maps.Equal(replacements[0].GetHeaders(), map[string]string{daemonprotocol.MachineTokenHeader: "machine-token"}) {
				t.Fatalf("outbound policy = %v", replacements)
			}
			_, err = base64.StdEncoding.DecodeString(env[providers.ManagedBootstrapScriptEnvVar])
			require.NoError(t, err, "decode bootstrap script")
			definition := rpc.create.GetDefinition()
			resources := definition.GetResources()
			require.Equal(t, uint32(500), resources.GetMilliCpu(), "incorrect resources: %v", resources)
			require.Equal(t, uint32(500), resources.GetMilliCpuMax(), "incorrect resources: %v", resources)
			require.Equal(t, uint32(1024), resources.GetMemoryMb(), "incorrect resources: %v", resources)
			require.Equal(t, uint32(1024), resources.GetMemoryMbMax(), "incorrect resources: %v", resources)
			require.Equal(t, "ap-test", rpc.create.GetAppId(), "incorrect create request: %v", rpc.create)
			require.Equal(t, "im-test", definition.GetImageId(), "incorrect create request: %v", rpc.create)
			require.Equal(t, name, definition.GetName(), "incorrect create request: %v", rpc.create)
			require.Equal(t, uint32(86400), definition.GetTimeoutSecs(), "incorrect create request: %v", rpc.create)
			require.Empty(t, cmp.Diff(providers.ManagedDaemonLauncherArgs(), definition.GetEntrypointArgs()))
			var regions []string
			if region != "" {
				regions = []string{region}
			}
			require.Empty(t, cmp.Diff(regions, definition.GetSchedulerPlacement().GetRegions()))
			require.Empty(t, cmp.Diff(testOwnershipTags(t, machineID), rpc.sandboxes[fakeSandboxID(name)].tags))
		})
	}
}

func TestProviderProvisionFailsOnLookupError(t *testing.T) {
	rpc := newFakeControlPlane()
	rpc.lookupErr = status.Error(codes.PermissionDenied, "denied")
	machineID := uuid.New()
	_, err := testProvider(t, rpc).ProvisionMachine(context.Background(), testInstallationID(), machineID,
		testProvisioning(t, ""), "machine-token", nil, true)
	require.Equal(t, codes.PermissionDenied, status.Code(err), "lookup failure: %v", err)
	require.Equal(t, 0, rpc.createCalls, "lookup failure: %v", err)
	require.Equal(t, "agents", rpc.lookup.GetAppName(), "incorrect lookup: %v", rpc.lookup)
	require.Equal(t, "staging", rpc.lookup.GetEnvironmentName(), "incorrect lookup: %v", rpc.lookup)
	require.Equal(t, testSandboxName(t, machineID), rpc.lookup.GetSandboxName(), "incorrect lookup: %v", rpc.lookup)
}

func TestProviderProvisionAdoptsExistingSandbox(t *testing.T) {
	rpc := newFakeControlPlane()
	machineID := uuid.New()
	rpc.add(fakeSandboxID("existing"), testSandboxName(t, machineID), testOwnershipTags(t, machineID), true)
	result, err := testProvider(t, rpc).ProvisionMachine(context.Background(), testInstallationID(), machineID,
		testProvisioning(t, ""), "machine-token", nil, true)
	require.NoError(t, err, "adopt modal sandbox")
	require.Equal(t, fakeSandboxID("existing"), result.ProviderResourceID, "result = %+v", result)
	require.Equal(t, 0, rpc.createCalls, "result = %+v", result)
}

func TestProviderProvisionRecoversAfterAmbiguousCreateError(t *testing.T) {
	rpc := newFakeControlPlane()
	rpc.createErr = errors.New("request timed out")
	rpc.createOnError = true
	machineID := uuid.New()
	result, err := testProvider(t, rpc).ProvisionMachine(context.Background(), testInstallationID(), machineID,
		testProvisioning(t, ""), "machine-token", nil, true)
	require.NoError(t, err, "recover modal sandbox")
	require.Equal(t, fakeSandboxID(testSandboxName(t, machineID)), result.ProviderResourceID, "result = %+v", result)
}

func TestProviderRetriesAfterExistingSandboxTerminates(t *testing.T) {
	rpc := newFakeControlPlane()
	machineID := uuid.New()
	name := testSandboxName(t, machineID)
	rpc.add(fakeSandboxID("terminated"), name, testOwnershipTags(t, machineID), false)
	p := testProvider(t, rpc)
	ctx := context.Background()
	provisioning := testProvisioning(t, "")
	result, err := p.ProvisionMachine(ctx, testInstallationID(), machineID, provisioning, "token", nil, true)
	require.ErrorIs(t, err, providers.ErrResourceReplaced, "terminated sandbox result = %+v", result)
	require.Empty(t, result.ProviderResourceID, "terminated sandbox result = %+v", result)
	require.Equal(t, 0, rpc.createCalls, "unexpected mutation of terminated sandbox")
	require.Len(t, rpc.terminated, 0, "unexpected mutation of terminated sandbox")
	delete(rpc.sandboxes, fakeSandboxID("terminated"))
	result, err = p.ProvisionMachine(ctx, testInstallationID(), machineID, provisioning, "token", nil, true)
	if err != nil || result.ProviderResourceID != fakeSandboxID(name) || rpc.createCalls != 1 {
		t.Fatalf("replacement sandbox result = %+v, error = %v, creates = %d", result, err, rpc.createCalls)
	}
}

func TestProviderDeleteIsIdempotentForMissingOrFinishedSandbox(t *testing.T) {
	for _, test := range []struct {
		name         string
		present      bool
		terminateErr error
	}{
		{name: "missing"},
		{name: "finished", present: true},
		{name: "terminate not found", present: true, terminateErr: status.Error(codes.NotFound, "gone")},
	} {
		t.Run(test.name, func(t *testing.T) {
			rpc := newFakeControlPlane()
			rpc.terminateErr = test.terminateErr
			machineID := uuid.New()
			if test.present {
				running := test.terminateErr != nil
				rpc.add(fakeSandboxID("target"), testSandboxName(t, machineID), testOwnershipTags(t, machineID), running)
			}
			require.NoError(t, testProvider(t, rpc).DeleteMachine(context.Background(), testInstallationID(), machineID,
				testProvisioning(t, ""), fakeSandboxID("target")), "delete absent sandbox")
			require.Equal(t, test.terminateErr != nil, len(rpc.terminated) != 0, "terminated = %v", rpc.terminated)
		})
	}
}

func TestProviderDeletesOwnedRunningSandbox(t *testing.T) {
	for _, terminateErr := range []error{nil, status.Error(codes.PermissionDenied, "denied")} {
		rpc := newFakeControlPlane()
		rpc.terminateErr = terminateErr
		machineID := uuid.New()
		rpc.add(fakeSandboxID("running"), testSandboxName(t, machineID), testOwnershipTags(t, machineID), true)
		err := testProvider(t, rpc).DeleteMachine(context.Background(), testInstallationID(), machineID,
			testProvisioning(t, ""), fakeSandboxID("running"))
		require.Equal(t, terminateErr != nil, err != nil, "delete modal sandbox: %v", err)
		require.Len(t, rpc.terminated, 1, "delete modal sandbox: %v", err)
		require.Equal(t, fakeSandboxID("running"), rpc.terminated[0], "delete modal sandbox: %v", err)
	}
}

func TestProviderRejectsMismatchedOwnershipTags(t *testing.T) {
	for _, tag := range []string{installationTag, machineTag} {
		for _, value := range []string{"", "another-owner"} {
			t.Run(tag+"/"+value, func(t *testing.T) {
				rpc := newFakeControlPlane()
				machineID := uuid.New()
				tags := testOwnershipTags(t, machineID)
				tags[tag] = value
				rpc.add(fakeSandboxID("foreign"), testSandboxName(t, machineID), tags, true)
				p := testProvider(t, rpc)
				ctx := context.Background()
				provisioning := testProvisioning(t, "")
				result, err := p.ProvisionMachine(ctx, testInstallationID(), machineID, provisioning, "token", nil, true)
				require.Error(t, err, "adopted foreign sandbox")
				require.Equal(t, "", result.ProviderResourceID, "returned foreign sandbox id")
				err = p.DeleteMachine(ctx, testInstallationID(), machineID, provisioning, fakeSandboxID("foreign"))
				require.Error(t, err, "deleted foreign sandbox")
				target := providers.RuntimeTarget{
					InstallationID: testInstallationID(), MachineID: machineID, ProviderResourceID: fakeSandboxID("foreign"),
				}
				observations, err := p.ObserveRuntimeStates(ctx, []providers.RuntimeTarget{target})
				if err != nil || len(observations) != 1 || observations[0].State != providers.RuntimeStateUnknown {
					t.Fatalf("foreign observation: %+v, %v", observations, err)
				}
				require.Equal(t, 0, rpc.createCalls, "mutated foreign sandbox")
				require.Len(t, rpc.terminated, 0, "mutated foreign sandbox")
			})
		}
	}
}

func TestProviderCheckConnectionListsSandboxesInEnvironment(t *testing.T) {
	rpc := newFakeControlPlane()
	rpc.listErr = status.Error(codes.Unauthenticated, "token rejected")

	err := testProvider(t, rpc).CheckConnection(context.Background(), executionstore.MachineProvisioningConfig{})
	require.Equal(t, codes.Unauthenticated, status.Code(err), "check connection error = %v, want unauthenticated", err)
	require.Equal(t, "staging", rpc.list.GetEnvironmentName(), "listed environment")
}
