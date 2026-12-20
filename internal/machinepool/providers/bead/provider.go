package bead

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

const (
	provisioningTimeout   = 2 * time.Minute
	sessionTimeoutSeconds = int(24 * time.Hour / time.Second)
	daemonProcessTag      = "omnara-daemon"
	launcherLockPath      = "/tmp/omnara-launcher.lock"
	launcherConfirmation  = "omnara-launcher-active\n"
	installationLabel     = "omnara-installation"
	machineLabel          = "omnara-machine"
	allocationLabel       = "omnara-allocation"
)

//go:embed launcher_guard.sh
var launcherGuard string

type provider struct {
	api          apiClient
	omnaraAPIURL string
}

func (*provider) ProvisioningTimeout() time.Duration {
	return provisioningTimeout
}

func (*provider) PrepareProvisioning(
	_ context.Context,
	machineProvisioning executionstore.MachineProvisioningConfig,
) (executionstore.MachineResourceFacts, error) {
	options, err := parseProviderOptions(machineProvisioning.ProviderOptions)
	if err != nil {
		return executionstore.MachineResourceFacts{}, err
	}
	size := machineSizes[options.Size]
	return executionstore.MachineResourceFacts{CPU: &size.cpu, MemoryMB: &size.memoryMB}, nil
}

func (*provider) ValidateMachineConfig(executionstore.MachineProvisioningConfig, map[string]string) error {
	return nil
}

func (p *provider) ProvisionMachine(
	ctx context.Context,
	installationID, machineID uuid.UUID,
	machineProvisioning executionstore.MachineProvisioningConfig,
	machineToken string,
	machineEnv map[string]string,
	_ bool,
) (providers.ProvisionMachineResult, error) {
	var result providers.ProvisionMachineResult
	options, err := parseProviderOptions(machineProvisioning.ProviderOptions)
	if err != nil {
		return result, err
	}
	metadata, err := ownershipMetadata(installationID, machineID)
	if err != nil {
		return result, err
	}
	env, err := providers.BuildManagedMachineEnv(p.omnaraAPIURL, machineToken, options.StartupScript, machineEnv)
	if err != nil {
		return result, err
	}
	env[providers.ManagedBootstrapScriptEnvVar] = providers.ManagedBootScriptPayload()
	size := machineSizes[options.Size]
	if machineProvisioning.CPU == nil || machineProvisioning.MemoryMB == nil ||
		*machineProvisioning.CPU != size.cpu || *machineProvisioning.MemoryMB != size.memoryMB {
		return result, fmt.Errorf("bead machine resources must match the selected size: %w", providers.ErrPermanent)
	}
	createRequest := createSandboxRequest{
		TemplateID: defaultTemplate,
		CPUCount:   size.cpu,
		MemoryMB:   size.memoryMB,
		Timeout:    sessionTimeoutSeconds,
		AutoPause:  true,
		AutoResume: sandboxAutoResumeConfig{Enabled: true},
		Metadata:   metadata,
	}
	id, existing, err := p.InspectMachine(ctx, installationID, machineID, machineProvisioning, "")
	if err != nil {
		return result, err
	}
	result.ProviderResourceID = id
	if !existing {
		createdID, err := p.api.CreateSandbox(ctx, metadata[allocationLabel], createRequest)
		result.ProviderResourceID = createdID
		if err != nil {
			return result, classifyCreateError(err)
		}
	}
	if result.ProviderResourceID == "" {
		return result, errors.New("bead sandbox is missing its id")
	}
	var target sandbox
	var found bool
	seenIDs := make(map[string]struct{})
	for {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		target, found, err = p.api.GetSandbox(ctx, result.ProviderResourceID)
		if err != nil {
			return result, err
		}
		if found || existing {
			break
		}
		// Bead can replay an idempotent create after the resource was deleted. The
		// original key must remain stable for lost responses; each replacement key
		// is likewise stable and derived from the exact stale sandbox id. A repeated
		// id means a malformed replay cycle, so stop before another create.
		staleID := result.ProviderResourceID
		if _, seen := seenIDs[staleID]; seen {
			return result, fmt.Errorf("bead sandbox replacement replayed stale id %q", staleID)
		}
		seenIDs[staleID] = struct{}{}
		if err := ctx.Err(); err != nil {
			return result, err
		}
		createdID, err := p.api.CreateSandbox(ctx, replacementCreateKey(staleID), createRequest)
		result.ProviderResourceID = createdID
		if err != nil {
			return result, classifyCreateError(err)
		}
		if result.ProviderResourceID == "" {
			return result, errors.New("bead sandbox is missing its id")
		}
		if _, seen := seenIDs[result.ProviderResourceID]; seen {
			return result, fmt.Errorf("bead sandbox replacement replayed stale id %q", result.ProviderResourceID)
		}
	}
	if !found {
		return result, fmt.Errorf("bead sandbox %q was not found", result.ProviderResourceID)
	}
	if target.SandboxID != result.ProviderResourceID || !ownedBy(target, metadata) {
		ownershipErr := fmt.Errorf("bead sandbox %q does not have the expected ownership metadata", result.ProviderResourceID)
		if existing {
			return providers.ProvisionMachineResult{}, ownershipErr
		}
		// The create response identifies this allocation even when the details fail verification.
		return result, p.deleteRejectedSandbox(ctx, result.ProviderResourceID, ownershipErr)
	}
	if target.CPUCount != size.cpu || target.MemoryMB != size.memoryMB {
		sizeErr := fmt.Errorf(
			"bead sandbox %q has cpu=%d memory_mb=%d, not the resolved machine size",
			target.SandboxID,
			target.CPUCount,
			target.MemoryMB,
		)
		return result, p.deleteRejectedSandbox(ctx, result.ProviderResourceID, sizeErr)
	}
	if target.State == sandboxStatePaused || target.Domain == "" || target.EnvdAccessToken == "" {
		target, err = p.api.ConnectSandbox(ctx, target.SandboxID)
		if err != nil {
			return result, err
		}
		if target.SandboxID != result.ProviderResourceID {
			return result, errors.New("bead connect returned a different sandbox id")
		}
	}
	launcher := lockedLauncherArgs(launcherLockPath, providers.ManagedDaemonLauncherArgs())
	return result, p.api.StartProcess(ctx, target, startProcessRequest{
		Process: processConfig{Cmd: launcher[0], Args: launcher[1:], Envs: env},
		Tag:     daemonProcessTag + "-" + uuid.NewString(),
		Stdin:   false,
	})
}

func classifyCreateError(err error) error {
	status := apiStatusCode(err)
	if status >= 400 && status < 500 && status != http.StatusRequestTimeout &&
		status != http.StatusConflict && status != http.StatusTooManyRequests {
		return fmt.Errorf("create bead sandbox: %w: %w", err, providers.ErrPermanent)
	}
	return fmt.Errorf("create bead sandbox: %w", err)
}

func replacementCreateKey(staleID string) string {
	return "replacement-" + staleID
}

func (p *provider) deleteRejectedSandbox(ctx context.Context, id string, cause error) error {
	if err := p.api.DeleteSandbox(ctx, id); err != nil {
		return fmt.Errorf("%w: delete rejected bead sandbox: %w", cause, err)
	}
	return fmt.Errorf("%w: %w", cause, providers.ErrPermanent)
}

func lockedLauncherArgs(lockPath string, command []string) []string {
	return append([]string{"/bin/sh", "-c", launcherGuard, daemonProcessTag, lockPath, launcherConfirmation}, command...)
}

func (p *provider) InspectMachine(
	ctx context.Context,
	installationID, machineID uuid.UUID,
	_ executionstore.MachineProvisioningConfig,
	providerResourceID string,
) (string, bool, error) {
	metadata, err := ownershipMetadata(installationID, machineID)
	if err != nil {
		return "", false, err
	}
	var target sandbox
	if providerResourceID == "" {
		owned, err := p.api.FindSandboxes(ctx, metadata)
		if err != nil || len(owned) == 0 {
			return "", false, err
		}
		if len(owned) > 1 {
			return "", false, errors.New("multiple bead sandboxes have the same Omnara ownership")
		}
		target = owned[0]
	} else {
		var found bool
		target, found, err = p.api.GetSandbox(ctx, providerResourceID)
		if err != nil || !found {
			return "", false, err
		}
	}
	if target.SandboxID == "" || (providerResourceID != "" && target.SandboxID != providerResourceID) ||
		!ownedBy(target, metadata) {
		return "", false, fmt.Errorf("bead sandbox %q does not have the expected ownership metadata", target.SandboxID)
	}
	return target.SandboxID, true, nil
}

func (p *provider) DeleteMachine(
	ctx context.Context,
	installationID, machineID uuid.UUID,
	machineProvisioning executionstore.MachineProvisioningConfig,
	providerResourceID string,
) error {
	if providerResourceID == "" {
		return errors.New("provider resource id is required")
	}
	resourceID, found, err := p.InspectMachine(ctx, installationID, machineID, machineProvisioning, providerResourceID)
	if err != nil {
		return err
	}
	if !found {
		// A lifecycle request can briefly hide a resource by ID before its outcome is known.
		resourceID, found, err = p.InspectMachine(ctx, installationID, machineID, machineProvisioning, "")
		if err != nil || !found {
			return err
		}
	}
	return p.api.DeleteSandbox(ctx, resourceID)
}

func (p *provider) CheckConnection(ctx context.Context, _ executionstore.MachineProvisioningConfig) error {
	_, err := p.api.FindSandboxes(ctx, nil)
	return err
}

func ownershipMetadata(installationID, machineID uuid.UUID) (map[string]string, error) {
	if installationID == uuid.Nil || machineID == uuid.Nil {
		return nil, errors.New("installation and machine ids are required")
	}
	installationOwner, err := publicid.Encode(publicid.KindInstallation, installationID)
	if err != nil {
		return nil, err
	}
	machineOwner, err := publicid.Encode(publicid.KindMachine, machineID)
	if err != nil {
		return nil, err
	}
	allocation, err := providers.MachineAllocationName(installationID, machineID)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		installationLabel: installationOwner, machineLabel: machineOwner, allocationLabel: allocation,
	}, nil
}

func ownedBy(target sandbox, metadata map[string]string) bool {
	return target.Metadata[installationLabel] == metadata[installationLabel] &&
		target.Metadata[machineLabel] == metadata[machineLabel] &&
		target.Metadata[allocationLabel] == metadata[allocationLabel]
}

var _ providers.MachineWaker = (*provider)(nil)

func (p *provider) WakeMachine(ctx context.Context, input providers.WakeMachineInput) error {
	if input.ProviderResourceID == "" {
		return errors.New("provider resource id is required")
	}
	current, found, err := p.api.GetSandbox(ctx, input.ProviderResourceID)
	if err != nil {
		return err
	}
	if !found {
		return errors.New("bead sandbox not found")
	}
	if current.SandboxID != input.ProviderResourceID {
		return errors.New("bead sandbox id does not match the wake request")
	}
	if current.State == sandboxStateRunning {
		return nil
	}
	connected, err := p.api.ConnectSandbox(ctx, current.SandboxID)
	if err == nil && connected.SandboxID != current.SandboxID {
		return errors.New("bead connect returned a different sandbox id")
	}
	return err
}
