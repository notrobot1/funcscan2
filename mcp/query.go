package mcp

import (
	"fmt"
	"sort"
	"strings"
)

// ── Token-based scoring (mirrors graphify _score_nodes) ───────────────────────

// scoreNodes scores every node against query terms. Returns sorted (score, id).
func scoreNodes(g *Graph, terms []string) []string {
	if len(terms) == 0 {
		return nil
	}
	scores := make(map[string]float64, len(g.Nodes))
	for id, n := range g.Nodes {
		s := nodeScore(n, id, terms)
		if s > 0 {
			scores[id] = s
		}
	}
	type pair struct {
		id    string
		score float64
	}
	var ranked []pair
	for id, s := range scores {
		ranked = append(ranked, pair{id, s})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].id < ranked[j].id
	})
	out := make([]string, len(ranked))
	for i, p := range ranked {
		out[i] = p.id
	}
	return out
}

func nodeScore(n *jsonNode, id string, terms []string) float64 {
	text := strings.ToLower(n.Label + " " + n.SourceFile + " " + id)
	var s float64
	for _, t := range terms {
		if strings.Contains(text, t) {
			s += 1.0
		}
		if strings.Contains(strings.ToLower(n.Label), t) {
			s += 0.5 // bonus for label match
		}
	}
	// Boost callable nodes slightly.
	if n.Callable {
		s *= 1.1
	}
	return s
}

func tokenize(query string) []string {
	query = strings.ToLower(query)
	var terms []string
	for _, w := range strings.FieldsFunc(query, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '/' || r == ':' || r == '.' || r == '_'
	}) {
		if len(w) >= 2 {
			terms = append(terms, w)
		}
	}
	return terms
}

// ── BFS traversal ─────────────────────────────────────────────────────────────

type visitedEdge struct {
	src, tgt, rel string
	e             *jsonEdge
}

func bfs(g *Graph, seeds []string, depth int, contextFilter []string) (map[string]bool, []visitedEdge) {
	visited := map[string]bool{}
	var edges []visitedEdge
	seenEdge := map[[2]string]bool{}

	queue := []string{}
	for _, s := range seeds {
		if _, ok := g.Nodes[s]; ok {
			visited[s] = true
			queue = append(queue, s)
		}
	}

	for d := 0; d < depth && len(queue) > 0; d++ {
		var next []string
		for _, id := range queue {
			for _, adj := range g.adj[id] {
				if len(contextFilter) > 0 && !matchesFilter(adj.edge.Relation, contextFilter) {
					continue
				}
				pair := [2]string{adj.edge.Source, adj.edge.Target}
				if !seenEdge[pair] {
					seenEdge[pair] = true
					edges = append(edges, visitedEdge{adj.edge.Source, adj.edge.Target, adj.edge.Relation, adj.edge})
				}
				if !visited[adj.nodeID] {
					visited[adj.nodeID] = true
					next = append(next, adj.nodeID)
				}
			}
		}
		queue = next
	}
	return visited, edges
}

func dfs(g *Graph, seeds []string, depth int, contextFilter []string) (map[string]bool, []visitedEdge) {
	visited := map[string]bool{}
	var edges []visitedEdge
	seenEdge := map[[2]string]bool{}

	var dfsVisit func(id string, d int)
	dfsVisit = func(id string, d int) {
		if d < 0 || visited[id] {
			return
		}
		visited[id] = true
		for _, adj := range g.adj[id] {
			if len(contextFilter) > 0 && !matchesFilter(adj.edge.Relation, contextFilter) {
				continue
			}
			pair := [2]string{adj.edge.Source, adj.edge.Target}
			if !seenEdge[pair] {
				seenEdge[pair] = true
				edges = append(edges, visitedEdge{adj.edge.Source, adj.edge.Target, adj.edge.Relation, adj.edge})
			}
			if !visited[adj.nodeID] {
				dfsVisit(adj.nodeID, d-1)
			}
		}
	}

	for _, s := range seeds {
		dfsVisit(s, depth)
	}
	return visited, edges
}

func matchesFilter(relation string, filters []string) bool {
	rel := strings.ToLower(relation)
	for _, f := range filters {
		if strings.Contains(rel, strings.ToLower(f)) {
			return true
		}
	}
	return false
}

// ── Text output (mirrors graphify _subgraph_to_text) ─────────────────────────

func subgraphToText(g *Graph, nodes map[string]bool, edges []visitedEdge, budget int, seeds []string) string {
	seedSet := map[string]bool{}
	for _, s := range seeds {
		seedSet[s] = true
	}

	// Build per-node edge lists.
	outEdges := map[string][]visitedEdge{}
	inEdges  := map[string][]visitedEdge{}
	for _, e := range edges {
		if nodes[e.src] {
			outEdges[e.src] = append(outEdges[e.src], e)
		}
		if nodes[e.tgt] {
			inEdges[e.tgt] = append(inEdges[e.tgt], e)
		}
	}

	// Sort nodes: seeds first, then by label.
	var nodeIDs []string
	for id := range nodes {
		nodeIDs = append(nodeIDs, id)
	}
	sort.Slice(nodeIDs, func(i, j int) bool {
		ai, aj := seedSet[nodeIDs[i]], seedSet[nodeIDs[j]]
		if ai != aj {
			return ai
		}
		li := g.Nodes[nodeIDs[i]].Label
		lj := g.Nodes[nodeIDs[j]].Label
		return li < lj
	})

	var sb strings.Builder
	approxTokens := 0

	for _, id := range nodeIDs {
		n := g.Nodes[id]
		if n == nil {
			continue
		}
		line := fmt.Sprintf("NODE %s  [%s:%s]", n.Label, n.SourceFile, n.SourceLocation)
		if seedSet[id] {
			line = "* " + line
		}
		sb.WriteString(line + "\n")
		approxTokens += len(line) / 4

		for _, e := range outEdges[id] {
			tgt := g.Nodes[e.tgt]
			if tgt == nil {
				continue
			}
			l := fmt.Sprintf("  --> %s  [%s] [%s]", tgt.Label, e.rel, confidenceTag(e.e))
			sb.WriteString(l + "\n")
			approxTokens += len(l) / 4
		}
		for _, e := range inEdges[id] {
			src := g.Nodes[e.src]
			if src == nil {
				continue
			}
			l := fmt.Sprintf("  <-- %s  [%s] [%s]", src.Label, e.rel, confidenceTag(e.e))
			sb.WriteString(l + "\n")
			approxTokens += len(l) / 4
		}

		if approxTokens*4 >= budget {
			sb.WriteString(fmt.Sprintf("\n… truncated (%d nodes shown, raise token_budget for more)\n", len(nodeIDs)))
			break
		}
	}

	if sb.Len() == 0 {
		return "No matching nodes found."
	}
	return sb.String()
}

func confidenceTag(e *jsonEdge) string {
	switch e.Confidence {
	case "EXTRACTED":
		return "✓"
	case "INFERRED":
		return "~"
	default:
		return "?"
	}
}

// ── Shortest path (BFS, undirected or directed) ───────────────────────────────

func shortestPath(g *Graph, srcID, tgtID string, maxHops int, undirected bool) ([]string, []string, error) {
	if srcID == tgtID {
		return []string{srcID}, nil, nil
	}

	type frame struct {
		id   string
		path []string
		rels []string
	}

	visited := map[string]bool{srcID: true}
	queue := []frame{{srcID, []string{srcID}, nil}}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if len(cur.path) > maxHops+1 {
			break
		}

		for _, adj := range g.adj[cur.id] {
			// Directed: only follow outbound edges.
			if !undirected && !adj.outbound {
				continue
			}
			nb := adj.nodeID
			if nb == tgtID {
				path := append(append([]string{}, cur.path...), nb)
				rels := append(append([]string{}, cur.rels...), adj.edge.Relation)
				return path, rels, nil
			}
			if !visited[nb] {
				visited[nb] = true
				queue = append(queue, frame{
					nb,
					append(append([]string{}, cur.path...), nb),
					append(append([]string{}, cur.rels...), adj.edge.Relation),
				})
			}
		}
	}
	return nil, nil, fmt.Errorf("no path found within %d hops", maxHops)
}

// ── Reverse BFS (affected) ────────────────────────────────────────────────────

var defaultAffectedRelations = []string{"calls", "imports", "imports_from", "references", "depends_on", "inherits", "implements"}

func reverseBFS(g *Graph, seed string, depth int, relations []string) (map[string]bool, []visitedEdge) {
	visited := map[string]bool{}
	var edges []visitedEdge
	seenEdge := map[[2]string]bool{}

	queue := []string{seed}
	visited[seed] = true

	for d := 0; d < depth && len(queue) > 0; d++ {
		var next []string
		for _, id := range queue {
			for _, adj := range g.adj[id] {
				if adj.outbound {
					continue // only inbound edges
				}
				if len(relations) > 0 && !matchesFilter(adj.edge.Relation, relations) {
					continue
				}
				pair := [2]string{adj.edge.Source, adj.edge.Target}
				if !seenEdge[pair] {
					seenEdge[pair] = true
					edges = append(edges, visitedEdge{adj.edge.Source, adj.edge.Target, adj.edge.Relation, adj.edge})
				}
				if !visited[adj.nodeID] {
					visited[adj.nodeID] = true
					next = append(next, adj.nodeID)
				}
			}
		}
		queue = next
	}
	return visited, edges
}
