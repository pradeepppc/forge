package miner

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pradeepppc/forge/internal/sandbox"
	"github.com/pradeepppc/forge/internal/verifier"
	"github.com/pradeepppc/forge/internal/world"
)

const sampleOTLP = `{
  "resourceSpans": [
    {
      "resource": {
        "attributes": [
          {"key": "service.name", "value": {"stringValue": "gateway"}}
        ]
      },
      "scopeSpans": [
        {
          "spans": [
            {
              "traceId": "abc1234567890001",
              "name": "POST /refund",
              "attributes": [
                {"key": "forge.e2e_test", "value": {"stringValue": "TestCheckoutRefund"}},
                {"key": "code.filepath", "value": {"stringValue": "handler.go"}},
                {"key": "code.function", "value": {"stringValue": "HandleRefund"}},
                {"key": "code.lineno", "value": {"intValue": 42}}
              ]
            },
            {
              "traceId": "abc1234567890001",
              "name": "bad-traversal",
              "attributes": [
                {"key": "code.filepath", "value": {"stringValue": "../../etc/passwd"}}
              ]
            }
          ]
        }
      ]
    },
    {
      "resource": {
        "attributes": [
          {"key": "service.name", "value": {"stringValue": "billing"}}
        ]
      },
      "scopeSpans": [
        {
          "spans": [
            {
              "traceId": "abc1234567890001",
              "name": "ProcessRefund",
              "attributes": [
                {"key": "code.filepath", "value": {"stringValue": "refund.rs"}},
                {"key": "code.function", "value": {"stringValue": "process_refund"}},
                {"key": "code.lineno", "value": {"intValue": "88"}}
              ]
            }
          ]
        }
      ]
    }
  ]
}`

func TestSanitizeSlug(t *testing.T) {
	if got := sanitizeSlug(""); got != "" {
		t.Fatalf("expected empty slug for empty input, got %q", got)
	}
	if got := sanitizeSlug("---"); got != "" {
		t.Fatalf("expected empty slug for punctuation-only input, got %q", got)
	}
	if got := sanitizeSlug("a"); got != "world-a" {
		t.Fatalf("expected world-a, got %q", got)
	}
	if got := sanitizeSlug("a" + strings.Repeat("-", 60) + "b"); got != "world-a" {
		t.Fatalf("expected truncated 1-char slug promoted to world-a, got %q", got)
	}
}

func TestParseOTLPJSON_AndReadSliceContext(t *testing.T) {
	slices, err := ParseOTLPJSON([]byte(sampleOTLP), map[string]string{
		"gateway": "api-gateway",
		"billing": "billing-svc",
	})
	if err != nil {
		t.Fatalf("ParseOTLPJSON: %v", err)
	}
	if len(slices) != 1 {
		t.Fatalf("expected 1 slice, got %d", len(slices))
	}
	s := slices[0]
	if s.ID != "testcheckoutrefund" || s.E2ETestName != "TestCheckoutRefund" {
		t.Fatalf("unexpected slice identity: %+v", s)
	}
	if len(s.RepoFiles["api-gateway"]) != 1 || s.RepoFiles["api-gateway"][0] != "handler.go" {
		t.Fatalf("expected only safe relative handler.go (no ../../etc/passwd), got: %+v", s.RepoFiles["api-gateway"])
	}

	// Test ReadSliceContext with bounded truncation and symlink escape prevention.
	gwDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(gwDir, "handler.go"), []byte(strings.Repeat("a", 100)), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(t.TempDir(), "secret.rs")
	if err := os.WriteFile(outsideFile, []byte("SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	billDir := t.TempDir()
	if err := os.Symlink(outsideFile, filepath.Join(billDir, "refund.rs")); err != nil {
		t.Fatal(err)
	}

	ctxFiles, err := ReadSliceContext(s, map[string]string{
		"api-gateway": gwDir,
		"billing-svc": billDir,
	}, 20)
	if err != nil {
		t.Fatalf("ReadSliceContext: %v", err)
	}
	if !strings.HasPrefix(ctxFiles["api-gateway"]["handler.go"], strings.Repeat("a", 20)) ||
		!strings.Contains(ctxFiles["api-gateway"]["handler.go"], "... [truncated]") {
		t.Fatalf("expected bounded truncated content, got: %q", ctxFiles["api-gateway"]["handler.go"])
	}
	if _, leaked := ctxFiles["billing-svc"]["refund.rs"]; leaked {
		t.Fatalf("SECURITY VIOLATION: symlinked outside file should have been skipped")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOpenAICompatibleProposer(t *testing.T) {
	t.Run("validates BaseURL scheme", func(t *testing.T) {
		p := &OpenAICompatibleProposer{BaseURL: "ftp://bad", Model: "gpt-4o"}
		if _, err := p.Propose(context.Background(), ProposalRequest{}); err == nil {
			t.Fatalf("expected BaseURL validation error")
		}
	})

	t.Run("parses prose-wrapped fence, ignores whitespace patches, and enforces MaxProposed", func(t *testing.T) {
		var gotAuth, gotPath string
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				gotAuth = r.Header.Get("Authorization")
				gotPath = r.URL.Path
				respBody, _ := json.Marshal(map[string]any{
					"choices": []map[string]any{
						{
							"message": map[string]any{
								"content": "Here are the tasks:\n```json\n{\"tasks\":[{\"id\":\"Refund Idempotency!\",\"instruction_md\":\"Ensure refund idempotency.\",\"oracle_patches\":{\"api-gateway\":\"diff --git a/h.go b/h.go\\n\"}},{\"id\":\"second-task\",\"instruction_md\":\"Second.\",\"oracle_patches\":{\"api-gateway\":\"diff --git a/b.go b/b.go\\n\"}}]}\n```\nDone.",
							},
						},
					},
				})
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader(respBody)),
					Header:     make(http.Header),
				}, nil
			}),
		}

		p := &OpenAICompatibleProposer{
			BaseURL:    "https://api.example.com/v1",
			APIKey:     "test-key",
			Model:      "gpt-4o",
			HTTPClient: client,
		}
		tasks, err := p.Propose(context.Background(), ProposalRequest{
			Slice:       FeatureSlice{ID: "s1", E2ETestName: "TestRefund"},
			MaxProposed: 1,
		})
		if err != nil {
			t.Fatalf("Propose: %v", err)
		}
		if gotAuth != "Bearer test-key" || gotPath != "/v1/chat/completions" {
			t.Fatalf("unexpected request auth=%q path=%q", gotAuth, gotPath)
		}
		if len(tasks) != 1 || tasks[0].ID != "refund-idempotency" {
			t.Fatalf("expected 1 capped task, got: %+v", tasks)
		}
	})
}

func TestEmitWorldDir_RejectsPathTraversalPatchKey(t *testing.T) {
	testsDir := t.TempDir()
	spec := world.WorldSpec{
		World: world.WorldMeta{ID: "safe-world", Version: 1, VerificationTier: world.TierGold, TimeoutSec: 60},
		Repos: []world.RepoSpec{{Name: "api-gateway", Mount: "/workspace/api-gateway", BaseCommit: "abc"}},
		Verifier: world.VerifierSpec{
			Stages: []world.StageSpec{{Name: "s1", Cmd: "true", Weight: 1.0}},
		},
	}
	err := EmitWorldDir(t.TempDir(), spec, "Fix bug.", testsDir, "", map[string]string{
		"../../evil": "diff --git a/x b/x\n",
	})
	if err == nil || !strings.Contains(err.Error(), "not a declared repo") {
		t.Fatalf("expected undeclared repo error, got: %v", err)
	}
}

type fakeProposer struct {
	tasks []ProposedTask
}

func (f *fakeProposer) Propose(_ context.Context, _ ProposalRequest) ([]ProposedTask, error) {
	return f.tasks, nil
}

type mockInst struct {
	applied []sandbox.RepoPatch
	good    string
}

func (m *mockInst) ID() string { return "mock" }
func (m *mockInst) Exec(_ context.Context, cmd string, _ sandbox.ExecOptions) (sandbox.ExecResult, error) {
	if cmd == "go build ./..." {
		return sandbox.ExecResult{ExitCode: 0}, nil
	}
	if len(m.applied) == 1 && string(m.applied[0].Diff) == m.good {
		return sandbox.ExecResult{ExitCode: 0, Stdout: []byte("{\"Action\":\"pass\",\"Package\":\"p\",\"Test\":\"T1\"}\n")}, nil
	}
	return sandbox.ExecResult{ExitCode: 1, Stdout: []byte("{\"Action\":\"fail\",\"Package\":\"p\",\"Test\":\"T1\"}\n")}, nil
}
func (m *mockInst) ExtractDiffs(_ context.Context) ([]sandbox.RepoPatch, error) { return nil, nil }
func (m *mockInst) ApplyPatches(_ context.Context, patches []sandbox.RepoPatch) error {
	m.applied = append([]sandbox.RepoPatch(nil), patches...)
	return nil
}
func (m *mockInst) Destroy(_ context.Context) error { return nil }

type mockBackend struct{ goodPatch string }

func (b *mockBackend) Start(_ context.Context, _ sandbox.StartOptions) (sandbox.Instance, error) {
	return &mockInst{good: b.goodPatch}, nil
}
func (b *mockBackend) Fork(_ context.Context, _ sandbox.StartOptions, _ int) ([]sandbox.Instance, error) {
	return nil, nil
}

func TestMiner_MineWithAdmissionGate(t *testing.T) {
	goodPatch := "diff --git a/h.go b/h.go\n--- a/h.go\n+++ b/h.go\n@@ -1,2 +1,4 @@\n+if x == 1 {\n+  return x\n+}\n"
	badPatch := "diff --git a/h.go b/h.go\n--- a/h.go\n+++ b/h.go\n@@ -1,2 +1,3 @@\n+if x == 999 {\n"

	testsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(testsDir, "run.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()

	baseSpec := world.WorldSpec{
		World: world.WorldMeta{ID: "template", Version: 1, VerificationTier: world.TierGold, TimeoutSec: 60},
		Repos: []world.RepoSpec{{Name: "api-gateway", Mount: "/workspace/api-gateway", BaseCommit: "abc123"}},
		Verifier: world.VerifierSpec{
			Stages: []world.StageSpec{
				{Name: "compile", Cmd: "go build ./...", Parser: world.ParserBinary, Weight: 0.2, FailFast: true},
				{Name: "unit", Cmd: "/tests/run.sh", Parser: world.ParserGoTestJSON, Weight: 0.8},
			},
		},
	}

	v := verifier.New(&mockBackend{goodPatch: goodPatch})
	v.HealthcheckInterval = time.Millisecond

	m := &Miner{
		Proposer: &fakeProposer{
			tasks: []ProposedTask{
				{
					ID:            "good-refund-task",
					InstructionMD: "Fix refund idempotency.",
					OraclePatches: map[string]string{"api-gateway": goodPatch},
				},
				{
					ID:            "bad-oracle-task",
					InstructionMD: "Broken oracle.",
					OraclePatches: map[string]string{"api-gateway": badPatch},
				},
				{
					ID:            "unknown-repo-task",
					InstructionMD: "Wrong repo.",
					OraclePatches: map[string]string{"nonexistent": goodPatch},
				},
			},
		},
		Verifier: v,
	}

	rep, err := m.Mine(context.Background(), []FeatureSlice{{ID: "s1", E2ETestName: "TestRefund"}}, MineConfig{
		BaseWorldSpec: baseSpec,
		TestsDir:      testsDir,
		OutputDir:     outDir,
		MaxTasks:      5,
	})
	if err != nil {
		t.Fatalf("Mine: %v", err)
	}
	if rep.AdmittedCount != 1 || rep.SkippedCount != 2 {
		t.Fatalf("expected 1 admitted and 2 skipped, got: %+v", rep)
	}
	// Verify BaseWorldSpec was not mutated.
	if baseSpec.World.ID != "template" {
		t.Fatalf("BaseWorldSpec.World.ID was mutated to %q", baseSpec.World.ID)
	}

	loaded, err := world.LoadDir(filepath.Join(outDir, "good-refund-task"))
	if err != nil {
		t.Fatalf("admitted world failed LoadDir: %v", err)
	}
	if !loaded.HasSolution || loaded.Spec.World.ID != "good-refund-task" || loaded.Spec.World.VerificationTier != world.TierGold {
		t.Fatalf("unexpected emitted world: %+v", loaded)
	}

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "good-refund-task" {
		t.Fatalf("expected only good-refund-task in outDir, got: %+v", entries)
	}
}
