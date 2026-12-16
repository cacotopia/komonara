package opensandbox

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
	apiVersionPath = "/v1"
	// templateSucceeded mirrors the fsb template phase that allows sandbox
	// creation.
	templateSucceeded = "Succeeded"
)

var resourceIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/-]*$`)

type providerConfig struct {
	// APIBaseURL is the OpenSandbox lifecycle API base URL, for example
	// http://127.0.0.1:8080/v1 or https://opensandbox.example.com/v1. When the
	// URL has no path, /v1 is appended.
	APIBaseURL string `json:"api_base_url"`
	// EndpointScheme selects the scheme used for resolved sandbox data-plane
	// endpoints when the server returns a scheme-less host:port[/path]. It
	// defaults to the api_base_url scheme.
	EndpointScheme string `json:"endpoint_scheme,omitempty"`
	// AllowedImages, AllowedSnapshots, and AllowedTemplates restrict the
	// startup source selected by pool grants and agent configs; ["*"] allows
	// any value of that kind.
	AllowedImages    []string `json:"allowed_images,omitempty"`
	AllowedSnapshots []string `json:"allowed_snapshots,omitempty"`
	AllowedTemplates []string `json:"allowed_templates,omitempty"`
}

type providerOptions struct {
	Image         string `json:"image,omitempty"`
	SnapshotID    string `json:"snapshot_id,omitempty"`
	TemplateID    string `json:"template_id,omitempty"`
	StartupScript string `json:"startup_script,omitempty"`
	SleepAfterMS  int    `json:"sleep_after_ms,omitempty"`
}

// Definition implements providers.Definition for a self-hosted OpenSandbox
// deployment.
type Definition struct{}

var _ providers.Definition = Definition{}
var _ providers.RuntimeProviderDefinition = Definition{}

// ResourcePolicy uses per-machine configured sizes. Image and snapshot mode
// send them as Kubernetes-style resource limits; template mode verifies them
// against the template's declared sizing because the template fixes the
// workload shape.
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
		return nil, errors.New("opensandbox provider auth token is required")
	}
	return &provider{
		api: newRESTClient(
			config.APIBaseURL,
			config.EndpointScheme,
			token,
			providers.ObserveHTTPClient(runtimeConfig.HTTPClient, runtimeConfig.HTTPRecorder, providers.OpenSandbox),
		),
		omnaraAPIURL:     runtimeConfig.OmnaraAPIURL,
		lifecycleBaseURL: config.APIBaseURL,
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
		providers.OpenSandbox,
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
	return validateAllowedStartup(defaultOptions, defaultOptions, config)
}

func (definition Definition) ValidateMachineProvisioning(
	policy executionstore.MachinePoolProviderPolicy,
	machineProvisioning executionstore.MachineProvisioningConfig,
) error {
	if err := definition.ValidatePool(policy); err != nil {
		return err
	}
	if err := providers.ValidateMachineProvisioningResourcePolicy(
		providers.OpenSandbox,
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
	return validateAllowedStartup(machineOptions, defaultOptions, config)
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

func validateAllowedStartup(options, defaultOptions providerOptions, config providerConfig) error {
	switch {
	case options.Image != "":
		return providers.ValidateAllowedValue(
			"opensandbox image",
			"allowed_images",
			options.Image,
			config.AllowedImages,
			defaultOptions.Image,
		)
	case options.SnapshotID != "":
		return providers.ValidateAllowedValue(
			"opensandbox snapshot",
			"allowed_snapshots",
			options.SnapshotID,
			config.AllowedSnapshots,
			defaultOptions.SnapshotID,
		)
	default:
		return providers.ValidateAllowedValue(
			"opensandbox template",
			"allowed_templates",
			options.TemplateID,
			config.AllowedTemplates,
			defaultOptions.TemplateID,
		)
	}
}

func parseProviderConfig(raw json.RawMessage) (providerConfig, error) {
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage(`{}`)
	}
	var config providerConfig
	if err := providers.DecodeStrictJSON(raw, &config); err != nil {
		return providerConfig{}, fmt.Errorf("decode opensandbox provider config: %w", err)
	}
	config.APIBaseURL = strings.TrimSpace(config.APIBaseURL)
	if config.APIBaseURL == "" {
		return providerConfig{}, errors.New(
			"opensandbox provider config requires api_base_url, such as http://127.0.0.1:8080/v1",
		)
	}
	parsed, err := url.Parse(strings.TrimRight(config.APIBaseURL, "/"))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.Opaque != "" {
		return providerConfig{}, fmt.Errorf(
			"opensandbox provider config api_base_url %q must be an absolute http(s) URL",
			config.APIBaseURL,
		)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return providerConfig{}, errors.New(
			"opensandbox provider config api_base_url must use http or https",
		)
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return providerConfig{}, errors.New(
			"opensandbox provider config api_base_url must not contain credentials, a query, or a fragment",
		)
	}
	// Reachability of private or loopback addresses is governed by the
	// deployment endpoint allowlist on the shared HTTP client, the same
	// enforcement point as the docker and cubesandbox providers; self-hosted
	// OpenSandbox deployments commonly listen on 127.0.0.1.
	if parsed.Path == "" || parsed.Path == "/" {
		parsed.Path = apiVersionPath
	}
	parsed.RawPath = ""
	config.APIBaseURL = strings.TrimRight(parsed.String(), "/")

	config.EndpointScheme = strings.ToLower(strings.TrimSpace(config.EndpointScheme))
	if config.EndpointScheme == "" {
		config.EndpointScheme = parsed.Scheme
	} else if config.EndpointScheme != "http" && config.EndpointScheme != "https" {
		return providerConfig{}, errors.New(
			"opensandbox provider config endpoint_scheme must be http or https",
		)
	}

	var allowlistErr error
	config.AllowedImages, allowlistErr = providers.NormalizeAllowlist(
		"opensandbox provider config allowed_images",
		config.AllowedImages,
		providers.ValidateImageRef,
	)
	if allowlistErr != nil {
		return providerConfig{}, allowlistErr
	}
	config.AllowedSnapshots, allowlistErr = providers.NormalizeAllowlist(
		"opensandbox provider config allowed_snapshots",
		config.AllowedSnapshots,
		validateResourceID,
	)
	if allowlistErr != nil {
		return providerConfig{}, allowlistErr
	}
	config.AllowedTemplates, allowlistErr = providers.NormalizeAllowlist(
		"opensandbox provider config allowed_templates",
		config.AllowedTemplates,
		validateResourceID,
	)
	if allowlistErr != nil {
		return providerConfig{}, allowlistErr
	}
	return config, nil
}

func parseProviderOptions(rawOptions map[string]json.RawMessage) (providerOptions, error) {
	if rawOptions == nil {
		return providerOptions{}, errors.New("opensandbox machine config requires provider_options")
	}
	raw, err := json.Marshal(rawOptions)
	if err != nil {
		return providerOptions{}, fmt.Errorf("encode opensandbox provider_options: %w", err)
	}
	var options providerOptions
	if err := providers.DecodeStrictJSON(raw, &options); err != nil {
		return providerOptions{}, fmt.Errorf("decode opensandbox provider_options: %w", err)
	}
	options.Image = strings.TrimSpace(options.Image)
	options.SnapshotID = strings.TrimSpace(options.SnapshotID)
	options.TemplateID = strings.TrimSpace(options.TemplateID)
	sources := 0
	if options.Image != "" {
		sources++
		if err := providers.ValidateImageRef(options.Image); err != nil {
			return providerOptions{}, fmt.Errorf("opensandbox machine config image: %w", err)
		}
	}
	if options.SnapshotID != "" {
		sources++
		if err := validateResourceID(options.SnapshotID); err != nil {
			return providerOptions{}, fmt.Errorf("opensandbox machine config snapshot_id: %w", err)
		}
	}
	if options.TemplateID != "" {
		sources++
		if err := validateResourceID(options.TemplateID); err != nil {
			return providerOptions{}, fmt.Errorf("opensandbox machine config template_id: %w", err)
		}
	}
	if sources != 1 {
		return providerOptions{}, errors.New(
			"opensandbox machine config requires exactly one of image, snapshot_id, or template_id",
		)
	}
	if err := providers.ValidateManagedStartupScript("opensandbox machine config", options.StartupScript); err != nil {
		return providerOptions{}, err
	}
	if options.SleepAfterMS != 0 {
		if _, err := daemonprotocol.SleepAfterDuration(options.SleepAfterMS); err != nil {
			return providerOptions{}, fmt.Errorf("opensandbox machine config sleep_after_ms %w", err)
		}
	}
	return options, nil
}

func validateResourceID(value string) error {
	if value == "" {
		return errors.New("value must be non-empty")
	}
	if value == "*" {
		return errors.New(`value must not be "*"`)
	}
	if len(value) > 255 || !resourceIDPattern.MatchString(value) {
		return errors.New("value must be a valid resource identifier")
	}
	return nil
}
