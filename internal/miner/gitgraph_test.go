package miner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pradeepppc/forge/internal/verifier"
	"github.com/pradeepppc/forge/internal/world"
)

func TestAnalyzePatches_AndComplexityGate(t *testing.T) {
	small := map[string]string{
		"r1": "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,1 +1,1 @@\n-if x == 1 {\n+if x != 1 {\n",
	}
	m := AnalyzePatches(small)
	if m.AddedLines != 1 || m.RemovedLines != 1 || m.ChangedLines != 2 || m.FilesTouched != 1 || m.ReposTouched != 1 {
		t.Fatalf("unexpected patch metrics: %+v", m)
	}
	if _, err := CheckComplexity(small, ComplexityPolicy{MinChangedLines: 20}); err == nil {
		t.Fatalf("expected complexity gate to reject 2-line trivial bug")
	}

	// Verify Miner.Mine rejects trivial tasks before calling the Admission Gate.
	baseSpec := world.WorldSpec{
		World: world.WorldMeta{ID: "tpl", Version: 1, VerificationTier: world.TierGold, TimeoutSec: 60},
		Repos: []world.RepoSpec{{Name: "r1", Mount: "/workspace/r1", BaseCommit: "abc"}},
		Verifier: world.VerifierSpec{
			Stages: []world.StageSpec{{Name: "s1", Cmd: "true", Weight: 1.0}},
		},
	}
	mRunner := &Miner{
		Proposer: &fakeProposer{
			tasks: []ProposedTask{{
				ID:            "tiny-bug",
				InstructionMD: "Flip operator.",
				OraclePatches: small,
			}},
		},
		Verifier: verifier.New(&mockBackend{}),
	}
	rep, err := mRunner.Mine(context.Background(), []FeatureSlice{{ID: "s1", E2ETestName: "T1"}}, MineConfig{
		BaseWorldSpec: baseSpec,
		TestsDir:      t.TempDir(),
		OutputDir:     t.TempDir(),
		Complexity:    ComplexityPolicy{MinChangedLines: 25},
	})
	if err != nil {
		t.Fatalf("Mine: %v", err)
	}
	if rep.AdmittedCount != 0 || rep.SkippedCount != 1 || !strings.Contains(rep.Outcomes[0].SkippedReason, "complexity_too_low") {
		t.Fatalf("expected complexity_too_low rejection, got: %+v", rep)
	}
}

func commitFile(t *testing.T, dir, relPath, content, author, msg string, ts time.Time) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := runGit(ctx, dir, "add", "-A"); err != nil {
		t.Fatalf("git add: %v", err)
	}
	dateStr := ts.UTC().Format(time.RFC3339)
	if _, err := runGit(ctx, dir,
		"-c", "user.name="+author,
		"-c", "user.email="+author+"@example.com",
		"commit", "--no-gpg-sign", "--date", dateStr, "-m", msg,
	); err != nil {
		t.Fatalf("git commit: %v", err)
	}
}

func TestHistoricalMultiCLFeatureMiner_CLLadderAndCodeTestSplit(t *testing.T) {
	baseTime := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)

	repoA := initTempGitRepo(t, map[string]string{
		"gateway.go": "package gw\nfunc Init() {}\n",
	})
	repoB := initTempGitRepo(t, map[string]string{
		"ledger.go": "package billing\nfunc Init() {}\n",
	})

	// Multi-CL feature PROJ-4821 spanning 3 CLs across both repos + real test file!
	commitFile(t, repoA, "gateway.go",
		"package gw\nfunc Init() {}\nfunc ForwardIdem(k string) string {\n\tif k == \"\" { return \"\" }\n\treturn k\n}\n",
		"alice", "PROJ-4821: forward idempotency header in gateway", baseTime.Add(1*time.Hour))

	commitFile(t, repoB, "ledger.go",
		"package billing\nfunc Init() {}\nfunc Dedupe(seen map[string]int, k string, amt int) int {\n\tif prev, ok := seen[k]; ok {\n\t\treturn prev\n\t}\n\tseen[k] = amt\n\treturn amt\n}\n",
		"alice", "PROJ-4821: add ledger deduplication store", baseTime.Add(2*time.Hour))

	commitFile(t, repoB, "ledger_test.go",
		"package billing\nimport \"testing\"\nfunc TestDedupe(t *testing.T) {}\n",
		"alice", "PROJ-4821: add deduplication tests", baseTime.Add(3*time.Hour))

	ctx := context.Background()
	nodesA, err := ScanRepoCommits(ctx, "api-gateway", repoA, 50)
	if err != nil {
		t.Fatalf("ScanRepoCommits A: %v", err)
	}
	nodesB, err := ScanRepoCommits(ctx, "billing-svc", repoB, 50)
	if err != nil {
		t.Fatalf("ScanRepoCommits B: %v", err)
	}

	clusters := BuildFeatureClusters(append(nodesA, nodesB...), ClusterOptions{
		MinCommits:         2,
		RequireCrossRepo:   true,
		RequireTestChanges: true,
	})
	if len(clusters) != 1 {
		t.Fatalf("expected 1 cross-repo feature cluster, got %d: %+v", len(clusters), clusters)
	}
	cl := clusters[0]
	if len(cl.Commits) != 3 || len(cl.Repos) != 2 {
		t.Fatalf("expected 3 commits across 2 repos, got: %+v", cl)
	}

	tiers, err := MaterializeClusterTiers(ctx, cl, map[string]string{
		"api-gateway": repoA,
		"billing-svc": repoB,
	}, ComplexityPolicy{MinChangedLines: 4, MinRepos: 2})
	if err != nil {
		t.Fatalf("MaterializeClusterTiers: %v", err)
	}
	// Only Tier 3 spans both repos (Tier 1 is test-only, Tier 2 is billing-svc only).
	if len(tiers) != 1 || tiers[0].Tier != 3 {
		t.Fatalf("expected Tier 3 admitted under MinRepos=2, got: %+v", tiers)
	}
	ft := tiers[0]
	if strings.Contains(ft.CodeOraclePatches["billing-svc"], "ledger_test.go") {
		t.Fatalf("CodeOraclePatches must not contain test files:\n%s", ft.CodeOraclePatches["billing-svc"])
	}
	if !strings.Contains(ft.TestPatches["billing-svc"], "ledger_test.go") {
		t.Fatalf("expected ledger_test.go in TestPatches, got:\n%s", ft.TestPatches["billing-svc"])
	}
	if ft.Metrics.ReposTouched != 2 || ft.Metrics.ChangedLines < 8 {
		t.Fatalf("unexpected full-feature metrics: %+v", ft.Metrics)
	}

	// Verify zero-policy still skips test-only Tier 1 (empty CodeOraclePatches).
	allTiers, err := MaterializeClusterTiers(ctx, cl, map[string]string{
		"api-gateway": repoA,
		"billing-svc": repoB,
	}, ComplexityPolicy{})
	if err != nil {
		t.Fatalf("MaterializeClusterTiers zero policy: %v", err)
	}
	for _, tier := range allTiers {
		if len(tier.CodeOraclePatches) == 0 {
			t.Fatalf("expected test-only tier to be skipped even under zero ComplexityPolicy: %+v", tier)
		}
	}
}

func TestAnalyzePatches_PlusPlusInsideHunkAndSameTimestampOrdering(t *testing.T) {
	// Adding `++x` (`+++x`) and removing `--x` (`---x`) inside a hunk must be counted, not treated as headers.
	diff := map[string]string{
		"r1": "diff --git a/c.go b/c.go\n--- a/c.go\n+++ b/c.go\n@@ -1,2 +1,2 @@\n---x\n+++x\n",
	}
	m := AnalyzePatches(diff)
	if m.AddedLines != 1 || m.RemovedLines != 1 || m.FilesTouched != 1 {
		t.Fatalf("expected +++x/---x inside hunk counted as 1 add / 1 remove, got: %+v", m)
	}

	// Same-second commits in the same repo must sort parent (higher LogIndex) before child (lower LogIndex).
	ts := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	clusters := BuildFeatureClusters([]CommitNode{
		{Repo: "r1", SHA: "000child", ParentSHA: "fffparent", LogIndex: 0, Timestamp: ts, Subject: "PROJ-1: step 2", Tickets: []string{"PROJ-1"}},
		{Repo: "r1", SHA: "fffparent", ParentSHA: "root000", LogIndex: 1, Timestamp: ts, Subject: "PROJ-1: step 1", Tickets: []string{"PROJ-1"}},
	}, ClusterOptions{MinCommits: 2})
	if len(clusters) != 1 || clusters[0].Commits[0].SHA != "fffparent" || clusters[0].Commits[1].SHA != "000child" {
		t.Fatalf("expected parent ordered before child on identical timestamp, got: %+v", clusters)
	}
}
