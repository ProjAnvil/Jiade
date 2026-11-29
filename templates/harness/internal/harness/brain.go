package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sync"

	"github.com/projanvil/langchain-golang/core/language"
	"github.com/projanvil/langchain-golang/core/messages"
	"github.com/projanvil/langchain-golang/core/modelconfig"
	coretools "github.com/projanvil/langchain-golang/core/tools"
	"github.com/projanvil/langchain-golang/langchain/agents"
	"github.com/projanvil/langchain-golang/langgraph/checkpoint"
	pgsaver "github.com/projanvil/langchain-golang/langgraph/checkpoint/postgres"
	"github.com/projanvil/langchain-golang/langgraph/checkpoint/serde"
	graphpkg "github.com/projanvil/langchain-golang/langgraph/graph"
	openaipartner "github.com/projanvil/langchain-golang/partners/openai"
)

type runCommandArgs struct {
	Argv          []string `json:"argv"`
	Reason        string   `json:"reason"`
	Async         bool     `json:"async"`
	WriteStdoutTo string   `json:"write_stdout_to"`
}

type asyncRunArgs struct {
	Argv          []string `json:"argv"`
	Reason        string   `json:"reason"`
	WriteStdoutTo string   `json:"write_stdout_to"`
}

type execStatusArgs struct {
	JobID  string `json:"job_id"`
	UnitID string `json:"unit_id"`
	Cursor int    `json:"cursor"`
}

type execKillArgs struct {
	JobID  string `json:"job_id"`
	UnitID string `json:"unit_id"`
}

type webFetchArgs struct {
	URL string `json:"url"`
}

type publishArgs struct {
	Name       string `json:"name"`
	Content    string `json:"content"`
	ApprovalID string `json:"approval_id"`
}

type mcpCallArgs struct {
	Tool      string         `json:"tool"`
	Arguments map[string]any `json:"arguments"`
}

const brainSystemPrompt = "You are a dev harness agent. All side effects go through tools, which are decided by the platform policy gateway. Use run_command_async for commands that may take more than a few seconds, then poll with exec_status using the returned job_id and unit_id."

type actionResult struct {
	Status string `json:"status"`
	Output string `json:"output"`
	Rule   string `json:"rule"`
}

// postAction is the only way the brain can touch a tool. Every tool call
// crosses the brain/policy pair network and is decided in the platform layer.
func postAction(ctx context.Context, cfg Config, client *http.Client, sessionID, tenant, tool string, args any) (coretools.Result, error) {
	finish := StartSpan(ctx, cfg, "execute_tool", map[string]any{
		"session_id": sessionID, "tenant": tenant, "tool": tool,
	})
	defer func() { finish(nil) }()
	var out actionResult
	err := PostJSON(ctx, client, cfg.ServiceToken, cfg.PolicyURL+"/v1/actions", map[string]any{
		"session_id": sessionID, "tenant": tenant, "tool": tool, "args": args,
	}, &out)
	if err != nil {
		return coretools.Result{Content: "tool gateway unavailable: " + err.Error()}, nil
	}
	if out.Status != "allowed" && out.Status != "completed" {
		rejected := fmt.Sprintf("%s (%s): %s", out.Status, out.Rule, out.Output)
		EmitEvent(cfg, "tool.result", map[string]any{
			"session_id": sessionID, "tenant": tenant, "tool": tool,
			"status": out.Status, "rule": out.Rule, "output": truncate(rejected, 4096),
		})
		return coretools.Result{Content: rejected}, nil
	}
	EmitEvent(cfg, "tool.result", map[string]any{
		"session_id": sessionID, "tenant": tenant, "tool": tool,
		"status": out.Status, "rule": out.Rule, "output": truncate(out.Output, 4096),
	})
	return coretools.Result{Content: out.Output}, nil
}

var (
	saverOnce   sync.Once
	saverShared checkpoint.Saver
	saverErr    error
)

// brainSaver returns a PostgreSQL-backed checkpointer when a DSN is set.
// Offline unit tests fall back to the in-memory saver.
func brainSaver() (checkpoint.Saver, error) {
	saverOnce.Do(func() {
		dsn := Env("HARNESS_PG_DSN", "")
		if dsn == "" {
			saverShared = checkpoint.NewMemorySaver()
			return
		}
		s, err := pgsaver.NewFromConnString(context.Background(), dsn, serde.NewJSONSerializer())
		if err != nil {
			saverErr = err
			return
		}
		if err := s.Setup(context.Background()); err != nil {
			saverErr = err
			return
		}
		saverShared = s
	})
	return saverShared, saverErr
}

// newBrainAgent assembles the model/tool loop with langchain-golang. The
// publish tool raises a langgraph interrupt, so an operator decision is the
// only way to complete that side effect.
func newBrainAgent(cfg Config, sessionID, tenant string) (*agents.Agent, error) {
	client := NewClient()
	dispatch := func(ctx context.Context, tool string, args any) (coretools.Result, error) {
		return postAction(ctx, cfg, client, sessionID, tenant, tool, args)
	}

	runTool, err := coretools.FromFunc("run_command",
		"Execute an allowlisted command inside the isolated sandbox.",
		func(ctx context.Context, a runCommandArgs) (coretools.Result, error) {
			return dispatch(ctx, "run_command", a)
		})
	if err != nil {
		return nil, err
	}
	fetchTool, err := coretools.FromFunc("web_fetch",
		"Fetch a public URL through the default-deny egress gateway.",
		func(ctx context.Context, a webFetchArgs) (coretools.Result, error) {
			return dispatch(ctx, "web_fetch", a)
		})
	if err != nil {
		return nil, err
	}
	publishTool, err := coretools.FromFunc("publish_artifact",
		"Explicitly publish a durable artifact; requires human approval.",
		func(ctx context.Context, a publishArgs) (coretools.Result, error) {
			// langgraph.Interrupt pauses the node on the first pass and returns
			// the operator's resume value when Agent.Resume runs the thread.
			request := map[string]any{
				"kind": "approval_required", "tool": "publish_artifact",
				"thread_id": sessionID, "tenant": tenant,
				"name": a.Name, "content": a.Content,
			}
			answer := graphpkg.Interrupt(ctx, request)
			// A map[string]any resume value is treated as an interrupt-ID map
			// by langgraph. Pass a JSON string so it reaches the Interrupt call
			// as a scalar resume value.
			decision := map[string]any{}
			switch v := answer.(type) {
			case string:
				_ = json.Unmarshal([]byte(v), &decision)
			case map[string]any:
				decision = v
			default:
				decision["decision"] = fmt.Sprint(answer)
			}
			if decision["decision"] != "approve" {
				return coretools.Result{Content: "publish_artifact rejected by operator"}, nil
			}
			a.ApprovalID = fmt.Sprint(decision["approval_id"])
			return dispatch(ctx, "publish_artifact", a)
		})
	if err != nil {
		return nil, err
	}
	asyncTool, err := coretools.FromFunc("run_command_async",
		"Start a long command in the background. Returns a job_id and unit_id for polling.",
		func(ctx context.Context, a asyncRunArgs) (coretools.Result, error) {
			return dispatch(ctx, "run_command_async", runCommandArgs{
				Argv: a.Argv, Reason: a.Reason, Async: true,
				WriteStdoutTo: a.WriteStdoutTo,
			})
		})
	if err != nil {
		return nil, err
	}
	statusTool, err := coretools.FromFunc("exec_status",
		"Read the status and output of a background job by job_id and unit_id.",
		func(ctx context.Context, a execStatusArgs) (coretools.Result, error) {
			return dispatch(ctx, "exec_status", a)
		})
	if err != nil {
		return nil, err
	}
	killTool, err := coretools.FromFunc("exec_kill",
		"Cancel a running background job.",
		func(ctx context.Context, a execKillArgs) (coretools.Result, error) {
			return dispatch(ctx, "exec_kill", a)
		})
	if err != nil {
		return nil, err
	}
	mcpTool, err := coretools.FromFunc("mcp_call",
		"Call an MCP server tool through the platform MCP proxy with per-client consent.",
		func(ctx context.Context, a mcpCallArgs) (coretools.Result, error) {
			return dispatch(ctx, "mcp_call", a)
		})
	if err != nil {
		return nil, err
	}

	var model language.ChatModel = openaipartner.NewChatModel(
		modelconfig.WithModel(cfg.ModelName),
		modelconfig.WithBaseURL(cfg.ModelBaseURL),
		modelconfig.WithAPIKey("dev-model-key"),
		modelconfig.WithHTTPClient(NewClient()),
	).WithChatCompletions()

	saver, err := brainSaver()
	if err != nil {
		return nil, err
	}
	return agents.CreateAgent(model, []coretools.Tool{
		runTool, asyncTool, statusTool, killTool, fetchTool, publishTool, mcpTool,
	},
		agents.WithAgentSystemPrompt(brainSystemPrompt),
		agents.WithAgentCheckpointer(saver),
		agents.WithAgentRecursionLimit(12),
	)
}

// RunBrain is the stateless control loop. It never executes a command itself.
func RunBrain(cfg Config) error {
	mux := http.NewServeMux()
	Health(mux)
	client := NewClient()

	mux.HandleFunc("POST /v1/tasks", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID string `json:"session_id"`
			Input     string `json:"input"`
			Tenant    string `json:"tenant"`
		}
		if err := ReadJSON(r, &req); err != nil || req.Input == "" {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "input is required"})
			return
		}
		sessionID := req.SessionID
		if sessionID == "" {
			sessionID = NewSessionID()
		}
		tenant := req.Tenant
		if tenant == "" {
			tenant = "default"
		}
		sessionBase := cfg.SessionURL + "/v1/sessions/" + url.PathEscape(sessionID) + "/events"
		_ = PostJSON(r.Context(), client, cfg.ServiceToken, sessionBase,
			map[string]any{"type": "task.received", "input": req.Input, "tenant": tenant}, nil)
		EmitEvent(cfg, "agent.prompt", map[string]any{
			"session_id": sessionID, "tenant": tenant, "model": cfg.ModelName,
			"system_prompt": brainSystemPrompt, "user_prompt": req.Input,
		})

		agent, err := newBrainAgent(cfg, sessionID, tenant)
		if err != nil {
			WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		traceCtx := NewTrace(r.Context())
		finish := StartSpan(traceCtx, cfg, "invoke_agent", map[string]any{
			"session_id": sessionID, "tenant": tenant, "input": req.Input, "operation": "chat",
		})
		result, err := agent.Graph.InvokeWithOptions(traceCtx,
			map[string]any{"messages": []messages.Message{messages.Human(req.Input)}},
			graphpkg.Options{ThreadID: sessionID})
		finish(err)
		if err != nil {
			WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		if len(result.Interrupts) > 0 {
			approvalID := "appr-" + randomID(10)
			if s := ActiveStore(); s != nil {
				if err := s.CreateApproval(r.Context(), approvalID, sessionID, sessionID, tenant,
					"publish_artifact", result.Interrupts[0].Value); err != nil {
					WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
					return
				}
			}
			EmitEvent(cfg, "approval.requested", map[string]any{
				"approval_id": approvalID, "thread_id": sessionID, "tenant": tenant,
			})
			Audit(r.Context(), cfg, "approval.requested", map[string]any{
				"approval_id": approvalID, "session_id": sessionID, "tenant": tenant,
			})
			WriteJSON(w, http.StatusAccepted, map[string]any{
				"session_id": sessionID, "tenant": tenant,
				"status": "approval_required", "approval_id": approvalID,
				"thread_id": sessionID, "interrupt": result.Interrupts[0].Value,
			})
			return
		}
		answer := taskAnswer(result.Values)
		_ = PostJSON(r.Context(), client, cfg.ServiceToken, sessionBase,
			map[string]any{"type": "task.completed", "output": answer, "tenant": tenant}, nil)
		steps := len(taskMessages(result.Values))
		Audit(r.Context(), cfg, "brain.task", map[string]any{
			"session_id": sessionID, "tenant": tenant, "steps": steps,
		})
		WriteJSON(w, http.StatusOK, map[string]any{
			"session_id": sessionID, "tenant": tenant,
			"status": "completed", "output": answer, "steps": steps,
		})
	})

	// POST /v1/resume answers a pending HITL interrupt. It also supports a
	// checkpoint_id to resume from a pinned historical checkpoint.
	mux.HandleFunc("POST /v1/resume", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ThreadID     string `json:"thread_id"`
			ApprovalID   string `json:"approval_id"`
			Decision     string `json:"decision"`
			CheckpointID string `json:"checkpoint_id"`
			Tenant       string `json:"tenant"`
		}
		if err := ReadJSON(r, &req); err != nil || req.ThreadID == "" {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "thread_id is required"})
			return
		}
		if req.Decision == "" {
			req.Decision = "approve"
		}
		tenant := req.Tenant
		if tenant == "" {
			tenant = "default"
		}
		if req.ApprovalID != "" {
			s := ActiveStore()
			if s == nil {
				WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "approval store unavailable"})
				return
			}
			row, err := s.ResolveApproval(r.Context(), req.ApprovalID, req.Decision)
			if err != nil {
				WriteJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
				return
			}
			EmitEvent(cfg, "approval.decision", map[string]any{
				"approval_id": req.ApprovalID, "decision": req.Decision,
				"thread_id": req.ThreadID, "tenant": tenant,
			})
			Audit(r.Context(), cfg, "approval.decision", row)
		}
		agent, err := newBrainAgent(cfg, req.ThreadID, tenant)
		if err != nil {
			WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		resumeValue, _ := json.Marshal(map[string]any{
			"decision": req.Decision, "approval_id": req.ApprovalID,
		})
		opts := graphpkg.Options{
			ThreadID:     req.ThreadID,
			CheckpointID: req.CheckpointID,
			Resume:       string(resumeValue),
		}
		values, interrupts, err := agent.Resume(r.Context(), opts)
		if err != nil {
			WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		if len(interrupts) > 0 {
			WriteJSON(w, http.StatusAccepted, map[string]any{
				"status": "approval_required", "thread_id": req.ThreadID,
				"interrupt": interrupts[0].Value,
			})
			return
		}
		answer := taskAnswer(values)
		_ = PostJSON(r.Context(), client, cfg.ServiceToken,
			cfg.SessionURL+"/v1/sessions/"+url.PathEscape(req.ThreadID)+"/events",
			map[string]any{"type": "task.resumed", "output": answer, "tenant": tenant}, nil)
		WriteJSON(w, http.StatusOK, map[string]any{
			"thread_id": req.ThreadID, "tenant": tenant,
			"status": "completed", "output": answer,
		})
	})

	mux.HandleFunc("GET /v1/approvals", func(w http.ResponseWriter, r *http.Request) {
		s := ActiveStore()
		if s == nil {
			WriteJSON(w, http.StatusOK, map[string]any{"approvals": []any{}})
			return
		}
		list, err := s.ListApprovals(r.Context(), r.URL.Query().Get("status"))
		if err != nil {
			WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		WriteJSON(w, http.StatusOK, map[string]any{"approvals": list, "count": len(list)})
	})

	// GET /v1/checkpoints/{thread} lists durable checkpoint history. This is
	// the time-travel surface; POST /v1/resume can pin one with checkpoint_id.
	mux.HandleFunc("GET /v1/checkpoints/{thread}", func(w http.ResponseWriter, r *http.Request) {
		saver, err := brainSaver()
		if err != nil {
			WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		tuples, err := saver.List(r.Context(),
			checkpoint.Config{ThreadID: r.PathValue("thread")},
			checkpoint.ListOptions{Limit: 50})
		if err != nil {
			WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		out := make([]map[string]any, 0, len(tuples))
		for _, tuple := range tuples {
			out = append(out, map[string]any{
				"checkpoint_id": tuple.Config.CheckpointID,
				"thread_id":     tuple.Config.ThreadID,
				"step":          tuple.Metadata.Step,
				"source":        tuple.Metadata.Source,
			})
		}
		WriteJSON(w, http.StatusOK, map[string]any{"checkpoints": out, "count": len(out)})
	})

	return Run(cfg.HTTPAddr, ServiceAuth(cfg.ServiceToken, mux))
}

func taskMessages(values map[string]any) []messages.Message {
	out, _ := values["messages"].([]messages.Message)
	return out
}

func taskAnswer(values map[string]any) string {
	out := taskMessages(values)
	if len(out) == 0 {
		return ""
	}
	return messages.Text(out[len(out)-1])
}
