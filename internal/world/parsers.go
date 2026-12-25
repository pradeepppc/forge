package world

import (
	"bufio"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"math"
	"strings"
)

// ParseResult holds structured test counts and a normalized [0, 1] score for a single stage.
type ParseResult struct {
	Passed  int     `json:"passed"`
	Failed  int     `json:"failed"`
	Skipped int     `json:"skipped"`
	Total   int     `json:"total"`
	Score   float64 `json:"score"`
	Details string  `json:"details,omitempty"`
}

// ParseStageOutput parses a stage's stdout/stderr and exit code into a deterministic ParseResult.
func ParseStageOutput(parser ParserType, exitCode int, stdout, stderr []byte) (ParseResult, error) {
	switch parser {
	case "", ParserBinary:
		return parseBinary(exitCode), nil
	case ParserJUnitXML:
		return parseJUnitXML(stdout)
	case ParserGoTestJSON:
		return parseGoTestJSON(stdout)
	case ParserCargoJSON:
		return parseCargoJSON(stdout)
	case ParserPytestJSON:
		return parsePytestJSON(stdout)
	default:
		return ParseResult{}, fmt.Errorf("unsupported parser %q", parser)
	}
}

func parseBinary(exitCode int) ParseResult {
	if exitCode == 0 {
		return ParseResult{Passed: 1, Total: 1, Score: 1.0}
	}
	return ParseResult{Failed: 1, Total: 1, Score: 0.0}
}

type junitTestSuites struct {
	XMLName xml.Name         `xml:"testsuites"`
	Suites  []junitTestSuite `xml:"testsuite"`
}

type junitTestSuite struct {
	XMLName   xml.Name         `xml:"testsuite"`
	Tests     int              `xml:"tests,attr"`
	Failures  int              `xml:"failures,attr"`
	Errors    int              `xml:"errors,attr"`
	Skipped   int              `xml:"skipped,attr"`
	Suites    []junitTestSuite `xml:"testsuite"`
	TestCases []junitTestCase  `xml:"testcase"`
}

type junitTestCase struct {
	Name    string    `xml:"name,attr"`
	Failure *struct{} `xml:"failure"`
	Error   *struct{} `xml:"error"`
	Skipped *struct{} `xml:"skipped"`
}

func parseJUnitXML(data []byte) (ParseResult, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return ParseResult{}, fmt.Errorf("empty junit-xml output")
	}

	var suites []junitTestSuite
	var multi junitTestSuites
	if err := xml.Unmarshal(trimmed, &multi); err == nil && multi.XMLName.Local == "testsuites" {
		suites = multi.Suites
	} else {
		var single junitTestSuite
		if err := xml.Unmarshal(trimmed, &single); err != nil {
			return ParseResult{}, fmt.Errorf("parse junit-xml: %w", err)
		}
		suites = []junitTestSuite{single}
	}

	var passed, failed, skipped int
	for _, s := range suites {
		p, f, sk, err := aggregateJUnitSuite(s)
		if err != nil {
			return ParseResult{}, err
		}
		passed += p
		failed += f
		skipped += sk
	}
	return buildFractionResult(passed, failed, skipped), nil
}

func aggregateJUnitSuite(s junitTestSuite) (passed, failed, skipped int, err error) {
	if s.Tests < 0 || s.Failures < 0 || s.Errors < 0 || s.Skipped < 0 {
		return 0, 0, 0, fmt.Errorf("negative counts in junit-xml testsuite")
	}
	if len(s.Suites) > 0 {
		for _, child := range s.Suites {
			p, f, sk, cerr := aggregateJUnitSuite(child)
			if cerr != nil {
				return 0, 0, 0, cerr
			}
			passed += p
			failed += f
			skipped += sk
		}
		return passed, failed, skipped, nil
	}
	if s.Tests == 0 && len(s.TestCases) > 0 {
		for _, tc := range s.TestCases {
			switch {
			case tc.Failure != nil || tc.Error != nil:
				failed++
			case tc.Skipped != nil:
				skipped++
			default:
				passed++
			}
		}
		return passed, failed, skipped, nil
	}
	failed = s.Failures + s.Errors
	skipped = s.Skipped
	passed = s.Tests - failed - skipped
	if passed < 0 {
		passed = 0
	}
	return passed, failed, skipped, nil
}

type goTestEvent struct {
	Action  string `json:"Action"`
	Package string `json:"Package"`
	Test    string `json:"Test"`
}

func parseGoTestJSON(data []byte) (ParseResult, error) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	outcomes := make(map[string]string)   // pkg::test -> run|pass|fail|skip
	pkgFailed := make(map[string]bool)    // package-level fail / build-fail
	pkgHasFail := make(map[string]bool)   // package had at least one failing test
	seenTestEvent := false

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var ev goTestEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		if ev.Action == "" {
			continue
		}
		seenTestEvent = true
		if ev.Test == "" {
			if ev.Action == "fail" || ev.Action == "build-fail" {
				pkgFailed[ev.Package] = true
			}
			continue
		}
		key := ev.Package + "::" + ev.Test
		switch ev.Action {
		case "run":
			if _, exists := outcomes[key]; !exists {
				outcomes[key] = "run"
			}
		case "pass", "fail", "skip":
			// Make "fail" sticky so a later spoofed "pass" line cannot overwrite an earlier failure.
			if outcomes[key] != "fail" || ev.Action == "fail" {
				outcomes[key] = ev.Action
			}
			if ev.Action == "fail" {
				pkgHasFail[ev.Package] = true
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return ParseResult{}, fmt.Errorf("scan go-test-json: %w", err)
	}
	if !seenTestEvent {
		return ParseResult{}, fmt.Errorf("no valid go test JSON events found")
	}

	// Exclude parent tests that have subtests (e.g. pkg::TestFoo when pkg::TestFoo/sub1 exists)
	// so subtests are not double-counted.
	hasSubtest := make(map[string]bool)
	for k := range outcomes {
		for idx := strings.LastIndex(k, "/"); idx != -1; idx = strings.LastIndex(k[:idx], "/") {
			parent := k[:idx]
			if _, exists := outcomes[parent]; exists {
				hasSubtest[parent] = true
			}
		}
	}

	var passed, failed, skipped int
	for k, act := range outcomes {
		if hasSubtest[k] {
			continue
		}
		switch act {
		case "pass":
			passed++
		case "fail", "run":
			// An unfinished "run" (e.g. panic or timeout) counts as a failure.
			failed++
			if sep := strings.Index(k, "::"); sep >= 0 {
				pkgHasFail[k[:sep]] = true
			}
		case "skip":
			skipped++
		}
	}

	// Account for packages that failed to build or crashed in TestMain without a failing test record.
	for pkg := range pkgFailed {
		if !pkgHasFail[pkg] {
			failed++
		}
	}

	return buildFractionResult(passed, failed, skipped), nil
}

type cargoTestEvent struct {
	Type  string `json:"type"`
	Event string `json:"event"`
	Name  string `json:"name"`
}

func parseCargoJSON(data []byte) (ParseResult, error) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	outcomes := make(map[string]string) // test name -> started|ok|failed|ignored
	seenTestEvents := false

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var ev cargoTestEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		if ev.Type != "test" && ev.Type != "suite" {
			continue
		}
		seenTestEvents = true
		if ev.Type != "test" || ev.Name == "" {
			continue
		}
		switch ev.Event {
		case "started":
			if _, exists := outcomes[ev.Name]; !exists {
				outcomes[ev.Name] = "started"
			}
		case "ok":
			// Deduplicate by test name and keep failures sticky.
			if outcomes[ev.Name] != "failed" {
				outcomes[ev.Name] = "ok"
			}
		case "failed", "timeout":
			outcomes[ev.Name] = "failed"
		case "ignored":
			if outcomes[ev.Name] != "failed" {
				outcomes[ev.Name] = "ignored"
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return ParseResult{}, fmt.Errorf("scan cargo-json: %w", err)
	}
	if !seenTestEvents {
		return ParseResult{}, fmt.Errorf("no valid cargo test JSON events found")
	}

	var passed, failed, skipped int
	for _, state := range outcomes {
		switch state {
		case "ok":
			passed++
		case "failed", "started":
			// Any test that started and never finished (e.g. segfault/abort) counts as failed.
			failed++
		case "ignored":
			skipped++
		}
	}

	return buildFractionResult(passed, failed, skipped), nil
}

type pytestSummary struct {
	Passed  int `json:"passed"`
	Failed  int `json:"failed"`
	Error   int `json:"error"`
	Skipped int `json:"skipped"`
	Total   int `json:"total"`
}

type pytestReport struct {
	Summary *pytestSummary `json:"summary"`
}

func parsePytestJSON(data []byte) (ParseResult, error) {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return ParseResult{}, fmt.Errorf("empty pytest-json output")
	}
	var report pytestReport
	if err := json.Unmarshal([]byte(trimmed), &report); err != nil {
		return ParseResult{}, fmt.Errorf("parse pytest-json: %w", err)
	}
	if report.Summary == nil {
		return ParseResult{}, fmt.Errorf("pytest-json missing required 'summary' object")
	}
	s := report.Summary
	if s.Passed < 0 || s.Failed < 0 || s.Error < 0 || s.Skipped < 0 {
		return ParseResult{}, fmt.Errorf("pytest-json contains negative test counts")
	}
	failed := s.Failed + s.Error
	return buildFractionResult(s.Passed, failed, s.Skipped), nil
}

func buildFractionResult(passed, failed, skipped int) ParseResult {
	// Include skipped tests in the denominator so skipping tests can never inflate score to 1.0.
	total := passed + failed + skipped
	score := 0.0
	if total > 0 {
		score = float64(passed) / float64(total)
	}
	return ParseResult{
		Passed:  passed,
		Failed:  failed,
		Skipped: skipped,
		Total:   total,
		Score:   clamp01(score),
	}
}

func clamp01(v float64) float64 {
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if math.IsInf(v, 1) || v > 1 {
		return 1
	}
	return v
}
