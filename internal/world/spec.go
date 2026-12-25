package world

import (
	"fmt"
	"math"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
)

// VerificationTier classifies the trustworthiness of a world's verifier.
type VerificationTier string

const (
	TierGold    VerificationTier = "gold"
	TierSilver  VerificationTier = "silver"
	TierSkipped VerificationTier = "skipped"
)

// ParserType identifies how a verifier stage's output is parsed into a [0, 1] score.
type ParserType string

const (
	ParserBinary     ParserType = "binary"
	ParserJUnitXML   ParserType = "junit-xml"
	ParserGoTestJSON ParserType = "go-test-json"
	ParserCargoJSON  ParserType = "cargo-json"
	ParserPytestJSON ParserType = "pytest-json"
)

var (
	validWorldID   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,63}$`)
	validIdent     = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	validDNSLabel  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	reservedMounts = []string{"/tests", "/solution"}
)

// WorldSpec is the top-level representation of a world.toml file.
type WorldSpec struct {
	World    WorldMeta              `toml:"world"`
	Repos    []RepoSpec             `toml:"repos"`
	Services map[string]ServiceSpec `toml:"services"`
	Stubs    map[string]StubSpec    `toml:"stubs"`
	Deploy   *DeploySpec            `toml:"deploy"`
	Verifier VerifierSpec           `toml:"verifier"`
}

// WorldMeta holds top-level metadata and runtime limits for a world.
type WorldMeta struct {
	ID               string           `toml:"id"`
	Version          int              `toml:"version"`
	Tier             int              `toml:"tier"`
	VerificationTier VerificationTier `toml:"verification_tier"`
	TimeoutSec       int              `toml:"timeout_sec"`
	Image            string           `toml:"image,omitempty"`
}

// RepoSpec describes a single repository mounted into the sandbox workspace.
type RepoSpec struct {
	Name       string   `toml:"name"`
	Mount      string   `toml:"mount"`
	URL        string   `toml:"url"`
	BaseCommit string   `toml:"base_commit"`
	BuildCmd   string   `toml:"build_cmd"`
	CachePaths []string `toml:"cache_paths"`
}

// ServiceSpec describes a supporting container (DB, queue, cache) on the private sandbox network.
type ServiceSpec struct {
	Image       string            `toml:"image"`
	SeedSQL     string            `toml:"seed_sql"`
	Healthcheck string            `toml:"healthcheck"`
	Env         map[string]string `toml:"env"`
	Ports       []string          `toml:"ports"`
}

// StubSpec describes a deterministic replay stub for external or untouched downstream services.
type StubSpec struct {
	Image    string            `toml:"image"`
	Mappings string            `toml:"mappings"`
	Env      map[string]string `toml:"env"`
	Ports    []string          `toml:"ports"`
}

// DeploySpec defines how modified services are deployed and healthchecked inside the sandbox.
type DeploySpec struct {
	Cmd             string   `toml:"cmd"`
	HealthcheckURLs []string `toml:"healthcheck_urls"`
	TimeoutSec      int      `toml:"timeout_sec"`
}

// VerifierSpec holds the ordered stages of the deterministic Reward DAG.
type VerifierSpec struct {
	Stages []StageSpec `toml:"stages"`
}

// StageSpec defines a single deterministic verification stage and its reward weight.
type StageSpec struct {
	Name       string     `toml:"name"`
	Cmd        string     `toml:"cmd"`
	Parser     ParserType `toml:"parser"`
	Weight     float64    `toml:"weight"`
	FailFast   bool       `toml:"fail_fast"`
	TimeoutSec int        `toml:"timeout_sec"`
}

// ApplyDefaults populates sensible defaults for omitted optional fields.
func (s *WorldSpec) ApplyDefaults() {
	if s.World.Version == 0 {
		s.World.Version = 1
	}
	if s.World.VerificationTier == "" {
		s.World.VerificationTier = TierGold
	}
	if s.World.TimeoutSec == 0 {
		s.World.TimeoutSec = 600
	}
	if s.Deploy != nil && s.Deploy.TimeoutSec == 0 {
		s.Deploy.TimeoutSec = 120
	}
	for i := range s.Verifier.Stages {
		if s.Verifier.Stages[i].Parser == "" {
			s.Verifier.Stages[i].Parser = ParserBinary
		}
		if s.Verifier.Stages[i].TimeoutSec == 0 {
			s.Verifier.Stages[i].TimeoutSec = 300
		}
	}
}

// Validate checks all structural, security, and semantic invariants of a WorldSpec.
func (s *WorldSpec) Validate() error {
	var errs []string

	if !validWorldID.MatchString(s.World.ID) {
		errs = append(errs, fmt.Sprintf("world.id %q must be 2-64 chars matching [a-z0-9][a-z0-9_-]*", s.World.ID))
	}
	if s.World.Version < 1 {
		errs = append(errs, fmt.Sprintf("world.version must be >= 1 (got %d)", s.World.Version))
	}
	if s.World.Tier < 0 {
		errs = append(errs, fmt.Sprintf("world.tier must be >= 0 (got %d)", s.World.Tier))
	}
	if s.World.TimeoutSec <= 0 {
		errs = append(errs, fmt.Sprintf("world.timeout_sec must be > 0 (got %d)", s.World.TimeoutSec))
	}
	if img := strings.TrimSpace(s.World.Image); img != "" {
		if strings.HasPrefix(img, "-") || strings.ContainsAny(img, "\r\n\x00 \t") {
			errs = append(errs, fmt.Sprintf("world.image %q must not start with '-' or contain whitespace", s.World.Image))
		}
	}
	switch s.World.VerificationTier {
	case TierGold, TierSilver, TierSkipped:
	default:
		errs = append(errs, fmt.Sprintf("world.verification_tier %q must be one of gold, silver, skipped", s.World.VerificationTier))
	}

	if len(s.Repos) == 0 {
		errs = append(errs, "repos must contain at least one repository")
	}
	repoNames := make(map[string]struct{}, len(s.Repos))
	var cleanMounts []string
	for i, r := range s.Repos {
		if !validIdent.MatchString(r.Name) {
			errs = append(errs, fmt.Sprintf("repos[%d].name %q must match [a-z0-9][a-z0-9_-]{0,63}", i, r.Name))
		} else if _, dup := repoNames[r.Name]; dup {
			errs = append(errs, fmt.Sprintf("duplicate repo name %q", r.Name))
		} else {
			repoNames[r.Name] = struct{}{}
		}

		if err := validateSafeAbsPath(r.Mount); err != nil {
			errs = append(errs, fmt.Sprintf("repos[%d].mount %q: %v", i, r.Mount, err))
		} else {
			clean := path.Clean(r.Mount)
			if isReservedMount(clean) {
				errs = append(errs, fmt.Sprintf("repos[%d].mount %q cannot use reserved verifier/solution path", i, clean))
			} else {
				for _, existing := range cleanMounts {
					if existing == clean {
						errs = append(errs, fmt.Sprintf("duplicate repo mount %q", clean))
						break
					}
					if isSubpath(existing, clean) || isSubpath(clean, existing) {
						errs = append(errs, fmt.Sprintf("overlapping repo mounts %q and %q", existing, clean))
						break
					}
				}
				cleanMounts = append(cleanMounts, clean)
			}
		}

		if strings.TrimSpace(r.BaseCommit) == "" {
			errs = append(errs, fmt.Sprintf("repos[%d].base_commit is required", i))
		}

		seenCaches := make(map[string]struct{}, len(r.CachePaths))
		for j, cp := range r.CachePaths {
			if err := validateSafeAbsPath(cp); err != nil {
				errs = append(errs, fmt.Sprintf("repos[%d].cache_paths[%d] %q: %v", i, j, cp, err))
				continue
			}
			clean := path.Clean(cp)
			if isReservedMount(clean) {
				errs = append(errs, fmt.Sprintf("repos[%d].cache_paths[%d] %q cannot use reserved path", i, j, clean))
			} else if _, dup := seenCaches[clean]; dup {
				errs = append(errs, fmt.Sprintf("repos[%d].cache_paths duplicate %q", i, clean))
			} else {
				seenCaches[clean] = struct{}{}
			}
		}
	}

	serviceKeys := sortedKeys(s.Services)
	for _, name := range serviceKeys {
		svc := s.Services[name]
		if !validDNSLabel.MatchString(name) {
			errs = append(errs, fmt.Sprintf("services.%q must be a valid DNS label [a-z0-9-]", name))
		}
		if strings.TrimSpace(svc.Image) == "" {
			errs = append(errs, fmt.Sprintf("services.%s.image is required", name))
		}
		if svc.SeedSQL != "" {
			if err := validateSafeRelPath(svc.SeedSQL); err != nil {
				errs = append(errs, fmt.Sprintf("services.%s.seed_sql %q: %v", name, svc.SeedSQL, err))
			}
		}
	}

	stubKeys := sortedKeys(s.Stubs)
	for _, name := range stubKeys {
		stub := s.Stubs[name]
		if !validDNSLabel.MatchString(name) {
			errs = append(errs, fmt.Sprintf("stubs.%q must be a valid DNS label [a-z0-9-]", name))
		}
		if _, collision := s.Services[name]; collision {
			errs = append(errs, fmt.Sprintf("stubs.%s collides with services.%s", name, name))
		}
		if strings.TrimSpace(stub.Image) == "" {
			errs = append(errs, fmt.Sprintf("stubs.%s.image is required", name))
		}
		if stub.Mappings != "" {
			if err := validateSafeRelPath(stub.Mappings); err != nil {
				errs = append(errs, fmt.Sprintf("stubs.%s.mappings %q: %v", name, stub.Mappings, err))
			}
		}
	}

	if s.Deploy != nil {
		if strings.TrimSpace(s.Deploy.Cmd) == "" {
			errs = append(errs, "deploy.cmd is required when [deploy] is specified")
		}
		if s.Deploy.TimeoutSec <= 0 {
			errs = append(errs, fmt.Sprintf("deploy.timeout_sec must be > 0 (got %d)", s.Deploy.TimeoutSec))
		}
		for i, rawURL := range s.Deploy.HealthcheckURLs {
			u, err := url.Parse(rawURL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				errs = append(errs, fmt.Sprintf("deploy.healthcheck_urls[%d] %q must be a valid http/https URL", i, rawURL))
			}
		}
	}

	if len(s.Verifier.Stages) == 0 {
		errs = append(errs, "verifier.stages must contain at least one stage")
	}
	stageNames := make(map[string]struct{}, len(s.Verifier.Stages))
	totalWeight := 0.0
	for i, st := range s.Verifier.Stages {
		if !validIdent.MatchString(st.Name) {
			errs = append(errs, fmt.Sprintf("verifier.stages[%d].name %q must match [a-z0-9][a-z0-9_-]{0,63}", i, st.Name))
		} else if _, dup := stageNames[st.Name]; dup {
			errs = append(errs, fmt.Sprintf("duplicate verifier stage name %q", st.Name))
		} else {
			stageNames[st.Name] = struct{}{}
		}

		if strings.TrimSpace(st.Cmd) == "" {
			errs = append(errs, fmt.Sprintf("verifier.stages[%d].cmd is required", i))
		}
		if math.IsNaN(st.Weight) || math.IsInf(st.Weight, 0) || st.Weight <= 0 || st.Weight > 1.0 {
			errs = append(errs, fmt.Sprintf("verifier.stages[%d].weight must be a finite number in (0, 1] (got %v)", i, st.Weight))
		} else {
			totalWeight += st.Weight
		}

		switch st.Parser {
		case ParserBinary, ParserJUnitXML, ParserGoTestJSON, ParserCargoJSON, ParserPytestJSON:
		default:
			errs = append(errs, fmt.Sprintf("verifier.stages[%d].parser %q is unsupported", i, st.Parser))
		}
		if st.TimeoutSec <= 0 {
			errs = append(errs, fmt.Sprintf("verifier.stages[%d].timeout_sec must be > 0 (got %d)", i, st.TimeoutSec))
		}
	}
	if len(s.Verifier.Stages) > 0 && (math.IsNaN(totalWeight) || math.IsInf(totalWeight, 0) || math.Abs(totalWeight-1.0) > 1e-6) {
		errs = append(errs, fmt.Sprintf("verifier stage weights must sum to 1.0 (got %.6f)", totalWeight))
	}

	if len(errs) > 0 {
		return fmt.Errorf("invalid world spec:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return nil
}

func validateSafeAbsPath(p string) error {
	if !strings.HasPrefix(p, "/") {
		return fmt.Errorf("must be an absolute path")
	}
	if hasDotDotSegment(p) {
		return fmt.Errorf("must not contain '..' path segments")
	}
	if path.Clean(p) == "/" {
		return fmt.Errorf("must not be root '/'")
	}
	return nil
}

func validateSafeRelPath(p string) error {
	if strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
		return fmt.Errorf("must be a relative POSIX path inside the world directory")
	}
	if hasDotDotSegment(p) {
		return fmt.Errorf("must not contain '..' path segments")
	}
	clean := path.Clean(p)
	if clean == "." || clean == "" {
		return fmt.Errorf("must point to a file or subdirectory")
	}
	return nil
}

func hasDotDotSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func isReservedMount(cleanPath string) bool {
	for _, r := range reservedMounts {
		if cleanPath == r || isSubpath(r, cleanPath) {
			return true
		}
	}
	return false
}

func isSubpath(parent, child string) bool {
	return strings.HasPrefix(child, parent+"/")
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
