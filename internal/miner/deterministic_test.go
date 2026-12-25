package miner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeterministicProposer_CrossRepoAndSingleRepo(t *testing.T) {
	p := &DeterministicProposer{}
	tasks, err := p.Propose(context.Background(), ProposalRequest{
		Slice: FeatureSlice{
			ID:          strings.Repeat("a", 58), // near 60-char cap: must NOT collide on suffixes!
			E2ETestName: "TestWatermillOutboxPostgresToNATS",
		},
		RepoFiles: map[string]map[string]string{
			"watermill": {
				"dedup.go": "package mw\n// true comment ignored\nfunc Err() string { return \"a == b\" } // >= 1\nfunc Check(seen bool) bool {\n\tif seen == true {\n\t\treturn true\n\t}\n\treturn false\n}\n",
			},
			"watermill-sql": {
				"schema.go": "package sql\r\nfunc Valid(n int) bool {\r\n\treturn n >= 1\r\n}\r\n",
			},
		},
		MaxProposed: 3,
	})
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	if len(tasks) != 3 {
		t.Fatalf("expected 3 tasks (1 cross-repo + 2 single-repo), got %d: %+v", len(tasks), tasks)
	}

	// Verify all 3 task IDs are distinct despite 58-char slice.ID!
	seenIDs := make(map[string]bool)
	for _, task := range tasks {
		if seenIDs[task.ID] {
			t.Fatalf("duplicate task ID %q from long slice.ID", task.ID)
		}
		seenIDs[task.ID] = true
		if len(task.ID) > 60 {
			t.Fatalf("task ID %q exceeds 60 chars", task.ID)
		}
	}

	// Verify string literal ("a == b") and inline comment (// >= 1) were NOT mutated!
	if tasks[0].FaultEdits[0].Old != "\tif seen == true {" {
		t.Fatalf("expected real code line mutated (not string/comment), got: %+v", tasks[0].FaultEdits[0])
	}
	if strings.Contains(tasks[0].InstructionMD, "seen == true") || strings.Contains(tasks[0].InstructionMD, "n >= 1") {
		t.Fatalf("instruction_md leaked exact code line: %s", tasks[0].InstructionMD)
	}
}

func TestFileProposer(t *testing.T) {
	t.Run("loads valid tasks and strips whitespace-only patches", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "proposals.json")
		content := `{"tasks":[
			{"id":"Empty Patch Task","instruction_md":"Invalid.","oracle_patches":{"r1":"   "}},
			{"id":"Static Task 1","instruction_md":"Fix retry.","fault_edits":[{"repo":"r1","file":"a.go","old":"x == 1","new":"x != 1"}]}
		]}`
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		p := &FileProposer{Path: path}
		tasks, err := p.Propose(context.Background(), ProposalRequest{MaxProposed: 5})
		if err != nil {
			t.Fatalf("FileProposer.Propose: %v", err)
		}
		if len(tasks) != 1 || tasks[0].ID != "static-task-1" || len(tasks[0].FaultEdits) != 1 {
			t.Fatalf("unexpected FileProposer output: %+v", tasks)
		}
	})

	t.Run("errors on empty tasks file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "empty.json")
		if err := os.WriteFile(path, []byte(`{"tasks":[]}`), 0o644); err != nil {
			t.Fatal(err)
		}
		p := &FileProposer{Path: path}
		if _, err := p.Propose(context.Background(), ProposalRequest{}); err == nil {
			t.Fatalf("expected error on empty tasks list")
		}
	})
}
