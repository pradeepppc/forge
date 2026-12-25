package main

import (
	"fmt"
	"os"

	"github.com/pradeepppc/forge/internal/world"
)

const version = "0.1.0-dev"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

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

func printUsage() {
	fmt.Println(`forge - Deterministic, multi-repo RL environment runtime & verifier

Usage:
  forge validate <world-dir>   Validate a world directory (world.toml, instruction.md, tests/)
  forge version                Print forge version
  forge help                   Show this help message`)
}
