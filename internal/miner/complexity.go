package miner

import (
	"bufio"
	"fmt"
	"io"
	"strings"
)

// ComplexityPolicy enforces size bounds on mined tasks so trivial 1-line bugs
// and runaway mega-diffs are rejected before entering the Admission Gate.
type ComplexityPolicy struct {
	MinChangedLines int // minimum total added + removed code lines across all repos (0 = disabled)
	MaxChangedLines int // maximum total added + removed code lines across all repos (0 = disabled)
	MinFiles        int // minimum distinct files modified across all repos (0 = disabled)
	MinRepos        int // minimum distinct repos with non-empty diffs (0 = disabled)
}

// PatchMetrics summarizes the size and scope of a task's unified diffs.
type PatchMetrics struct {
	AddedLines   int `json:"added_lines"`
	RemovedLines int `json:"removed_lines"`
	ChangedLines int `json:"changed_lines"`
	FilesTouched int `json:"files_touched"`
	ReposTouched int `json:"repos_touched"`
}

// AnalyzePatches computes deterministic size/scope metrics from unified diffs keyed by repo name.
func AnalyzePatches(patches map[string]string) PatchMetrics {
	var m PatchMetrics
	files := make(map[string]struct{})

	for repo, diff := range patches {
		if strings.TrimSpace(diff) == "" {
			continue
		}
		repoHasChange := false
		inHunk := false
		currentFile := ""

		reader := bufio.NewReader(strings.NewReader(diff))
		for {
			rawLine, err := reader.ReadString('\n')
			if err != nil && err != io.EOF {
				break
			}
			line := strings.TrimRight(rawLine, "\r\n")

			switch {
			case strings.HasPrefix(line, "diff --git "):
				inHunk = false
				currentFile = ""
			case strings.HasPrefix(line, "Binary files ") || strings.HasPrefix(line, "GIT binary patch"):
				inHunk = false
				repoHasChange = true
				if currentFile != "" {
					files[currentFile] = struct{}{}
				}
			case !inHunk && strings.HasPrefix(line, "+++ "):
				target := parseDiffHeaderPath(strings.TrimPrefix(line, "+++ "), "b/")
				if target != "" {
					currentFile = repo + ":" + target
				}
			case !inHunk && strings.HasPrefix(line, "--- "):
				if currentFile == "" {
					target := parseDiffHeaderPath(strings.TrimPrefix(line, "--- "), "a/")
					if target != "" {
						currentFile = repo + ":" + target
					}
				}
			case !inHunk && strings.HasPrefix(line, "rename to "):
				target := strings.TrimSpace(strings.TrimPrefix(line, "rename to "))
				if target != "" {
					currentFile = repo + ":" + target
					files[currentFile] = struct{}{}
					repoHasChange = true
				}
			case strings.HasPrefix(line, "@@ "):
				inHunk = true
			case inHunk && strings.HasPrefix(line, "+"):
				if strings.TrimSpace(line[1:]) != "" {
					m.AddedLines++
					repoHasChange = true
					if currentFile != "" {
						files[currentFile] = struct{}{}
					}
				}
			case inHunk && strings.HasPrefix(line, "-"):
				if strings.TrimSpace(line[1:]) != "" {
					m.RemovedLines++
					repoHasChange = true
					if currentFile != "" {
						files[currentFile] = struct{}{}
					}
				}
			}

			if err == io.EOF {
				break
			}
		}
		if repoHasChange {
			m.ReposTouched++
		}
	}

	m.ChangedLines = m.AddedLines + m.RemovedLines
	m.FilesTouched = len(files)
	return m
}

func parseDiffHeaderPath(raw, prefix string) string {
	target := strings.TrimSpace(raw)
	if tab := strings.IndexByte(target, '\t'); tab >= 0 {
		target = target[:tab]
	}
	target = strings.Trim(target, "\"")
	if target == "/dev/null" {
		return ""
	}
	target = strings.TrimPrefix(target, prefix)
	return strings.TrimSpace(target)
}

// CheckComplexity verifies patches satisfy policy, returning a clear error if outside bounds.
func CheckComplexity(patches map[string]string, policy ComplexityPolicy) (PatchMetrics, error) {
	m := AnalyzePatches(patches)
	if policy.MinChangedLines > 0 && m.ChangedLines < policy.MinChangedLines {
		return m, fmt.Errorf("changed_lines=%d < min_lines=%d", m.ChangedLines, policy.MinChangedLines)
	}
	if policy.MaxChangedLines > 0 && m.ChangedLines > policy.MaxChangedLines {
		return m, fmt.Errorf("changed_lines=%d > max_lines=%d", m.ChangedLines, policy.MaxChangedLines)
	}
	if policy.MinFiles > 0 && m.FilesTouched < policy.MinFiles {
		return m, fmt.Errorf("files_touched=%d < min_files=%d", m.FilesTouched, policy.MinFiles)
	}
	if policy.MinRepos > 0 && m.ReposTouched < policy.MinRepos {
		return m, fmt.Errorf("repos_touched=%d < min_repos=%d", m.ReposTouched, policy.MinRepos)
	}
	return m, nil
}
