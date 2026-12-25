package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pradeepppc/forge/internal/world"
)

// DockerBackend runs isolated single- or multi-service sandboxes via the Docker CLI.
type DockerBackend struct {
	DockerBin string
	Runner    CommandRunner
	// StagingRoot is the host directory used for per-rollout CoW workspace copies.
	// Defaults to os.TempDir().
	StagingRoot string
	// HealthcheckInterval controls polling frequency for supporting service readiness.
	// Defaults to 500ms.
	HealthcheckInterval time.Duration
}

// NewDockerBackend returns a DockerBackend backed by the host docker CLI.
func NewDockerBackend() *DockerBackend {
	return &DockerBackend{
		DockerBin: "docker",
		Runner:    &OSCommandRunner{},
	}
}

func (b *DockerBackend) dockerBin() string {
	if b.DockerBin != "" {
		return b.DockerBin
	}
	return "docker"
}

func (b *DockerBackend) runner() CommandRunner {
	if b.Runner != nil {
		return b.Runner
	}
	return &OSCommandRunner{}
}

func (b *DockerBackend) healthcheckInterval() time.Duration {
	if b.HealthcheckInterval > 0 {
		return b.HealthcheckInterval
	}
	return 500 * time.Millisecond
}

// Start boots an isolated Docker network, all supporting services/stubs, and the workspace container.
// If any step fails, all partially created resources are automatically torn down.
func (b *DockerBackend) Start(ctx context.Context, opts StartOptions) (Instance, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := opts.ApplyDefaults(); err != nil {
		return nil, err
	}
	if err := opts.Validate(); err != nil {
		return nil, err
	}

	inst := &dockerInstance{
		id:        opts.RolloutID,
		backend:   b,
		world:     opts.World,
		network:   "forge-net-" + opts.RolloutID,
		workspace: "forge-ws-" + opts.RolloutID,
	}

	cleanupOnErr := func(cause error) (Instance, error) {
		_ = inst.Destroy(context.Background())
		return nil, cause
	}

	// 1. Create isolated per-rollout Docker network (internal by default: zero internet egress).
	// Record networkCreated before invoking docker so cancellation mid-command still cleans up.
	inst.networkCreated = true
	netArgs := []string{"network", "create", "--label", "forge.rollout=" + inst.id}
	if !opts.AllowExternalNetwork {
		netArgs = append(netArgs, "--internal")
	}
	netArgs = append(netArgs, inst.network)
	if err := b.runChecked(ctx, nil, netArgs...); err != nil {
		return cleanupOnErr(fmt.Errorf("create network %s: %w", inst.network, err))
	}

	// 2. Stage local repo copies (if provided) into a per-rollout temp directory so host repos are never mutated.
	repoHostDirs := make(map[string]string, len(opts.RepoSourceDirs))
	if len(opts.RepoSourceDirs) > 0 {
		stageDir, err := os.MkdirTemp(b.StagingRoot, "forge-stage-"+inst.id+"-")
		if err != nil {
			return cleanupOnErr(fmt.Errorf("create staging dir: %w", err))
		}
		if err := validateBindMountPath("StagingDir", stageDir); err != nil {
			_ = os.RemoveAll(stageDir)
			return cleanupOnErr(err)
		}
		inst.stagingDir = stageDir

		repoBaseCommits := make(map[string]string, len(opts.World.Spec.Repos))
		for _, r := range opts.World.Spec.Repos {
			repoBaseCommits[r.Name] = strings.TrimSpace(r.BaseCommit)
		}

		for _, name := range sortedMapKeys(opts.RepoSourceDirs) {
			src := opts.RepoSourceDirs[name]
			dst := filepath.Join(stageDir, name)
			if err := copyDir(src, dst); err != nil {
				return cleanupOnErr(fmt.Errorf("stage repo %s: %w", name, err))
			}
			// Check out the world's declared base_commit (when pinned to a specific commit/ref != HEAD)
			// so historical tasks and git-mined CL-ladder worlds start at the exact historical base.
			// Skip when SkipBasePatches is set (pre-faulted repos from MaterializeFault are already at their broken base).
			if !opts.SkipBasePatches {
				if baseCommit := repoBaseCommits[name]; baseCommit != "" && baseCommit != "HEAD" {
					gitInfo, gitErr := os.Lstat(filepath.Join(dst, ".git"))
					if gitErr == nil {
						if gitInfo.Mode()&os.ModeSymlink != 0 || !gitInfo.IsDir() {
							return cleanupOnErr(fmt.Errorf("repo %s has non-directory .git file (worktree/submodule/symlink pointers are unsupported for host checkout)", name))
						}
						if err := sanitizeStagedGitConfigHost(dst); err != nil {
							return cleanupOnErr(fmt.Errorf("sanitize .git/config for repo %s: %w", name, err))
						}
						if err := b.checkoutBaseCommitHost(ctx, dst, baseCommit); err != nil {
							return cleanupOnErr(fmt.Errorf("checkout base_commit %s for repo %s: %w", baseCommit, name, err))
						}
					}
				}
			}
			// If the world has base_patches/<repo>.patch (HEAD fault injection), apply & commit it
			// into the staged copy and record refs/forge/base so ExtractDiffs diffs against the broken base.
			if opts.World.HasBasePatches && !opts.SkipBasePatches {
				patchFile := filepath.Join(opts.World.BasePatchesDir, name+".patch")
				if patchBytes, ok, err := readRegularWithinWorld(opts.World.Dir, patchFile); err != nil {
					return cleanupOnErr(fmt.Errorf("read base_patch for repo %s: %w", name, err))
				} else if ok && len(strings.TrimSpace(string(patchBytes))) > 0 {
					if err := sanitizeStagedGitConfigHost(dst); err != nil {
						return cleanupOnErr(fmt.Errorf("sanitize .git/config for repo %s: %w", name, err))
					}
					if err := b.applyBasePatchHost(ctx, dst, patchBytes); err != nil {
						return cleanupOnErr(fmt.Errorf("apply base_patch for repo %s: %w", name, err))
					}
				}
			}
			repoHostDirs[name] = dst
		}
	}
	inst.repoHostDirs = repoHostDirs

	// 3. Start supporting services on the private network with hardening and resource limits.
	type svcHealth struct {
		name    string
		ctrName string
		cmd     string
	}
	var pendingHealth []svcHealth

	for _, name := range sortedMapKeys(opts.World.Spec.Services) {
		svc := opts.World.Spec.Services[name]
		ctrName := fmt.Sprintf("forge-svc-%s-%s", inst.id, name)
		args := []string{
			"run", "-d",
			"--name", ctrName,
			"--network", inst.network,
			"--network-alias", name,
			"--label", "forge.rollout=" + inst.id,
			"--label", "forge.role=service",
			"--memory", opts.MemoryLimit,
			"--cpus", opts.CPULimit,
			"--pids-limit", strconv.Itoa(opts.PidsLimit),
			"--security-opt", "no-new-privileges",
		}
		for _, k := range sortedMapKeys(svc.Env) {
			args = append(args, "-e", fmt.Sprintf("%s=%s", k, svc.Env[k]))
		}
		if svc.SeedSQL != "" {
			hostSeed := filepath.Join(opts.World.Dir, filepath.FromSlash(svc.SeedSQL))
			if err := validateBindMountPath("services."+name+".seed_sql", hostSeed); err != nil {
				return cleanupOnErr(err)
			}
			args = append(args, "--mount", fmt.Sprintf("type=bind,source=%s,target=/docker-entrypoint-initdb.d/seed.sql,readonly", hostSeed))
		}
		args = append(args, svc.Image)

		inst.containers = append(inst.containers, ctrName)
		if err := b.runChecked(ctx, nil, args...); err != nil {
			return cleanupOnErr(fmt.Errorf("start service %s: %w", name, err))
		}
		if strings.TrimSpace(svc.Healthcheck) != "" {
			pendingHealth = append(pendingHealth, svcHealth{name: name, ctrName: ctrName, cmd: svc.Healthcheck})
		}
	}

	// 4. Start deterministic replay stubs on the private network.
	for _, name := range sortedMapKeys(opts.World.Spec.Stubs) {
		stub := opts.World.Spec.Stubs[name]
		ctrName := fmt.Sprintf("forge-stub-%s-%s", inst.id, name)
		args := []string{
			"run", "-d",
			"--name", ctrName,
			"--network", inst.network,
			"--network-alias", name,
			"--label", "forge.rollout=" + inst.id,
			"--label", "forge.role=stub",
			"--memory", opts.MemoryLimit,
			"--cpus", opts.CPULimit,
			"--pids-limit", strconv.Itoa(opts.PidsLimit),
			"--security-opt", "no-new-privileges",
		}
		for _, k := range sortedMapKeys(stub.Env) {
			args = append(args, "-e", fmt.Sprintf("%s=%s", k, stub.Env[k]))
		}
		if stub.Mappings != "" {
			hostMappings := filepath.Join(opts.World.Dir, filepath.FromSlash(stub.Mappings))
			if err := validateBindMountPath("stubs."+name+".mappings", hostMappings); err != nil {
				return cleanupOnErr(err)
			}
			args = append(args, "--mount", fmt.Sprintf("type=bind,source=%s,target=/home/wiremock/mappings,readonly", hostMappings))
		}
		args = append(args, stub.Image)

		inst.containers = append(inst.containers, ctrName)
		if err := b.runChecked(ctx, nil, args...); err != nil {
			return cleanupOnErr(fmt.Errorf("start stub %s: %w", name, err))
		}
	}

	// 5. Wait for declared service healthchecks before exposing the workspace.
	if len(pendingHealth) > 0 {
		hCtx, cancel := context.WithTimeout(ctx, opts.HealthcheckTimeout)
		defer cancel()
		for _, sh := range pendingHealth {
			if err := b.waitServiceHealthy(hCtx, sh.ctrName, sh.cmd); err != nil {
				return cleanupOnErr(fmt.Errorf("service %s healthcheck failed: %w", sh.name, err))
			}
		}
	}

	// 6. Start the isolated, hardened workspace container.
	wsArgs := []string{
		"run", "-d",
		"--name", inst.workspace,
		"--network", inst.network,
		"--network-alias", "workspace",
		"--label", "forge.rollout=" + inst.id,
		"--label", "forge.role=workspace",
		"--memory", opts.MemoryLimit,
		"--cpus", opts.CPULimit,
		"--pids-limit", strconv.Itoa(opts.PidsLimit),
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"-w", "/workspace",
	}
	if opts.User != "" {
		wsArgs = append(wsArgs, "--user", opts.User)
	}
	for _, repo := range opts.World.Spec.Repos {
		if hostDir, ok := repoHostDirs[repo.Name]; ok {
			wsArgs = append(wsArgs, "--mount", fmt.Sprintf("type=bind,source=%s,target=%s", hostDir, path.Clean(repo.Mount)))
		}
	}
	// Anti-hack boundary: NEVER mount /tests unless explicitly requested for clean-room verification.
	if opts.MountTestsReadOnly {
		wsArgs = append(wsArgs, "--mount", fmt.Sprintf("type=bind,source=%s,target=/tests,readonly", opts.World.TestsDir))
	}
	wsArgs = append(wsArgs, opts.Image, "sleep", "infinity")

	inst.containers = append(inst.containers, inst.workspace)
	if err := b.runChecked(ctx, nil, wsArgs...); err != nil {
		return cleanupOnErr(fmt.Errorf("start workspace container: %w", err))
	}

	return inst, nil
}

func (b *DockerBackend) waitServiceHealthy(ctx context.Context, ctrName, checkCmd string) error {
	interval := b.healthcheckInterval()
	for {
		res, err := b.runner().Run(ctx, nil, b.dockerBin(), "exec", ctrName, "sh", "-c", checkCmd)
		if err == nil && !res.TimedOut && res.ExitCode == 0 {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// Fork launches count isolated parallel sandbox instances concurrently (e.g. for a GRPO group).
// If any instance fails to start, sibling startups are cancelled and all created instances are destroyed.
func (b *DockerBackend) Fork(ctx context.Context, opts StartOptions, count int) ([]Instance, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if count <= 0 {
		return nil, fmt.Errorf("Fork count must be > 0 (got %d)", count)
	}

	baseID := opts.RolloutID
	if baseID != "" {
		if !validRolloutID.MatchString(baseID) {
			return nil, fmt.Errorf("invalid base RolloutID %q: must match [a-z0-9][a-z0-9-]{1,47}", baseID)
		}
		maxSuffixLen := 1 + len(strconv.Itoa(count-1))
		if len(baseID)+maxSuffixLen > maxRolloutIDLen {
			return nil, fmt.Errorf("RolloutID %q too long for Fork(count=%d): exceeds %d chars", baseID, count, maxRolloutIDLen)
		}
	}

	forkCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	instances := make([]Instance, count)
	errs := make([]error, count)

	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			childOpts := opts
			if baseID != "" {
				childOpts.RolloutID = fmt.Sprintf("%s-%d", baseID, idx)
			} else {
				childOpts.RolloutID = ""
			}
			inst, err := b.Start(forkCtx, childOpts)
			if err != nil {
				errs[idx] = err
				cancel()
				return
			}
			instances[idx] = inst
		}(i)
	}
	wg.Wait()

	var joinedErr error
	for _, err := range errs {
		if err != nil {
			joinedErr = errors.Join(joinedErr, err)
		}
	}
	if joinedErr != nil {
		for _, inst := range instances {
			if inst != nil {
				_ = inst.Destroy(context.Background())
			}
		}
		return nil, joinedErr
	}
	return instances, nil
}

func sanitizeStagedGitConfigHost(repoDir string) error {
	gitDir := filepath.Join(repoDir, ".git")
	info, err := os.Lstat(gitDir)
	if err != nil {
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf(".git must be a real directory")
	}
	cfgPath := filepath.Join(gitDir, "config")
	if fi, lerr := os.Lstat(cfgPath); lerr == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf(".git/config must not be a symlink")
		}
		if err := os.Remove(cfgPath); err != nil {
			return err
		}
	} else if !os.IsNotExist(lerr) {
		return lerr
	}
	const minimalConfig = "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n\tsymlinks = false\n"
	f, err := os.OpenFile(cfgPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.WriteString(minimalConfig)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

func readRegularWithinWorld(worldDir, target string) ([]byte, bool, error) {
	linfo, err := os.Lstat(target)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return nil, false, fmt.Errorf("patch %s must be a regular non-symlink file", target)
	}
	realRoot, err := filepath.EvalSymlinks(worldDir)
	if err != nil {
		return nil, false, err
	}
	realTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		return nil, false, err
	}
	rel, err := filepath.Rel(realRoot, realTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, false, fmt.Errorf("patch %s escapes world directory", target)
	}
	if linfo.Size() > defaultMaxPatchSize {
		return nil, false, fmt.Errorf("patch %s exceeds max size %d", target, defaultMaxPatchSize)
	}
	data, err := os.ReadFile(realTarget)
	return data, true, err
}

func (b *DockerBackend) checkoutBaseCommitHost(ctx context.Context, repoDir, baseCommit string) error {
	if strings.HasPrefix(baseCommit, "-") || strings.ContainsAny(baseCommit, "\r\n\x00") {
		return fmt.Errorf("invalid base_commit %q", baseCommit)
	}
	baseGit := []string{
		"-C", repoDir,
		"-c", "safe.directory=*",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "core.symlinks=false",
		"-c", "core.attributesFile=/dev/null",
		"-c", "protocol.file.allow=never",
		"-c", "core.pager=cat",
	}
	for _, sub := range [][]string{
		{"checkout", "--force", "--detach", baseCommit, "--"},
		{"clean", "-fdx"},
		{"update-ref", "refs/forge/base", "HEAD"},
	} {
		gitArgs := append(append([]string(nil), baseGit...), sub...)
		r, err := b.runner().Run(ctx, nil, "git", gitArgs...)
		if err != nil {
			return err
		}
		if r.ExitCode != 0 {
			return fmt.Errorf("git %s exited %d: %s", strings.Join(sub, " "), r.ExitCode, strings.TrimSpace(string(r.Stderr)))
		}
	}
	return nil
}

func (b *DockerBackend) applyBasePatchHost(ctx context.Context, repoDir string, patchBytes []byte) error {
	if err := validatePatchDiff(patchBytes); err != nil {
		return err
	}
	baseGit := []string{
		"-C", repoDir,
		"-c", "safe.directory=*",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "core.symlinks=false",
		"-c", "core.attributesFile=/dev/null",
		"-c", "protocol.file.allow=never",
		"-c", "core.pager=cat",
	}
	applyArgs := append(append([]string(nil), baseGit...), "apply", "--binary", "--whitespace=nowarn", "-")
	res, err := b.runner().Run(ctx, patchBytes, "git", applyArgs...)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("git apply exited %d: %s", res.ExitCode, strings.TrimSpace(string(res.Stderr)))
	}
	for _, sub := range [][]string{
		{"add", "-A"},
		{"-c", "user.name=forge", "-c", "user.email=forge@local", "commit", "--no-verify", "--no-gpg-sign", "-m", "forge: apply base_patch"},
		{"update-ref", "refs/forge/base", "HEAD"},
	} {
		gitArgs := append(append([]string(nil), baseGit...), sub...)
		r, err := b.runner().Run(ctx, nil, "git", gitArgs...)
		if err != nil {
			return err
		}
		if r.ExitCode != 0 {
			return fmt.Errorf("git %s exited %d: %s", strings.Join(sub, " "), r.ExitCode, strings.TrimSpace(string(r.Stderr)))
		}
	}
	return nil
}

func (b *DockerBackend) runChecked(ctx context.Context, stdin []byte, args ...string) error {
	res, err := b.runner().Run(ctx, stdin, b.dockerBin(), args...)
	if err != nil {
		return err
	}
	if res.TimedOut {
		return fmt.Errorf("docker %s timed out", strings.Join(args[:min(2, len(args))], " "))
	}
	if res.ExitCode != 0 {
		msg := strings.TrimSpace(string(res.Stderr))
		if msg == "" {
			msg = strings.TrimSpace(string(res.Stdout))
		}
		return fmt.Errorf("docker exited %d: %s", res.ExitCode, msg)
	}
	return nil
}

type dockerInstance struct {
	id             string
	backend        *DockerBackend
	world          *world.LoadedWorld
	network        string
	networkCreated bool
	workspace      string
	containers     []string
	stagingDir     string
	repoHostDirs   map[string]string

	mu        sync.Mutex
	destroyed bool
}

func (d *dockerInstance) ID() string {
	return d.id
}

func (d *dockerInstance) isDestroyed() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.destroyed
}

func (d *dockerInstance) Exec(ctx context.Context, cmd string, opts ExecOptions) (ExecResult, error) {
	if d.isDestroyed() {
		return ExecResult{}, ErrInstanceDestroyed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	execCtx := ctx
	var cancel context.CancelFunc
	inContainerTimeout := false
	if opts.Timeout > 0 {
		// Give the host context a grace margin over the in-container timeout so `timeout -k 5`
		// can terminate runaway child processes cleanly before the docker exec client is killed.
		execCtx, cancel = context.WithTimeout(ctx, opts.Timeout+10*time.Second)
		defer cancel()
		inContainerTimeout = true
	}

	args := []string{"exec"}
	if opts.WorkDir != "" {
		args = append(args, "-w", opts.WorkDir)
	}
	if opts.User != "" {
		args = append(args, "-u", opts.User)
	}
	for _, k := range sortedMapKeys(opts.Env) {
		args = append(args, "-e", fmt.Sprintf("%s=%s", k, opts.Env[k]))
	}
	if inContainerTimeout {
		secs := int(math.Ceil(opts.Timeout.Seconds()))
		if secs < 1 {
			secs = 1
		}
		wrapped := fmt.Sprintf(`if command -v timeout >/dev/null 2>&1; then timeout -k 5 %d sh -c "$1"; else sh -c "$1"; fi`, secs)
		args = append(args, d.workspace, "sh", "-c", wrapped, "_", cmd)
	} else {
		args = append(args, d.workspace, "sh", "-c", cmd)
	}

	res, err := d.backend.runner().Run(execCtx, nil, d.backend.dockerBin(), args...)
	if err == nil && inContainerTimeout && res.ExitCode == 124 {
		res.TimedOut = true
	}
	return res, err
}

// ExtractDiffs extracts a deterministic git diff against each repo's declared BaseCommit
// (including committed changes and newly created untracked files) without mutating .git/index
// and with hardened git flags to defeat .git/config tampering.
func (d *dockerInstance) ExtractDiffs(ctx context.Context) ([]RepoPatch, error) {
	if d.isDestroyed() {
		return nil, ErrInstanceDestroyed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	patches := make([]RepoPatch, 0, len(d.world.Spec.Repos))

	const diffScript = `set -eu
tmpidx=$(mktemp)
trap 'rm -f "$tmpidx"' EXIT
if [ -f .git/index ]; then
  cp .git/index "$tmpidx"
else
  rm -f "$tmpidx"
fi
base_ref="$FORGE_BASE_COMMIT"
if git -c safe.directory='*' rev-parse --verify -q refs/forge/base >/dev/null 2>&1; then
  base_ref="refs/forge/base"
fi
GIT_INDEX_FILE="$tmpidx" git \
  -c safe.directory='*' \
  -c core.hooksPath=/dev/null \
  -c core.fsmonitor=false \
  -c core.pager=cat \
  add -A
GIT_INDEX_FILE="$tmpidx" git \
  -c safe.directory='*' \
  -c core.hooksPath=/dev/null \
  -c core.fsmonitor=false \
  -c core.pager=cat \
  -c diff.mnemonicPrefix=false \
  -c diff.noprefix=false \
  diff --no-ext-diff --no-textconv --src-prefix=a/ --dst-prefix=b/ --binary --cached "$base_ref"`

	// Never run git on the host against a container-writable repo (a malicious container could plant
	// .gitattributes + .git/config clean filters to trigger host RCE). Run inside the isolated container.
	for _, repo := range d.world.Spec.Repos {
		res, err := d.Exec(ctx, diffScript, ExecOptions{
			WorkDir: path.Clean(repo.Mount),
			Env:     map[string]string{"FORGE_BASE_COMMIT": repo.BaseCommit},
		})
		if err != nil {
			return nil, fmt.Errorf("extract diff for repo %s: %w", repo.Name, err)
		}
		if res.TimedOut {
			return nil, fmt.Errorf("extract diff for repo %s timed out", repo.Name)
		}
		if res.StdoutTruncated {
			return nil, fmt.Errorf("extract diff for repo %s exceeded output buffer limit", repo.Name)
		}
		if res.ExitCode != 0 {
			return nil, fmt.Errorf("extract diff for repo %s failed (exit %d): %s",
				repo.Name, res.ExitCode, strings.TrimSpace(string(res.Stderr)))
		}
		patches = append(patches, RepoPatch{
			RepoName: repo.Name,
			Mount:    path.Clean(repo.Mount),
			Diff:     res.Stdout,
		})
	}
	return patches, nil
}

// ApplyPatches validates and applies clean-room patches to declared repos via stdin.
func (d *dockerInstance) ApplyPatches(ctx context.Context, patches []RepoPatch) error {
	if d.isDestroyed() {
		return ErrInstanceDestroyed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	repoMounts := make(map[string]string, len(d.world.Spec.Repos))
	for _, r := range d.world.Spec.Repos {
		repoMounts[r.Name] = path.Clean(r.Mount)
	}

	for _, p := range patches {
		mount, ok := repoMounts[p.RepoName]
		if !ok {
			return fmt.Errorf("patch targets unknown repo %q", p.RepoName)
		}
		if len(strings.TrimSpace(string(p.Diff))) == 0 {
			continue
		}
		if err := validatePatchDiff(p.Diff); err != nil {
			return fmt.Errorf("invalid patch for repo %s: %w", p.RepoName, err)
		}
		args := []string{
			"exec", "-i",
			"-w", mount,
			d.workspace,
			"git",
			"-c", "safe.directory=*",
			"-c", "core.hooksPath=/dev/null",
			"-c", "core.fsmonitor=false",
			"-c", "core.symlinks=false",
			"apply", "--binary", "--whitespace=nowarn", "-",
		}
		if err := d.backend.runChecked(ctx, p.Diff, args...); err != nil {
			return fmt.Errorf("apply patch to repo %s: %w", p.RepoName, err)
		}
	}
	return nil
}

// validatePatchDiff rejects oversized patches, symlink mode diffs (120000),
// non-git trailing unified diffs, non-standard prefixes, and headers targeting
// .git/, absolute paths, or '..' (including C-quoted git paths and binary diffs).
func validatePatchDiff(diff []byte) error {
	if len(diff) > defaultMaxPatchSize {
		return fmt.Errorf("patch size %d exceeds max allowed %d bytes", len(diff), defaultMaxPatchSize)
	}
	scanner := bufio.NewScanner(bytes.NewReader(diff))
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	inHeader := true
	inBinary := false
	oldRem, newRem := 0, 0
	checkTarget := func(raw, requiredPrefix string) error {
		target := raw
		if tab := strings.IndexByte(target, '\t'); tab >= 0 {
			target = target[:tab]
		}
		target = strings.TrimSpace(target)
		if strings.HasPrefix(target, "\"") && strings.HasSuffix(target, "\"") {
			unquoted, err := strconv.Unquote(target)
			if err != nil {
				return fmt.Errorf("patch header contains invalid quoted path %q: %w", target, err)
			}
			target = unquoted
		}
		if target == "" || target == "/dev/null" {
			return nil
		}
		if requiredPrefix != "" {
			if !strings.HasPrefix(target, requiredPrefix) {
				return fmt.Errorf("patch header %q must use standard %q prefix", target, requiredPrefix)
			}
			target = strings.TrimPrefix(target, requiredPrefix)
		}
		if strings.HasPrefix(target, "/") {
			return fmt.Errorf("patch header targets absolute path %q", target)
		}
		for _, seg := range strings.Split(strings.ReplaceAll(target, "\\", "/"), "/") {
			if seg == ".." {
				return fmt.Errorf("patch header contains '..' traversal in %q", target)
			}
			if strings.EqualFold(seg, ".git") {
				return fmt.Errorf("patch header targets forbidden '.git' path %q", target)
			}
		}
		return nil
	}

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if strings.HasPrefix(line, "diff --git ") {
			inHeader = true
			inBinary = false
			oldRem, newRem = 0, 0
			rawToks := parseDiffGitHeaderRawTokens(line)
			if len(rawToks) < 2 {
				return fmt.Errorf("malformed diff --git header %q", line)
			}
			if err := checkTarget(rawToks[0], "a/"); err != nil {
				return err
			}
			if err := checkTarget(rawToks[1], "b/"); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, "GIT binary patch") {
			inHeader = false
			inBinary = true
			continue
		}
		if inBinary {
			if strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ") || strings.HasPrefix(line, "@@ ") {
				return fmt.Errorf("trailing non-git unified diff header %q after binary patch is forbidden", line)
			}
			continue
		}
		if strings.HasPrefix(line, "@@ ") {
			o, n, ok := parseHunkCounts(line)
			if !ok {
				return fmt.Errorf("invalid unified diff hunk header %q", line)
			}
			inHeader = false
			oldRem, newRem = o, n
			continue
		}
		if !inHeader {
			if oldRem > 0 || newRem > 0 {
				switch {
				case strings.HasPrefix(line, "-"):
					oldRem--
				case strings.HasPrefix(line, "+"):
					newRem--
				case strings.HasPrefix(line, " ") || line == "":
					oldRem--
					newRem--
				case strings.HasPrefix(line, `\ No newline at end of file`):
					// does not decrement line counts
				default:
					return fmt.Errorf("unexpected line inside diff hunk: %q", line)
				}
				continue
			}
			// Outside active hunk: reject any trailing non-git unified diff headers (e.g. `--- ` / `+++ `).
			if strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ") {
				return fmt.Errorf("trailing non-git unified diff header %q is forbidden (must start with 'diff --git')", line)
			}
			continue
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasSuffix(trimmed, " 120000") && (strings.HasPrefix(trimmed, "new file mode ") ||
			strings.HasPrefix(trimmed, "deleted file mode ") ||
			strings.HasPrefix(trimmed, "old mode ") ||
			strings.HasPrefix(trimmed, "new mode ") ||
			strings.HasPrefix(trimmed, "index ")) {
			return fmt.Errorf("patch contains forbidden symlink mode (120000)")
		}
		switch {
		case strings.HasPrefix(line, "+++ "):
			if err := checkTarget(strings.TrimPrefix(line, "+++ "), "b/"); err != nil {
				return err
			}
		case strings.HasPrefix(line, "--- "):
			if err := checkTarget(strings.TrimPrefix(line, "--- "), "a/"); err != nil {
				return err
			}
		case strings.HasPrefix(line, "rename from "):
			if err := checkTarget(strings.TrimPrefix(line, "rename from "), ""); err != nil {
				return err
			}
		case strings.HasPrefix(line, "rename to "):
			if err := checkTarget(strings.TrimPrefix(line, "rename to "), ""); err != nil {
				return err
			}
		case strings.HasPrefix(line, "copy from "):
			if err := checkTarget(strings.TrimPrefix(line, "copy from "), ""); err != nil {
				return err
			}
		case strings.HasPrefix(line, "copy to "):
			if err := checkTarget(strings.TrimPrefix(line, "copy to "), ""); err != nil {
				return err
			}
		}
	}
	return scanner.Err()
}

func parseHunkCounts(line string) (oldCount, newCount int, ok bool) {
	// Format: @@ -start[,count] +start[,count] @@ ...
	if !strings.HasPrefix(line, "@@ ") {
		return 0, 0, false
	}
	end := strings.Index(line[3:], " @@")
	if end < 0 {
		return 0, 0, false
	}
	fields := strings.Fields(line[3 : 3+end])
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "-") || !strings.HasPrefix(fields[1], "+") {
		return 0, 0, false
	}
	parseRange := func(tok string) (int, bool) {
		body := tok[1:]
		if comma := strings.IndexByte(body, ','); comma >= 0 {
			n, err := strconv.Atoi(body[comma+1:])
			return n, err == nil && n >= 0
		}
		_, err := strconv.Atoi(body)
		return 1, err == nil
	}
	o, ok1 := parseRange(fields[0])
	n, ok2 := parseRange(fields[1])
	return o, n, ok1 && ok2
}

func parseDiffGitHeaderRawTokens(line string) []string {
	rest := strings.TrimSpace(strings.TrimPrefix(line, "diff --git "))
	var rawTokens []string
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
			rawTokens = append(rawTokens, rest[:end])
			rest = rest[end:]
		} else {
			sp := strings.IndexByte(rest, ' ')
			if sp < 0 {
				rawTokens = append(rawTokens, rest)
				break
			}
			rawTokens = append(rawTokens, rest[:sp])
			rest = rest[sp+1:]
		}
	}
	return rawTokens
}

// Destroy tears down all containers, the isolated network, and any staged host files. Idempotent.
func (d *dockerInstance) Destroy(ctx context.Context) error {
	d.mu.Lock()
	if d.destroyed {
		d.mu.Unlock()
		return nil
	}
	d.destroyed = true
	containers := append([]string(nil), d.containers...)
	netCreated := d.networkCreated
	stagingDir := d.stagingDir
	d.mu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}

	var errs []error
	// Remove containers in reverse startup order.
	for i := len(containers) - 1; i >= 0; i-- {
		if err := d.backend.runChecked(ctx, nil, "rm", "-f", containers[i]); err != nil {
			errs = append(errs, fmt.Errorf("remove container %s: %w", containers[i], err))
		}
	}
	if netCreated {
		if err := d.backend.runChecked(ctx, nil, "network", "rm", d.network); err != nil {
			errs = append(errs, fmt.Errorf("remove network %s: %w", d.network, err))
		}
	}
	if stagingDir != "" {
		// Ensure read-only staged dirs (e.g. .git/objects) are writable before removal.
		_ = makeTreeWritable(stagingDir)
		if err := os.RemoveAll(stagingDir); err != nil {
			errs = append(errs, fmt.Errorf("remove staging dir %s: %w", stagingDir, err))
		}
	}
	return errors.Join(errs...)
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func copyDir(src, dst string) error {
	// Resolve symlinked root so we always copy contents rather than creating a symlink back to the host repo.
	realSrc, err := filepath.EvalSymlinks(src)
	if err != nil {
		return fmt.Errorf("resolve source dir %q: %w", src, err)
	}
	srcInfo, err := os.Stat(realSrc)
	if err != nil || !srcInfo.IsDir() {
		return fmt.Errorf("source %q is not a directory", src)
	}

	return filepath.Walk(realSrc, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(realSrc, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		mode := info.Mode()

		if mode&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(linkTarget, target)
		}
		if info.IsDir() {
			// Ensure owner rwx so files can be copied into read-only dirs and cleaned up later.
			return os.MkdirAll(target, mode.Perm()|0o700)
		}
		if !mode.IsRegular() {
			// Skip special files (FIFOs, sockets, device nodes) so staging never deadlocks.
			return nil
		}
		return copyFile(p, target, mode.Perm()|0o600)
	})
}

func makeTreeWritable(root string) error {
	return filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if info.IsDir() {
			_ = os.Chmod(p, info.Mode().Perm()|0o700)
		} else if info.Mode().IsRegular() {
			_ = os.Chmod(p, info.Mode().Perm()|0o600)
		}
		return nil
	})
}

func copyFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
