package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pradeepppc/forge/internal/curriculum"
	"github.com/pradeepppc/forge/internal/sandbox"
	"github.com/pradeepppc/forge/internal/verifier"
)

type stubInstance struct {
	id        string
	mu        sync.Mutex
	solved    bool
	destroyed bool
}

func (s *stubInstance) ID() string { return s.id }

func (s *stubInstance) Exec(_ context.Context, cmd string, _ sandbox.ExecOptions) (sandbox.ExecResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.Contains(cmd, "fix-bug") {
		s.solved = true
		return sandbox.ExecResult{ExitCode: 0, Stdout: []byte("fixed\n")}, nil
	}
	if strings.Contains(cmd, "run-tests") {
		if s.solved {
			return sandbox.ExecResult{ExitCode: 0, Stdout: []byte("{\"Action\":\"pass\",\"Package\":\"p\",\"Test\":\"T1\"}\n")}, nil
		}
		return sandbox.ExecResult{ExitCode: 1, Stdout: []byte("{\"Action\":\"fail\",\"Package\":\"p\",\"Test\":\"T1\"}\n")}, nil
	}
	return sandbox.ExecResult{ExitCode: 0, Stdout: []byte("ok\n")}, nil
}

func (s *stubInstance) ExtractDiffs(_ context.Context) ([]sandbox.RepoPatch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.solved {
		return []sandbox.RepoPatch{{RepoName: "app", Mount: "/workspace/app", Diff: []byte("solved")}}, nil
	}
	return []sandbox.RepoPatch{{RepoName: "app", Mount: "/workspace/app"}}, nil
}

func (s *stubInstance) ApplyPatches(_ context.Context, patches []sandbox.RepoPatch) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range patches {
		if string(p.Diff) == "solved" {
			s.solved = true
		}
	}
	return nil
}

func (s *stubInstance) Destroy(_ context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.destroyed = true
	return nil
}

type stubBackend struct {
	mu        sync.Mutex
	created   []*stubInstance
	forkDelay time.Duration
}

func (b *stubBackend) Start(_ context.Context, _ sandbox.StartOptions) (sandbox.Instance, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	inst := &stubInstance{id: fmt.Sprintf("r-%d", len(b.created))}
	b.created = append(b.created, inst)
	return inst, nil
}

func (b *stubBackend) Fork(ctx context.Context, opts sandbox.StartOptions, count int) ([]sandbox.Instance, error) {
	if b.forkDelay > 0 {
		time.Sleep(b.forkDelay)
	}
	out := make([]sandbox.Instance, 0, count)
	for i := 0; i < count; i++ {
		inst, err := b.Start(ctx, opts)
		if err != nil {
			return nil, err
		}
		out = append(out, inst)
	}
	return out, nil
}

func makeTestScheduler(t *testing.T) *curriculum.Scheduler {
	t.Helper()
	worldsDir := t.TempDir()
	wDir := filepath.Join(worldsDir, "demo-world")
	if err := os.MkdirAll(filepath.Join(wDir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	tomlBody := `
[world]
id = "demo-world"
version = 1
tier = 1
verification_tier = "gold"
timeout_sec = 60

[[repos]]
name = "app"
mount = "/workspace/app"
base_commit = "abc123"

[[verifier.stages]]
name = "unit"
cmd = "run-tests"
parser = "go-test-json"
weight = 1.0
`
	if err := os.WriteFile(filepath.Join(wDir, "world.toml"), []byte(tomlBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wDir, "instruction.md"), []byte("Fix the bug."), 0o644); err != nil {
		t.Fatal(err)
	}
	worlds, err := LoadWorldsFromDir(worldsDir)
	if err != nil {
		t.Fatalf("LoadWorldsFromDir: %v", err)
	}
	sched, err := curriculum.New(worlds, curriculum.Config{})
	if err != nil {
		t.Fatalf("curriculum.New: %v", err)
	}
	return sched
}

func TestDaemon_FullGRPOLifecycle(t *testing.T) {
	sched := makeTestScheduler(t)
	backend := &stubBackend{}
	d := NewDaemon(sched, backend, verifier.New(backend), sandbox.StartOptions{})
	h := d.Handler()

	// 1. Health & curriculum stats
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("health status %d: %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/curriculum/stats", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("stats status %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Sample and fork group_size=2
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/envs/sample_and_fork", strings.NewReader(`{"group_size":2}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("sample_and_fork status %d: %s", rec.Code, rec.Body.String())
	}
	var forkResp struct {
		WorldID string         `json:"world_id"`
		Envs    []envHandleDTO `json:"envs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &forkResp); err != nil {
		t.Fatal(err)
	}
	if forkResp.WorldID != "demo-world" || len(forkResp.Envs) != 2 {
		t.Fatalf("unexpected fork response: %+v", forkResp)
	}

	// 3. Reject duplicate env_ids in verify_batch
	dupBody, _ := json.Marshal(verifyBatchReq{EnvIDs: []string{forkResp.Envs[0].EnvID, forkResp.Envs[0].EnvID}})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/envs/verify_batch", bytes.NewReader(dupBody)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on duplicate env_id, got %d", rec.Code)
	}

	// 4. Step batch: env 0 solves it, env 1 does nothing.
	stepBody, _ := json.Marshal(stepBatchReq{
		Steps: []stepItemReq{
			{EnvID: forkResp.Envs[0].EnvID, Command: "fix-bug"},
			{EnvID: forkResp.Envs[1].EnvID, Command: "echo noop"},
		},
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/envs/step_batch", bytes.NewReader(stepBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("step_batch status %d: %s", rec.Code, rec.Body.String())
	}

	// 5. Verify batch (records into curriculum and destroys sandboxes)
	verBody, _ := json.Marshal(verifyBatchReq{
		EnvIDs: []string{forkResp.Envs[0].EnvID, forkResp.Envs[1].EnvID},
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/envs/verify_batch", bytes.NewReader(verBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("verify_batch status %d: %s", rec.Code, rec.Body.String())
	}
	var verResp struct {
		Results []verifyItemResp `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &verResp); err != nil {
		t.Fatal(err)
	}
	if len(verResp.Results) != 2 || verResp.Results[0].Score != 1.0 || verResp.Results[1].Score != 0.0 {
		t.Fatalf("expected scores [1.0, 0.0], got: %+v", verResp.Results)
	}

	// 6. Verify curriculum recorded both attempts (1/2 = 0.5 -> in frontier)
	stats := sched.Stats()
	if stats[0].Attempts != 2 || stats[0].Solves != 1 || !stats[0].InFrontier {
		t.Fatalf("expected 1/2 in-frontier stats, got: %+v", stats[0])
	}

	if err := d.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestDaemon_MaxActiveEnvsConcurrentReservation(t *testing.T) {
	sched := makeTestScheduler(t)
	backend := &stubBackend{forkDelay: 20 * time.Millisecond}
	d := NewDaemon(sched, backend, verifier.New(backend), sandbox.StartOptions{})
	d.MaxActiveEnvs = 2
	h := d.Handler()

	var wg sync.WaitGroup
	codes := make([]int, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/envs/sample_and_fork", strings.NewReader(`{"group_size":2}`)))
			codes[idx] = rec.Code
		}(i)
	}
	wg.Wait()

	okCount, tooManyCount := 0, 0
	for _, c := range codes {
		if c == http.StatusOK {
			okCount++
		} else if c == http.StatusTooManyRequests {
			tooManyCount++
		}
	}
	if okCount != 1 || tooManyCount != 2 {
		t.Fatalf("expected exactly 1 OK and 2 429s under concurrent fork, got codes=%v", codes)
	}
	_ = d.Close(context.Background())
}

func TestDaemon_NilVerifierGuardAndDestroyEndpoint(t *testing.T) {
	sched := makeTestScheduler(t)
	backend := &stubBackend{}
	d := NewDaemon(sched, backend, nil, sandbox.StartOptions{})
	h := d.Handler()

	// Nil verifier must return 503 instead of panicking in goroutine.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/envs/verify_batch", strings.NewReader(`{"env_ids":["e1"]}`)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 with nil verifier, got %d", rec.Code)
	}

	// Fork 1 env and destroy it via /v1/envs/destroy.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/envs/sample_and_fork", strings.NewReader(`{"group_size":1}`)))
	var forkResp struct {
		Envs []envHandleDTO `json:"envs"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &forkResp)

	dBody, _ := json.Marshal(destroyReq{EnvIDs: []string{forkResp.Envs[0].EnvID}})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/envs/destroy", bytes.NewReader(dBody)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"destroyed":1`) {
		t.Fatalf("unexpected destroy response %d: %s", rec.Code, rec.Body.String())
	}
}
