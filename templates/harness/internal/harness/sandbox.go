package harness

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// sandboxAllowlist is the dev-grade execution boundary. Commands are argv
// only: no shell, no metacharacters, no inherited environment, no network.
var sandboxAllowlist = map[string]bool{
	"echo": true, "date": true, "ls": true, "pwd": true, "uname": true,
	"cat": true, "head": true, "wc": true, "true": true, "sleep": true,
}

type processTable struct {
	mu     sync.Mutex
	pids   map[int]bool
	frozen bool
}

func (p *processTable) add(pid int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pids[pid] = true
	if p.frozen {
		_ = suspendProcess(pid)
	}
}

func (p *processTable) remove(pid int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.pids, pid)
}

func (p *processTable) suspend() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.frozen = true
	count := 0
	for pid := range p.pids {
		if suspendProcess(pid) == nil {
			count++
		}
	}
	return count
}

func (p *processTable) resume() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.frozen = false
	count := 0
	for pid := range p.pids {
		if resumeProcess(pid) == nil {
			count++
		}
	}
	return count
}

func (p *processTable) snapshot() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return map[string]any{
		"frozen": p.frozen, "running_pids": len(p.pids),
	}
}

type execRequest struct {
	Argv          []string `json:"argv"`
	TimeoutMS     int      `json:"timeout_ms"`
	SessionID     string   `json:"session_id"`
	ClaimID       string   `json:"claim_id"`
	Async         bool     `json:"async"`
	WriteStdoutTo string   `json:"write_stdout_to"`
}

// execJob is a background command. The HTTP caller receives a job id
// immediately and reads output through a byte cursor, so a long command never
// holds an HTTP connection open.
type execJob struct {
	mu         sync.Mutex
	ID         string
	Unit       string
	Argv       []string
	SessionID  string
	ClaimID    string
	Workspace  string
	Status     string
	ExitCode   int
	DurationMS int64
	TimedOut   bool
	Started    time.Time
	PID        int
	stdout     bytes.Buffer
	stderr     bytes.Buffer
	cancel     context.CancelFunc
}

type jobWriter struct {
	job    *execJob
	stderr bool
}

func (w jobWriter) Write(p []byte) (int, error) {
	w.job.mu.Lock()
	defer w.job.mu.Unlock()
	if w.stderr {
		return w.job.stderr.Write(p)
	}
	return w.job.stdout.Write(p)
}

type jobStore struct {
	mu   sync.RWMutex
	jobs map[string]*execJob
}

func (s *jobStore) put(job *execJob) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs[job.ID] = job
}

func (s *jobStore) get(id string) (*execJob, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	job, ok := s.jobs[id]
	return job, ok
}

func (s *jobStore) count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.jobs)
}

func sessionWorkspace(sessionID string) string {
	return filepath.Join("/workspace", safeName(sessionID))
}

type execError string

func (e execError) Error() string { return string(e) }

func errExec(msg string) error { return execError(msg) }

func validateExec(cfg Config, req *execRequest) (string, error) {
	if len(req.Argv) == 0 {
		return "", errExec("argv is required")
	}
	binary := req.Argv[0]
	if !sandboxAllowlist[binary] || strings.Contains(binary, "/") {
		return "", errExec("command is not allowlisted")
	}
	for _, arg := range req.Argv {
		if strings.ContainsAny(arg, ";&|`$><\n") {
			return "", errExec("shell metacharacters are not allowed")
		}
	}
	if req.TimeoutMS <= 0 || req.TimeoutMS > cfg.ExecTimeoutMS {
		req.TimeoutMS = cfg.ExecTimeoutMS
	}
	if req.WriteStdoutTo != "" {
		if req.WriteStdoutTo != filepath.Base(req.WriteStdoutTo) ||
			req.WriteStdoutTo == "." || req.WriteStdoutTo == ".." {
			return "", errExec("write_stdout_to must be a plain filename")
		}
	}
	workspace := sessionWorkspace(req.SessionID)
	// All sandbox units share a group, so any unit can resume a session's
	// workspace from the shared volume. setgid keeps new files in that group.
	// Only the creating process can chmod the directory, so existing
	// directories are left as they are.
	_, statErr := os.Stat(workspace)
	created := os.IsNotExist(statErr)
	if err := os.MkdirAll(workspace, 0o2770); err != nil {
		return "", err
	}
	if created {
		if err := os.Chmod(workspace, 0o2770); err != nil {
			return "", err
		}
	}
	return workspace, nil
}

// runJob executes one command. Async jobs use a background context so they
// survive the HTTP request that created them.
func runJob(parent context.Context, cfg Config, unitID string, req execRequest,
	workspace string, job *execJob, processes *processTable, count *atomic.Int64) {
	ctx, cancel := context.WithTimeout(parent, time.Duration(req.TimeoutMS)*time.Millisecond)
	defer cancel()
	job.mu.Lock()
	job.cancel = cancel
	job.mu.Unlock()

	cmd := exec.CommandContext(ctx, req.Argv[0], req.Argv[1:]...)
	cmd.Dir = workspace
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/tmp", "LANG=C"}
	cmd.Stdout = jobWriter{job: job}
	cmd.Stderr = jobWriter{job: job, stderr: true}
	start := time.Now()
	err := cmd.Start()
	if err == nil && cmd.Process != nil {
		pid := cmd.Process.Pid
		job.mu.Lock()
		job.PID = pid
		job.mu.Unlock()
		processes.add(pid)
		defer processes.remove(pid)
		err = cmd.Wait()
	}
	duration := time.Since(start).Milliseconds()
	exitCode := 0
	if err != nil {
		exitCode = 1
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		}
	}
	timedOut := ctx.Err() == context.DeadlineExceeded
	status := "completed"
	if timedOut {
		status = "timed_out"
	} else if exitCode != 0 {
		status = "failed"
	}
	if req.WriteStdoutTo != "" {
		job.mu.Lock()
		data := append([]byte(nil), job.stdout.Bytes()...)
		job.mu.Unlock()
		_ = os.WriteFile(filepath.Join(workspace, req.WriteStdoutTo), data, 0o644)
	}
	job.mu.Lock()
	if job.Status != "killed" {
		job.Status = status
	}
	job.ExitCode, job.DurationMS, job.TimedOut = exitCode, duration, timedOut
	finalStatus := job.Status
	job.mu.Unlock()
	count.Add(1)
	EmitEvent(cfg, "sandbox.exec", map[string]any{
		"unit": unitID, "argv": req.Argv, "exit_code": exitCode,
		"duration_ms": duration, "session_id": req.SessionID, "claim_id": req.ClaimID,
		"async": req.Async, "job_id": job.ID, "status": finalStatus,
	})
	Audit(context.Background(), cfg, "sandbox.exec", map[string]any{
		"unit": unitID, "argv": req.Argv, "exit_code": exitCode,
		"session_id": req.SessionID, "job_id": job.ID, "async": req.Async,
	})
	// An async job owns the claim while it runs. Release it when the process
	// ends so the warm pool does not starve; the workspace stays on the
	// shared volume for later calls from the same session.
	if req.Async && req.ClaimID != "" {
		_ = PostJSON(context.Background(), NewClient(), cfg.ServiceToken,
			cfg.ManagerURL+"/v1/claims/"+url.PathEscape(req.ClaimID)+"/release",
			map[string]any{"recycle": false}, nil)
	}
}

func jobSnapshot(job *execJob, cursor int) map[string]any {
	job.mu.Lock()
	defer job.mu.Unlock()
	out := job.stdout.Bytes()
	if cursor < 0 || cursor > len(out) {
		cursor = len(out)
	}
	chunk := append([]byte(nil), out[cursor:]...)
	return map[string]any{
		"job_id": job.ID, "unit": job.Unit, "argv": job.Argv,
		"session_id": job.SessionID, "workspace": job.Workspace,
		"status": job.Status, "exit_code": job.ExitCode,
		"duration_ms": job.DurationMS, "timed_out": job.TimedOut,
		"stdout": string(chunk), "stderr": job.stderr.String(),
		"cursor": cursor, "next_cursor": len(out),
	}
}

// RunSandboxUnit is one warm-pool member. It has a stable identity and a
// session-scoped workspace on a shared volume. Async jobs keep running after
// the creating HTTP request returns.
func RunSandboxUnit(cfg Config) error {
	mux := http.NewServeMux()
	Health(mux)
	unitID := Env("HARNESS_SANDBOX_ID", cfg.Role)
	var execCount atomic.Int64
	processes := &processTable{pids: map[int]bool{}}
	jobs := &jobStore{jobs: map[string]*execJob{}}

	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) {
		out := map[string]any{
			"id": unitID, "state": "warm", "peer_spiffe_id": PeerSPIFFE(r),
			"exec_count": execCount.Load(), "workspace": "/workspace",
			"jobs": jobs.count(), "exec_timeout_ms": cfg.ExecTimeoutMS,
		}
		for k, v := range processes.snapshot() {
			out[k] = v
		}
		WriteJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("POST /v1/suspend", func(w http.ResponseWriter, _ *http.Request) {
		count := processes.suspend()
		EmitEvent(cfg, "sandbox.suspended", map[string]any{"unit": unitID, "pids": count})
		WriteJSON(w, http.StatusOK, map[string]any{"id": unitID, "suspended": true, "pids": count})
	})

	mux.HandleFunc("POST /v1/resume", func(w http.ResponseWriter, _ *http.Request) {
		count := processes.resume()
		EmitEvent(cfg, "sandbox.resumed", map[string]any{"unit": unitID, "pids": count})
		WriteJSON(w, http.StatusOK, map[string]any{"id": unitID, "suspended": false, "pids": count})
	})

	// A recycle with a session id removes only that session's workspace.
	mux.HandleFunc("POST /v1/reset", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID string `json:"session_id"`
		}
		_ = ReadJSON(r, &req)
		if req.SessionID != "" {
			_ = os.RemoveAll(sessionWorkspace(req.SessionID))
		} else {
			entries, err := os.ReadDir("/workspace")
			if err == nil {
				for _, entry := range entries {
					_ = os.RemoveAll(filepath.Join("/workspace", entry.Name()))
				}
			}
		}
		processes.resume()
		WriteJSON(w, http.StatusOK, map[string]any{"id": unitID, "recycled": true, "session_id": req.SessionID})
	})

	mux.HandleFunc("POST /v1/exec", func(w http.ResponseWriter, r *http.Request) {
		var req execRequest
		if err := ReadJSON(r, &req); err != nil {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		workspace, err := validateExec(cfg, &req)
		if err != nil {
			EmitEvent(cfg, "sandbox.denied", map[string]any{"unit": unitID, "argv": req.Argv})
			WriteJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		job := &execJob{
			ID: "job-" + randomID(12), Unit: unitID, Argv: req.Argv,
			SessionID: req.SessionID, ClaimID: req.ClaimID,
			Workspace: workspace, Status: "running", Started: time.Now(),
		}
		jobs.put(job)
		if req.Async {
			go runJob(context.Background(), cfg, unitID, req, workspace, job, processes, &execCount)
			WriteJSON(w, http.StatusAccepted, map[string]any{
				"job_id": job.ID, "unit": unitID, "status": "running",
				"poll": "/v1/exec/" + job.ID, "timeout_ms": req.TimeoutMS,
				"workspace": workspace, "session_id": req.SessionID,
			})
			return
		}
		runJob(r.Context(), cfg, unitID, req, workspace, job, processes, &execCount)
		WriteJSON(w, http.StatusOK, jobSnapshot(job, 0))
	})

	mux.HandleFunc("GET /v1/exec/{id}", func(w http.ResponseWriter, r *http.Request) {
		job, ok := jobs.get(r.PathValue("id"))
		if !ok {
			WriteJSON(w, http.StatusNotFound, map[string]string{"error": "unknown job"})
			return
		}
		cursor, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
		WriteJSON(w, http.StatusOK, jobSnapshot(job, cursor))
	})

	mux.HandleFunc("POST /v1/exec/{id}/kill", func(w http.ResponseWriter, r *http.Request) {
		job, ok := jobs.get(r.PathValue("id"))
		if !ok {
			WriteJSON(w, http.StatusNotFound, map[string]string{"error": "unknown job"})
			return
		}
		job.mu.Lock()
		cancel := job.cancel
		if job.Status == "running" {
			job.Status = "killed"
		}
		job.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		WriteJSON(w, http.StatusOK, map[string]any{"job_id": job.ID, "status": "killed"})
	})

	Heartbeat(cfg)
	return Run(cfg.HTTPAddr, ServiceAuth(cfg.ServiceToken, mux))
}

// RunSandbox is retained for the legacy single-sandbox compose profile.
func RunSandbox(cfg Config) error { return RunSandboxUnit(cfg) }

func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[:limit]
}
