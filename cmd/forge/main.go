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

	"github.com/pradeepppc/forge/internal/curriculum"
	"github.com/pradeepppc/forge/internal/exporter"
	"github.com/pradeepppc/forge/internal/miner"
	"github.com/pradeepppc/forge/internal/sandbox"
	"github.com/pradeepppc/forge/internal/server"
	"github.com/pradeepppc/forge/internal/verifier"
	"github.com/pradeepppc/forge/internal/world"
)

const version = "0.1.0-dev"

var errAdmissionRejected = errors.New("world rejected by admission gate")

type kvMapFlag map[string]string

func (r kvMapFlag) String() string { return "" }

func (r kvMapFlag) Set(val string) error {
	parts := strings.SplitN(val, "=", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return fmt.Errorf("expected key=value, got %q", val)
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
	case "mine":
		if err := runMine(ctx, os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	case "daemon":
		if err := runDaemon(ctx, os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	case "export":
		if err := runExport(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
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
	repos := kvMapFlag{}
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

func runMine(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("mine", flag.ContinueOnError)
	tracePath := fs.String("trace", "", "path to OTLP JSON trace file (required)")
	templatePath := fs.String("template", "", "path to base world.toml template (required)")
	testsDir := fs.String("tests", "", "path to verifier tests/ directory (required)")
	fixturesDir := fs.String("fixtures", "", "optional path to fixtures/ directory")
	outDir := fs.String("out", "", "output directory for admitted worlds (required)")
	proposerMode := fs.String("proposer", "llm", "task proposer: llm | deterministic | file")
	proposalsFile := fs.String("proposals", "", "path to static proposals JSON file (for --proposer file)")
	baseURL := fs.String("base-url", "https://api.openai.com/v1", "OpenAI-compatible LLM base URL (for --proposer llm)")
	model := fs.String("model", "gpt-4o", "offline proposer model name (for --proposer llm)")
	image := fs.String("image", "ubuntu:24.04", "workspace container image for admission gate")
	user := fs.String("user", "", "workspace container user/uid (e.g. 1000:1000)")
	maxTasks := fs.Int("max-tasks", 10, "maximum number of admitted worlds to emit")
	maxPerSlice := fs.Int("max-per-slice", 2, "maximum candidate tasks proposed per traced slice")
	skipGate := fs.Bool("skip-admission", false, "skip admission gate (dry-run only; not for RL)")
	jsonOut := fs.Bool("json", false, "output JSON mine report")
	repos := kvMapFlag{}
	fs.Var(repos, "repo", "map local repo directory: --repo name=/path (repeatable)")
	svcMap := kvMapFlag{}
	fs.Var(svcMap, "service-repo", "map OTel service.name to repo name: --service-repo svc=repo (repeatable)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	if strings.TrimSpace(*tracePath) == "" || strings.TrimSpace(*templatePath) == "" || strings.TrimSpace(*testsDir) == "" || strings.TrimSpace(*outDir) == "" {
		return fmt.Errorf("usage: forge mine --trace <otlp.json> --template <world.toml> --tests <dir> --out <dir> [flags]")
	}
	if *maxTasks <= 0 {
		return fmt.Errorf("--max-tasks must be > 0 (got %d)", *maxTasks)
	}
	if *maxPerSlice <= 0 {
		return fmt.Errorf("--max-per-slice must be > 0 (got %d)", *maxPerSlice)
	}

	proposerExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "proposer" {
			proposerExplicit = true
		}
	})

	mode := strings.ToLower(strings.TrimSpace(*proposerMode))
	if strings.TrimSpace(*proposalsFile) != "" {
		if !proposerExplicit {
			mode = "file"
		} else if mode != "file" {
			return fmt.Errorf("--proposals can only be used with --proposer=file (got --proposer=%s)", mode)
		}
	}

	var proposer miner.Proposer
	switch mode {
	case "deterministic":
		proposer = &miner.DeterministicProposer{}
	case "file":
		if strings.TrimSpace(*proposalsFile) == "" {
			return fmt.Errorf("--proposals <file.json> is required when --proposer=file")
		}
		proposer = &miner.FileProposer{Path: *proposalsFile}
	case "llm", "":
		apiKey := os.Getenv("FORGE_LLM_API_KEY")
		if apiKey == "" {
			apiKey = os.Getenv("OPENAI_API_KEY")
		}
		if apiKey == "" && strings.Contains(*baseURL, "api.openai.com") {
			return fmt.Errorf("FORGE_LLM_API_KEY or OPENAI_API_KEY must be set when using %s (or pass --proposer deterministic)", *baseURL)
		}
		proposer = &miner.OpenAICompatibleProposer{
			BaseURL: *baseURL,
			APIKey:  apiKey,
			Model:   *model,
		}
	default:
		return fmt.Errorf("unknown --proposer %q: must be llm, deterministic, or file", mode)
	}

	traceBytes, err := os.ReadFile(*tracePath)
	if err != nil {
		return fmt.Errorf("read trace file: %w", err)
	}
	slices, err := miner.ParseOTLPJSON(traceBytes, svcMap)
	if err != nil {
		return err
	}

	baseSpec, err := world.LoadFile(*templatePath)
	if err != nil {
		return fmt.Errorf("load template world.toml: %w", err)
	}

	v := verifier.New(sandbox.NewDockerBackend())
	v.BaseStartOpts = sandbox.StartOptions{
		Image:          *image,
		User:           *user,
		RepoSourceDirs: repos,
	}

	m := &miner.Miner{
		Proposer: proposer,
		Verifier: v,
	}

	report, err := m.Mine(ctx, slices, miner.MineConfig{
		BaseWorldSpec:     *baseSpec,
		TestsDir:          *testsDir,
		FixturesDir:       *fixturesDir,
		RepoDirs:          repos,
		OutputDir:         *outDir,
		MaxTasks:          *maxTasks,
		MaxPerSlice:       *maxPerSlice,
		SkipAdmissionGate: *skipGate,
	})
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
		fmt.Printf("MINED: slices=%d candidates=%d admitted=%d skipped=%d proposer_errors=%d out=%s\n",
			report.TotalSlices, report.TotalCandidates, report.AdmittedCount, report.SkippedCount, report.ProposerErrors, *outDir)
		for _, o := range report.Outcomes {
			label := o.TaskID
			if label == "" {
				label = o.SliceID
			}
			if o.Admitted {
				fmt.Printf("  + ADMITTED %s -> %s\n", label, o.WorldDir)
			} else {
				fmt.Printf("  - SKIPPED  %s (%s)\n", label, o.SkippedReason)
			}
		}
	}
	return nil
}

func runDaemon(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	worldsDir := fs.String("worlds", "", "directory containing verified world subdirectories (required)")
	socketPath := fs.String("socket", "/tmp/forge.sock", "Unix domain socket path")
	image := fs.String("image", "ubuntu:24.04", "workspace container image")
	user := fs.String("user", "", "workspace container user/uid (e.g. 1000:1000)")
	maxActive := fs.Int("max-active", 256, "maximum concurrent active sandboxes")
	repos := kvMapFlag{}
	fs.Var(repos, "repo", "map local repo directory: --repo name=/path (repeatable)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	if strings.TrimSpace(*worldsDir) == "" {
		return fmt.Errorf("usage: forge daemon --worlds <dir> [--socket /tmp/forge.sock] [flags]")
	}
	if *maxActive <= 0 {
		return fmt.Errorf("--max-active must be > 0 (got %d)", *maxActive)
	}

	worlds, err := server.LoadWorldsFromDir(*worldsDir)
	if err != nil {
		return err
	}
	sched, err := curriculum.New(worlds, curriculum.Config{})
	if err != nil {
		return err
	}

	backend := sandbox.NewDockerBackend()
	baseOpts := sandbox.StartOptions{
		Image:          *image,
		User:           *user,
		RepoSourceDirs: repos,
	}
	ver := verifier.New(backend)
	ver.BaseStartOpts = baseOpts

	d := server.NewDaemon(sched, backend, ver, baseOpts)
	d.MaxActiveEnvs = *maxActive
	d.OnReady = func(sock string) {
		fmt.Printf("forge daemon listening on unix://%s (worlds=%d, unlocked_tier=%d)\n",
			sock, sched.Len(), sched.UnlockedTier())
	}

	return d.ServeUnix(ctx, *socketPath)
}

func runExport(args []string) error {
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	format := fs.String("format", "harbor", "export format (harbor)")
	outDir := fs.String("out", "", "destination directory for exported task (required)")
	image := fs.String("image", "ubuntu:24.04", "base Docker image for exported environment/Dockerfile")
	force := fs.Bool("force", false, "overwrite --out if it already exists")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if strings.TrimSpace(*outDir) == "" {
		return fmt.Errorf("--out <dir> is required")
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: forge export --format harbor --out <dir> [--image ubuntu:24.04] [--force] <world-dir>")
	}
	if strings.ToLower(strings.TrimSpace(*format)) != "harbor" {
		return fmt.Errorf("unsupported export format %q (supported: harbor)", *format)
	}

	loaded, err := world.LoadDir(fs.Arg(0))
	if err != nil {
		return err
	}
	if len(loaded.Spec.Services) > 0 || len(loaded.Spec.Stubs) > 0 {
		fmt.Fprintf(os.Stderr, "warning: world %q declares %d service(s) and %d stub(s); add environment/docker-compose.yaml to run them in Harbor\n",
			loaded.Spec.World.ID, len(loaded.Spec.Services), len(loaded.Spec.Stubs))
	}
	if err := exporter.ExportHarbor(loaded, *outDir, exporter.HarborOptions{
		BaseImage: *image,
		Force:     *force,
	}); err != nil {
		return err
	}
	fmt.Printf("EXPORTED (harbor): %s -> %s\n", loaded.Spec.World.ID, *outDir)
	return nil
}

func printUsage() {
	fmt.Println(`forge - Deterministic, multi-repo RL environment runtime & verifier

Usage:
  forge validate <world-dir>        Validate a world directory (world.toml, instruction.md, tests/)
  forge verify [flags] <world-dir>  Run the 4-stage Admission Gate (no-op, oracle, determinism, mutants)
  forge mine [flags]                Mine verified RL worlds from OTLP traces (llm, deterministic, or file proposer)
  forge export [flags] <world-dir>  Export a Forge world to Harbor task format
  forge daemon [flags]              Start the Unix-socket RL EnvPool daemon for Python trainers
  forge version                     Print forge version
  forge help                        Show this help message`)
}
