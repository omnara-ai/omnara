package daytonav2

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/omnara-ai/omnara/internal/machinepool/provideroptions"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/outboundhttp"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

// Daytona holds a request open while a sandbox waits for capacity, so the
// default response header timeout would cut it off.
var lifecycleHTTPClient = outboundhttp.NewPublicClient(outboundhttp.PublicClientOptions{
	DisableResponseHeaderTimeout: true,
})

var imagePattern = regexp.MustCompile(`^[a-zA-Z0-9_-][a-zA-Z0-9._-]{0,127}$`)

type providerConfig struct {
	OutboundProxyURL string   `json:"outbound_proxy_url,omitempty"`
	AllowedImages    []string `json:"allowed_images,omitempty"`
	AllowedRegions   []string `json:"allowed_regions,omitempty"`
}

type providerOptions struct {
	Image         string `json:"image,omitempty"`
	Region        string `json:"region,omitempty"`
	StartupScript string `json:"startup_script,omitempty"`
}

type Definition struct{}

var _ providers.Definition = Definition{}
var _ providers.RuntimeProviderDefinition = Definition{}

func (Definition) ResourcePolicy() providers.MachineResourcePolicy {
	return providers.MachineResourcePolicy{
		CPU: providers.MachineResourceContract{
			PoolDefault:  providers.MachineResourceRequired,
			Limits:       providers.MachineResourceRequired,
			Provisioning: providers.MachineResourceConfigured,
		},
		MemoryMB: providers.MachineResourceContract{
			PoolDefault:  providers.MachineResourceRequired,
			Limits:       providers.MachineResourceRequired,
			Provisioning: providers.MachineResourceConfigured,
		},
	}
}

func (Definition) NewProvider(
	raw json.RawMessage,
	runtimeConfig providers.RuntimeConfig,
) (providers.Provider, error) {
	return newProvider(raw, runtimeConfig, lifecycleHTTPClient)
}

func (Definition) NewRuntimeProvider(
	raw json.RawMessage,
	runtimeConfig providers.RuntimeConfig,
) (providers.RuntimeProvider, error) {
	return newProvider(raw, runtimeConfig, lifecycleHTTPClient)
}

func newProvider(
	raw json.RawMessage,
	runtimeConfig providers.RuntimeConfig,
	httpClient *http.Client,
) (*provider, error) {
	config, err := parseProviderConfig(raw)
	if err != nil {
		return nil, err
	}
	apiKey := strings.TrimSpace(runtimeConfig.ProviderAuthToken)
	if apiKey == "" {
		return nil, errors.New("daytona-v2 provider auth token is required")
	}
	return &provider{
		apiKey:           apiKey,
		httpClient:       providers.ObserveHTTPClient(httpClient, runtimeConfig.HTTPRecorder, providers.DaytonaV2),
		omnaraAPIURL:     runtimeConfig.OmnaraAPIURL,
		outboundProxyURL: config.OutboundProxyURL,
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
		providers.DaytonaV2, policy, definition.ResourcePolicy(),
	); err != nil {
		return err
	}
	defaultOptions, err := parseProviderOptions(policy.DefaultProvisioning.ProviderOptions)
	if err != nil {
		return err
	}
	config, err := parseProviderConfig(policy.ProviderConfig)
	if err != nil {
		return err
	}
	return validateAllowedOptions(defaultOptions, defaultOptions, config)
}

func (definition Definition) ValidateMachineProvisioning(
	policy executionstore.MachinePoolProviderPolicy,
	machineProvisioning executionstore.MachineProvisioningConfig,
) error {
	if err := definition.ValidatePool(policy); err != nil {
		return err
	}
	if err := providers.ValidateMachineProvisioningResourcePolicy(
		providers.DaytonaV2,
		machineProvisioning,
		definition.ResourcePolicy(),
	); err != nil {
		return err
	}
	defaultOptions, err := parseProviderOptions(policy.DefaultProvisioning.ProviderOptions)
	if err != nil {
		return err
	}
	machineOptions, err := parseProviderOptions(machineProvisioning.ProviderOptions)
	if err != nil {
		return err
	}
	config, err := parseProviderConfig(policy.ProviderConfig)
	if err != nil {
		return err
	}
	return validateAllowedOptions(machineOptions, defaultOptions, config)
}

func (definition Definition) BuildMachineProvisioningIntent(
	policy executionstore.MachinePoolProviderPolicy,
	machineProvisioning executionstore.MachineProvisioningConfig,
) (executionstore.MachineProvisioningConfig, error) {
	if err := definition.ValidateMachineProvisioning(policy, machineProvisioning); err != nil {
		return executionstore.MachineProvisioningConfig{}, err
	}
	return machineProvisioning, nil
}

func validateAllowedOptions(options, defaultOptions providerOptions, config providerConfig) error {
	if options.Image != "" {
		if err := providers.ValidateAllowedValue(
			"daytona-v2 image",
			"allowed_images",
			options.Image,
			config.AllowedImages,
			defaultOptions.Image,
		); err != nil {
			return err
		}
	}
	err := providers.ValidateAllowedValue(
		"daytona-v2 region",
		"allowed_regions",
		options.Region,
		config.AllowedRegions,
		defaultOptions.Region,
	)
	if err != nil && options.Region == "" {
		return errors.New("daytona-v2 default region placement is not allowed by provider_config.allowed_regions")
	}
	return err
}

func parseProviderConfig(raw json.RawMessage) (providerConfig, error) {
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage(`{}`)
	}
	var config providerConfig
	if err := providers.DecodeStrictJSON(raw, &config); err != nil {
		return providerConfig{}, fmt.Errorf("decode daytona-v2 provider config: %w", err)
	}
	config.OutboundProxyURL = strings.TrimSpace(config.OutboundProxyURL)
	if err := providers.ValidateOutboundProxyURL(
		"daytona-v2 provider config outbound_proxy_url",
		config.OutboundProxyURL,
	); err != nil {
		return providerConfig{}, err
	}
	var err error
	config.AllowedImages, err = providers.NormalizeAllowlist(
		"daytona-v2 provider config allowed_images",
		config.AllowedImages,
		validateImage,
	)
	if err != nil {
		return providerConfig{}, err
	}
	config.AllowedRegions, err = providers.NormalizeAllowlist(
		"daytona-v2 provider config allowed_regions",
		config.AllowedRegions,
		validateRegion,
	)
	if err != nil {
		return providerConfig{}, err
	}
	return config, nil
}

func providerOptionsFromProvisioning(
	machineProvisioning executionstore.MachineProvisioningConfig,
) (providerOptions, error) {
	if machineProvisioning.CPU == nil || *machineProvisioning.CPU <= 0 {
		return providerOptions{}, errors.New("daytona-v2 machine config requires positive cpu")
	}
	if machineProvisioning.MemoryMB == nil || *machineProvisioning.MemoryMB <= 0 {
		return providerOptions{}, errors.New("daytona-v2 machine config requires positive memory_mb")
	}
	return parseProviderOptions(machineProvisioning.ProviderOptions)
}

func parseProviderOptions(rawOptions map[string]json.RawMessage) (providerOptions, error) {
	var options providerOptions
	if err := providers.DecodeStringOptions(
		rawOptions,
		"daytona-v2 provider_options",
		map[string]*string{
			"image":          &options.Image,
			"region":         &options.Region,
			"startup_script": &options.StartupScript,
		},
	); err != nil {
		return providerOptions{}, err
	}
	options.Image = strings.TrimSpace(options.Image)
	if options.Image != "" {
		if err := validateImage(options.Image); err != nil {
			return providerOptions{}, fmt.Errorf("daytona-v2 machine config image: %w", err)
		}
	}
	options.Region = strings.TrimSpace(options.Region)
	if options.Region != "" {
		if err := validateRegion(options.Region); err != nil {
			return providerOptions{}, fmt.Errorf("daytona-v2 machine config region: %w", err)
		}
	}
	if err := providers.ValidateManagedStartupScript("daytona-v2 machine config", options.StartupScript); err != nil {
		return providerOptions{}, err
	}
	return options, nil
}

func validateImage(value string) error {
	if !imagePattern.MatchString(value) {
		return fmt.Errorf(
			"%q must be the name or ID of an image in your Daytona project, not a registry reference",
			value,
		)
	}
	return nil
}

func validateRegion(value string) error {
	if value == "" || value == "*" || len(value) > 255 || strings.ContainsAny(value, " \t\r\n\x00") {
		return fmt.Errorf("%q must be a Daytona region ID", value)
	}
	return nil
}
