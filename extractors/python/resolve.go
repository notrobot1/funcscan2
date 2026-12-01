package python

import (
	"strings"

	"github.com/notrobot1/funcscan2/extractors/base"
)

// skipCall reports whether a raw call should be dropped by the shared call pass.
func skipCall(rc *base.RawCall) bool {
	if pyBuiltins.has(rc.Callee) {
		return true
	}
	// Skip dunder calls: __repr__, __str__, __len__, etc.
	if strings.HasPrefix(rc.Callee, "__") && strings.HasSuffix(rc.Callee, "__") {
		return true
	}
	return false
}

// filterCallCandidates narrows candidate definitions for a bare (non-member)
// call. Prefers candidates from the same directory, or matching a module alias.
func filterCallCandidates(c *base.Corpus, rc *base.RawCall, candidates []string) ([]string, bool) {
	if len(candidates) == 0 {
		return nil, false
	}
	if len(candidates) == 1 {
		return candidates, false
	}

	// pkg.Foo() — keep only candidates from files matching the alias.
	if string(rc.Receiver) != "" {
		alias := string(rc.Receiver)
		var matching []string
		for _, cid := range candidates {
			n := nodeByIDMap(c, cid)
			if n == nil {
				continue
			}
			if strings.EqualFold(fileBaseStem(n.SourceFile), alias) {
				matching = append(matching, cid)
			}
		}
		if len(matching) > 0 {
			return matching, len(matching) == 1
		}
	}

	// Prefer same directory.
	callerDir := dirOf(rc.SourceFile)
	var sameDir []string
	for _, cid := range candidates {
		n := nodeByIDMap(c, cid)
		if n != nil && dirOf(n.SourceFile) == callerDir {
			sameDir = append(sameDir, cid)
		}
	}
	if len(sameDir) == 1 {
		return sameDir, false
	}
	return candidates, false
}

// ── Member-call resolution ────────────────────────────────────────────────────

// resolveMemberCalls binds self.method() and typed-receiver calls to their
// method declarations. Also handles property reads (rc with _python_attr_read
// context) by targeting only methods marked _py_property.
func resolveMemberCalls(c *base.Corpus) {
	type methodKey struct{ ownerNID, label string }

	byID := make(map[string]*base.Node, len(c.Nodes))
	for _, n := range c.Nodes {
		byID[n.ID] = n
	}

	// ownerOf: methodNID → classNID (from method edges).
	ownerOf := map[string]string{}
	for _, e := range c.Edges {
		if e.Relation == "method" {
			ownerOf[e.Target] = e.Source
		}
	}

	// classNIDsByLabel: class label → []classNID.
	classNIDsByLabel := map[string][]string{}
	for _, n := range c.Nodes {
		if n.CallableClass && isPythonFile(c, n.SourceFile) {
			classNIDsByLabel[n.Label] = append(classNIDsByLabel[n.Label], n.ID)
		}
	}

	// methodIndex: (classNID, bare method name) → []methodNID.
	methodIndex := map[methodKey][]string{}
	for _, n := range c.Nodes {
		if !n.Callable || n.CallableClass {
			continue
		}
		owner := ownerOf[n.ID]
		if owner == "" {
			continue
		}
		bare := bareMethodName(n.Label)
		if bare == "" {
			continue
		}
		k := methodKey{owner, bare}
		methodIndex[k] = append(methodIndex[k], n.ID)
	}

	// supertypes: classNID → []parentNID for inherited method lookup.
	supertypes := map[string][]string{}
	for _, e := range c.Edges {
		if e.Relation == "inherits" {
			supertypes[e.Source] = append(supertypes[e.Source], e.Target)
		}
	}

	// fieldTypes: classNID → (attrName → typeName) from file nodes' GoFields.
	fieldTypes := map[string]map[string]string{}
	for _, n := range c.Nodes {
		for classNID, fields := range n.GoFields {
			if fieldTypes[classNID] == nil {
				fieldTypes[classNID] = map[string]string{}
			}
			for f, t := range fields {
				fieldTypes[classNID][f] = t
			}
		}
	}

	// moduleInstances: collect from file node metadata.
	// py_module_instances: map[string]string stored by python.go on the file node.
	moduleInstances := map[string]map[string]string{} // sourceFile → (varName → className)
	for _, n := range c.Nodes {
		if n.SourceFile != "" && n.Label == fileBase(n.SourceFile) {
			if mi, ok := n.Metadata["py_module_instances"]; ok {
				if m, ok := mi.(map[string]any); ok {
					result := make(map[string]string, len(m))
					for k, v := range m {
						if s, ok := v.(string); ok {
							result[k] = s
						}
					}
					moduleInstances[n.SourceFile] = result
				}
			}
		}
	}

	existing := map[[2]string]bool{}
	for _, e := range c.Edges {
		existing[[2]string{e.Source, e.Target}] = true
	}

	lookupMethod := func(classNID, methodName string, visited map[string]bool) string {
		queue := []string{classNID}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if visited[cur] {
				continue
			}
			visited[cur] = true
			hits := methodIndex[methodKey{cur, methodName}]
			if len(hits) == 1 {
				return hits[0]
			}
			queue = append(queue, supertypes[cur]...)
		}
		return ""
	}

	emit := func(callerNID, targetNID, sourceFile, sourceLoc string, score float64) {
		pair := [2]string{callerNID, targetNID}
		if existing[pair] {
			return
		}
		existing[pair] = true
		confidence := "INFERRED"
		if score >= 1.0 {
			confidence = "EXTRACTED"
		}
		c.Edges = append(c.Edges, &base.Edge{
			Source:          callerNID,
			Target:          targetNID,
			Relation:        "calls",
			Context:         "call",
			Confidence:      confidence,
			ConfidenceScore: score,
			SourceFile:      sourceFile,
			SourceLocation:  sourceLoc,
			Weight:          1.0,
		})
	}

	for _, rc := range c.RawCalls {
		if !rc.IsMemberCall {
			continue
		}
		if !isPythonFile(c, rc.SourceFile) {
			continue
		}

		// Case 1: ReceiverType is known (self.method() or ClassName.method()).
		if typeName := string(rc.ReceiverType); typeName != "" {
			classNIDs := classNIDsByLabel[typeName]
			for _, classNID := range classNIDs {
				targetNID := lookupMethod(classNID, rc.Callee, map[string]bool{})
				if targetNID == "" {
					continue
				}
				score := 0.85
				if rc.ReceiverBound {
					score = 1.0
				}
				emit(rc.CallerNID, targetNID, rc.SourceFile, rc.SourceLocation, score)
			}
			continue
		}

		// Case 2: MemberReceiver — look up field type in the enclosing class.
		if fieldName := string(rc.MemberReceiver); fieldName != "" {
			// Find the enclosing class of the caller.
			callerOwner := ownerOf[rc.CallerNID]

			// Try as self.field.method().
			if callerOwner != "" {
				attrFields := fieldTypes[callerOwner]
				if typeName := attrFields[fieldName]; typeName != "" {
					for _, classNID := range classNIDsByLabel[typeName] {
						targetNID := lookupMethod(classNID, rc.Callee, map[string]bool{})
						if targetNID == "" {
							continue
						}
						emit(rc.CallerNID, targetNID, rc.SourceFile, rc.SourceLocation, 0.75)
					}
					continue
				}
			}

			// Try as module-level instance variable.method().
			if mi := moduleInstances[rc.SourceFile]; mi != nil {
				if typeName := mi[fieldName]; typeName != "" {
					for _, classNID := range classNIDsByLabel[typeName] {
						targetNID := lookupMethod(classNID, rc.Callee, map[string]bool{})
						if targetNID == "" {
							continue
						}
						emit(rc.CallerNID, targetNID, rc.SourceFile, rc.SourceLocation, 0.75)
					}
				}
			}
		}
	}
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func nodeByIDMap(c *base.Corpus, id string) *base.Node {
	for _, n := range c.Nodes {
		if n.ID == id {
			return n
		}
	}
	return nil
}

func isPythonFile(c *base.Corpus, path string) bool {
	_ = c
	ext := strings.ToLower(fileExt(path))
	return ext == ".py" || ext == ".pyi"
}

func fileExt(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '.' {
			return path[i:]
		}
		if path[i] == '/' || path[i] == '\\' {
			break
		}
	}
	return ""
}

func fileBase(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' || path[i] == '\\' {
			return path[i+1:]
		}
	}
	return path
}

func fileBaseStem(path string) string {
	b := fileBase(path)
	if dot := strings.LastIndex(b, "."); dot > 0 {
		return b[:dot]
	}
	return b
}

func dirOf(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' || path[i] == '\\' {
			return path[:i]
		}
	}
	return ""
}

func bareMethodName(label string) string {
	s := strings.TrimSpace(label)
	s = strings.TrimPrefix(s, ".")
	s = strings.TrimSuffix(s, "()")
	return s
}
