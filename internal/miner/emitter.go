package miner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/pradeepppc/forge/internal/verifier"
	"github.com/pradeepppc/forge/internal/world"
)

// MineConfig configures a trace-guided + LLM-proposed mining run.
type MineConfig struct {
	BaseWorldSpec     world.WorldSpec
	TestsDir          string
	FixturesDir       string // optional fixtures/ directory referenced by services/stubs in BaseWorldSpec
	RepoDirs          map[string]string
	OutputDir         string
	MaxTasks          int
	MaxPerSlice       int
	Mode              ProposalMode
	Complexity        ComplexityPolicy
	AdmissionOpts     verifier.AdmissionOptions
	SkipAdmissionGate bool
}

// CandidateOutcome records the fate of a single proposed task or slice error.
type CandidateOutcome struct {
	TaskID        string                    `json:"task_id,omitempty"`
	SliceID       string                    `json:"slice_id"`
	Admitted      bool                      `json:"admitted"`
	WorldDir      string                    `json:"world_dir,omitempty"`
	SkippedReason string                    `json:"skipped_reason,omitempty"`
	Metrics       *PatchMetrics             `json:"metrics,omitempty"`
	Admission     *verifier.AdmissionReport `json:"admission,omitempty"`
}

// MineReport summarizes all proposed, admitted, and rejected tasks from a mining run.
type MineReport struct {
	TotalSlices     int                `json:"total_slices"`
	TotalCandidates int                `json:"total_candidates"`
	AdmittedCount   int                `json:"admitted_count"`
	SkippedCount    int                `json:"skipped_count"`
	ProposerErrors  int                `json:"proposer_errors"`
	Outcomes        []CandidateOutcome `json:"outcomes"`
}

// Miner combines trace-guided cross-repo slicing, an offline LLM proposer, and the deterministic Admission Gate.
type Miner struct {
	Proposer Proposer
	Verifier *verifier.Verifier
}

// Mine proposes tasks from traced FeatureSlices, validates each through the deterministic Admission Gate,
// and writes only admitted worlds into cfg.OutputDir.
func (m *Miner) Mine(ctx context.Context, slices []FeatureSlice, cfg MineConfig) (MineReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if m.Proposer == nil {
		return MineReport{}, fmt.Errorf("miner Proposer is nil")
	}
	if !cfg.SkipAdmissionGate && m.Verifier == nil {
		return MineReport{}, fmt.Errorf("miner Verifier is required unless SkipAdmissionGate is true")
	}
	if strings.TrimSpace(cfg.TestsDir) == "" {
		return MineReport{}, fmt.Errorf("MineConfig.TestsDir is required")
	}
	if strings.TrimSpace(cfg.OutputDir) == "" {
		return MineReport{}, fmt.Errorf("MineConfig.OutputDir is required")
	}
	if info, err := os.Stat(cfg.OutputDir); err == nil && !info.IsDir() {
		return MineReport{}, fmt.Errorf("MineConfig.OutputDir %q exists and is not a directory", cfg.OutputDir)
	}
	if err := os.MkdirAll(cfg.OutputDir, 0o755); err != nil {
		return MineReport{}, fmt.Errorf("create output dir %s: %w", cfg.OutputDir, err)
	}

	maxTasks := cfg.MaxTasks
	if maxTasks <= 0 {
		maxTasks = 10
	}
	maxPerSlice := cfg.MaxPerSlice
	if maxPerSlice <= 0 {
		maxPerSlice = 2
	}

	knownRepos := make(map[string]struct{}, len(cfg.BaseWorldSpec.Repos))
	for _, r := range cfg.BaseWorldSpec.Repos {
		knownRepos[r.Name] = struct{}{}
	}

	report := MineReport{
		TotalSlices: len(slices),
	}
	seenIDs := make(map[string]bool)

	for _, slice := range slices {
		if report.AdmittedCount >= maxTasks {
			break
		}
		if err := ctx.Err(); err != nil {
			return report, err
		}

		fileCtx, err := ReadSliceContext(slice, cfg.RepoDirs, defaultMaxBytesPerFile)
		if err != nil {
			return report, fmt.Errorf("read slice %s context: %w", slice.ID, err)
		}

		proposed, err := m.Proposer.Propose(ctx, ProposalRequest{
			Slice:       slice,
			RepoFiles:   fileCtx,
			MaxProposed: maxPerSlice,
			Mode:        cfg.Mode,
		})
		if err != nil {
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			report.ProposerErrors++
			report.Outcomes = append(report.Outcomes, CandidateOutcome{
				SliceID:       slice.ID,
				SkippedReason: fmt.Sprintf("proposer_error: %v", err),
			})
			continue
		}

		for _, cand := range proposed {
			if report.AdmittedCount >= maxTasks {
				break
			}
			if err := ctx.Err(); err != nil {
				return report, err
			}
			report.TotalCandidates++

			outcome, fatalErr := m.processCandidate(ctx, slice.ID, cand, cfg, knownRepos, seenIDs)
			if fatalErr != nil {
				return report, fatalErr
			}
			if outcome.Admitted {
				seenIDs[outcome.TaskID] = true
				report.AdmittedCount++
			} else {
				report.SkippedCount++
			}
			report.Outcomes = append(report.Outcomes, outcome)
		}
	}

	return report, nil
}

func (m *Miner) processCandidate(
	ctx context.Context,
	sliceID string,
	cand ProposedTask,
	cfg MineConfig,
	knownRepos map[string]struct{},
	seenIDs map[string]bool,
) (CandidateOutcome, error) {
	taskID := sanitizeSlug(cand.ID)
	if taskID == "" {
		return CandidateOutcome{
			SliceID:       sliceID,
			SkippedReason: "invalid_task_id",
		}, nil
	}
	if seenIDs[taskID] {
		return CandidateOutcome{
			TaskID:        taskID,
			SliceID:       sliceID,
			SkippedReason: "duplicate_task_id",
		}, nil
	}

	// Pre-check destination before running expensive admission containers.
	finalDir := filepath.Join(cfg.OutputDir, taskID)
	if _, statErr := os.Stat(finalDir); statErr == nil {
		return CandidateOutcome{
			TaskID:        taskID,
			SliceID:       sliceID,
			SkippedReason: "output_dir_already_exists",
		}, nil
	}

	for repoName := range cand.OraclePatches {
		if _, ok := knownRepos[repoName]; !ok {
			return CandidateOutcome{
				TaskID:        taskID,
				SliceID:       sliceID,
				SkippedReason: fmt.Sprintf("unknown_repo: %s", repoName),
			}, nil
		}
	}
	for _, fe := range cand.FaultEdits {
		if _, ok := knownRepos[fe.Repo]; !ok {
			return CandidateOutcome{
				TaskID:        taskID,
				SliceID:       sliceID,
				SkippedReason: fmt.Sprintf("unknown_repo: %s", fe.Repo),
			}, nil
		}
	}

	// Build candidate world in a temporary directory with guaranteed deferred cleanup.
	stageParent, err := os.MkdirTemp(cfg.OutputDir, ".forge-candidate-*")
	if err != nil {
		return CandidateOutcome{}, fmt.Errorf("create candidate temp dir: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(stageParent)
	}()

	stageDir := filepath.Join(stageParent, taskID)
	candSpec := CloneWorldSpec(cfg.BaseWorldSpec)
	candSpec.World.ID = taskID

	oraclePatches := cand.OraclePatches
	var faultPatches map[string]string
	admissionRepoDirs := cfg.RepoDirs

	if len(cand.FaultEdits) > 0 {
		mat, err := MaterializeFault(ctx, cfg.RepoDirs, cand.FaultEdits, stageParent)
		if err != nil {
			if ctx.Err() != nil {
				return CandidateOutcome{}, ctx.Err()
			}
			return CandidateOutcome{
				TaskID:        taskID,
				SliceID:       sliceID,
				SkippedReason: fmt.Sprintf("fault_materialize_error: %v", err),
			}, nil
		}
		oraclePatches = mat.OraclePatches
		faultPatches = mat.FaultPatches
		admissionRepoDirs = mat.BrokenRepoDirs
		for i := range candSpec.Repos {
			if sha, ok := mat.OriginalHeadSHAs[candSpec.Repos[i].Name]; ok && sha != "" {
				candSpec.Repos[i].BaseCommit = sha
			}
		}
	}

	// Enforce minimum complexity gate BEFORE spinning up expensive Admission Gate containers.
	metrics, compErr := CheckComplexity(oraclePatches, cfg.Complexity)
	if compErr != nil {
		return CandidateOutcome{
			TaskID:        taskID,
			SliceID:       sliceID,
			SkippedReason: fmt.Sprintf("complexity_too_low: %v", compErr),
			Metrics:       &metrics,
		}, nil
	}

	if err := EmitWorldDir(stageDir, candSpec, cand.InstructionMD, cfg.TestsDir, cfg.FixturesDir, oraclePatches); err != nil {
		return CandidateOutcome{
			TaskID:        taskID,
			SliceID:       sliceID,
			SkippedReason: fmt.Sprintf("emit_error: %v", err),
		}, nil
	}
	if len(faultPatches) > 0 {
		if err := WritePatchMap(filepath.Join(stageDir, "base_patches"), faultPatches, knownRepos); err != nil {
			return CandidateOutcome{
				TaskID:        taskID,
				SliceID:       sliceID,
				SkippedReason: fmt.Sprintf("emit_base_patches_error: %v", err),
				Metrics:       &metrics,
			}, nil
		}
	}

	loaded, err := world.LoadDir(stageDir)
	if err != nil {
		return CandidateOutcome{
			TaskID:        taskID,
			SliceID:       sliceID,
			SkippedReason: fmt.Sprintf("invalid_world: %v", err),
		}, nil
	}

	var admReport *verifier.AdmissionReport
	if !cfg.SkipAdmissionGate {
		// Use a per-candidate shallow copy of Verifier so RepoSourceDirs points to the broken base repos
		// without mutating m.Verifier across candidates or clobbering pre-configured RepoSourceDirs.
		candVerifier := *m.Verifier
		if len(admissionRepoDirs) > 0 {
			candVerifier.BaseStartOpts.RepoSourceDirs = maps.Clone(admissionRepoDirs)
		}
		if len(cand.FaultEdits) > 0 {
			candVerifier.BaseStartOpts.SkipBasePatches = true
		}

		adm, err := candVerifier.RunAdmissionGate(ctx, loaded, cfg.AdmissionOpts)
		if err != nil {
			if ctx.Err() != nil {
				return CandidateOutcome{}, ctx.Err()
			}
			return CandidateOutcome{
				TaskID:        taskID,
				SliceID:       sliceID,
				SkippedReason: fmt.Sprintf("admission_infra_error: %v", err),
				Metrics:       &metrics,
			}, nil
		}
		admReport = &adm
		if !adm.Admitted {
			return CandidateOutcome{
				TaskID:        taskID,
				SliceID:       sliceID,
				SkippedReason: "admission_failed: " + strings.Join(adm.FailureReasons, "; "),
				Metrics:       &metrics,
				Admission:     admReport,
			}, nil
		}
	}

	if err := os.Rename(stageDir, finalDir); err != nil {
		return CandidateOutcome{}, fmt.Errorf("publish world %s: %w", taskID, err)
	}

	return CandidateOutcome{
		TaskID:    taskID,
		SliceID:   sliceID,
		Admitted:  true,
		WorldDir:  finalDir,
		Metrics:   &metrics,
		Admission: admReport,
	}, nil
}

// EmitWorldDir writes a complete, validated Forge world directory (world.toml, instruction.md, tests/, solution/).
func EmitWorldDir(destDir string, spec world.WorldSpec, instructionMD, testsSrcDir, fixturesSrcDir string, oraclePatches map[string]string) error {
	spec = CloneWorldSpec(spec)
	spec.ApplyDefaults()
	if err := spec.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(instructionMD) == "" {
		return fmt.Errorf("instruction.md must not be empty")
	}

	// Enforce that every oracle patch key matches a declared repo in spec.Repos (prevents path traversal).
	knownRepos := make(map[string]struct{}, len(spec.Repos))
	for _, r := range spec.Repos {
		knownRepos[r.Name] = struct{}{}
	}
	for repo := range oraclePatches {
		if _, ok := knownRepos[repo]; !ok {
			return fmt.Errorf("oracle patch key %q is not a declared repo in world.toml", repo)
		}
	}

	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", destDir, err)
	}

	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(spec); err != nil {
		return fmt.Errorf("encode world.toml: %w", err)
	}
	if err := os.WriteFile(filepath.Join(destDir, "world.toml"), buf.Bytes(), 0o644); err != nil {
		return fmt.Errorf("write world.toml: %w", err)
	}
	if err := os.WriteFile(filepath.Join(destDir, "instruction.md"), []byte(strings.TrimSpace(instructionMD)+"\n"), 0o644); err != nil {
		return fmt.Errorf("write instruction.md: %w", err)
	}
	if err := copyDirClean(testsSrcDir, filepath.Join(destDir, "tests")); err != nil {
		return fmt.Errorf("copy tests dir: %w", err)
	}
	if strings.TrimSpace(fixturesSrcDir) != "" {
		if err := copyDirClean(fixturesSrcDir, filepath.Join(destDir, "fixtures")); err != nil {
			return fmt.Errorf("copy fixtures dir: %w", err)
		}
	}

	if err := WritePatchMap(filepath.Join(destDir, "solution"), oraclePatches, knownRepos); err != nil {
		return err
	}
	return nil
}

// WritePatchMap writes non-empty <repo>.patch files into dir after validating every key against knownRepos.
func WritePatchMap(dir string, patches map[string]string, knownRepos map[string]struct{}) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	repoNames := make([]string, 0, len(patches))
	for r := range patches {
		if _, ok := knownRepos[r]; !ok {
			return fmt.Errorf("patch key %q is not a declared repo", r)
		}
		repoNames = append(repoNames, r)
	}
	sort.Strings(repoNames)
	for _, repo := range repoNames {
		diff := patches[repo]
		if strings.TrimSpace(diff) == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, repo+".patch"), []byte(diff), 0o644); err != nil {
			return fmt.Errorf("write patch %s: %w", repo, err)
		}
	}
	return nil
}

// CloneWorldSpec returns a deep copy of a WorldSpec so callers can safely mutate Repos/Services/Deploy/Stages.
func CloneWorldSpec(in world.WorldSpec) world.WorldSpec {
	out := in
	if in.Repos != nil {
		out.Repos = make([]world.RepoSpec, len(in.Repos))
		for i, r := range in.Repos {
			r.CachePaths = append([]string(nil), r.CachePaths...)
			out.Repos[i] = r
		}
	}
	if in.Services != nil {
		out.Services = make(map[string]world.ServiceSpec, len(in.Services))
		for k, v := range in.Services {
			v.Env = maps.Clone(v.Env)
			v.Ports = append([]string(nil), v.Ports...)
			out.Services[k] = v
		}
	}
	if in.Stubs != nil {
		out.Stubs = make(map[string]world.StubSpec, len(in.Stubs))
		for k, v := range in.Stubs {
			v.Env = maps.Clone(v.Env)
			v.Ports = append([]string(nil), v.Ports...)
			out.Stubs[k] = v
		}
	}
	if in.Deploy != nil {
		d := *in.Deploy
		d.HealthcheckURLs = append([]string(nil), d.HealthcheckURLs...)
		out.Deploy = &d
	}
	if in.Verifier.Stages != nil {
		out.Verifier.Stages = append([]world.StageSpec(nil), in.Verifier.Stages...)
	}
	return out
}

func copyDirClean(src, dst string) error {
	realSrc, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	info, err := os.Stat(realSrc)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("%q is not a directory", src)
	}
	return filepath.Walk(realSrc, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(realSrc, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if fi.IsDir() {
			return os.MkdirAll(target, fi.Mode().Perm()|0o700)
		}
		// Skip symlinks and special files inside tests/fixtures to prevent host escapes or FIFO deadlocks.
		if !fi.Mode().IsRegular() {
			return nil
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fi.Mode().Perm()|0o600)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	})
}
