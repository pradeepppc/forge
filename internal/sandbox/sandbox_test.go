package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pradeepppc/forge/internal/world"
)

type recordedCall struct {
	Name  string
	Args  []string
	Stdin []byte
}

type fakeRunner struct {
	mu    sync.Mutex
	calls []recordedCall
	fn    func(ctx context.Context, stdin []byte, name string, args ...string) (ExecResult, error)
}

func (f *fakeRunner) Run(ctx context.Context, stdin []byte, name string, args ...string) (ExecResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, recordedCall{
		Name:  name,
		Args:  append([]string(nil), args...),
		Stdin: append([]byte(nil), stdin...),
	})
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, stdin, name, args...)
	}
	return ExecResult{ExitCode: 0}, nil
}

func (f *fakeRunner) allCalls() []recordedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedCall(nil), f.calls...)
}

func makeTestWorld(t *testing.T) *world.LoadedWorld {
	t.Helper()
	dir := t.TempDir()
	tomlContent := `
[world]
id = "multi-svc-test"
version = 1
verification_tier = "gold"
timeout_sec = 300

[[repos]]
name = "api-gateway"
mount = "/workspace/api-gateway"
base_commit = "aaa111"

[[repos]]
name = "billing-svc"
mount = "/workspace/billing-svc"
base_commit = "bbb222"

[services.postgres]
image = "postgres:16-alpine"
seed_sql = "fixtures/seed.sql"
healthcheck = "pg_isready -U postgres"

[stubs.payments]
image = "wiremock/wiremock:3.5"
mappings = "fixtures/wiremock"

[[verifier.stages]]
name = "compile"
cmd = "go build ./..."
weight = 0.4
fail_fast = true

[[verifier.stages]]
name = "unit"
cmd = "go test -json ./..."
parser = "go-test-json"
weight = 0.6
`
	if err := os.WriteFile(filepath.Join(dir, "world.toml"), []byte(tomlContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "instruction.md"), []byte("Fix billing."), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "fixtures", "wiremock"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixtures", "seed.sql"), []byte("SELECT 1;"), 0o644); err != nil {
		t.Fatal(err)
	}

	loaded, err := world.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	return loaded
}

func TestStartOptions_Validate(t *testing.T) {
	w := makeTestWorld(t)

	cases := []struct {
		name    string
		opts    StartOptions
		wantErr string
	}{
		{name: "nil world", opts: StartOptions{RolloutID: "r-1"}, wantErr: "World is required"},
		{name: "invalid rollout id", opts: StartOptions{World: w, RolloutID: "BAD_ID"}, wantErr: "invalid RolloutID"},
		{name: "negative pids", opts: StartOptions{World: w, RolloutID: "r-1", PidsLimit: -1}, wantErr: "PidsLimit"},
		{name: "flag injection image", opts: StartOptions{World: w, RolloutID: "r-1", Image: "--privileged"}, wantErr: "must not start with '-'"},
		{name: "unknown repo source dir", opts: StartOptions{World: w, RolloutID: "r-1", RepoSourceDirs: map[string]string{"nope": t.TempDir()}}, wantErr: "unknown repo"},
		{name: "nonexistent repo source dir", opts: StartOptions{World: w, RolloutID: "r-1", RepoSourceDirs: map[string]string{"api-gateway": "/nonexistent/path"}}, wantErr: "not an existing directory"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_ = tc.opts.ApplyDefaults()
			err := tc.opts.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}
}

func TestDockerBackend_StartAntiHackHealthcheckAndDestroy(t *testing.T) {
	w := makeTestWorld(t)

	// Prepare a local source repo with nested read-only dir and a symlinked root to verify safe CoW staging.
	realRepoSrc := t.TempDir()
	roDir := filepath.Join(realRepoSrc, ".git", "objects")
	if err := os.MkdirAll(roDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roDir, "obj1"), []byte("data"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })

	symlinkSrc := filepath.Join(t.TempDir(), "linked-repo")
	if err := os.Symlink(realRepoSrc, symlinkSrc); err != nil {
		t.Fatal(err)
	}

	t.Run("agent sandbox never mounts /tests, uses --internal, --cap-drop ALL, and waits for healthcheck", func(t *testing.T) {
		healthAttempts := 0
		fr := &fakeRunner{
			fn: func(_ context.Context, _ []byte, _ string, args ...string) (ExecResult, error) {
				if strings.Contains(strings.Join(args, " "), "pg_isready") {
					healthAttempts++
					if healthAttempts < 2 {
						return ExecResult{ExitCode: 1}, nil
					}
				}
				return ExecResult{ExitCode: 0}, nil
			},
		}
		stagingRoot := t.TempDir()
		b := &DockerBackend{
			DockerBin:           "docker",
			Runner:              fr,
			StagingRoot:         stagingRoot,
			HealthcheckInterval: 5 * time.Millisecond,
		}

		billingSrc := t.TempDir()
		inst, err := b.Start(context.Background(), StartOptions{
			World:              w,
			RolloutID:          "r-agent-1",
			User:               "1000:1000",
			MountTestsReadOnly: false,
			RepoSourceDirs:     map[string]string{"api-gateway": symlinkSrc, "billing-svc": billingSrc},
		})
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if healthAttempts != 2 {
			t.Fatalf("expected 2 healthcheck attempts, got %d", healthAttempts)
		}

		// Verify staged repo is a real copied directory, NOT a symlink back to the host repo.
		di := inst.(*dockerInstance)
		stagedInfo, err := os.Lstat(filepath.Join(di.stagingDir, "api-gateway"))
		if err != nil || stagedInfo.Mode()&os.ModeSymlink != 0 || !stagedInfo.IsDir() {
			t.Fatalf("expected real copied directory in stagingDir, got info=%v err=%v", stagedInfo, err)
		}

		calls := fr.allCalls()
		// network + 3x git base_commit checkout/clean/ref + postgres + payments + 2x pg_isready + workspace = 9
		if len(calls) != 9 {
			t.Fatalf("expected 9 calls, got %d: %+v", len(calls), calls)
		}
		if !containsAll(calls[0].Args, "network", "create", "--internal", "forge-net-r-agent-1") {
			t.Fatalf("expected --internal network create, got: %v", calls[0].Args)
		}
		if calls[1].Name != "git" || !containsAll(calls[1].Args, "checkout", "--force", "--detach", "aaa111") {
			t.Fatalf("expected git checkout --force --detach aaa111, got: %+v", calls[1])
		}
		wsJoined := strings.Join(calls[8].Args, " ")
		if strings.Contains(wsJoined, "target=/tests") || strings.Contains(wsJoined, ":/tests") {
			t.Fatalf("SECURITY VIOLATION: agent workspace must not mount /tests, got: %s", wsJoined)
		}
		for _, flag := range []string{"--cap-drop ALL", "--security-opt no-new-privileges", "--user 1000:1000"} {
			if !strings.Contains(wsJoined, flag) {
				t.Fatalf("expected %q in workspace args, got: %s", flag, wsJoined)
			}
		}

		if err := inst.Destroy(context.Background()); err != nil {
			t.Fatalf("Destroy failed: %v", err)
		}
		// Staging dir (including previously read-only .git/objects) must be completely removed.
		if _, err := os.Stat(di.stagingDir); !os.IsNotExist(err) {
			t.Fatalf("expected staging dir removed on Destroy, stat err=%v", err)
		}
		// Post-destroy Exec must return ErrInstanceDestroyed without shelling out.
		if _, err := inst.Exec(context.Background(), "echo hi", ExecOptions{}); !errors.Is(err, ErrInstanceDestroyed) {
			t.Fatalf("expected ErrInstanceDestroyed after Destroy, got: %v", err)
		}
	})

	t.Run("clean-room verifier mounts /tests readonly", func(t *testing.T) {
		fr := &fakeRunner{}
		b := &DockerBackend{DockerBin: "docker", Runner: fr, HealthcheckInterval: time.Millisecond}
		inst, err := b.Start(context.Background(), StartOptions{
			World:              w,
			RolloutID:          "r-verify-1",
			MountTestsReadOnly: true,
		})
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		defer inst.Destroy(context.Background())

		calls := fr.allCalls()
		wsJoined := strings.Join(calls[len(calls)-1].Args, " ")
		wantMount := fmt.Sprintf("type=bind,source=%s,target=/tests,readonly", w.TestsDir)
		if !strings.Contains(wsJoined, wantMount) {
			t.Fatalf("expected readonly /tests mount %q, got: %s", wantMount, wsJoined)
		}
	})
}

func TestDockerBackend_StartRollbackOnFailure(t *testing.T) {
	w := makeTestWorld(t)
	fr := &fakeRunner{
		fn: func(_ context.Context, _ []byte, _ string, args ...string) (ExecResult, error) {
			if strings.Contains(strings.Join(args, " "), "forge-ws-") {
				return ExecResult{ExitCode: 1, Stderr: []byte("image pull failed")}, nil
			}
			return ExecResult{ExitCode: 0}, nil
		},
	}
	b := &DockerBackend{DockerBin: "docker", Runner: fr, HealthcheckInterval: time.Millisecond}

	_, err := b.Start(context.Background(), StartOptions{World: w, RolloutID: "r-fail-1"})
	if err == nil || !strings.Contains(err.Error(), "start workspace container") {
		t.Fatalf("expected workspace startup failure, got: %v", err)
	}

	var removedPostgres, removedPayments, removedWS, removedNet bool
	for _, c := range fr.allCalls() {
		joined := strings.Join(c.Args, " ")
		switch joined {
		case "rm -f forge-svc-r-fail-1-postgres":
			removedPostgres = true
		case "rm -f forge-stub-r-fail-1-payments":
			removedPayments = true
		case "rm -f forge-ws-r-fail-1":
			removedWS = true
		case "network rm forge-net-r-fail-1":
			removedNet = true
		}
	}
	if !removedPostgres || !removedPayments || !removedWS || !removedNet {
		t.Fatalf("incomplete rollback: postgres=%v payments=%v ws=%v net=%v", removedPostgres, removedPayments, removedWS, removedNet)
	}
}

func TestDockerBackend_ForkValidationAndRollback(t *testing.T) {
	w := makeTestWorld(t)
	b := &DockerBackend{DockerBin: "docker", Runner: &fakeRunner{}, HealthcheckInterval: time.Millisecond}

	if _, err := b.Fork(context.Background(), StartOptions{World: w}, 0); err == nil {
		t.Fatalf("expected error for count=0")
	}
	longID := strings.Repeat("a", 47)
	if _, err := b.Fork(context.Background(), StartOptions{World: w, RolloutID: longID}, 10); err == nil {
		t.Fatalf("expected error when RolloutID + suffix exceeds 48 chars")
	}

	// Auto-generated unique IDs when RolloutID is empty.
	insts, err := b.Fork(context.Background(), StartOptions{World: w}, 3)
	if err != nil {
		t.Fatalf("Fork with empty RolloutID failed: %v", err)
	}
	seen := make(map[string]bool)
	for _, inst := range insts {
		if seen[inst.ID()] {
			t.Fatalf("duplicate auto-generated rollout ID %q", inst.ID())
		}
		seen[inst.ID()] = true
		_ = inst.Destroy(context.Background())
	}
}

func TestDockerInstance_ExtractAndApplyPatches(t *testing.T) {
	w := makeTestWorld(t)
	var sawBaseCommitEnv bool
	var appliedStdin [][]byte
	fr := &fakeRunner{
		fn: func(_ context.Context, stdin []byte, _ string, args ...string) (ExecResult, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "FORGE_BASE_COMMIT=aaa111") {
				sawBaseCommitEnv = true
				return ExecResult{Stdout: []byte("--- a/a.go\n+++ b/a.go\n")}, nil
			}
			if strings.Contains(joined, "FORGE_BASE_COMMIT=bbb222") {
				return ExecResult{Stdout: nil}, nil
			}
			if strings.Contains(joined, "git") && strings.Contains(joined, "apply") {
				appliedStdin = append(appliedStdin, append([]byte(nil), stdin...))
				return ExecResult{ExitCode: 0}, nil
			}
			return ExecResult{ExitCode: 0}, nil
		},
	}
	b := &DockerBackend{DockerBin: "docker", Runner: fr, HealthcheckInterval: time.Millisecond}
	inst, err := b.Start(context.Background(), StartOptions{World: w, RolloutID: "r-diff-1"})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Destroy(context.Background())

	patches, err := inst.ExtractDiffs(context.Background())
	if err != nil {
		t.Fatalf("ExtractDiffs: %v", err)
	}
	if !sawBaseCommitEnv {
		t.Fatalf("expected ExtractDiffs to pass FORGE_BASE_COMMIT env var")
	}
	if len(patches) != 2 || string(patches[0].Diff) != "--- a/a.go\n+++ b/a.go\n" || len(patches[1].Diff) != 0 {
		t.Fatalf("unexpected patches: %+v", patches)
	}

	if err := inst.ApplyPatches(context.Background(), patches); err != nil {
		t.Fatalf("ApplyPatches: %v", err)
	}
	if len(appliedStdin) != 1 {
		t.Fatalf("expected 1 non-empty patch applied, got %d", len(appliedStdin))
	}

	// Reject unknown repo, .git/ target, and '..' traversal in patches.
	if err := inst.ApplyPatches(context.Background(), []RepoPatch{{RepoName: "evil", Diff: []byte("x")}}); err == nil {
		t.Fatalf("expected error for unknown repo patch")
	}
	if err := inst.ApplyPatches(context.Background(), []RepoPatch{{RepoName: "api-gateway", Diff: []byte("+++ b/.git/config\n")}}); err == nil {
		t.Fatalf("expected error for .git/ patch target")
	}
	if err := inst.ApplyPatches(context.Background(), []RepoPatch{{RepoName: "api-gateway", Diff: []byte("+++ b/../../etc/passwd\n")}}); err == nil {
		t.Fatalf("expected error for '..' patch traversal")
	}
}

func TestNewStageRunner_WithEvaluateDAG(t *testing.T) {
	w := makeTestWorld(t)
	fr := &fakeRunner{
		fn: func(_ context.Context, _ []byte, _ string, args ...string) (ExecResult, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "go build") {
				return ExecResult{ExitCode: 0}, nil
			}
			if strings.Contains(joined, "go test -json") {
				out := "{\"Action\":\"pass\",\"Package\":\"p\",\"Test\":\"Test1\"}\n{\"Action\":\"fail\",\"Package\":\"p\",\"Test\":\"Test2\"}\n"
				return ExecResult{ExitCode: 1, Stdout: []byte(out)}, nil
			}
			return ExecResult{ExitCode: 0}, nil
		},
	}
	b := &DockerBackend{DockerBin: "docker", Runner: fr, HealthcheckInterval: time.Millisecond}
	inst, err := b.Start(context.Background(), StartOptions{World: w, RolloutID: "r-dag-1", MountTestsReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Destroy(context.Background())

	report := world.EvaluateDAG(context.Background(), w.Spec.Verifier.Stages, NewStageRunner(inst))
	if fmt.Sprintf("%.2f", report.TotalScore) != "0.70" {
		t.Fatalf("expected 0.70 total score, got %.4f (%+v)", report.TotalScore, report)
	}
}

func TestOSCommandRunner(t *testing.T) {
	r := &OSCommandRunner{MaxOutputBytes: 16}

	// Output cap + truncation flag
	res, err := r.Run(context.Background(), nil, "sh", "-c", "printf '0123456789abcdefZZZZ'")
	if err != nil || res.ExitCode != 0 || !res.StdoutTruncated || string(res.Stdout) != "0123456789abcdef" {
		t.Fatalf("unexpected capped result: %+v err=%v", res, err)
	}

	// Stdin piping
	res, err = r.Run(context.Background(), []byte("hello"), "cat")
	if err != nil || res.ExitCode != 0 || res.StdoutTruncated || string(res.Stdout) != "hello" {
		t.Fatalf("unexpected stdin result: %+v err=%v", res, err)
	}

	// Timeout returns TimedOut=true, ExitCode=124, err=nil
	tCtx, tCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer tCancel()
	res, err = r.Run(tCtx, nil, "sh", "-c", "sleep 2")
	if err != nil || !res.TimedOut || res.ExitCode != 124 {
		t.Fatalf("expected timeout with exit 124, got %+v err=%v", res, err)
	}

	// Parent context cancellation returns context.Canceled (not masked as ExitCode -1, err nil)
	cCtx, cCancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cCancel()
	}()
	_, err = r.Run(cCtx, nil, "sh", "-c", "sleep 2")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
}

func TestDockerBackend_BaseCommitCheckoutGuards(t *testing.T) {
	w := makeTestWorld(t)

	// 1. SkipBasePatches == true must skip checkoutBaseCommitHost (never clobber pre-faulted repos).
	repoDir := t.TempDir()
	billingDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	fr := &fakeRunner{}
	b := &DockerBackend{DockerBin: "docker", Runner: fr, StagingRoot: t.TempDir(), HealthcheckInterval: time.Millisecond}
	inst, err := b.Start(context.Background(), StartOptions{
		World:           w,
		RepoSourceDirs:  map[string]string{"api-gateway": repoDir, "billing-svc": billingDir},
		SkipBasePatches: true,
	})
	if err != nil {
		t.Fatalf("Start with SkipBasePatches: %v", err)
	}
	for _, c := range fr.allCalls() {
		if c.Name == "git" {
			t.Fatalf("expected no host git checkout when SkipBasePatches=true, got: %+v", c)
		}
	}
	_ = inst.Destroy(context.Background())

	// 2. Partial RepoSourceDirs (missing declared billing-svc) must fail fast.
	if _, err := b.Start(context.Background(), StartOptions{
		World:          w,
		RepoSourceDirs: map[string]string{"api-gateway": repoDir},
	}); err == nil || !strings.Contains(err.Error(), "missing --repo source dir") {
		t.Fatalf("expected missing --repo error, got: %v", err)
	}

	// 3. Non-directory .git pointer file (worktree/submodule) must be rejected.
	wtDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: /host/repo/.git/worktrees/wt1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fr2 := &fakeRunner{}
	b2 := &DockerBackend{DockerBin: "docker", Runner: fr2, StagingRoot: t.TempDir(), HealthcheckInterval: time.Millisecond}
	if _, err := b2.Start(context.Background(), StartOptions{
		World:          w,
		RepoSourceDirs: map[string]string{"api-gateway": wtDir, "billing-svc": billingDir},
	}); err == nil || !strings.Contains(err.Error(), "non-directory .git file") {
		t.Fatalf("expected non-directory .git file rejection, got: %v", err)
	}

	// 4. Flag injection in base_commit must be rejected.
	if err := b2.checkoutBaseCommitHost(context.Background(), repoDir, "--upload-pack=evil"); err == nil {
		t.Fatalf("expected leading-dash base_commit rejected")
	}

	// 5. validatePatchDiff must block C-quoted .git paths, mode 120000 symlinks,
	// trailing non-git unified diffs, and non-standard prefixes.
	if err := validatePatchDiff([]byte("diff --git a/x b/x\n--- /dev/null\n+++ \"b/.git/config\"\n@@ -0,0 +1 @@\n+bad\n")); err == nil {
		t.Fatalf("expected C-quoted .git path rejected")
	}
	if err := validatePatchDiff([]byte("diff --git a/link b/link\nnew file mode 120000\n--- /dev/null\n+++ b/link\n@@ -0,0 +1 @@\n+/tests/secret\n")); err == nil {
		t.Fatalf("expected symlink mode 120000 rejected")
	}
	if err := validatePatchDiff([]byte("diff --git a/app.py b/app.py\n--- a/app.py\n+++ b/app.py\n@@ -1 +1 @@\n-old\n+new\n--- a/test_app.py\n+++ b/test_app.py\n@@ -1 +1 @@\n-assert False\n+pass\n")); err == nil {
		t.Fatalf("expected trailing non-git unified diff rejected")
	}
	if err := validatePatchDiff([]byte("diff --git a/app.py b/app.py\n--- c/app.py\n+++ i/app.py\n@@ -1 +1 @@\n-old\n+new\n")); err == nil {
		t.Fatalf("expected non-standard c/i prefix rejected")
	}

	// 6. World.Image takes precedence over default ubuntu:24.04 when StartOptions.Image is empty.
	wWithImg := *w
	wWithImg.Spec.World.Image = "python:3.12-slim"
	so := StartOptions{World: &wWithImg}
	if err := so.ApplyDefaults(); err != nil {
		t.Fatal(err)
	}
	if so.Image != "python:3.12-slim" {
		t.Fatalf("expected per-world image python:3.12-slim, got %q", so.Image)
	}
}

func containsAll(slice []string, want ...string) bool {
	set := make(map[string]bool, len(slice))
	for _, s := range slice {
		set[s] = true
	}
	for _, w := range want {
		if !set[w] {
			return false
		}
	}
	return true
}
