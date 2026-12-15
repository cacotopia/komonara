package opensandbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

const (
	provisioningTimeout  = 3 * time.Minute
	wakeTimeout          = time.Minute
	sleepTimeout         = time.Minute
	defaultPollDelay     = 500 * time.Millisecond
	createTimeoutSeconds = 600
	maxExpiration        = 30 * 24 * time.Hour
	launcherLockPath     = "/tmp/omnara-launcher.lock"
	installationLabel    = "omnara-installation"
	machineLabel         = "omnara-machine"
)

var defaultEntrypoint = []string{"tail", "-f", "/dev/null"}

type provider struct {
	api              apiClient
	omnaraAPIURL     string
	lifecycleBaseURL string
	pollDelay        time.Duration
	createAttempted  bool
}

func (*provider) ProvisioningTimeout() time.Duration {
	return provisioningTimeout
}

// PrepareProvisioning resolves the machine size and, for fsb template mode,
// verifies that the template finished building and matches the configured
// sizing (template creation does not accept resource limits).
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
			"opensandbox machine config requires cpu and memory_mb",
		)
	}
	if options.TemplateID != "" {
		detail, err := p.api.GetTemplate(ctx, options.TemplateID)
		if err != nil {
			if transientAPIError(err) {
				return executionstore.MachineResourceFacts{}, fmt.Errorf(
					"check opensandbox template %q: %w: %w",
					options.TemplateID,
					err,
					storeerr.ErrMachineProviderUnavailable,
				)
			}
			return executionstore.MachineResourceFacts{}, fmt.Errorf(
				"check opensandbox template %q: %w: %w",
				options.TemplateID,
				err,
				providers.ErrPermanent,
			)
		}
		if detail.Status.Phase != templateSucceeded {
			return executionstore.MachineResourceFacts{}, fmt.Errorf(
				"opensandbox template %q is not ready (phase %q): %w",
				options.TemplateID,
				detail.Status.Phase,
				providers.ErrPermanent,
			)
		}
		templateCPU, templateMemoryMB, err := templateSizing(detail.ResourceLimits)
		if err != nil {
			return executionstore.MachineResourceFacts{}, fmt.Errorf(
				"opensandbox template %q has unsupported resource limits: %w: %w",
				options.TemplateID,
				err,
				providers.ErrPermanent,
			)
		}
		if templateCPU != *machineProvisioning.CPU || templateMemoryMB != *machineProvisioning.MemoryMB {
			return executionstore.MachineResourceFacts{}, fmt.Errorf(
				"opensandbox template %q is sized cpu=%d memory_mb=%d, not the configured cpu=%d memory_mb=%d: %w",
				options.TemplateID,
				templateCPU,
				templateMemoryMB,
				*machineProvisioning.CPU,
				*machineProvisioning.MemoryMB,
				providers.ErrPermanent,
			)
		}
	}
	return executionstore.MachineResourceFacts{
		CPU:      machineProvisioning.CPU,
		MemoryMB: machineProvisioning.MemoryMB,
	}, nil
}

func templateSizing(limits map[string]string) (int, int, error) {
	cpuValue := strings.TrimSpace(limits["cpu"])
	if cpuValue == "" {
		cpuValue = "1"
	}
	memoryValue := strings.TrimSpace(limits["memory"])
	if memoryValue == "" {
		memoryValue = "512Mi"
	}
	cpu, err := parseTemplateCPU(cpuValue)
	if err != nil {
		return 0, 0, err
	}
	memoryMB, err := parseTemplateMemoryMB(memoryValue)
	if err != nil {
		return 0, 0, err
	}
	return cpu, memoryMB, nil
}

func parseTemplateCPU(value string) (int, error) {
	if strings.HasSuffix(value, "m") {
		millis, err := strconv.ParseInt(strings.TrimSuffix(value, "m"), 10, 64)
		if err != nil || millis <= 0 || millis%1000 != 0 {
			return 0, fmt.Errorf("cpu %q must be a whole number of vCPUs", value)
		}
		return int(millis / 1000), nil
	}
	cpus, err := strconv.Atoi(value)
	if err != nil || cpus <= 0 {
		return 0, fmt.Errorf("cpu %q must be a positive whole number of vCPUs", value)
	}
	return cpus, nil
}

func parseTemplateMemoryMB(value string) (int, error) {
	for _, unit := range []struct {
		suffix string
		scale  int64
	}{
		{"Ti", 1024 * 1024 * 1024 * 1024},
		{"Gi", 1024 * 1024 * 1024},
		{"Mi", 1024 * 1024},
		{"Ki", 1024},
		{"T", 1000 * 1000 * 1000 * 1000},
		{"G", 1000 * 1000 * 1000},
		{"M", 1000 * 1000},
		{"K", 1000},
	} {
		if !strings.HasSuffix(value, unit.suffix) {
			continue
		}
		quantity, err := strconv.ParseInt(strings.TrimSuffix(value, unit.suffix), 10, 64)
		if err != nil || quantity <= 0 {
			return 0, fmt.Errorf("memory %q is not a valid quantity", value)
		}
		bytes := quantity * unit.scale
		if bytes%(1024*1024) != 0 {
			return 0, fmt.Errorf("memory %q must be a whole number of MiB", value)
		}
		return int(bytes / (1024 * 1024)), nil
	}
	bytes, err := strconv.ParseInt(value, 10, 64)
	if err != nil || bytes <= 0 || bytes%(1024*1024) != 0 {
		return 0, fmt.Errorf("memory %q must be a whole number of MiB", value)
	}
	return int(bytes / (1024 * 1024)), nil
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
		return result, errors.New("opensandbox machine config requires cpu and memory_mb")
	}
	metadata, err := ownershipMetadata(installationID, machineID)
	if err != nil {
		return result, err
	}
	env, err := providers.BuildManagedMachineEnv(
		p.omnaraAPIURL,
		machineToken,
		options.StartupScript,
		machineEnv,
	)
	if err != nil {
		return result, err
	}
	env[providers.ManagedBootstrapScriptEnvVar] = providers.ManagedBootScriptPayload()
	if options.SleepAfterMS > 0 {
		env[daemonprotocol.SleepAfterEnvVar] = strconv.Itoa(options.SleepAfterMS)
		env[daemonprotocol.WakeListenAddrEnvVar] = ":" + strconv.Itoa(daemonprotocol.WakeListenerPort)
	}

	if firstAttempt && !p.createAttempted {
		p.createAttempted = true
		request := createSandboxRequestFor(options, metadata, *machineProvisioning.CPU, *machineProvisioning.MemoryMB)
		created, err := p.api.CreateSandbox(ctx, request)
		if err != nil {
			status := apiStatusCode(err)
			if isDialError(err) || status == http.StatusTooManyRequests ||
				status == http.StatusServiceUnavailable {
				p.createAttempted = false
			} else if status >= 400 && status < 500 &&
				status != http.StatusRequestTimeout && status != http.StatusConflict {
				return result, fmt.Errorf("create opensandbox sandbox: %w: %w", err, providers.ErrPermanent)
			}
			return result, fmt.Errorf("create opensandbox sandbox: %w", err)
		}
		if created.ID == "" {
			return result, errors.New("opensandbox create response is missing its id")
		}
		result.ProviderResourceID = created.ID
	} else {
		id, found, err := p.InspectMachine(ctx, installationID, machineID, machineProvisioning, "")
		if err != nil {
			return result, err
		}
		if !found {
			return result, errors.New(
				"opensandbox create outcome is unknown; waiting to discover the existing sandbox instead of creating a duplicate",
			)
		}
		result.ProviderResourceID = id
	}
	if result.ProviderResourceID == "" {
		return providers.ProvisionMachineResult{}, errors.New("opensandbox sandbox is missing its id")
	}
	target, err := p.waitForRunning(ctx, result.ProviderResourceID)
	if err != nil {
		return result, err
	}
	if !ownedBy(target, metadata) {
		return result, fmt.Errorf("opensandbox sandbox %q does not have the expected ownership metadata", target.ID)
	}
	if err := p.api.RenewExpiration(ctx, target.ID, time.Now().Add(maxExpiration)); err != nil {
		return result, err
	}
	if options.SleepAfterMS > 0 {
		result.SandboxURL = p.sandboxURL(target.ID)
	}
	endpoint, err := p.waitForEndpoint(ctx, target.ID)
	if err != nil {
		return result, err
	}
	if err := p.api.StartCommand(ctx, endpoint, runCommandRequest{
		Argv: daemonLauncherArgs(),
		Envs: env,
	}); err != nil {
		return result, fmt.Errorf("start opensandbox daemon: %w", err)
	}
	return result, nil
}

func createSandboxRequestFor(
	options providerOptions,
	metadata map[string]string,
	cpu, memoryMB int,
) createSandboxRequest {
	request := createSandboxRequest{
		Timeout:  createTimeoutSeconds,
		Metadata: metadata,
	}
	switch {
	case options.TemplateID != "":
		request.TemplateID = options.TemplateID
	case options.SnapshotID != "":
		request.SnapshotID = options.SnapshotID
		request.ResourceLimits = resourceLimits(cpu, memoryMB)
	default:
		request.Image = &imageSpec{URI: options.Image}
		request.Entrypoint = append([]string(nil), defaultEntrypoint...)
		request.ResourceLimits = resourceLimits(cpu, memoryMB)
	}
	return request
}

func resourceLimits(cpu, memoryMB int) map[string]string {
	return map[string]string{
		"cpu":    strconv.Itoa(cpu),
		"memory": fmt.Sprintf("%dMi", memoryMB),
	}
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

func (p *provider) waitForRunning(ctx context.Context, id string) (sandbox, error) {
	for {
		current, found, err := p.api.GetSandbox(ctx, id)
		if err != nil {
			if !transientAPIError(err) {
				return sandbox{}, fmt.Errorf("get opensandbox sandbox %q: %w", id, err)
			}
		} else if !found {
			return sandbox{}, fmt.Errorf("opensandbox sandbox %q was not found", id)
		} else {
			switch current.Status.State {
			case sandboxStateRunning:
				return current, nil
			case sandboxStateFailed, sandboxStateTerminated:
				return sandbox{}, fmt.Errorf(
					"opensandbox sandbox %q is %s (%s): %w",
					id,
					current.Status.State,
					current.Status.Reason,
					providers.ErrPermanent,
				)
			case sandboxStateStopping:
				return sandbox{}, fmt.Errorf(
					"opensandbox sandbox %q is stopping: %w", id, providers.ErrPermanent,
				)
			case sandboxStatePausing, sandboxStatePaused:
				return sandbox{}, fmt.Errorf(
					"opensandbox sandbox %q is %s while provisioning", id, current.Status.State,
				)
			}
		}
		if waitErr := p.waitPoll(ctx, err); waitErr != nil {
			return sandbox{}, fmt.Errorf("wait for opensandbox sandbox %q to run: %w", id, waitErr)
		}
	}
}

func (p *provider) waitForEndpoint(ctx context.Context, id string) (execdEndpoint, error) {
	for {
		endpoint, err := p.api.GetEndpoint(ctx, id, execdPort)
		if err == nil {
			return endpoint, nil
		}
		if !transientAPIError(err) && !isEndpointPending(err) {
			return execdEndpoint{}, fmt.Errorf("resolve opensandbox execd endpoint for %q: %w", id, err)
		}
		if waitErr := p.waitPoll(ctx, err); waitErr != nil {
			return execdEndpoint{}, fmt.Errorf(
				"resolve opensandbox execd endpoint for %q: %w",
				id,
				errors.Join(err, waitErr),
			)
		}
	}
}

func isEndpointPending(err error) bool {
	if apiStatusCode(err) != http.StatusNotFound {
		return false
	}
	code := apiErrorCode(err)
	return code == "" || strings.Contains(code, "POD_IP") || strings.Contains(code, "NOT_AVAILABLE")
}

func (p *provider) sandboxURL(id string) string {
	return p.lifecycleBaseURL + "/sandboxes/" + url.PathEscape(id)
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
		owned, err := p.api.ListSandboxes(ctx, metadata)
		if err != nil || len(owned) == 0 {
			return "", false, err
		}
		if len(owned) > 1 {
			return "", false, errors.New("multiple opensandbox sandboxes have the same Omnara ownership")
		}
		target = owned[0]
	} else {
		var found bool
		target, found, err = p.api.GetSandbox(ctx, providerResourceID)
		if err != nil || !found {
			return "", false, err
		}
	}
	if target.ID == "" || !ownedBy(target, metadata) {
		return "", false, fmt.Errorf("opensandbox sandbox %q does not have the expected ownership metadata", target.ID)
	}
	return target.ID, true, nil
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
	_, err := p.api.ListSandboxes(ctx, map[string]string{"opensandbox-connection-check": "true"})
	return err
}

// SleepMachine pauses the OpenSandbox sandbox so it releases compute while
// retaining state, and waits for the asynchronous transition to settle.
func (p *provider) SleepMachine(ctx context.Context, input providers.SleepMachineInput) error {
	if input.ProviderResourceID == "" {
		return errors.New("opensandbox sleep requires a provider resource id")
	}
	sleepCtx, cancel := context.WithTimeout(ctx, sleepTimeout)
	defer cancel()
	for {
		current, found, err := p.api.GetSandbox(sleepCtx, input.ProviderResourceID)
		if err != nil {
			if transientAPIError(err) {
				if waitErr := p.waitPoll(sleepCtx, err); waitErr != nil {
					return fmt.Errorf(
						"sleep opensandbox sandbox %q: %w",
						input.ProviderResourceID,
						errors.Join(err, waitErr),
					)
				}
				continue
			}
			return fmt.Errorf("get opensandbox sandbox %q to sleep: %w", input.ProviderResourceID, err)
		}
		if !found {
			return fmt.Errorf("opensandbox sandbox %q was not found", input.ProviderResourceID)
		}
		switch current.Status.State {
		case sandboxStatePaused:
			return nil
		case sandboxStatePausing:
			if waitErr := p.waitPoll(sleepCtx, nil); waitErr != nil {
				return fmt.Errorf("wait for opensandbox sandbox %q to pause: %w", input.ProviderResourceID, waitErr)
			}
		case sandboxStateRunning:
			err = p.api.PauseSandbox(sleepCtx, input.ProviderResourceID)
			if err == nil {
				if waitErr := p.waitPoll(sleepCtx, nil); waitErr != nil {
					return fmt.Errorf("wait for opensandbox sandbox %q to pause: %w", input.ProviderResourceID, waitErr)
				}
				continue
			}
			if isNotFound(err) {
				return fmt.Errorf("opensandbox sandbox %q was not found", input.ProviderResourceID)
			}
			if apiStatusCode(err) == http.StatusConflict || transientAPIError(err) {
				if waitErr := p.waitPoll(sleepCtx, err); waitErr != nil {
					return fmt.Errorf(
						"pause opensandbox sandbox %q: %w",
						input.ProviderResourceID,
						errors.Join(err, waitErr),
					)
				}
				continue
			}
			return fmt.Errorf("pause opensandbox sandbox %q: %w", input.ProviderResourceID, err)
		default:
			return fmt.Errorf(
				"opensandbox sandbox %q cannot sleep from state %q",
				input.ProviderResourceID,
				current.Status.State,
			)
		}
	}
}

// WakeMachine resumes a paused OpenSandbox sandbox, waits for it to run,
// re-resolves its execd endpoint (which may change across resume), and pokes
// the daemon wake listener.
func (p *provider) WakeMachine(ctx context.Context, input providers.WakeMachineInput) error {
	if input.ProviderResourceID == "" {
		return errors.New("opensandbox wake requires a provider resource id")
	}
	wakeCtx, cancel := context.WithTimeout(ctx, wakeTimeout)
	defer cancel()
	for {
		current, found, err := p.api.GetSandbox(wakeCtx, input.ProviderResourceID)
		if err != nil {
			if transientAPIError(err) {
				if waitErr := p.waitPoll(wakeCtx, err); waitErr != nil {
					return fmt.Errorf(
						"wake opensandbox sandbox %q: %w",
						input.ProviderResourceID,
						errors.Join(err, waitErr),
					)
				}
				continue
			}
			return fmt.Errorf("get opensandbox sandbox %q to wake: %w", input.ProviderResourceID, err)
		}
		if !found {
			return fmt.Errorf("opensandbox sandbox %q was not found", input.ProviderResourceID)
		}
		switch current.Status.State {
		case sandboxStateRunning:
			endpoint, err := p.api.GetEndpoint(wakeCtx, input.ProviderResourceID, execdPort)
			if err != nil {
				if transientAPIError(err) || isEndpointPending(err) {
					if waitErr := p.waitPoll(wakeCtx, err); waitErr != nil {
						return fmt.Errorf(
							"resolve opensandbox execd endpoint for %q to wake: %w",
							input.ProviderResourceID,
							errors.Join(err, waitErr),
						)
					}
					continue
				}
				return fmt.Errorf(
					"resolve opensandbox execd endpoint for %q to wake: %w",
					input.ProviderResourceID,
					err,
				)
			}
			if err := p.api.RunCommand(wakeCtx, endpoint, runCommandRequest{
				Argv:    []string{"/bin/sh", "-c", wakePokeCommand()},
				Timeout: 5000,
			}); err != nil {
				if waitErr := p.waitPoll(wakeCtx, err); waitErr != nil {
					return fmt.Errorf(
						"wake opensandbox sandbox %q: %w",
						input.ProviderResourceID,
						errors.Join(err, waitErr),
					)
				}
				continue
			}
			return nil
		case sandboxStatePaused:
			err := p.api.ResumeSandbox(wakeCtx, input.ProviderResourceID)
			if err == nil {
				if waitErr := p.waitPoll(wakeCtx, nil); waitErr != nil {
					return fmt.Errorf("wait for opensandbox sandbox %q to resume: %w",
						input.ProviderResourceID, waitErr)
				}
				continue
			}
			if isNotFound(err) {
				return fmt.Errorf("opensandbox sandbox %q was not found", input.ProviderResourceID)
			}
			if apiStatusCode(err) == http.StatusConflict ||
				apiStatusCode(err) == http.StatusTooManyRequests ||
				transientAPIError(err) {
				if waitErr := p.waitPoll(wakeCtx, err); waitErr != nil {
					return fmt.Errorf(
						"resume opensandbox sandbox %q: %w",
						input.ProviderResourceID,
						errors.Join(err, waitErr),
					)
				}
				continue
			}
			return fmt.Errorf("resume opensandbox sandbox %q: %w", input.ProviderResourceID, err)
		case sandboxStatePausing, sandboxStateResuming, sandboxStatePending:
			if waitErr := p.waitPoll(wakeCtx, nil); waitErr != nil {
				return fmt.Errorf("wait for opensandbox sandbox %q before waking: %w",
					input.ProviderResourceID, waitErr)
			}
		default:
			return fmt.Errorf(
				"opensandbox sandbox %q cannot wake from state %q",
				input.ProviderResourceID,
				current.Status.State,
			)
		}
	}
}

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

var (
	_ providers.MachineWaker   = (*provider)(nil)
	_ providers.MachineSleeper = (*provider)(nil)
)
