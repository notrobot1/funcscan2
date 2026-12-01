// Package funcscan2mcp: graph loading and in-memory representation.
package mcp

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
)

// ── JSON types (match funcscan2 base.Node / base.Edge JSON output) ────────────

type jsonNode struct {
	ID             string         `json:"id"`
	Label          string         `json:"label"`
	FileType       string         `json:"file_type"`
	SourceFile     string         `json:"source_file"`
	SourceLocation string         `json:"source_location"`
	Type           string         `json:"type,omitempty"`
	Callable       bool           `json:"_callable,omitempty"`
	CallableClass  bool           `json:"_callable_class,omitempty"`
	Metadata       map[string]any `json:"metadata,omitempty"`
}

type jsonEdge struct {
	Source          string  `json:"source"`
	Target          string  `json:"target"`
	Relation        string  `json:"relation"`
	Context         string  `json:"context,omitempty"`
	Confidence      string  `json:"confidence"`
	ConfidenceScore float64 `json:"confidence_score,omitempty"`
	SourceFile      string  `json:"source_file"`
	SourceLocation  string  `json:"source_location"`
	Weight          float64 `json:"weight"`
}

type graphJSON struct {
	Nodes []*jsonNode `json:"nodes"`
	Edges []*jsonEdge `json:"edges"`
}

// ── In-memory graph ───────────────────────────────────────────────────────────

type adjEntry struct {
	nodeID   string
	edge     *jsonEdge
	outbound bool // true = this node is source, false = this node is target
}

// Graph is the in-memory representation of a code graph.
type Graph struct {
	Nodes map[string]*jsonNode // id → node
	Edges []*jsonEdge

	// adj: id → list of adjacent entries (both directions).
	adj map[string][]adjEntry

	// labelIndex: normalized label → []id (for label-based lookup).
	labelIndex map[string][]string

	// fileIndex: source_file → []id.
	fileIndex map[string][]string

	path string // path to graph.json
}

// LoadGraph reads graph.json and builds the in-memory graph.
func LoadGraph(path string) (*Graph, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var gj graphJSON
	if err := json.Unmarshal(data, &gj); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}

	g := &Graph{
		Nodes:      make(map[string]*jsonNode, len(gj.Nodes)),
		Edges:      gj.Edges,
		adj:        make(map[string][]adjEntry, len(gj.Nodes)),
		labelIndex: make(map[string][]string),
		fileIndex:  make(map[string][]string),
		path:       path,
	}

	for _, n := range gj.Nodes {
		g.Nodes[n.ID] = n
		key := normLabel(n.Label)
		g.labelIndex[key] = append(g.labelIndex[key], n.ID)
		if n.SourceFile != "" {
			g.fileIndex[n.SourceFile] = append(g.fileIndex[n.SourceFile], n.ID)
		}
	}

	for _, e := range gj.Edges {
		g.adj[e.Source] = append(g.adj[e.Source], adjEntry{e.Target, e, true})
		g.adj[e.Target] = append(g.adj[e.Target], adjEntry{e.Source, e, false})
	}

	return g, nil
}

// Stats returns a simple statistics string.
func (g *Graph) Stats() string {
	total := len(g.Edges)
	if total == 0 {
		total = 1
	}
	extracted, inferred, ambiguous := 0, 0, 0
	for _, e := range g.Edges {
		switch e.Confidence {
		case "EXTRACTED":
			extracted++
		case "INFERRED":
			inferred++
		default:
			ambiguous++
		}
	}
	return fmt.Sprintf(
		"Nodes: %d\nEdges: %d\nEXTRACTED: %d%%\nINFERRED: %d%%\nAMBIGUOUS: %d%%",
		len(g.Nodes), len(g.Edges),
		extracted*100/total, inferred*100/total, ambiguous*100/total,
	)
}

// GodNodes returns the top N nodes by degree.
func (g *Graph) GodNodes(n int) []string {
	type nd struct {
		id  string
		deg int
	}
	var nodes []nd
	for id := range g.Nodes {
		nodes = append(nodes, nd{id, len(g.adj[id])})
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].deg > nodes[j].deg })
	if n > len(nodes) {
		n = len(nodes)
	}
	out := make([]string, n)
	for i := range out {
		out[i] = nodes[i].id
	}
	return out
}

// Degree returns the total degree of a node.
func (g *Graph) Degree(id string) int { return len(g.adj[id]) }

// ResolveNode looks up a node by id or by label (case-insensitive).
// Returns (id, error). error is non-nil when no unique match is found.
func (g *Graph) ResolveNode(query string) (string, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return "", fmt.Errorf("empty query")
	}
	// Exact id match.
	if _, ok := g.Nodes[query]; ok {
		return query, nil
	}
	// Label match.
	key := normLabel(query)
	ids := g.labelIndex[key]
	if len(ids) == 1 {
		return ids[0], nil
	}
	if len(ids) > 1 {
		return "", fmt.Errorf("ambiguous: %d nodes match %q (ids: %s)",
			len(ids), query, strings.Join(ids[:min(3, len(ids))], ", "))
	}
	// Partial label match.
	var partial []string
	for label, labelIDs := range g.labelIndex {
		if strings.Contains(label, key) {
			partial = append(partial, labelIDs...)
		}
	}
	if len(partial) == 1 {
		return partial[0], nil
	}
	if len(partial) > 1 {
		return "", fmt.Errorf("ambiguous: %d partial matches for %q", len(partial), query)
	}
	return "", fmt.Errorf("no node found for %q", query)
}

func normLabel(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimSuffix(s, "()")
	s = strings.TrimPrefix(s, ".")
	return s
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
