package miner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
)

const maxProposalsFileBytes = 16 * 1024 * 1024 // 16 MiB

var (
	detWordTrueRe   = regexp.MustCompile(`\btrue\b`)
	detWordFalseRe  = regexp.MustCompile(`\bfalse\b`)
	detWordPyTrueRe = regexp.MustCompile(`\bTrue\b`)
	detWordPyFlsRe  = regexp.MustCompile(`\bFalse\b`)
)

// DeterministicProposer generates FaultEdits from traced source files with zero LLM calls and zero API keys.
type DeterministicProposer struct{}

// Propose scans req.RepoFiles for unique invertible conditional/boolean code lines and emits
// realistic single- or cross-repo FaultEdits with a leak-free engineering ticket.
func (p *DeterministicProposer) Propose(_ context.Context, req ProposalRequest) ([]ProposedTask, error) {
	maxProposed := req.MaxProposed
	if maxProposed <= 0 {
		maxProposed = 2
	}

	repos := make([]string, 0, len(req.RepoFiles))
	for r := range req.RepoFiles {
		repos = append(repos, r)
	}
	sort.Strings(repos)

	// Collect one clean candidate FaultEdit per (repo, file) in deterministic order.
	var candidates []FaultEdit
	for _, repo := range repos {
		files := make([]string, 0, len(req.RepoFiles[repo]))
		for f := range req.RepoFiles[repo] {
			files = append(files, f)
		}
		sort.Strings(files)

		for _, file := range files {
			content := req.RepoFiles[repo][file]
			if edit, ok := findFirstUniqueFaultEdit(repo, file, content); ok {
				candidates = append(candidates, edit)
			}
		}
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("no unique invertible fault sites found in traced files for slice %q", req.Slice.ID)
	}

	testLabel := strings.TrimSpace(req.Slice.E2ETestName)
	if testLabel == "" {
		testLabel = req.Slice.ID
	}

	var tasks []ProposedTask

	// If multiple repos were traced, propose a combined cross-repo fault first.
	if len(candidates) >= 2 {
		crossEdits := firstTwoDistinctRepoEdits(candidates)
		if len(crossEdits) >= 2 && len(tasks) < maxProposed {
			id := joinSlugWithSuffix(req.Slice.ID, "cross-repo-fault")
			tasks = append(tasks, ProposedTask{
				ID:            id,
				Title:         fmt.Sprintf("Fix cross-repo regression in %s", testLabel),
				InstructionMD: buildDeterministicInstruction(testLabel, crossEdits),
				FaultEdits:    crossEdits,
			})
		}
	}

	// Emit single-repo faults up to maxProposed.
	for i, ed := range candidates {
		if len(tasks) >= maxProposed {
			break
		}
		suffix := fmt.Sprintf("%s-fault-%d", ed.Repo, i+1)
		id := joinSlugWithSuffix(req.Slice.ID, suffix)
		tasks = append(tasks, ProposedTask{
			ID:            id,
			Title:         fmt.Sprintf("Fix %s regression in %s", ed.Repo, testLabel),
			InstructionMD: buildDeterministicInstruction(testLabel, []FaultEdit{ed}),
			FaultEdits:    []FaultEdit{ed},
		})
	}

	return tasks, nil
}

// joinSlugWithSuffix preserves the distinguishing suffix within the 60-char WorldID budget.
func joinSlugWithSuffix(prefix, suffix string) string {
	cleanSuffix := sanitizeSlug(suffix)
	cleanPrefix := sanitizeSlug(prefix)
	if cleanSuffix == "" {
		return cleanPrefix
	}
	if cleanPrefix == "" {
		return cleanSuffix
	}
	const maxLen = 60
	if len(cleanPrefix)+1+len(cleanSuffix) <= maxLen {
		return cleanPrefix + "-" + cleanSuffix
	}
	avail := maxLen - len(cleanSuffix) - 1
	if avail < 1 {
		return cleanSuffix[:min(maxLen, len(cleanSuffix))]
	}
	trimmedPrefix := strings.TrimRight(cleanPrefix[:avail], "-_")
	if trimmedPrefix == "" {
		return cleanSuffix
	}
	return trimmedPrefix + "-" + cleanSuffix
}

func firstTwoDistinctRepoEdits(cands []FaultEdit) []FaultEdit {
	seen := make(map[string]bool)
	var out []FaultEdit
	for _, c := range cands {
		if seen[c.Repo] {
			continue
		}
		seen[c.Repo] = true
		out = append(out, c)
		if len(out) == 2 {
			break
		}
	}
	return out
}

func findFirstUniqueFaultEdit(repo, file, content string) (FaultEdit, bool) {
	scanContent := content
	// Avoid matching a partial line right before ReadSliceContext's truncation marker.
	if strings.HasSuffix(scanContent, "\n... [truncated]") {
		trimmed := strings.TrimSuffix(scanContent, "\n... [truncated]")
		if lastNL := strings.LastIndexByte(trimmed, '\n'); lastNL >= 0 {
			scanContent = trimmed[:lastNL]
		} else {
			scanContent = ""
		}
	}

	lines := strings.Split(scanContent, "\n")
	for _, rawLine := range lines {
		line := strings.TrimSuffix(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" ||
			strings.HasPrefix(trimmed, "//") ||
			strings.HasPrefix(trimmed, "#") ||
			strings.HasPrefix(trimmed, "/*") ||
			strings.HasPrefix(trimmed, "*") ||
			strings.HasPrefix(trimmed, "import ") ||
			strings.HasPrefix(trimmed, "package ") ||
			strings.HasPrefix(trimmed, "const ") {
			continue
		}
		mutated, ok := invertCodeLine(line)
		if !ok || mutated == line {
			continue
		}
		// Ensure exact unique match in the full content so MaterializeFault applies deterministically.
		if strings.Count(content, line) != 1 {
			continue
		}
		return FaultEdit{
			Repo: repo,
			File: file,
			Old:  line,
			New:  mutated,
		}, true
	}
	return FaultEdit{}, false
}

// invertCodeLine inverts one operator or boolean literal outside of string literals and inline comments.
func invertCodeLine(line string) (string, bool) {
	masked := maskStringsAndComments(line)
	opPairs := [][2]string{
		{"===", "!=="},
		{"!==", "==="},
		{"==", "!="},
		{"!=", "=="},
		{"<=", ">"},
		{">=", "<"},
		{"&&", "||"},
		{"||", "&&"},
	}
	for _, pair := range opPairs {
		if idx := strings.Index(masked, pair[0]); idx >= 0 {
			return line[:idx] + pair[1] + line[idx+len(pair[0]):], true
		}
	}
	for _, rule := range []struct {
		re   *regexp.Regexp
		repl string
	}{
		{detWordTrueRe, "false"},
		{detWordFalseRe, "true"},
		{detWordPyTrueRe, "False"},
		{detWordPyFlsRe, "True"},
	} {
		if loc := rule.re.FindStringIndex(masked); loc != nil {
			return line[:loc[0]] + rule.repl + line[loc[1]:], true
		}
	}
	return line, false
}

// maskStringsAndComments replaces string literals and trailing inline comments with spaces
// while preserving exact byte offsets.
func maskStringsAndComments(line string) string {
	b := []byte(line)
	n := len(b)
	var quote byte
	escaped := false

	for i := 0; i < n; i++ {
		c := b[i]
		if quote != 0 {
			b[i] = ' '
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' && quote != '`' {
				escaped = true
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' || c == '`' {
			quote = c
			b[i] = ' '
			continue
		}
		if c == '#' || (c == '/' && i+1 < n && b[i+1] == '/') {
			for j := i; j < n; j++ {
				b[j] = ' '
			}
			break
		}
	}
	return string(b)
}

func buildDeterministicInstruction(testLabel string, edits []FaultEdit) string {
	repoSet := make(map[string]struct{}, len(edits))
	for _, e := range edits {
		repoSet[e.Repo] = struct{}{}
	}
	repos := make([]string, 0, len(repoSet))
	for r := range repoSet {
		repos = append(repos, r)
	}
	sort.Strings(repos)

	return fmt.Sprintf(
		"# Regression in `%s`\n\n"+
			"The end-to-end verification flow `%s` is failing after a recent regression across: %s.\n\n"+
			"## Requirements\n"+
			"- Diagnose the behavioral regression across the affected repositories.\n"+
			"- Implement a clean fix so all compilation, unit, and integration checks pass.\n"+
			"- Do not modify or bypass test assertions.\n",
		testLabel,
		testLabel,
		strings.Join(repos, ", "),
	)
}

// filterProposedTasks normalizes and filters ProposedTasks consistently across proposers.
func filterProposedTasks(tasks []ProposedTask, maxProposed int) []ProposedTask {
	limit := len(tasks)
	if maxProposed > 0 && maxProposed < limit {
		limit = maxProposed
	}
	valid := make([]ProposedTask, 0, limit)
	for _, t := range tasks {
		if len(valid) >= limit {
			break
		}
		t.ID = sanitizeSlug(t.ID)
		t.InstructionMD = strings.TrimSpace(t.InstructionMD)
		cleanPatches := make(map[string]string, len(t.OraclePatches))
		for repo, diff := range t.OraclePatches {
			if strings.TrimSpace(diff) != "" {
				cleanPatches[repo] = diff
			}
		}
		if t.ID == "" || t.InstructionMD == "" || (len(cleanPatches) == 0 && len(t.FaultEdits) == 0) {
			continue
		}
		t.OraclePatches = cleanPatches
		valid = append(valid, t)
	}
	return valid
}

// FileProposer loads pre-written ProposedTasks from a local JSON file (zero LLM, zero API key).
type FileProposer struct {
	Path string
}

// Propose reads `{"tasks": [...]}` from Path (bounded to 16 MiB) and returns up to req.MaxProposed valid tasks.
func (f *FileProposer) Propose(_ context.Context, req ProposalRequest) ([]ProposedTask, error) {
	if strings.TrimSpace(f.Path) == "" {
		return nil, fmt.Errorf("FileProposer.Path is required")
	}
	file, err := os.Open(f.Path)
	if err != nil {
		return nil, fmt.Errorf("open proposals file %s: %w", f.Path, err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("proposals path %s must be a regular file", f.Path)
	}

	data, err := io.ReadAll(io.LimitReader(file, maxProposalsFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read proposals file %s: %w", f.Path, err)
	}
	if len(data) > maxProposalsFileBytes {
		return nil, fmt.Errorf("proposals file %s exceeds max size of %d bytes", f.Path, maxProposalsFileBytes)
	}

	var env proposalEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("parse proposals JSON %s: %w", f.Path, err)
	}

	valid := filterProposedTasks(env.Tasks, req.MaxProposed)
	if len(valid) == 0 {
		return nil, fmt.Errorf("no valid tasks found in proposals file %s", f.Path)
	}
	return valid, nil
}
