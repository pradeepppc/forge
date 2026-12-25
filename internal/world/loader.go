package world

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

// LoadedWorld represents a validated world directory loaded from disk.
type LoadedWorld struct {
	Dir            string
	Spec           WorldSpec
	Instruction    string
	TestsDir       string
	SolutionDir    string
	HasSolution    bool
	BasePatchesDir string
	HasBasePatches bool
	TestPatchesDir string
	HasTestPatches bool
}

// ParseTOML decodes, applies defaults to, and validates a WorldSpec from raw TOML bytes.
func ParseTOML(data []byte) (*WorldSpec, error) {
	var spec WorldSpec
	md, err := toml.Decode(string(data), &spec)
	if err != nil {
		return nil, fmt.Errorf("decode world.toml: %w", err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("unknown keys in world.toml: %s", strings.Join(keys, ", "))
	}
	spec.ApplyDefaults()
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	return &spec, nil
}

// LoadFile reads and validates a standalone world.toml file.
func LoadFile(path string) (*WorldSpec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return ParseTOML(data)
}

// LoadDir loads and validates a complete world directory (world.toml, instruction.md, tests/, optional solution/).
func LoadDir(dir string) (*LoadedWorld, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve world dir: %w", err)
	}
	realDir, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return nil, fmt.Errorf("resolve symlinks for world dir: %w", err)
	}

	specPath := filepath.Join(absDir, "world.toml")
	spec, err := LoadFile(specPath)
	if err != nil {
		return nil, err
	}

	instrPath := filepath.Join(absDir, "instruction.md")
	instrBytes, err := os.ReadFile(instrPath)
	if err != nil {
		return nil, fmt.Errorf("read instruction.md: %w", err)
	}
	instruction := strings.TrimSpace(string(instrBytes))
	if instruction == "" {
		return nil, fmt.Errorf("instruction.md must not be empty")
	}

	testsDir := filepath.Join(absDir, "tests")
	info, err := os.Stat(testsDir)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("tests/ directory is required at %s", testsDir)
	}
	if err := verifyContainedPath(realDir, testsDir); err != nil {
		return nil, fmt.Errorf("tests/: %w", err)
	}

	// Verify referenced local fixture paths exist and stay inside the world directory (no symlink escapes).
	for _, name := range sortedKeys(spec.Services) {
		svc := spec.Services[name]
		if svc.SeedSQL != "" {
			if err := verifyContainedPath(realDir, filepath.Join(absDir, filepath.FromSlash(svc.SeedSQL))); err != nil {
				return nil, fmt.Errorf("services.%s.seed_sql: %w", name, err)
			}
		}
	}
	for _, name := range sortedKeys(spec.Stubs) {
		stub := spec.Stubs[name]
		if stub.Mappings != "" {
			if err := verifyContainedPath(realDir, filepath.Join(absDir, filepath.FromSlash(stub.Mappings))); err != nil {
				return nil, fmt.Errorf("stubs.%s.mappings: %w", name, err)
			}
		}
	}

	solutionDir := filepath.Join(absDir, "solution")
	solInfo, err := os.Stat(solutionDir)
	hasSolution := err == nil && solInfo.IsDir()

	basePatchesDir := filepath.Join(absDir, "base_patches")
	bpInfo, bpErr := os.Stat(basePatchesDir)
	hasBasePatches := bpErr == nil && bpInfo.IsDir()

	testPatchesDir := filepath.Join(absDir, "test_patches")
	tpInfo, tpErr := os.Stat(testPatchesDir)
	hasTestPatches := tpErr == nil && tpInfo.IsDir()

	return &LoadedWorld{
		Dir:            absDir,
		Spec:           *spec,
		Instruction:    instruction,
		TestsDir:       testsDir,
		SolutionDir:    solutionDir,
		HasSolution:    hasSolution,
		BasePatchesDir: basePatchesDir,
		HasBasePatches: hasBasePatches,
		TestPatchesDir: testPatchesDir,
		HasTestPatches: hasTestPatches,
	}, nil
}

func verifyContainedPath(rootRealDir, target string) error {
	realTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		return fmt.Errorf("path %q does not exist or cannot be resolved: %w", target, err)
	}
	rel, err := filepath.Rel(rootRealDir, realTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("path %q escapes world directory", target)
	}
	return nil
}
