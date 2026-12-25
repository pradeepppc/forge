package verifier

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

	"github.com/pradeepppc/forge/internal/sandbox"
	"github.com/pradeepppc/forge/internal/world"
)

type fakeInstance struct {
	id          string
	appliedDiff []sandbox.RepoPatch
	execFn      func(ctx context.Context, cmd string, opts sandbox.ExecOptions, applied []sandbox.RepoPatch) (sandbox.ExecResult, error)
	applyFn     func(ctx context.Context, patches []sandbox.RepoPatch) error
	extractDiff []sandbox.RepoPatch
	destroyed   bool
}

func (f *fakeInstance) ID() string { return f.id }

func (f *fakeInstance) Exec(ctx context.Context, cmd string, opts sandbox.ExecOptions) (sandbox.ExecResult, error) {
	if f.execFn != nil {
		return f.execFn(ctx, cmd, opts, f.appliedDiff)
	}
	return sandbox.ExecResult{ExitCode: 0}, nil
}

func (f *fakeInstance) ExtractDiffs(_ context.Context) ([]sandbox.RepoPatch, error) {
	return f.extractDiff, nil
}

func (f *fakeInstance) ApplyPatches(ctx context.Context, patches []sandbox.RepoPatch) error {
	if f.applyFn != nil {
		if err := f.applyFn(ctx, patches); err != nil {
			return err
		}
	}
	f.appliedDiff = append([]sandbox.RepoPatch(nil), patches...)
	return nil
}

func (f *fakeInstance) Destroy(_ context.Context) error {
	f.destroyed = true
	return nil
}

type fakeBackend struct {
	mu       sync.Mutex
	started  []sandbox.StartOptions
	created  []*fakeInstance
	newInst  func(idx int, opts sandbox.StartOptions) *fakeInstance
	startErr error
}

func (b *fakeBackend) Start(_ context.Context, opts sandbox.StartOptions) (sandbox.Instance, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.startErr != nil {
		return nil, b.startErr
	}
	idx := len(b.started)
	b.started = append(b.started, opts)
	var inst *fakeInstance
	if b.newInst != nil {
		inst = b.newInst(idx, opts)
	} else {
		inst = &fakeInstance{id: fmt.Sprintf("fake-%d", idx)}
	}
	b.created = append(b.created, inst)
	return inst, nil
}

func (b *fakeBackend) Fork(ctx context.Context, opts sandbox.StartOptions, count int) ([]sandbox.Instance, error) {
	out := make([]sandbox.Instance, 0, count)
	for i := 0; i < count; i++ {
		inst, err := b.Start(ctx, opts)
		if err != nil {
			return nil, err
		}
		out = append(out, inst)
	}
	return out, nil
}

const sampleOraclePatch = `diff --git a/retry.go b/retry.go
--- a/retry.go
+++ b/retry.go
@@ -10,3 +10,7 @@ func Backoff(d, max int) int {
-	return d
+	// returns true when capped
+	if d >= max {
+		return max
+	}
+	return d
 }
`

const deletionOnlyPatch = `diff --git a/bug.go b/bug.go
--- a/bug.go
+++ b/bug.go
@@ -5,4 +5,2 @@ func Run() {
 	initWork()
-	// old comment
-	corruptState()
 	finishWork()
 }
`

func makeVerifierWorld(t *testing.T, withSolution bool) *world.LoadedWorld {
	t.Helper()
	dir := t.TempDir()
	tomlContent := `
[world]
id = "retry-backoff-fix"
version = 1
verification_tier = "gold"
timeout_sec = 300

[[repos]]
name = "demo-svc"
mount = "/workspace/demo-svc"
base_commit = "abc123"

[deploy]
cmd = "/sandbox/deploy.sh"
healthcheck_urls = ["http://demo-svc:8080/healthz"]
timeout_sec = 5

[[verifier.stages]]
name = "compile"
cmd = "go build ./..."
weight = 0.25
fail_fast = true

[[verifier.stages]]
name = "unit"
cmd = "go test -json ./..."
parser = "go-test-json"
weight = 0.75
`
	if err := os.WriteFile(filepath.Join(dir, "world.toml"), []byte(tomlContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "instruction.md"), []byte("Cap retry backoff at max."), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if withSolution {
		if err := os.MkdirAll(filepath.Join(dir, "solution"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "solution", "demo-svc.patch"), []byte(sampleOraclePatch), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	loaded, err := world.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	return loaded
}

func TestGenerateMutants(t *testing.T) {
	t.Run("skips comments and mutates real code", func(t *testing.T) {
		single := []sandbox.RepoPatch{{RepoName: "demo-svc", Mount: "/workspace/demo-svc", Diff: []byte(sampleOraclePatch)}}
		mutants := GenerateMutants(single)
		if len(mutants) < 2 {
			t.Fatalf("expected at least 2 mutants, got %d", len(mutants))
		}
		for _, m := range mutants {
			if m.Name == "invert-conditions" {
				// Must NOT mutate the comment "// returns true when capped"
				if !strings.Contains(string(m.Patches[0].Diff), "// returns true when capped") {
					t.Fatalf("invert-conditions mutated comment line: %s", string(m.Patches[0].Diff))
				}
				if !strings.Contains(string(m.Patches[0].Diff), "if d < max") {
					t.Fatalf("expected d >= max inverted to d < max, got: %s", string(m.Patches[0].Diff))
				}
			}
		}
	})

	t.Run("deletion-only oracle produces keep-deleted-line mutant with updated hunk count", func(t *testing.T) {
		del := []sandbox.RepoPatch{{RepoName: "demo-svc", Mount: "/workspace/demo-svc", Diff: []byte(deletionOnlyPatch)}}
		mutants := GenerateMutants(del)
		if len(mutants) != 1 || mutants[0].Name != "keep-deleted-line" {
			t.Fatalf("expected keep-deleted-line mutant, got: %+v", mutants)
		}
		got := string(mutants[0].Patches[0].Diff)
		if !strings.Contains(got, "@@ -5,4 +5,3 @@") || !strings.Contains(got, " \tcorruptState()") {
			t.Fatalf("unexpected deletion-only mutant diff:\n%s", got)
		}
	})

	t.Run("word-boundary boolean inversion does not corrupt identifiers", func(t *testing.T) {
		if out, ok := invertConditionLine("x := trueValue"); ok {
			t.Fatalf("should not invert substring in identifier, got %q", out)
		}
		if out, ok := invertConditionLine("x := true"); !ok || out != "x := false" {
			t.Fatalf("expected true -> false, got %q ok=%v", out, ok)
		}
	})

	t.Run("multi-repo oracle produces drop-repo mutant", func(t *testing.T) {
		multi := []sandbox.RepoPatch{
			{RepoName: "api", Mount: "/workspace/api", Diff: []byte(sampleOraclePatch)},
			{RepoName: "svc", Mount: "/workspace/svc", Diff: []byte(sampleOraclePatch)},
		}
		mMulti := GenerateMutants(multi)
		foundDrop := false
		for _, m := range mMulti {
			if m.Name == "drop-repo-api" {
				foundDrop = true
			}
		}
		if !foundDrop {
			t.Fatalf("expected drop-repo-api mutant, got %+v", mMulti)
		}
	})
}

func TestLoadOraclePatches_Security(t *testing.T) {
	t.Run("symlink patch escaping world dir rejected", func(t *testing.T) {
		w := makeVerifierWorld(t, false)
		if err := os.MkdirAll(filepath.Join(w.Dir, "solution"), 0o755); err != nil {
			t.Fatal(err)
		}
		w.HasSolution = true

		outside := filepath.Join(t.TempDir(), "secret.patch")
		if err := os.WriteFile(outside, []byte(sampleOraclePatch), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(w.Dir, "solution", "demo-svc.patch")); err != nil {
			t.Fatal(err)
		}

		if _, err := LoadOraclePatches(w); err == nil || !strings.Contains(err.Error(), "escapes world directory") {
			t.Fatalf("expected symlink escape error, got: %v", err)
		}
	})

	t.Run("dangling symlink rejected", func(t *testing.T) {
		w := makeVerifierWorld(t, false)
		if err := os.MkdirAll(filepath.Join(w.Dir, "solution"), 0o755); err != nil {
			t.Fatal(err)
		}
		w.HasSolution = true
		if err := os.Symlink("/nonexistent/outside.patch", filepath.Join(w.Dir, "solution", "demo-svc.patch")); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadOraclePatches(w); err == nil {
			t.Fatalf("expected error on dangling symlink")
		}
	})
}

func TestVerifyPatches_CancellationAndHealthcheckErrors(t *testing.T) {
	w := makeVerifierWorld(t, true)

	t.Run("parent cancellation during ApplyPatches returns error instead of swallowing", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		fb := &fakeBackend{
			newInst: func(_ int, _ sandbox.StartOptions) *fakeInstance {
				return &fakeInstance{
					id: "c-1",
					applyFn: func(_ context.Context, _ []sandbox.RepoPatch) error {
						cancel()
						return context.Canceled
					},
				}
			},
		}
		v := New(fb)
		_, err := v.VerifyPatches(ctx, w, []sandbox.RepoPatch{{RepoName: "demo-svc", Diff: []byte(sampleOraclePatch)}})
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled propagated, got: %v", err)
		}
	})

	t.Run("healthcheck infra Exec error returns immediately without spinning", func(t *testing.T) {
		execErr := errors.New("docker daemon gone")
		fb := &fakeBackend{
			newInst: func(_ int, _ sandbox.StartOptions) *fakeInstance {
				return &fakeInstance{
					id: "h-1",
					execFn: func(_ context.Context, _ string, opts sandbox.ExecOptions, _ []sandbox.RepoPatch) (sandbox.ExecResult, error) {
						if opts.Env["FORGE_HEALTH_URL"] != "" {
							return sandbox.ExecResult{}, execErr
						}
						return sandbox.ExecResult{ExitCode: 0}, nil
					},
				}
			},
		}
		v := New(fb)
		v.HealthcheckInterval = time.Second
		start := time.Now()
		res, err := v.VerifyPatches(context.Background(), w, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.DeployOK || !strings.Contains(res.DeployError, "docker daemon gone") {
			t.Fatalf("expected deploy healthcheck error, got: %+v", res)
		}
		if time.Since(start) > 500*time.Millisecond {
			t.Fatalf("waitURLHealthy spun instead of returning immediately on Exec error")
		}
	})
}

func TestRunAdmissionGate_PassAndRejections(t *testing.T) {
	w := makeVerifierWorld(t, true)

	makeExec := func(passOnNoop, flakySecondOracle, mutantSurvives, mutantApplyFails bool) *fakeBackend {
		oracleCount := 0
		return &fakeBackend{
			newInst: func(idx int, _ sandbox.StartOptions) *fakeInstance {
				return &fakeInstance{
					id: fmt.Sprintf("gate-%d", idx),
					applyFn: func(_ context.Context, patches []sandbox.RepoPatch) error {
						if mutantApplyFails && len(patches) == 1 && string(patches[0].Diff) != sampleOraclePatch {
							return errors.New("patch does not apply")
						}
						return nil
					},
					execFn: func(_ context.Context, cmd string, opts sandbox.ExecOptions, applied []sandbox.RepoPatch) (sandbox.ExecResult, error) {
						if opts.Env["FORGE_HEALTH_URL"] != "" || cmd == "/sandbox/deploy.sh" || cmd == "go build ./..." {
							return sandbox.ExecResult{ExitCode: 0}, nil
						}
						isNoop := len(applied) == 0
						isOracle := len(applied) == 1 && string(applied[0].Diff) == sampleOraclePatch
						if isNoop {
							if passOnNoop {
								return sandbox.ExecResult{ExitCode: 0, Stdout: []byte("{\"Action\":\"pass\",\"Package\":\"p\",\"Test\":\"T1\"}\n")}, nil
							}
							return sandbox.ExecResult{ExitCode: 1, Stdout: []byte("{\"Action\":\"fail\",\"Package\":\"p\",\"Test\":\"T1\"}\n")}, nil
						}
						if isOracle {
							oracleCount++
							if flakySecondOracle && oracleCount == 2 {
								return sandbox.ExecResult{ExitCode: 1, Stdout: []byte("{\"Action\":\"fail\",\"Package\":\"p\",\"Test\":\"T1\"}\n")}, nil
							}
							return sandbox.ExecResult{ExitCode: 0, Stdout: []byte("{\"Action\":\"pass\",\"Package\":\"p\",\"Test\":\"T1\"}\n")}, nil
						}
						if mutantSurvives {
							return sandbox.ExecResult{ExitCode: 0, Stdout: []byte("{\"Action\":\"pass\",\"Package\":\"p\",\"Test\":\"T1\"}\n")}, nil
						}
						return sandbox.ExecResult{ExitCode: 1, Stdout: []byte("{\"Action\":\"fail\",\"Package\":\"p\",\"Test\":\"T1\"}\n")}, nil
					},
				}
			},
		}
	}

	t.Run("admitted when all 4 controls pass", func(t *testing.T) {
		v := New(makeExec(false, false, false, false))
		v.HealthcheckInterval = time.Millisecond
		rep, err := v.RunAdmissionGate(context.Background(), w, AdmissionOptions{})
		if err != nil {
			t.Fatalf("RunAdmissionGate: %v", err)
		}
		if !rep.Admitted || !rep.DeterminismOK || len(rep.MutantResults) == 0 {
			t.Fatalf("expected world admitted, got: %+v", rep)
		}
	})

	t.Run("rejects DeterminismRuns == 1", func(t *testing.T) {
		v := New(makeExec(false, false, false, false))
		if _, err := v.RunAdmissionGate(context.Background(), w, AdmissionOptions{DeterminismRuns: 1}); err == nil {
			t.Fatalf("expected error for DeterminismRuns == 1")
		}
	})

	t.Run("rejected when no-op passes", func(t *testing.T) {
		v := New(makeExec(true, false, false, false))
		v.HealthcheckInterval = time.Millisecond
		rep, err := v.RunAdmissionGate(context.Background(), w, AdmissionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Admitted || !strings.Contains(strings.Join(rep.FailureReasons, ";"), "no-op control failed") {
			t.Fatalf("expected rejection on passing no-op, got: %+v", rep)
		}
	})

	t.Run("rejected when oracle is flaky", func(t *testing.T) {
		v := New(makeExec(false, true, false, false))
		v.HealthcheckInterval = time.Millisecond
		rep, err := v.RunAdmissionGate(context.Background(), w, AdmissionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Admitted || rep.DeterminismOK {
			t.Fatalf("expected rejection on flaky oracle, got: %+v", rep)
		}
	})

	t.Run("rejected when mutant survives", func(t *testing.T) {
		v := New(makeExec(false, false, true, false))
		v.HealthcheckInterval = time.Millisecond
		rep, err := v.RunAdmissionGate(context.Background(), w, AdmissionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Admitted || !strings.Contains(strings.Join(rep.FailureReasons, ";"), "mutation gate failed") {
			t.Fatalf("expected rejection on surviving mutant, got: %+v", rep)
		}
	})

	t.Run("rejected when mutant fails to apply (never counted as killed)", func(t *testing.T) {
		v := New(makeExec(false, false, false, true))
		v.HealthcheckInterval = time.Millisecond
		rep, err := v.RunAdmissionGate(context.Background(), w, AdmissionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Admitted || !strings.Contains(strings.Join(rep.FailureReasons, ";"), "failed to apply") {
			t.Fatalf("expected rejection on unapplicable mutant, got: %+v", rep)
		}
		for _, m := range rep.MutantResults {
			if m.Killed {
				t.Fatalf("unapplicable mutant must not be marked Killed: %+v", m)
			}
		}
	})
}
