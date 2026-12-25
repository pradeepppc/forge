package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/pradeepppc/forge/internal/world"
)

const (
	maxRolloutIDLen     = 48
	defaultMaxPatchSize = 10 * 1024 * 1024 // 10 MiB per repo patch
)

var (
	validRolloutID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,47}$`)

	// ErrInstanceDestroyed is returned when an operation is attempted on a destroyed sandbox.
	ErrInstanceDestroyed = errors.New("sandbox instance has been destroyed")
)

// ExecOptions configures a single command execution inside a sandbox workspace container.
type ExecOptions struct {
	WorkDir string
	Env     map[string]string
	Timeout time.Duration
	User    string
}

// ExecResult captures the outcome of running a command inside a sandbox.
type ExecResult struct {
	ExitCode        int
	Stdout          []byte
	Stderr          []byte
	StdoutTruncated bool
	StderrTruncated bool
	DurationMs      int64
	TimedOut        bool
}

// RepoPatch holds a clean-room unified git diff extracted from a single repo inside a sandbox.
type RepoPatch struct {
	RepoName string
	Mount    string
	Diff     []byte
}

// StartOptions configures starting a new isolated sandbox instance for a LoadedWorld.
type StartOptions struct {
	World *world.LoadedWorld

	// RolloutID uniquely identifies this sandbox instance. If empty, a random ID is generated.
	RolloutID string

	// Image is the container image used for the workspace container (defaults to "ubuntu:24.04").
	Image string

	// User optionally sets the unprivileged user/uid for the workspace container (e.g. "1000:1000").
	User string

	// MountTestsReadOnly mounts World.TestsDir read-only at /tests.
	// MUST be false for agent rollouts and true only for clean-room verifier sandboxes.
	MountTestsReadOnly bool

	// AllowExternalNetwork disables the --internal flag on the sandbox network.
	// Defaults to false (hermetic private network with zero internet egress).
	AllowExternalNetwork bool

	// RepoSourceDirs optionally maps repo name -> local host directory to copy into the
	// rollout's CoW staging workspace (mounted at the repo's declared Mount path).
	RepoSourceDirs map[string]string

	// SkipBasePatches skips applying World.BasePatchesDir when RepoSourceDirs already
	// contains pre-faulted repositories (e.g. during miner Admission Gate evaluation).
	SkipBasePatches bool

	// HealthcheckTimeout bounds how long Start waits for supporting service healthchecks.
	// Defaults to 30s.
	HealthcheckTimeout time.Duration

	// Resource limits applied to containers.
	MemoryLimit string // default "2g"
	CPULimit    string // default "2"
	PidsLimit   int    // default 512
}

// ApplyDefaults populates safe defaults for omitted StartOptions fields.
func (o *StartOptions) ApplyDefaults() error {
	if o.RolloutID == "" {
		id, err := generateRolloutID()
		if err != nil {
			return err
		}
		o.RolloutID = id
	}
	if o.Image == "" {
		if o.World != nil && strings.TrimSpace(o.World.Spec.World.Image) != "" {
			o.Image = strings.TrimSpace(o.World.Spec.World.Image)
		} else {
			o.Image = "ubuntu:24.04"
		}
	}
	if o.User == "" {
		if uid := os.Getuid(); uid > 0 {
			o.User = fmt.Sprintf("%d:%d", uid, os.Getgid())
		}
	}
	if o.MemoryLimit == "" {
		o.MemoryLimit = "2g"
	}
	if o.CPULimit == "" {
		o.CPULimit = "2"
	}
	if o.PidsLimit == 0 {
		o.PidsLimit = 512
	}
	if o.HealthcheckTimeout == 0 {
		o.HealthcheckTimeout = 30 * time.Second
	}
	return nil
}

// Validate checks StartOptions invariants before booting any containers.
func (o *StartOptions) Validate() error {
	if o.World == nil {
		return fmt.Errorf("StartOptions.World is required")
	}
	if err := o.World.Spec.Validate(); err != nil {
		return fmt.Errorf("invalid world spec: %w", err)
	}
	if !validRolloutID.MatchString(o.RolloutID) {
		return fmt.Errorf("invalid RolloutID %q: must match [a-z0-9][a-z0-9-]{1,47}", o.RolloutID)
	}
	if err := validateCLIArgValue("Image", o.Image); err != nil {
		return err
	}
	if o.User != "" {
		if err := validateCLIArgValue("User", o.User); err != nil {
			return err
		}
	}
	if err := validateCLIArgValue("MemoryLimit", o.MemoryLimit); err != nil {
		return err
	}
	if err := validateCLIArgValue("CPULimit", o.CPULimit); err != nil {
		return err
	}
	if o.PidsLimit <= 0 {
		return fmt.Errorf("PidsLimit must be > 0 (got %d)", o.PidsLimit)
	}
	if o.HealthcheckTimeout <= 0 {
		return fmt.Errorf("HealthcheckTimeout must be > 0 (got %v)", o.HealthcheckTimeout)
	}
	if o.MountTestsReadOnly {
		if strings.TrimSpace(o.World.TestsDir) == "" {
			return fmt.Errorf("MountTestsReadOnly is true but World.TestsDir is empty")
		}
		info, err := os.Stat(o.World.TestsDir)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("World.TestsDir %q is not an existing directory", o.World.TestsDir)
		}
		if err := validateBindMountPath("World.TestsDir", o.World.TestsDir); err != nil {
			return err
		}
	}

	knownRepos := make(map[string]struct{}, len(o.World.Spec.Repos))
	for _, r := range o.World.Spec.Repos {
		knownRepos[r.Name] = struct{}{}
		if err := validateBindMountPath("repo.Mount", r.Mount); err != nil {
			return err
		}
	}
	for name, dir := range o.RepoSourceDirs {
		if _, ok := knownRepos[name]; !ok {
			return fmt.Errorf("RepoSourceDirs references unknown repo %q", name)
		}
		if strings.TrimSpace(dir) == "" {
			return fmt.Errorf("RepoSourceDirs[%q] must not be empty", name)
		}
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("RepoSourceDirs[%q] (%q) is not an existing directory", name, dir)
		}
	}
	if len(o.RepoSourceDirs) > 0 {
		for _, r := range o.World.Spec.Repos {
			if _, ok := o.RepoSourceDirs[r.Name]; !ok {
				return fmt.Errorf("missing --repo source dir for declared repo %q", r.Name)
			}
		}
	}
	return nil
}

func validateCLIArgValue(field, val string) error {
	if strings.TrimSpace(val) == "" {
		return fmt.Errorf("%s must not be empty", field)
	}
	if strings.HasPrefix(val, "-") {
		return fmt.Errorf("%s %q must not start with '-'", field, val)
	}
	return nil
}

func validateBindMountPath(field, p string) error {
	if strings.ContainsAny(p, ":,") {
		return fmt.Errorf("%s %q must not contain ':' or ',' characters", field, p)
	}
	return nil
}

// Instance represents a running, isolated sandbox (workspace + supporting services/stubs).
type Instance interface {
	ID() string
	Exec(ctx context.Context, cmd string, opts ExecOptions) (ExecResult, error)
	ExtractDiffs(ctx context.Context) ([]RepoPatch, error)
	ApplyPatches(ctx context.Context, patches []RepoPatch) error
	Destroy(ctx context.Context) error
}

// Backend creates and forks isolated sandbox instances.
type Backend interface {
	Start(ctx context.Context, opts StartOptions) (Instance, error)
	Fork(ctx context.Context, opts StartOptions, count int) ([]Instance, error)
}

// NewStageRunner adapts a running sandbox Instance into a world.StageRunner for EvaluateDAG.
func NewStageRunner(inst Instance) world.StageRunner {
	return func(ctx context.Context, stage world.StageSpec) (int, []byte, []byte, error) {
		// Rely on ctx deadline set by EvaluateDAG (avoid double-wrapping timeout).
		res, err := inst.Exec(ctx, stage.Cmd, ExecOptions{})
		if err != nil {
			return res.ExitCode, res.Stdout, res.Stderr, err
		}
		if res.TimedOut {
			if stage.TimeoutSec > 0 {
				return res.ExitCode, res.Stdout, res.Stderr, fmt.Errorf("stage %q timed out after %ds", stage.Name, stage.TimeoutSec)
			}
			return res.ExitCode, res.Stdout, res.Stderr, fmt.Errorf("stage %q timed out", stage.Name)
		}
		return res.ExitCode, res.Stdout, res.Stderr, nil
	}
}

func generateRolloutID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate rollout id: %w", err)
	}
	return "r-" + hex.EncodeToString(b[:]), nil
}
