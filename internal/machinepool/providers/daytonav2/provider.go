package daytonav2

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	daytona "go.daytona.com/sdk/v2"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

const (
	provisioningTimeout = 2 * time.Minute
	// Daytona queues a create when it has no free capacity, and fails it if the
	// sandbox has not started within createTimeout. startTimeout is longer, so
	// that provisioning sees that failure.
	createTimeout = 90 * time.Second
	startTimeout  = 100 * time.Second
	// Every sandbox needs a lifetime, and 24 hours is the longest one that all
	// Daytona plans allow.
	sandboxLifetime      = 24 * time.Hour
	discardTimeout       = 5 * time.Second
	secretDeleteInterval = 500 * time.Millisecond
	maxResponseBytes     = 8 * 1024 * 1024
	vcpusPerCore         = 2
	machineLabel         = "omnara-machine"
	daemonProcessName    = "omnara-daemon"
)

type provider struct {
	apiKey           string
	httpClient       *http.Client
	omnaraAPIURL     string
	outboundProxyURL string
}

func (p *provider) newClient() (*daytona.Client, error) {
	return daytona.New(
		daytona.WithAPIKey(p.apiKey),
		daytona.WithHTTPClient(p.httpClient),
		daytona.WithRequestTimeout(providers.HTTPClientTimeout),
		daytona.WithMaxResponseBytes(maxResponseBytes),
		daytona.WithSandboxEvents(daytona.SandboxEventsConfig{Enabled: new(false)}),
	)
}

func (*provider) ProvisioningTimeout() time.Duration {
	return provisioningTimeout
}

func (*provider) PrepareProvisioning(
	_ context.Context,
	machineProvisioning executionstore.MachineProvisioningConfig,
) (executionstore.MachineResourceFacts, error) {
	if _, err := providerOptionsFromProvisioning(machineProvisioning); err != nil {
		return executionstore.MachineResourceFacts{}, err
	}
	return executionstore.MachineResourceFacts{
		CPU:      machineProvisioning.CPU,
		MemoryMB: machineProvisioning.MemoryMB,
	}, nil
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
	options, err := providerOptionsFromProvisioning(machineProvisioning)
	if err != nil {
		return result, err
	}
	name, err := providers.MachineAllocationName(installationID, machineID)
	if err != nil {
		return result, err
	}
	env, err := providers.BuildManagedMachineEnv(p.omnaraAPIURL, machineToken, options.StartupScript, machineEnv)
	if err != nil {
		return result, err
	}
	delete(env, providers.MachineTokenEnvVar)
	client, err := p.newClient()
	if err != nil {
		return result, err
	}
	defer func() { _ = client.Close() }()
	if err := p.createMachineTokenSecret(ctx, client, name, machineToken); err != nil {
		return result, err
	}
	sandbox, err := client.Create(ctx, options.Image, p.createOptions(name, options, machineProvisioning))
	if sandbox == nil && errors.Is(err, daytona.ErrConflict) {
		// The machine has a sandbox that was created with other settings, such
		// as an outbound proxy that the pool has changed since.
		sandbox, err = existingSandbox(ctx, client, name)
	}
	if sandbox == nil {
		action := "create daytona sandbox"
		if errors.Is(err, daytona.ErrImageNotFound) {
			action = fmt.Sprintf(
				"daytona image %q was not found; build or pull it on Daytona v2 in the API key's project "+
					"(v0 snapshots are listed there but do not work yet)",
				options.Image,
			)
		}
		err = requestFailure(action, err)
		if errors.Is(err, providers.ErrPermanent) {
			err = errors.Join(err, deleteMachineTokenSecret(ctx, client, name))
		}
		return result, err
	}
	if err != nil || sandbox.State() != daytona.SandboxStateStarted {
		err = startFailure(sandbox, err)
		if deleteErr := discardSandbox(ctx, client, name, sandbox.ID()); deleteErr != nil {
			result.ProviderResourceID = sandbox.ID()
			return result, errors.Join(err, deleteErr)
		}
		return result, fmt.Errorf(
			"daytona sandbox %q was deleted because it did not start: %w: %w",
			name,
			err,
			providers.ErrResourceReplaced,
		)
	}
	result.ProviderResourceID = sandbox.ID()
	return result, startDaemon(ctx, sandbox, env)
}

func (p *provider) createOptions(
	name string,
	options providerOptions,
	machineProvisioning executionstore.MachineProvisioningConfig,
) *daytona.CreateOptions {
	cores := float64(*machineProvisioning.CPU) / vcpusPerCore
	memoryMiB := int64(*machineProvisioning.MemoryMB)
	create := &daytona.CreateOptions{
		Name:          name,
		Labels:        map[string]string{machineLabel: name},
		Region:        options.Region,
		Wait:          startTimeout,
		CreateTimeout: new(createTimeout),
		Resources: &daytona.Resources{
			CPU:          cores,
			CPUMax:       new(cores),
			MemoryMiB:    memoryMiB,
			MemoryMaxMiB: new(memoryMiB),
		},
		LifecyclePolicy: &daytona.LifecyclePolicyOptions{
			Timeout:    sandboxLifetime,
			OnTimeout:  daytona.LifecycleActionDelete,
			IdleExpiry: daytona.NoTimeout,
		},
		SecretAttachments: []daytona.SandboxSecretAttachment{{Name: name, Env: providers.MachineTokenEnvVar}},
	}
	if p.outboundProxyURL != "" {
		create.NetworkPolicy = &daytona.NetworkPolicySpec{
			OutboundProxy: &daytona.OutboundProxySpec{URL: p.outboundProxyURL},
		}
	}
	return create
}

func existingSandbox(ctx context.Context, client *daytona.Client, name string) (*daytona.Sandbox, error) {
	sandbox, found, err := findSandbox(ctx, client, name)
	if err != nil {
		return nil, err
	}
	if !found || !ownedBy(sandbox, name) {
		return nil, fmt.Errorf("sandbox %q create conflicted but the sandbox was not found", name)
	}
	return sandbox, sandbox.Wait(ctx, &daytona.WaitOptions{Timeout: startTimeout})
}

func startFailure(sandbox *daytona.Sandbox, err error) error {
	var queueTimeout *daytona.QueueTimeoutError
	switch {
	case errors.As(err, &queueTimeout):
		return fmt.Errorf("daytona had no free capacity for %s: %w", createTimeout, err)
	case err != nil:
		return err
	default:
		return fmt.Errorf("sandbox is still %s", sandbox.State())
	}
}

// discardSandbox deletes a sandbox that did not start. Otherwise it could start
// later and run unused, and Daytona would return it for every retry, even after
// it has failed. The provisioning context may be over, so this has its own.
func discardSandbox(ctx context.Context, client *daytona.Client, name, id string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardTimeout)
	defer cancel()
	if err := deleteSandbox(ctx, client, id); err != nil {
		return err
	}
	// Omnara does not call DeleteMachine for a machine without a sandbox, so the
	// secret goes here too. A retry creates it again, or uses one that is left.
	_ = deleteMachineTokenSecret(ctx, client, name)
	return nil
}

func startDaemon(ctx context.Context, sandbox *daytona.Sandbox, env map[string]string) error {
	_, err := sandbox.Process().Start(ctx, providers.ManagedBootScript(), &daytona.ProcessStartOptions{
		Name: daemonProcessName,
		Env:  env,
	})
	if err != nil && !errors.Is(err, daytona.ErrNameConflict) {
		return fmt.Errorf("start omnara daemon on daytona sandbox: %w", withResponse(err))
	}
	return nil
}

func (p *provider) createMachineTokenSecret(
	ctx context.Context,
	client *daytona.Client,
	name, machineToken string,
) error {
	host, err := providers.MachineTokenProxyHost(p.omnaraAPIURL)
	if err != nil {
		return err
	}
	_, err = client.Secrets().Set(ctx, name, machineToken, &daytona.SetSecretOptions{
		AllowedDomains: []string{host},
		IfNotExists:    true,
	})
	switch {
	case err == nil || errors.Is(err, daytona.ErrSecretAlreadyExists):
		return nil
	case errors.Is(err, daytona.ErrForbidden):
		return requestFailure(
			"daytona API key needs the write:secrets and delete:secrets permissions to inject the machine token",
			err,
		)
	default:
		return requestFailure("create daytona machine token secret", err)
	}
}

func (p *provider) InspectMachine(
	ctx context.Context,
	installationID, machineID uuid.UUID,
	_ executionstore.MachineProvisioningConfig,
	providerResourceID string,
) (string, bool, error) {
	name, err := providers.MachineAllocationName(installationID, machineID)
	if err != nil {
		return "", false, err
	}
	client, err := p.newClient()
	if err != nil {
		return "", false, err
	}
	defer func() { _ = client.Close() }()
	return inspectSandbox(ctx, client, name, providerResourceID)
}

func (p *provider) CheckConnection(ctx context.Context, _ executionstore.MachineProvisioningConfig) error {
	client, err := p.newClient()
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	_, err = client.List(ctx, &daytona.ListSandboxesOptions{Limit: 1})
	return withResponse(err)
}

func (p *provider) DeleteMachine(
	ctx context.Context,
	installationID, machineID uuid.UUID,
	_ executionstore.MachineProvisioningConfig,
	providerResourceID string,
) error {
	if providerResourceID == "" {
		return errors.New("provider resource id is required")
	}
	name, err := providers.MachineAllocationName(installationID, machineID)
	if err != nil {
		return err
	}
	client, err := p.newClient()
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	resourceID, found, err := inspectSandbox(ctx, client, name, providerResourceID)
	if err == nil && !found {
		resourceID, found, err = inspectSandbox(ctx, client, name, "")
	}
	if err != nil {
		return err
	}
	if found {
		if err := deleteSandbox(ctx, client, resourceID); err != nil {
			return err
		}
	}
	return deleteMachineTokenSecret(ctx, client, name)
}

func inspectSandbox(
	ctx context.Context,
	client *daytona.Client,
	name, providerResourceID string,
) (string, bool, error) {
	var sandbox *daytona.Sandbox
	var found bool
	var err error
	if providerResourceID == "" {
		sandbox, found, err = findSandbox(ctx, client, name)
	} else {
		sandbox, found, err = getSandbox(ctx, client, providerResourceID)
	}
	if err != nil || !found {
		return "", false, err
	}
	if state := sandbox.State(); state == daytona.SandboxStateDestroying || state == daytona.SandboxStateDestroyed {
		return "", false, nil
	}
	if !ownedBy(sandbox, name) {
		return "", false, fmt.Errorf("daytona sandbox %q does not have the expected ownership label", sandbox.ID())
	}
	return sandbox.ID(), true, nil
}

func getSandbox(ctx context.Context, client *daytona.Client, id string) (*daytona.Sandbox, bool, error) {
	sandbox, err := client.Get(ctx, id, nil)
	if errors.Is(err, daytona.ErrNotFound) {
		return nil, false, nil
	}
	return sandbox, err == nil, withResponse(err)
}

func findSandbox(ctx context.Context, client *daytona.Client, name string) (*daytona.Sandbox, bool, error) {
	sandboxes, err := client.FindByName(ctx, name, nil)
	if err != nil || len(sandboxes) == 0 {
		return nil, false, withResponse(err)
	}
	if len(sandboxes) > 1 {
		return nil, false, fmt.Errorf("multiple daytona sandboxes are named %q", name)
	}
	return sandboxes[0], true, nil
}

func ownedBy(sandbox *daytona.Sandbox, name string) bool {
	info := sandbox.Info()
	return info.Name == name && info.Labels[machineLabel] == name
}

func deleteSandbox(ctx context.Context, client *daytona.Client, id string) error {
	err := client.Delete(ctx, id, &daytona.LifecycleWaitOptions{Timeout: daytona.NoWait})
	if err != nil && !errors.Is(err, daytona.ErrNotFound) {
		return fmt.Errorf("delete daytona sandbox %q: %w", id, withResponse(err))
	}
	return nil
}

// deleteMachineTokenSecret also confirms the deletion of the machine's sandbox:
// Daytona refuses to delete a secret until every sandbox that uses it is gone.
func deleteMachineTokenSecret(ctx context.Context, client *daytona.Client, name string) error {
	for {
		err := client.Secrets().Delete(ctx, name)
		if err == nil || errors.Is(err, daytona.ErrNotFound) || errors.Is(err, daytona.ErrForbidden) {
			return nil
		}
		err = fmt.Errorf("delete daytona machine token secret: %w", withResponse(err))
		if !errors.Is(err, daytona.ErrConflict) {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(secretDeleteInterval):
		}
	}
}

// requestFailure marks a request that Daytona refused as permanent, because a
// retry cannot fix it. LIMIT_EXCEEDED is such a refusal, unlike other 429s.
func requestFailure(action string, err error) error {
	err = fmt.Errorf("%s: %w", action, withResponse(err))
	status, ok := providers.HTTPStatus(err)
	refused := ok && status >= 400 && status < 500 && status != http.StatusRequestTimeout &&
		status != http.StatusConflict && status != http.StatusTooManyRequests
	if refused || errors.Is(err, daytona.ErrLimitExceeded) {
		return fmt.Errorf("%w: %w", err, providers.ErrPermanent)
	}
	return err
}

func withResponse(err error) error {
	var apiErr *daytona.Error
	if !errors.As(err, &apiErr) || apiErr.StatusCode == 0 || apiErr.Source == daytona.SourceSDK {
		return err
	}
	header := http.Header{}
	if apiErr.RetryAfter > 0 {
		header.Set("Retry-After", strconv.FormatInt(int64((apiErr.RetryAfter+time.Second-1)/time.Second), 10))
	}
	return providers.WithResponse(err, providers.HTTPResponse{StatusCode: apiErr.StatusCode, Header: header})
}
