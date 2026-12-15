package opensandbox

import (
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/stretchr/testify/require"
)

func TestObserveRuntimeStates(t *testing.T) {
	installationID := uuid.New()
	api := newFakeAPI()
	states := []string{
		sandboxStatePending,
		sandboxStateRunning,
		sandboxStatePausing,
		sandboxStatePaused,
		sandboxStateResuming,
		sandboxStateStopping,
		sandboxStateTerminated,
		sandboxStateFailed,
		"Bogus",
	}
	targets := make([]providers.RuntimeTarget, 0, len(states)+4)
	for _, state := range states {
		id := "sbx-" + state
		machineID := uuid.New()
		owned := mustMetadata(t, installationID, machineID)
		api.sandboxes[id] = sandbox{
			ID:       id,
			Status:   sandboxStatus{State: state},
			Metadata: owned,
		}
		targets = append(targets, providers.RuntimeTarget{
			InstallationID:     installationID,
			MachineID:          machineID,
			ProviderResourceID: id,
		})
	}
	foreignMachine := uuid.New()
	foreignID := "sbx-foreign"
	api.sandboxes[foreignID] = sandbox{
		ID:       foreignID,
		Status:   sandboxStatus{State: sandboxStateRunning},
		Metadata: mustMetadata(t, installationID, uuid.New()),
	}
	targets = append(targets, providers.RuntimeTarget{
		InstallationID:     installationID,
		MachineID:          foreignMachine,
		ProviderResourceID: foreignID,
	})
	goneMachine := uuid.New()
	targets = append(targets, providers.RuntimeTarget{
		InstallationID:     installationID,
		MachineID:          goneMachine,
		ProviderResourceID: "sbx-gone",
	})
	duplicateMachine := uuid.New()
	api.sandboxes["sbx-dupe"] = sandbox{
		ID:       "sbx-dupe",
		Status:   sandboxStatus{State: sandboxStateRunning},
		Metadata: mustMetadata(t, installationID, duplicateMachine),
	}
	targets = append(targets,
		providers.RuntimeTarget{
			InstallationID: installationID, MachineID: duplicateMachine, ProviderResourceID: "sbx-dupe",
		},
		providers.RuntimeTarget{
			InstallationID: installationID, MachineID: duplicateMachine, ProviderResourceID: "sbx-dupe",
		},
	)
	targets = append(targets, providers.RuntimeTarget{
		InstallationID: installationID, MachineID: uuid.New(), ProviderResourceID: " sbx-Running",
	})

	observations, err := testProvider(api).ObserveRuntimeStates(t.Context(), targets)
	require.NoError(t, err)
	got := make([]providers.RuntimeState, len(observations))
	for index, observation := range observations {
		got[index] = observation.State
	}
	require.Equal(t, []providers.RuntimeState{
		providers.RuntimeStateTransitional,
		providers.RuntimeStateRunning,
		providers.RuntimeStateTransitional,
		providers.RuntimeStateInactive,
		providers.RuntimeStateTransitional,
		providers.RuntimeStateTransitional,
		providers.RuntimeStateTerminated,
		providers.RuntimeStateTerminated,
		providers.RuntimeStateUnknown,
		providers.RuntimeStateUnknown,
		providers.RuntimeStateTerminated,
		providers.RuntimeStateUnknown,
		providers.RuntimeStateUnknown,
		providers.RuntimeStateUnknown,
	}, got)
}

func TestObserveRuntimeStateRequiresValidTarget(t *testing.T) {
	observation, err := testProvider(newFakeAPI()).ObserveRuntimeState(t.Context(), providers.RuntimeTarget{})
	require.NoError(t, err)
	require.Equal(t, providers.RuntimeStateUnknown, observation.State)
}
