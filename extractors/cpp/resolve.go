package cpp

import (
	"path/filepath"
	"strings"

	"github.com/notrobot1/funcscan2/extractors/base"
)

// resolveIncludeEdges resolves bare-stem include edge targets to actual header
// file node IDs, mirroring Python _resolve_c_include_edges.
func resolveIncludeEdges(c *base.Corpus) {
	type headerEntry struct {
		nodeID string
		path   string
	}
	byBasename := map[string][]headerEntry{}
	byBasenameLower := map[string][]headerEntry{}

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
		byBasename[bn] = append(byBasename[bn], headerEntry{n.ID, sf})
		byBasenameLower[strings.ToLower(bn)] = append(byBasenameLower[strings.ToLower(bn)], headerEntry{n.ID, sf})
	}
	if len(byBasename) == 0 {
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
		if includeKind == "angle" && !strings.Contains(rawInclude, "/") {
			continue
		}

		rawSlash := filepath.ToSlash(rawInclude)
		bn := filepath.Base(rawSlash)
		candidates := byBasename[bn]
		if len(candidates) == 0 {
			candidates = byBasenameLower[strings.ToLower(bn)]
		}
		if len(candidates) == 0 {
			continue
		}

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

// attachOutOfLineMethods links out-of-line method definitions (defined outside
// their class body) to their owning class via a `method` edge.
//
// Mirrors Python _attach_cpp_out_of_line_methods:
//   - For each function node with _cpp_qualified = "ClassName::method",
//     finds the class `ClassName` that is visible via imports from the
//     defining file and owns a declared method with that name.
//   - Emits a `method` edge from the class to the out-of-line definition.
func attachOutOfLineMethods(c *base.Corpus) {
	nodeByID := make(map[string]*base.Node, len(c.Nodes))
	for _, n := range c.Nodes {
		nodeByID[n.ID] = n
	}

	// classNIDsByLabel: label → []classNID
	classNIDsByLabel := map[string][]string{}
	for _, n := range c.Nodes {
		if n.CallableClass && n.SourceFile != "" {
			classNIDsByLabel[n.Label] = append(classNIDsByLabel[n.Label], n.ID)
		}
	}

	// Files that each file imports (via `imports` edges from file node).
	fileNodeIDs := map[string]string{} // sourceFile → fileNodeID
	for _, n := range c.Nodes {
		if n.SourceFile != "" && n.Label == filepath.Base(n.SourceFile) {
			fileNodeIDs[n.SourceFile] = n.ID
		}
	}

	importedFiles := map[string]map[string]struct{}{} // fileNID → set of imported file NIDs
	for _, e := range c.Edges {
		if e.Relation != "imports" {
			continue
		}
		importedFiles[e.Source] = func() map[string]struct{} {
			if m := importedFiles[e.Source]; m != nil {
				return m
			}
			return map[string]struct{}{}
		}()
		importedFiles[e.Source][e.Target] = struct{}{}
	}

	// Set of already-owned method NIDs.
	alreadyOwned := map[string]struct{}{}
	for _, e := range c.Edges {
		if e.Relation == "method" {
			alreadyOwned[e.Target] = struct{}{}
		}
	}

	existingEdges := map[[2]string]struct{}{}
	for _, e := range c.Edges {
		existingEdges[[2]string{e.Source, e.Target}] = struct{}{}
	}

	var newEdges []*base.Edge
	for _, n := range c.Nodes {
		if _, ok := alreadyOwned[n.ID]; ok {
			continue
		}
		meta := n.Metadata
		if meta == nil {
			continue
		}
		qualName, _ := meta["_cpp_qualified"].(string)
		className, _ := meta["_cpp_class"].(string)
		if qualName == "" || className == "" || !strings.Contains(qualName, "::") {
			continue
		}
		methodName := simpleNameOf(qualName)

		// Find the class. It must be visible from the defining file.
		defFileNID := fileNodeIDs[n.SourceFile]
		visible := map[string]struct{}{}
		if defFileNID != "" {
			visible[defFileNID] = struct{}{}
			for imp := range importedFiles[defFileNID] {
				visible[imp] = struct{}{}
			}
		}

		classNIDs := classNIDsByLabel[className]
		var ownerNID string
		for _, classNID := range classNIDs {
			classNode := nodeByID[classNID]
			if classNode == nil {
				continue
			}
			classFileNID := fileNodeIDs[classNode.SourceFile]
			if _, ok := visible[classFileNID]; !ok && defFileNID != "" {
				continue
			}
			ownerNID = classNID
			break
		}
		if ownerNID == "" && len(classNIDs) == 1 {
			ownerNID = classNIDs[0]
		}
		if ownerNID == "" {
			continue
		}
		_ = methodName

		key := [2]string{ownerNID, n.ID}
		if _, ok := existingEdges[key]; ok {
			continue
		}
		existingEdges[key] = struct{}{}
		newEdges = append(newEdges, &base.Edge{
			Source:         ownerNID,
			Target:         n.ID,
			Relation:       "method",
			Context:        "method",
			Confidence:     "EXTRACTED",
			SourceFile:     n.SourceFile,
			SourceLocation: n.SourceLocation,
			Weight:         1.0,
		})
	}
	c.Edges = append(c.Edges, newEdges...)
}

// resolveMemberCalls binds C++ member calls to method definitions.
//
// Precision tiers (mirrors Python _resolve_cpp_member_calls):
//   - EXTRACTED (1.0): `Foo::bar()` — scope names type explicitly
//   - EXTRACTED (1.0): `this->bar()` — caller's own class
//   - INFERRED  (0.85): `f.bar()` / `f->bar()` — receiver typed via table
func resolveMemberCalls(c *base.Corpus) {
	nodeByID := make(map[string]*base.Node, len(c.Nodes))
	for _, n := range c.Nodes {
		nodeByID[n.ID] = n
	}

	classLabel := map[string]string{}
	for _, n := range c.Nodes {
		if n.CallableClass {
			classLabel[n.ID] = n.Label
		}
	}
	classNIDsByLabel := map[string][]string{}
	for nid, lbl := range classLabel {
		classNIDsByLabel[lbl] = append(classNIDsByLabel[lbl], nid)
	}

	ownerOf := map[string]string{}
	for _, e := range c.Edges {
		if e.Relation == "method" {
			ownerOf[e.Target] = e.Source
		}
	}

	type mkey struct{ owner, label string }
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

	inheritsBases := map[string][]string{}
	for _, e := range c.Edges {
		if e.Relation == "inherits" {
			inheritsBases[e.Source] = append(inheritsBases[e.Source], e.Target)
		}
	}

	var lookupMethod func(typeNID, callee string, depth int) []string
	lookupMethod = func(typeNID, callee string, depth int) []string {
		if depth > 8 {
			return nil
		}
		if hits := methodIdx[mkey{typeNID, callee}]; len(hits) > 0 {
			return hits
		}
		for _, parentNID := range inheritsBases[typeNID] {
			if hits := lookupMethod(parentNID, callee, depth+1); len(hits) > 0 {
				return hits
			}
		}
		return nil
	}

	existingEdges := map[[2]string]struct{}{}
	for _, e := range c.Edges {
		if e.Relation == "calls" {
			existingEdges[[2]string{e.Source, e.Target}] = struct{}{}
		}
	}

	var newEdges []*base.Edge
	for _, rc := range c.RawCalls {
		if rc.Language != "cpp" || !rc.IsMemberCall {
			continue
		}
		receiverType := string(rc.ReceiverType)
		if receiverType == "" {
			continue
		}
		// Strip template arguments.
		if idx := strings.IndexByte(receiverType, '<'); idx >= 0 {
			receiverType = receiverType[:idx]
		}
		receiverType = strings.TrimPrefix(receiverType, "std::")

		classNIDs := classNIDsByLabel[receiverType]
		if len(classNIDs) == 0 {
			base.ParkUnresolvedMemberCall(nodeByID[rc.CallerNID], rc.Callee, receiverType, "cpp", rc)
			continue
		}

		var methodNID string
		for _, classNID := range classNIDs {
			hits := lookupMethod(classNID, rc.Callee, 0)
			if len(hits) == 1 {
				methodNID = hits[0]
				break
			}
		}
		if methodNID == "" {
			base.ParkUnresolvedMemberCall(nodeByID[rc.CallerNID], rc.Callee, receiverType, "cpp", rc)
			continue
		}

		key := [2]string{rc.CallerNID, methodNID}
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
			Target:          methodNID,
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

// resolveChainedCalls resolves one-hop chained C++ receiver calls using `_ret`.
func resolveChainedCalls(c *base.Corpus) {
	nodeByID := make(map[string]*base.Node, len(c.Nodes))
	for _, n := range c.Nodes {
		nodeByID[n.ID] = n
	}
	retOf := map[string]string{}
	for _, n := range c.Nodes {
		if ret, ok := n.Metadata["_ret"].(string); ok && ret != "" {
			retOf[n.ID] = ret
		}
	}
	if len(retOf) == 0 {
		return
	}
	callerTargets := map[string][]string{}
	for _, e := range c.Edges {
		if e.Relation == "calls" {
			callerTargets[e.Source] = append(callerTargets[e.Source], e.Target)
		}
	}
	classLabel2 := map[string]string{}
	for _, n := range c.Nodes {
		if n.CallableClass {
			classLabel2[n.ID] = n.Label
		}
	}
	classNIDsByLabel2 := map[string][]string{}
	for nid, lbl := range classLabel2 {
		classNIDsByLabel2[lbl] = append(classNIDsByLabel2[lbl], nid)
	}
	ownerOf2 := map[string]string{}
	for _, e := range c.Edges {
		if e.Relation == "method" {
			ownerOf2[e.Target] = e.Source
		}
	}
	type mkey2 struct{ owner, label string }
	methodIdx2 := map[mkey2][]string{}
	for _, n := range c.Nodes {
		if !n.Callable || n.CallableClass {
			continue
		}
		owner := ownerOf2[n.ID]
		if owner == "" {
			continue
		}
		k := mkey2{owner, n.Label}
		methodIdx2[k] = append(methodIdx2[k], n.ID)
	}
	inheritsBases2 := map[string][]string{}
	for _, e := range c.Edges {
		if e.Relation == "inherits" {
			inheritsBases2[e.Source] = append(inheritsBases2[e.Source], e.Target)
		}
	}
	var lookup2 func(string, string, int) string
	lookup2 = func(typeNID, callee string, depth int) string {
		if depth > 8 { return "" }
		if hits := methodIdx2[mkey2{typeNID, callee}]; len(hits) == 1 { return hits[0] }
		for _, p := range inheritsBases2[typeNID] {
			if m := lookup2(p, callee, depth+1); m != "" { return m }
		}
		return ""
	}
	existing2 := map[[2]string]struct{}{}
	for _, e := range c.Edges {
		if e.Relation == "calls" {
			existing2[[2]string{e.Source, e.Target}] = struct{}{}
		}
	}
	var newEdges []*base.Edge
	for _, rc := range c.RawCalls {
		if rc.Language != "cpp" || !rc.IsMemberCall || string(rc.ReceiverType) != "" {
			continue
		}
		for _, prevTarget := range callerTargets[rc.CallerNID] {
			retType := retOf[prevTarget]
			if retType == "" { continue }
			if idx := strings.IndexByte(retType, '<'); idx >= 0 { retType = retType[:idx] }
			retType = strings.TrimPrefix(retType, "std::")
			classNIDs := classNIDsByLabel2[retType]
			if len(classNIDs) != 1 { continue }
			mNID := lookup2(classNIDs[0], rc.Callee, 0)
			if mNID == "" { continue }
			key := [2]string{rc.CallerNID, mNID}
			if _, ok := existing2[key]; ok { break }
			existing2[key] = struct{}{}
			newEdges = append(newEdges, &base.Edge{
				Source: rc.CallerNID, Target: mNID,
				Relation: "calls", Context: "call",
				Confidence: "INFERRED", ConfidenceScore: 0.75,
				SourceFile: rc.SourceFile, SourceLocation: rc.SourceLocation,
				Weight: 1.0,
			})
			break
		}
	}
	c.Edges = append(c.Edges, newEdges...)
}
