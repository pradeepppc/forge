package verifier

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/pradeepppc/forge/internal/sandbox"
	"github.com/pradeepppc/forge/internal/world"
)

const destroyTimeout = 30 * time.Second

// VerifyResult captures the full outcome of a clean-room verification run.
type VerifyResult struct {
	Reward             world.RewardReport `json:"reward"`
	DeployOK           bool               `json:"deploy_ok"`
	DeployError        string             `json:"deploy_error,omitempty"`
	AppliedPatches     int                `json:"applied_patches"`
	AppliedTestPatches int                `json:"applied_test_patches,omitempty"`
	PatchError         string             `json:"patch_error,omitempty"`
}

// Verifier grades patches and agent sandboxes in fresh, immutable clean-room sandboxes.
type Verifier struct {
	Backend             sandbox.Backend
	BaseStartOpts       sandbox.StartOptions
	HealthcheckInterval time.Duration
	// AllowTestFileEdits permits candidate diffs to modify repo-resident test files.
	// Defaults to false (anti-hack: candidate edits to test files are stripped before grading).
	AllowTestFileEdits bool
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

	// Load and validate hidden verification test_patches/ BEFORE starting any container (fail-fast).
	var testPatches []sandbox.RepoPatch
	nonEmptyTests := 0
	var testPathsByRepo map[string]map[string]struct{}
	if w.HasTestPatches {
		var err error
		testPatches, err = LoadTestPatches(w)
		if err != nil {
			return VerifyResult{}, fmt.Errorf("load test_patches: %w", err)
		}
		testPathsByRepo = make(map[string]map[string]struct{})
		for _, tp := range testPatches {
			if len(strings.TrimSpace(string(tp.Diff))) > 0 {
				nonEmptyTests++
				paths := extractDiffPaths(tp.Diff)
				if len(paths) > 0 {
					if testPathsByRepo[tp.RepoName] == nil {
						testPathsByRepo[tp.RepoName] = make(map[string]struct{}, len(paths))
					}
					for _, p := range paths {
						testPathsByRepo[tp.RepoName][p] = struct{}{}
					}
				}
			}
		}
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

	// Anti-hack: strip candidate diff sections touching files owned by hidden test_patches/
	// AND (unless AllowTestFileEdits is true) any repo-resident test files so RL agents
	// cannot weaken or delete assertions to reward-hack verification.
	candidatePatches := patches
	if len(patches) > 0 && (len(testPathsByRepo) > 0 || !v.AllowTestFileEdits) {
		candidatePatches = filterCandidatePatches(patches, testPathsByRepo, !v.AllowTestFileEdits)
	}

	nonEmpty := 0
	for _, p := range candidatePatches {
		if len(strings.TrimSpace(string(p.Diff))) > 0 {
			nonEmpty++
		}
	}
	if nonEmpty > 0 {
		if err := inst.ApplyPatches(ctx, candidatePatches); err != nil {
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

	// Apply hidden verification test_patches/ ONLY in the clean-room verifier sandbox.
	if nonEmptyTests > 0 {
		if err := inst.ApplyPatches(ctx, testPatches); err != nil {
			if isInfraOrCancelErr(parentCtx, err) {
				return result, fmt.Errorf("apply test_patches aborted: %w", err)
			}
			result.DeployOK = false
			result.PatchError = fmt.Sprintf("apply test_patches: %v", err)
			result.Reward = world.RewardReport{TotalScore: 0, AllPassed: false}
			return result, nil
		}
		result.AppliedTestPatches = nonEmptyTests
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

// extractDiffPaths returns all repository-relative file paths touched by a unified git diff.
func extractDiffPaths(diff []byte) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, section := range splitGitDiffSections(string(diff)) {
		for _, p := range sectionPaths(section) {
			if _, ok := seen[p]; !ok {
				seen[p] = struct{}{}
				out = append(out, p)
			}
		}
	}
	return out
}

// filterCandidatePatches drops per-file diff sections from candidate patches whose
// paths overlap with hidden test_patches/ or (when stripTestFiles is true) match test file patterns.
func filterCandidatePatches(patches []sandbox.RepoPatch, excludedByRepo map[string]map[string]struct{}, stripTestFiles bool) []sandbox.RepoPatch {
	out := make([]sandbox.RepoPatch, 0, len(patches))
	for _, p := range patches {
		excluded := excludedByRepo[p.RepoName]
		if (len(excluded) == 0 && !stripTestFiles) || len(strings.TrimSpace(string(p.Diff))) == 0 {
			out = append(out, p)
			continue
		}
		var kept strings.Builder
		for _, section := range splitGitDiffSections(string(p.Diff)) {
			blocked := false
			for _, sp := range sectionPaths(section) {
				if _, hit := excluded[sp]; hit {
					blocked = true
					break
				}
				if stripTestFiles && isTestFilePath(sp) {
					blocked = true
					break
				}
			}
			if !blocked {
				kept.WriteString(section)
			}
		}
		cp := p
		cp.Diff = []byte(kept.String())
		out = append(out, cp)
	}
	return out
}

func isTestFilePath(relPath string) bool {
	lower := strings.ToLower(strings.ReplaceAll(relPath, "\\", "/"))
	base := lower
	if idx := strings.LastIndexByte(lower, '/'); idx >= 0 {
		base = lower[idx+1:]
	}
	for _, seg := range strings.Split(lower, "/") {
		if seg == "tests" || seg == "__tests__" || seg == "test" || seg == "e2e" {
			return true
		}
	}
	// Block test-runner configs and startup hooks that can neutralize or skip tests.
	switch base {
	case "conftest.py", "sitecustomize.py", "usercustomize.py",
		"pytest.ini", "pyproject.toml", "setup.cfg", "tox.ini",
		".mocharc.js", ".mocharc.cjs", ".mocharc.json", ".mocharc.yaml", ".mocharc.yml":
		return true
	}
	if strings.HasSuffix(base, ".pth") ||
		strings.HasPrefix(base, "jest.config.") ||
		strings.HasPrefix(base, "vitest.config.") ||
		lower == ".cargo/config" || lower == ".cargo/config.toml" ||
		strings.HasSuffix(lower, "/.cargo/config") || strings.HasSuffix(lower, "/.cargo/config.toml") {
		return true
	}
	return strings.HasSuffix(base, "_test.go") ||
		strings.HasSuffix(base, "_test.rs") ||
		strings.HasSuffix(base, "_test.py") ||
		(strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py")) ||
		strings.HasSuffix(base, ".test.ts") ||
		strings.HasSuffix(base, ".spec.ts") ||
		strings.HasSuffix(base, ".test.tsx") ||
		strings.HasSuffix(base, ".spec.tsx") ||
		strings.HasSuffix(base, ".test.js") ||
		strings.HasSuffix(base, ".spec.js") ||
		strings.HasSuffix(base, ".test.jsx") ||
		strings.HasSuffix(base, ".spec.jsx") ||
		strings.HasSuffix(base, "test.java") ||
		strings.HasSuffix(base, "tests.java")
}

func splitGitDiffSections(diff string) []string {
	if diff == "" {
		return nil
	}
	var sections []string
	start := 0
	for i := 0; i < len(diff); {
		if i > start && strings.HasPrefix(diff[i:], "diff --git ") && diff[i-1] == '\n' {
			sections = append(sections, diff[start:i])
			start = i
		}
		nl := strings.IndexByte(diff[i:], '\n')
		if nl < 0 {
			break
		}
		i += nl + 1
	}
	if start < len(diff) {
		sections = append(sections, diff[start:])
	}
	return sections
}

func sectionPaths(section string) []string {
	var paths []string
	seen := make(map[string]struct{})
	add := func(raw, prefix string) {
		p := strings.TrimSpace(raw)
		if tab := strings.IndexByte(p, '\t'); tab >= 0 {
			p = p[:tab]
		}
		if strings.HasPrefix(p, "\"") && strings.HasSuffix(p, "\"") {
			if uq, err := strconv.Unquote(p); err == nil {
				p = uq
			} else {
				p = strings.Trim(p, "\"")
			}
		}
		if p == "" || p == "/dev/null" {
			return
		}
		if prefix != "" {
			p = strings.TrimPrefix(p, prefix)
		}
		p = path.Clean(strings.ReplaceAll(p, "\\", "/"))
		if p != "" && p != "." {
			if _, ok := seen[p]; !ok {
				seen[p] = struct{}{}
				paths = append(paths, p)
			}
		}
	}
	for _, line := range strings.Split(section, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "@@ ") || strings.HasPrefix(line, "GIT binary patch") {
			break
		}
		switch {
		case strings.HasPrefix(line, "diff --git "):
			toks := parseQuotedDiffTokens(strings.TrimSpace(strings.TrimPrefix(line, "diff --git ")))
			if len(toks) >= 2 {
				add(toks[0], "a/")
				add(toks[1], "b/")
			}
		case strings.HasPrefix(line, "--- "):
			add(strings.TrimPrefix(line, "--- "), "a/")
		case strings.HasPrefix(line, "+++ "):
			add(strings.TrimPrefix(line, "+++ "), "b/")
		case strings.HasPrefix(line, "rename from "):
			add(strings.TrimPrefix(line, "rename from "), "")
		case strings.HasPrefix(line, "rename to "):
			add(strings.TrimPrefix(line, "rename to "), "")
		case strings.HasPrefix(line, "copy from "):
			add(strings.TrimPrefix(line, "copy from "), "")
		case strings.HasPrefix(line, "copy to "):
			add(strings.TrimPrefix(line, "copy to "), "")
		}
	}
	return paths
}

func parseQuotedDiffTokens(rest string) []string {
	var out []string
	for len(rest) > 0 {
		rest = strings.TrimLeft(rest, " ")
		if rest == "" {
			break
		}
		if rest[0] == '"' {
			end := 1
			for end < len(rest) {
				if rest[end] == '\\' && end+1 < len(rest) {
					end += 2
					continue
				}
				if rest[end] == '"' {
					end++
					break
				}
				end++
			}
			out = append(out, rest[:end])
			rest = rest[end:]
		} else {
			sp := strings.IndexByte(rest, ' ')
			if sp < 0 {
				out = append(out, rest)
				break
			}
			out = append(out, rest[:sp])
			rest = rest[sp+1:]
		}
	}
	return out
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
