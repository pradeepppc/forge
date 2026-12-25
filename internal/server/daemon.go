package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pradeepppc/forge/internal/curriculum"
	"github.com/pradeepppc/forge/internal/sandbox"
	"github.com/pradeepppc/forge/internal/verifier"
	"github.com/pradeepppc/forge/internal/world"
)

const (
	maxRequestBodyBytes = 4 * 1024 * 1024 // 4 MiB
	maxForkGroupSize    = 128
	maxBatchSize        = 256
	maxUnixSocketLen    = 103 // macOS sun_path is 104 bytes including NUL terminator
	defaultShutdownWait = 30 * time.Second
)

type activeEnv struct {
	envID string
	world *world.LoadedWorld
	inst  sandbox.Instance
}

// Daemon serves the Forge RL EnvPool API over HTTP/JSON on a Unix domain socket.
type Daemon struct {
	Scheduler     *curriculum.Scheduler
	Backend       sandbox.Backend
	Verifier      *verifier.Verifier
	BaseStartOpts sandbox.StartOptions
	MaxActiveEnvs int // default 256
	// OnReady is optionally invoked right after net.Listen succeeds in ServeUnix.
	OnReady func(socketPath string)

	mu          sync.Mutex
	envs        map[string]*activeEnv
	pendingEnvs int
	closed      bool
	httpServer  *http.Server
	socketPath  string
	idSeq       atomic.Uint64
}

// NewDaemon initializes a Forge Daemon ready to serve via Handler() or ServeUnix().
func NewDaemon(sched *curriculum.Scheduler, backend sandbox.Backend, ver *verifier.Verifier, baseOpts sandbox.StartOptions) *Daemon {
	return &Daemon{
		Scheduler:     sched,
		Backend:       backend,
		Verifier:      ver,
		BaseStartOpts: baseOpts,
		MaxActiveEnvs: 256,
		envs:          make(map[string]*activeEnv),
	}
}

// Handler returns the HTTP handler exposing all /v1/* EnvPool endpoints.
func (d *Daemon) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/health", d.handleHealth)
	mux.HandleFunc("/v1/curriculum/stats", d.handleCurriculumStats)
	mux.HandleFunc("/v1/envs/sample_and_fork", d.handleSampleAndFork)
	mux.HandleFunc("/v1/envs/step_batch", d.handleStepBatch)
	mux.HandleFunc("/v1/envs/verify_batch", d.handleVerifyBatch)
	mux.HandleFunc("/v1/envs/destroy", d.handleDestroy)
	return mux
}

// ServeUnix binds a Unix domain socket (mode 0600) and blocks until ctx is cancelled or the server fails.
func (d *Daemon) ServeUnix(ctx context.Context, socketPath string) error {
	if strings.TrimSpace(socketPath) == "" {
		return fmt.Errorf("socketPath is required")
	}
	if len(socketPath) > maxUnixSocketLen {
		return fmt.Errorf("socketPath %q exceeds Unix socket length limit (%d bytes)", socketPath, maxUnixSocketLen)
	}
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o755); err != nil {
		return fmt.Errorf("create socket parent dir: %w", err)
	}
	// Remove stale socket file if present (never overwrite non-socket files or symlinks).
	if info, err := os.Lstat(socketPath); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("refusing to overwrite non-socket file %s", socketPath)
		}
		if err := os.Remove(socketPath); err != nil {
			return fmt.Errorf("remove stale socket %s: %w", socketPath, err)
		}
	}

	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return fmt.Errorf("listen unix %s: %w", socketPath, err)
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		ln.Close()
		_ = os.Remove(socketPath)
		return fmt.Errorf("chmod socket %s: %w", socketPath, err)
	}

	srv := &http.Server{
		Handler:           d.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	d.mu.Lock()
	d.httpServer = srv
	d.socketPath = socketPath
	d.mu.Unlock()

	if d.OnReady != nil {
		d.OnReady(socketPath)
	}

	errCh := make(chan error, 1)
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), defaultShutdownWait)
		defer cancel()
		_ = d.Close(shutCtx)
		return <-errCh
	case err := <-errCh:
		shutCtx, cancel := context.WithTimeout(context.Background(), defaultShutdownWait)
		defer cancel()
		_ = d.Close(shutCtx)
		return err
	}
}

// Close marks the daemon closed, drains in-flight HTTP handlers via Shutdown first,
// then destroys all active sandboxes and removes the Unix socket.
func (d *Daemon) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	d.mu.Lock()
	d.closed = true
	srv := d.httpServer
	sock := d.socketPath
	d.socketPath = ""
	d.mu.Unlock()

	var errs []error
	if srv != nil {
		if err := srv.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}

	// Drain d.envs AFTER srv.Shutdown so no in-flight handler can insert new sandboxes afterward.
	d.mu.Lock()
	toDestroy := make([]*activeEnv, 0, len(d.envs))
	for id, env := range d.envs {
		toDestroy = append(toDestroy, env)
		delete(d.envs, id)
	}
	d.mu.Unlock()

	for _, env := range toDestroy {
		if err := env.inst.Destroy(ctx); err != nil {
			errs = append(errs, fmt.Errorf("destroy env %s: %w", env.envID, err))
		}
	}
	if sock != "" {
		_ = os.Remove(sock)
	}
	return errors.Join(errs...)
}

func (d *Daemon) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	if d.Scheduler == nil {
		writeError(w, http.StatusServiceUnavailable, "daemon scheduler not configured")
		return
	}
	d.mu.Lock()
	active := len(d.envs)
	pending := d.pendingEnvs
	d.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"status":        "ok",
		"worlds":        d.Scheduler.Len(),
		"unlocked_tier": d.Scheduler.UnlockedTier(),
		"active_envs":   active,
		"pending_envs":  pending,
	})
}

func (d *Daemon) handleCurriculumStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	if d.Scheduler == nil {
		writeError(w, http.StatusServiceUnavailable, "daemon scheduler not configured")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"unlocked_tier": d.Scheduler.UnlockedTier(),
		"worlds":        d.Scheduler.Stats(),
	})
}

type sampleAndForkReq struct {
	GroupSize int    `json:"group_size"`
	WorldID   string `json:"world_id,omitempty"`
}

type envHandleDTO struct {
	EnvID     string `json:"env_id"`
	RolloutID string `json:"rollout_id"`
}

func (d *Daemon) handleSampleAndFork(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	if d.Scheduler == nil || d.Backend == nil {
		writeError(w, http.StatusServiceUnavailable, "daemon backend or scheduler not configured")
		return
	}
	var req sampleAndForkReq
	if err := decodeJSON(r.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.GroupSize <= 0 || req.GroupSize > maxForkGroupSize {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("group_size must be in [1, %d]", maxForkGroupSize))
		return
	}

	var targetWorld *world.LoadedWorld
	if strings.TrimSpace(req.WorldID) != "" {
		lw, ok := d.Scheduler.Get(req.WorldID)
		if !ok {
			writeError(w, http.StatusNotFound, fmt.Sprintf("unknown world_id %q", req.WorldID))
			return
		}
		targetWorld = lw
	} else {
		targetWorld = d.Scheduler.Sample()
	}

	maxActive := d.MaxActiveEnvs
	if maxActive <= 0 {
		maxActive = 256
	}

	// Atomically reserve capacity under d.mu to prevent TOCTOU races on MaxActiveEnvs.
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		writeError(w, http.StatusServiceUnavailable, "daemon is shutting down")
		return
	}
	if len(d.envs)+d.pendingEnvs+req.GroupSize > maxActive {
		d.mu.Unlock()
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf("active env limit (%d) exceeded", maxActive))
		return
	}
	d.pendingEnvs += req.GroupSize
	d.mu.Unlock()

	reserved := req.GroupSize
	defer func() {
		if reserved > 0 {
			d.mu.Lock()
			d.pendingEnvs -= reserved
			d.mu.Unlock()
		}
	}()

	opts := d.BaseStartOpts
	opts.RepoSourceDirs = maps.Clone(d.BaseStartOpts.RepoSourceDirs)
	opts.World = targetWorld
	opts.RolloutID = ""
	opts.MountTestsReadOnly = false // Agent rollouts NEVER see /tests

	insts, err := d.Backend.Fork(r.Context(), opts, req.GroupSize)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("fork sandboxes: %v", err))
		return
	}

	handles := make([]envHandleDTO, 0, len(insts))
	d.mu.Lock()
	d.pendingEnvs -= reserved
	reserved = 0
	if d.closed {
		d.mu.Unlock()
		dCtx, cancel := context.WithTimeout(context.Background(), defaultShutdownWait)
		defer cancel()
		for _, inst := range insts {
			_ = inst.Destroy(dCtx)
		}
		writeError(w, http.StatusServiceUnavailable, "daemon is shutting down")
		return
	}
	for _, inst := range insts {
		envID := d.nextUniqueEnvIDLocked()
		d.envs[envID] = &activeEnv{
			envID: envID,
			world: targetWorld,
			inst:  inst,
		}
		handles = append(handles, envHandleDTO{
			EnvID:     envID,
			RolloutID: inst.ID(),
		})
	}
	d.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"world_id":    targetWorld.Spec.World.ID,
		"instruction": targetWorld.Instruction,
		"envs":        handles,
	})
}

type stepItemReq struct {
	EnvID      string            `json:"env_id"`
	Command    string            `json:"command"`
	WorkDir    string            `json:"work_dir,omitempty"`
	TimeoutSec int               `json:"timeout_sec,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
}

type stepBatchReq struct {
	Steps []stepItemReq `json:"steps"`
}

type stepItemResp struct {
	EnvID           string `json:"env_id"`
	ExitCode        int    `json:"exit_code"`
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	StdoutTruncated bool   `json:"stdout_truncated,omitempty"`
	StderrTruncated bool   `json:"stderr_truncated,omitempty"`
	TimedOut        bool   `json:"timed_out,omitempty"`
	DurationMs      int64  `json:"duration_ms"`
	Error           string `json:"error,omitempty"`
}

func (d *Daemon) handleStepBatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var req stepBatchReq
	if err := decodeJSON(r.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.Steps) == 0 || len(req.Steps) > maxBatchSize {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("steps count must be in [1, %d]", maxBatchSize))
		return
	}

	results := make([]stepItemResp, len(req.Steps))
	var wg sync.WaitGroup

	for i, st := range req.Steps {
		d.mu.Lock()
		env, ok := d.envs[st.EnvID]
		d.mu.Unlock()
		if !ok {
			results[i] = stepItemResp{EnvID: st.EnvID, Error: fmt.Sprintf("unknown env_id %q", st.EnvID)}
			continue
		}

		wg.Add(1)
		go func(idx int, item stepItemReq, ae *activeEnv) {
			defer wg.Done()
			timeout := 60 * time.Second
			if item.TimeoutSec > 0 {
				timeout = time.Duration(item.TimeoutSec) * time.Second
			}
			res, err := ae.inst.Exec(r.Context(), item.Command, sandbox.ExecOptions{
				WorkDir: item.WorkDir,
				Env:     item.Env,
				Timeout: timeout,
			})
			out := stepItemResp{
				EnvID:           item.EnvID,
				ExitCode:        res.ExitCode,
				Stdout:          string(res.Stdout),
				Stderr:          string(res.Stderr),
				StdoutTruncated: res.StdoutTruncated,
				StderrTruncated: res.StderrTruncated,
				TimedOut:        res.TimedOut,
				DurationMs:      res.DurationMs,
			}
			if err != nil {
				out.Error = err.Error()
			}
			results[idx] = out
		}(i, st, env)
	}
	wg.Wait()

	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

type verifyBatchReq struct {
	EnvIDs           []string `json:"env_ids"`
	RecordCurriculum *bool    `json:"record_curriculum,omitempty"`
	Destroy          *bool    `json:"destroy,omitempty"`
}

type verifyItemResp struct {
	EnvID       string               `json:"env_id"`
	WorldID     string               `json:"world_id,omitempty"`
	Score       float64              `json:"score"`
	AllPassed   bool                 `json:"all_passed"`
	DeployOK    bool                 `json:"deploy_ok"`
	DeployError string               `json:"deploy_error,omitempty"`
	PatchError  string               `json:"patch_error,omitempty"`
	Stages      []world.StageOutcome `json:"stages,omitempty"`
	Error       string               `json:"error,omitempty"`
}

func (d *Daemon) handleVerifyBatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	if d.Verifier == nil {
		writeError(w, http.StatusServiceUnavailable, "daemon verifier not configured")
		return
	}
	var req verifyBatchReq
	if err := decodeJSON(r.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.EnvIDs) == 0 || len(req.EnvIDs) > maxBatchSize {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("env_ids count must be in [1, %d]", maxBatchSize))
		return
	}
	seen := make(map[string]struct{}, len(req.EnvIDs))
	for _, id := range req.EnvIDs {
		if _, dup := seen[id]; dup {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("duplicate env_id %q in verify_batch", id))
			return
		}
		seen[id] = struct{}{}
	}

	recordCurr := true
	if req.RecordCurriculum != nil {
		recordCurr = *req.RecordCurriculum
	}
	destroyAfter := true
	if req.Destroy != nil {
		destroyAfter = *req.Destroy
	}

	results := make([]verifyItemResp, len(req.EnvIDs))
	var wg sync.WaitGroup

	for i, envID := range req.EnvIDs {
		d.mu.Lock()
		env, ok := d.envs[envID]
		if ok && destroyAfter {
			delete(d.envs, envID)
		}
		d.mu.Unlock()

		if !ok {
			results[i] = verifyItemResp{EnvID: envID, Error: fmt.Sprintf("unknown env_id %q", envID)}
			continue
		}

		wg.Add(1)
		go func(idx int, ae *activeEnv) {
			defer wg.Done()
			if destroyAfter {
				defer func() {
					dCtx, cancel := context.WithTimeout(context.Background(), defaultShutdownWait)
					defer cancel()
					_ = ae.inst.Destroy(dCtx)
				}()
			}
			vRes, err := d.Verifier.VerifyAgentInstance(r.Context(), ae.world, ae.inst)
			if err != nil {
				results[idx] = verifyItemResp{
					EnvID:   ae.envID,
					WorldID: ae.world.Spec.World.ID,
					Error:   err.Error(),
				}
				return
			}
			if recordCurr && d.Scheduler != nil {
				_ = d.Scheduler.RecordOutcome(ae.world.Spec.World.ID, vRes.Reward.TotalScore, vRes.Reward.AllPassed)
			}
			results[idx] = verifyItemResp{
				EnvID:       ae.envID,
				WorldID:     ae.world.Spec.World.ID,
				Score:       vRes.Reward.TotalScore,
				AllPassed:   vRes.Reward.AllPassed,
				DeployOK:    vRes.DeployOK,
				DeployError: vRes.DeployError,
				PatchError:  vRes.PatchError,
				Stages:      vRes.Reward.Stages,
			}
		}(i, env)
	}
	wg.Wait()

	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

type destroyReq struct {
	EnvIDs []string `json:"env_ids"`
}

func (d *Daemon) handleDestroy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var req destroyReq
	if err := decodeJSON(r.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.EnvIDs) > maxBatchSize {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("env_ids count must be <= %d", maxBatchSize))
		return
	}

	destroyed := 0
	errs := make([]string, 0)
	for _, id := range req.EnvIDs {
		d.mu.Lock()
		env, ok := d.envs[id]
		if ok {
			delete(d.envs, id)
		}
		d.mu.Unlock()
		if !ok {
			continue
		}
		dCtx, cancel := context.WithTimeout(context.Background(), defaultShutdownWait)
		err := env.inst.Destroy(dCtx)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", id, err))
		} else {
			destroyed++
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"destroyed": destroyed,
		"errors":    errs,
	})
}

// LoadWorldsFromDir loads either a single world directory (containing world.toml)
// or all immediate subdirectories under worldsDir that contain a valid world.toml.
func LoadWorldsFromDir(worldsDir string) ([]*world.LoadedWorld, error) {
	if _, err := os.Stat(filepath.Join(worldsDir, "world.toml")); err == nil {
		lw, err := world.LoadDir(worldsDir)
		if err != nil {
			return nil, fmt.Errorf("load world %s: %w", worldsDir, err)
		}
		return []*world.LoadedWorld{lw}, nil
	}
	entries, err := os.ReadDir(worldsDir)
	if err != nil {
		return nil, fmt.Errorf("read worlds dir %s: %w", worldsDir, err)
	}
	var loaded []*world.LoadedWorld
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		sub := filepath.Join(worldsDir, entry.Name())
		if _, err := os.Stat(filepath.Join(sub, "world.toml")); os.IsNotExist(err) {
			continue
		}
		lw, err := world.LoadDir(sub)
		if err != nil {
			return nil, fmt.Errorf("load world %s: %w", entry.Name(), err)
		}
		loaded = append(loaded, lw)
	}
	if len(loaded) == 0 {
		return nil, fmt.Errorf("no valid world directories found under %s", worldsDir)
	}
	return loaded, nil
}

func (d *Daemon) nextUniqueEnvIDLocked() string {
	for {
		var b [12]byte
		seq := d.idSeq.Add(1)
		if _, err := rand.Read(b[:]); err != nil {
			id := fmt.Sprintf("env-seq-%d", seq)
			if _, exists := d.envs[id]; !exists {
				return id
			}
			continue
		}
		id := "env-" + hex.EncodeToString(b[:])
		if _, exists := d.envs[id]; !exists {
			return id
		}
	}
}

func decodeJSON(body io.Reader, dst any) error {
	data, err := io.ReadAll(io.LimitReader(body, maxRequestBodyBytes+1))
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if len(data) > maxRequestBodyBytes {
		return fmt.Errorf("request body exceeds %d bytes", maxRequestBodyBytes)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
