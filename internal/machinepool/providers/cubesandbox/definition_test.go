package cubesandbox

import (
	"testing"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseProviderConfig(t *testing.T) {
	for _, test := range []struct {
		name       string
		raw        map[string]any
		wantURL    string
		wantScheme string
		wantErr    string
	}{
		{
			name:       "defaults",
			raw:        map[string]any{"api_base_url": "http://127.0.0.1:3000/"},
			wantURL:    "http://127.0.0.1:3000",
			wantScheme: defaultEnvdScheme,
		},
		{
			name: "https with custom envd scheme",
			raw: map[string]any{
				"api_base_url": "https://cube.example.com",
				"envd_scheme":  "http",
			},
			wantURL:    "https://cube.example.com",
			wantScheme: "http",
		},
		{name: "missing url", raw: map[string]any{}, wantErr: "requires api_base_url"},
		{name: "relative url", raw: map[string]any{"api_base_url": "cube.example"}, wantErr: "absolute http(s) URL"},
		{name: "wrong scheme", raw: map[string]any{"api_base_url": "ftp://cube.example"}, wantErr: "http or https"},
		{name: "credentials", raw: map[string]any{"api_base_url": "http://user:pass@127.0.0.1:3000"}, wantErr: "credentials"},
		{name: "query", raw: map[string]any{"api_base_url": "http://127.0.0.1:3000?x=1"}, wantErr: "query"},
		{
			name:    "bad envd scheme",
			raw:     map[string]any{"api_base_url": "http://127.0.0.1:3000", "envd_scheme": "grpc"},
			wantErr: "envd_scheme",
		},
		{name: "bad template in allowlist", raw: map[string]any{
			"api_base_url":      "http://127.0.0.1:3000",
			"allowed_templates": []string{"bad/template"},
		}, wantErr: "template ID"},
	} {
		t.Run(test.name, func(t *testing.T) {
			config, err := parseProviderConfig(rawJSON(t, test.raw))
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.wantURL, config.APIBaseURL)
			assert.Equal(t, test.wantScheme, config.EnvdScheme)
		})
	}
}

func TestNewProviderRequiresToken(t *testing.T) {
	_, err := Definition{}.NewProvider(rawJSON(t, testProviderConfig()), providers.RuntimeConfig{
		OmnaraAPIURL: "https://api.omnara.test/v1",
	})
	require.ErrorContains(t, err, "auth token is required")

	created, err := Definition{}.NewProvider(rawJSON(t, testProviderConfig()), providers.RuntimeConfig{
		OmnaraAPIURL:      "https://api.omnara.test/v1",
		ProviderAuthToken: "cube-key",
	})
	require.NoError(t, err)
	require.NotNil(t, created)
}

func TestParseProviderOptionsValidatesTemplates(t *testing.T) {
	for _, test := range []struct {
		template string
		wantErr  bool
	}{
		{template: "tpl-claude_1"},
		{template: "Claude", wantErr: true},
		{template: "tpl/bad", wantErr: true},
		{template: "", wantErr: true},
	} {
		_, err := parseProviderOptions(testOptions(t, test.template))
		if test.wantErr {
			require.Error(t, err, test.template)
		} else {
			require.NoError(t, err, test.template)
		}
	}

	_, err := parseProviderOptions(nil)
	require.ErrorContains(t, err, "requires provider_options")
}

func TestDefinitionAllowlistsTemplates(t *testing.T) {
	policy := testPolicy(t, testProviderConfig(), "claude")
	require.NoError(t, Definition{}.ValidatePool(policy))

	policy.DefaultProvisioning.ProviderOptions = testOptions(t, "other")
	err := Definition{}.ValidatePool(policy)
	require.ErrorContains(t, err, "allowed_templates")

	star := testProviderConfig()
	star["allowed_templates"] = []string{"*"}
	require.NoError(t, Definition{}.ValidatePool(testPolicy(t, star, "anything")))
}

func TestResourcePolicyIsConfigured(t *testing.T) {
	policy := Definition{}.ResourcePolicy()
	assert.Equal(t, providers.MachineResourceRequired, policy.CPU.PoolDefault)
	assert.Equal(t, providers.MachineResourceRequired, policy.CPU.Limits)
	assert.Equal(t, providers.MachineResourceConfigured, policy.CPU.Provisioning)
	assert.Equal(t, providers.MachineResourceConfigured, policy.MemoryMB.Provisioning)
}

func TestBuildMachineProvisioningIntentKeepsConfiguredSize(t *testing.T) {
	provisioning := testProvisioning(t)
	intent, err := Definition{}.BuildMachineProvisioningIntent(testPolicy(t, testProviderConfig(), "claude"), provisioning)
	require.NoError(t, err)
	require.NotNil(t, intent.CPU)
	assert.Equal(t, 2, *intent.CPU)
	assert.Equal(t, 2048, *intent.MemoryMB)
}

func TestValidateMachineProvisioningRequiresSize(t *testing.T) {
	provisioning := executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "claude")}
	err := Definition{}.ValidateMachineProvisioning(testPolicy(t, testProviderConfig(), "claude"), provisioning)
	require.Error(t, err)
}
