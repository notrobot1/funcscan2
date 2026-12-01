package mcp

import (
	"fmt"
	"sort"
	"strings"
)

// tools.go implements the MCP tool handlers that mirror graphify's serve.py
// _tool_* functions. Each handler receives the tool arguments and returns
// a plain text string (tool output).

// toolQueryGraph implements `query_graph`: keyword search + BFS/DFS traversal.
// Mirrors graphify _tool_query_graph / _query_graph_text.
func toolQueryGraph(g *Graph, args map[string]any) string {
	question, _ := args["question"].(string)
	if question == "" {
		return "error: question is required"
	}
	mode, _ := args["mode"].(string)
	if mode == "" {
		mode = "bfs"
	}
	depth := intArg(args, "depth", 3)
	if depth > 6 {
		depth = 6
	}
	budget := intArg(args, "token_budget", 2000)

	var contextFilter []string
	if cf, ok := args["context_filter"]; ok {
		switch v := cf.(type) {
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok {
					contextFilter = append(contextFilter, s)
				}
			}
		case string:
			contextFilter = []string{v}
		}
	}

	// Explicit seeds take precedence over keyword search.
	var seeds []string
	if sv, ok := args["seeds"]; ok {
		switch v := sv.(type) {
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					id, err := g.ResolveNode(s)
					if err != nil {
						return fmt.Sprintf("error resolving seed %q: %v", s, err)
					}
					seeds = append(seeds, id)
				}
			}
		case string:
			id, err := g.ResolveNode(v)
			if err != nil {
				return fmt.Sprintf("error resolving seed %q: %v", v, err)
			}
			seeds = []string{id}
		}
	}

	// If no explicit seeds, rank nodes by keyword score.
	if len(seeds) == 0 {
		terms := tokenize(question)
		ranked := scoreNodes(g, terms)
		if len(ranked) == 0 {
			return fmt.Sprintf("No nodes match %q.", question)
		}
		// Use top-3 seeds for broader coverage.
		top := 3
		if top > len(ranked) {
			top = len(ranked)
		}
		seeds = ranked[:top]
	}

	var visited map[string]bool
	var edges []visitedEdge
	switch strings.ToLower(mode) {
	case "dfs":
		visited, edges = dfs(g, seeds, depth, contextFilter)
	default:
		visited, edges = bfs(g, seeds, depth, contextFilter)
	}

	header := fmt.Sprintf("Query: %q  mode=%s depth=%d  seeds: %s\n\n",
		question, mode, depth, seedLabels(g, seeds))
	body := subgraphToText(g, visited, edges, budget, seeds)
	return header + body
}

// toolGetNode implements `get_node`: return details for a specific node.
// Mirrors graphify _tool_get_node.
func toolGetNode(g *Graph, args map[string]any) string {
	raw := nodeArg(args)
	if raw == "" {
		return "Provide a node label or id (accepted keys: label, node_id, id)."
	}
	id, err := g.ResolveNode(raw)
	if err != nil {
		return err.Error()
	}
	n := g.Nodes[id]
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Node: %s\n", n.Label))
	sb.WriteString(fmt.Sprintf("  ID: %s\n", id))
	sb.WriteString(fmt.Sprintf("  Source: %s %s\n", n.SourceFile, n.SourceLocation))
	sb.WriteString(fmt.Sprintf("  Type: %s\n", n.FileType))
	if n.Callable {
		sb.WriteString("  Callable: true\n")
	}
	if n.CallableClass {
		sb.WriteString("  CallableClass: true\n")
	}
	sb.WriteString(fmt.Sprintf("  Degree: %d\n", g.Degree(id)))
	if len(n.Metadata) > 0 {
		sb.WriteString("  Metadata:\n")
		keys := make([]string, 0, len(n.Metadata))
		for k := range n.Metadata {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			sb.WriteString(fmt.Sprintf("    %s: %v\n", k, n.Metadata[k]))
		}
	}
	return sb.String()
}

// toolGetNeighbors implements `get_neighbors`: list all direct neighbors.
// Mirrors graphify _tool_get_neighbors.
func toolGetNeighbors(g *Graph, args map[string]any) string {
	raw := nodeArg(args)
	if raw == "" {
		return "Provide a node label or id (accepted keys: label, node_id, id)."
	}
	id, err := g.ResolveNode(raw)
	if err != nil {
		return err.Error()
	}
	relFilter := strings.ToLower(fmt.Sprintf("%v", args["relation_filter"]))
	if relFilter == "<nil>" {
		relFilter = ""
	}
	budget := intArg(args, "token_budget", 2000)

	n := g.Nodes[id]
	lines := []string{fmt.Sprintf("Neighbors of %s:", n.Label)}

	for _, adj := range g.adj[id] {
		if relFilter != "" && !strings.Contains(strings.ToLower(adj.edge.Relation), relFilter) {
			continue
		}
		nb := g.Nodes[adj.nodeID]
		if nb == nil {
			continue
		}
		if adj.outbound {
			lines = append(lines, fmt.Sprintf("  --> %s  [%s] [%s]  (%s)",
				nb.Label, adj.edge.Relation, confidenceTag(adj.edge), nb.SourceFile))
		} else {
			lines = append(lines, fmt.Sprintf("  <-- %s  [%s] [%s]  (%s)",
				nb.Label, adj.edge.Relation, confidenceTag(adj.edge), nb.SourceFile))
		}
	}

	return cutToBudget(lines, budget, "Narrow with relation_filter or use get_node for a specific symbol")
}

// toolGraphStats implements `graph_stats`: summary statistics.
// Mirrors graphify _tool_graph_stats.
func toolGraphStats(g *Graph, _ map[string]any) string {
	return g.Stats()
}

// toolGodNodes implements `god_nodes`: most connected nodes.
// Mirrors graphify _tool_god_nodes.
func toolGodNodes(g *Graph, args map[string]any) string {
	topN := intArg(args, "top_n", 10)
	ids := g.GodNodes(topN)
	lines := []string{"God nodes (most connected):"}
	for i, id := range ids {
		n := g.Nodes[id]
		lines = append(lines, fmt.Sprintf("  %d. %s — degree %d  [%s]",
			i+1, n.Label, g.Degree(id), n.SourceFile))
	}
	return strings.Join(lines, "\n")
}

// toolShortestPath implements `shortest_path`: BFS path between two nodes.
// Mirrors graphify _tool_shortest_path / _shortest_path_text.
func toolShortestPath(g *Graph, args map[string]any) string {
	sourceRaw, _ := args["source"].(string)
	targetRaw, _ := args["target"].(string)
	if sourceRaw == "" || targetRaw == "" {
		return "error: source and target are required"
	}

	srcID, err := g.ResolveNode(sourceRaw)
	if err != nil {
		return fmt.Sprintf("source: %v", err)
	}
	tgtID, err := g.ResolveNode(targetRaw)
	if err != nil {
		return fmt.Sprintf("target: %v", err)
	}

	maxHops := intArg(args, "max_hops", 8)
	undirected := boolArg(args, "undirected", false)

	path, rels, err := shortestPath(g, srcID, tgtID, maxHops, undirected)
	if err != nil {
		return err.Error()
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Shortest path (%d hops):\n", len(path)-1))
	for i, id := range path {
		n := g.Nodes[id]
		label := id
		if n != nil {
			label = n.Label
		}
		if i == 0 {
			sb.WriteString(fmt.Sprintf("  %s\n", label))
		} else {
			sb.WriteString(fmt.Sprintf("    --[%s]--> %s\n", rels[i-1], label))
		}
	}
	return sb.String()
}

// toolAffected implements `affected`: reverse traversal from a node.
// Mirrors graphify _tool_affected / format_affected.
func toolAffected(g *Graph, args map[string]any) string {
	target, _ := args["target"].(string)
	if strings.TrimSpace(target) == "" {
		return "Provide a target (node id, label or file path)."
	}

	id, err := g.ResolveNode(target)
	if err != nil {
		return err.Error()
	}

	depth := intArg(args, "depth", 2)
	if depth < 1 {
		depth = 1
	}
	if depth > 6 {
		depth = 6
	}

	var relations []string
	if rv, ok := args["relations"]; ok {
		switch v := rv.(type) {
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok {
					relations = append(relations, s)
				}
			}
		case string:
			relations = []string{v}
		}
	}
	if len(relations) == 0 {
		relations = defaultAffectedRelations
	}

	n := g.Nodes[id]
	visited, edges := reverseBFS(g, id, depth, relations)
	delete(visited, id) // exclude the seed from "affected"

	if len(visited) == 0 {
		return fmt.Sprintf("No nodes affected by %s within depth %d.", n.Label, depth)
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Nodes affected by changes to %s (depth=%d, %d found):\n\n",
		n.Label, depth, len(visited)))

	// Group by relation.
	callers := map[string][]string{}
	for _, e := range edges {
		if e.tgt == id || (visited[e.src] && e.tgt != id) {
			callers[e.rel] = append(callers[e.rel], e.src)
		}
	}
	for rel, ids := range callers {
		sb.WriteString(fmt.Sprintf("Via %s:\n", rel))
		for _, affID := range ids {
			an := g.Nodes[affID]
			if an != nil {
				sb.WriteString(fmt.Sprintf("  %s  [%s]\n", an.Label, an.SourceFile))
			}
		}
	}
	return sb.String()
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func nodeArg(args map[string]any) string {
	for _, key := range []string{"label", "node_id", "id"} {
		if v, ok := args[key]; ok {
			if s, ok := v.(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

func intArg(args map[string]any, key string, def int) int {
	v, ok := args[key]
	if !ok {
		return def
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	}
	return def
}

func boolArg(args map[string]any, key string, def bool) bool {
	v, ok := args[key]
	if !ok {
		return def
	}
	switch b := v.(type) {
	case bool:
		return b
	case string:
		return b == "true" || b == "1" || b == "yes"
	}
	return def
}

func seedLabels(g *Graph, seeds []string) string {
	var labels []string
	for _, id := range seeds {
		if n, ok := g.Nodes[id]; ok {
			labels = append(labels, n.Label)
		} else {
			labels = append(labels, id)
		}
	}
	return strings.Join(labels, ", ")
}

func cutToBudget(lines []string, budget int, hint string) string {
	var out []string
	chars := 0
	for _, l := range lines {
		chars += len(l)
		out = append(out, l)
		if chars*4/16 >= budget {
			out = append(out, fmt.Sprintf("… truncated (%s)", hint))
			break
		}
	}
	return strings.Join(out, "\n")
}
