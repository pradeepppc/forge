package miner

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// FaultEdit describes a single exact search-and-replace mutation applied to a healthy HEAD repo
// to introduce a realistic bug or feature ablation without asking an LLM to write raw unified diffs.
type FaultEdit struct {
	Repo string `json:"repo"`
	File string `json:"file"`
	Old  string `json:"old"`
	New  string `json:"new"`
}

// MaterializedFault holds the broken staged repo directories and the git-generated
// fault patches (HEAD -> broken) and oracle patches (broken -> HEAD).
type MaterializedFault struct {
	BrokenRepoDirs    map[string]string // repo -> staged broken repo dir (committed at BrokenCommits[repo])
	BrokenCommits     map[string]string // repo -> git SHA of broken base commit
	FaultPatches      map[string]string // repo -> unified diff: HEAD -> broken
	OraclePatches     map[string]string // repo -> unified diff: broken -> HEAD (guaranteed valid!)
	OriginalHeadSHAs  map[string]string // repo -> original HEAD SHA
}

// MaterializeFault copies headRepoDirs into stageRoot, applies exact FaultEdits,
// commits the broken state cleanly, and uses real `git diff --binary` to produce
// 100%-valid FaultPatches (HEAD -> broken) and OraclePatches (broken -> HEAD).
func MaterializeFault(
	ctx context.Context,
	headRepoDirs map[string]string,
	edits []FaultEdit,
	stageRoot string,
) (MaterializedFault, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(edits) == 0 {
		return MaterializedFault{}, fmt.Errorf("at least one FaultEdit is required")
	}

	// Group edits by repo and validate upfront.
	editsByRepo := make(map[string][]FaultEdit)
	for i, e := range edits {
		if strings.TrimSpace(e.Repo) == "" {
			return MaterializedFault{}, fmt.Errorf("fault_edits[%d].repo is required", i)
		}
		if _, ok := headRepoDirs[e.Repo]; !ok {
			return MaterializedFault{}, fmt.Errorf("fault_edits[%d] references unknown repo %q", i, e.Repo)
		}
		cleanFile := sanitizeRelFilePath(e.File)
		if cleanFile == "" || hasGitSegment(cleanFile) {
			return MaterializedFault{}, fmt.Errorf("fault_edits[%d].file %q is invalid", i, e.File)
		}
		if e.Old == "" {
			return MaterializedFault{}, fmt.Errorf("fault_edits[%d].old must not be empty", i)
		}
		if e.Old == e.New {
			return MaterializedFault{}, fmt.Errorf("fault_edits[%d].old and .new must differ", i)
		}
		e.File = cleanFile
		editsByRepo[e.Repo] = append(editsByRepo[e.Repo], e)
	}

	res := MaterializedFault{
		BrokenRepoDirs:   make(map[string]string, len(headRepoDirs)),
		BrokenCommits:    make(map[string]string, len(headRepoDirs)),
		FaultPatches:     make(map[string]string),
		OraclePatches:    make(map[string]string),
		OriginalHeadSHAs: make(map[string]string, len(headRepoDirs)),
	}

	repoNames := make([]string, 0, len(headRepoDirs))
	for name := range headRepoDirs {
		repoNames = append(repoNames, name)
	}
	sort.Strings(repoNames)

	for _, repo := range repoNames {
		srcDir := headRepoDirs[repo]
		dstDir := filepath.Join(stageRoot, "repos", repo)
		if err := copyGitRepo(srcDir, dstDir); err != nil {
			return MaterializedFault{}, fmt.Errorf("stage repo %s: %w", repo, err)
		}
		if err := sanitizeStagedGitConfig(dstDir); err != nil {
			return MaterializedFault{}, fmt.Errorf("sanitize .git/config in %s: %w", repo, err)
		}
		res.BrokenRepoDirs[repo] = dstDir

		origSHA, err := runGit(ctx, dstDir, "rev-parse", "HEAD")
		if err != nil {
			return MaterializedFault{}, fmt.Errorf("repo %s is not a valid git repository with HEAD: %w", repo, err)
		}
		origSHA = strings.TrimSpace(origSHA)
		res.OriginalHeadSHAs[repo] = origSHA

		// Reset staged copy to a clean checkout of HEAD (restores tracked symlinks & drops uncommitted junk).
		if _, err := runGit(ctx, dstDir, "reset", "--hard", "HEAD"); err != nil {
			return MaterializedFault{}, fmt.Errorf("git reset in %s: %w", repo, err)
		}
		if _, err := runGit(ctx, dstDir, "clean", "-fdx"); err != nil {
			return MaterializedFault{}, fmt.Errorf("git clean in %s: %w", repo, err)
		}

		repoEdits := editsByRepo[repo]
		if len(repoEdits) == 0 {
			res.BrokenCommits[repo] = origSHA
			continue
		}

		realDst, err := filepath.EvalSymlinks(dstDir)
		if err != nil {
			return MaterializedFault{}, fmt.Errorf("resolve staged repo %s: %w", repo, err)
		}

		// Apply each exact search-and-replace edit safely inside realDst.
		for _, ed := range repoEdits {
			target := filepath.Join(realDst, filepath.FromSlash(ed.File))
			realTarget, err := filepath.EvalSymlinks(target)
			if err != nil {
				return MaterializedFault{}, fmt.Errorf("repo %s file %s does not exist: %w", repo, ed.File, err)
			}
			rel, err := filepath.Rel(realDst, realTarget)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return MaterializedFault{}, fmt.Errorf("repo %s file %s escapes repo root", repo, ed.File)
			}
			st, err := os.Stat(realTarget)
			if err != nil || !st.Mode().IsRegular() {
				return MaterializedFault{}, fmt.Errorf("repo %s file %s is not a regular file", repo, ed.File)
			}
			raw, err := os.ReadFile(realTarget)
			if err != nil {
				return MaterializedFault{}, fmt.Errorf("read %s/%s: %w", repo, ed.File, err)
			}
			content := string(raw)
			count := strings.Count(content, ed.Old)
			if count == 0 {
				return MaterializedFault{}, fmt.Errorf("fault_edit target snippet not found in %s/%s", repo, ed.File)
			}
			if count > 1 {
				return MaterializedFault{}, fmt.Errorf("fault_edit target snippet matched %d times in %s/%s (must be unique)", count, repo, ed.File)
			}
			updated := strings.Replace(content, ed.Old, ed.New, 1)
			if err := os.WriteFile(realTarget, []byte(updated), st.Mode().Perm()); err != nil {
				return MaterializedFault{}, fmt.Errorf("write %s/%s: %w", repo, ed.File, err)
			}
		}

		// Stage & commit broken state so `git diff` generates exact, 100%-valid patches in both directions.
		if _, err := runGit(ctx, dstDir, "add", "-A"); err != nil {
			return MaterializedFault{}, fmt.Errorf("git add in %s: %w", repo, err)
		}
		faultDiff, err := runGit(ctx, dstDir, "diff", "--no-ext-diff", "--no-textconv", "--binary", "--cached", origSHA)
		if err != nil {
			return MaterializedFault{}, fmt.Errorf("git diff fault in %s: %w", repo, err)
		}
		if strings.TrimSpace(faultDiff) == "" {
			return MaterializedFault{}, fmt.Errorf("fault edits produced empty diff in repo %s", repo)
		}
		if _, err := runGit(ctx, dstDir,
			"-c", "user.name=forge-miner",
			"-c", "user.email=forge-miner@local",
			"commit", "--no-verify", "--no-gpg-sign", "-m", "forge: inject fault base",
		); err != nil {
			return MaterializedFault{}, fmt.Errorf("git commit broken base in %s: %w", repo, err)
		}

		brokenSHA, err := runGit(ctx, dstDir, "rev-parse", "HEAD")
		if err != nil {
			return MaterializedFault{}, fmt.Errorf("rev-parse broken HEAD in %s: %w", repo, err)
		}
		brokenSHA = strings.TrimSpace(brokenSHA)
		if _, err := runGit(ctx, dstDir, "update-ref", "refs/forge/base", brokenSHA); err != nil {
			return MaterializedFault{}, fmt.Errorf("update-ref refs/forge/base in %s: %w", repo, err)
		}

		oracleDiff, err := runGit(ctx, dstDir, "diff", "--no-ext-diff", "--no-textconv", "--binary", brokenSHA, origSHA)
		if err != nil {
			return MaterializedFault{}, fmt.Errorf("git diff oracle in %s: %w", repo, err)
		}

		res.BrokenCommits[repo] = brokenSHA
		res.FaultPatches[repo] = faultDiff
		res.OraclePatches[repo] = oracleDiff
	}

	return res, nil
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	fullArgs := append([]string{
		"-c", "safe.directory=*",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "core.symlinks=false",
		"-c", "core.attributesFile=/dev/null",
		"-c", "protocol.file.allow=never",
		"-c", "core.pager=cat",
	}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ATTR_NOSYSTEM=1",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// sanitizeStagedGitConfig replaces <repoDir>/.git/config with a minimal safe config
// so untrusted filter.<name>.clean/smudge/process entries cannot execute on the host.
func sanitizeStagedGitConfig(repoDir string) error {
	gitDir := filepath.Join(repoDir, ".git")
	info, err := os.Lstat(gitDir)
	if err != nil {
		return nil // non-git dir
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf(".git must be a real directory (symlinks/worktrees unsupported)")
	}
	cfgPath := filepath.Join(gitDir, "config")
	const minimalConfig = "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n\tsymlinks = false\n"
	return os.WriteFile(cfgPath, []byte(minimalConfig), 0o600)
}

func copyGitRepo(src, dst string) error {
	return copyDirClean(src, dst)
}

func hasGitSegment(relPath string) bool {
	for _, seg := range strings.Split(strings.ReplaceAll(relPath, "\\", "/"), "/") {
		if strings.EqualFold(seg, ".git") ||
			strings.EqualFold(seg, ".gitattributes") ||
			strings.EqualFold(seg, ".gitmodules") ||
			strings.EqualFold(seg, ".gitconfig") {
			return true
		}
	}
	return false
}
