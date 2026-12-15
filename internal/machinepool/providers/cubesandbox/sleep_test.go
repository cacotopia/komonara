package cubesandbox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sleepOptions(t *testing.T, value any) map[string]any {
	t.Helper()
	return map[string]any{"template": "claude", "sleep_after_ms": value}
}

func TestProviderOptionsValidateSleepAfter(t *testing.T) {
	valid := sleepOptions(t, 30000)
	raw := map[string]json.RawMessage{}
	for key, value := range valid {
		raw[key] = rawJSON(t, value)
	}
	parsed, err := parseProviderOptions(raw)
	require.NoError(t, err)
	require.Equal(t, 30000, parsed.SleepAfterMS)

	for _, value := range []any{29999, int(daemonprotocol.MaximumSleepAfterMS + 1)} {
		raw := map[string]json.RawMessage{}
		for key, option := range sleepOptions(t, value) {
			raw[key] = rawJSON(t, option)
		}
		_, err := parseProviderOptions(raw)
		require.ErrorContains(t, err, "sleep_after_ms")
	}
}

func TestProvisionWithSleepEnablesWakeAndPauseLifecycle(t *testing.T) {
	api := testFakeAPI()
	provisioning := testProvisioning(t)
	provisioning.ProviderOptions = map[string]json.RawMessage{
		"template":       rawJSON(t, "claude"),
		"sleep_after_ms": rawJSON(t, 45000),
	}
	result, err := testProvider(api).ProvisionMachine(t.Context(), uuid.New(), uuid.New(),
		provisioning, "machine-token", nil, true)
	require.NoError(t, err)
	require.Len(t, api.creates, 1)
	create := api.creates[0]
	require.NotNil(t, create.Lifecycle)
	assert.Equal(t, "pause", create.Lifecycle.OnTimeout)
	assert.True(t, create.Lifecycle.AutoResume)
	assert.Equal(t, "https://8377-sbx1.cube.app/", result.SandboxURL)

	require.Len(t, api.starts, 1)
	envs := api.starts[0].Process.Envs
	assert.Equal(t, "45000", envs[daemonprotocol.SleepAfterEnvVar])
	assert.Equal(t, ":8377", envs[daemonprotocol.WakeListenAddrEnvVar])
	_, hasPlatform := envs[daemonprotocol.SleepPlatformEnvVar]
	assert.False(t, hasPlatform)
}

func TestProvisionWithoutSleepKeepsSandboxAwake(t *testing.T) {
	api := testFakeAPI()
	result, err := testProvider(api).ProvisionMachine(t.Context(), uuid.New(), uuid.New(),
		testProvisioning(t), "machine-token", nil, true)
	require.NoError(t, err)
	assert.Empty(t, result.SandboxURL)
	require.Len(t, api.creates, 1)
	assert.Nil(t, api.creates[0].Lifecycle)
	require.Len(t, api.starts, 1)
	for _, key := range []string{
		daemonprotocol.SleepAfterEnvVar,
		daemonprotocol.WakeListenAddrEnvVar,
		daemonprotocol.SleepPlatformEnvVar,
	} {
		_, ok := api.starts[0].Process.Envs[key]
		assert.False(t, ok, "env has %s without sleep enabled", key)
	}
}

func TestSleepMachinePausesRunningSandboxIdempotently(t *testing.T) {
	api := testFakeAPI()
	api.addSandbox("sbx1", map[string]string{}, 2, 2048)
	p := testProvider(api)

	require.NoError(t, p.SleepMachine(t.Context(), providers.SleepMachineInput{ProviderResourceID: "sbx1"}))
	require.Equal(t, []string{"sbx1"}, api.paused)
	assert.Equal(t, sandboxStatePaused, api.sandboxes["sbx1"].State)

	require.NoError(t, p.SleepMachine(t.Context(), providers.SleepMachineInput{ProviderResourceID: "sbx1"}))
	require.Equal(t, []string{"sbx1"}, api.paused, "already paused sandbox must not pause again")
}

func TestSleepMachineWaitsAndRetriesTransitions(t *testing.T) {
	t.Run("pausing then paused", func(t *testing.T) {
		api := testFakeAPI()
		api.addSandbox("sbx1", map[string]string{}, 2, 2048)
		paused := api.sandboxes["sbx1"]
		paused.State = sandboxStatePaused
		pausing := paused
		pausing.State = sandboxStatePausing
		api.getResults = []sandbox{pausing, paused}

		require.NoError(t, testProvider(api).SleepMachine(t.Context(),
			providers.SleepMachineInput{ProviderResourceID: "sbx1"}))
		assert.Empty(t, api.paused)
	})

	t.Run("pause conflict retried", func(t *testing.T) {
		api := testFakeAPI()
		api.addSandbox("sbx1", map[string]string{}, 2, 2048)
		api.pauseErr = []error{apiError{StatusCode: http.StatusConflict}, nil}

		require.NoError(t, testProvider(api).SleepMachine(t.Context(),
			providers.SleepMachineInput{ProviderResourceID: "sbx1"}))
		assert.Equal(t, []string{"sbx1", "sbx1"}, api.paused)
		assert.Equal(t, sandboxStatePaused, api.sandboxes["sbx1"].State)
	})

	t.Run("transient lookup error retried", func(t *testing.T) {
		api := testFakeAPI()
		api.addSandbox("sbx1", map[string]string{}, 2, 2048)
		api.getErrs = []error{apiError{StatusCode: http.StatusServiceUnavailable}}

		require.NoError(t, testProvider(api).SleepMachine(t.Context(),
			providers.SleepMachineInput{ProviderResourceID: "sbx1"}))
		assert.Equal(t, []string{"sbx1"}, api.paused)
	})
}

func TestSleepMachineReportsUnusableSandboxes(t *testing.T) {
	require.ErrorContains(t, testProvider(testFakeAPI()).SleepMachine(t.Context(),
		providers.SleepMachineInput{}), "requires a provider resource id")

	api := testFakeAPI()
	require.ErrorContains(t, testProvider(api).SleepMachine(t.Context(),
		providers.SleepMachineInput{ProviderResourceID: "sbx-missing"}), "was not found")

	unknown := testFakeAPI()
	unknown.addSandbox("sbx1", map[string]string{}, 2, 2048)
	current := unknown.sandboxes["sbx1"]
	current.State = sandboxStateUnknown
	unknown.sandboxes["sbx1"] = current
	require.ErrorContains(t, testProvider(unknown).SleepMachine(t.Context(),
		providers.SleepMachineInput{ProviderResourceID: "sbx1"}), `cannot sleep from state "unknown"`)

	rejected := testFakeAPI()
	rejected.addSandbox("sbx1", map[string]string{}, 2, 2048)
	rejected.pauseErr = []error{apiError{StatusCode: http.StatusBadRequest}}
	err := testProvider(rejected).SleepMachine(t.Context(),
		providers.SleepMachineInput{ProviderResourceID: "sbx1"})
	require.ErrorContains(t, err, "HTTP 400")
	assert.Equal(t, []string{"sbx1"}, rejected.paused)

	pausing := testFakeAPI()
	pausing.addSandbox("sbx1", map[string]string{}, 2, 2048)
	current = pausing.sandboxes["sbx1"]
	current.State = sandboxStatePausing
	pausing.sandboxes["sbx1"] = current
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, testProvider(pausing).SleepMachine(ctx,
		providers.SleepMachineInput{ProviderResourceID: "sbx1"}), context.DeadlineExceeded)
}

func TestWakeMachineResumesPausedSandboxAndPokesListener(t *testing.T) {
	api := testFakeAPI()
	api.addSandbox("sbx1", map[string]string{}, 2, 2048)
	current := api.sandboxes["sbx1"]
	current.State = sandboxStatePaused
	api.sandboxes["sbx1"] = current

	require.NoError(t, testProvider(api).WakeMachine(t.Context(),
		providers.WakeMachineInput{ProviderResourceID: "sbx1"}))
	assert.Equal(t, []string{"sbx1"}, api.connects)
	assert.Equal(t, []string{"sbx1"}, api.pokes)
	assert.Equal(t, sandboxStateRunning, api.sandboxes["sbx1"].State)
}

func TestWakeMachinePokesRunningSandboxWithoutResuming(t *testing.T) {
	api := testFakeAPI()
	api.addSandbox("sbx1", map[string]string{}, 2, 2048)
	require.NoError(t, testProvider(api).WakeMachine(t.Context(),
		providers.WakeMachineInput{ProviderResourceID: "sbx1"}))
	assert.Empty(t, api.connects)
	assert.Equal(t, []string{"sbx1"}, api.pokes)
}

func TestWakeMachineRetriesResumeAndPoke(t *testing.T) {
	t.Run("resume retried", func(t *testing.T) {
		api := testFakeAPI()
		api.addSandbox("sbx1", map[string]string{}, 2, 2048)
		current := api.sandboxes["sbx1"]
		current.State = sandboxStatePaused
		api.sandboxes["sbx1"] = current
		api.connectErr = []error{
			apiError{StatusCode: http.StatusConflict},
			apiError{StatusCode: http.StatusServiceUnavailable},
			nil,
		}
		require.NoError(t, testProvider(api).WakeMachine(t.Context(),
			providers.WakeMachineInput{ProviderResourceID: "sbx1"}))
		assert.Equal(t, []string{"sbx1", "sbx1", "sbx1"}, api.connects)
		assert.Equal(t, []string{"sbx1"}, api.pokes)
	})

	t.Run("poke retried", func(t *testing.T) {
		api := testFakeAPI()
		api.addSandbox("sbx1", map[string]string{}, 2, 2048)
		api.pokeErr = []error{
			errors.New("process exited with status 7"),
			apiError{StatusCode: http.StatusServiceUnavailable},
			nil,
		}
		require.NoError(t, testProvider(api).WakeMachine(t.Context(),
			providers.WakeMachineInput{ProviderResourceID: "sbx1"}))
		assert.Equal(t, []string{"sbx1", "sbx1", "sbx1"}, api.pokes)
	})

	t.Run("lookup retried", func(t *testing.T) {
		api := testFakeAPI()
		api.addSandbox("sbx1", map[string]string{}, 2, 2048)
		api.getErrs = []error{apiError{StatusCode: http.StatusTooManyRequests}}
		require.NoError(t, testProvider(api).WakeMachine(t.Context(),
			providers.WakeMachineInput{ProviderResourceID: "sbx1"}))
		assert.Equal(t, []string{"sbx1"}, api.pokes)
	})
}

func TestWakeMachineReportsUnusableSandboxes(t *testing.T) {
	require.ErrorContains(t, testProvider(testFakeAPI()).WakeMachine(t.Context(),
		providers.WakeMachineInput{}), "requires a provider resource id")

	api := testFakeAPI()
	require.ErrorContains(t, testProvider(api).WakeMachine(t.Context(),
		providers.WakeMachineInput{ProviderResourceID: "sbx-missing"}), "was not found")

	unknown := testFakeAPI()
	unknown.addSandbox("sbx1", map[string]string{}, 2, 2048)
	current := unknown.sandboxes["sbx1"]
	current.State = sandboxStateUnknown
	unknown.sandboxes["sbx1"] = current
	require.ErrorContains(t, testProvider(unknown).WakeMachine(t.Context(),
		providers.WakeMachineInput{ProviderResourceID: "sbx1"}), `cannot wake from state "unknown"`)

	rejected := testFakeAPI()
	rejected.addSandbox("sbx1", map[string]string{}, 2, 2048)
	current = rejected.sandboxes["sbx1"]
	current.State = sandboxStatePaused
	rejected.sandboxes["sbx1"] = current
	rejected.connectErr = []error{apiError{StatusCode: http.StatusUnauthorized}}
	err := testProvider(rejected).WakeMachine(t.Context(),
		providers.WakeMachineInput{ProviderResourceID: "sbx1"})
	require.ErrorContains(t, err, "HTTP 401")
	assert.Empty(t, rejected.pokes)

	unanswered := testFakeAPI()
	unanswered.addSandbox("sbx1", map[string]string{}, 2, 2048)
	for range 100 {
		unanswered.pokeErr = append(unanswered.pokeErr, errors.New("process exited with status 7"))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	err = testProvider(unanswered).WakeMachine(ctx,
		providers.WakeMachineInput{ProviderResourceID: "sbx1"})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "status 7")
}

func TestWakeMachineWaitForPausingThenResumes(t *testing.T) {
	api := testFakeAPI()
	api.addSandbox("sbx1", map[string]string{}, 2, 2048)
	paused := api.sandboxes["sbx1"]
	paused.State = sandboxStatePaused
	api.sandboxes["sbx1"] = paused
	pausing := paused
	pausing.State = sandboxStatePausing
	api.getResults = []sandbox{pausing}

	require.NoError(t, testProvider(api).WakeMachine(t.Context(),
		providers.WakeMachineInput{ProviderResourceID: "sbx1"}))
	assert.Equal(t, []string{"sbx1"}, api.connects)
	assert.Equal(t, []string{"sbx1"}, api.pokes)
}

func TestWakePokeCommandPokesLoopback(t *testing.T) {
	command := wakePokeCommand()
	require.True(t, strings.Contains(command, "http://127.0.0.1:8377/"), command)
}
