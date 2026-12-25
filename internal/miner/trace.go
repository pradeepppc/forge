package miner

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const defaultMaxBytesPerFile = 64 * 1024 // 64 KiB per traced file sent to proposer

var nonSlugRe = regexp.MustCompile(`[^a-z0-9_-]+`)

// Span represents a single traced execution point across a multi-repo system.
type Span struct {
	TraceID   string `json:"trace_id"`
	Service   string `json:"service"`
	Repo      string `json:"repo"`
	Operation string `json:"operation"`
	File      string `json:"file,omitempty"`
	Function  string `json:"function,omitempty"`
	Line      int    `json:"line,omitempty"`
}

// FeatureSlice is a cross-repo code slice discovered by tracing an E2E test at HEAD.
type FeatureSlice struct {
	ID          string              `json:"id"`
	E2ETestName string              `json:"e2e_test_name"`
	Spans       []Span              `json:"spans"`
	RepoFiles   map[string][]string `json:"repo_files"`
}

// OTLP JSON wire structures (subset of OpenTelemetry Trace Export JSON).
type otlpExport struct {
	ResourceSpans []struct {
		Resource struct {
			Attributes []otlpKV `json:"attributes"`
		} `json:"resource"`
		ScopeSpans []struct {
			Spans []struct {
				TraceID    string   `json:"traceId"`
				Name       string   `json:"name"`
				Attributes []otlpKV `json:"attributes"`
			} `json:"spans"`
		} `json:"scopeSpans"`
	} `json:"resourceSpans"`
}

type otlpKV struct {
	Key   string `json:"key"`
	Value struct {
		StringValue string `json:"stringValue"`
		IntValue    any    `json:"intValue"`
	} `json:"value"`
}

// ParseOTLPJSON parses an OpenTelemetry JSON trace export into grouped cross-repo FeatureSlices.
// serviceToRepo maps OTel `service.name` -> declared repo name in world.toml.
func ParseOTLPJSON(data []byte, serviceToRepo map[string]string) ([]FeatureSlice, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, fmt.Errorf("empty OTLP trace input")
	}
	var exp otlpExport
	if err := json.Unmarshal(data, &exp); err != nil {
		return nil, fmt.Errorf("parse OTLP JSON: %w", err)
	}

	byTrace := make(map[string]*FeatureSlice)
	hasExplicitName := make(map[string]bool)
	fileSets := make(map[string]map[string]map[string]struct{}) // traceID -> repo -> set(file)

	for _, rs := range exp.ResourceSpans {
		svcName := findAttrString(rs.Resource.Attributes, "service.name")
		if svcName == "" {
			continue
		}
		repoName := svcName
		if mapped, ok := serviceToRepo[svcName]; ok && mapped != "" {
			repoName = mapped
		}

		for _, ss := range rs.ScopeSpans {
			for _, sp := range ss.Spans {
				traceID := strings.TrimSpace(sp.TraceID)
				if traceID == "" {
					continue
				}
				testName := findAttrString(sp.Attributes, "forge.e2e_test")
				if testName == "" {
					testName = findAttrString(rs.Resource.Attributes, "forge.e2e_test")
				}
				filePath := sanitizeRelFilePath(findAttrString(sp.Attributes, "code.filepath"))
				fnName := findAttrString(sp.Attributes, "code.function")
				lineNo := findAttrInt(sp.Attributes, "code.lineno")

				slice, exists := byTrace[traceID]
				if !exists {
					name := testName
					if name != "" {
						hasExplicitName[traceID] = true
					} else {
						name = "trace-" + traceID[:min(12, len(traceID))]
					}
					id := sanitizeSlug(name)
					if id == "" {
						id = sanitizeSlug("trace-" + traceID[:min(12, len(traceID))])
					}
					slice = &FeatureSlice{
						ID:          id,
						E2ETestName: name,
						RepoFiles:   make(map[string][]string),
					}
					byTrace[traceID] = slice
					fileSets[traceID] = make(map[string]map[string]struct{})
				} else if testName != "" && !hasExplicitName[traceID] {
					hasExplicitName[traceID] = true
					slice.E2ETestName = testName
					if id := sanitizeSlug(testName); id != "" {
						slice.ID = id
					}
				}

				slice.Spans = append(slice.Spans, Span{
					TraceID:   traceID,
					Service:   svcName,
					Repo:      repoName,
					Operation: sp.Name,
					File:      filePath,
					Function:  fnName,
					Line:      lineNo,
				})

				if filePath != "" {
					if fileSets[traceID][repoName] == nil {
						fileSets[traceID][repoName] = make(map[string]struct{})
					}
					fileSets[traceID][repoName][filePath] = struct{}{}
				}
			}
		}
	}

	if len(byTrace) == 0 {
		return nil, fmt.Errorf("no valid spans found in OTLP trace")
	}

	traceIDs := make([]string, 0, len(byTrace))
	for id := range byTrace {
		traceIDs = append(traceIDs, id)
	}
	sort.Strings(traceIDs)

	seenSliceIDs := make(map[string]int, len(traceIDs))
	slices := make([]FeatureSlice, 0, len(traceIDs))
	for _, tid := range traceIDs {
		s := byTrace[tid]
		if count := seenSliceIDs[s.ID]; count > 0 {
			shortTID := sanitizeSlug(tid[:min(8, len(tid))])
			s.ID = sanitizeSlug(s.ID + "-" + shortTID)
		}
		seenSliceIDs[s.ID]++

		for repo, fset := range fileSets[tid] {
			files := make([]string, 0, len(fset))
			for f := range fset {
				files = append(files, f)
			}
			sort.Strings(files)
			s.RepoFiles[repo] = files
		}
		slices = append(slices, *s)
	}
	return slices, nil
}

// ReadSliceContext safely reads traced files from local repoDirs (rejecting symlink escapes and '..'),
// using bounded reads capped at maxBytesPerFile bytes so large files never OOM the miner.
func ReadSliceContext(slice FeatureSlice, repoDirs map[string]string, maxBytesPerFile int) (map[string]map[string]string, error) {
	if maxBytesPerFile <= 0 {
		maxBytesPerFile = defaultMaxBytesPerFile
	}
	result := make(map[string]map[string]string)

	for repo, files := range slice.RepoFiles {
		rootDir, ok := repoDirs[repo]
		if !ok || strings.TrimSpace(rootDir) == "" {
			continue
		}
		realRoot, err := filepath.EvalSymlinks(rootDir)
		if err != nil {
			return nil, fmt.Errorf("resolve repo dir %s (%s): %w", repo, rootDir, err)
		}

		repoContents := make(map[string]string)
		for _, relFile := range files {
			cleanRel := sanitizeRelFilePath(relFile)
			if cleanRel == "" {
				continue
			}
			fullPath := filepath.Join(realRoot, filepath.FromSlash(cleanRel))
			realFile, err := filepath.EvalSymlinks(fullPath)
			if err != nil {
				continue // skip missing traced files gracefully
			}
			relCheck, err := filepath.Rel(realRoot, realFile)
			if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
				continue // block symlink escapes outside the repo
			}
			info, err := os.Stat(realFile)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			data, err := readBoundedFile(realFile, maxBytesPerFile)
			if err != nil {
				continue
			}
			repoContents[cleanRel] = data
		}
		if len(repoContents) > 0 {
			result[repo] = repoContents
		}
	}
	return result, nil
}

func readBoundedFile(path string, maxBytes int) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxBytes {
		return string(data[:maxBytes]) + "\n... [truncated]", nil
	}
	return string(data), nil
}

func findAttrString(attrs []otlpKV, key string) string {
	for _, a := range attrs {
		if a.Key == key {
			return strings.TrimSpace(a.Value.StringValue)
		}
	}
	return ""
}

func findAttrInt(attrs []otlpKV, key string) int {
	for _, a := range attrs {
		if a.Key == key {
			switch v := a.Value.IntValue.(type) {
			case float64:
				return int(v)
			case int:
				return v
			case string:
				var n int
				_, _ = fmt.Sscanf(v, "%d", &n)
				return n
			}
		}
	}
	return 0
}

func sanitizeRelFilePath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if p == "" || strings.HasPrefix(p, "/") {
		return ""
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return ""
		}
	}
	clean := path.Clean(p)
	if clean == "." || clean == "" {
		return ""
	}
	return clean
}

// sanitizeSlug normalizes raw into a valid WorldSpec ID matching [a-z0-9][a-z0-9_-]{1,63},
// or returns "" if raw contains no alphanumeric characters.
func sanitizeSlug(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = nonSlugRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-_")
	if s == "" {
		return ""
	}
	if len(s) > 60 {
		s = strings.TrimRight(s[:60], "-_")
	}
	if s == "" {
		return ""
	}
	if len(s) < 2 {
		s = "world-" + s
	}
	return s
}
