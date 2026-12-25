package miner

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func initTempGitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if _, err := runGit(ctx, dir, "init"); err != nil {
		t.Fatalf("git init: %v", err)
	}
	if _, err := runGit(ctx, dir, "add", "-A"); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if _, err := runGit(ctx, dir, "-c", "user.name=test", "-c", "user.email=test@local", "commit", "--no-gpg-sign", "-m", "initial HEAD"); err != nil {
		t.Fatalf("git commit: %v", err)
	}
	return dir
}

func TestMaterializeFault_RealGitRoundTrip(t *testing.T) {
	repoA := initTempGitRepo(t, map[string]string{
		"router.go": "package router\n\nfunc Forward(key string) string {\n\tif key != \"\" {\n\t\treturn key\n\t}\n\treturn \"none\"\n}\n",
	})
	repoB := initTempGitRepo(t, map[string]string{
		"store.go": "package store\n\nfunc Dedupe(seen bool) bool {\n\tif seen {\n\t\treturn true\n\t}\n\treturn false\n}\n",
	})

	// Add an uncommitted dirty file in repoA to verify MaterializeFault resets staged copy cleanly.
	if err := os.WriteFile(filepath.Join(repoA, "untracked_junk.tmp"), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}

	stageRoot := t.TempDir()
	mat, err := MaterializeFault(context.Background(), map[string]string{
		"repo-a": repoA,
		"repo-b": repoB,
	}, []FaultEdit{
		{
			Repo: "repo-a",
			File: "router.go",
			Old:  "if key != \"\" {\n\t\treturn key\n\t}",
			New:  "// dropped key forwarding",
		},
		{
			Repo: "repo-b",
			File: "store.go",
			Old:  "if seen {\n\t\treturn true\n\t}",
			New:  "// dropped dedupe",
		},
	}, stageRoot)
	if err != nil {
		t.Fatalf("MaterializeFault: %v", err)
	}

	// Verify both FaultPatches and OraclePatches were generated and are non-empty.
	for _, repo := range []string{"repo-a", "repo-b"} {
		if strings.TrimSpace(mat.FaultPatches[repo]) == "" || strings.TrimSpace(mat.OraclePatches[repo]) == "" {
			t.Fatalf("expected non-empty fault and oracle patches for %s", repo)
		}
		if mat.BrokenCommits[repo] == mat.OriginalHeadSHAs[repo] {
			t.Fatalf("expected broken commit SHA to differ from original HEAD for %s", repo)
		}

		if strings.Contains(mat.FaultPatches[repo], "untracked_junk.tmp") {
			t.Fatalf("dirty untracked file leaked into FaultPatch for %s", repo)
		}
		if _, err := os.Stat(filepath.Join(mat.BrokenRepoDirs[repo], "untracked_junk.tmp")); !os.IsNotExist(err) {
			t.Fatalf("dirty untracked file should have been cleaned in staged repo %s", repo)
		}

		// Prove OraclePatch applies cleanly to BrokenRepoDirs[repo] and restores original HEAD identically!
		cmd := exec.Command("git", "apply", "--binary", "-")
		cmd.Dir = mat.BrokenRepoDirs[repo]
		cmd.Stdin = bytes.NewReader([]byte(mat.OraclePatches[repo]))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git apply oracle patch failed in %s: %v (%s)", repo, err, string(out))
		}
		// Diffing restored working tree against OriginalHeadSHAs[repo] must be empty!
		diffBack, err := runGit(context.Background(), mat.BrokenRepoDirs[repo], "diff", mat.OriginalHeadSHAs[repo])
		if err != nil {
			t.Fatalf("git diff vs original HEAD: %v", err)
		}
		if strings.TrimSpace(diffBack) != "" {
			t.Fatalf("restored tree differs from original HEAD in %s:\n%s", repo, diffBack)
		}
	}
}

func TestMaterializeFault_ValidationErrors(t *testing.T) {
	repo := initTempGitRepo(t, map[string]string{
		"dup.go": "x := 1\nx := 1\n",
	})
	repos := map[string]string{"r1": repo}

	cases := []struct {
		name    string
		edits   []FaultEdit
		wantErr string
	}{
		{name: "empty edits", edits: nil, wantErr: "at least one FaultEdit"},
		{name: "unknown repo", edits: []FaultEdit{{Repo: "nope", File: "dup.go", Old: "a", New: "b"}}, wantErr: "unknown repo"},
		{name: "git path rejected", edits: []FaultEdit{{Repo: "r1", File: ".git/config", Old: "a", New: "b"}}, wantErr: "invalid"},
		{name: "traversal rejected", edits: []FaultEdit{{Repo: "r1", File: "../etc/passwd", Old: "a", New: "b"}}, wantErr: "invalid"},
		{name: "ambiguous duplicate match", edits: []FaultEdit{{Repo: "r1", File: "dup.go", Old: "x := 1", New: "x := 2"}}, wantErr: "matched 2 times"},
		{name: "missing snippet", edits: []FaultEdit{{Repo: "r1", File: "dup.go", Old: "not found", New: "y"}}, wantErr: "not found"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := MaterializeFault(context.Background(), repos, tc.edits, t.TempDir())
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}
}
