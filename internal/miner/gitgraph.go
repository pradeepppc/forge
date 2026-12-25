package miner

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	jiraTicketRe       = regexp.MustCompile(`\b[A-Z]{2,10}-[0-9]{1,7}\b`)
	ghCrossRepoIssueRe = regexp.MustCompile(`(?:^|[^a-zA-Z0-9_./-])([a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+)#([0-9]{1,7})\b`)
	ghIssueRe          = regexp.MustCompile(`(?:^|[^a-zA-Z0-9_./-])#([0-9]{1,7})\b`)
	validHexSHARe      = regexp.MustCompile(`^[0-9a-f]{40,64}$`)
	commitRecSep       = "\x1e"
	commitUnitSep      = "\x1f"
)

// CommitNode represents a single non-merge commit in one repository.
type CommitNode struct {
	Repo      string    `json:"repo"`
	SHA       string    `json:"sha"`
	ParentSHA string    `json:"parent_sha"`
	LogIndex  int       `json:"log_index"` // 0 = newest in git log, increasing toward ancestors
	Author    string    `json:"author"`
	Timestamp time.Time `json:"timestamp"`
	Subject   string    `json:"subject"`
	Body      string    `json:"body,omitempty"`
	Files     []string  `json:"files"`
	Tickets   []string  `json:"tickets,omitempty"`
}

// ClusterOptions configures cross-repo historical feature clustering.
type ClusterOptions struct {
	MinCommits         int           // minimum commits per feature cluster (default 2)
	MaxCommitsPerRepo  int           // how far back to scan each repo (default 200)
	AuthorWindow       time.Duration // group same-author commits within this window (0 = tickets only)
	MaxClusterSpan     time.Duration // maximum total time span (last - first commit) for a cluster (0 = unlimited)
	RequireCrossRepo   bool          // keep only clusters touching >= 2 repos
	RequireTestChanges bool          // keep only clusters that include test file changes
}

// FeatureCluster is a topologically ordered group of CLs across 1..N repos belonging to one feature.
type FeatureCluster struct {
	ID      string       `json:"id"`
	Tickets []string     `json:"tickets,omitempty"`
	Repos   []string     `json:"repos"`
	Commits []CommitNode `json:"commits"`
}

// FeatureTier represents one CL-ladder difficulty tier materialized from a FeatureCluster.
type FeatureTier struct {
	ClusterID         string            `json:"cluster_id"`
	TaskID            string            `json:"task_id"`
	Tier              int               `json:"tier"` // 1 = easiest (final CL), higher = full multi-CL feature
	CommitCount       int               `json:"commit_count"`
	BaseTimestamp     time.Time         `json:"base_timestamp"`
	BaseCommits       map[string]string `json:"base_commits"`        // repo -> parent SHA (or nearest historical SHA for untouched repos)
	TargetCommits     map[string]string `json:"target_commits"`      // repo -> final SHA of tier
	CodeOraclePatches map[string]string `json:"code_oracle_patches"` // repo -> code-only unified diff
	TestPatches       map[string]string `json:"test_patches"`        // repo -> test-only unified diff
	Metrics           PatchMetrics      `json:"metrics"`
	InstructionMD     string            `json:"instruction_md"`
}

// ScanRepoCommits reads recent non-merge commits from a local git repository.
func ScanRepoCommits(ctx context.Context, repoName, repoDir string, maxCommits int) ([]CommitNode, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if maxCommits <= 0 {
		maxCommits = 200
	}
	// Format: <RS>SHA<US>PARENTS<US>AUTHOR_EMAIL<US>AUTHOR_UNIX_TS<US>SUBJECT<US>BODY<US>\n<files...>
	formatArg := fmt.Sprintf("--format=%s%%H%s%%P%s%%ae%s%%at%s%%s%s%%b%s",
		commitRecSep, commitUnitSep, commitUnitSep, commitUnitSep, commitUnitSep, commitUnitSep, commitUnitSep)

	out, err := runGit(ctx, repoDir, "-c", "core.quotePath=false", "log", "--no-merges", fmt.Sprintf("-n%d", maxCommits), formatArg, "--name-only")
	if err != nil {
		return nil, fmt.Errorf("scan git log for %s: %w", repoName, err)
	}

	records := strings.Split(out, commitRecSep)
	nodes := make([]CommitNode, 0, len(records))
	logIdx := 0
	for _, rec := range records {
		if strings.TrimSpace(rec) == "" {
			continue
		}
		parts := strings.Split(rec, commitUnitSep)
		if len(parts) < 7 {
			continue
		}
		sha := strings.TrimSpace(parts[0])
		parents := strings.Fields(strings.TrimSpace(parts[1]))
		if !validHexSHARe.MatchString(sha) || len(parents) == 0 || !validHexSHARe.MatchString(parents[0]) {
			logIdx++
			continue // skip root commits or malformed/injected records
		}
		author := strings.ToLower(strings.TrimSpace(parts[2]))
		unixSec, err := strconv.ParseInt(strings.TrimSpace(parts[3]), 10, 64)
		if err != nil {
			logIdx++
			continue
		}
		subject := strings.TrimSpace(parts[4])
		body := strings.TrimSpace(parts[5])

		var files []string
		for _, f := range strings.Split(parts[6], "\n") {
			clean := sanitizeRelFilePath(f)
			if clean != "" {
				files = append(files, clean)
			}
		}
		sort.Strings(files)

		tickets := extractTickets(repoName, subject+"\n"+body)
		nodes = append(nodes, CommitNode{
			Repo:      repoName,
			SHA:       sha,
			ParentSHA: parents[0],
			LogIndex:  logIdx,
			Author:    author,
			Timestamp: time.Unix(unixSec, 0).UTC(),
			Subject:   subject,
			Body:      body,
			Files:     files,
			Tickets:   tickets,
		})
		logIdx++
	}
	return nodes, nil
}

// BuildFeatureClusters groups commits across 1..N repos into multi-CL FeatureClusters
// using shared ticket/issue IDs and (optionally) same-author temporal windows.
func BuildFeatureClusters(commits []CommitNode, opts ClusterOptions) []FeatureCluster {
	if len(commits) == 0 {
		return nil
	}
	minCommits := opts.MinCommits
	if minCommits <= 0 {
		minCommits = 2
	}

	// Sort chronologically, breaking same-second ties within the same repo by reverse LogIndex
	// (higher LogIndex = older ancestor) so parent commits always precede children.
	sorted := append([]CommitNode(nil), commits...)
	sort.Slice(sorted, func(i, j int) bool {
		if !sorted[i].Timestamp.Equal(sorted[j].Timestamp) {
			return sorted[i].Timestamp.Before(sorted[j].Timestamp)
		}
		if sorted[i].Repo != sorted[j].Repo {
			return sorted[i].Repo < sorted[j].Repo
		}
		if sorted[i].LogIndex != sorted[j].LogIndex {
			return sorted[i].LogIndex > sorted[j].LogIndex
		}
		return sorted[i].SHA < sorted[j].SHA
	})

	parent := make([]int, len(sorted))
	compMin := make([]time.Time, len(sorted))
	compMax := make([]time.Time, len(sorted))
	for i := range parent {
		parent[i] = i
		compMin[i] = sorted[i].Timestamp
		compMax[i] = sorted[i].Timestamp
	}
	var find func(int) int
	find = func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra == rb {
			return
		}
		mergedMin := compMin[ra]
		if compMin[rb].Before(mergedMin) {
			mergedMin = compMin[rb]
		}
		mergedMax := compMax[ra]
		if compMax[rb].After(mergedMax) {
			mergedMax = compMax[rb]
		}
		if opts.MaxClusterSpan > 0 && mergedMax.Sub(mergedMin) > opts.MaxClusterSpan {
			return
		}
		if ra < rb {
			parent[rb] = ra
			compMin[ra] = mergedMin
			compMax[ra] = mergedMax
		} else {
			parent[ra] = rb
			compMin[rb] = mergedMin
			compMax[rb] = mergedMax
		}
	}

	// Edge 1: Shared ticket / issue ID across repos.
	// Track the most recent commit per ticket so an umbrella ticket spanning beyond
	// MaxClusterSpan can still form a fresh bounded cluster on subsequent commits.
	ticketLast := make(map[string]int)
	for i, c := range sorted {
		for _, tk := range c.Tickets {
			if prev, exists := ticketLast[tk]; exists {
				union(prev, i)
			}
			ticketLast[tk] = i
		}
	}

	// Edge 2 (optional): Same author within AuthorWindow.
	if opts.AuthorWindow > 0 {
		lastByAuthor := make(map[string]int)
		for i, c := range sorted {
			if c.Author == "" {
				continue
			}
			if prev, exists := lastByAuthor[c.Author]; exists {
				if c.Timestamp.Sub(sorted[prev].Timestamp) <= opts.AuthorWindow {
					union(prev, i)
				}
			}
			lastByAuthor[c.Author] = i
		}
	}

	groups := make(map[int][]CommitNode)
	for i, c := range sorted {
		root := find(i)
		groups[root] = append(groups[root], c)
	}

	roots := make([]int, 0, len(groups))
	for r := range groups {
		roots = append(roots, r)
	}
	sort.Ints(roots)

	seenClusterIDs := make(map[string]bool)
	var clusters []FeatureCluster
	for _, r := range roots {
		cls := groups[r]
		if len(cls) < minCommits {
			continue
		}
		repoSet := make(map[string]struct{})
		ticketSet := make(map[string]struct{})
		hasTest := false
		for _, c := range cls {
			repoSet[c.Repo] = struct{}{}
			for _, tk := range c.Tickets {
				ticketSet[tk] = struct{}{}
			}
			for _, f := range c.Files {
				if IsTestFile(f) {
					hasTest = true
				}
			}
		}
		if opts.RequireCrossRepo && len(repoSet) < 2 {
			continue
		}
		if opts.RequireTestChanges && !hasTest {
			continue
		}

		repos := sortedSet(repoSet)
		tickets := sortedSet(ticketSet)

		idBase := cls[0].Subject
		if len(tickets) > 0 {
			idBase = tickets[0] + "-" + idBase
		}
		clusterID := sanitizeSlug(idBase)
		shortSHA := cls[0].SHA[:min(8, len(cls[0].SHA))]
		if clusterID == "" {
			clusterID = sanitizeSlug("feature-" + shortSHA)
		}
		if seenClusterIDs[clusterID] {
			clusterID = joinSlugWithSuffix(clusterID, shortSHA)
		}
		seenClusterIDs[clusterID] = true

		clusters = append(clusters, FeatureCluster{
			ID:      clusterID,
			Tickets: tickets,
			Repos:   repos,
			Commits: cls,
		})
	}
	return clusters
}

// MaterializeClusterTiers generates CL-ladder difficulty tiers (Tier 1 = final CL,
// Tier 2 = second half, Tier 3 = full multi-CL feature) with separated code vs. test diffs.
// Note: Diffs are computed across baseSHA..targetSHA filtered to cluster-touched files;
// any intermediate unrelated commits touching the same files in that range are included.
func MaterializeClusterTiers(
	ctx context.Context,
	cluster FeatureCluster,
	repoDirs map[string]string,
	policy ComplexityPolicy,
) ([]FeatureTier, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	n := len(cluster.Commits)
	if n == 0 {
		return nil, fmt.Errorf("cluster %q has no commits", cluster.ID)
	}

	type tierWindow struct {
		tier  int
		start int
	}
	var windows []tierWindow
	switch {
	case n == 1:
		windows = []tierWindow{{tier: 1, start: 0}}
	case n == 2:
		windows = []tierWindow{{tier: 1, start: 1}, {tier: 2, start: 0}}
	default:
		windows = []tierWindow{
			{tier: 1, start: n - 1},
			{tier: 2, start: n / 2},
			{tier: 3, start: 0},
		}
	}

	var tiers []FeatureTier
	for _, w := range windows {
		sliceCLs := cluster.Commits[w.start:]
		ft, err := materializeWindow(ctx, cluster, w.tier, sliceCLs, repoDirs)
		if err != nil {
			return nil, err
		}
		// Never emit test-only tiers with no code oracle patch.
		if len(ft.CodeOraclePatches) == 0 {
			continue
		}
		if _, err := CheckComplexity(ft.CodeOraclePatches, policy); err != nil {
			continue
		}
		tiers = append(tiers, ft)
	}
	return tiers, nil
}

func materializeWindow(
	ctx context.Context,
	cluster FeatureCluster,
	tier int,
	cls []CommitNode,
	repoDirs map[string]string,
) (FeatureTier, error) {
	baseCommits := make(map[string]string)
	targetCommits := make(map[string]string)
	codeFiles := make(map[string]map[string]struct{})
	testFiles := make(map[string]map[string]struct{})

	for _, c := range cls {
		if _, seen := baseCommits[c.Repo]; !seen {
			baseCommits[c.Repo] = c.ParentSHA
		}
		targetCommits[c.Repo] = c.SHA
		if codeFiles[c.Repo] == nil {
			codeFiles[c.Repo] = make(map[string]struct{})
			testFiles[c.Repo] = make(map[string]struct{})
		}
		for _, f := range c.Files {
			if IsTestFile(f) {
				testFiles[c.Repo][f] = struct{}{}
			} else {
				codeFiles[c.Repo][f] = struct{}{}
			}
		}
	}

	codePatches := make(map[string]string)
	testPatches := make(map[string]string)

	repos := make([]string, 0, len(baseCommits))
	for r := range baseCommits {
		repos = append(repos, r)
	}
	sort.Strings(repos)

	for _, repo := range repos {
		dir, ok := repoDirs[repo]
		if !ok {
			return FeatureTier{}, fmt.Errorf("missing local repoDir for %q", repo)
		}
		baseSHA := baseCommits[repo]
		targetSHA := targetCommits[repo]
		if !validHexSHARe.MatchString(baseSHA) || !validHexSHARe.MatchString(targetSHA) {
			return FeatureTier{}, fmt.Errorf("invalid commit SHA for %s (%q..%q)", repo, baseSHA, targetSHA)
		}

		if len(codeFiles[repo]) > 0 {
			files := sortedSet(codeFiles[repo])
			args := append([]string{"diff", "--no-ext-diff", "--no-textconv", "--binary", baseSHA, targetSHA, "--"}, files...)
			diff, err := runGit(ctx, dir, args...)
			if err != nil {
				return FeatureTier{}, fmt.Errorf("code diff for %s (%s..%s): %w", repo, baseSHA, targetSHA, err)
			}
			if strings.TrimSpace(diff) != "" {
				codePatches[repo] = diff
			}
		}
		if len(testFiles[repo]) > 0 {
			files := sortedSet(testFiles[repo])
			args := append([]string{"diff", "--no-ext-diff", "--no-textconv", "--binary", baseSHA, targetSHA, "--"}, files...)
			diff, err := runGit(ctx, dir, args...)
			if err != nil {
				return FeatureTier{}, fmt.Errorf("test diff for %s (%s..%s): %w", repo, baseSHA, targetSHA, err)
			}
			if strings.TrimSpace(diff) != "" {
				testPatches[repo] = diff
			}
		}
	}

	metrics := AnalyzePatches(codePatches)
	taskID := joinSlugWithSuffix(cluster.ID, fmt.Sprintf("tier-%d", tier))
	baseTS := cls[0].Timestamp

	// Pin every untouched repo in repoDirs to its nearest historical commit at or before baseTS
	// so multi-repo worlds never mix historical commits from one repo with HEAD from another.
	allRepoNames := make([]string, 0, len(repoDirs))
	for r := range repoDirs {
		allRepoNames = append(allRepoNames, r)
	}
	sort.Strings(allRepoNames)
	for _, r := range allRepoNames {
		if _, touched := baseCommits[r]; touched {
			continue
		}
		sha, err := ResolveCommitAtOrBefore(ctx, repoDirs[r], baseTS)
		if err != nil {
			return FeatureTier{}, fmt.Errorf("resolve historical commit for untouched repo %q at %s: %w", r, baseTS.Format(time.RFC3339), err)
		}
		if sha != "" {
			baseCommits[r] = sha
		}
	}

	return FeatureTier{
		ClusterID:         cluster.ID,
		TaskID:            taskID,
		Tier:              tier,
		CommitCount:       len(cls),
		BaseTimestamp:     baseTS,
		BaseCommits:       baseCommits,
		TargetCommits:     targetCommits,
		CodeOraclePatches: codePatches,
		TestPatches:       testPatches,
		Metrics:           metrics,
		InstructionMD:     buildFeatureTierInstruction(cluster, tier, cls, repos),
	}, nil
}

// ResolveCommitAtOrBefore returns the newest first-parent commit SHA in repoDir with author timestamp <= ts.
// Using author timestamp (%at) keeps alignment consistent with ScanRepoCommits even across rebases.
// If no commit predates ts (e.g. shallow clone or repo created later), it returns the oldest reachable commit.
func ResolveCommitAtOrBefore(ctx context.Context, repoDir string, ts time.Time) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	out, err := runGit(ctx, repoDir, "log", "--first-parent", "--format=%H %at", "HEAD")
	if err != nil {
		return "", err
	}
	cutoff := ts.Unix()
	var bestSHA string
	var bestTS int64
	hasBest := false
	var oldestSHA string
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		sha := fields[0]
		oldestSHA = sha
		unixSec, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			continue
		}
		if unixSec <= cutoff && (!hasBest || unixSec > bestTS) {
			bestSHA = sha
			bestTS = unixSec
			hasBest = true
		}
	}
	if hasBest {
		return bestSHA, nil
	}
	return oldestSHA, nil
}

func buildFeatureTierInstruction(cluster FeatureCluster, tier int, cls []CommitNode, repos []string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# Feature Implementation: `%s` (Tier %d)\n\n", cluster.ID, tier)
	if len(cluster.Tickets) > 0 {
		fmt.Fprintf(&sb, "**Tracking IDs:** %s\n\n", strings.Join(cluster.Tickets, ", "))
	}
	fmt.Fprintf(&sb, "**Repositories in scope:** %s\n\n", strings.Join(repos, ", "))
	sb.WriteString("## Scope & Requirements\n")
	for _, c := range cls {
		fmt.Fprintf(&sb, "- [%s] %s\n", c.Repo, c.Subject)
	}
	sb.WriteString("\n## Acceptance Criteria\n")
	sb.WriteString("- All affected repositories compile cleanly and maintain cross-repo API contracts.\n")
	sb.WriteString("- All unit and end-to-end feature tests pass without modifying hidden verification assertions.\n")
	return sb.String()
}

// IsTestFile classifies whether a repository-relative path is a test file across Go, Python, Rust, JS/TS, and Java.
func IsTestFile(relPath string) bool {
	lower := strings.ToLower(strings.ReplaceAll(relPath, "\\", "/"))
	base := path.Base(lower)

	for _, seg := range strings.Split(lower, "/") {
		if seg == "tests" || seg == "__tests__" || seg == "test" || seg == "e2e" {
			return true
		}
	}
	return strings.HasSuffix(base, "_test.go") ||
		strings.HasSuffix(base, "_test.rs") ||
		strings.HasSuffix(base, "_test.py") ||
		(strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py")) ||
		strings.HasSuffix(base, ".test.ts") ||
		strings.HasSuffix(base, ".spec.ts") ||
		strings.HasSuffix(base, ".test.tsx") ||
		strings.HasSuffix(base, ".spec.tsx") ||
		strings.HasSuffix(base, ".test.js") ||
		strings.HasSuffix(base, ".spec.js") ||
		strings.HasSuffix(base, ".test.jsx") ||
		strings.HasSuffix(base, ".spec.jsx") ||
		strings.HasSuffix(base, "test.java") ||
		strings.HasSuffix(base, "tests.java")
}

func extractTickets(repoName, text string) []string {
	seen := make(map[string]struct{})
	for _, m := range jiraTicketRe.FindAllString(text, -1) {
		seen[m] = struct{}{}
	}
	// Cross-repo explicit GitHub refs (owner/repo#123) are globally unique.
	for _, sub := range ghCrossRepoIssueRe.FindAllStringSubmatch(text, -1) {
		if len(sub) >= 3 {
			seen[strings.ToLower(sub[1])+"#"+sub[2]] = struct{}{}
		}
	}
	// Bare #123 refs are repo-local on GitHub and must be scoped to repoName
	// so unrelated PRs with the same number in different repos never collide.
	lowerRepo := strings.ToLower(strings.TrimSpace(repoName))
	for _, sub := range ghIssueRe.FindAllStringSubmatch(text, -1) {
		if len(sub) >= 2 {
			if lowerRepo != "" {
				seen[lowerRepo+"#"+sub[1]] = struct{}{}
			} else {
				seen["#"+sub[1]] = struct{}{}
			}
		}
	}
	return sortedSet(seen)
}

func sortedSet(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
