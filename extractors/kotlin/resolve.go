package kotlin

import (
	"strings"

	"github.com/notrobot1/funcscan2/extractors/base"
)

// resolveImportTargets rewrites import edge targets from bare last-segment IDs
// to the actual node ID of the imported symbol.
//
// _import_kotlin stamps a RawCall with Callee="__import__", Receiver=simpleName,
// ImportPath=fqn, FieldOwner=alias. Here we rewrite the corresponding "imports"
// edge target to the matched node ID when exactly one candidate exists in the
// package — the single-candidate guard from Python _resolve_kotlin_import_targets.
func resolveImportTargets(c *base.Corpus) {
	// Build package → {label → []nodeID} index from metadata["namespace"].
	pkgIndex := map[string]map[string][]string{}
	for _, n := range c.Nodes {
		if n.SourceFile == "" || n.Type == "namespace" {
			continue
		}
		label := cleanLabel(n.Label)
		if label == "" || strings.HasPrefix(label, ".") {
			continue
		}
		pkg, _ := n.Metadata["namespace"].(string)
		if pkg == "" {
			continue
		}
		if pkgIndex[pkg] == nil {
			pkgIndex[pkg] = map[string][]string{}
		}
		pkgIndex[pkg][label] = append(pkgIndex[pkg][label], n.ID)
	}

	// Extract import metadata from __import__ RawCall markers.
	type importMeta struct{ fqn, alias, file string }
	var imports []importMeta
	var remaining []*base.RawCall
	for _, rc := range c.RawCalls {
		if rc.Language == "kotlin" && rc.Callee == "__import__" {
			imports = append(imports, importMeta{
				fqn:   string(rc.ImportPath),
				alias: string(rc.FieldOwner),
				file:  rc.SourceFile,
			})
		} else {
			remaining = append(remaining, rc)
		}
	}
	c.RawCalls = remaining

	// file → []importMeta
	fileImports := map[string][]importMeta{}
	for _, imp := range imports {
		fileImports[imp.file] = append(fileImports[imp.file], imp)
	}

	// Rewrite import edge targets.
	for _, e := range c.Edges {
		if e.Relation != "imports" || !isKotlinFile(e.SourceFile) {
			continue
		}
		for _, imp := range fileImports[e.SourceFile] {
			parts := strings.Split(imp.fqn, ".")
			if len(parts) < 2 {
				continue
			}
			name := parts[len(parts)-1]
			pkg := strings.Join(parts[:len(parts)-1], ".")
			candidates := pkgIndex[pkg][name]
			if len(candidates) == 1 {
				e.Target = candidates[0]
			}
			break
		}
	}
}

// resolveQualifiedCalls resolves Kotlin fully-qualified call expressions.
//
// `com.example.nav.NavGraph()` or `Pkg.method()` are stored as RawCalls with
// FieldOwner = "qualified_prefix:<prefix>" (emitted by recordNavCall when the
// entire receiver chain is bare identifiers). This pass resolves them using
// the package index built from metadata["namespace"] on nodes.
//
// Mirrors Python _resolve_kotlin_qualified_calls: single-candidate guard at
// every step, EXTRACTED confidence for unique FQN matches.
func resolveQualifiedCalls(c *base.Corpus) {
	// Build package index: pkg → {label → []nodeID}
	pkgCallables := map[string]map[string][]string{}  // top-level callables
	pkgTypes := map[string]map[string][]string{}       // top-level classes
	for _, n := range c.Nodes {
		if n.SourceFile == "" {
			continue
		}
		pkg, _ := n.Metadata["namespace"].(string)
		if pkg == "" {
			continue
		}
		label := cleanLabel(n.Label)
		if label == "" {
			continue
		}
		if n.Callable && !n.CallableClass {
			if pkgCallables[pkg] == nil {
				pkgCallables[pkg] = map[string][]string{}
			}
			pkgCallables[pkg][label] = append(pkgCallables[pkg][label], n.ID)
		}
		if n.CallableClass {
			if pkgTypes[pkg] == nil {
				pkgTypes[pkg] = map[string][]string{}
			}
			pkgTypes[pkg][label] = append(pkgTypes[pkg][label], n.ID)
		}
	}

	// Method index: classNID → {methodLabel → []methodNID}
	ownerOf := map[string]string{}
	for _, e := range c.Edges {
		if e.Relation == "method" {
			ownerOf[e.Target] = e.Source
		}
	}
	type methodKey struct{ owner, label string }
	methodIndex := map[methodKey][]string{}
	for _, n := range c.Nodes {
		if !n.Callable || n.CallableClass {
			continue
		}
		owner := ownerOf[n.ID]
		if owner == "" {
			continue
		}
		k := methodKey{owner, cleanLabel(n.Label)}
		methodIndex[k] = append(methodIndex[k], n.ID)
	}

	existingEdges := map[[2]string]struct{}{}
	for _, e := range c.Edges {
		if e.Relation == "calls" {
			existingEdges[[2]string{e.Source, e.Target}] = struct{}{}
		}
	}

	var newEdges []*base.Edge
	for _, rc := range c.RawCalls {
		if rc.Language != "kotlin" || !rc.IsMemberCall {
			continue
		}
		prefix := strings.TrimPrefix(string(rc.FieldOwner), "qualified_prefix:")
		if !strings.HasPrefix(string(rc.FieldOwner), "qualified_prefix:") || prefix == "" {
			continue
		}
		callee := cleanLabel(rc.Callee)
		callerNID := rc.CallerNID

		var candidates []string

		// Case 1: prefix is a known package → look for top-level callable or class.
		if callables := pkgCallables[prefix]; len(callables[callee]) == 1 {
			candidates = callables[callee]
		} else if types := pkgTypes[prefix]; len(types[callee]) == 1 {
			candidates = types[callee]
		} else {
			// Case 2: prefix = pkg.TypeName → look for method on that type.
			lastDot := strings.LastIndex(prefix, ".")
			if lastDot < 0 {
				continue
			}
			pkg := prefix[:lastDot]
			typeName := prefix[lastDot+1:]
			typeNIDs := pkgTypes[pkg][typeName]
			if len(typeNIDs) != 1 {
				continue
			}
			methods := methodIndex[methodKey{typeNIDs[0], callee}]
			if len(methods) == 1 {
				candidates = methods
			}
		}

		if len(candidates) != 1 {
			continue
		}
		key := [2]string{callerNID, candidates[0]}
		if _, ok := existingEdges[key]; ok {
			continue
		}
		existingEdges[key] = struct{}{}
		newEdges = append(newEdges, &base.Edge{
			Source:          callerNID,
			Target:          candidates[0],
			Relation:        "calls",
			Context:         "call",
			Confidence:      "EXTRACTED",
			ConfidenceScore: 1.0,
			SourceFile:      rc.SourceFile,
			SourceLocation:  rc.SourceLocation,
			Weight:          1.0,
		})
	}
	c.Edges = append(c.Edges, newEdges...)
}

// resolveMemberCalls binds Kotlin `Receiver.method()` calls where the receiver
// is a known class/object declared in the corpus.
//
// Precision tiers (mirrors Python _resolve_kotlin_member_calls):
//   - EXTRACTED (1.0): receiver is a capitalized object/class name, ReceiverBound=true
//   - INFERRED  (0.85): receiver typed via field/param table
//
// Kotlin objects (singletons) are matched by their type name explicitly.
// Overloads of the same method on the same type collapse to one node
// (Kotlin doesn't have Java-style overloading by type, only by arity);
// when multiple distinct overloads exist and their arity matches the call,
// the first declared wins.
func resolveMemberCalls(c *base.Corpus) {
	nodeByID := make(map[string]*base.Node, len(c.Nodes))
	for _, n := range c.Nodes {
		nodeByID[n.ID] = n
	}

	// classLabel: classNID → label
	classLabel := map[string]string{}
	for _, n := range c.Nodes {
		if n.CallableClass && isJVMFile(c, n.SourceFile) {
			classLabel[n.ID] = n.Label
		}
	}

	// classNIDsByLabel: label → []classNID
	classNIDsByLabel := map[string][]string{}
	for nid, lbl := range classLabel {
		classNIDsByLabel[lbl] = append(classNIDsByLabel[lbl], nid)
	}

	// objectNIDsByLabel: label → []classNID (Kotlin objects/singletons)
	objectNIDsByLabel := map[string][]string{}
	for _, n := range c.Nodes {
		if n.CallableClass && n.Metadata != nil {
			if _, isObj := n.Metadata["kotlin_object"]; isObj {
				objectNIDsByLabel[n.Label] = append(objectNIDsByLabel[n.Label], n.ID)
			}
		}
	}

	// ownerOf: methodNID → classNID
	ownerOf := map[string]string{}
	for _, e := range c.Edges {
		if e.Relation == "method" {
			ownerOf[e.Target] = e.Source
		}
	}

	type methodKey struct{ ownerNID, methodLabel string }
	methodIndex := map[methodKey][]string{}
	for _, n := range c.Nodes {
		if !n.Callable || n.CallableClass {
			continue
		}
		owner := ownerOf[n.ID]
		if owner == "" || classLabel[owner] == "" {
			continue
		}
		k := methodKey{owner, cleanLabel(n.Label)}
		methodIndex[k] = append(methodIndex[k], n.ID)
	}

	// Inheritance chain.
	inherits := map[string][]string{}
	for _, e := range c.Edges {
		if e.Relation == "inherits" || e.Relation == "implements" {
			inherits[e.Source] = append(inherits[e.Source], e.Target)
		}
	}

	var lookupMethod func(typeNID, method string, depth int) []string
	lookupMethod = func(typeNID, method string, depth int) []string {
		if depth > 8 {
			return nil
		}
		if hits := methodIndex[methodKey{typeNID, method}]; len(hits) > 0 {
			return hits
		}
		for _, parentNID := range inherits[typeNID] {
			if result := lookupMethod(parentNID, method, depth+1); len(result) > 0 {
				return result
			}
		}
		return nil
	}

	// Dedup: Kotlin overloads may resolve to same node ID.
	dedup := func(hits []string) []string {
		seen := map[string]struct{}{}
		var out []string
		for _, h := range hits {
			if _, ok := seen[h]; !ok {
				seen[h] = struct{}{}
				out = append(out, h)
			}
		}
		return out
	}

	existingEdges := map[[2]string]struct{}{}
	for _, e := range c.Edges {
		if e.Relation == "calls" {
			existingEdges[[2]string{e.Source, e.Target}] = struct{}{}
		}
	}

	var newEdges []*base.Edge
	for _, rc := range c.RawCalls {
		if rc.Language != "kotlin" || !rc.IsMemberCall {
			continue
		}

		receiverType := string(rc.ReceiverType)
		callee := cleanLabel(rc.Callee)

		// Extract kotlin_object_receiver marker.
		objectReceiver := ""
		if strings.HasPrefix(string(rc.FieldOwner), "kotlin_object_receiver:") {
			objectReceiver = strings.TrimPrefix(string(rc.FieldOwner), "kotlin_object_receiver:")
		}

		if receiverType == "" && objectReceiver == "" {
			continue
		}
		if idx := strings.IndexByte(receiverType, '<'); idx >= 0 {
			receiverType = receiverType[:idx]
		}

		// Determine candidate class NIDs.
		var typeNIDs []string
		exact := false

		if objectReceiver != "" {
			// Object/singleton call: receiver names the type explicitly.
			typeNIDs = classNIDsByLabel[objectReceiver]
			if len(typeNIDs) == 0 {
				typeNIDs = objectNIDsByLabel[objectReceiver]
			}
			exact = len(typeNIDs) == 1
		} else {
			typeNIDs = classNIDsByLabel[receiverType]
			exact = rc.ReceiverBound && len(typeNIDs) == 1
		}

		if len(typeNIDs) != 1 {
			base.ParkUnresolvedMemberCall(nodeByID[rc.CallerNID], rc.Callee, receiverType, "kotlin", rc)
			continue
		}

		hits := lookupMethod(typeNIDs[0], callee, 0)
		unique := dedup(hits)
		if len(unique) == 0 {
			base.ParkUnresolvedMemberCall(nodeByID[rc.CallerNID], rc.Callee, receiverType, "kotlin", rc)
			continue
		}
		// Multiple overloads → take first declared (mirrors Python overloaded case).
		tgt := unique[0]
		if len(unique) > 1 {
			tgt = earliestByLine(unique, nodeByID)
		}

		key := [2]string{rc.CallerNID, tgt}
		if _, ok := existingEdges[key]; ok {
			continue
		}
		existingEdges[key] = struct{}{}

		confidence := "INFERRED"
		score := 0.85
		if exact {
			confidence = "EXTRACTED"
			score = 1.0
		}
		newEdges = append(newEdges, &base.Edge{
			Source:          rc.CallerNID,
			Target:          tgt,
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

// resolveInterfaceDispatch links Kotlin interface methods to implementations.
func resolveInterfaceDispatch(c *base.Corpus) {
	interfaceNIDs := map[string]struct{}{}
	for _, n := range c.Nodes {
		if n.Metadata != nil {
			if lang, _ := n.Metadata["language"].(string); lang == "kotlin" {
				if kind, _ := n.Metadata["kind"].(string); kind == "interface" {
					interfaceNIDs[n.ID] = struct{}{}
				}
			}
		}
	}
	var pairs []base.Implements
	for _, e := range c.Edges {
		if e.Relation == "inherits" || e.Relation == "implements" {
			if _, ok := interfaceNIDs[e.Target]; ok {
				pairs = append(pairs, base.Implements{Impl: e.Source, Interface: e.Target})
			}
		}
	}
	base.ResolveInterfaceDispatch(c, pairs)
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func cleanLabel(label string) string {
	return strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(label), "."), "()")
}

func isKotlinFile(path string) bool {
	return strings.HasSuffix(path, ".kt") || strings.HasSuffix(path, ".kts")
}

func isJVMFile(c *base.Corpus, path string) bool {
	if path == "" || c.LanguageOf == nil {
		return true
	}
	lang := c.LanguageOf(path)
	return lang == nil || lang.FamilyName() == "jvm"
}

func nodeByID(c *base.Corpus, nid string) *base.Node {
	for _, n := range c.Nodes {
		if n.ID == nid {
			return n
		}
	}
	return nil
}

func earliestByLine(nids []string, nodeByID map[string]*base.Node) string {
	best := ""
	bestLine := int(^uint(0) >> 1)
	for _, nid := range nids {
		n := nodeByID[nid]
		if n == nil {
			continue
		}
		ln := parseSourceLine(n.SourceLocation)
		if best == "" || ln < bestLine || (ln == bestLine && nid < best) {
			best = nid
			bestLine = ln
		}
	}
	return best
}

func parseSourceLine(loc string) int {
	if len(loc) > 1 && loc[0] == 'L' {
		n := 0
		for _, ch := range loc[1:] {
			if ch < '0' || ch > '9' {
				break
			}
			n = n*10 + int(ch-'0')
		}
		return n
	}
	return 0
}
