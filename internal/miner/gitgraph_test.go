package miner

import (
	"context"
	"fmt"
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
	if rep.AdmittedCount != 0 || rep.SkippedCount != 1 || !strings.Contains(rep.Outcomes[0].SkippedReason, "complexity_out_of_bounds") {
		t.Fatalf("expected complexity_out_of_bounds rejection, got: %+v", rep)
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

func TestTicketScoping_SpanCap_AndMaxLines(t *testing.T) {
	// Bare #25 in different repos must NOT collide across repos.
	tkA := extractTickets("watermill", "Fix bug (#25)")
	tkB := extractTickets("watermill-sql", "Add index (#25)")
	if len(tkA) != 1 || tkA[0] != "watermill#25" {
		t.Fatalf("expected repo-scoped watermill#25, got %v", tkA)
	}
	if len(tkB) != 1 || tkB[0] != "watermill-sql#25" {
		t.Fatalf("expected repo-scoped watermill-sql#25, got %v", tkB)
	}

	// Explicit cross-repo GitHub ref and JIRA key MUST remain globally shared.
	tkCross := extractTickets("watermill-nats", "Implements ThreeDotsLabs/watermill#93 and ENG-42 (not https://github.com/org/repo/blob/main/file.go#123)")
	if len(tkCross) != 2 || tkCross[0] != "ENG-42" || tkCross[1] != "threedotslabs/watermill#93" {
		t.Fatalf("expected global cross-repo tickets without URL false positive, got %v", tkCross)
	}

	// MaxClusterSpan must prevent transitive author-window chaining across weeks.
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var chain []CommitNode
	for i := 0; i < 6; i++ {
		chain = append(chain, CommitNode{
			Repo:      "r1",
			SHA:       fmt.Sprintf("sha-%d", i),
			ParentSHA: fmt.Sprintf("parent-%d", i),
			Author:    "dev@example.com",
			Timestamp: base.Add(time.Duration(i*3) * 24 * time.Hour), // 0, 3, 6, 9, 12, 15 days
			Subject:   fmt.Sprintf("commit %d", i),
		})
	}
	clusters := BuildFeatureClusters(chain, ClusterOptions{
		MinCommits:     2,
		AuthorWindow:   4 * 24 * time.Hour,
		MaxClusterSpan: 7 * 24 * time.Hour,
	})
	if len(clusters) != 2 {
		t.Fatalf("expected 2 bounded clusters, got %d", len(clusters))
	}
	for _, cl := range clusters {
		span := cl.Commits[len(cl.Commits)-1].Timestamp.Sub(cl.Commits[0].Timestamp)
		if span > 7*24*time.Hour {
			t.Fatalf("cluster %s exceeded MaxClusterSpan: %v", cl.ID, span)
		}
	}

	// Umbrella ticket spanning beyond MaxClusterSpan must still cluster later consecutive commits.
	umbrella := BuildFeatureClusters([]CommitNode{
		{Repo: "r1", SHA: "s0", ParentSHA: "p0", Timestamp: base, Subject: "EPIC-1: init", Tickets: []string{"EPIC-1"}},
		{Repo: "r1", SHA: "s1", ParentSHA: "p1", Timestamp: base.Add(20 * 24 * time.Hour), Subject: "EPIC-1: phase 2a", Tickets: []string{"EPIC-1"}},
		{Repo: "r1", SHA: "s2", ParentSHA: "p2", Timestamp: base.Add(21 * 24 * time.Hour), Subject: "EPIC-1: phase 2b", Tickets: []string{"EPIC-1"}},
	}, ClusterOptions{
		MinCommits:     2,
		MaxClusterSpan: 14 * 24 * time.Hour,
	})
	if len(umbrella) != 1 || len(umbrella[0].Commits) != 2 || umbrella[0].Commits[0].SHA != "s1" || umbrella[0].Commits[1].SHA != "s2" {
		t.Fatalf("expected phase 2a+2b clustered after span break, got: %+v", umbrella)
	}

	// MaxChangedLines must reject oversized mega-diffs.
	bigDiff := map[string]string{
		"r1": "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,1 +1,5 @@\n+a\n+b\n+c\n+d\n+e\n",
	}
	if _, err := CheckComplexity(bigDiff, ComplexityPolicy{MaxChangedLines: 3}); err == nil {
		t.Fatalf("expected MaxChangedLines=3 to reject 5-line diff")
	}
}

func TestUntouchedRepoPinnedToHistoricalTimestamp(t *testing.T) {
	ctx := context.Background()
	repoA := initTempGitRepo(t, map[string]string{"README.md": "repo-a\n"})
	repoB := initTempGitRepo(t, map[string]string{"README.md": "repo-b\n"})

	t0 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// repoB has an old commit (t0) and a much newer commit (t2).
	commitFile(t, repoB, "lib.go", "package lib\n// v1\n", "dev@example.com", "init lib", t0)
	oldB, err := runGit(ctx, repoB, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	oldB = strings.TrimSpace(oldB)
	commitFile(t, repoB, "lib.go", "package lib\n// v2 breaking\n", "dev@example.com", "breaking v2", t2)

	// repoA has a 2-CL feature at t1 (between t0 and t2).
	commitFile(t, repoA, "app.go", "package app\nfunc A() {}\n", "dev@example.com", "init app", t0)
	commitFile(t, repoA, "app.go", "package app\nfunc A() {}\nfunc B() int { return 1 }\n", "dev@example.com", "FEAT-9: part 1", t1)
	commitFile(t, repoA, "app_test.go", "package app\n// test B\n", "dev@example.com", "FEAT-9: test B", t1.Add(time.Hour))

	nodesA, err := ScanRepoCommits(ctx, "repo-a", repoA, 50)
	if err != nil {
		t.Fatal(err)
	}
	clusters := BuildFeatureClusters(nodesA, ClusterOptions{MinCommits: 2})
	if len(clusters) != 1 {
		t.Fatalf("expected 1 cluster, got %d", len(clusters))
	}
	tiers, err := MaterializeClusterTiers(ctx, clusters[0], map[string]string{
		"repo-a": repoA,
		"repo-b": repoB,
	}, ComplexityPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tiers) == 0 {
		t.Fatalf("expected at least 1 tier")
	}
	// Untouched repo-b MUST be pinned to oldB (from t0 <= t1), NOT modern HEAD (t2).
	if got := tiers[0].BaseCommits["repo-b"]; got != oldB {
		t.Fatalf("expected untouched repo-b pinned to %s (t0), got %s", oldB, got)
	}

	// Fallback when no commit predates ts: must return oldest reachable commit, not empty.
	ancient := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	oldest, err := ResolveCommitAtOrBefore(ctx, repoB, ancient)
	if err != nil || oldest == "" {
		t.Fatalf("expected oldest reachable commit fallback, got sha=%q err=%v", oldest, err)
	}
}
