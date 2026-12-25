package exporter

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pradeepppc/forge/internal/world"
)

func makeExportWorld(t *testing.T, extraTOML string) *world.LoadedWorld {
	t.Helper()
	wDir := t.TempDir()
	tomlBody := `
[world]
id = "watermill-outbox-fix"
version = 1
tier = 2
verification_tier = "gold"
timeout_sec = 450

[[repos]]
name = "watermill"
mount = "/workspace/watermill"
url = "https://github.com/ThreeDotsLabs/watermill"
base_commit = "abc123"

[[verifier.stages]]
name = "compile"
cmd = "go build ./..."
weight = 0.25
fail_fast = true

[[verifier.stages]]
name = "unit"
cmd = "sh /tests/run.sh"
parser = "go-test-json"
weight = 0.75
` + extraTOML
	if err := os.WriteFile(filepath.Join(wDir, "world.toml"), []byte(tomlBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wDir, "instruction.md"), []byte("Fix deduplication regression."), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wDir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wDir, "tests", "run.sh"), []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wDir, "base_patches"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wDir, "base_patches", "watermill.patch"), []byte("diff --git a/a b/a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wDir, "solution"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wDir, "solution", "watermill.patch"), []byte("diff --git a/a b/a\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	loaded, err := world.LoadDir(wDir)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	return loaded
}

func TestExportHarbor_HappyPathAndForce(t *testing.T) {
	loaded := makeExportWorld(t, "\n[services.postgres]\nimage = \"postgres:15.3\"\n")
	outDir := filepath.Join(t.TempDir(), "harbor-out")

	if err := ExportHarbor(loaded, outDir, HarborOptions{BaseImage: "golang:1.25"}); err != nil {
		t.Fatalf("ExportHarbor: %v", err)
	}

	// Re-exporting without Force must fail.
	if err := ExportHarbor(loaded, outDir, HarborOptions{}); err == nil {
		t.Fatalf("expected error when outDir already exists without Force")
	}

	// Re-exporting WITH Force must succeed cleanly and preserve 0755 permissions.
	if err := ExportHarbor(loaded, outDir, HarborOptions{BaseImage: "golang:1.25", Force: true}); err != nil {
		t.Fatalf("ExportHarbor Force: %v", err)
	}
	dirInfo, err := os.Stat(outDir)
	if err != nil || dirInfo.Mode().Perm() != 0o755 {
		t.Fatalf("expected exported dir mode 0755, got %v err=%v", dirInfo.Mode().Perm(), err)
	}

	// Verify Dockerfile contains git clone --, base_patches, and multi-service note.
	dfBytes, _ := os.ReadFile(filepath.Join(outDir, "environment", "Dockerfile"))
	df := string(dfBytes)
	if !strings.Contains(df, "git clone --") || !strings.Contains(df, "service:postgres") || !strings.Contains(df, "COPY base_patches") {
		t.Fatalf("unexpected Dockerfile:\n%s", df)
	}

	// Verify tests/test.sh uses LC_ALL=C awk and writes /logs/verifier/reward.txt.
	testShBytes, _ := os.ReadFile(filepath.Join(outDir, "tests", "test.sh"))
	if !strings.Contains(string(testShBytes), "LC_ALL=C awk") || !strings.Contains(string(testShBytes), "/logs/verifier/reward.txt") {
		t.Fatalf("unexpected tests/test.sh:\n%s", string(testShBytes))
	}
}

func TestExportHarbor_SafetyGuards(t *testing.T) {
	loaded := makeExportWorld(t, "")

	// Reject exporting onto source world dir or inside it.
	if err := ExportHarbor(loaded, loaded.Dir, HarborOptions{Force: true}); err == nil {
		t.Fatalf("expected error when outDir == world.Dir")
	}
	if err := ExportHarbor(loaded, filepath.Join(loaded.Dir, "sub"), HarborOptions{Force: true}); err == nil {
		t.Fatalf("expected error when outDir is inside world.Dir")
	}
	if err := ExportHarbor(loaded, "/", HarborOptions{Force: true}); err == nil {
		t.Fatalf("expected error when outDir is filesystem root")
	}

	// Reject git flag injection in repo URL or base_commit.
	badURL := *loaded
	badURL.Spec.Repos = []world.RepoSpec{{Name: "watermill", Mount: "/workspace/watermill", URL: "--upload-pack=evil", BaseCommit: "abc"}}
	if err := ExportHarbor(&badURL, filepath.Join(t.TempDir(), "out"), HarborOptions{}); err == nil {
		t.Fatalf("expected error for leading '-' in repo URL")
	}

	// Reject existing tests/test.sh collision.
	if err := os.WriteFile(filepath.Join(loaded.TestsDir, "test.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ExportHarbor(loaded, filepath.Join(t.TempDir(), "out2"), HarborOptions{}); err == nil || !strings.Contains(err.Error(), "already contains test.sh") {
		t.Fatalf("expected error when world tests/ already has test.sh, got: %v", err)
	}
}

func TestExportHarbor_IncludesTestPatchesAndGit(t *testing.T) {
	loaded := makeExportWorld(t, "")
	if err := os.MkdirAll(filepath.Join(loaded.Dir, "test_patches"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loaded.Dir, "test_patches", "watermill.patch"), []byte("diff --git a/x_test.go b/x_test.go\n--- /dev/null\n+++ b/x_test.go\n@@ -0,0 +1 @@\n+package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reloaded, err := world.LoadDir(loaded.Dir)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "harbor-tp")
	if err := ExportHarbor(reloaded, out, HarborOptions{}); err != nil {
		t.Fatalf("ExportHarbor: %v", err)
	}
	dfBytes, err := os.ReadFile(filepath.Join(out, "environment", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dfBytes), "command -v git") {
		t.Fatalf("expected git install fallback in Dockerfile:\n%s", string(dfBytes))
	}
	testShBytes, err := os.ReadFile(filepath.Join(out, "tests", "test.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(testShBytes), "test_patches/watermill.patch") {
		t.Fatalf("expected test_patches applied in tests/test.sh:\n%s", string(testShBytes))
	}
	if _, err := os.Stat(filepath.Join(out, "tests", "test_patches", "watermill.patch")); err != nil {
		t.Fatalf("expected copied test_patches/watermill.patch: %v", err)
	}
}
