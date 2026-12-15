package cubesandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

type fakeAPI struct {
	templates   map[string]templateDetail
	templateErr error

	sandboxes map[string]sandbox
	creates   []createSandboxRequest
	createErr error
	hide      bool
	findErr   error

	extended []string
	starts   []startProcessRequest
	startErr error
	tags     map[string][]string
	// listErr forces ListProcesses to return this error; nil means honor tags.
	listErr error
	// listUnsupported makes ListProcesses behave like deployments without the
	// envd List RPC.
	listUnsupported bool
	deleted         []string
}

func (f *fakeAPI) GetTemplate(_ context.Context, ref string) (templateDetail, error) {
	if f.templateErr != nil {
		return templateDetail{}, f.templateErr
	}
	if detail, ok := f.templates[ref]; ok {
		return detail, nil
	}
	return templateDetail{}, apiError{StatusCode: http.StatusNotFound}
}

func (f *fakeAPI) CreateSandbox(_ context.Context, request createSandboxRequest) (sandbox, error) {
	f.creates = append(f.creates, request)
	if f.createErr != nil {
		return sandbox{}, f.createErr
	}
	created := f.addSandbox(
		fmt.Sprintf("sbx%d", len(f.creates)),
		request.Metadata, request.CPUMilli/1000, request.MemoryMB,
	)
	return sandbox{SandboxID: created.SandboxID, EnvdAccessToken: created.EnvdAccessToken, Domain: created.Domain}, nil
}

func (f *fakeAPI) addSandbox(id string, metadata map[string]string, cpu, memoryMB int) sandbox {
	if f.sandboxes == nil {
		f.sandboxes = map[string]sandbox{}
	}
	created := sandbox{
		SandboxID:       id,
		State:           sandboxStateRunning,
		CPUCount:        cpu,
		MemoryMB:        memoryMB,
		Metadata:        metadata,
		EnvdAccessToken: "envd-" + id,
		EnvdVersion:     "0.4.0",
		Domain:          "cube.app",
	}
	f.sandboxes[id] = created
	return created
}

func (f *fakeAPI) FindSandboxes(_ context.Context, metadata map[string]string) ([]sandbox, error) {
	if f.findErr != nil {
		return nil, f.findErr
	}
	var found []sandbox
	for _, current := range f.sandboxes {
		if !f.hide && ownedBy(current, metadata) {
			found = append(found, current)
		}
	}
	return found, nil
}

func (f *fakeAPI) GetSandbox(_ context.Context, id string) (sandbox, bool, error) {
	current, found := f.sandboxes[id]
	return current, found, nil
}

func (f *fakeAPI) DeleteSandbox(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	delete(f.sandboxes, id)
	return nil
}

func (f *fakeAPI) ExtendTimeout(_ context.Context, id string, _ int) error {
	f.extended = append(f.extended, id)
	return nil
}

func (f *fakeAPI) ListProcesses(_ context.Context, target sandbox) ([]process, error) {
	if f.listUnsupported {
		// Mirror the REST client, which classifies missing envd List RPCs.
		return nil, fmt.Errorf("%w: %w", ErrProcessListUnsupported, apiError{StatusCode: http.StatusNotFound})
	}
	if f.listErr != nil {
		return nil, f.listErr
	}
	var processes []process
	for _, tag := range f.tags[target.SandboxID] {
		processes = append(processes, process{Tag: tag})
	}
	return processes, nil
}

func (f *fakeAPI) StartProcess(_ context.Context, target sandbox, request startProcessRequest) error {
	f.starts = append(f.starts, request)
	if f.tags == nil {
		f.tags = map[string][]string{}
	}
	f.tags[target.SandboxID] = append(f.tags[target.SandboxID], request.Tag)
	return f.startErr
}

func testProvider(api apiClient) *provider {
	return &provider{api: api, omnaraAPIURL: "https://api.omnara.test/v1"}
}

func testFakeAPI() *fakeAPI {
	return &fakeAPI{templates: map[string]templateDetail{
		"claude": {TemplateID: "tpl-claude", Status: templateReady},
	}}
}

func rawJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err, "marshal json")
	return raw
}

func testProviderConfig() map[string]any {
	return map[string]any{
		"api_base_url":      "http://127.0.0.1:3000",
		"allowed_templates": []string{"claude"},
	}
}

func testOptions(t *testing.T, template string) map[string]json.RawMessage {
	t.Helper()
	return map[string]json.RawMessage{"template": rawJSON(t, template)}
}

func testProvisioning(t *testing.T) executionstore.MachineProvisioningConfig {
	t.Helper()
	cpu, memoryMB := 2, 2048
	return executionstore.MachineProvisioningConfig{
		CPU:             &cpu,
		MemoryMB:        &memoryMB,
		ProviderOptions: testOptions(t, "claude"),
	}
}

func testPolicy(t *testing.T, config any, template string) executionstore.MachinePoolProviderPolicy {
	t.Helper()
	maxCPU, maxMemoryMB := 8, 8192
	defaultCPU, defaultMemoryMB := 2, 2048
	return executionstore.MachinePoolProviderPolicy{
		DefaultProvisioning: executionstore.MachineProvisioningConfig{
			CPU:             &defaultCPU,
			MemoryMB:        &defaultMemoryMB,
			ProviderOptions: testOptions(t, template),
		},
		ResourceLimits: executionstore.MachineResourceLimits{
			MaxTotalCPU:        &maxCPU,
			MaxTotalMemoryMB:   &maxMemoryMB,
			MaxMachineCPU:      &maxCPU,
			MaxMachineMemoryMB: &maxMemoryMB,
		},
		ProviderConfig: rawJSON(t, config),
	}
}
