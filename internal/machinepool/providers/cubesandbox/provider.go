package cubesandbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

const (
	provisioningTimeout  = time.Minute
	wakeTimeout          = time.Minute
	sleepTimeout         = time.Minute
	defaultPollDelay     = 500 * time.Millisecond
	createTimeoutSeconds = 300
	maxTimeoutSeconds    = 30 * 24 * 60 * 60
	daemonProcessTag     = "omnara-daemon"
	launcherLockPath     = "/tmp/omnara-launcher.lock"
	installationLabel    = "omnara-installation"
	machineLabel         = "omnara-machine"
)

type provider struct {
	api             apiClient
	omnaraAPIURL    string
	envdScheme      string
	pollDelay       time.Duration
	createAttempted bool
}

func (*provider) ProvisioningTimeout() time.Duration {
	return provisioningTimeout
}

// PrepareProvisioning returns the configured machine size and verifies the
// template exists and is ready without mutating any external resource.
func (p *provider) PrepareProvisioning(
	ctx context.Context,
	machineProvisioning executionstore.MachineProvisioningConfig,
) (executionstore.MachineResourceFacts, error) {
	options, err := parseProviderOptions(machineProvisioning.ProviderOptions)
	if err != nil {
		return executionstore.MachineResourceFacts{}, err
	}
	if machineProvisioning.CPU == nil || machineProvisioning.MemoryMB == nil {
		return executionstore.MachineResourceFacts{}, errors.New(
			"cubesandbox machine config requires cpu and memory_mb; template-defined sizing is not available",
		)
	}
	detail, err := p.api.GetTemplate(ctx, options.Template)
	if err != nil {
		if transientAPIError(err) {
			return executionstore.MachineResourceFacts{},
				fmt.Errorf("check cubesandbox template %q: %w: %w", options.Template, err, storeerr.ErrMachineProviderUnavailable)
		}
		return executionstore.MachineResourceFacts{}, fmt.Errorf("check cubesandbox template %q: %w", options.Template, err)
	}
	if detail.Status != "" && detail.Status != templateReady {
		return executionstore.MachineResourceFacts{}, fmt.Errorf(
			"cubesandbox template %q is not ready (status %q): %w",
			options.Template, detail.Status, providers.ErrPermanent,
		)
	}
	return executionstore.MachineResourceFacts{
		CPU:      machineProvisioning.CPU,
		MemoryMB: machineProvisioning.MemoryMB,
	}, nil
}

func (*provider) ValidateMachineConfig(executionstore.MachineProvisioningConfig, map[string]string) error {
	return nil
}

func (p *provider) ProvisionMachine(
	ctx context.Context,
	installationID, machineID uuid.UUID,
	machineProvisioning executionstore.MachineProvisioningConfig,
	machineToken string,
	machineEnv map[string]string,
	firstAttempt bool,
) (providers.ProvisionMachineResult, error) {
	var result providers.ProvisionMachineResult
	options, err := parseProviderOptions(machineProvisioning.ProviderOptions)
	if err != nil {
		return result, err
	}
	if machineProvisioning.CPU == nil || machineProvisioning.MemoryMB == nil {
		return result, errors.New("cubesandbox machine config requires cpu and memory_mb")
	}
	metadata, err := ownershipMetadata(installationID, machineID)
	if err != nil {
		return result, err
	}
	host, err := providers.MachineTokenProxyHost(p.omnaraAPIURL)
	if err != nil {
		return result, err
	}
	env, err := providers.BuildManagedMachineEnv(
		p.omnaraAPIURL,
		daemonprotocol.ProviderInjectedMachineToken,
		options.StartupScript,
		machineEnv,
	)
	if err != nil {
		return result, err
	}
	env[providers.ManagedBootstrapScriptEnvVar] = providers.ManagedBootScriptPayload()
	var lifecycle *sandboxLifecycle
	if options.SleepAfterMS > 0 {
		env[daemonprotocol.SleepAfterEnvVar] = strconv.Itoa(options.SleepAfterMS)
		env[daemonprotocol.WakeListenAddrEnvVar] = ":" + strconv.Itoa(daemonprotocol.WakeListenerPort)
		lifecycle = &sandboxLifecycle{OnTimeout: "pause", AutoResume: true}
	}

	if firstAttempt && !p.createAttempted {
		p.createAttempted = true
		created, err := p.api.CreateSandbox(ctx, createSandboxRequest{
			TemplateID: options.Template,
			Timeout:    createTimeoutSeconds,
			CPUMilli:   *machineProvisioning.CPU * 1000,
			MemoryMB:   *machineProvisioning.MemoryMB,
			Metadata:   metadata,
			Network:    p.sandboxNetwork(host, machineToken),
			Lifecycle:  lifecycle,
		})
		if err != nil {
			status := apiStatusCode(err)
			if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable || isDialError(err) {
				p.createAttempted = false
			} else if status >= 400 && status < 500 && status != http.StatusRequestTimeout {
				return result, fmt.Errorf("create cubesandbox sandbox: %w: %w", err, providers.ErrPermanent)
			}
			return result, fmt.Errorf("create cubesandbox sandbox: %w", err)
		}
		result.ProviderResourceID = created.SandboxID
	} else {
		id, found, err := p.InspectMachine(ctx, installationID, machineID, machineProvisioning, "")
		if err != nil {
			return result, err
		}
		if !found {
			return result, errors.New(
				"cubesandbox create outcome is unknown; waiting to discover the existing sandbox instead of creating a duplicate",
			)
		}
		result.ProviderResourceID = id
	}
	if result.ProviderResourceID == "" {
		return providers.ProvisionMachineResult{}, errors.New("cubesandbox sandbox is missing its id")
	}
	target, found, err := p.api.GetSandbox(ctx, result.ProviderResourceID)
	if err != nil {
		return result, err
	}
	if !found {
		return result, fmt.Errorf("cubesandbox sandbox %q was not found", result.ProviderResourceID)
	}
	if !ownedBy(target, metadata) {
		return result, fmt.Errorf("cubesandbox sandbox %q does not have the expected ownership metadata", target.SandboxID)
	}
	if target.Domain == "" {
		return result, fmt.Errorf(
			"cubesandbox sandbox %q has no access domain; configure CubeProxy sandbox-domain before provisioning: %w",
			target.SandboxID, providers.ErrPermanent,
		)
	}
	if machineProvisioning.CPU == nil || machineProvisioning.MemoryMB == nil ||
		target.CPUCount != *machineProvisioning.CPU || target.MemoryMB != *machineProvisioning.MemoryMB {
		return result, fmt.Errorf(
			"cubesandbox sandbox %q has cpu=%d memory_mb=%d, not the resolved machine size: %w",
			target.SandboxID,
			target.CPUCount,
			target.MemoryMB,
			providers.ErrPermanent,
		)
	}
	if err := p.api.ExtendTimeout(ctx, target.SandboxID, maxTimeoutSeconds); err != nil {
		return result, err
	}
	if options.SleepAfterMS > 0 {
		result.SandboxURL = p.wakeURL(target)
	}
	return result, p.startDaemonUnlessRunning(ctx, target, env)
}

func (p *provider) sandboxNetwork(host, machineToken string) networkConfig {
	return networkConfig{Rules: map[string][]networkRule{host: {{Transform: networkTransform{
		Headers: map[string]string{daemonprotocol.MachineTokenHeader: machineToken},
	}}}}}
}

// startDaemonUnlessRunning starts the managed daemon launcher. Process listing
// is best effort: deployments without the envd List RPC fall back to the
// symfile lock inside the launcher, which makes a retried Start harmless.
func (p *provider) startDaemonUnlessRunning(ctx context.Context, target sandbox, env map[string]string) error {
	processes, err := p.api.ListProcesses(ctx, target)
	switch {
	case err == nil:
		if slices.ContainsFunc(processes, func(current process) bool { return current.Tag == daemonProcessTag }) {
			return nil
		}
	case errors.Is(err, ErrProcessListUnsupported):
		// Fall through to Start; the launcher guard prevents duplicate daemons.
	default:
		return err
	}
	launcher := daemonLauncherArgs()
	return p.api.StartProcess(ctx, target, startProcessRequest{
		Process: processConfig{Cmd: launcher[0], Args: launcher[1:], Envs: env},
		Tag:     daemonProcessTag,
		Stdin:   false,
	})
}

func daemonLauncherArgs() []string {
	args := providers.ManagedDaemonLauncherArgs()
	args[2] = launcherGuard(launcherLockPath) + args[2]
	return args
}

func launcherGuard(lockPath string) string {
	return "l=" + lockPath + `;n=0;while ! ln -s $$ "$l.$n" 2>/dev/null;do p=$(readlink "$l.$n" 2>/dev/null)||exit 1;` +
		`kill -0 "$p" 2>/dev/null&&exit 0;n=$((n+1));done;`
}

func (p *provider) InspectMachine(
	ctx context.Context,
	installationID, machineID uuid.UUID,
	_ executionstore.MachineProvisioningConfig,
	providerResourceID string,
) (string, bool, error) {
	metadata, err := ownershipMetadata(installationID, machineID)
	if err != nil {
		return "", false, err
	}
	var target sandbox
	if providerResourceID == "" {
		owned, err := p.api.FindSandboxes(ctx, metadata)
		if err != nil || len(owned) == 0 {
			return "", false, err
		}
		if len(owned) > 1 {
			return "", false, errors.New("multiple cubesandbox sandboxes have the same Omnara ownership")
		}
		target = owned[0]
	} else {
		var found bool
		target, found, err = p.api.GetSandbox(ctx, providerResourceID)
		if err != nil || !found {
			return "", false, err
		}
	}
	if target.SandboxID == "" || !ownedBy(target, metadata) {
		return "", false, fmt.Errorf("cubesandbox sandbox %q does not have the expected ownership metadata", target.SandboxID)
	}
	return target.SandboxID, true, nil
}

func (p *provider) DeleteMachine(
	ctx context.Context,
	installationID, machineID uuid.UUID,
	machineProvisioning executionstore.MachineProvisioningConfig,
	providerResourceID string,
) error {
	if providerResourceID == "" {
		return errors.New("provider resource id is required")
	}
	resourceID, found, err := p.InspectMachine(ctx, installationID, machineID, machineProvisioning, providerResourceID)
	if err != nil || !found {
		return err
	}
	return p.api.DeleteSandbox(ctx, resourceID)
}

func (p *provider) CheckConnection(ctx context.Context, _ executionstore.MachineProvisioningConfig) error {
	_, err := p.api.FindSandboxes(ctx, nil)
	return err
}

func (p *provider) wakeURL(target sandbox) string {
	scheme := p.envdScheme
	if scheme == "" {
		scheme = defaultEnvdScheme
	}
	return scheme + "://" + strconv.Itoa(daemonprotocol.WakeListenerPort) + "-" +
		target.SandboxID + "." + target.Domain + "/"
}

// SleepMachine pauses the CubeSandbox sandbox so it releases CPU and memory
// while keeping the VM snapshot and the daemon's wake listener intact.
func (p *provider) SleepMachine(ctx context.Context, input providers.SleepMachineInput) error {
	if input.ProviderResourceID == "" {
		return errors.New("cubesandbox sleep requires a provider resource id")
	}
	sleepCtx, cancel := context.WithTimeout(ctx, sleepTimeout)
	defer cancel()
	for {
		current, found, err := p.api.GetSandbox(sleepCtx, input.ProviderResourceID)
		if err != nil {
			if transientAPIError(err) {
				if waitErr := p.waitPoll(sleepCtx, err); waitErr != nil {
					return fmt.Errorf(
						"sleep cubesandbox sandbox %q: %w",
						input.ProviderResourceID,
						errors.Join(err, waitErr),
					)
				}
				continue
			}
			return fmt.Errorf("get cubesandbox sandbox %q to sleep: %w", input.ProviderResourceID, err)
		}
		if !found {
			return fmt.Errorf("cubesandbox sandbox %q was not found", input.ProviderResourceID)
		}
		switch current.State {
		case sandboxStatePaused:
			return nil
		case sandboxStatePausing:
			if waitErr := p.waitPoll(sleepCtx, nil); waitErr != nil {
				return fmt.Errorf("wait for cubesandbox sandbox %q to pause: %w", input.ProviderResourceID, waitErr)
			}
		case sandboxStateRunning:
			err = p.api.PauseSandbox(sleepCtx, input.ProviderResourceID)
			if err == nil {
				return nil
			}
			if isNotFound(err) {
				return fmt.Errorf("cubesandbox sandbox %q was not found", input.ProviderResourceID)
			}
			if apiStatusCode(err) == http.StatusConflict || transientAPIError(err) {
				if waitErr := p.waitPoll(sleepCtx, err); waitErr != nil {
					return fmt.Errorf(
						"pause cubesandbox sandbox %q: %w",
						input.ProviderResourceID,
						errors.Join(err, waitErr),
					)
				}
				continue
			}
			return fmt.Errorf("pause cubesandbox sandbox %q: %w", input.ProviderResourceID, err)
		default:
			return fmt.Errorf(
				"cubesandbox sandbox %q cannot sleep from state %q",
				input.ProviderResourceID,
				current.State,
			)
		}
	}
}

// WakeMachine resumes a paused CubeSandbox sandbox and pokes the daemon's
// wake listener over envd. Both steps are idempotent across retries.
func (p *provider) WakeMachine(ctx context.Context, input providers.WakeMachineInput) error {
	if input.ProviderResourceID == "" {
		return errors.New("cubesandbox wake requires a provider resource id")
	}
	wakeCtx, cancel := context.WithTimeout(ctx, wakeTimeout)
	defer cancel()
	for {
		current, found, err := p.api.GetSandbox(wakeCtx, input.ProviderResourceID)
		if err != nil {
			if transientAPIError(err) {
				if waitErr := p.waitPoll(wakeCtx, err); waitErr != nil {
					return fmt.Errorf(
						"wake cubesandbox sandbox %q: %w",
						input.ProviderResourceID,
						errors.Join(err, waitErr),
					)
				}
				continue
			}
			return fmt.Errorf("get cubesandbox sandbox %q to wake: %w", input.ProviderResourceID, err)
		}
		if !found {
			return fmt.Errorf("cubesandbox sandbox %q was not found", input.ProviderResourceID)
		}
		switch current.State {
		case sandboxStateRunning:
			if err := p.api.PokeWakeListener(wakeCtx, current); err != nil {
				if waitErr := p.waitPoll(wakeCtx, err); waitErr != nil {
					return fmt.Errorf(
						"wake cubesandbox sandbox %q: %w",
						input.ProviderResourceID,
						errors.Join(err, waitErr),
					)
				}
				continue
			}
			return nil
		case sandboxStatePaused:
			_, err := p.api.ConnectSandbox(wakeCtx, input.ProviderResourceID)
			if err == nil {
				continue
			}
			if isNotFound(err) {
				return fmt.Errorf("cubesandbox sandbox %q was not found", input.ProviderResourceID)
			}
			if apiStatusCode(err) == http.StatusConflict || transientAPIError(err) {
				if waitErr := p.waitPoll(wakeCtx, err); waitErr != nil {
					return fmt.Errorf(
						"resume cubesandbox sandbox %q: %w",
						input.ProviderResourceID,
						errors.Join(err, waitErr),
					)
				}
				continue
			}
			return fmt.Errorf("resume cubesandbox sandbox %q: %w", input.ProviderResourceID, err)
		case sandboxStatePausing:
			if waitErr := p.waitPoll(wakeCtx, nil); waitErr != nil {
				return fmt.Errorf("wait for cubesandbox sandbox %q before waking: %w",
					input.ProviderResourceID, waitErr)
			}
		default:
			return fmt.Errorf(
				"cubesandbox sandbox %q cannot wake from state %q",
				input.ProviderResourceID,
				current.State,
			)
		}
	}
}

var (
	_ providers.MachineWaker   = (*provider)(nil)
	_ providers.MachineSleeper = (*provider)(nil)
)

func wakePokeCommand() string {
	return "curl -q --noproxy '*' -fsS -o /dev/null --max-time 3 http://127.0.0.1:" +
		strconv.Itoa(daemonprotocol.WakeListenerPort) + "/"
}

func (p *provider) waitPoll(ctx context.Context, err error) error {
	delay := p.pollDelay
	if delay <= 0 {
		delay = defaultPollDelay
	}
	if retryAfter, ok := providers.RetryAfter(err); ok {
		delay = max(delay, retryAfter)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func ownershipMetadata(installationID, machineID uuid.UUID) (map[string]string, error) {
	if installationID == uuid.Nil || machineID == uuid.Nil {
		return nil, errors.New("installation and machine ids are required")
	}
	installationOwner, err := publicid.Encode(publicid.KindInstallation, installationID)
	if err != nil {
		return nil, err
	}
	machineOwner, err := publicid.Encode(publicid.KindMachine, machineID)
	if err != nil {
		return nil, err
	}
	return map[string]string{installationLabel: installationOwner, machineLabel: machineOwner}, nil
}

func ownedBy(target sandbox, metadata map[string]string) bool {
	return target.Metadata[installationLabel] == metadata[installationLabel] &&
		target.Metadata[machineLabel] == metadata[machineLabel]
}
