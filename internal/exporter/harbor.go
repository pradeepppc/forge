package exporter

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/pradeepppc/forge/internal/world"
)

// HarborOptions configures exporting a Forge LoadedWorld into a Harbor task directory.
type HarborOptions struct {
	BaseImage string // default "ubuntu:24.04"
	Force     bool   // atomically replace outDir if it already exists
}

// ExportHarbor converts a validated Forge world into a Harbor-compatible task bundle:
//
//	outDir/
//	├── task.toml
//	├── instruction.md
//	├── environment/
//	│   ├── Dockerfile
//	│   └── base_patches/ (optional, if world has base_patches)
//	├── solution/
//	│   ├── solve.sh
//	│   └── <repo>.patch
//	└── tests/
//	    ├── test.sh
//	    └── <copied world tests>
func ExportHarbor(w *world.LoadedWorld, outDir string, opts HarborOptions) error {
	if w == nil {
		return fmt.Errorf("world is nil")
	}
	if err := w.Spec.Validate(); err != nil {
		return fmt.Errorf("invalid world spec: %w", err)
	}
	if strings.TrimSpace(outDir) == "" {
		return fmt.Errorf("outDir is required")
	}
	baseImage := strings.TrimSpace(opts.BaseImage)
	if baseImage == "" {
		baseImage = strings.TrimSpace(w.Spec.World.Image)
	}
	if baseImage == "" {
		baseImage = "ubuntu:24.04"
	}
	if strings.ContainsAny(baseImage, "\r\n\x00 \t") || strings.HasPrefix(baseImage, "-") {
		return fmt.Errorf("invalid BaseImage %q", baseImage)
	}

	// Validate repo fields for safe Dockerfile / git rendering.
	for i, r := range w.Spec.Repos {
		if err := validateRepoForDockerfile(r); err != nil {
			return fmt.Errorf("repos[%d] (%s): %w", i, r.Name, err)
		}
	}

	absOut, err := filepath.Abs(outDir)
	if err != nil {
		return fmt.Errorf("resolve outDir: %w", err)
	}
	if absOut == filepath.Dir(absOut) {
		return fmt.Errorf("refusing to export to filesystem root %q", absOut)
	}
	if err := checkNoPathOverlap(w.Dir, absOut); err != nil {
		return err
	}

	// Fail fast when !Force and outDir already exists.
	_, statErr := os.Lstat(absOut)
	outExists := statErr == nil
	if outExists && !opts.Force {
		return fmt.Errorf("output directory %s already exists (pass --force to overwrite)", absOut)
	}

	// Never silently clobber an existing tests/test.sh or tests/test_patches inside the source world.
	if _, err := os.Lstat(filepath.Join(w.TestsDir, "test.sh")); err == nil {
		return fmt.Errorf("world tests/ already contains test.sh; rename it before exporting to Harbor")
	}
	if w.HasTestPatches {
		if _, err := os.Lstat(filepath.Join(w.TestsDir, "test_patches")); err == nil {
			return fmt.Errorf("world tests/ already contains test_patches; rename it before exporting to Harbor")
		}
	}

	// Stage everything into a temp sibling directory FIRST so existing outDir is never lost on failure.
	parentDir := filepath.Dir(absOut)
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return fmt.Errorf("create parent dir: %w", err)
	}
	stageDir, err := os.MkdirTemp(parentDir, ".forge-harbor-export-*")
	if err != nil {
		return fmt.Errorf("create export staging dir: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(stageDir)
	}()

	envDir := filepath.Join(stageDir, "environment")
	solDir := filepath.Join(stageDir, "solution")
	testsDir := filepath.Join(stageDir, "tests")
	for _, d := range []string{envDir, solDir, testsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", d, err)
		}
	}

	// 1. task.toml
	if err := os.WriteFile(filepath.Join(stageDir, "task.toml"), []byte(renderHarborTaskTOML(w)), 0o644); err != nil {
		return fmt.Errorf("write task.toml: %w", err)
	}

	// 2. instruction.md
	if err := os.WriteFile(filepath.Join(stageDir, "instruction.md"), []byte(strings.TrimSpace(w.Instruction)+"\n"), 0o644); err != nil {
		return fmt.Errorf("write instruction.md: %w", err)
	}

	// 3. environment/Dockerfile (+ optional base_patches/)
	copiedBasePatches := make(map[string]bool)
	if w.HasBasePatches {
		bpDst := filepath.Join(envDir, "base_patches")
		if err := os.MkdirAll(bpDst, 0o755); err != nil {
			return fmt.Errorf("mkdir environment/base_patches: %w", err)
		}
		for _, repo := range w.Spec.Repos {
			src := filepath.Join(w.BasePatchesDir, repo.Name+".patch")
			data, err := readRegularWithin(w.Dir, src)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return fmt.Errorf("read base_patch %s: %w", repo.Name, err)
			}
			if len(strings.TrimSpace(string(data))) > 0 {
				if err := os.WriteFile(filepath.Join(bpDst, repo.Name+".patch"), data, 0o644); err != nil {
					return fmt.Errorf("write base patch %s: %w", repo.Name, err)
				}
				copiedBasePatches[repo.Name] = true
			}
		}
	}
	dockerfile := renderHarborDockerfile(w, baseImage, copiedBasePatches)
	if err := os.WriteFile(filepath.Join(envDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		return fmt.Errorf("write environment/Dockerfile: %w", err)
	}

	// 4. solution/solve.sh + solution/<repo>.patch
	copiedSolPatches := make([]world.RepoSpec, 0, len(w.Spec.Repos))
	if w.HasSolution {
		for _, repo := range w.Spec.Repos {
			src := filepath.Join(w.SolutionDir, repo.Name+".patch")
			data, err := readRegularWithin(w.Dir, src)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return fmt.Errorf("read solution patch %s: %w", repo.Name, err)
			}
			if len(strings.TrimSpace(string(data))) > 0 {
				if err := os.WriteFile(filepath.Join(solDir, repo.Name+".patch"), data, 0o644); err != nil {
					return fmt.Errorf("write solution patch %s: %w", repo.Name, err)
				}
				copiedSolPatches = append(copiedSolPatches, repo)
			}
		}
	}
	solveSh := renderHarborSolveSh(copiedSolPatches)
	if err := os.WriteFile(filepath.Join(solDir, "solve.sh"), []byte(solveSh), 0o755); err != nil {
		return fmt.Errorf("write solution/solve.sh: %w", err)
	}

	// 5. tests/ (copy world tests + optional hidden test_patches/ + generate tests/test.sh writing /logs/verifier/reward.txt)
	if err := copyDirRegular(w.TestsDir, testsDir); err != nil {
		return fmt.Errorf("copy tests dir: %w", err)
	}
	copiedTestPatches := make([]world.RepoSpec, 0, len(w.Spec.Repos))
	if w.HasTestPatches {
		tpOutDir := filepath.Join(testsDir, "test_patches")
		if err := os.MkdirAll(tpOutDir, 0o755); err != nil {
			return fmt.Errorf("create tests/test_patches dir: %w", err)
		}
		for _, repo := range w.Spec.Repos {
			src := filepath.Join(w.TestPatchesDir, repo.Name+".patch")
			data, err := readRegularWithin(w.Dir, src)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return fmt.Errorf("read test patch %s: %w", repo.Name, err)
			}
			if len(strings.TrimSpace(string(data))) > 0 {
				if err := os.WriteFile(filepath.Join(tpOutDir, repo.Name+".patch"), data, 0o644); err != nil {
					return fmt.Errorf("write test patch %s: %w", repo.Name, err)
				}
				copiedTestPatches = append(copiedTestPatches, repo)
			}
		}
	}
	testSh := renderHarborTestSh(w, copiedTestPatches)
	if err := os.WriteFile(filepath.Join(testsDir, "test.sh"), []byte(testSh), 0o755); err != nil {
		return fmt.Errorf("write tests/test.sh: %w", err)
	}

	// Ensure exported directory has standard 0755 permissions (MkdirTemp creates 0700).
	if err := os.Chmod(stageDir, 0o755); err != nil {
		return fmt.Errorf("chmod staging dir: %w", err)
	}

	// Atomically publish (with backup & restore when replacing an existing outDir under --force).
	if opts.Force {
		if _, err := os.Lstat(absOut); err == nil {
			backupDir := stageDir + ".backup"
			if err := os.Rename(absOut, backupDir); err != nil {
				return fmt.Errorf("backup existing %s: %w", absOut, err)
			}
			if err := os.Rename(stageDir, absOut); err != nil {
				_ = os.Rename(backupDir, absOut) // restore original on failure
				return fmt.Errorf("publish harbor task to %s: %w", absOut, err)
			}
			_ = os.RemoveAll(backupDir)
			return nil
		}
	}

	if err := os.Rename(stageDir, absOut); err != nil {
		return fmt.Errorf("publish harbor task to %s: %w", absOut, err)
	}
	return nil
}

func validateRepoForDockerfile(r world.RepoSpec) error {
	for _, field := range []struct {
		name string
		val  string
	}{
		{"url", r.URL},
		{"base_commit", r.BaseCommit},
		{"mount", r.Mount},
	} {
		if strings.ContainsAny(field.val, "\r\n\x00") {
			return fmt.Errorf("%s must not contain newline or NUL characters", field.name)
		}
	}
	if strings.HasPrefix(r.BaseCommit, "-") {
		return fmt.Errorf("base_commit %q must not start with '-'", r.BaseCommit)
	}
	if url := strings.TrimSpace(r.URL); url != "" {
		if strings.HasPrefix(url, "-") {
			return fmt.Errorf("url %q must not start with '-'", url)
		}
		allowed := strings.HasPrefix(url, "https://") ||
			strings.HasPrefix(url, "http://") ||
			strings.HasPrefix(url, "ssh://") ||
			strings.HasPrefix(url, "git://") ||
			strings.HasPrefix(url, "git@")
		if !allowed {
			return fmt.Errorf("url %q must use https://, http://, ssh://, git://, or git@", url)
		}
	}
	return nil
}

func checkNoPathOverlap(worldDir, absOut string) error {
	realWorld, err := filepath.EvalSymlinks(worldDir)
	if err != nil {
		realWorld = filepath.Clean(worldDir)
	}
	resolvedOut := resolveExistingPrefix(absOut)

	if realWorld == resolvedOut {
		return fmt.Errorf("outDir %q must not be the same as source world directory", absOut)
	}
	if rel, err := filepath.Rel(realWorld, resolvedOut); err == nil && !strings.HasPrefix(rel, "..") {
		return fmt.Errorf("outDir %q must not be inside source world directory %q", absOut, realWorld)
	}
	if rel, err := filepath.Rel(resolvedOut, realWorld); err == nil && !strings.HasPrefix(rel, "..") {
		return fmt.Errorf("outDir %q must not be an ancestor of source world directory %q", absOut, realWorld)
	}
	return nil
}

func resolveExistingPrefix(p string) string {
	clean := filepath.Clean(p)
	var suffix []string
	cur := clean
	for {
		if realPath, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{realPath}, suffix...)
			return filepath.Join(parts...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		suffix = append([]string{filepath.Base(cur)}, suffix...)
		cur = parent
	}
}

func renderHarborTaskTOML(w *world.LoadedWorld) string {
	repoNames := make([]string, len(w.Spec.Repos))
	for i, r := range w.Spec.Repos {
		repoNames[i] = fmt.Sprintf("%q", r.Name)
	}
	timeout := w.Spec.World.TimeoutSec
	if timeout <= 0 {
		timeout = 600
	}
	return fmt.Sprintf(`version = "1.0"

[metadata]
author_name = "forge"
difficulty = "tier-%d"
category = "software-engineering"
tags = ["forge", %q]

[metadata.forge]
world_id = %q
world_version = %d
tier = %d
verification_tier = %q
repos = [%s]

[verifier]
timeout_sec = %d.0

[agent]
timeout_sec = %d.0

[environment]
build_timeout_sec = 600.0
cpus = 2
memory_mb = 4096
storage_mb = 10240
`,
		w.Spec.World.Tier,
		string(w.Spec.World.VerificationTier),
		w.Spec.World.ID,
		w.Spec.World.Version,
		w.Spec.World.Tier,
		string(w.Spec.World.VerificationTier),
		strings.Join(repoNames, ", "),
		timeout,
		timeout,
	)
}

func renderHarborDockerfile(w *world.LoadedWorld, baseImage string, basePatches map[string]bool) string {
	var sb strings.Builder
	sb.WriteString("# Generated by Forge (forge export --format harbor)\n")
	sb.WriteString("# Note: The base image must include git, sh, and awk.\n")
	if len(w.Spec.Services) > 0 || len(w.Spec.Stubs) > 0 {
		var svcs []string
		for k := range w.Spec.Services {
			svcs = append(svcs, "service:"+k)
		}
		for k := range w.Spec.Stubs {
			svcs = append(svcs, "stub:"+k)
		}
		sort.Strings(svcs)
		fmt.Fprintf(&sb, "# Note: This multi-service world declares [%s].\n", strings.Join(svcs, ", "))
		sb.WriteString("# Add a Harbor environment/docker-compose.yaml to run supporting containers alongside this image.\n")
	}
	fmt.Fprintf(&sb, "FROM %s\n\n", baseImage)
	sb.WriteString("RUN command -v git >/dev/null 2>&1 || (command -v apt-get >/dev/null 2>&1 && apt-get update && apt-get install -y --no-install-recommends git ca-certificates && rm -rf /var/lib/apt/lists/*) || (command -v apk >/dev/null 2>&1 && apk add --no-cache git ca-certificates)\n\n")
	sb.WriteString("WORKDIR /workspace\n\n")
	if len(basePatches) > 0 {
		sb.WriteString("COPY base_patches /tmp/forge_base_patches\n\n")
	}

	for _, r := range w.Spec.Repos {
		mount := path.Clean(r.Mount)
		if strings.TrimSpace(r.URL) != "" {
			fmt.Fprintf(&sb, "RUN git clone -- %s %s && git -C %s checkout %s\n",
				shellQuote(r.URL), shellQuote(mount), shellQuote(mount), shellQuote(r.BaseCommit))
		} else {
			fmt.Fprintf(&sb, "RUN mkdir -p %s\n", shellQuote(mount))
		}
		if basePatches[r.Name] {
			patchPath := fmt.Sprintf("/tmp/forge_base_patches/%s.patch", r.Name)
			fmt.Fprintf(&sb, "RUN git -C %s apply --binary --whitespace=nowarn %s && \\\n"+
				"    git -C %s add -A && \\\n"+
				"    git -C %s -c user.name=forge -c user.email=forge@local commit --no-gpg-sign -m 'forge: base fault'\n",
				shellQuote(mount), shellQuote(patchPath), shellQuote(mount), shellQuote(mount))
		}
	}

	if len(basePatches) > 0 {
		sb.WriteString("RUN rm -rf /tmp/forge_base_patches\n")
	}
	return sb.String()
}

func renderHarborSolveSh(repos []world.RepoSpec) string {
	var sb strings.Builder
	sb.WriteString("#!/usr/bin/env bash\nset -euo pipefail\n\n")
	sb.WriteString("SOL_DIR=\"$(cd \"$(dirname \"$0\")\" && pwd)\"\n")
	if len(repos) == 0 {
		sb.WriteString("echo 'No solution patches present.' >&2\nexit 1\n")
		return sb.String()
	}
	for _, r := range repos {
		mount := path.Clean(r.Mount)
		fmt.Fprintf(&sb, "git -C %s apply --binary --whitespace=nowarn \"$SOL_DIR/%s.patch\"\n",
			shellQuote(mount), r.Name)
	}
	return sb.String()
}

func renderHarborTestSh(w *world.LoadedWorld, testPatches []world.RepoSpec) string {
	var sb strings.Builder
	sb.WriteString("#!/usr/bin/env bash\nset -u\n")
	sb.WriteString("# Generated by Forge. Stage scores use exit-code weighting in Harbor;\n")
	sb.WriteString("# use `forge daemon` / `forge verify` for full structured partial-credit parsing.\n\n")
	sb.WriteString("TESTS_DIR=\"$(cd \"$(dirname \"$0\")\" && pwd)\"\n")
	sb.WriteString("mkdir -p /logs/verifier\n")
	sb.WriteString("TOTAL_WEIGHTED=0.000000\n\n")
	if len(testPatches) > 0 {
		sb.WriteString("# Apply hidden verification test_patches/ (never visible to agent during rollout)\n")
		for _, r := range testPatches {
			mount := path.Clean(r.Mount)
			fmt.Fprintf(&sb, "git -C %s -c safe.directory='*' -c core.hooksPath=/dev/null -c core.fsmonitor=false -c core.symlinks=false apply --binary --whitespace=nowarn \"$TESTS_DIR/test_patches/%s.patch\"\n",
				shellQuote(mount), r.Name)
			sb.WriteString("if [ $? -ne 0 ]; then\n  echo \"0.000000\" > /logs/verifier/reward.txt\n  exit 0\nfi\n")
		}
		sb.WriteString("\n")
	}
	sb.WriteString("run_with_timeout() {\n")
	sb.WriteString("  local secs=\"$1\"; shift\n")
	sb.WriteString("  if [ \"$secs\" -gt 0 ] && command -v timeout >/dev/null 2>&1; then\n")
	sb.WriteString("    timeout \"$secs\" sh -c \"$1\"\n")
	sb.WriteString("  else\n")
	sb.WriteString("    sh -c \"$1\"\n")
	sb.WriteString("  fi\n")
	sb.WriteString("}\n")

	if w.Spec.Deploy != nil {
		fmt.Fprintf(&sb, "\n# Deploy step\nrun_with_timeout %d %s\nif [ $? -ne 0 ]; then\n  echo \"0.000000\" > /logs/verifier/reward.txt\n  exit 0\nfi\n",
			w.Spec.Deploy.TimeoutSec, shellQuote(w.Spec.Deploy.Cmd))
	}

	for _, st := range w.Spec.Verifier.Stages {
		fmt.Fprintf(&sb, "\n# Stage: %s (weight=%.4f, parser=%s, fail_fast=%v)\n", st.Name, st.Weight, st.Parser, st.FailFast)
		fmt.Fprintf(&sb, "run_with_timeout %d %s\nRC=$?\n", st.TimeoutSec, shellQuote(st.Cmd))
		fmt.Fprintf(&sb, "if [ \"$RC\" -eq 0 ]; then\n  TOTAL_WEIGHTED=$(LC_ALL=C awk -v a=\"$TOTAL_WEIGHTED\" -v b=\"%.6f\" 'BEGIN { printf \"%%.6f\", a + b }')\n", st.Weight)
		if st.FailFast {
			sb.WriteString("else\n  echo \"$TOTAL_WEIGHTED\" > /logs/verifier/reward.txt\n  exit 0\n")
		}
		sb.WriteString("fi\n")
	}

	sb.WriteString("\necho \"$TOTAL_WEIGHTED\" > /logs/verifier/reward.txt\n")
	return sb.String()
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func readRegularWithin(rootDir, target string) ([]byte, error) {
	if _, err := os.Lstat(target); err != nil {
		return nil, err
	}
	realRoot, err := filepath.EvalSymlinks(rootDir)
	if err != nil {
		return nil, err
	}
	realTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(realRoot, realTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("path %s escapes root", target)
	}
	info, err := os.Stat(realTarget)
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("path %s is not a regular file", target)
	}
	return os.ReadFile(realTarget)
}

func copyDirRegular(src, dst string) error {
	realSrc, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	var paths []string
	if err := filepath.Walk(realSrc, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		paths = append(paths, p)
		return nil
	}); err != nil {
		return err
	}
	sort.Strings(paths)

	for _, p := range paths {
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(realSrc, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if fi.IsDir() {
			if err := os.MkdirAll(target, fi.Mode().Perm()|0o700); err != nil {
				return err
			}
			continue
		}
		if !fi.Mode().IsRegular() {
			continue
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fi.Mode().Perm()|0o600)
		if err != nil {
			in.Close()
			return err
		}
		_, cpErr := io.Copy(out, in)
		in.Close()
		clErr := out.Close()
		if cpErr != nil {
			return cpErr
		}
		if clErr != nil {
			return clErr
		}
	}
	return nil
}
