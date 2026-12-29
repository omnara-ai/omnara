package kubernetes

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/omnara-ai/omnara/internal/machinepool/provideroptions"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

const defaultNamespace = "omnara-machines"

var runtimeClassPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

type providerConfig struct {
	APIBaseURL       string   `json:"api_base_url"`
	Namespace        string   `json:"namespace,omitempty"`
	RuntimeClassName string   `json:"runtime_class_name,omitempty"`
	AllowedImages    []string `json:"allowed_images,omitempty"`
}

type providerCredential struct {
	CA    string `json:"ca"`
	Token string `json:"token"`
}

type providerOptions struct {
	Image         string `json:"image"`
	StartupScript string `json:"startup_script,omitempty"`
	DiskSizeGB    int    `json:"disk_size_gb,omitempty"`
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
	tlsConfig, token, err := parseProviderCredential(runtimeConfig.ProviderAuthToken)
	if err != nil {
		return nil, err
	}
	httpClient := providers.ObserveHTTPClient(
		providers.NewTLSHTTPClient(runtimeConfig.EndpointAllowlist, tlsConfig),
		runtimeConfig.HTTPRecorder,
		providers.Kubernetes,
	)
	return &provider{
		api: &restClient{
			baseURL:    config.APIBaseURL,
			namespace:  config.Namespace,
			token:      token,
			httpClient: httpClient,
		},
		runtimeClassName: config.RuntimeClassName,
		omnaraAPIURL:     runtimeConfig.OmnaraAPIURL,
	}, nil
}

func parseProviderConfig(raw json.RawMessage) (providerConfig, error) {
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage(`{}`)
	}
	var config providerConfig
	if err := providers.DecodeStrictJSON(raw, &config); err != nil {
		return providerConfig{}, fmt.Errorf("decode kubernetes provider config: %w", err)
	}
	var err error
	config.APIBaseURL, err = normalizeAPIBaseURL(strings.TrimSpace(config.APIBaseURL))
	if err != nil {
		return providerConfig{}, err
	}
	config.Namespace = strings.TrimSpace(config.Namespace)
	if config.Namespace == "" {
		config.Namespace = defaultNamespace
	}
	if err := providers.ValidateDNSLabel(config.Namespace); err != nil {
		return providerConfig{}, fmt.Errorf("kubernetes provider config namespace: %w", err)
	}
	config.RuntimeClassName = strings.TrimSpace(config.RuntimeClassName)
	if config.RuntimeClassName != "" &&
		(len(config.RuntimeClassName) > 253 || !runtimeClassPattern.MatchString(config.RuntimeClassName)) {
		return providerConfig{}, errors.New(
			"kubernetes provider config runtime_class_name must be a runtime class name such as gvisor",
		)
	}
	config.AllowedImages, err = providers.NormalizeAllowlist(
		"kubernetes provider config allowed_images",
		config.AllowedImages,
		providers.ValidateImageRef,
	)
	if err != nil {
		return providerConfig{}, err
	}
	return config, nil
}

func normalizeAPIBaseURL(baseURL string) (string, error) {
	if baseURL == "" {
		return "", errors.New("kubernetes provider config requires api_base_url, such as https://192.0.2.1:6443")
	}
	parsed, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", errors.New("kubernetes api base url must be an absolute URL")
	}
	if !providers.IsHTTPS(parsed) {
		return "", errors.New("kubernetes api base url must use https")
	}
	if parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return "", errors.New("kubernetes api base url must not include credentials, a path, query, or fragment")
	}
	return parsed.String(), nil
}

func parseProviderCredential(raw string) (*tls.Config, string, error) {
	const format = `kubernetes credentials must be JSON like ` +
		`{"ca":"-----BEGIN CERTIFICATE-----...","token":"..."}` +
		` with the cluster CA certificate and a ServiceAccount bearer token`
	if strings.TrimSpace(raw) == "" {
		return nil, "", errors.New("kubernetes provider credentials are required")
	}
	var credential providerCredential
	if err := providers.DecodeStrictJSON(json.RawMessage(raw), &credential); err != nil {
		return nil, "", errors.New(format)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(credential.CA)) {
		return nil, "", errors.New("kubernetes credentials ca must be a PEM certificate")
	}
	token := strings.TrimSpace(credential.Token)
	if token == "" {
		return nil, "", errors.New("kubernetes credentials token must be a ServiceAccount bearer token")
	}
	return &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}, token, nil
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
		providers.Kubernetes, policy, definition.ResourcePolicy(),
	); err != nil {
		return err
	}
	defaultOptions, err := providerOptionsFromProvisioning(policy.DefaultProvisioning)
	if err != nil {
		return err
	}
	config, err := parseProviderConfig(policy.ProviderConfig)
	if err != nil {
		return err
	}
	return providers.ValidateAllowedValue(
		"kubernetes image",
		"allowed_images",
		defaultOptions.Image,
		config.AllowedImages,
		defaultOptions.Image,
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
		providers.Kubernetes,
		machineProvisioning,
		definition.ResourcePolicy(),
	); err != nil {
		return err
	}
	defaultOptions, err := providerOptionsFromProvisioning(policy.DefaultProvisioning)
	if err != nil {
		return err
	}
	machineOptions, err := providerOptionsFromProvisioning(machineProvisioning)
	if err != nil {
		return err
	}
	config, err := parseProviderConfig(policy.ProviderConfig)
	if err != nil {
		return err
	}
	return providers.ValidateAllowedValue(
		"kubernetes image",
		"allowed_images",
		machineOptions.Image,
		config.AllowedImages,
		defaultOptions.Image,
	)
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

func providerOptionsFromProvisioning(
	machineProvisioning executionstore.MachineProvisioningConfig,
) (providerOptions, error) {
	if machineProvisioning.CPU == nil || *machineProvisioning.CPU <= 0 {
		return providerOptions{}, errors.New("kubernetes machine config requires positive cpu")
	}
	if machineProvisioning.MemoryMB == nil || *machineProvisioning.MemoryMB <= 0 {
		return providerOptions{}, errors.New("kubernetes machine config requires positive memory_mb")
	}
	return parseProviderOptions(machineProvisioning.ProviderOptions)
}

func parseProviderOptions(rawOptions map[string]json.RawMessage) (providerOptions, error) {
	if rawOptions == nil {
		return providerOptions{}, errors.New("kubernetes machine config requires provider_options")
	}
	raw, err := json.Marshal(rawOptions)
	if err != nil {
		return providerOptions{}, fmt.Errorf("encode kubernetes provider_options: %w", err)
	}
	var options providerOptions
	if err := providers.DecodeStrictJSON(raw, &options); err != nil {
		return providerOptions{}, fmt.Errorf("decode kubernetes provider_options: %w", err)
	}
	options.Image = strings.TrimSpace(options.Image)
	if err := providers.ValidateImageRef(options.Image); err != nil {
		return providerOptions{}, fmt.Errorf("kubernetes machine config image: %w", err)
	}
	if err := providers.ValidateManagedStartupScript("kubernetes machine config", options.StartupScript); err != nil {
		return providerOptions{}, err
	}
	if options.DiskSizeGB < 0 {
		return providerOptions{}, errors.New("kubernetes machine config disk_size_gb must be positive")
	}
	return options, nil
}
