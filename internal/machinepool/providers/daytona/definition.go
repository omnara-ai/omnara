package daytona

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strings"

	"github.com/omnara-ai/omnara/internal/machinepool/provideroptions"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

const apiBaseURL = "https://app.daytona.io/api"

type providerConfig struct {
	APIBaseURL       string   `json:"api_base_url,omitempty"`
	OutboundProxyURL string   `json:"outbound_proxy_url,omitempty"`
	AllowedSnapshots []string `json:"allowed_snapshots,omitempty"`
	AllowedTargets   []string `json:"allowed_targets,omitempty"`
}

type providerOptions struct {
	Snapshot      string `json:"snapshot"`
	Target        string `json:"target"`
	StartupScript string `json:"startup_script"`
}

type Definition struct{}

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

func newProvider(
	raw json.RawMessage,
	runtimeConfig providers.RuntimeConfig,
) (*provider, error) {
	config, err := parseProviderConfig(raw)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(runtimeConfig.ProviderAuthToken) == "" {
		return nil, errors.New("daytona provider auth token is required")
	}
	return &provider{
		api: newRESTClient(
			config.APIBaseURL,
			runtimeConfig.ProviderAuthToken,
			providers.ObserveHTTPClient(runtimeConfig.HTTPClient, runtimeConfig.HTTPRecorder, providers.Daytona),
		),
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

func (definition Definition) ValidatePool(
	policy executionstore.MachinePoolProviderPolicy,
) error {
	if err := providers.ValidateMachinePoolResourcePolicy(
		providers.Daytona, policy, definition.ResourcePolicy(),
	); err != nil {
		return err
	}
	defaultOptions, err := parseProviderOptions(policy.DefaultProvisioning.ProviderOptions)
	if err != nil {
		return err
	}
	parsedProviderConfig, err := parseProviderConfig(policy.ProviderConfig)
	if err != nil {
		return err
	}
	if err := providers.ValidateAllowedValue(
		"daytona snapshot",
		"allowed_snapshots",
		defaultOptions.Snapshot,
		parsedProviderConfig.AllowedSnapshots,
		defaultOptions.Snapshot,
	); err != nil {
		return err
	}
	return providers.ValidateAllowedValue(
		"daytona target",
		"allowed_targets",
		defaultOptions.Target,
		parsedProviderConfig.AllowedTargets,
		defaultOptions.Target,
	)
}

func (definition Definition) ValidateMachineProvisioning(
	policy executionstore.MachinePoolProviderPolicy,
	machineProvisioning executionstore.MachineProvisioningConfig,
) error {
	if err := definition.ValidatePool(policy); err != nil {
		return err
	}
	if err := providers.ValidateMachineProvisioningResourcePolicy(
		providers.Daytona,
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
	parsedProviderConfig, err := parseProviderConfig(policy.ProviderConfig)
	if err != nil {
		return err
	}
	if err := providers.ValidateAllowedValue(
		"daytona snapshot",
		"allowed_snapshots",
		machineOptions.Snapshot,
		parsedProviderConfig.AllowedSnapshots,
		defaultOptions.Snapshot,
	); err != nil {
		return err
	}
	return providers.ValidateAllowedValue(
		"daytona target",
		"allowed_targets",
		machineOptions.Target,
		parsedProviderConfig.AllowedTargets,
		defaultOptions.Target,
	)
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
		return providerConfig{}, fmt.Errorf("decode daytona provider config: %w", err)
	}
	config.APIBaseURL = strings.TrimSpace(config.APIBaseURL)
	if config.APIBaseURL == "" {
		config.APIBaseURL = apiBaseURL
	}
	normalizedBaseURL, err := normalizeAPIBaseURL(config.APIBaseURL)
	if err != nil {
		return providerConfig{}, err
	}
	config.APIBaseURL = normalizedBaseURL
	config.OutboundProxyURL = strings.TrimSpace(config.OutboundProxyURL)
	if err := validateOutboundProxyURL(config.OutboundProxyURL); err != nil {
		return providerConfig{}, err
	}
	config.AllowedSnapshots, err = providers.NormalizeAllowlist(
		"daytona provider config allowed_snapshots",
		config.AllowedSnapshots,
		validateIdentifier,
	)
	if err != nil {
		return providerConfig{}, err
	}
	config.AllowedTargets, err = providers.NormalizeAllowlist(
		"daytona provider config allowed_targets",
		config.AllowedTargets,
		validateIdentifier,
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
		return providerOptions{}, errors.New("daytona machine config requires positive cpu")
	}
	if machineProvisioning.MemoryMB == nil || *machineProvisioning.MemoryMB <= 0 {
		return providerOptions{}, errors.New("daytona machine config requires positive memory_mb")
	}
	return parseProviderOptions(machineProvisioning.ProviderOptions)
}

func parseProviderOptions(
	rawOptions map[string]json.RawMessage,
) (providerOptions, error) {
	if rawOptions == nil {
		return providerOptions{}, errors.New("daytona machine config requires provider_options")
	}
	var options providerOptions
	if err := providers.DecodeStringOptions(
		rawOptions,
		"daytona provider_options",
		map[string]*string{
			"snapshot":       &options.Snapshot,
			"target":         &options.Target,
			"startup_script": &options.StartupScript,
		},
	); err != nil {
		return providerOptions{}, err
	}
	options.Snapshot = strings.TrimSpace(options.Snapshot)
	if err := validateIdentifier(options.Snapshot); err != nil {
		return providerOptions{}, fmt.Errorf("daytona machine config snapshot: %w", err)
	}
	options.Target = strings.TrimSpace(options.Target)
	if err := validateIdentifier(options.Target); err != nil {
		return providerOptions{}, fmt.Errorf("daytona machine config target: %w", err)
	}
	if err := providers.ValidateManagedStartupScript("daytona machine config", options.StartupScript); err != nil {
		return providerOptions{}, err
	}
	return options, nil
}

func validateIdentifier(value string) error {
	if value == "" {
		return errors.New("value must be non-empty")
	}
	if value == "*" {
		return errors.New(`value must not be "*"`)
	}
	if len(value) > 255 || strings.ContainsRune(value, 0) {
		return errors.New("value is invalid")
	}
	return nil
}

func validateOutboundProxyURL(raw string) error {
	if raw == "" {
		return nil
	}
	proxy, err := url.Parse(raw)
	if err != nil || (proxy.Scheme != "https" && proxy.Scheme != "http") || proxy.Hostname() == "" ||
		strings.HasSuffix(proxy.Host, ":") || ssrf.URLPort(proxy) == 0 {
		return errors.New(
			"daytona provider config outbound_proxy_url must be an HTTP or HTTPS URL with a valid host and port",
		)
	}
	if proxy.User != nil || (proxy.Path != "" && proxy.Path != "/") || strings.ContainsAny(raw, "?#") {
		return errors.New(
			"daytona provider config outbound_proxy_url must not include credentials, a path, a query, or a fragment",
		)
	}
	host := ssrf.ClassifyURLHost(proxy.Hostname())
	if host.LocalDev || host.IP.IsPrivate() || host.IP.IsLinkLocalUnicast() || host.IP.IsUnspecified() ||
		strings.Contains(proxy.Hostname(), "%") {
		return errors.New("daytona provider config outbound_proxy_url must use a public proxy address")
	}
	labels := strings.Split(strings.TrimSuffix(strings.ToLower(proxy.Hostname()), "."), ".")
	if host.IP == nil && slices.ContainsFunc(labels, func(label string) bool {
		return providers.ValidateDNSLabel(label) != nil
	}) {
		return errors.New("daytona provider config outbound_proxy_url host must be a valid hostname or IP")
	}
	if len(raw) > 2048 {
		return errors.New("daytona provider config outbound_proxy_url must be at most 2048 bytes")
	}
	return nil
}

func normalizeAPIBaseURL(baseURL string) (string, error) {
	parsed, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", errors.New("daytona api base url must be an absolute URL")
	}
	if !providers.IsHTTPS(parsed) {
		return "", errors.New("daytona api base url must use https")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("daytona api base url must not include query or fragment")
	}
	return parsed.String(), nil
}

func positiveWholeNumber(value float64, what string) (int, error) {
	rounded := math.Round(value)
	if rounded <= 0 || math.Abs(value-rounded) > 0.000001 || rounded > math.MaxInt32 {
		return 0, fmt.Errorf("daytona %s must be a positive whole number", what)
	}
	return int(rounded), nil
}
