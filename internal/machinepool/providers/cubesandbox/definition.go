package cubesandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/machinepool/provideroptions"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

const (
	defaultEnvdScheme = "https"
	// templateReady mirrors the READY template status reported by CubeAPI.
	templateReady = "READY"
)

var templatePattern = regexp.MustCompile(`^[a-z0-9_-]+$`)

type providerConfig struct {
	// APIBaseURL is the Cube API Server endpoint, for example
	// http://127.0.0.1:3000 or https://cube-api.example.com. CubeSandbox is
	// self-hosted, so unlike the SaaS E2B-family providers there is no fixed
	// api.<domain> convention.
	APIBaseURL string `json:"api_base_url"`
	// EnvdScheme selects how the envd data plane is reached through
	// CubeProxy: https (default) or http for plaintext local deployments.
	EnvdScheme string `json:"envd_scheme,omitempty"`
	// AllowedTemplates restricts which template IDs pool grants and agent
	// configs may select; ["*"] allows any template.
	AllowedTemplates []string `json:"allowed_templates,omitempty"`
}

type providerOptions struct {
	Template      string `json:"template"`
	StartupScript string `json:"startup_script,omitempty"`
	SleepAfterMS  int    `json:"sleep_after_ms,omitempty"`
}

// Definition implements providers.Definition for a self-hosted CubeSandbox
// deployment.
type Definition struct{}

var _ providers.Definition = Definition{}
var _ providers.RuntimeProviderDefinition = Definition{}

// ResourcePolicy uses per-machine configured sizes because Cube's template
// detail endpoint does not publish sizes, while POST /v2/sandboxes accepts cpu
// (millicores) and memory (MiB) within the template's bounds.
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

func newProvider(raw json.RawMessage, runtimeConfig providers.RuntimeConfig) (*provider, error) {
	config, err := parseProviderConfig(raw)
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(runtimeConfig.ProviderAuthToken)
	if token == "" {
		return nil, errors.New("cubesandbox provider auth token is required")
	}
	return &provider{
		api: newRESTClient(
			config.APIBaseURL,
			config.EnvdScheme,
			token,
			providers.ObserveHTTPClient(runtimeConfig.HTTPClient, runtimeConfig.HTTPRecorder, providers.CubeSandbox),
		),
		omnaraAPIURL: runtimeConfig.OmnaraAPIURL,
		envdScheme:   config.EnvdScheme,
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
		providers.CubeSandbox,
		policy,
		definition.ResourcePolicy(),
	); err != nil {
		return err
	}
	config, err := parseProviderConfig(policy.ProviderConfig)
	if err != nil {
		return err
	}
	defaultOptions, err := parseProviderOptions(policy.DefaultProvisioning.ProviderOptions)
	if err != nil {
		return err
	}
	return validateAllowedTemplate(defaultOptions, defaultOptions, config.AllowedTemplates)
}

func (definition Definition) ValidateMachineProvisioning(
	policy executionstore.MachinePoolProviderPolicy,
	machineProvisioning executionstore.MachineProvisioningConfig,
) error {
	if err := definition.ValidatePool(policy); err != nil {
		return err
	}
	if err := providers.ValidateMachineProvisioningResourcePolicy(
		providers.CubeSandbox,
		machineProvisioning,
		definition.ResourcePolicy(),
	); err != nil {
		return err
	}
	config, err := parseProviderConfig(policy.ProviderConfig)
	if err != nil {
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
	return validateAllowedTemplate(machineOptions, defaultOptions, config.AllowedTemplates)
}

func (Definition) BuildMachineProvisioningIntent(
	policy executionstore.MachinePoolProviderPolicy,
	machineProvisioning executionstore.MachineProvisioningConfig,
) (executionstore.MachineProvisioningConfig, error) {
	definition := Definition{}
	if err := definition.ValidateMachineProvisioning(policy, machineProvisioning); err != nil {
		return executionstore.MachineProvisioningConfig{}, err
	}
	return machineProvisioning, nil
}

func validateAllowedTemplate(options, defaultOptions providerOptions, allowed []string) error {
	return providers.ValidateAllowedValue(
		"cubesandbox template",
		"allowed_templates",
		options.Template,
		allowed,
		defaultOptions.Template,
	)
}

func parseProviderConfig(raw json.RawMessage) (providerConfig, error) {
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage(`{}`)
	}
	var config providerConfig
	if err := providers.DecodeStrictJSON(raw, &config); err != nil {
		return providerConfig{}, fmt.Errorf("decode cubesandbox provider config: %w", err)
	}
	config.APIBaseURL = strings.TrimSpace(config.APIBaseURL)
	if config.APIBaseURL == "" {
		return providerConfig{}, errors.New(
			"cubesandbox provider config requires api_base_url, such as http://127.0.0.1:3000",
		)
	}
	parsed, err := url.Parse(strings.TrimRight(config.APIBaseURL, "/"))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.Opaque != "" {
		return providerConfig{}, fmt.Errorf(
			"cubesandbox provider config api_base_url %q must be an absolute http(s) URL",
			config.APIBaseURL,
		)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return providerConfig{}, errors.New(
			"cubesandbox provider config api_base_url must use http or https",
		)
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return providerConfig{}, errors.New(
			"cubesandbox provider config api_base_url must not contain credentials, a query, or a fragment",
		)
	}
	// Reachability of private or loopback addresses is governed by the
	// deployment endpoint allowlist on the shared HTTP client, the same
	// enforcement point as the docker provider; self-hosted CubeSandbox
	// deployments commonly listen on 127.0.0.1.
	config.APIBaseURL = strings.TrimRight(parsed.String(), "/")

	if strings.TrimSpace(config.EnvdScheme) == "" {
		config.EnvdScheme = defaultEnvdScheme
	} else {
		config.EnvdScheme = strings.ToLower(strings.TrimSpace(config.EnvdScheme))
		if config.EnvdScheme != "http" && config.EnvdScheme != "https" {
			return providerConfig{}, errors.New(
				"cubesandbox provider config envd_scheme must be http or https",
			)
		}
	}

	var allowlistErr error
	config.AllowedTemplates, allowlistErr = providers.NormalizeAllowlist(
		"cubesandbox provider config allowed_templates",
		config.AllowedTemplates,
		validateTemplate,
	)
	if allowlistErr != nil {
		return providerConfig{}, allowlistErr
	}
	return config, nil
}

func parseProviderOptions(rawOptions map[string]json.RawMessage) (providerOptions, error) {
	if rawOptions == nil {
		return providerOptions{}, errors.New("cubesandbox machine config requires provider_options")
	}
	raw, err := json.Marshal(rawOptions)
	if err != nil {
		return providerOptions{}, fmt.Errorf("encode cubesandbox provider_options: %w", err)
	}
	var options providerOptions
	if err := providers.DecodeStrictJSON(raw, &options); err != nil {
		return providerOptions{}, fmt.Errorf("decode cubesandbox provider_options: %w", err)
	}
	options.Template = strings.TrimSpace(options.Template)
	if err := validateTemplate(options.Template); err != nil {
		return providerOptions{}, fmt.Errorf("cubesandbox machine config template: %w", err)
	}
	if err := providers.ValidateManagedStartupScript("cubesandbox machine config", options.StartupScript); err != nil {
		return providerOptions{}, err
	}
	if options.SleepAfterMS != 0 {
		if _, err := daemonprotocol.SleepAfterDuration(options.SleepAfterMS); err != nil {
			return providerOptions{}, fmt.Errorf("cubesandbox machine config sleep_after_ms %w", err)
		}
	}
	return options, nil
}

func validateTemplate(value string) error {
	if !templatePattern.MatchString(value) {
		return fmt.Errorf(
			"%q must be a CubeSandbox template ID or alias of lowercase letters, numbers, hyphens, or underscores",
			value,
		)
	}
	return nil
}
