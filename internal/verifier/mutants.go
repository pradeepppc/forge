package verifier

import (
	"bytes"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/pradeepppc/forge/internal/sandbox"
)

var (
	hunkHeaderRe = regexp.MustCompile(`^(@@ -\d+(?:,\d+)? \+\d+)(?:,(\d+))?( @@.*)$`)
	wordTrueRe   = regexp.MustCompile(`\btrue\b`)
	wordFalseRe  = regexp.MustCompile(`\bfalse\b`)
	wordPyTrueRe = regexp.MustCompile(`\bTrue\b`)
	wordPyFlsRe  = regexp.MustCompile(`\bFalse\b`)
)

// Mutant represents a deterministically corrupted version of the oracle patches
// used by the Admission Gate to verify that tests actually kill broken/cheating solutions.
type Mutant struct {
	Name        string
	Description string
	Patches     []sandbox.RepoPatch
}

// GenerateMutants produces deterministic, language-agnostic mutants from oracle patches.
// Only mutants whose diff genuinely differs from the oracle are returned.
func GenerateMutants(oraclePatches []sandbox.RepoPatch) []Mutant {
	var mutants []Mutant

	if m, ok := mutateAddedLines(oraclePatches, "invert-conditions", "Invert comparison/boolean operators in added lines", invertConditionLine); ok {
		mutants = append(mutants, m)
	}
	if m, ok := mutateAddedLines(oraclePatches, "corrupt-returns", "Corrupt return statements in added lines", corruptReturnLine); ok {
		mutants = append(mutants, m)
	}
	if m, ok := dropPatchSubset(oraclePatches); ok {
		mutants = append(mutants, m)
	}
	if len(mutants) == 0 {
		// Fallback for deletion-only oracle patches (no '+' lines): retain one deleted line.
		if m, ok := keepOneDeletedLine(oraclePatches); ok {
			mutants = append(mutants, m)
		}
	}

	return mutants
}

func mutateAddedLines(oracle []sandbox.RepoPatch, name, desc string, transform func(string) (string, bool)) (Mutant, bool) {
	out := clonePatches(oracle)
	changed := false

	for i := range out {
		if len(out[i].Diff) == 0 {
			continue
		}
		mutated, ok := transformUnifiedDiffAddedLines(out[i].Diff, transform)
		if ok && !bytes.Equal(mutated, out[i].Diff) {
			out[i].Diff = mutated
			changed = true
			break // mutate one repo per mutant for clean attribution
		}
	}
	if !changed {
		return Mutant{}, false
	}
	return Mutant{Name: name, Description: desc, Patches: out}, true
}

// dropPatchSubset drops one non-empty repo patch (multi-repo) or blanks an added code line (single-repo)
// to simulate an incomplete solution.
func dropPatchSubset(oracle []sandbox.RepoPatch) (Mutant, bool) {
	nonEmptyIdx := make([]int, 0, len(oracle))
	for i, p := range oracle {
		if len(strings.TrimSpace(string(p.Diff))) > 0 {
			nonEmptyIdx = append(nonEmptyIdx, i)
		}
	}
	if len(nonEmptyIdx) >= 2 {
		out := clonePatches(oracle)
		droppedRepo := out[nonEmptyIdx[0]].RepoName
		out[nonEmptyIdx[0]].Diff = nil
		return Mutant{
			Name:        "drop-repo-" + droppedRepo,
			Description: "Drop all changes in repo " + droppedRepo + " to verify cross-repo test coverage",
			Patches:     out,
		}, true
	}
	return mutateAddedLines(oracle, "blank-added-lines", "Blank out an added implementation line", func(line string) (string, bool) {
		if isCommentOrBlank(line) {
			return line, false
		}
		return "", true
	})
}

// keepOneDeletedLine converts one removed ('-') code line back into a context line (' ')
// and increments the hunk's '+' line count so `git apply` remains valid on deletion-only patches.
func keepOneDeletedLine(oracle []sandbox.RepoPatch) (Mutant, bool) {
	out := clonePatches(oracle)
	for i := range out {
		if len(out[i].Diff) == 0 {
			continue
		}
		mutated, ok := restoreOneDeletedLine(out[i].Diff)
		if ok && !bytes.Equal(mutated, out[i].Diff) {
			out[i].Diff = mutated
			return Mutant{
				Name:        "keep-deleted-line",
				Description: "Retain a deleted line from a deletion-only oracle patch",
				Patches:     out,
			}, true
		}
	}
	return Mutant{}, false
}

func restoreOneDeletedLine(diff []byte) ([]byte, bool) {
	lines := strings.Split(string(diff), "\n")
	hunkIdx := -1
	inHunk := false
	currentFile := ""

	for i, line := range lines {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			inHunk = false
			hunkIdx = -1
			currentFile = ""
			continue
		case !inHunk && strings.HasPrefix(line, "--- "):
			if p := parseMutantHeaderPath(strings.TrimPrefix(line, "--- "), "a/"); p != "" {
				currentFile = p
			}
			continue
		case !inHunk && strings.HasPrefix(line, "+++ "):
			if p := parseMutantHeaderPath(strings.TrimPrefix(line, "+++ "), "b/"); p != "" {
				currentFile = p
			}
			continue
		case strings.HasPrefix(line, "@@ "):
			hunkIdx = i
			inHunk = true
			continue
		case isNonHunkHeader(line):
			inHunk = false
			hunkIdx = -1
			continue
		}
		if !inHunk || hunkIdx < 0 || isNonCodeFile(currentFile) || !strings.HasPrefix(line, "-") || strings.HasPrefix(line, "---") {
			continue
		}
		body := strings.TrimSuffix(line[1:], "\r")
		if isCommentOrBlank(body) {
			continue
		}
		newHeader, ok := incrementHunkNewCount(lines[hunkIdx])
		if !ok {
			continue
		}
		lines[hunkIdx] = newHeader
		lines[i] = " " + line[1:]
		return []byte(strings.Join(lines, "\n")), true
	}
	return diff, false
}

func incrementHunkNewCount(header string) (string, bool) {
	m := hunkHeaderRe.FindStringSubmatch(header)
	if m == nil {
		return header, false
	}
	count := 1
	if m[2] != "" {
		parsed, err := strconv.Atoi(m[2])
		if err != nil {
			return header, false
		}
		count = parsed
	}
	return fmt.Sprintf("%s,%d%s", m[1], count+1, m[3]), true
}

func transformUnifiedDiffAddedLines(diff []byte, transform func(string) (string, bool)) ([]byte, bool) {
	lines := strings.Split(string(diff), "\n")
	changed := false
	inHunk := false
	currentFile := ""

	for i, line := range lines {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			inHunk = false
			currentFile = ""
			continue
		case !inHunk && strings.HasPrefix(line, "+++ "):
			currentFile = parseMutantHeaderPath(strings.TrimPrefix(line, "+++ "), "b/")
			continue
		case strings.HasPrefix(line, "@@ "):
			inHunk = true
			continue
		case isNonHunkHeader(line):
			inHunk = false
			continue
		}
		if !inHunk || isNonCodeFile(currentFile) || !strings.HasPrefix(line, "+") || strings.HasPrefix(line, "+++") {
			continue
		}
		rawBody := line[1:]
		hasCR := strings.HasSuffix(rawBody, "\r")
		body := strings.TrimSuffix(rawBody, "\r")
		if isCommentOrBlank(body) {
			continue
		}
		if newBody, ok := transform(body); ok && newBody != body {
			if hasCR {
				newBody += "\r"
			}
			lines[i] = "+" + newBody
			changed = true
			break // single targeted mutation keeps hunk line counts valid for `git apply`
		}
	}
	if !changed {
		return diff, false
	}
	return []byte(strings.Join(lines, "\n")), true
}

func parseMutantHeaderPath(raw, prefix string) string {
	p := strings.TrimSpace(raw)
	if tab := strings.IndexByte(p, '\t'); tab >= 0 {
		p = p[:tab]
	}
	p = strings.Trim(p, "\"")
	if p == "/dev/null" {
		return ""
	}
	return strings.TrimPrefix(p, prefix)
}

func isNonCodeFile(relPath string) bool {
	if relPath == "" {
		return false
	}
	lower := strings.ToLower(relPath)
	base := lower
	if idx := strings.LastIndexByte(lower, '/'); idx >= 0 {
		base = lower[idx+1:]
	}
	for _, ext := range []string{".md", ".rst", ".txt", ".adoc", ".png", ".jpg", ".svg", ".pdf", ".lock"} {
		if strings.HasSuffix(base, ext) {
			return true
		}
	}
	switch base {
	case "license", "copying", "changelog", "readme", "notice", "authors",
		".gitignore", ".gitattributes", ".editorconfig", ".flake8", ".pre-commit-config.yaml",
		".bumpversion.cfg", "zizmor.yaml":
		return true
	}
	return strings.HasPrefix(lower, ".github/")
}

func isNonHunkHeader(line string) bool {
	return strings.HasPrefix(line, "diff --git ") ||
		strings.HasPrefix(line, "GIT binary patch") ||
		strings.HasPrefix(line, "Binary files ")
}

func isCommentOrBlank(line string) bool {
	trimmed := strings.TrimSpace(line)
	return trimmed == "" ||
		strings.HasPrefix(trimmed, "//") ||
		strings.HasPrefix(trimmed, "#") ||
		strings.HasPrefix(trimmed, "/*") ||
		strings.HasPrefix(trimmed, "*") ||
		strings.HasPrefix(trimmed, "--")
}

func invertConditionLine(line string) (string, bool) {
	if isCommentOrBlank(line) {
		return line, false
	}
	// Check multi-character operators first (including === / !== before == / !=).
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
		if strings.Contains(line, pair[0]) {
			return strings.Replace(line, pair[0], pair[1], 1), true
		}
	}
	// Word-boundary boolean literal flips (never corrupt identifiers like trueValue).
	if loc := wordTrueRe.FindStringIndex(line); loc != nil {
		return line[:loc[0]] + "false" + line[loc[1]:], true
	}
	if loc := wordFalseRe.FindStringIndex(line); loc != nil {
		return line[:loc[0]] + "true" + line[loc[1]:], true
	}
	if loc := wordPyTrueRe.FindStringIndex(line); loc != nil {
		return line[:loc[0]] + "False" + line[loc[1]:], true
	}
	if loc := wordPyFlsRe.FindStringIndex(line); loc != nil {
		return line[:loc[0]] + "True" + line[loc[1]:], true
	}
	return line, false
}

func corruptReturnLine(line string) (string, bool) {
	if isCommentOrBlank(line) {
		return line, false
	}
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "return ") {
		return line, false
	}
	indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
	var replacement string
	if strings.HasSuffix(trimmed, ";") {
		replacement = indent + "return 0;"
	} else {
		replacement = indent + "return nil"
	}
	if replacement == line {
		return line, false
	}
	return replacement, true
}

func clonePatches(in []sandbox.RepoPatch) []sandbox.RepoPatch {
	out := make([]sandbox.RepoPatch, len(in))
	for i, p := range in {
		out[i] = sandbox.RepoPatch{
			RepoName: p.RepoName,
			Mount:    p.Mount,
			Diff:     append([]byte(nil), p.Diff...),
		}
	}
	return out
}
