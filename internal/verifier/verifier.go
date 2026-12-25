package verifier

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/pradeepppc/forge/internal/sandbox"
	"github.com/pradeepppc/forge/internal/world"
)

const destroyTimeout = 30 * time.Second

// VerifyResult captures the full outcome of a clean-room verification run.
type VerifyResult struct {
	Reward         world.RewardReport `json:"reward"`
	DeployOK       bool               `json:"deploy_ok"`
	DeployError    string             `json:"deploy_error,omitempty"`
	AppliedPatches int                `json:"applied_patches"`
	PatchError     string             `json:"patch_error,omitempty"`
}

// Verifier grades patches and agent sandboxes in fresh, immutable clean-room sandboxes.
type Verifier struct {
	Backend             sandbox.Backend
	BaseStartOpts       sandbox.StartOptions
	HealthcheckInterval time.Duration
}

// New returns a Verifier using the given sandbox backend.
func New(backend sandbox.Backend) *Verifier {
	return &Verifier{
		Backend:             backend,
		HealthcheckInterval: 500 * time.Millisecond,
	}
}

func (v *Verifier) healthcheckInterval() time.Duration {
	if v.HealthcheckInterval > 0 {
		return v.HealthcheckInterval
	}
	return 500 * time.Millisecond
}

// VerifyAgentInstance extracts only git diffs from an agent's sandbox and grades them in a fresh clean-room sandbox.
func (v *Verifier) VerifyAgentInstance(ctx context.Context, w *world.LoadedWorld, agentInst sandbox.Instance) (VerifyResult, error) {
	if agentInst == nil {
		return VerifyResult{}, fmt.Errorf("agent sandbox instance is nil")
	}
	patches, err := agentInst.ExtractDiffs(ctx)
	if err != nil {
		return VerifyResult{}, fmt.Errorf("extract agent diffs: %w", err)
	}
	return v.VerifyPatches(ctx, w, patches)
}

// VerifyPatches boots a clean-room sandbox with /tests mounted read-only, applies patches,
// runs optional [deploy] + healthchecks, and evaluates the deterministic Reward DAG.
func (v *Verifier) VerifyPatches(ctx context.Context, w *world.LoadedWorld, patches []sandbox.RepoPatch) (VerifyResult, error) {
	if v.Backend == nil {
		return VerifyResult{}, fmt.Errorf("verifier Backend is nil")
	}
	if w == nil {
		return VerifyResult{}, fmt.Errorf("world is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	parentCtx := ctx
	if w.Spec.World.TimeoutSec > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(w.Spec.World.TimeoutSec)*time.Second)
		defer cancel()
	}

	opts := v.BaseStartOpts
	opts.RepoSourceDirs = maps.Clone(v.BaseStartOpts.RepoSourceDirs)
	opts.World = w
	opts.RolloutID = "" // always generate a fresh unique ID for each clean-room sandbox
	opts.MountTestsReadOnly = true
	opts.AllowExternalNetwork = false

	inst, err := v.Backend.Start(ctx, opts)
	if err != nil {
		return VerifyResult{}, fmt.Errorf("start clean-room sandbox: %w", err)
	}
	defer func() {
		dCtx, dCancel := context.WithTimeout(context.Background(), destroyTimeout)
		defer dCancel()
		_ = inst.Destroy(dCtx)
	}()

	result := VerifyResult{
		DeployOK: true,
	}

	nonEmpty := 0
	for _, p := range patches {
		if len(strings.TrimSpace(string(p.Diff))) > 0 {
			nonEmpty++
		}
	}
	if nonEmpty > 0 {
		if err := inst.ApplyPatches(ctx, patches); err != nil {
			if isInfraOrCancelErr(parentCtx, err) {
				return result, fmt.Errorf("apply patches aborted: %w", err)
			}
			result.DeployOK = false
			result.PatchError = err.Error()
			result.Reward = world.RewardReport{TotalScore: 0, AllPassed: false}
			return result, nil
		}
		result.AppliedPatches = nonEmpty
	}

	// Optional [deploy] stage + healthcheck polling for live-sandbox worlds.
	if w.Spec.Deploy != nil {
		if err := v.runDeploy(ctx, parentCtx, inst, w.Spec.Deploy); err != nil {
			if isInfraOrCancelErr(parentCtx, err) {
				return result, fmt.Errorf("deploy aborted: %w", err)
			}
			result.DeployOK = false
			result.DeployError = err.Error()
			result.Reward = world.RewardReport{TotalScore: 0, AllPassed: false}
			return result, nil
		}
	}

	result.Reward = world.EvaluateDAG(ctx, w.Spec.Verifier.Stages, sandbox.NewStageRunner(inst))
	if parentCtx.Err() != nil {
		return result, fmt.Errorf("verification cancelled: %w", parentCtx.Err())
	}
	return result, nil
}

func isInfraOrCancelErr(parentCtx context.Context, err error) bool {
	if parentCtx != nil && parentCtx.Err() != nil {
		return true
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, sandbox.ErrInstanceDestroyed)
}

func (v *Verifier) runDeploy(ctx, parentCtx context.Context, inst sandbox.Instance, deploy *world.DeploySpec) error {
	timeout := time.Duration(deploy.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	deployCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, err := inst.Exec(deployCtx, deploy.Cmd, sandbox.ExecOptions{})
	if err != nil {
		return fmt.Errorf("deploy exec: %w", err)
	}
	if res.TimedOut {
		return fmt.Errorf("deploy command timed out after %ds", int(timeout.Seconds()))
	}
	if res.ExitCode != 0 {
		msg := strings.TrimSpace(string(res.Stderr))
		if msg == "" {
			msg = strings.TrimSpace(string(res.Stdout))
		}
		return fmt.Errorf("deploy command exited %d: %s", res.ExitCode, msg)
	}

	for _, rawURL := range deploy.HealthcheckURLs {
		if err := v.waitURLHealthy(deployCtx, parentCtx, inst, rawURL); err != nil {
			return fmt.Errorf("healthcheck %s: %w", rawURL, err)
		}
	}
	return nil
}

func (v *Verifier) waitURLHealthy(ctx, parentCtx context.Context, inst sandbox.Instance, rawURL string) error {
	// Pass URL via env var and '--' separator to prevent shell/flag injection.
	const probeCmd = `if command -v curl >/dev/null 2>&1; then
  curl -fsS --max-time 5 -- "$FORGE_HEALTH_URL" >/dev/null
elif command -v wget >/dev/null 2>&1; then
  wget -qO- --timeout=5 -- "$FORGE_HEALTH_URL" >/dev/null
else
  exit 127
fi`

	interval := v.healthcheckInterval()
	var lastExit int
	var lastErrMsg string

	for {
		res, err := inst.Exec(ctx, probeCmd, sandbox.ExecOptions{
			Env: map[string]string{"FORGE_HEALTH_URL": rawURL},
		})
		if err != nil {
			// Transport/infra error or cancellation: fail immediately instead of spinning.
			return err
		}
		if !res.TimedOut && res.ExitCode == 0 {
			return nil
		}
		if res.ExitCode == 127 {
			return fmt.Errorf("neither curl nor wget is installed in workspace image")
		}
		lastExit = res.ExitCode
		lastErrMsg = strings.TrimSpace(string(res.Stderr))

		if parentCtx != nil && parentCtx.Err() != nil {
			return parentCtx.Err()
		}
		if ctx.Err() != nil {
			if lastErrMsg != "" {
				return fmt.Errorf("%w (last exit %d: %s)", ctx.Err(), lastExit, lastErrMsg)
			}
			return fmt.Errorf("%w (last exit %d)", ctx.Err(), lastExit)
		}

		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			if parentCtx != nil && parentCtx.Err() != nil {
				return parentCtx.Err()
			}
			if lastErrMsg != "" {
				return fmt.Errorf("%w (last exit %d: %s)", ctx.Err(), lastExit, lastErrMsg)
			}
			return fmt.Errorf("%w (last exit %d)", ctx.Err(), lastExit)
		case <-timer.C:
		}
	}
}
