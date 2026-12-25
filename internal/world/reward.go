package world

import (
	"context"
	"fmt"
	"math"
	"time"
)

// StageRunner executes a single verification stage with context cancellation/timeout.
type StageRunner func(ctx context.Context, stage StageSpec) (exitCode int, stdout, stderr []byte, err error)

// StageOutcome records the deterministic execution and score breakdown for one verifier stage.
type StageOutcome struct {
	Name              string     `json:"name"`
	Parser            ParserType `json:"parser"`
	Weight            float64    `json:"weight"`
	RawScore          float64    `json:"raw_score"`
	WeightedScore     float64    `json:"weighted_score"`
	Passed            int        `json:"passed"`
	Failed            int        `json:"failed"`
	Skipped           int        `json:"skipped"`
	Total             int        `json:"total"`
	ExitCode          int        `json:"exit_code"`
	DurationMs        int64      `json:"duration_ms"`
	SkippedByFailFast bool       `json:"skipped_by_fail_fast,omitempty"`
	Details           string     `json:"details,omitempty"`
	Error             string     `json:"error,omitempty"`
}

// RewardReport is the full deterministic reward breakdown produced by evaluating a world's verifier DAG.
type RewardReport struct {
	TotalScore float64        `json:"total_score"`
	AllPassed  bool           `json:"all_passed"`
	Stages     []StageOutcome `json:"stages"`
}

// EvaluateDAG runs each verifier stage in order, computing dense weighted rewards and honoring fail_fast and ctx.
func EvaluateDAG(ctx context.Context, stages []StageSpec, runner StageRunner) RewardReport {
	if ctx == nil {
		ctx = context.Background()
	}

	report := RewardReport{
		AllPassed: len(stages) > 0,
		Stages:    make([]StageOutcome, 0, len(stages)),
	}

	if len(stages) > 0 && runner == nil {
		report.AllPassed = false
		for _, st := range stages {
			report.Stages = append(report.Stages, StageOutcome{
				Name:   st.Name,
				Parser: st.Parser,
				Weight: st.Weight,
				Error:  "runner is nil",
			})
		}
		return report
	}

	shortCircuited := false
	total := 0.0

	for _, st := range stages {
		if shortCircuited {
			report.AllPassed = false
			report.Stages = append(report.Stages, StageOutcome{
				Name:              st.Name,
				Parser:            st.Parser,
				Weight:            st.Weight,
				SkippedByFailFast: true,
			})
			continue
		}

		if err := ctx.Err(); err != nil {
			report.AllPassed = false
			report.Stages = append(report.Stages, StageOutcome{
				Name:   st.Name,
				Parser: st.Parser,
				Weight: st.Weight,
				Error:  fmt.Sprintf("context cancelled: %v", err),
			})
			shortCircuited = true
			continue
		}

		stageCtx := ctx
		var cancel context.CancelFunc
		if st.TimeoutSec > 0 {
			stageCtx, cancel = context.WithTimeout(ctx, time.Duration(st.TimeoutSec)*time.Second)
		}

		start := time.Now()
		exitCode, stdout, stderr, runErr := runner(stageCtx, st)
		durationMs := time.Since(start).Milliseconds()
		if cancel != nil {
			cancel()
		}

		outcome := StageOutcome{
			Name:       st.Name,
			Parser:     st.Parser,
			Weight:     st.Weight,
			ExitCode:   exitCode,
			DurationMs: durationMs,
		}

		if runErr != nil {
			outcome.Error = fmt.Sprintf("runner error: %v", runErr)
			report.AllPassed = false
			report.Stages = append(report.Stages, outcome)
			if st.FailFast {
				shortCircuited = true
			}
			continue
		}

		parsed, parseErr := ParseStageOutput(st.Parser, exitCode, stdout, stderr)
		if parseErr != nil {
			outcome.Error = fmt.Sprintf("parse error: %v", parseErr)
			report.AllPassed = false
			report.Stages = append(report.Stages, outcome)
			if st.FailFast {
				shortCircuited = true
			}
			continue
		}

		outcome.Passed = parsed.Passed
		outcome.Failed = parsed.Failed
		outcome.Skipped = parsed.Skipped
		outcome.Total = parsed.Total
		outcome.Details = parsed.Details

		// Guard against reward leaks: if the test runner exited non-zero despite 0 recorded
		// test failures (e.g. crash in teardown, compile error in another package, OOM/timeout),
		// never award full credit.
		if st.Parser != ParserBinary && exitCode != 0 && parsed.Failed == 0 {
			outcome.Error = fmt.Sprintf("non-zero exit code %d with 0 recorded test failures", exitCode)
			outcome.RawScore = 0
			outcome.WeightedScore = 0
			report.AllPassed = false
			report.Stages = append(report.Stages, outcome)
			if st.FailFast {
				shortCircuited = true
			}
			continue
		}

		outcome.RawScore = clamp01(parsed.Score)
		outcome.WeightedScore = outcome.RawScore * st.Weight

		total += outcome.WeightedScore
		if outcome.RawScore < 1.0-1e-9 || (st.Parser == ParserBinary && exitCode != 0) {
			report.AllPassed = false
			if st.FailFast {
				shortCircuited = true
			}
		}

		report.Stages = append(report.Stages, outcome)
	}

	if math.Abs(total-1.0) < 1e-9 {
		total = 1.0
	}
	report.TotalScore = clamp01(total)
	return report
}
