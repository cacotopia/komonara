package opensandbox

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSleepMachinePausesRunningSandboxIdempotently(t *testing.T) {
	api := newFakeAPI()
	api.addSandbox("sbx1", map[string]string{})
	p := testProvider(api)

	require.NoError(t, p.SleepMachine(t.Context(), providers.SleepMachineInput{ProviderResourceID: "sbx1"}))
	require.Equal(t, []string{"sbx1"}, api.paused)
	assert.Equal(t, sandboxStatePaused, api.sandboxes["sbx1"].Status.State)

	require.NoError(t, p.SleepMachine(t.Context(), providers.SleepMachineInput{ProviderResourceID: "sbx1"}))
	require.Equal(t, []string{"sbx1"}, api.paused, "already paused sandbox must not pause again")
}

func TestSleepMachineWaitsAndRetriesTransitions(t *testing.T) {
	t.Run("pausing then paused", func(t *testing.T) {
		api := newFakeAPI()
		pausing := sandbox{ID: "sbx1", Status: sandboxStatus{State: sandboxStatePausing}}
		paused := sandbox{ID: "sbx1", Status: sandboxStatus{State: sandboxStatePaused}}
		api.getResults = []sandbox{pausing, paused}
		require.NoError(t, testProvider(api).SleepMachine(t.Context(),
			providers.SleepMachineInput{ProviderResourceID: "sbx1"}))
		assert.Empty(t, api.paused)
	})

	t.Run("pause conflict retried", func(t *testing.T) {
		api := newFakeAPI()
		api.addSandbox("sbx1", map[string]string{})
		api.pauseErr = []error{apiError{StatusCode: http.StatusConflict}, nil}
		require.NoError(t, testProvider(api).SleepMachine(t.Context(),
			providers.SleepMachineInput{ProviderResourceID: "sbx1"}))
		assert.Equal(t, []string{"sbx1", "sbx1"}, api.paused)
		assert.Equal(t, sandboxStatePaused, api.sandboxes["sbx1"].Status.State)
	})

	t.Run("transient lookup error retried", func(t *testing.T) {
		api := newFakeAPI()
		api.addSandbox("sbx1", map[string]string{})
		api.getErrs = []error{apiError{StatusCode: http.StatusServiceUnavailable}}
		require.NoError(t, testProvider(api).SleepMachine(t.Context(),
			providers.SleepMachineInput{ProviderResourceID: "sbx1"}))
		assert.Equal(t, []string{"sbx1"}, api.paused)
	})
}

func TestSleepMachineReportsUnusableSandboxes(t *testing.T) {
	require.ErrorContains(t, testProvider(newFakeAPI()).SleepMachine(t.Context(),
		providers.SleepMachineInput{}), "requires a provider resource id")

	api := newFakeAPI()
	require.ErrorContains(t, testProvider(api).SleepMachine(t.Context(),
		providers.SleepMachineInput{ProviderResourceID: "sbx-missing"}), "was not found")

	for _, state := range []string{sandboxStatePending, sandboxStateFailed, sandboxStateTerminated} {
		api := newFakeAPI()
		api.sandboxes["sbx1"] = sandbox{ID: "sbx1", Status: sandboxStatus{State: state}}
		require.ErrorContains(t, testProvider(api).SleepMachine(t.Context(),
			providers.SleepMachineInput{ProviderResourceID: "sbx1"}), "cannot sleep from state")
	}

	rejected := newFakeAPI()
	rejected.addSandbox("sbx1", map[string]string{})
	rejected.pauseErr = []error{apiError{StatusCode: http.StatusBadRequest}}
	err := testProvider(rejected).SleepMachine(t.Context(),
		providers.SleepMachineInput{ProviderResourceID: "sbx1"})
	require.ErrorContains(t, err, "HTTP 400")
	assert.Equal(t, []string{"sbx1"}, rejected.paused)

	pausing := newFakeAPI()
	pausing.sandboxes["sbx1"] = sandbox{ID: "sbx1", Status: sandboxStatus{State: sandboxStatePausing}}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, testProvider(pausing).SleepMachine(ctx,
		providers.SleepMachineInput{ProviderResourceID: "sbx1"}), context.DeadlineExceeded)
}

func TestWakeMachineResumesPausedSandboxAndPokesListener(t *testing.T) {
	api := newFakeAPI()
	api.addSandbox("sbx1", map[string]string{})
	current := api.sandboxes["sbx1"]
	current.Status.State = sandboxStatePaused
	api.sandboxes["sbx1"] = current

	require.NoError(t, testProvider(api).WakeMachine(t.Context(),
		providers.WakeMachineInput{ProviderResourceID: "sbx1"}))
	assert.Equal(t, []string{"sbx1"}, api.resumed)
	require.Len(t, api.runRequests, 1)
	run := api.runRequests[0]
	assert.False(t, run.Background)
	assert.Equal(t, []string{"/bin/sh", "-c", wakePokeCommand()}, run.Argv)
	assert.Equal(t, int64(5000), run.Timeout)
	assert.Contains(t, run.Argv[2], "http://127.0.0.1:8377/")
	assert.Equal(t, sandboxStateRunning, api.sandboxes["sbx1"].Status.State)
}

func TestWakeMachinePokesRunningSandboxWithoutResuming(t *testing.T) {
	api := newFakeAPI()
	api.addSandbox("sbx1", map[string]string{})
	require.NoError(t, testProvider(api).WakeMachine(t.Context(),
		providers.WakeMachineInput{ProviderResourceID: "sbx1"}))
	assert.Empty(t, api.resumed)
	assert.Len(t, api.runRequests, 1)
}

func TestWakeMachineRetriesResumeEndpointAndPoke(t *testing.T) {
	t.Run("resume retried", func(t *testing.T) {
		api := newFakeAPI()
		api.addSandbox("sbx1", map[string]string{})
		current := api.sandboxes["sbx1"]
		current.Status.State = sandboxStatePaused
		api.sandboxes["sbx1"] = current
		api.resumeErr = []error{
			apiError{StatusCode: http.StatusConflict},
			apiError{StatusCode: http.StatusServiceUnavailable},
			nil,
		}
		require.NoError(t, testProvider(api).WakeMachine(t.Context(),
			providers.WakeMachineInput{ProviderResourceID: "sbx1"}))
		assert.Equal(t, []string{"sbx1", "sbx1", "sbx1"}, api.resumed)
		assert.Len(t, api.runRequests, 1)
	})

	t.Run("endpoint pending retried", func(t *testing.T) {
		api := newFakeAPI()
		api.addSandbox("sbx1", map[string]string{})
		api.endpointErrs = []error{
			apiError{StatusCode: http.StatusNotFound, Code: "KUBERNETES::POD_IP_NOT_AVAILABLE"},
			nil,
		}
		require.NoError(t, testProvider(api).WakeMachine(t.Context(),
			providers.WakeMachineInput{ProviderResourceID: "sbx1"}))
		assert.Equal(t, []string{"sbx1:44772", "sbx1:44772"}, api.endpoints)
		assert.Len(t, api.runRequests, 1)
	})

	t.Run("poke retried", func(t *testing.T) {
		api := newFakeAPI()
		api.addSandbox("sbx1", map[string]string{})
		api.runErrs = []error{
			errors.New("command failed"),
			apiError{StatusCode: http.StatusServiceUnavailable},
			nil,
		}
		require.NoError(t, testProvider(api).WakeMachine(t.Context(),
			providers.WakeMachineInput{ProviderResourceID: "sbx1"}))
		assert.Len(t, api.runRequests, 3)
	})

	t.Run("lookup retried", func(t *testing.T) {
		api := newFakeAPI()
		api.addSandbox("sbx1", map[string]string{})
		api.getErrs = []error{apiError{StatusCode: http.StatusTooManyRequests}}
		require.NoError(t, testProvider(api).WakeMachine(t.Context(),
			providers.WakeMachineInput{ProviderResourceID: "sbx1"}))
		assert.Len(t, api.runRequests, 1)
	})
}

func TestWakeMachineWaitsForResumingTransition(t *testing.T) {
	api := newFakeAPI()
	api.addSandbox("sbx1", map[string]string{})
	resuming := sandbox{ID: "sbx1", Status: sandboxStatus{State: sandboxStateResuming}}
	running := sandbox{ID: "sbx1", Status: sandboxStatus{State: sandboxStateRunning}}
	api.getResults = []sandbox{resuming, running}
	require.NoError(t, testProvider(api).WakeMachine(t.Context(),
		providers.WakeMachineInput{ProviderResourceID: "sbx1"}))
	assert.Empty(t, api.resumed)
	assert.Len(t, api.runRequests, 1)
}

func TestWakeMachineReportsUnusableSandboxes(t *testing.T) {
	require.ErrorContains(t, testProvider(newFakeAPI()).WakeMachine(t.Context(),
		providers.WakeMachineInput{}), "requires a provider resource id")

	api := newFakeAPI()
	require.ErrorContains(t, testProvider(api).WakeMachine(t.Context(),
		providers.WakeMachineInput{ProviderResourceID: "sbx-missing"}), "was not found")

	for _, state := range []string{sandboxStateFailed, sandboxStateTerminated, "Bogus"} {
		api := newFakeAPI()
		api.sandboxes["sbx1"] = sandbox{ID: "sbx1", Status: sandboxStatus{State: state}}
		require.ErrorContains(t, testProvider(api).WakeMachine(t.Context(),
			providers.WakeMachineInput{ProviderResourceID: "sbx1"}), "cannot wake from state")
	}

	rejected := newFakeAPI()
	rejected.addSandbox("sbx1", map[string]string{})
	current := rejected.sandboxes["sbx1"]
	current.Status.State = sandboxStatePaused
	rejected.sandboxes["sbx1"] = current
	rejected.resumeErr = []error{apiError{StatusCode: http.StatusUnauthorized}}
	err := testProvider(rejected).WakeMachine(t.Context(),
		providers.WakeMachineInput{ProviderResourceID: "sbx1"})
	require.ErrorContains(t, err, "HTTP 401")
	assert.Empty(t, rejected.runRequests)

	unanswered := newFakeAPI()
	unanswered.addSandbox("sbx1", map[string]string{})
	for range 100 {
		unanswered.runErrs = append(unanswered.runErrs, errors.New("command failed"))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	err = testProvider(unanswered).WakeMachine(ctx,
		providers.WakeMachineInput{ProviderResourceID: "sbx1"})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "command failed")
}

func TestWakePokeCommandPokesLoopback(t *testing.T) {
	command := wakePokeCommand()
	require.True(t, strings.Contains(command, "http://127.0.0.1:8377/"), command)
}
