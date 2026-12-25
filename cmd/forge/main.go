package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/pradeepppc/forge/internal/sandbox"
	"github.com/pradeepppc/forge/internal/verifier"
	"github.com/pradeepppc/forge/internal/world"
)

const version = "0.1.0-dev"

var errAdmissionRejected = errors.New("world rejected by admission gate")

type repoMapFlag map[string]string

func (r repoMapFlag) String() string { return "" }

func (r repoMapFlag) Set(val string) error {
	parts := strings.SplitN(val, "=", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return fmt.Errorf("expected --repo name=/path/to/repo, got %q", val)
	}
	r[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
	return nil
}

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch os.Args[1] {
	case "version", "-v", "--version":
		fmt.Printf("forge %s\n", version)
	case "validate":
		if len(os.Args) != 3 {
			fmt.Fprintln(os.Stderr, "usage: forge validate <world-dir>")
			os.Exit(1)
		}
		if err := runValidate(os.Args[2]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	case "verify":
		if err := runVerify(ctx, os.Args[2:]); err != nil {
			if !errors.Is(err, errAdmissionRejected) {
				fmt.Fprintf(os.Stderr, "error: %v\n", err)
			}
			os.Exit(1)
		}
	case "help", "-h", "--help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", os.Args[1])
		printUsage()
		os.Exit(1)
	}
}

func runValidate(dir string) error {
	loaded, err := world.LoadDir(dir)
	if err != nil {
		return err
	}
	spec := loaded.Spec
	fmt.Printf("OK: %s (v%d, verification_tier=%s, repos=%d, services=%d, stubs=%d, stages=%d)\n",
		spec.World.ID,
		spec.World.Version,
		spec.World.VerificationTier,
		len(spec.Repos),
		len(spec.Services),
		len(spec.Stubs),
		len(spec.Verifier.Stages),
	)
	return nil
}

func runVerify(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	image := fs.String("image", "ubuntu:24.04", "workspace container image")
	user := fs.String("user", "", "workspace container user/uid (e.g. 1000:1000)")
	detRuns := fs.Int("determinism-runs", 2, "number of consecutive oracle runs (>= 2)")
	maxNoop := fs.Float64("max-noop-score", -1, "maximum allowed no-op score in [0, 1); default < 1.0")
	maxMutants := fs.Int("max-mutants", 3, "maximum generated mutants to evaluate")
	skipMut := fs.Bool("skip-mutations", false, "skip mutation gate (not recommended)")
	jsonOut := fs.Bool("json", false, "output JSON admission report")
	repos := repoMapFlag{}
	fs.Var(repos, "repo", "map local repo directory: --repo name=/path (repeatable)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: forge verify [flags] <world-dir>")
	}

	loaded, err := world.LoadDir(fs.Arg(0))
	if err != nil {
		return err
	}

	v := verifier.New(sandbox.NewDockerBackend())
	v.BaseStartOpts = sandbox.StartOptions{
		Image:          *image,
		User:           *user,
		RepoSourceDirs: repos,
	}

	opts := verifier.AdmissionOptions{
		DeterminismRuns:  *detRuns,
		MaxMutants:       *maxMutants,
		SkipMutationGate: *skipMut,
	}
	if *maxNoop >= 0 {
		val := *maxNoop
		opts.MaxNoopScore = &val
	}

	report, err := v.RunAdmissionGate(ctx, loaded, opts)
	if err != nil {
		return err
	}

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return fmt.Errorf("encode json report: %w", err)
		}
	} else {
		status := "ADMITTED"
		if !report.Admitted {
			status = "REJECTED"
		}
		fmt.Printf("%s: %s (noop=%.2f, oracle_runs=%d, determinism=%v, mutants=%d)\n",
			status, report.WorldID, report.NoopResult.Reward.TotalScore,
			len(report.OracleRuns), report.DeterminismOK, len(report.MutantResults))
		if report.NoopResult.DeployError != "" {
			fmt.Printf("  note: no-op deploy error: %s\n", report.NoopResult.DeployError)
		}
		for _, reason := range report.FailureReasons {
			fmt.Printf("  - %s\n", reason)
		}
	}

	if !report.Admitted {
		return errAdmissionRejected
	}
	return nil
}

func printUsage() {
	fmt.Println(`forge - Deterministic, multi-repo RL environment runtime & verifier

Usage:
  forge validate <world-dir>        Validate a world directory (world.toml, instruction.md, tests/)
  forge verify [flags] <world-dir>  Run the 4-stage Admission Gate (no-op, oracle, determinism, mutants)
  forge version                     Print forge version
  forge help                        Show this help message`)
}
