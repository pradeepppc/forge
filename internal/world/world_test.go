package world

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validMultiRepoTOML = `
[world]
id = "billing-idempotency-refund"
version = 1
tier = 2
verification_tier = "gold"
timeout_sec = 900

[[repos]]
name = "api-gateway"
mount = "/workspace/api-gateway"
url = "https://github.com/org/api-gateway"
base_commit = "a1b2c3d"
build_cmd = "go build ./..."
cache_paths = ["/root/go/pkg/mod"]

[[repos]]
name = "billing-svc"
mount = "/workspace/billing-svc"
url = "https://github.com/org/billing-svc"
base_commit = "e4f5a6b"
build_cmd = "cargo build --release"

[services.postgres]
image = "postgres:16-alpine"
seed_sql = "fixtures/seed.sql"

[stubs.payments]
image = "wiremock/wiremock:3.5"
mappings = "fixtures/wiremock"

[deploy]
cmd = "/sandbox/deploy.sh"
healthcheck_urls = ["http://api-gateway:8080/healthz"]

[[verifier.stages]]
name = "compile"
cmd = "/tests/compile.sh"
weight = 0.2
fail_fast = true

[[verifier.stages]]
name = "unit"
cmd = "/tests/unit.sh"
parser = "go-test-json"
weight = 0.3

[[verifier.stages]]
name = "e2e"
cmd = "/tests/e2e.sh"
parser = "junit-xml"
weight = 0.5
`

func TestParseTOML_ValidMultiRepo(t *testing.T) {
	spec, err := ParseTOML([]byte(validMultiRepoTOML))
	if err != nil {
		t.Fatalf("expected valid TOML, got error: %v", err)
	}
	if spec.World.ID != "billing-idempotency-refund" {
		t.Fatalf("unexpected world.id: %s", spec.World.ID)
	}
	if len(spec.Repos) != 2 {
		t.Fatalf("expected 2 repos, got %d", len(spec.Repos))
	}
	if spec.Verifier.Stages[0].Parser != ParserBinary {
		t.Fatalf("expected default parser binary, got %q", spec.Verifier.Stages[0].Parser)
	}
	if spec.Deploy == nil || spec.Deploy.TimeoutSec != 120 {
		t.Fatalf("expected default deploy timeout 120, got %+v", spec.Deploy)
	}
}

func TestParseTOML_RejectsUnknownKeys(t *testing.T) {
	bad := validMultiRepoTOML + "\n[extra_bogus]\nfoo = 1\n"
	_, err := ParseTOML([]byte(bad))
	if err == nil || !strings.Contains(err.Error(), "unknown keys") {
		t.Fatalf("expected unknown keys error, got: %v", err)
	}
}

func TestValidate_Errors(t *testing.T) {
	cases := []struct {
		name    string
		toml    string
		wantErr string
	}{
		{
			name: "bad weights sum",
			toml: `
[world]
id = "bad-weights"
[[repos]]
name = "app"
mount = "/workspace/app"
base_commit = "abc123"
[[verifier.stages]]
name = "s1"
cmd = "true"
weight = 0.4
`,
			wantErr: "sum to 1.0",
		},
		{
			name: "nan weight rejected",
			toml: `
[world]
id = "nan-weight"
[[repos]]
name = "app"
mount = "/workspace/app"
base_commit = "abc123"
[[verifier.stages]]
name = "s1"
cmd = "true"
weight = nan
`,
			wantErr: "finite number",
		},
		{
			name: "inf weight rejected",
			toml: `
[world]
id = "inf-weight"
[[repos]]
name = "app"
mount = "/workspace/app"
base_commit = "abc123"
[[verifier.stages]]
name = "s1"
cmd = "true"
weight = inf
`,
			wantErr: "finite number",
		},
		{
			name: "mount path traversal",
			toml: `
[world]
id = "bad-mount"
[[repos]]
name = "app"
mount = "/workspace/../etc"
base_commit = "abc"
[[verifier.stages]]
name = "s1"
cmd = "true"
weight = 1.0
`,
			wantErr: "'..'",
		},
		{
			name: "reserved /tests mount rejected",
			toml: `
[world]
id = "reserved-mount"
[[repos]]
name = "app"
mount = "/tests/app"
base_commit = "abc"
[[verifier.stages]]
name = "s1"
cmd = "true"
weight = 1.0
`,
			wantErr: "reserved",
		},
		{
			name: "overlapping mounts rejected",
			toml: `
[world]
id = "overlap-mount"
[[repos]]
name = "r1"
mount = "/workspace/app"
base_commit = "abc"
[[repos]]
name = "r2"
mount = "/workspace/app/sub"
base_commit = "def"
[[verifier.stages]]
name = "s1"
cmd = "true"
weight = 1.0
`,
			wantErr: "overlapping repo mounts",
		},
		{
			name: "repo name path traversal",
			toml: `
[world]
id = "bad-repo-name"
[[repos]]
name = "../evil"
mount = "/workspace/app"
base_commit = "abc"
[[verifier.stages]]
name = "s1"
cmd = "true"
weight = 1.0
`,
			wantErr: "repos[0].name",
		},
		{
			name: "seed_sql path traversal",
			toml: `
[world]
id = "bad-seed"
[[repos]]
name = "app"
mount = "/workspace/app"
base_commit = "abc"
[services.db]
image = "postgres:16"
seed_sql = "../../etc/passwd"
[[verifier.stages]]
name = "s1"
cmd = "true"
weight = 1.0
`,
			wantErr: "seed_sql",
		},
		{
			name: "service stub name collision",
			toml: `
[world]
id = "svc-stub-clash"
[[repos]]
name = "app"
mount = "/workspace/app"
base_commit = "abc"
[services.api]
image = "nginx"
[stubs.api]
image = "wiremock/wiremock"
[[verifier.stages]]
name = "s1"
cmd = "true"
weight = 1.0
`,
			wantErr: "collides with services.api",
		},
		{
			name: "negative tier and deploy timeout",
			toml: `
[world]
id = "neg-fields"
tier = -1
[[repos]]
name = "app"
mount = "/workspace/app"
base_commit = "abc"
[deploy]
cmd = "/deploy.sh"
timeout_sec = -5
healthcheck_urls = ["ftp://bad-scheme"]
[[verifier.stages]]
name = "s1"
cmd = "true"
weight = 1.0
`,
			wantErr: "world.tier",
		},
		{
			name: "invalid verification tier",
			toml: `
[world]
id = "bad-tier"
verification_tier = "bronze"
[[repos]]
name = "r1"
mount = "/workspace/r1"
base_commit = "abc"
[[verifier.stages]]
name = "s1"
cmd = "true"
weight = 1.0
`,
			wantErr: "verification_tier",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseTOML([]byte(tc.toml))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}
}

func TestParsers(t *testing.T) {
	t.Run("binary", func(t *testing.T) {
		ok, err := ParseStageOutput(ParserBinary, 0, nil, nil)
		if err != nil || ok.Score != 1.0 {
			t.Fatalf("expected score 1.0, got %+v err=%v", ok, err)
		}
		fail, err := ParseStageOutput(ParserBinary, 1, nil, nil)
		if err != nil || fail.Score != 0.0 {
			t.Fatalf("expected score 0.0, got %+v err=%v", fail, err)
		}
	})

	t.Run("junit-xml nested and testcase-only", func(t *testing.T) {
		xmlOut := `<testsuites>
			<testsuite name="root">
				<testsuite name="nested" tests="4" failures="1" errors="0" skipped="1"/>
				<testsuite name="cases">
					<testcase name="ok1"/>
					<testcase name="fail1"><failure/></testcase>
					<testcase name="skip1"><skipped/></testcase>
				</testsuite>
			</testsuite>
		</testsuites>`
		res, err := ParseStageOutput(ParserJUnitXML, 1, []byte(xmlOut), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		// nested: 2 pass, 1 fail, 1 skip; cases: 1 pass, 1 fail, 1 skip => 3 pass, 2 fail, 2 skip => 3/7
		if res.Passed != 3 || res.Failed != 2 || res.Skipped != 2 || math.Abs(res.Score-(3.0/7.0)) > 1e-6 {
			t.Fatalf("unexpected counts: %+v", res)
		}
	})

	t.Run("go-test-json subtests without double-counting", func(t *testing.T) {
		goJSON := strings.Join([]string{
			`{"Action":"run","Package":"example/p","Test":"TestFoo"}`,
			`{"Action":"run","Package":"example/p","Test":"TestFoo/sub1"}`,
			`{"Action":"pass","Package":"example/p","Test":"TestFoo/sub1"}`,
			`{"Action":"run","Package":"example/p","Test":"TestFoo/sub2"}`,
			`{"Action":"fail","Package":"example/p","Test":"TestFoo/sub2"}`,
			`{"Action":"fail","Package":"example/p","Test":"TestFoo"}`,
			`{"Action":"fail","Package":"example/p"}`,
		}, "\n")
		res, err := ParseStageOutput(ParserGoTestJSON, 1, []byte(goJSON), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		// Only leaf subtests counted: 1 pass, 1 fail => 0.5 (not 1/3)
		if res.Passed != 1 || res.Failed != 1 || math.Abs(res.Score-0.5) > 1e-6 {
			t.Fatalf("unexpected subtest counts: %+v", res)
		}
	})

	t.Run("go-test-json package build-fail and panic", func(t *testing.T) {
		goJSON := strings.Join([]string{
			`{"Action":"pass","Package":"example/a","Test":"TestOK"}`,
			`{"Action":"run","Package":"example/a","Test":"TestPanics"}`,
			`{"Action":"build-fail","Package":"example/b"}`,
		}, "\n")
		res, err := ParseStageOutput(ParserGoTestJSON, 2, []byte(goJSON), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		// 1 pass, 1 unfinished panic, 1 package build-fail => 1 pass, 2 fail => 1/3
		if res.Passed != 1 || res.Failed != 2 || math.Abs(res.Score-(1.0/3.0)) > 1e-6 {
			t.Fatalf("unexpected counts: %+v", res)
		}
	})

	t.Run("cargo-json rejects compiler-only JSON and counts aborted/timeout", func(t *testing.T) {
		if _, err := ParseStageOutput(ParserCargoJSON, 1, []byte(`{"reason":"compiler-message"}`), nil); err == nil {
			t.Fatalf("expected error for compiler-only cargo output")
		}
		cargoJSON := strings.Join([]string{
			`{"type":"suite","event":"started","test_count":4}`,
			`{"type":"test","event":"started","name":"t_ok"}`,
			`{"type":"test","event":"ok","name":"t_ok"}`,
			`{"type":"test","event":"started","name":"t_timeout"}`,
			`{"type":"test","event":"timeout","name":"t_timeout"}`,
			`{"type":"test","event":"started","name":"t_aborted"}`,
			`{"type":"test","event":"ignored","name":"t_skip"}`,
		}, "\n")
		res, err := ParseStageOutput(ParserCargoJSON, 1, []byte(cargoJSON), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		// 1 pass, 2 fail (timeout + aborted), 1 skipped => 1/4 = 0.25
		if res.Passed != 1 || res.Failed != 2 || res.Skipped != 1 || math.Abs(res.Score-0.25) > 1e-6 {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("pytest-json requires summary", func(t *testing.T) {
		if _, err := ParseStageOutput(ParserPytestJSON, 1, []byte(`{}`), nil); err == nil {
			t.Fatalf("expected error for pytest-json without summary")
		}
		pytestJSON := `{"summary":{"passed":7,"failed":2,"error":1,"skipped":2,"total":12}}`
		res, err := ParseStageOutput(ParserPytestJSON, 1, []byte(pytestJSON), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		// 7 / (7 + 3 + 2) = 7/12
		if res.Passed != 7 || res.Failed != 3 || res.Skipped != 2 || math.Abs(res.Score-(7.0/12.0)) > 1e-6 {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("anti-hack: skipped tests cannot inflate score to 1.0 and fail is sticky", func(t *testing.T) {
		// 1 pass + 99 skipped must score 0.01, never 1.0
		skipJSON := `{"summary":{"passed":1,"failed":0,"error":0,"skipped":99,"total":100}}`
		res, err := ParseStageOutput(ParserPytestJSON, 0, []byte(skipJSON), nil)
		if err != nil || math.Abs(res.Score-0.01) > 1e-6 {
			t.Fatalf("expected 0.01 score for 1 pass + 99 skip, got %+v err=%v", res, err)
		}
		// Spoofed duplicate ok/pass events cannot overwrite a failure or inflate cargo count
		spoofCargo := strings.Join([]string{
			`{"type":"test","event":"started","name":"t1"}`,
			`{"type":"test","event":"failed","name":"t1"}`,
			`{"type":"test","event":"ok","name":"t1"}`,
			`{"type":"test","event":"ok","name":"t1"}`,
		}, "\n")
		cres, err := ParseStageOutput(ParserCargoJSON, 1, []byte(spoofCargo), nil)
		if err != nil || cres.Failed != 1 || cres.Passed != 0 || cres.Score != 0 {
			t.Fatalf("expected sticky fail & dedup in cargo-json, got %+v err=%v", cres, err)
		}
	})
}

func TestEvaluateDAG(t *testing.T) {
	stages := []StageSpec{
		{Name: "compile", Parser: ParserBinary, Weight: 0.2, FailFast: true},
		{Name: "unit", Parser: ParserPytestJSON, Weight: 0.3},
		{Name: "e2e", Parser: ParserJUnitXML, Weight: 0.5},
	}

	t.Run("dense partial credit", func(t *testing.T) {
		report := EvaluateDAG(context.Background(), stages, func(_ context.Context, st StageSpec) (int, []byte, []byte, error) {
			switch st.Name {
			case "compile":
				return 0, nil, nil, nil
			case "unit":
				return 1, []byte(`{"summary":{"passed":2,"failed":2,"total":4}}`), nil, nil
			case "e2e":
				return 0, []byte(`<testsuite tests="4" failures="0" errors="0" skipped="0"/>`), nil, nil
			default:
				return 1, nil, nil, errors.New("unexpected stage")
			}
		})
		if math.Abs(report.TotalScore-0.85) > 1e-6 {
			t.Fatalf("expected total score 0.85, got %f", report.TotalScore)
		}
		if report.AllPassed {
			t.Fatalf("expected AllPassed=false when unit stage had failures")
		}
	})

	t.Run("non-zero exit with 0 recorded failures scores 0", func(t *testing.T) {
		report := EvaluateDAG(context.Background(), stages, func(_ context.Context, st StageSpec) (int, []byte, []byte, error) {
			switch st.Name {
			case "compile":
				return 0, nil, nil, nil
			case "unit":
				// Teardown crash: exit 2 despite 2 passed and 0 failed
				return 2, []byte(`{"summary":{"passed":2,"failed":0,"total":2}}`), nil, nil
			case "e2e":
				return 0, []byte(`<testsuite tests="2" failures="0" errors="0" skipped="0"/>`), nil, nil
			}
			return 0, nil, nil, nil
		})
		// compile (0.2) + unit (0.0 due to exit 2) + e2e (0.5) = 0.7
		if math.Abs(report.TotalScore-0.7) > 1e-6 || report.AllPassed {
			t.Fatalf("expected 0.7 and AllPassed=false, got %+v", report)
		}
		if !strings.Contains(report.Stages[1].Error, "non-zero exit code 2") {
			t.Fatalf("expected non-zero exit error on unit stage, got: %+v", report.Stages[1])
		}
	})

	t.Run("fail_fast short-circuits downstream stages", func(t *testing.T) {
		called := 0
		report := EvaluateDAG(context.Background(), stages, func(_ context.Context, _ StageSpec) (int, []byte, []byte, error) {
			called++
			return 1, nil, nil, nil
		})
		if called != 1 || report.TotalScore != 0.0 || report.AllPassed {
			t.Fatalf("expected fail_fast after 1 stage, got called=%d report=%+v", called, report)
		}
		if !report.Stages[1].SkippedByFailFast || !report.Stages[2].SkippedByFailFast {
			t.Fatalf("expected downstream stages skipped: %+v", report.Stages)
		}
	})

	t.Run("cancelled context stops execution", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		report := EvaluateDAG(ctx, stages, func(_ context.Context, _ StageSpec) (int, []byte, []byte, error) {
			t.Fatal("runner should not be called on cancelled context")
			return 0, nil, nil, nil
		})
		if report.TotalScore != 0.0 || report.AllPassed {
			t.Fatalf("expected 0 score on cancelled ctx, got %+v", report)
		}
	})

	t.Run("nil runner does not panic", func(t *testing.T) {
		report := EvaluateDAG(context.Background(), stages, nil)
		if report.TotalScore != 0.0 || report.AllPassed || len(report.Stages) != 3 {
			t.Fatalf("unexpected nil-runner report: %+v", report)
		}
	})
}

func TestLoadDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "world.toml"), []byte(validMultiRepoTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "instruction.md"), []byte("Fix the refund idempotency bug."), 0o644); err != nil {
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

	loaded, err := LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir failed: %v", err)
	}
	if loaded.Spec.World.ID != "billing-idempotency-refund" || loaded.HasSolution {
		t.Fatalf("unexpected loaded world: %+v", loaded)
	}

	// Verify example world loads cleanly too.
	exampleDir := filepath.Join("..", "..", "examples", "single-repo-go")
	if _, err := LoadDir(exampleDir); err != nil {
		t.Fatalf("expected example world to load cleanly, got: %v", err)
	}
}
