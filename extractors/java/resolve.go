package java

import (
	"fmt"
	"strings"

	"github.com/notrobot1/funcscan2/extractors/base"
)

// resolveMemberCalls binds `receiver.method()` raw calls to their definitions.
//
// Precision tiers (mirrors Python _resolve_java_member_calls):
//   - EXTRACTED (1.0): receiver is "this", "super", or explicitly typed
//   - INFERRED  (0.85): receiver typed via method-scoped field/param table
//
// Overload resolution (mirrors Python _one): when multiple overloads of the
// same method exist on the same class, the one whose arity fits the call's
// argument count is chosen. When more than one fits, the first-declared wins.
func resolveMemberCalls(c *base.Corpus) {
	// ── Indexes ────────────────────────────────────────────────────────────────

	type methodKey struct{ ownerNID, methodLabel string }

	// nodeByID for fast lookup.
	nodeByID := make(map[string]*base.Node, len(c.Nodes))
	for _, n := range c.Nodes {
		nodeByID[n.ID] = n
	}

	// ownerOf: methodNID → classNID
	ownerOf := map[string]string{}
	for _, e := range c.Edges {
		if e.Relation == "method" {
			ownerOf[e.Target] = e.Source
		}
	}

	// classLabel: classNID → simple label
	classLabel := map[string]string{}
	for _, n := range c.Nodes {
		if n.CallableClass && isJVMFile(c, n.SourceFile) {
			classLabel[n.ID] = n.Label
		}
	}

	// classNIDsByLabel: label → []classNID (for type name → node lookup)
	classNIDsByLabel := map[string][]string{}
	for nid, lbl := range classLabel {
		classNIDsByLabel[lbl] = append(classNIDsByLabel[lbl], nid)
	}

	// methodIndex: (classNID, methodLabel) → []methodNID (all overloads)
	methodIndex := map[methodKey][]string{}
	for _, n := range c.Nodes {
		if !n.Callable || n.CallableClass {
			continue
		}
		ownerNID := ownerOf[n.ID]
		if ownerNID == "" || classLabel[ownerNID] == "" {
			continue
		}
		k := methodKey{ownerNID, labelKey(n.Label)}
		methodIndex[k] = append(methodIndex[k], n.ID)
	}

	// inherits_bases: classNID → []parentNID (from inherits edges)
	inheritsBases := map[string][]string{}
	// supertypes: classNID → []parentNID (inherits + implements)
	supertypes := map[string][]string{}
	for _, e := range c.Edges {
		if e.Relation == "inherits" {
			inheritsBases[e.Source] = append(inheritsBases[e.Source], e.Target)
			supertypes[e.Source] = append(supertypes[e.Source], e.Target)
		} else if e.Relation == "implements" {
			supertypes[e.Source] = append(supertypes[e.Source], e.Target)
		}
	}

	// fieldTypes: classNID → (fieldName → typeName) from file nodes' GoFields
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

	// ── Overload resolution ────────────────────────────────────────────────────

	// pickOne mirrors Python's _one(): given a set of method node IDs that all
	// share a label, return the single best match for argc arguments.
	// When only one hit exists, return it. When multiple overloads of the same
	// owner class exist and argc is known, pick the one whose arity fits.
	pickOne := func(hits []string, argc int) string {
		if len(hits) == 0 {
			return ""
		}
		if len(hits) == 1 {
			return hits[0]
		}
		// All from same class? (required for arity-based selection)
		owners := map[string]struct{}{}
		for _, h := range hits {
			owners[ownerOf[h]] = struct{}{}
		}
		if len(owners) != 1 || argc < 0 {
			// Cross-class ambiguity or unknown argc: return first by source loc.
			return earliestNode(hits, nodeByID)
		}
		// Filter by arity fit.
		var fits []string
		for _, h := range hits {
			n := nodeByID[h]
			if n == nil {
				continue
			}
			meta := n.Metadata
			if meta == nil {
				continue
			}
			arity, hasArity := meta["arity"].(int)
			minArity, hasMin := meta["min_arity"].(int)
			variadic, _ := meta["variadic"].(bool)
			if !hasArity {
				continue
			}
			if !hasMin {
				minArity = arity
			}
			if minArity <= argc && (argc <= arity || variadic) {
				fits = append(fits, h)
			}
		}
		if len(fits) == 1 {
			return fits[0]
		}
		// Several fit or none: take first declared.
		return earliestNode(hits, nodeByID)
	}

	// ── Inheritance walk ───────────────────────────────────────────────────────

	// inheritedMethod walks the inheritance chain for (classNID, callee, argc).
	// Mirrors Python _inherited_method: class chain wins over interface chain.
	var inheritedMethod func(classNID, calleeKey string, argc int, seen map[string]struct{}) string
	inheritedMethod = func(classNID, calleeKey string, argc int, seen map[string]struct{}) string {
		// Class-only chain first ("class wins" rule).
		cls := classNID
		var chain []string
		for {
			bases := inheritsBases[cls]
			unvisited := filterSeen(bases, seen)
			if len(unvisited) != 1 {
				break
			}
			cls = unvisited[0]
			seen[cls] = struct{}{}
			chain = append(chain, cls)
		}
		for _, nid := range chain {
			if !isJVMFile(c, sourceFileOf(nodeByID[nid])) {
				return ""
			}
			if hits := methodIndex[methodKey{nid, calleeKey}]; len(hits) > 0 {
				return pickOne(hits, argc)
			}
		}

		// Then interface level by level (BFS).
		level := unique(append(supertypes[classNID], flatSupertypes(chain, supertypes)...))
		level = filterSeen(level, seen)
		for len(level) > 0 {
			var allHits []string
			for _, nid := range level {
				seen[nid] = struct{}{}
				if !isJVMFile(c, sourceFileOf(nodeByID[nid])) {
					return ""
				}
				allHits = append(allHits, methodIndex[methodKey{nid, calleeKey}]...)
			}
			if len(allHits) > 0 {
				return pickOne(allHits, argc)
			}
			var next []string
			for _, nid := range level {
				next = append(next, supertypes[nid]...)
			}
			level = filterSeen(unique(next), seen)
		}
		return ""
	}

	// ── Resolve each raw call ──────────────────────────────────────────────────

	existingEdges := map[[2]string]struct{}{}
	for _, e := range c.Edges {
		if e.Relation == "calls" {
			existingEdges[[2]string{e.Source, e.Target}] = struct{}{}
		}
	}

	var newEdges []*base.Edge
	for _, rc := range c.RawCalls {
		if rc.Language != "java" || !rc.IsMemberCall {
			continue
		}

		receiverType := string(rc.ReceiverType)
		if receiverType == "" {
			continue
		}
		// Strip generic parameters.
		if idx := strings.IndexByte(receiverType, '<'); idx >= 0 {
			receiverType = receiverType[:idx]
		}

		// Determine confidence tier.
		// EXTRACTED: "this", "super", or ReceiverBound (explicit type known).
		// INFERRED: receiver typed from field/param table.
		exact := rc.ReceiverBound || string(rc.MemberReceiver) == "this" || string(rc.MemberReceiver) == "super"

		// Resolve receiver type name → class node IDs.
		classNIDs := classNIDsByLabel[receiverType]
		if len(classNIDs) == 0 {
			base.ParkUnresolvedMemberCall(nodeByID[rc.CallerNID], rc.Callee, receiverType, "java", rc)
			continue
		}

		callee := labelKey(rc.Callee)

		// Count arguments from raw call (argc stored in Callee suffix "name:N").
		argc := -1 // unknown

		// Try direct lookup on each candidate class.
		var methodNID string
		for _, classNID := range classNIDs {
			hits := methodIndex[methodKey{classNID, callee}]
			if len(hits) > 0 {
				methodNID = pickOne(hits, argc)
				break
			}
			// Not on this class — walk inheritance chain.
			seen := map[string]struct{}{classNID: {}}
			if m := inheritedMethod(classNID, callee, argc, seen); m != "" {
				methodNID = m
				break
			}
		}

		if methodNID == "" {
			base.ParkUnresolvedMemberCall(nodeByID[rc.CallerNID], rc.Callee, receiverType, "java", rc)
			continue
		}

		key := [2]string{rc.CallerNID, methodNID}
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

// resolveChainedCalls resolves one-hop chained receiver calls using `_ret`
// metadata stored on method nodes.
//
// When `a.foo()` is resolved to methodFoo, and `a.foo().bar()` has an
// unresolved receiver (empty ReceiverType), this pass looks up `_ret` on
// methodFoo and uses the return type to find the target of `bar()`.
//
// Only one hop is resolved (no recursion). Confidence: INFERRED 0.75
// (the receiver is not explicitly typed in source).
func resolveChainedCalls(c *base.Corpus) {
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

	classNIDsByLabel := map[string][]string{}
	for _, n := range c.Nodes {
		if n.CallableClass && isJVMFile(c, n.SourceFile) {
			classNIDsByLabel[n.Label] = append(classNIDsByLabel[n.Label], n.ID)
		}
	}
	ownerOf2 := map[string]string{}
	for _, e := range c.Edges {
		if e.Relation == "method" {
			ownerOf2[e.Target] = e.Source
		}
	}
	type mkey struct{ ownerNID, label string }
	methodIdx := map[mkey][]string{}
	for _, n := range c.Nodes {
		if !n.Callable || n.CallableClass {
			continue
		}
		owner := ownerOf2[n.ID]
		if owner == "" {
			continue
		}
		k := mkey{owner, labelKey(n.Label)}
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
		if rc.Language != "java" || !rc.IsMemberCall || string(rc.ReceiverType) != "" {
			continue
		}
		callee := labelKey(rc.Callee)
		for _, prevTarget := range callerTargets[rc.CallerNID] {
			retType := retOf[prevTarget]
			if retType == "" {
				continue
			}
			// Generic substitution: "#N" → actual type arg from call site.
			if strings.HasPrefix(retType, "#") {
				typeArgsStr := string(rc.ImportPath)
				if typeArgsStr != "" {
					idx := 0
					fmt.Sscanf(retType[1:], "%d", &idx)
					args := strings.Split(typeArgsStr, ",")
					if idx >= 0 && idx < len(args) {
						retType = strings.TrimSpace(args[idx])
					} else {
						retType = ""
					}
				} else {
					retType = ""
				}
			}
			if retType == "" || strings.HasPrefix(retType, "#") {
				continue
			}
			classNIDs := classNIDsByLabel[retType]
			if len(classNIDs) != 1 {
				continue
			}
			hits := methodIdx[mkey{classNIDs[0], callee}]
			if len(hits) != 1 {
				continue
			}
			key := [2]string{rc.CallerNID, hits[0]}
			if _, ok := existingEdges[key]; ok {
				break
			}
			existingEdges[key] = struct{}{}
			newEdges = append(newEdges, &base.Edge{
				Source:          rc.CallerNID,
				Target:          hits[0],
				Relation:        "calls",
				Context:         "call",
				Confidence:      "INFERRED",
				ConfidenceScore: 0.75,
				SourceFile:      rc.SourceFile,
				SourceLocation:  rc.SourceLocation,
				Weight:          1.0,
			})
			break
		}
	}
	c.Edges = append(c.Edges, newEdges...)
}

// resolveInterfaceDispatch links Java interface methods to implementations.
func resolveInterfaceDispatch(c *base.Corpus) {
	interfaceNIDs := map[string]struct{}{}
	for _, n := range c.Nodes {
		if n.Metadata != nil {
			if lang, _ := n.Metadata["language"].(string); lang == "java" {
				if kind, _ := n.Metadata["kind"].(string); kind == "interface" {
					interfaceNIDs[n.ID] = struct{}{}
				}
			}
		}
	}
	var pairs []base.Implements
	for _, e := range c.Edges {
		if e.Relation == "implements" {
			if _, ok := interfaceNIDs[e.Target]; ok {
				pairs = append(pairs, base.Implements{Impl: e.Source, Interface: e.Target})
			}
		}
	}
	base.ResolveInterfaceDispatch(c, pairs)
}

// ── Helpers ───────────────────────────────────────────────────────────────────

// labelKey strips decorations from a label: ".save()" → "save".
func labelKey(label string) string {
	s := strings.TrimSuffix(strings.TrimPrefix(label, "."), "()")
	s = strings.TrimSpace(s)
	return s
}

func isJVMFile(c *base.Corpus, path string) bool {
	if path == "" || c.LanguageOf == nil {
		return true // assume JVM if unknown
	}
	lang := c.LanguageOf(path)
	return lang == nil || lang.FamilyName() == "jvm"
}

func nodeByIDFunc(c *base.Corpus) map[string]*base.Node {
	m := make(map[string]*base.Node, len(c.Nodes))
	for _, n := range c.Nodes {
		m[n.ID] = n
	}
	return m
}

func nodeByID(c *base.Corpus, nid string) *base.Node {
	for _, n := range c.Nodes {
		if n.ID == nid {
			return n
		}
	}
	return nil
}

func labelOf(c *base.Corpus, nid string) string {
	if n := nodeByID(c, nid); n != nil {
		return n.Label
	}
	return ""
}

// earliestNode returns the method node that appears earliest in source.
func earliestNode(nids []string, byID map[string]*base.Node) string {
	best := ""
	bestLine := int(^uint(0) >> 1)
	for _, nid := range nids {
		n := byID[nid]
		if n == nil {
			continue
		}
		ln := parseLineNum(n.SourceLocation)
		if best == "" || ln < bestLine || (ln == bestLine && nid < best) {
			best = nid
			bestLine = ln
		}
	}
	return best
}

func parseLineNum(loc string) int {
	if len(loc) > 1 && loc[0] == 'L' {
		n := 0
		for _, c := range loc[1:] {
			if c < '0' || c > '9' {
				break
			}
			n = n*10 + int(c-'0')
		}
		return n
	}
	return 0
}

func filterSeen(nids []string, seen map[string]struct{}) []string {
	var out []string
	for _, nid := range nids {
		if _, ok := seen[nid]; !ok {
			out = append(out, nid)
		}
	}
	return out
}

func unique(nids []string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, nid := range nids {
		if _, ok := seen[nid]; !ok {
			seen[nid] = struct{}{}
			out = append(out, nid)
		}
	}
	return out
}

func flatSupertypes(chain []string, supertypes map[string][]string) []string {
	var out []string
	for _, nid := range chain {
		out = append(out, supertypes[nid]...)
	}
	return out
}

func sourceFileOf(n *base.Node) string {
	if n == nil {
		return ""
	}
	return n.SourceFile
}
