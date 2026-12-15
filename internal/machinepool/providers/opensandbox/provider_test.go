package opensandbox

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mustMetadata(t *testing.T, installationID, machineID uuid.UUID) map[string]string {
	t.Helper()
	metadata, err := ownershipMetadata(installationID, machineID)
	require.NoError(t, err)
	return metadata
}

func TestPrepareProvisioningReturnsConfiguredSizeForImage(t *testing.T) {
	api := newFakeAPI()
	facts, err := testProvider(api).PrepareProvisioning(t.Context(), testProvisioning(t))
	require.NoError(t, err)
	require.Equal(t, 2, *facts.CPU)
	require.Equal(t, 2048, *facts.MemoryMB)
	assert.Empty(t, api.templates)
}

func TestPrepareProvisioningChecksTemplate(t *testing.T) {
	valid := func() executionstore.MachineProvisioningConfig {
		return withRawOptions(t, map[string]any{"template_id": "tpl_1"})
	}
	okAPI := newFakeAPI()
	okAPI.templates["tpl_1"] = template{
		TemplateID: "tpl_1",
		Status:     templateStatus{Phase: templateSucceeded},
		ResourceLimits: map[string]string{
			"cpu":    "2",
			"memory": "2Gi",
		},
	}
	facts, err := testProvider(okAPI).PrepareProvisioning(t.Context(), valid())
	require.NoError(t, err)
	require.Equal(t, 2, *facts.CPU)
	require.Equal(t, 2048, *facts.MemoryMB)

	mismatch := newFakeAPI()
	mismatch.templates["tpl_1"] = template{
		TemplateID:     "tpl_1",
		Status:         templateStatus{Phase: templateSucceeded},
		ResourceLimits: map[string]string{"cpu": "1", "memory": "512Mi"},
	}
	_, err = testProvider(mismatch).PrepareProvisioning(t.Context(), valid())
	require.ErrorContains(t, err, "not the configured")
	require.ErrorIs(t, err, providers.ErrPermanent)

	building := newFakeAPI()
	building.templates["tpl_1"] = template{
		TemplateID: "tpl_1",
		Status:     templateStatus{Phase: "Building"},
	}
	_, err = testProvider(building).PrepareProvisioning(t.Context(), valid())
	require.ErrorContains(t, err, "not ready")
	require.ErrorIs(t, err, providers.ErrPermanent)

	down := newFakeAPI()
	down.templateErr = apiError{StatusCode: http.StatusServiceUnavailable}
	_, err = testProvider(down).PrepareProvisioning(t.Context(), valid())
	require.ErrorIs(t, err, storeerr.ErrMachineProviderUnavailable)

	missing := newFakeAPI()
	_, err = testProvider(missing).PrepareProvisioning(t.Context(), valid())
	require.ErrorIs(t, err, providers.ErrPermanent)
}

func withRawOptions(t *testing.T, options map[string]any) executionstore.MachineProvisioningConfig {
	t.Helper()
	raw := map[string]json.RawMessage{}
	for key, value := range options {
		raw[key] = rawJSON(t, value)
	}
	cpu, memoryMB := 2, 2048
	return executionstore.MachineProvisioningConfig{CPU: &cpu, MemoryMB: &memoryMB, ProviderOptions: raw}
}

func TestTemplateSizingParsing(t *testing.T) {
	cpu, memoryMB, err := templateSizing(nil)
	require.NoError(t, err)
	assert.Equal(t, 1, cpu)
	assert.Equal(t, 512, memoryMB)

	cpu, memoryMB, err = templateSizing(map[string]string{"cpu": "2000m", "memory": "4096Mi"})
	require.NoError(t, err)
	assert.Equal(t, 2, cpu)
	assert.Equal(t, 4096, memoryMB)

	cpu, memoryMB, err = templateSizing(map[string]string{"cpu": "4", "memory": "4Gi"})
	require.NoError(t, err)
	assert.Equal(t, 4, cpu)
	assert.Equal(t, 4096, memoryMB)

	for _, limits := range []map[string]string{
		{"cpu": "1.5"},
		{"cpu": "0"},
		{"cpu": "500m"},
		{"memory": "1.5Gi"},
		{"memory": "bogus"},
	} {
		_, _, err := templateSizing(limits)
		require.Error(t, err, "limits %v", limits)
	}
}

func TestProvisionImageCreatesSandboxAndStartsDaemon(t *testing.T) {
	api := newFakeAPI()
	installationID, machineID := uuid.New(), uuid.New()
	result, err := testProvider(api).ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t),
		"machine-token", map[string]string{"USER_KEY": "value"}, true)
	require.NoError(t, err)
	require.Equal(t, "sbx1", result.ProviderResourceID)
	assert.Empty(t, result.SandboxURL)

	require.Len(t, api.creates, 1)
	create := api.creates[0]
	require.NotNil(t, create.Image)
	assert.Equal(t, "omnara/agent:latest", create.Image.URI)
	assert.Equal(t, []string{"tail", "-f", "/dev/null"}, create.Entrypoint)
	assert.Equal(t, createTimeoutSeconds, create.Timeout)
	assert.Equal(t, map[string]string{"cpu": "2", "memory": "2048Mi"}, create.ResourceLimits)
	assert.Equal(t, mustMetadata(t, installationID, machineID), create.Metadata)
	assert.Empty(t, create.SnapshotID)
	assert.Empty(t, create.TemplateID)

	require.Equal(t, []string{"sbx1"}, api.renewed)
	require.Len(t, api.startRequests, 1)
	start := api.startRequests[0]
	launcher := providers.ManagedDaemonLauncherArgs()
	require.Equal(t, []string{launcher[0], launcher[1], launcherGuard(launcherLockPath) + launcher[2]}, start.Argv)
	assert.True(t, start.Background)
	assert.Equal(t, "https://api.omnara.test/v1", start.Envs["OMNARA_API_URL"])
	assert.Equal(t, "machine-token", start.Envs["OMNARA_MACHINE_TOKEN"])
	assert.Equal(t, "value", start.Envs["USER_KEY"])
	assert.Equal(t, providers.ManagedBootScriptPayload(), start.Envs[providers.ManagedBootstrapScriptEnvVar])
	for _, key := range []string{
		daemonprotocol.SleepAfterEnvVar,
		daemonprotocol.WakeListenAddrEnvVar,
		daemonprotocol.SleepPlatformEnvVar,
	} {
		_, ok := start.Envs[key]
		assert.False(t, ok, "env has %s without sleep enabled", key)
	}
}

func TestProvisionWithSleepEnablesWake(t *testing.T) {
	api := newFakeAPI()
	provisioning := testProvisioning(t)
	provisioning.ProviderOptions = withRawOptions(t, map[string]any{
		"image":          "omnara/agent:latest",
		"sleep_after_ms": 45000,
	}).ProviderOptions
	result, err := testProvider(api).ProvisionMachine(t.Context(), uuid.New(), uuid.New(),
		provisioning, "machine-token", nil, true)
	require.NoError(t, err)
	assert.Equal(t, "http://offline.opensandbox.test/v1/sandboxes/sbx1", result.SandboxURL)
	require.Len(t, api.startRequests, 1)
	envs := api.startRequests[0].Envs
	assert.Equal(t, "45000", envs[daemonprotocol.SleepAfterEnvVar])
	assert.Equal(t, ":8377", envs[daemonprotocol.WakeListenAddrEnvVar])
	_, hasPlatform := envs[daemonprotocol.SleepPlatformEnvVar]
	assert.False(t, hasPlatform)
}

func TestProvisionSnapshotAndTemplateRequests(t *testing.T) {
	t.Run("snapshot", func(t *testing.T) {
		api := newFakeAPI()
		provisioning := withRawOptions(t, map[string]any{"snapshot_id": "snap-1"})
		_, err := testProvider(api).ProvisionMachine(t.Context(), uuid.New(), uuid.New(), provisioning,
			"token", nil, true)
		require.NoError(t, err)
		require.Len(t, api.creates, 1)
		create := api.creates[0]
		assert.Nil(t, create.Image)
		assert.Equal(t, "snap-1", create.SnapshotID)
		assert.Nil(t, create.Entrypoint)
		assert.Equal(t, map[string]string{"cpu": "2", "memory": "2048Mi"}, create.ResourceLimits)
	})
	t.Run("template", func(t *testing.T) {
		api := newFakeAPI()
		provisioning := withRawOptions(t, map[string]any{"template_id": "tpl_1"})
		_, err := testProvider(api).ProvisionMachine(t.Context(), uuid.New(), uuid.New(), provisioning,
			"token", nil, true)
		require.NoError(t, err)
		require.Len(t, api.creates, 1)
		create := api.creates[0]
		assert.Nil(t, create.Image)
		assert.Equal(t, "tpl_1", create.TemplateID)
		assert.Nil(t, create.Entrypoint)
		assert.Nil(t, create.ResourceLimits)
		assert.Equal(t, createTimeoutSeconds, create.Timeout)
	})
}

func TestProvisionWaitsForRunningAndEndpoint(t *testing.T) {
	api := newFakeAPI()
	installationID, machineID := uuid.New(), uuid.New()
	metadata := mustMetadata(t, installationID, machineID)
	pending := sandbox{ID: "sbx1", Status: sandboxStatus{State: sandboxStatePending}, Metadata: metadata}
	running := sandbox{ID: "sbx1", Status: sandboxStatus{State: sandboxStateRunning}, Metadata: metadata}
	api.getResults = []sandbox{pending, running}
	api.endpointErrs = []error{
		apiError{StatusCode: http.StatusNotFound, Code: "KUBERNETES::POD_IP_NOT_AVAILABLE"},
		nil,
	}
	_, err := testProvider(api).ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t),
		"token", nil, true)
	require.NoError(t, err)
	assert.Equal(t, []string{"sbx1:44772", "sbx1:44772"}, api.endpoints)
}

func TestProvisionReportsTerminalSandbox(t *testing.T) {
	api := newFakeAPI()
	installationID, machineID := uuid.New(), uuid.New()
	api.getResults = []sandbox{{
		ID:       "sbx1",
		Status:   sandboxStatus{State: sandboxStateFailed, Reason: "runtime_error"},
		Metadata: mustMetadata(t, installationID, machineID),
	}}
	result, err := testProvider(api).ProvisionMachine(t.Context(), installationID, machineID,
		testProvisioning(t), "token", nil, true)
	require.ErrorIs(t, err, providers.ErrPermanent)
	require.ErrorContains(t, err, "runtime_error")
	assert.Equal(t, "sbx1", result.ProviderResourceID)
}

func TestProvisionRejectsForeignOwnership(t *testing.T) {
	api := newFakeAPI()
	installationID, machineID := uuid.New(), uuid.New()
	api.getResults = []sandbox{{
		ID:       "sbx1",
		Status:   sandboxStatus{State: sandboxStateRunning},
		Metadata: mustMetadata(t, installationID, uuid.New()),
	}}
	_, err := testProvider(api).ProvisionMachine(t.Context(), installationID, machineID,
		testProvisioning(t), "token", nil, true)
	require.ErrorContains(t, err, "ownership metadata")
	assert.Empty(t, api.startRequests)
}

func TestProvisionRetriesStartAfterAdoption(t *testing.T) {
	api := newFakeAPI()
	installationID, machineID := uuid.New(), uuid.New()
	p := testProvider(api)
	_, err := p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true)
	require.NoError(t, err)
	require.Len(t, api.creates, 1)

	api.startErr = errors.New("connection reset")
	// Same provider instance with createAttempted already set adopts the
	// existing sandbox instead of creating a second one.
	_, err = p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true)
	require.ErrorContains(t, err, "connection reset")
	assert.Len(t, api.creates, 1)
	assert.Len(t, api.startRequests, 2)
}

func TestCreateFailuresDecideWhetherToCreateAgain(t *testing.T) {
	for _, test := range []struct {
		name      string
		err       error
		permanent bool
	}{
		{name: "rate limited", err: apiError{StatusCode: http.StatusTooManyRequests}},
		{name: "unavailable", err: apiError{StatusCode: http.StatusServiceUnavailable}},
		{name: "bad request", err: apiError{StatusCode: http.StatusBadRequest}, permanent: true},
		{name: "unauthorized", err: apiError{StatusCode: http.StatusUnauthorized}, permanent: true},
		{name: "server error", err: apiError{StatusCode: http.StatusInternalServerError}},
		{name: "request timeout", err: apiError{StatusCode: http.StatusRequestTimeout}},
		{name: "conflict", err: apiError{StatusCode: http.StatusConflict}},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := newFakeAPI()
			api.createErr = test.err
			p := testProvider(api)
			installationID, machineID := uuid.New(), uuid.New()
			_, err := p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t),
				"token", nil, true)
			require.Error(t, err)
			assert.Equal(t, test.permanent, errors.Is(err, providers.ErrPermanent))
			status := apiStatusCode(test.err)
			if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
				require.False(t, p.createAttempted, "definite create failure should allow retrying create")
				api.createErr = nil
				_, err = p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t),
					"token", nil, true)
				require.NoError(t, err)
				assert.Len(t, api.creates, 2)
			} else if !test.permanent {
				require.True(t, p.createAttempted, "ambiguous create failure must discover first")
				api.createErr = nil
				api.addSandbox("sbx-discovered", mustMetadata(t, installationID, machineID))
				result, err := p.ProvisionMachine(t.Context(), installationID, machineID,
					testProvisioning(t), "token", nil, true)
				require.NoError(t, err)
				assert.Equal(t, "sbx-discovered", result.ProviderResourceID)
				assert.Len(t, api.creates, 1)
			}
		})
	}
}

func TestLostCreateResponseNeverCreatesDuplicate(t *testing.T) {
	api := newFakeAPI()
	api.createErr = errors.New("connection reset")
	installationID, machineID := uuid.New(), uuid.New()
	p := testProvider(api)
	_, err := p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true)
	require.ErrorContains(t, err, "connection reset")

	api.createErr = nil
	api.addSandbox("sbx-late", mustMetadata(t, installationID, machineID))
	api.hide = true
	_, err = p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true)
	require.ErrorContains(t, err, "outcome is unknown")
	api.hide = false
	result, err := p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(t), "token", nil, true)
	require.NoError(t, err)
	require.Equal(t, "sbx-late", result.ProviderResourceID)
	assert.Len(t, api.creates, 1)
}

func TestInspectAndDeleteCheckOwnership(t *testing.T) {
	installationID, machineID := uuid.New(), uuid.New()
	api := newFakeAPI()
	api.addSandbox("sbx-own", mustMetadata(t, installationID, machineID))
	api.addSandbox("sbx-other", mustMetadata(t, installationID, uuid.New()))
	p := testProvider(api)
	config := testProvisioning(t)

	id, found, err := p.InspectMachine(t.Context(), installationID, machineID, config, "")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "sbx-own", id)
	_, _, err = p.InspectMachine(t.Context(), installationID, machineID, config, "sbx-other")
	require.ErrorContains(t, err, "ownership")

	require.ErrorContains(t, p.DeleteMachine(t.Context(), installationID, machineID, config, ""), "required")
	require.ErrorContains(t, p.DeleteMachine(t.Context(), installationID, machineID, config, "sbx-other"), "ownership")
	require.NoError(t, p.DeleteMachine(t.Context(), installationID, machineID, config, "sbx-own"))
	require.NoError(t, p.DeleteMachine(t.Context(), installationID, machineID, config, "sbx-own"))
	assert.Equal(t, []string{"sbx-own"}, api.deleted)
}

func TestCheckConnectionListsSandboxes(t *testing.T) {
	require.NoError(t, testProvider(newFakeAPI()).CheckConnection(t.Context(), testProvisioning(t)))
	err := testProvider(&fakeAPI{findErr: apiError{StatusCode: http.StatusUnauthorized}}).
		CheckConnection(t.Context(), testProvisioning(t))
	require.Equal(t, http.StatusUnauthorized, apiStatusCode(err))
}
