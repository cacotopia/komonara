package opensandbox

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/daemonprotocol"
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
			name:       "appends version path",
			raw:        map[string]any{"api_base_url": "http://127.0.0.1:8080/"},
			wantURL:    "http://127.0.0.1:8080/v1",
			wantScheme: "http",
		},
		{
			name:       "keeps explicit version path",
			raw:        map[string]any{"api_base_url": "https://opensandbox.example.com/v1/"},
			wantURL:    "https://opensandbox.example.com/v1",
			wantScheme: "https",
		},
		{
			name: "keeps prefixed path",
			raw: map[string]any{
				"api_base_url": "https://example.com/opensandbox/v1",
			},
			wantURL:    "https://example.com/opensandbox/v1",
			wantScheme: "https",
		},
		{
			name: "custom endpoint scheme",
			raw: map[string]any{
				"api_base_url":    "https://opensandbox.example.com/v1",
				"endpoint_scheme": "http",
			},
			wantURL:    "https://opensandbox.example.com/v1",
			wantScheme: "http",
		},
		{name: "missing url", raw: map[string]any{}, wantErr: "requires api_base_url"},
		{name: "relative url", raw: map[string]any{"api_base_url": "opensandbox:8080"}, wantErr: "absolute http(s) URL"},
		{
			name:    "wrong scheme",
			raw:     map[string]any{"api_base_url": "ftp://opensandbox.example.com"},
			wantErr: "http or https",
		},
		{name: "credentials", raw: map[string]any{"api_base_url": "http://user:pass@127.0.0.1:8080"}, wantErr: "credentials"},
		{name: "query", raw: map[string]any{"api_base_url": "http://127.0.0.1:8080?x=1"}, wantErr: "query"},
		{
			name:    "bad endpoint scheme",
			raw:     map[string]any{"api_base_url": "http://127.0.0.1:8080", "endpoint_scheme": "grpc"},
			wantErr: "endpoint_scheme",
		},
		{
			name: "bad snapshot allowlist",
			raw: map[string]any{
				"api_base_url":      "http://127.0.0.1:8080",
				"allowed_snapshots": []string{"bad id"},
			},
			wantErr: "resource identifier",
		},
		{
			name: "wildcard mixed",
			raw: map[string]any{
				"api_base_url":   "http://127.0.0.1:8080",
				"allowed_images": []string{"*", "ubuntu:24.04"},
			},
			wantErr: "cannot mix wildcard",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			config, err := parseProviderConfig(rawJSON(t, test.raw))
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.wantURL, config.APIBaseURL)
			assert.Equal(t, test.wantScheme, config.EndpointScheme)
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
		ProviderAuthToken: "box-key",
	})
	require.NoError(t, err)
	require.NotNil(t, created)
}

func TestParseProviderOptionsValidatesStartupSource(t *testing.T) {
	valid := []map[string]json.RawMessage{
		{"image": rawJSON(t, "ubuntu:24.04")},
		{"snapshot_id": rawJSON(t, "snap-123")},
		{"template_id": rawJSON(t, "tpl_1234")},
		{
			"image":          rawJSON(t, "ubuntu:24.04"),
			"startup_script": rawJSON(t, "echo ready"),
		},
		{
			"image":          rawJSON(t, "ubuntu:24.04"),
			"sleep_after_ms": rawJSON(t, 30000),
		},
	}
	for _, raw := range valid {
		_, err := parseProviderOptions(raw)
		require.NoError(t, err, "options %v", raw)
	}

	for _, test := range []struct {
		name    string
		options map[string]json.RawMessage
		want    string
	}{
		{name: "missing source", options: map[string]json.RawMessage{}, want: "exactly one"},
		{
			name: "two sources",
			options: map[string]json.RawMessage{
				"image":       rawJSON(t, "ubuntu:24.04"),
				"snapshot_id": rawJSON(t, "snap-1"),
			},
			want: "exactly one",
		},
		{
			name:    "bad snapshot id",
			options: map[string]json.RawMessage{"snapshot_id": rawJSON(t, "bad id")},
			want:    "snapshot_id",
		},
		{
			name:    "bad template id",
			options: map[string]json.RawMessage{"template_id": rawJSON(t, "*")},
			want:    "template_id",
		},
		{
			name: "sleep too short",
			options: map[string]json.RawMessage{
				"image":          rawJSON(t, "ubuntu:24.04"),
				"sleep_after_ms": rawJSON(t, 29999),
			},
			want: "sleep_after_ms",
		},
		{
			name: "sleep too long",
			options: map[string]json.RawMessage{
				"image":          rawJSON(t, "ubuntu:24.04"),
				"sleep_after_ms": rawJSON(t, int(daemonprotocol.MaximumSleepAfterMS+1)),
			},
			want: "sleep_after_ms",
		},
		{
			name: "oversized startup script",
			options: map[string]json.RawMessage{
				"image":          rawJSON(t, "ubuntu:24.04"),
				"startup_script": rawJSON(t, strings.Repeat("x", 64*1024+1)),
			},
			want: "startup_script must be at most",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseProviderOptions(test.options)
			require.ErrorContains(t, err, test.want)
		})
	}
	_, err := parseProviderOptions(nil)
	require.ErrorContains(t, err, "requires provider_options")
}

func TestDefinitionAllowlistsStartupSources(t *testing.T) {
	policy := testPolicy(t, testProviderConfig(), "omnara/agent:latest")
	require.NoError(t, Definition{}.ValidatePool(policy))

	policy.DefaultProvisioning.ProviderOptions = testOptions(t, "other/image:latest")
	err := Definition{}.ValidatePool(policy)
	require.ErrorContains(t, err, "allowed_images")

	star := testProviderConfig()
	star["allowed_images"] = []string{"*"}
	require.NoError(t, Definition{}.ValidatePool(testPolicy(t, star, "anything/image:latest")))

	templateConfig := map[string]any{
		"api_base_url":      "http://127.0.0.1:8080",
		"allowed_templates": []string{"tpl_123"},
	}
	templatePolicy := testPolicy(t, templateConfig, "omnara/agent:latest")
	templatePolicy.DefaultProvisioning.ProviderOptions = map[string]json.RawMessage{
		"template_id": rawJSON(t, "tpl_123"),
	}
	require.NoError(t, Definition{}.ValidatePool(templatePolicy))
	templatePolicy.DefaultProvisioning.ProviderOptions = map[string]json.RawMessage{
		"template_id": rawJSON(t, "tpl_other"),
	}
	require.ErrorContains(t, Definition{}.ValidatePool(templatePolicy), "allowed_templates")
}

func TestResourcePolicyIsConfigured(t *testing.T) {
	policy := Definition{}.ResourcePolicy()
	assert.Equal(t, providers.MachineResourceRequired, policy.CPU.PoolDefault)
	assert.Equal(t, providers.MachineResourceRequired, policy.CPU.Limits)
	assert.Equal(t, providers.MachineResourceConfigured, policy.CPU.Provisioning)
	assert.Equal(t, providers.MachineResourceConfigured, policy.MemoryMB.Provisioning)
}

func TestValidateMachineProvisioningRequiresSize(t *testing.T) {
	provisioning := executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "omnara/agent:latest")}
	err := Definition{}.ValidateMachineProvisioning(
		testPolicy(t, testProviderConfig(), "omnara/agent:latest"),
		provisioning,
	)
	require.ErrorContains(t, err, "requires cpu")
}
