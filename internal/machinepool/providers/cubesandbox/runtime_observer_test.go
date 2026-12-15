package cubesandbox

import (
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/stretchr/testify/require"
)

func TestObserveRuntimeStates(t *testing.T) {
	installationID := uuid.New()
	running, paused, pausing, foreign, gone, duplicate :=
		uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	api := &fakeAPI{}
	api.addSandbox("sbx-running", mustMetadata(t, installationID, running), 2, 2048)
	pausedSandbox := api.addSandbox("sbx-paused", mustMetadata(t, installationID, paused), 2, 2048)
	pausedSandbox.State = sandboxStatePaused
	api.sandboxes["sbx-paused"] = pausedSandbox
	pausingSandbox := api.addSandbox("sbx-pausing", mustMetadata(t, installationID, pausing), 2, 2048)
	pausingSandbox.State = sandboxStatePausing
	api.sandboxes["sbx-pausing"] = pausingSandbox
	api.addSandbox("sbx-foreign", mustMetadata(t, installationID, uuid.New()), 2, 2048)
	targets := []providers.RuntimeTarget{
		{InstallationID: installationID, MachineID: running, ProviderResourceID: "sbx-running"},
		{InstallationID: installationID, MachineID: paused, ProviderResourceID: "sbx-paused"},
		{InstallationID: installationID, MachineID: pausing, ProviderResourceID: "sbx-pausing"},
		{InstallationID: installationID, MachineID: foreign, ProviderResourceID: "sbx-foreign"},
		{InstallationID: installationID, MachineID: gone, ProviderResourceID: "sbx-gone"},
		{InstallationID: installationID, MachineID: duplicate, ProviderResourceID: "sbx-dup"},
		{InstallationID: installationID, MachineID: duplicate, ProviderResourceID: "sbx-dup"},
		{InstallationID: installationID, MachineID: uuid.New(), ProviderResourceID: " sbx-running"},
	}
	observations, err := testProvider(api).ObserveRuntimeStates(t.Context(), targets)
	require.NoError(t, err)
	states := make([]providers.RuntimeState, len(observations))
	for index, observation := range observations {
		states[index] = observation.State
	}
	require.Equal(t, []providers.RuntimeState{
		providers.RuntimeStateRunning,
		providers.RuntimeStateInactive,
		providers.RuntimeStateTransitional,
		providers.RuntimeStateUnknown,
		providers.RuntimeStateTerminated,
		providers.RuntimeStateUnknown,
		providers.RuntimeStateUnknown,
		providers.RuntimeStateUnknown,
	}, states)
}
