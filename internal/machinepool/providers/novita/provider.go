package novita

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/livetunnel"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

const (
	provisioningTimeout  = time.Minute
	createTimeoutSeconds = 300
	maxTimeoutSeconds    = 30 * 24 * 60 * 60
	daemonProcessTag     = "omnara-daemon"
	launcherLockPath     = "/tmp/omnara-launcher.lock"
	proxyCAProfilePath   = "/etc/profile.d/sandbox-proxy-root-ca.sh"
	installationLabel    = "omnara-installation"
	machineLabel         = "omnara-machine"
	longRunningLabel     = "long_running"
)

var errTemplateNotFound = errors.New("not found among your team's templates or Novita's public templates")

type provider struct {
	api             apiClient
	omnaraAPIURL    string
	createAttempted bool
}

func (*provider) ProvisioningTimeout() time.Duration {
	return provisioningTimeout
}

func (p *provider) PrepareProvisioning(
	ctx context.Context,
	machineProvisioning executionstore.MachineProvisioningConfig,
) (executionstore.MachineResourceFacts, error) {
	options, err := parseProviderOptions(machineProvisioning.ProviderOptions)
	if err != nil {
		return executionstore.MachineResourceFacts{}, err
	}
	if machineProvisioning.CPU != nil && machineProvisioning.MemoryMB != nil {
		return executionstore.MachineResourceFacts{
			CPU:      machineProvisioning.CPU,
			MemoryMB: machineProvisioning.MemoryMB,
		}, nil
	}
	resolved, err := p.findTemplate(ctx, options.Template)
	if err != nil {
		return executionstore.MachineResourceFacts{}, fmt.Errorf("find novita template %q: %w", options.Template, err)
	}
	cpu, memoryMB := resolved.size()
	if cpu <= 0 || memoryMB <= 0 {
		return executionstore.MachineResourceFacts{}, fmt.Errorf("novita template %q has no ready build", options.Template)
	}
	return executionstore.MachineResourceFacts{CPU: &cpu, MemoryMB: &memoryMB}, nil
}

func (p *provider) findTemplate(ctx context.Context, ref string) (template, error) {
	templateID, err := p.resolveTemplateID(ctx, ref)
	if err != nil {
		return template{}, err
	}
	resolved, err := p.api.GetTemplate(ctx, templateID)
	switch {
	case err == nil:
		return resolved, nil
	case isNotFound(err):
		return template{}, errTemplateNotFound
	case transientAPIError(err):
		return template{}, fmt.Errorf("%w: %w", storeerr.ErrMachineProviderUnavailable, err)
	default:
		return template{}, err
	}
}

func (p *provider) resolveTemplateID(ctx context.Context, ref string) (string, error) {
	templateID, err := p.api.ResolveTemplateAlias(ctx, ref)
	switch {
	case err == nil && templateID != "":
		return templateID, nil
	case err == nil, isNotFound(err), apiStatusCode(err) == http.StatusForbidden:
		return ref, nil
	case transientAPIError(err):
		return "", fmt.Errorf("%w: %w", storeerr.ErrMachineProviderUnavailable, err)
	default:
		return "", err
	}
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
	firstAttempt bool,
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
	host, err := providers.MachineTokenProxyHost(p.omnaraAPIURL)
	if err != nil {
		return result, err
	}
	env, err := providers.BuildManagedMachineEnv(p.omnaraAPIURL, machineToken, options.StartupScript, machineEnv)
	if err != nil {
		return result, err
	}
	delete(env, providers.MachineTokenEnvVar)
	env[providers.ManagedBootstrapScriptEnvVar] = providers.ManagedBootScriptPayload()
	if firstAttempt && !p.createAttempted {
		secretName, err := providers.MachineAllocationName(installationID, machineID)
		if err != nil {
			return result, err
		}
		if err := p.createMachineTokenSecret(ctx, secretName, host, machineToken); err != nil {
			return result, err
		}
		p.createAttempted = true
		createMetadata := maps.Clone(metadata)
		createMetadata[longRunningLabel] = "true"
		bindings := map[string]string{providers.MachineTokenEnvVar: secretName}
		for _, secret := range livetunnel.Secrets(host) {
			bindings[secret.Env] = secret.Name
		}
		created, err := p.api.CreateSandbox(ctx, createSandboxRequest{
			TemplateID: options.Template,
			Timeout:    createTimeoutSeconds,
			Secure:     true,
			Metadata:   createMetadata,
			Secrets:    bindings,
			Network:    networkConfig{AllowPublicTraffic: false},
		})
		if err != nil {
			status := apiStatusCode(err)
			retryable := status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable || isDialError(err)
			rejected := !retryable && status >= 400 && status < 500 && status != http.StatusRequestTimeout
			if retryable || rejected {
				err = errors.Join(err, p.api.DeleteSecret(ctx, secretName))
			}
			if retryable {
				p.createAttempted = false
			}
			if rejected {
				return result, fmt.Errorf("create novita sandbox: %w: %w", err, providers.ErrPermanent)
			}
			return result, fmt.Errorf("create novita sandbox: %w", err)
		}
		result.ProviderResourceID = created.SandboxID
	} else {
		id, found, err := p.InspectMachine(ctx, installationID, machineID, machineProvisioning, "")
		if err != nil {
			return result, err
		}
		if !found {
			return result, errors.New(
				"novita create outcome is unknown; waiting to discover the existing sandbox instead of creating a duplicate",
			)
		}
		result.ProviderResourceID = id
	}
	if result.ProviderResourceID == "" {
		return providers.ProvisionMachineResult{}, errors.New("novita sandbox is missing its id")
	}
	target, found, err := p.api.GetSandbox(ctx, result.ProviderResourceID)
	if err != nil {
		return result, err
	}
	if !found {
		return result, fmt.Errorf("novita sandbox %q was not found", result.ProviderResourceID)
	}
	if !ownedBy(target, metadata) {
		return result, fmt.Errorf("novita sandbox %q does not have the expected ownership metadata", target.SandboxID)
	}
	if machineProvisioning.CPU == nil || machineProvisioning.MemoryMB == nil ||
		target.CPUCount != *machineProvisioning.CPU || target.MemoryMB != *machineProvisioning.MemoryMB {
		return result, fmt.Errorf(
			"novita sandbox %q has cpu=%d memory_mb=%d, not the resolved machine size: %w",
			target.SandboxID,
			target.CPUCount,
			target.MemoryMB,
			providers.ErrPermanent,
		)
	}
	if err := p.api.ExtendTimeout(ctx, target.SandboxID, maxTimeoutSeconds); err != nil {
		return result, err
	}
	processes, err := p.api.ListProcesses(ctx, target)
	if err != nil {
		return result, err
	}
	if slices.ContainsFunc(processes, func(current process) bool { return current.Tag == daemonProcessTag }) {
		return result, nil
	}
	launcher := daemonLauncherArgs()
	return result, p.api.StartProcess(ctx, target, startProcessRequest{
		Process: processConfig{Cmd: launcher[0], Args: launcher[1:], Envs: env},
		Tag:     daemonProcessTag,
		Stdin:   false,
	})
}

func daemonLauncherArgs() []string {
	args := providers.ManagedDaemonLauncherArgs()
	args[2] = proxyCATrust(proxyCAProfilePath) + launcherGuard(launcherLockPath) + args[2]
	return args
}

func proxyCATrust(profilePath string) string {
	return "[ -r " + profilePath + " ]&&. " + profilePath + ";"
}

func launcherGuard(lockPath string) string {
	return "l=" + lockPath + `;n=0;while ! ln -s $$ "$l.$n" 2>/dev/null;do p=$(readlink "$l.$n" 2>/dev/null)||exit 1;` +
		`kill -0 "$p" 2>/dev/null&&exit 0;n=$((n+1));done;`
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
			return "", false, errors.New("multiple novita sandboxes have the same Omnara ownership")
		}
		target = owned[0]
	} else {
		var found bool
		target, found, err = p.api.GetSandbox(ctx, providerResourceID)
		if err != nil || !found {
			return "", false, err
		}
	}
	if target.SandboxID == "" || !ownedBy(target, metadata) {
		return "", false, fmt.Errorf("novita sandbox %q does not have the expected ownership metadata", target.SandboxID)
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
	if found {
		if err := p.api.DeleteSandbox(ctx, resourceID); err != nil {
			return err
		}
	}
	secretName, err := providers.MachineAllocationName(installationID, machineID)
	if err != nil {
		return err
	}
	return p.api.DeleteSecret(ctx, secretName)
}

func (p *provider) createMachineTokenSecret(ctx context.Context, name, host, machineToken string) error {
	err := p.api.CreateSecret(ctx, createSecretRequest{Name: name, Value: machineToken, Hosts: []string{host}})
	status := apiStatusCode(err)
	switch {
	case err == nil || isConflict(err):
		return nil
	case status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests:
		return fmt.Errorf("create novita machine token secret: %w: %w", err, providers.ErrPermanent)
	default:
		return fmt.Errorf("create novita machine token secret: %w", err)
	}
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
	return map[string]string{installationLabel: installationOwner, machineLabel: machineOwner}, nil
}

func ownedBy(target sandbox, metadata map[string]string) bool {
	return target.Metadata[installationLabel] == metadata[installationLabel] &&
		target.Metadata[machineLabel] == metadata[machineLabel]
}
