package clang

import (
	"path/filepath"
	"strings"

	"github.com/notrobot1/funcscan2/extractors/base"
)

// resolveIncludeEdges rewrites unresolved C/C++ include edge targets to the
// actual header file node IDs when a matching file is found in the corpus.
//
// Per-file extraction emits a bare-stem target when a quoted #include can't be
// resolved at extraction time (the header might live in a sibling directory).
// This pass runs corpus-wide and matches by raw_include suffix against
// source_file paths of file nodes, mirroring Python _resolve_c_include_edges.
func resolveIncludeEdges(c *base.Corpus) {
	// Build index: basename → [(nodeID, normalizedPath)]
	type headerEntry struct {
		nodeID string
		path   string // repo-relative path of the header file node
	}
	headersByBasename := map[string][]headerEntry{}
	headersByBasenameLower := map[string][]headerEntry{}

	for _, n := range c.Nodes {
		if n.SourceFile == "" || n.Label != filepath.Base(n.SourceFile) {
			continue
		}
		ext := strings.ToLower(filepath.Ext(n.SourceFile))
		switch ext {
		case ".h", ".hh", ".hpp", ".hxx", ".h++", ".inl":
		default:
			continue
		}
		sf := filepath.ToSlash(n.SourceFile)
		bn := filepath.Base(sf)
		headersByBasename[bn] = append(headersByBasename[bn], headerEntry{n.ID, sf})
		headersByBasenameLower[strings.ToLower(bn)] = append(headersByBasenameLower[strings.ToLower(bn)], headerEntry{n.ID, sf})
	}

	if len(headersByBasename) == 0 {
		return
	}

	for _, e := range c.Edges {
		if e.Relation != "imports" || e.TargetFile != "" {
			continue
		}
		meta := e.Metadata
		if meta == nil {
			continue
		}
		rawInclude, _ := meta["raw_include"].(string)
		includeKind, _ := meta["include_kind"].(string)
		if rawInclude == "" {
			continue
		}
		// Angle includes without a directory component are system headers — skip.
		if includeKind == "angle" && !strings.Contains(rawInclude, "/") {
			continue
		}

		rawSlash := filepath.ToSlash(rawInclude)
		bn := filepath.Base(rawSlash)

		candidates := headersByBasename[bn]
		if len(candidates) == 0 {
			candidates = headersByBasenameLower[strings.ToLower(bn)]
		}
		if len(candidates) == 0 {
			continue
		}

		// If the include has a directory component, filter by path suffix.
		if strings.Contains(rawSlash, "/") {
			var filtered []headerEntry
			for _, h := range candidates {
				if strings.HasSuffix(h.path, rawSlash) {
					filtered = append(filtered, h)
				}
			}
			if len(filtered) > 0 {
				candidates = filtered
			}
		}

		// Tie-break: longest shared directory prefix with including file.
		if len(candidates) > 1 {
			includingDir := filepath.ToSlash(filepath.Dir(e.SourceFile))
			bestScore := -1
			var best headerEntry
			for _, h := range candidates {
				score := sharedDirPrefixLen(includingDir, filepath.ToSlash(filepath.Dir(h.path)))
				if score > bestScore {
					bestScore = score
					best = h
				}
			}
			if bestScore >= 0 {
				candidates = []headerEntry{best}
			}
		}

		if len(candidates) == 1 {
			e.Target = candidates[0].nodeID
		}
	}
}

func sharedDirPrefixLen(a, b string) int {
	aParts := strings.Split(a, "/")
	bParts := strings.Split(b, "/")
	score := 0
	for i := 0; i < len(aParts) && i < len(bParts); i++ {
		if aParts[i] == bParts[i] {
			score++
		} else {
			break
		}
	}
	return score
}

// resolveMemberCalls binds C `obj.method()` / `obj->method()` raw calls to
// their definitions using the struct field-type tables.
func resolveMemberCalls(c *base.Corpus) {
	nodeByID := make(map[string]*base.Node, len(c.Nodes))
	for _, n := range c.Nodes {
		nodeByID[n.ID] = n
	}

	// classLabel: classNID → label
	classLabel := map[string]string{}
	for _, n := range c.Nodes {
		if n.CallableClass {
			classLabel[n.ID] = n.Label
		}
	}

	// classNIDsByLabel: label → []classNID
	classNIDsByLabel := map[string][]string{}
	for nid, lbl := range classLabel {
		classNIDsByLabel[lbl] = append(classNIDsByLabel[lbl], nid)
	}

	// Method index: (classNID, funcLabel) → []funcNID
	type mkey struct{ owner, label string }
	ownerOf := map[string]string{}
	for _, e := range c.Edges {
		if e.Relation == "method" {
			ownerOf[e.Target] = e.Source
		}
	}
	methodIdx := map[mkey][]string{}
	for _, n := range c.Nodes {
		if !n.Callable || n.CallableClass {
			continue
		}
		owner := ownerOf[n.ID]
		if owner == "" {
			continue
		}
		k := mkey{owner, n.Label}
		methodIdx[k] = append(methodIdx[k], n.ID)
	}

	existingEdges := map[[2]string]struct{}{}
	for _, e := range c.Edges {
		if e.Relation == "calls" {
			existingEdges[[2]string{e.Source, e.Target}] = struct{}{}
		}
	}

	var newEdges []*base.Edge
	for _, rc := range c.RawCalls {
		if rc.Language != "c" || !rc.IsMemberCall {
			continue
		}
		receiverType := string(rc.ReceiverType)
		if receiverType == "" {
			continue
		}

		classNIDs := classNIDsByLabel[receiverType]
		if len(classNIDs) != 1 {
			continue
		}
		hits := methodIdx[mkey{classNIDs[0], rc.Callee}]
		if len(hits) != 1 {
			continue
		}
		key := [2]string{rc.CallerNID, hits[0]}
		if _, ok := existingEdges[key]; ok {
			continue
		}
		existingEdges[key] = struct{}{}

		confidence := "INFERRED"
		score := 0.85
		if rc.ReceiverBound {
			confidence = "EXTRACTED"
			score = 1.0
		}
		newEdges = append(newEdges, &base.Edge{
			Source:          rc.CallerNID,
			Target:          hits[0],
			Relation:        "calls",
			Context:         "call",
			Confidence:      confidence,
			ConfidenceScore: score,
			SourceFile:      rc.SourceFile,
			SourceLocation:  rc.SourceLocation,
			Weight:          1.0,
		})
	}
	c.Edges = append(c.Edges, newEdges...)
}
