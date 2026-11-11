package bead

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/omnara-ai/omnara/internal/machinepool/provideroptions"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/outboundhttp"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

const defaultTemplate = "base"

const defaultAPIBaseURL = "https://api.bead.run"

type providerConfig struct {
	APIURL string `json:"api_url,omitempty"`
}

type providerOptions struct {
	Size          string
	StartupScript string
}

// Each bead vCPU count selects a single size, including its memory and disk.
// See https://docs.bead.run/sandbox/sizes.
var machineSizes = map[string]struct{ cpu, memoryMB int }{
	"xs":     {1, 2048},
	"small":  {2, 4096},
	"medium": {4, 8192},
	"large":  {8, 16384},
	"xlarge": {16, 32768},
}

type Definition struct{}

var _ providers.Definition = Definition{}
var _ providers.RuntimeProviderDefinition = Definition{}

func (Definition) ResourcePolicy() providers.MachineResourcePolicy {
	return providers.MachineResourcePolicy{
		CPU: providers.MachineResourceContract{
			PoolDefault:  providers.MachineResourceOptional,
			Limits:       providers.MachineResourceRequired,
			Provisioning: providers.MachineResourceProviderResolved,
		},
		MemoryMB: providers.MachineResourceContract{
			PoolDefault:  providers.MachineResourceOptional,
			Limits:       providers.MachineResourceRequired,
			Provisioning: providers.MachineResourceProviderResolved,
		},
	}
}

func (Definition) NewProvider(
	raw json.RawMessage,
	runtimeConfig providers.RuntimeConfig,
) (providers.Provider, error) {
	return newProvider(raw, runtimeConfig)
}

func (Definition) NewRuntimeProvider(
	raw json.RawMessage,
	runtimeConfig providers.RuntimeConfig,
) (providers.RuntimeProvider, error) {
	return newProvider(raw, runtimeConfig)
}

func newProvider(raw json.RawMessage, runtimeConfig providers.RuntimeConfig) (*provider, error) {
	config, err := parseProviderConfig(raw)
	if err != nil {
		return nil, err
	}
	apiKey := strings.TrimSpace(runtimeConfig.ProviderAuthToken)
	if apiKey == "" {
		return nil, errors.New("bead provider auth token is required")
	}
	client := newRESTClient(config.APIURL, apiKey, providers.ObserveHTTPClient(
		runtimeConfig.HTTPClient, runtimeConfig.HTTPRecorder, providers.Bead,
	))
	client.lifecycleClient = providers.ObserveHTTPClient(outboundhttp.NewPublicClient(outboundhttp.PublicClientOptions{
		Allowlist:                    runtimeConfig.EndpointAllowlist,
		DisableResponseHeaderTimeout: true,
		Timeout:                      provisioningTimeout,
	}), runtimeConfig.HTTPRecorder, providers.Bead)
	return &provider{
		api:          client,
		omnaraAPIURL: runtimeConfig.OmnaraAPIURL,
	}, nil
}

func (Definition) ResolveMachineProviderOptions(
	defaultOptions map[string]json.RawMessage,
	projectOptions map[string]json.RawMessage,
	agentOptions map[string]json.RawMessage,
) map[string]json.RawMessage {
	return provideroptions.Merge(defaultOptions, projectOptions, agentOptions)
}

func (definition Definition) ValidatePool(policy executionstore.MachinePoolProviderPolicy) error {
	if err := providers.ValidateMachinePoolResourcePolicy(
		providers.Bead,
		policy,
		definition.ResourcePolicy(),
	); err != nil {
		return err
	}
	if _, err := parseProviderOptions(policy.DefaultProvisioning.ProviderOptions); err != nil {
		return err
	}
	_, err := parseProviderConfig(policy.ProviderConfig)
	return err
}

func (definition Definition) ValidateMachineProvisioning(
	policy executionstore.MachinePoolProviderPolicy,
	machineProvisioning executionstore.MachineProvisioningConfig,
) error {
	if err := definition.ValidatePool(policy); err != nil {
		return err
	}
	if err := providers.ValidateMachineProvisioningResourcePolicy(
		providers.Bead,
		machineProvisioning,
		definition.ResourcePolicy(),
	); err != nil {
		return err
	}
	_, err := parseProviderOptions(machineProvisioning.ProviderOptions)
	return err
}

func (definition Definition) BuildMachineProvisioningIntent(
	policy executionstore.MachinePoolProviderPolicy,
	machineProvisioning executionstore.MachineProvisioningConfig,
) (executionstore.MachineProvisioningConfig, error) {
	if err := definition.ValidateMachineProvisioning(policy, machineProvisioning); err != nil {
		return executionstore.MachineProvisioningConfig{}, err
	}
	machineProvisioning.CPU = nil
	machineProvisioning.MemoryMB = nil
	return machineProvisioning, nil
}

func parseProviderConfig(raw json.RawMessage) (providerConfig, error) {
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage(`{}`)
	}
	var config providerConfig
	if err := providers.DecodeStrictJSON(raw, &config); err != nil {
		return providerConfig{}, fmt.Errorf("decode bead provider config: %w", err)
	}
	config.APIURL = strings.TrimRight(strings.TrimSpace(config.APIURL), "/")
	if config.APIURL == "" {
		config.APIURL = defaultAPIBaseURL
	}
	parsed, err := url.Parse(config.APIURL)
	if err != nil || parsed == nil || !providers.IsHTTPS(parsed) || parsed.Hostname() == "" ||
		parsed.User != nil || parsed.Path != "" || strings.ContainsAny(config.APIURL, "?#") {
		return providerConfig{}, errors.New(
			"bead api_url must be an absolute HTTPS URL without credentials, path, query, or fragment",
		)
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if host == "e2b.app" || strings.HasSuffix(host, ".e2b.app") {
		return providerConfig{}, errors.New("bead api_url must point to a bead API")
	}
	return config, nil
}

func parseProviderOptions(rawOptions map[string]json.RawMessage) (providerOptions, error) {
	options := providerOptions{Size: "small"}
	if err := providers.DecodeStringOptions(rawOptions, "bead provider_options", map[string]*string{
		"size": &options.Size, "startup_script": &options.StartupScript,
	}); err != nil {
		return providerOptions{}, err
	}
	options.Size = strings.TrimSpace(options.Size)
	if _, ok := machineSizes[options.Size]; !ok {
		return providerOptions{}, errors.New("bead machine config size must be xs, small, medium, large, or xlarge")
	}
	return options, providers.ValidateManagedStartupScript("bead machine config", options.StartupScript)
}
