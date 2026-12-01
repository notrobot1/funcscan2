// mcp.go — MCP protocol handler (Streamable HTTP transport, spec 2025-03-26).
//
// Clients send JSON-RPC 2.0 requests via HTTP POST. The server responds with
// application/json. SSE streaming is not needed for tool calls; each tool
// returns a complete text response in one reply.
//
// Supported JSON-RPC methods:
//   initialize          → server info + capabilities
//   notifications/initialized → ack (no response body)
//   tools/list          → array of tool descriptors
//   tools/call          → invoke a tool, return TextContent
//   ping                → pong
package mcp

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
)

// ── JSON-RPC 2.0 types ────────────────────────────────────────────────────────

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// ── MCP protocol objects ──────────────────────────────────────────────────────

type mcpServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type mcpCapabilities struct {
	Tools *mcpToolsCap `json:"tools,omitempty"`
}

type mcpToolsCap struct {
	ListChanged bool `json:"listChanged"`
}

type mcpInitResult struct {
	ProtocolVersion string          `json:"protocolVersion"`
	ServerInfo      mcpServerInfo   `json:"serverInfo"`
	Capabilities    mcpCapabilities `json:"capabilities"`
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type mcpTextContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpCallResult struct {
	Content []mcpTextContent `json:"content"`
	IsError bool             `json:"isError,omitempty"`
}

// ── Handler ───────────────────────────────────────────────────────────────────

// MCPHandler is an http.Handler that serves the MCP protocol.
type MCPHandler struct {
	mu    sync.RWMutex
	graph *Graph
	tools []mcpTool
}

// NewMCPHandler creates a handler with the given graph.
func NewMCPHandler(g *Graph) *MCPHandler {
	h := &MCPHandler{graph: g}
	h.tools = buildToolList()
	return h
}

// ReloadGraph swaps the graph (for hot-reload when graph.json changes).
func (h *MCPHandler) ReloadGraph(g *Graph) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.graph = g
}

func (h *MCPHandler) getGraph() *Graph {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.graph
}

func (h *MCPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Accept")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20)) // 4 MB limit
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	// Handle batch requests (array).
	if len(body) > 0 && body[0] == '[' {
		var reqs []rpcRequest
		if err := json.Unmarshal(body, &reqs); err != nil {
			writeError(w, nil, -32700, "Parse error")
			return
		}
		var responses []rpcResponse
		for _, req := range reqs {
			if resp := h.handle(req); resp != nil {
				responses = append(responses, *resp)
			}
		}
		json.NewEncoder(w).Encode(responses)
		return
	}

	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, nil, -32700, "Parse error")
		return
	}

	resp := h.handle(req)
	if resp == nil {
		// Notification: no response body, 202 Accepted.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	json.NewEncoder(w).Encode(resp)
}

func (h *MCPHandler) handle(req rpcRequest) *rpcResponse {
	isNotification := req.ID == nil || string(req.ID) == "null"

	switch req.Method {
	case "initialize":
		if isNotification {
			return nil
		}
		return ok(req.ID, mcpInitResult{
			ProtocolVersion: "2025-03-26",
			ServerInfo:      mcpServerInfo{Name: "funcscan2-mcp", Version: "1.0.0"},
			Capabilities:    mcpCapabilities{Tools: &mcpToolsCap{ListChanged: false}},
		})

	case "notifications/initialized":
		return nil // ack notification

	case "ping":
		if isNotification {
			return nil
		}
		return ok(req.ID, map[string]any{})

	case "tools/list":
		if isNotification {
			return nil
		}
		return ok(req.ID, map[string]any{"tools": h.tools})

	case "tools/call":
		if isNotification {
			return nil
		}
		return h.handleToolCall(req)

	default:
		if isNotification {
			return nil
		}
		return errResp(req.ID, -32601, fmt.Sprintf("Method not found: %s", req.Method))
	}
}

func (h *MCPHandler) handleToolCall(req rpcRequest) *rpcResponse {
	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return errResp(req.ID, -32602, "Invalid params")
	}
	if params.Arguments == nil {
		params.Arguments = map[string]any{}
	}

	g := h.getGraph()
	var text string
	var isErr bool

	switch params.Name {
	case "query_graph":
		text = toolQueryGraph(g, params.Arguments)
	case "get_node":
		text = toolGetNode(g, params.Arguments)
	case "get_neighbors":
		text = toolGetNeighbors(g, params.Arguments)
	case "graph_stats":
		text = toolGraphStats(g, params.Arguments)
	case "god_nodes":
		text = toolGodNodes(g, params.Arguments)
	case "shortest_path":
		text = toolShortestPath(g, params.Arguments)
	case "affected":
		text = toolAffected(g, params.Arguments)
	default:
		text = fmt.Sprintf("Unknown tool: %s", params.Name)
		isErr = true
	}

	log.Printf("tool=%s → %d chars", params.Name, len(text))

	return ok(req.ID, mcpCallResult{
		Content: []mcpTextContent{{Type: "text", Text: text}},
		IsError: isErr,
	})
}

// ── Tool descriptors (mirrors graphify list_tools) ────────────────────────────

func buildToolList() []mcpTool {
	strProp := func(desc string) map[string]any {
		return map[string]any{"type": "string", "description": desc}
	}
	intProp := func(desc string, def int) map[string]any {
		return map[string]any{"type": "integer", "description": desc, "default": def}
	}
	boolProp := func(desc string, def bool) map[string]any {
		return map[string]any{"type": "boolean", "description": desc, "default": def}
	}
	arrProp := func(desc string) map[string]any {
		return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
	}

	return []mcpTool{
		{
			Name:        "query_graph",
			Description: "Search the knowledge graph using BFS or DFS. Returns relevant nodes and edges as text context.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"question":       strProp("Natural language question or keyword search"),
					"mode":           map[string]any{"type": "string", "enum": []string{"bfs", "dfs"}, "default": "bfs", "description": "bfs=broad context, dfs=trace a specific path"},
					"depth":          intProp("Traversal depth (1-6)", 3),
					"token_budget":   intProp("Max output tokens", 2000),
					"context_filter": arrProp("Optional edge-context filter, e.g. ['calls', 'imports']"),
					"seeds":          arrProp("Optional explicit start nodes (node id or unique label). Skips keyword matching."),
					"demote_docs":    boolProp("Rank source code above docs/config (default). Set false for docs-first corpora.", true),
				},
				"required": []string{"question"},
			},
		},
		{
			Name:        "affected",
			Description: "Reverse traversal: list nodes that would be impacted by changing a node (callers, importers, dependents).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target":    strProp("Node id or unique label"),
					"depth":     intProp("Reverse traversal depth (1-6)", 2),
					"relations": arrProp("Optional relation filter; defaults to calls, imports, references, depends_on, inherits, implements"),
				},
				"required": []string{"target"},
			},
		},
		{
			Name:        "get_node",
			Description: "Get full details for a specific node by label or ID.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"label":   strProp("Node label or ID to look up"),
					"node_id": strProp("Alias for label (node id)"),
				},
			},
		},
		{
			Name:        "get_neighbors",
			Description: "Get all direct neighbors of a node with edge details.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"label":           strProp("Node label or ID"),
					"node_id":         strProp("Alias for label (node id)"),
					"relation_filter": strProp("Optional: filter by relation type (e.g. 'calls')"),
					"token_budget":    intProp("Max output tokens", 2000),
				},
			},
		},
		{
			Name:        "shortest_path",
			Description: "Find the shortest path between two nodes. Set undirected=true to ignore edge direction.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"source":     strProp("Source node label or keyword"),
					"target":     strProp("Target node label or keyword"),
					"max_hops":   intProp("Maximum hops to consider", 8),
					"undirected": boolProp("Ignore stored edge direction when searching", false),
				},
				"required": []string{"source", "target"},
			},
		},
		{
			Name:        "god_nodes",
			Description: "Return the most connected nodes — the core abstractions of the knowledge graph.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"top_n": intProp("How many top nodes to return", 10),
				},
			},
		},
		{
			Name:        "graph_stats",
			Description: "Return summary statistics: node count, edge count, confidence breakdown.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
	}
}

// ── Response helpers ──────────────────────────────────────────────────────────

func ok(id json.RawMessage, result any) *rpcResponse {
	return &rpcResponse{JSONRPC: "2.0", ID: id, Result: result}
}

func errResp(id json.RawMessage, code int, msg string) *rpcResponse {
	return &rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{code, msg}}
}

func writeError(w http.ResponseWriter, id json.RawMessage, code int, msg string) {
	json.NewEncoder(w).Encode(errResp(id, code, msg))
}

// blank out strings for health-check endpoint readability
func trimStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
