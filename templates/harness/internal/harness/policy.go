package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// postMCP forwards a JSON-RPC request with explicit per-client consent headers.
func postMCP(ctx context.Context, client *http.Client, token, url, consent string, payload, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Service-Token", token)
	req.Header.Set("X-MCP-Client", "policy")
	req.Header.Set("X-MCP-Consent", consent)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("POST %s: status %d: %s", url, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

type toolRule struct {
	ID              string   `yaml:"id"`
	Tool            string   `yaml:"tool"`
	ArgvPrefix      []string `yaml:"argv_prefix"`
	URLDenyPrefixes []string `yaml:"url_deny_prefixes"`
	Decision        string   `yaml:"decision"`
	Justification   string   `yaml:"justification"`
}

type toolRules struct {
	Version int        `yaml:"version"`
	Default string     `yaml:"default"`
	Rules   []toolRule `yaml:"rules"`
}

type actionRequest struct {
	SessionID string          `json:"session_id"`
	Tenant    string          `json:"tenant"`
	Tool      string          `json:"tool"`
	Args      json.RawMessage `json:"args"`
}

func loadToolRules(path string) (*toolRules, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rules toolRules
	if err := yaml.Unmarshal(data, &rules); err != nil {
		return nil, err
	}
	if rules.Default == "" {
		rules.Default = "deny"
	}
	return &rules, nil
}

func hasArgvPrefix(argv, prefix []string) bool {
	if len(prefix) > len(argv) {
		return false
	}
	for i := range prefix {
		if argv[i] != prefix[i] {
			return false
		}
	}
	return true
}

func (r *toolRules) decide(tool string, argv []string, fetchURL string) toolRule {
	for _, rule := range r.Rules {
		if rule.Tool != tool {
			continue
		}
		if len(rule.ArgvPrefix) > 0 && !hasArgvPrefix(argv, rule.ArgvPrefix) {
			continue
		}
		if len(rule.URLDenyPrefixes) > 0 {
			matched := false
			for _, prefix := range rule.URLDenyPrefixes {
				if strings.HasPrefix(fetchURL, prefix) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		return rule
	}
	return toolRule{ID: "default", Decision: r.Default, Justification: "no matching rule; default deny"}
}

// RunPolicy is the tool gateway. All decisions live here, never in the tools,
// so policy versions can be audited and changed without touching the brain.
func RunPolicy(cfg Config) error {
	rules, err := loadToolRules(cfg.ToolRulesFile)
	if err != nil {
		return fmt.Errorf("load tool rules %s: %w", cfg.ToolRulesFile, err)
	}
	mux := http.NewServeMux()
	Health(mux)
	client := NewClient()

	mux.HandleFunc("GET /v1/rules", func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, rules)
	})

	mux.HandleFunc("POST /v1/actions", func(w http.ResponseWriter, r *http.Request) {
		var req actionRequest
		if err := ReadJSON(r, &req); err != nil || req.Tool == "" {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "tool is required"})
			return
		}

		var argv []string
		var fetchURL, artifactName, artifactContent, mcpToolName, approvalID string
		var jobID, jobUnit string
		var jobCursor int
		var asyncRun bool
		var writeStdoutTo string
		var mcpArgs map[string]any
		switch req.Tool {
		case "run_command", "run_command_async":
			var a runCommandArgs
			if err := json.Unmarshal(req.Args, &a); err != nil {
				WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			argv = a.Argv
			asyncRun = req.Tool == "run_command_async" || a.Async
			writeStdoutTo = a.WriteStdoutTo
		case "exec_status":
			var a execStatusArgs
			if err := json.Unmarshal(req.Args, &a); err != nil {
				WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			jobID, jobUnit, jobCursor = a.JobID, a.UnitID, a.Cursor
		case "exec_kill":
			var a execKillArgs
			if err := json.Unmarshal(req.Args, &a); err != nil {
				WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			jobID, jobUnit = a.JobID, a.UnitID
		case "web_fetch":
			var a webFetchArgs
			if err := json.Unmarshal(req.Args, &a); err != nil {
				WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			fetchURL = a.URL
		case "publish_artifact":
			var a publishArgs
			if err := json.Unmarshal(req.Args, &a); err != nil {
				WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			artifactName, artifactContent, approvalID = a.Name, a.Content, a.ApprovalID
		case "mcp_call":
			var a mcpCallArgs
			if err := json.Unmarshal(req.Args, &a); err != nil {
				WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			mcpToolName, mcpArgs = a.Tool, a.Arguments
		}

		decisionTool := req.Tool
		if req.Tool == "run_command_async" {
			decisionTool = "run_command"
		}
		rule := rules.decide(decisionTool, argv, fetchURL)
		// An approved HITL token converts the approval_required rule into an
		// allow. The decision still lives in the policy gateway, not the tool.
		if req.Tool == "publish_artifact" && approvalID != "" {
			if s := ActiveStore(); s != nil && s.ApprovalApproved(r.Context(), approvalID, req.SessionID) {
				rule = toolRule{
					ID: "allow-approved-publish", Decision: "allow",
					Justification: "operator approved " + approvalID,
				}
			} else {
				rule = toolRule{
					ID: "deny-unapproved-publish", Decision: "deny",
					Justification: "approval token is missing or not approved",
				}
			}
		}
		decisionAttrs := map[string]any{
			"session_id": req.SessionID, "tenant": req.Tenant, "tool": req.Tool,
			"rule": rule.ID, "decision": rule.Decision, "argv": argv, "url": fetchURL,
			"approval_id": approvalID, "policy_version": "2", "peer_spiffe_id": PeerSPIFFE(r),
		}
		EmitEvent(cfg, "policy.decision", decisionAttrs)
		Audit(r.Context(), cfg, "policy.decision", decisionAttrs)

		if rule.Decision != "allow" {
			WriteJSON(w, http.StatusOK, map[string]any{
				"status": rule.Decision, "rule": rule.ID, "output": rule.Justification,
			})
			return
		}

		var output string
		switch req.Tool {
		case "run_command", "run_command_async":
			var claimed struct {
				ClaimID  string `json:"claim_id"`
				UnitID   string `json:"unit_id"`
				Endpoint string `json:"endpoint"`
			}
			if err := PostJSON(r.Context(), client, cfg.ServiceToken, cfg.ManagerURL+"/v1/claims",
				map[string]any{"session_id": req.SessionID}, &claimed); err != nil {
				WriteJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "failed", "rule": rule.ID, "output": "no warm sandbox: " + err.Error()})
				return
			}
			var execResult map[string]any
			err := PostJSON(r.Context(), client, cfg.ServiceToken, claimed.Endpoint+"/v1/exec",
				map[string]any{
					"argv": argv, "timeout_ms": cfg.ExecTimeoutMS,
					"session_id": req.SessionID, "claim_id": claimed.ClaimID,
					"async": asyncRun, "write_stdout_to": writeStdoutTo,
				}, &execResult)
			if !asyncRun {
				// A synchronous command ends here. The workspace stays on the
				// shared volume so the same session can read its files later.
				_ = PostJSON(r.Context(), client, cfg.ServiceToken,
					cfg.ManagerURL+"/v1/claims/"+claimed.ClaimID+"/release",
					map[string]any{"recycle": false}, nil)
			}
			if err != nil {
				WriteJSON(w, http.StatusBadGateway, map[string]any{"status": "failed", "rule": rule.ID, "output": err.Error()})
				return
			}
			if asyncRun {
				execResult["unit_id"] = claimed.UnitID
				execResult["claim_id"] = claimed.ClaimID
				payload, _ := json.Marshal(execResult)
				output = string(payload)
			} else {
				output = strings.TrimSpace(fmt.Sprint(execResult["stdout"]))
			}
		case "exec_status":
			target := cfg.ManagerURL + "/v1/jobs/" + url.PathEscape(jobID) +
				"?unit_id=" + url.QueryEscape(jobUnit) + "&cursor=" + fmt.Sprint(jobCursor)
			var out map[string]any
			if err := GetJSON(r.Context(), client, cfg.ServiceToken, target, &out); err != nil {
				WriteJSON(w, http.StatusBadGateway, map[string]any{"status": "failed", "rule": rule.ID, "output": err.Error()})
				return
			}
			payload, _ := json.Marshal(out)
			output = string(payload)
		case "exec_kill":
			var out map[string]any
			if err := PostJSON(r.Context(), client, cfg.ServiceToken,
				cfg.ManagerURL+"/v1/jobs/"+url.PathEscape(jobID)+"/kill",
				map[string]any{"unit_id": jobUnit}, &out); err != nil {
				WriteJSON(w, http.StatusBadGateway, map[string]any{"status": "failed", "rule": rule.ID, "output": err.Error()})
				return
			}
			payload, _ := json.Marshal(out)
			output = string(payload)
		case "web_fetch":
			proxyClient, err := ProxiedClient(cfg.EgressURL)
			if err != nil {
				WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			fetchReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, fetchURL, nil)
			if err != nil {
				WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			fetchReq.Header.Set("X-Service-Token", cfg.ServiceToken)
			resp, err := proxyClient.Do(fetchReq)
			if err != nil {
				WriteJSON(w, http.StatusBadGateway, map[string]any{"status": "failed", "rule": rule.ID, "output": err.Error()})
				return
			}
			defer resp.Body.Close()
			data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			output = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
		case "publish_artifact":
			var published struct {
				ID string `json:"id"`
			}
			if err := PostJSON(r.Context(), client, cfg.ServiceToken, cfg.ArtifactURL+"/v1/artifacts",
				map[string]any{"session_id": req.SessionID, "name": artifactName, "content": artifactContent}, &published); err != nil {
				WriteJSON(w, http.StatusBadGateway, map[string]any{"status": "failed", "rule": rule.ID, "output": err.Error()})
				return
			}
			output = "published " + published.ID
		case "mcp_call":
			var reply struct {
				Result struct {
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"result"`
			}
			payload := map[string]any{
				"jsonrpc": "2.0", "id": randomID(6), "method": "tools/call",
				"params": map[string]any{"name": mcpToolName, "arguments": mcpArgs},
			}
			reqCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
			defer cancel()
			url := cfg.MCPURL + "/mcp"
			if err := postMCP(reqCtx, client, cfg.ServiceToken, url,
				req.SessionID, payload, &reply); err != nil {
				WriteJSON(w, http.StatusBadGateway, map[string]any{"status": "failed", "rule": rule.ID, "output": err.Error()})
				return
			}
			if len(reply.Result.Content) > 0 {
				output = reply.Result.Content[0].Text
			}
			EmitEvent(cfg, "mcp.proxy", map[string]any{
				"session_id": req.SessionID, "mcp_tool": mcpToolName, "client": "policy",
			})
		default:
			WriteJSON(w, http.StatusOK, map[string]any{"status": "denied", "rule": "unknown-tool", "output": "unknown tool"})
			return
		}

		Audit(r.Context(), cfg, "policy.executed", map[string]any{
			"session_id": req.SessionID, "tool": req.Tool, "rule": rule.ID,
		})
		WriteJSON(w, http.StatusOK, map[string]any{"status": "completed", "rule": rule.ID, "output": output})
	})

	return Run(cfg.HTTPAddr, ServiceAuth(cfg.ServiceToken, mux))
}
