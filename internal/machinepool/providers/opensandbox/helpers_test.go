package opensandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

type fakeAPI struct {
	templates   map[string]template
	templateErr error

	sandboxes  map[string]sandbox
	creates    []createSandboxRequest
	createErr  error
	hide       bool
	findErr    error
	getErrs    []error
	getResults []sandbox

	renewed      []string
	renewErr     error
	paused       []string
	pauseErr     []error
	resumed      []string
	resumeErr    []error
	endpoints    []string
	endpointErrs []error
	endpoint     execdEndpoint

	startRequests []runCommandRequest
	startErr      error
	runRequests   []runCommandRequest
	runErr        error
	runErrs       []error
	deleted       []string
}

func newFakeAPI() *fakeAPI {
	return &fakeAPI{
		templates: map[string]template{},
		sandboxes: map[string]sandbox{},
	}
}

func (f *fakeAPI) GetTemplate(_ context.Context, id string) (template, error) {
	if f.templateErr != nil {
		return template{}, f.templateErr
	}
	if detail, ok := f.templates[id]; ok {
		return detail, nil
	}
	return template{}, apiError{StatusCode: http.StatusNotFound}
}

func (f *fakeAPI) CreateSandbox(_ context.Context, request createSandboxRequest) (sandbox, error) {
	f.creates = append(f.creates, request)
	if f.createErr != nil {
		return sandbox{}, f.createErr
	}
	id := fmt.Sprintf("sbx%d", len(f.creates))
	created := f.addSandbox(id, request.Metadata)
	return sandbox{ID: created.ID, Status: created.Status, Metadata: created.Metadata}, nil
}

func (f *fakeAPI) addSandbox(id string, metadata map[string]string) sandbox {
	if f.sandboxes == nil {
		f.sandboxes = map[string]sandbox{}
	}
	created := sandbox{
		ID:       id,
		Status:   sandboxStatus{State: sandboxStateRunning},
		Metadata: metadata,
	}
	f.sandboxes[id] = created
	return created
}

func (f *fakeAPI) ListSandboxes(_ context.Context, metadata map[string]string) ([]sandbox, error) {
	if f.findErr != nil {
		return nil, f.findErr
	}
	var found []sandbox
	for _, current := range f.sandboxes {
		if f.hide {
			continue
		}
		if len(metadata) > 0 && !ownedBy(current, metadata) {
			continue
		}
		found = append(found, current)
	}
	return found, nil
}

func (f *fakeAPI) GetSandbox(_ context.Context, id string) (sandbox, bool, error) {
	if len(f.getErrs) > 0 {
		err := f.getErrs[0]
		f.getErrs = f.getErrs[1:]
		if err != nil {
			return sandbox{}, false, err
		}
	}
	if len(f.getResults) > 0 {
		current := f.getResults[0]
		f.getResults = f.getResults[1:]
		return current, true, nil
	}
	current, found := f.sandboxes[id]
	return current, found, nil
}

func (f *fakeAPI) DeleteSandbox(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	delete(f.sandboxes, id)
	return nil
}

func (f *fakeAPI) RenewExpiration(_ context.Context, id string, _ time.Time) error {
	f.renewed = append(f.renewed, id)
	return f.renewErr
}

func (f *fakeAPI) PauseSandbox(_ context.Context, id string) error {
	f.paused = append(f.paused, id)
	if len(f.pauseErr) > 0 {
		err := f.pauseErr[0]
		f.pauseErr = f.pauseErr[1:]
		if err != nil {
			return err
		}
	}
	current, found := f.sandboxes[id]
	if found {
		current.Status.State = sandboxStatePaused
		f.sandboxes[id] = current
	}
	return nil
}

func (f *fakeAPI) ResumeSandbox(_ context.Context, id string) error {
	f.resumed = append(f.resumed, id)
	if len(f.resumeErr) > 0 {
		err := f.resumeErr[0]
		f.resumeErr = f.resumeErr[1:]
		if err != nil {
			return err
		}
	}
	current, found := f.sandboxes[id]
	if found {
		current.Status.State = sandboxStateRunning
		f.sandboxes[id] = current
	}
	return nil
}

func (f *fakeAPI) GetEndpoint(_ context.Context, sandboxID string, port int) (execdEndpoint, error) {
	f.endpoints = append(f.endpoints, fmt.Sprintf("%s:%d", sandboxID, port))
	if len(f.endpointErrs) > 0 {
		err := f.endpointErrs[0]
		f.endpointErrs = f.endpointErrs[1:]
		if err != nil {
			return execdEndpoint{}, err
		}
	}
	if f.endpoint.URL != "" || f.endpoint.Headers != nil {
		return f.endpoint, nil
	}
	return execdEndpoint{
		URL:     "http://execd.test",
		Headers: map[string]string{"X-EXECD-ACCESS-TOKEN": "execd-token"},
	}, nil
}

func (f *fakeAPI) StartCommand(_ context.Context, target execdEndpoint, request runCommandRequest) error {
	request.Background = true
	f.startRequests = append(f.startRequests, request)
	return f.startErr
}

func (f *fakeAPI) RunCommand(_ context.Context, target execdEndpoint, request runCommandRequest) error {
	request.Background = false
	f.runRequests = append(f.runRequests, request)
	if len(f.runErrs) > 0 {
		err := f.runErrs[0]
		f.runErrs = f.runErrs[1:]
		return err
	}
	return f.runErr
}

func testProvider(api apiClient) *provider {
	return &provider{
		api:              api,
		omnaraAPIURL:     "https://api.omnara.test/v1",
		lifecycleBaseURL: "http://offline.opensandbox.test/v1",
		pollDelay:        time.Millisecond,
	}
}

func rawJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err, "marshal json")
	return raw
}

func testProviderConfig() map[string]any {
	return map[string]any{
		"api_base_url":   "http://127.0.0.1:8080",
		"allowed_images": []string{"omnara/agent:latest"},
	}
}

func testOptions(t *testing.T, image string) map[string]json.RawMessage {
	t.Helper()
	return map[string]json.RawMessage{"image": rawJSON(t, image)}
}

func testProvisioning(t *testing.T) executionstore.MachineProvisioningConfig {
	t.Helper()
	cpu, memoryMB := 2, 2048
	return executionstore.MachineProvisioningConfig{
		CPU:             &cpu,
		MemoryMB:        &memoryMB,
		ProviderOptions: testOptions(t, "omnara/agent:latest"),
	}
}

func testPolicy(t *testing.T, config any, image string) executionstore.MachinePoolProviderPolicy {
	t.Helper()
	maxCPU, maxMemoryMB := 8, 8192
	defaultCPU, defaultMemoryMB := 2, 2048
	return executionstore.MachinePoolProviderPolicy{
		DefaultProvisioning: executionstore.MachineProvisioningConfig{
			CPU:             &defaultCPU,
			MemoryMB:        &defaultMemoryMB,
			ProviderOptions: testOptions(t, image),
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
