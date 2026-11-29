// Minimal MCP server (JSON-RPC over HTTP). It implements initialize,
// tools/list and tools/call. Per-client consent is explicit: each request must
// name the client and carry a session consent token, both of which are
// recorded as mcp.usage evidence.
package harness

import (
	"net/http"
)

type mcpRequest struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      any            `json:"id"`
	Method  string         `json:"method"`
	Params  map[string]any `json:"params"`
}

var mcpTools = []map[string]any{
	{
		"name":        "workspace_read",
		"description": "Read a read-only workspace summary.",
		"inputSchema": map[string]any{
			"type": "object", "properties": map[string]any{
				"path": map[string]any{"type": "string"},
			},
		},
	},
	{
		"name":        "echo",
		"description": "Return the supplied text without side effects.",
		"inputSchema": map[string]any{
			"type": "object", "properties": map[string]any{
				"text": map[string]any{"type": "string"},
			},
		},
	},
}

// RunMCPServer serves MCP tools and records usage evidence for every call.
func RunMCPServer(cfg Config) error {
	mux := http.NewServeMux()
	Health(mux)

	mux.HandleFunc("POST /mcp", func(w http.ResponseWriter, r *http.Request) {
		var req mcpRequest
		if err := ReadJSON(r, &req); err != nil {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		client := r.Header.Get("X-MCP-Client")
		consent := r.Header.Get("X-MCP-Consent")
		peer := PeerSPIFFE(r)
		result := map[string]any{}
		switch req.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": "2025-06-18",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "harness-mcp", "version": "0.2.0"},
			}
		case "tools/list":
			result = map[string]any{"tools": mcpTools}
		case "tools/call":
			if client == "" || consent == "" {
				WriteJSON(w, http.StatusForbidden, map[string]string{"error": "MCP per-client consent is required"})
				return
			}
			name, _ := req.Params["name"].(string)
			arguments, _ := req.Params["arguments"].(map[string]any)
			text := "unknown tool"
			switch name {
			case "echo":
				text, _ = arguments["text"].(string)
			case "workspace_read":
				path, _ := arguments["path"].(string)
				text = "read-only workspace summary for " + path
			default:
				WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown MCP tool"})
				return
			}
			result = map[string]any{
				"content": []any{map[string]any{"type": "text", "text": text}},
				"isError": false,
			}
			EmitEvent(cfg, "mcp.usage", map[string]any{
				"mcp_tool": name, "client": client, "consent": consent,
				"peer_spiffe_id": peer, "decision": "allowed",
			})
		default:
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown MCP method"})
			return
		}
		WriteJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	})

	Heartbeat(cfg)
	return Run(cfg.HTTPAddr, ServiceAuth(cfg.ServiceToken, mux))
}
