package miner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	defaultLLMTimeout   = 90 * time.Second
	maxLLMResponseBytes = 4 * 1024 * 1024 // 4 MiB
)

// ProposalRequest provides the traced cross-repo slice and code context to an offline LLM proposer.
type ProposalRequest struct {
	Slice       FeatureSlice
	RepoFiles   map[string]map[string]string // repo -> relpath -> file contents
	MaxProposed int
}

// ProposedTask is a candidate RL world proposed offline by an LLM.
// For healthy HEAD repos, provide FaultEdits (exact search/replace edits that break HEAD);
// Forge materializes FaultPatches and guaranteed-valid OraclePatches via real `git diff`.
// VerificationTier is intentionally controlled by the host BaseWorldSpec (not untrusted LLM JSON).
type ProposedTask struct {
	ID            string            `json:"id"`
	Title         string            `json:"title"`
	InstructionMD string            `json:"instruction_md"`
	FaultEdits    []FaultEdit       `json:"fault_edits,omitempty"`
	OraclePatches map[string]string `json:"oracle_patches,omitempty"`
}

// Proposer generates candidate RL tasks offline from a traced cross-repo FeatureSlice.
type Proposer interface {
	Propose(ctx context.Context, req ProposalRequest) ([]ProposedTask, error)
}

// OpenAICompatibleProposer calls any OpenAI-compatible /chat/completions endpoint
// (OpenAI, Gemini OpenAI-compat, Anthropic proxy, vLLM, SGLang, Ollama).
type OpenAICompatibleProposer struct {
	BaseURL    string
	APIKey     string
	Model      string
	HTTPClient *http.Client
}

type chatCompletionReq struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatCompletionResp struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type proposalEnvelope struct {
	Tasks []ProposedTask `json:"tasks"`
}

// Propose sends the traced cross-repo slice to the configured LLM endpoint and parses candidate tasks.
func (p *OpenAICompatibleProposer) Propose(ctx context.Context, req ProposalRequest) ([]ProposedTask, error) {
	baseURL := strings.TrimSpace(p.BaseURL)
	if baseURL == "" {
		return nil, fmt.Errorf("proposer BaseURL is required")
	}
	parsedURL, err := url.Parse(baseURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return nil, fmt.Errorf("proposer BaseURL %q must be a valid http/https URL", baseURL)
	}
	if strings.TrimSpace(p.Model) == "" {
		return nil, fmt.Errorf("proposer Model is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	maxProposed := req.MaxProposed
	if maxProposed <= 0 {
		maxProposed = 2
	}

	body := chatCompletionReq{
		Model: p.Model,
		Messages: []chatMessage{
			{Role: "system", Content: proposerSystemPrompt},
			{Role: "user", Content: buildProposerUserPrompt(req, maxProposed)},
		},
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal proposer request: %w", err)
	}

	endpoint := strings.TrimRight(baseURL, "/") + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build proposer http request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if p.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.APIKey)
	}

	client := p.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultLLMTimeout}
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("call proposer endpoint: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxLLMResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read proposer response: %w", err)
	}
	if len(respBytes) > maxLLMResponseBytes {
		return nil, fmt.Errorf("proposer response exceeded max size of %d bytes", maxLLMResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("proposer endpoint returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var parsed chatCompletionResp
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return nil, fmt.Errorf("decode proposer response: %w", err)
	}
	if parsed.Error != nil {
		return nil, fmt.Errorf("proposer API error: %s", parsed.Error.Message)
	}
	if len(parsed.Choices) == 0 {
		return nil, fmt.Errorf("proposer returned no choices")
	}

	env, err := decodeProposalEnvelope(parsed.Choices[0].Message.Content)
	if err != nil {
		return nil, fmt.Errorf("decode proposed tasks JSON: %w", err)
	}

	valid := make([]ProposedTask, 0, min(len(env.Tasks), maxProposed))
	for _, t := range env.Tasks {
		if len(valid) >= maxProposed {
			break
		}
		t.ID = sanitizeSlug(t.ID)
		t.InstructionMD = strings.TrimSpace(t.InstructionMD)
		cleanPatches := make(map[string]string, len(t.OraclePatches))
		for repo, diff := range t.OraclePatches {
			if strings.TrimSpace(diff) != "" {
				cleanPatches[repo] = diff
			}
		}
		if t.ID == "" || t.InstructionMD == "" || (len(cleanPatches) == 0 && len(t.FaultEdits) == 0) {
			continue
		}
		t.OraclePatches = cleanPatches
		valid = append(valid, t)
	}
	return valid, nil
}

func decodeProposalEnvelope(raw string) (proposalEnvelope, error) {
	trimmed := strings.TrimSpace(raw)
	var env proposalEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err == nil {
		return env, nil
	}

	// Fallback 1: extract fenced ```json ... ``` or ``` ... ``` block (even with surrounding prose).
	if extracted, ok := extractJSONFromFence(trimmed); ok {
		if err := json.Unmarshal([]byte(extracted), &env); err == nil {
			return env, nil
		}
	}

	// Fallback 2: extract outermost {...} object.
	start := strings.IndexByte(trimmed, '{')
	end := strings.LastIndexByte(trimmed, '}')
	if start >= 0 && end > start {
		if err := json.Unmarshal([]byte(trimmed[start:end+1]), &env); err == nil {
			return env, nil
		}
	}

	return proposalEnvelope{}, fmt.Errorf("could not extract valid JSON object from proposer output")
}

func extractJSONFromFence(s string) (string, bool) {
	openIdx := strings.Index(s, "```")
	if openIdx < 0 {
		return "", false
	}
	rest := s[openIdx+3:]
	// Strip optional language tag (e.g. "json\n" or "json ").
	if strings.HasPrefix(rest, "json") {
		rest = rest[4:]
	}
	rest = strings.TrimLeft(rest, " \t\r\n")
	closeIdx := strings.Index(rest, "```")
	if closeIdx < 0 {
		return "", false
	}
	return strings.TrimSpace(rest[:closeIdx]), true
}

const proposerSystemPrompt = `You are an offline RL environment task designer for Forge.
Given a traced cross-repo execution slice from a real passing E2E test at HEAD, propose realistic software engineering tasks by injecting subtle, realistic bugs or coherent feature ablations across the traced repos.
Rules:
1. Output exact search-and-replace fault_edits (repo, file, old, new) that break HEAD in a realistic way while keeping the project compilable (or cleanly ablating a feature). Do NOT write raw unified diffs.
2. Each "old" snippet must appear verbatim and uniquely in the provided source file.
3. Write instruction_md like a real engineering ticket (user-visible symptoms, API contract, acceptance criteria) WITHOUT leaking exact file/line answers.
4. Return ONLY valid JSON matching:
{"tasks":[{"id":"slug","title":"...","instruction_md":"...","fault_edits":[{"repo":"repo-name","file":"rel/path.go","old":"exact snippet","new":"broken snippet"}]}]}`

func buildProposerUserPrompt(req ProposalRequest, maxProposed int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "E2E Test: %s\n", req.Slice.E2ETestName)
	fmt.Fprintf(&sb, "Propose up to %d realistic cross-repo tasks.\n\nTraced Call Chain:\n", maxProposed)
	for _, sp := range req.Slice.Spans {
		fmt.Fprintf(&sb, "- [%s / repo=%s] %s (%s:%d %s)\n", sp.Service, sp.Repo, sp.Operation, sp.File, sp.Line, sp.Function)
	}

	repos := make([]string, 0, len(req.RepoFiles))
	for r := range req.RepoFiles {
		repos = append(repos, r)
	}
	sort.Strings(repos)

	sb.WriteString("\nTraced Source Files:\n")
	for _, repo := range repos {
		files := make([]string, 0, len(req.RepoFiles[repo]))
		for f := range req.RepoFiles[repo] {
			files = append(files, f)
		}
		sort.Strings(files)
		for _, f := range files {
			fmt.Fprintf(&sb, "\n=== %s/%s ===\n%s\n", repo, f, req.RepoFiles[repo][f])
		}
	}
	return sb.String()
}
