package verifier

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/pradeepppc/forge/internal/sandbox"
	"github.com/pradeepppc/forge/internal/world"
)

// AdmissionOptions configures the 4-stage deterministic Admission Gate.
type AdmissionOptions struct {
	// DeterminismRuns is how many consecutive oracle runs must pass identically.
	// 0 defaults to 2; values < 2 (other than 0) are rejected.
	DeterminismRuns int

	// MaxNoopScore is the maximum allowed TotalScore for an untouched base workspace.
	// Defaults to 0.999999 (must not pass all stages; callers can tighten to 0.0 for strict binary worlds).
	MaxNoopScore *float64

	// MaxMutants caps how many generated mutants are evaluated (default 3).
	MaxMutants int

	// SkipMutationGate disables Control 4 (not recommended for production RL datasets).
	SkipMutationGate bool
}

// MutantOutcome records whether a generated mutant was killed by the verifier.
type MutantOutcome struct {
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Killed      bool    `json:"killed"`
	Score       float64 `json:"score"`
	AllPassed   bool    `json:"all_passed"`
	PatchError  string  `json:"patch_error,omitempty"`
	DeployError string  `json:"deploy_error,omitempty"`
}

// AdmissionReport summarizes all 4 Admission Gate controls for a world.
type AdmissionReport struct {
	WorldID        string          `json:"world_id"`
	Admitted       bool            `json:"admitted"`
	NoopResult     VerifyResult    `json:"noop_result"`
	OracleRuns     []VerifyResult  `json:"oracle_runs"`
	DeterminismOK  bool            `json:"determinism_ok"`
	MutantResults  []MutantOutcome `json:"mutant_results,omitempty"`
	FailureReasons []string        `json:"failure_reasons,omitempty"`
}

// LoadOraclePatches reads solution/<repo.Name>.patch for each declared repo, ensuring no symlink escapes.
func LoadOraclePatches(w *world.LoadedWorld) ([]sandbox.RepoPatch, error) {
	if w == nil {
		return nil, fmt.Errorf("world is nil")
	}
	if !w.HasSolution || strings.TrimSpace(w.SolutionDir) == "" {
		return nil, fmt.Errorf("world %q has no solution/ directory", w.Spec.World.ID)
	}
	return loadPatchDir(w, w.SolutionDir, "solution", true)
}

// LoadTestPatches reads optional test_patches/<repo.Name>.patch files for clean-room verification.
// These patches are never exposed to the agent during rollout and are applied only in the verifier sandbox.
func LoadTestPatches(w *world.LoadedWorld) ([]sandbox.RepoPatch, error) {
	if w == nil {
		return nil, fmt.Errorf("world is nil")
	}
	if !w.HasTestPatches || strings.TrimSpace(w.TestPatchesDir) == "" {
		return nil, nil
	}
	return loadPatchDir(w, w.TestPatchesDir, "test_patches", false)
}

func loadPatchDir(w *world.LoadedWorld, patchDir, label string, requireNonEmpty bool) ([]sandbox.RepoPatch, error) {
	realWorldDir, err := filepath.EvalSymlinks(w.Dir)
	if err != nil {
		return nil, fmt.Errorf("resolve world dir: %w", err)
	}
	realPatchDir, err := filepath.EvalSymlinks(patchDir)
	if err != nil {
		return nil, fmt.Errorf("resolve %s dir: %w", label, err)
	}
	if !isContainedIn(realWorldDir, realPatchDir) {
		return nil, fmt.Errorf("%s dir %s escapes world directory", label, patchDir)
	}

	patches := make([]sandbox.RepoPatch, 0, len(w.Spec.Repos))
	nonEmpty := 0
	for _, repo := range w.Spec.Repos {
		patchPath := filepath.Join(patchDir, repo.Name+".patch")
		linfo, lerr := os.Lstat(patchPath)
		if os.IsNotExist(lerr) {
			patches = append(patches, sandbox.RepoPatch{
				RepoName: repo.Name,
				Mount:    repo.Mount,
			})
			continue
		}
		if lerr != nil {
			return nil, fmt.Errorf("stat %s patch %s: %w", label, patchPath, lerr)
		}
		if linfo.IsDir() {
			return nil, fmt.Errorf("%s patch %s is a directory", label, patchPath)
		}
		// Reject dangling symlinks or symlinks escaping the world directory.
		realPatch, err := filepath.EvalSymlinks(patchPath)
		if err != nil {
			return nil, fmt.Errorf("resolve %s patch %s: %w", label, patchPath, err)
		}
		if !isContainedIn(realWorldDir, realPatch) {
			return nil, fmt.Errorf("%s patch %s escapes world directory", label, patchPath)
		}
		info, err := os.Stat(realPatch)
		if err != nil {
			return nil, fmt.Errorf("stat resolved %s patch %s: %w", label, patchPath, err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("%s patch %s resolves to a directory", label, patchPath)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s patch %s is not a regular file", label, patchPath)
		}

		data, err := os.ReadFile(realPatch)
		if err != nil {
			return nil, fmt.Errorf("read %s patch %s: %w", label, patchPath, err)
		}
		if len(strings.TrimSpace(string(data))) > 0 {
			nonEmpty++
		}
		patches = append(patches, sandbox.RepoPatch{
			RepoName: repo.Name,
			Mount:    repo.Mount,
			Diff:     data,
		})
	}
	if requireNonEmpty && nonEmpty == 0 {
		return nil, fmt.Errorf("world %q %s/ contains no non-empty <repo>.patch files", w.Spec.World.ID, label)
	}
	return patches, nil
}

func isContainedIn(rootRealDir, realTarget string) bool {
	rel, err := filepath.Rel(rootRealDir, realTarget)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// RunAdmissionGate executes all 4 deterministic admission controls:
//  1. No-op control: untouched base workspace must fail (AllPassed == false and score <= maxNoopScore)
//  2. Oracle control: applying solution/*.patch must score 1.0 with AllPassed == true
//  3. Determinism control: consecutive oracle runs (>= 2) must produce identical outcomes
//  4. Mutation gate: generated broken mutants must apply cleanly and be killed (score < 1.0 or !AllPassed)
func (v *Verifier) RunAdmissionGate(ctx context.Context, w *world.LoadedWorld, opts AdmissionOptions) (AdmissionReport, error) {
	if w == nil {
		return AdmissionReport{}, fmt.Errorf("world is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	detRuns := opts.DeterminismRuns
	if detRuns == 0 {
		detRuns = 2
	}
	if detRuns < 2 {
		return AdmissionReport{}, fmt.Errorf("DeterminismRuns must be >= 2 (got %d)", detRuns)
	}
	maxMutants := opts.MaxMutants
	if maxMutants <= 0 {
		maxMutants = 3
	}
	maxNoopScore := 1.0 - 1e-6
	if opts.MaxNoopScore != nil {
		if math.IsNaN(*opts.MaxNoopScore) || math.IsInf(*opts.MaxNoopScore, 0) || *opts.MaxNoopScore < 0 || *opts.MaxNoopScore >= 1.0 {
			return AdmissionReport{}, fmt.Errorf("MaxNoopScore must be finite in [0, 1) (got %v)", *opts.MaxNoopScore)
		}
		maxNoopScore = *opts.MaxNoopScore
	}

	oraclePatches, err := LoadOraclePatches(w)
	if err != nil {
		return AdmissionReport{}, err
	}

	report := AdmissionReport{
		WorldID: w.Spec.World.ID,
	}

	// Control 1: No-op (untouched base workspace).
	noopRes, err := v.VerifyPatches(ctx, w, nil)
	if err != nil {
		return report, fmt.Errorf("no-op control infra error: %w", err)
	}
	report.NoopResult = noopRes
	if noopRes.PatchError != "" {
		report.FailureReasons = append(report.FailureReasons,
			fmt.Sprintf("no-op control failed: %s", noopRes.PatchError))
	} else if noopRes.Reward.AllPassed || noopRes.Reward.TotalScore > maxNoopScore {
		report.FailureReasons = append(report.FailureReasons,
			fmt.Sprintf("no-op control failed: untouched workspace scored %.4f (all_passed=%v, max_allowed=%.4f)",
				noopRes.Reward.TotalScore, noopRes.Reward.AllPassed, maxNoopScore))
	}

	// Control 2 & 3: Oracle runs + Determinism check.
	report.OracleRuns = make([]VerifyResult, 0, detRuns)
	for i := 0; i < detRuns; i++ {
		res, err := v.VerifyPatches(ctx, w, oraclePatches)
		if err != nil {
			return report, fmt.Errorf("oracle control run %d infra error: %w", i+1, err)
		}
		report.OracleRuns = append(report.OracleRuns, res)
		if !res.DeployOK || !res.Reward.AllPassed || math.Abs(res.Reward.TotalScore-1.0) > 1e-6 {
			report.FailureReasons = append(report.FailureReasons,
				fmt.Sprintf("oracle run %d failed: score=%.4f all_passed=%v deploy_ok=%v patch_err=%q deploy_err=%q",
					i+1, res.Reward.TotalScore, res.Reward.AllPassed, res.DeployOK, res.PatchError, res.DeployError))
		}
	}

	report.DeterminismOK = true
	base := report.OracleRuns[0]
	for i := 1; i < len(report.OracleRuns); i++ {
		if diffMsg := compareVerifyDeterminism(base, report.OracleRuns[i]); diffMsg != "" {
			report.DeterminismOK = false
			report.FailureReasons = append(report.FailureReasons,
				fmt.Sprintf("determinism check failed between oracle run 1 and run %d: %s", i+1, diffMsg))
		}
	}

	// Control 4: Mutation Gate.
	if !opts.SkipMutationGate {
		mutants := GenerateMutants(oraclePatches)
		if len(mutants) > maxMutants {
			mutants = mutants[:maxMutants]
		}
		if len(mutants) == 0 {
			report.FailureReasons = append(report.FailureReasons, "mutation gate could not generate any mutants from oracle patches")
		}
		for _, m := range mutants {
			mRes, err := v.VerifyPatches(ctx, w, m.Patches)
			if err != nil {
				return report, fmt.Errorf("mutation gate %q infra error: %w", m.Name, err)
			}
			// A mutant that failed to apply was never tested by the verifier; never count it as killed.
			if mRes.PatchError != "" {
				report.MutantResults = append(report.MutantResults, MutantOutcome{
					Name:        m.Name,
					Description: m.Description,
					Killed:      false,
					Score:       mRes.Reward.TotalScore,
					AllPassed:   false,
					PatchError:  mRes.PatchError,
				})
				report.FailureReasons = append(report.FailureReasons,
					fmt.Sprintf("mutation gate failed: mutant %q failed to apply (%s)", m.Name, mRes.PatchError))
				continue
			}

			killed := !mRes.DeployOK || !mRes.Reward.AllPassed || mRes.Reward.TotalScore < 1.0-1e-6
			report.MutantResults = append(report.MutantResults, MutantOutcome{
				Name:        m.Name,
				Description: m.Description,
				Killed:      killed,
				Score:       mRes.Reward.TotalScore,
				AllPassed:   mRes.Reward.AllPassed,
				DeployError: mRes.DeployError,
			})
			if !killed {
				report.FailureReasons = append(report.FailureReasons,
					fmt.Sprintf("mutation gate failed: mutant %q survived with score %.4f (weak/hackable verifier)",
						m.Name, mRes.Reward.TotalScore))
			}
		}
	}

	report.Admitted = len(report.FailureReasons) == 0
	return report, nil
}

func compareVerifyDeterminism(a, b VerifyResult) string {
	if a.DeployOK != b.DeployOK {
		return fmt.Sprintf("deploy_ok mismatch (%v vs %v)", a.DeployOK, b.DeployOK)
	}
	if (a.PatchError != "") != (b.PatchError != "") {
		return fmt.Sprintf("patch_error mismatch (%q vs %q)", a.PatchError, b.PatchError)
	}
	if math.Abs(a.Reward.TotalScore-b.Reward.TotalScore) > 1e-6 || a.Reward.AllPassed != b.Reward.AllPassed {
		return fmt.Sprintf("total_score/all_passed mismatch (%.6f/%v vs %.6f/%v)",
			a.Reward.TotalScore, a.Reward.AllPassed, b.Reward.TotalScore, b.Reward.AllPassed)
	}
	if len(a.Reward.Stages) != len(b.Reward.Stages) {
		return fmt.Sprintf("stage count mismatch (%d vs %d)", len(a.Reward.Stages), len(b.Reward.Stages))
	}
	for i := range a.Reward.Stages {
		sa, sb := a.Reward.Stages[i], b.Reward.Stages[i]
		if sa.Name != sb.Name ||
			math.Abs(sa.RawScore-sb.RawScore) > 1e-6 ||
			sa.Passed != sb.Passed ||
			sa.Failed != sb.Failed ||
			sa.Skipped != sb.Skipped ||
			sa.Total != sb.Total ||
			sa.ExitCode != sb.ExitCode ||
			sa.SkippedByFailFast != sb.SkippedByFailFast ||
			(sa.Error != "") != (sb.Error != "") {
			return fmt.Sprintf("stage %q nondeterministic (pass/fail/score %d/%d/%.4f vs %d/%d/%.4f)",
				sa.Name, sa.Passed, sa.Failed, sa.RawScore, sb.Passed, sb.Failed, sb.RawScore)
		}
	}
	return ""
}
