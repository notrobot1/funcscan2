package csharp

import (
	"fmt"
	"strings"

	"github.com/notrobot1/funcscan2/extractors/base"
)

// resolveMemberCalls binds C# `receiver.Method()` calls to their definitions.
//
// Four precision tiers (mirrors Python _resolve_csharp_member_calls):
//  1. EXTRACTED (1.0): `this.M()` → caller's own enclosing class
//  2. EXTRACTED (1.0): `base.M()` → single resolvable base class
//  3. EXTRACTED (1.0): `Type.M()` (capitalized) → type named explicitly
//  4. INFERRED  (0.75): `recv.M()` → receiver typed via field/param table
//
// Method lookup walks the inherits chain; an unresolved (out-of-corpus) base
// anywhere on the walk poisons the lookup — no edge emitted.
func resolveMemberCalls(c *base.Corpus) {
	nodeByID := buildNodeIndex(c)
	ownerOf, classLabel, classNIDsByLabel := buildClassIndexes(c)
	methodIndex := buildMethodIndex(c, ownerOf, classLabel)
	inheritsBases, unresolved := buildInheritanceIndex(c, nodeByID)
	// Build the full CsharpNameResolver for scope-aware type resolution.
	nsResolver := buildNameResolver(c)

	// pickOverload selects the best overload by arity (argc ≥ 0) or returns
	// the first-declared when argc is unknown or multiple fit.
	pickOverload := func(hits []string, argc int) string {
		if len(hits) == 1 {
			return hits[0]
		}
		if argc < 0 {
			return earliestByLine(hits, nodeByID)
		}
		var fits []string
		for _, h := range hits {
			n := nodeByID[h]
			if n == nil {
				continue
			}
			if arityFits(n, argc) {
				fits = append(fits, h)
			}
		}
		if len(fits) == 1 {
			return fits[0]
		}
		src := hits
		if len(fits) > 0 {
			src = fits
		}
		return earliestByLine(src, nodeByID)
	}

	// methodOnTypeOrBases walks the inherits chain, stopping when an
	// unresolved base is encountered (poison).
	methodOnTypeOrBases := func(typeNID, calleeKey string, argc int) (string, bool) {
		seen := map[string]struct{}{}
		frontier := []string{typeNID}
		var allHits []string
		for len(frontier) > 0 {
			nid := frontier[0]
			frontier = frontier[1:]
			if _, ok := seen[nid]; ok {
				continue
			}
			seen[nid] = struct{}{}
			if _, poisoned := unresolved[nid]; poisoned {
				return "", false // out-of-corpus base — bail
			}
				hits := methodIndex[csMethodKey(nid, calleeKey)]
			if len(hits) > 0 {
				allHits = append(allHits, hits...)
				// an override shadows anything above it
				continue
			}
			frontier = append(frontier, inheritsBases[nid]...)
		}
		if len(allHits) == 0 {
			return "", true
		}
		return pickOverload(allHits, argc), true
	}

	existingEdges := map[[2]string]struct{}{}
	for _, e := range c.Edges {
		if e.Relation == "calls" {
			existingEdges[[2]string{e.Source, e.Target}] = struct{}{}
		}
	}

	var newEdges []*base.Edge
	for _, rc := range c.RawCalls {
		if rc.Language != "csharp" || !rc.IsMemberCall {
			continue
		}

		receiverType := string(rc.ReceiverType)
		receiverText := string(rc.MemberReceiver)
		callee := csharpLabelKey(rc.Callee)
		callerNID := rc.CallerNID

		if receiverType == "" && receiverText == "" {
			continue
		}
		// Strip generic parameters and nullable.
		if idx := strings.IndexByte(receiverType, '<'); idx >= 0 {
			receiverType = receiverType[:idx]
		}
		receiverType = strings.TrimSuffix(receiverType, "?")

		// Determine tier and find enclosing class of caller.
		confidence := "INFERRED"
		score := 0.75

		callerNode := nodeByID[callerNID]
		var enclosingType string
		if callerNode != nil {
			// Find enclosing class via "method" edges.
			for _, e := range c.Edges {
				if e.Relation == "method" && e.Target == callerNID {
					enclosingType = classLabel[e.Source]
					break
				}
			}
		}

		var targetTypeNID string

		switch receiverText {
		case "this":
			// Tier 1: this.M() — caller's own class
			confidence, score = "EXTRACTED", 1.0
			if nids := classNIDsByLabel[enclosingType]; len(nids) == 1 {
				targetTypeNID = nids[0]
			}
		case "base":
			// Tier 2: base.M() — single resolvable base class
			confidence, score = "EXTRACTED", 1.0
			if nids := classNIDsByLabel[enclosingType]; len(nids) == 1 {
				bases := inheritsBases[nids[0]]
				validBases := filterResolved(bases, nodeByID, unresolved)
				if len(validBases) == 1 {
					targetTypeNID = validBases[0]
				}
			}
		default:
			// Tier 3: explicitly named type (capitalized first letter) — full namespace resolver.
			if len(receiverType) > 0 && receiverType[0] >= 'A' && receiverType[0] <= 'Z' {
				if nid := resolveTypeWithNamespaceEx(c, receiverType, callerNID, classNIDsByLabel, nodeByID, nsResolver); nid != "" {
					confidence, score = "EXTRACTED", 1.0
					targetTypeNID = nid
				}
			}
			// Tier 4: typed receiver from table — also namespace-aware.
			if targetTypeNID == "" && receiverType != "" {
				if nid := resolveTypeWithNamespaceEx(c, receiverType, callerNID, classNIDsByLabel, nodeByID, nsResolver); nid != "" {
					targetTypeNID = nid
				}
			}
		}

		if targetTypeNID == "" {
			base.ParkUnresolvedMemberCall(nodeByID[callerNID], rc.Callee, receiverType, "csharp", rc)
			continue
		}

		methodNID, ok := methodOnTypeOrBases(targetTypeNID, callee, -1)
		if !ok || methodNID == "" {
			base.ParkUnresolvedMemberCall(nodeByID[callerNID], rc.Callee, receiverType, "csharp", rc)
			continue
		}

		key := [2]string{callerNID, methodNID}
		if _, exists := existingEdges[key]; exists {
			continue
		}
		existingEdges[key] = struct{}{}
		newEdges = append(newEdges, &base.Edge{
			Source:          callerNID,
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

// resolveConstructorCalls links `new X(a, b)` to the constructor overload
// that accepts that argument count.
//
// Mirrors Python _resolve_csharp_constructor_calls:
//   - Finds all existing `calls` edges from the caller to a type node X.
//   - Picks the constructor of X whose arity fits the argument count.
//   - Also handles `: this(...)` and `: base(...)` chainer initializers.
func resolveConstructorCalls(c *base.Corpus) {
	nodeByID := buildNodeIndex(c)
	_, classLabel, classNIDsByLabel := buildClassIndexes(c)
	inheritsBases, unresolved := buildInheritanceIndex(c, nodeByID)

	// ctorsOf: classNID → []methodNID (non-static constructors only)
	ctorsOf := map[string][]string{}
	ownerOf := map[string]string{}
	for _, e := range c.Edges {
		if e.Relation != "method" {
			continue
		}
		n := nodeByID[e.Target]
		if n == nil {
			continue
		}
		meta := n.Metadata
		kind, _ := meta["kind"].(string)
		sig, _ := meta["signature"].(string)
		if kind != "constructor" || sig == "static" {
			continue
		}
		ownerOf[e.Target] = e.Source
		ctorsOf[e.Source] = append(ctorsOf[e.Source], e.Target)
	}

	// Pick a constructor by arity.
	pickCtor := func(classNID string, argc int) string {
		ctors := ctorsOf[classNID]
		if len(ctors) == 0 || argc < 0 {
			return ""
		}
		var fits []string
		for _, c := range ctors {
			n := nodeByID[c]
			if n != nil && arityFits(n, argc) {
				fits = append(fits, c)
			}
		}
		if len(fits) == 1 {
			return fits[0]
		}
		if len(fits) > 0 {
			return earliestByLine(fits, nodeByID)
		}
		return ""
	}

	// Built: callerNID → typeLabel → typeNID (from existing `calls` edges to type nodes)
	built := map[string]map[string]string{}
	for _, e := range c.Edges {
		if e.Relation != "calls" {
			continue
		}
		n := nodeByID[e.Target]
		if n == nil || !n.CallableClass {
			continue
		}
		label := simpleName(n.Label)
		if built[e.Source] == nil {
			built[e.Source] = map[string]string{}
		}
		built[e.Source][label] = e.Target
	}

	existingEdges := map[[2]string]struct{}{}
	for _, e := range c.Edges {
		if e.Relation == "calls" {
			existingEdges[[2]string{e.Source, e.Target}] = struct{}{}
		}
	}

	var newEdges []*base.Edge

	// Process __ctor_self__ markers (from constructor_declaration tracking).
	for _, rc := range c.RawCalls {
		if rc.Language != "csharp" || rc.Callee != "__ctor_self__" {
			continue
		}
		// Encoded as FieldOwner = "arity:N"
		arityStr := strings.TrimPrefix(string(rc.FieldOwner), "arity:")
		argc := -1
		if arityStr != "" {
			fmt.Sscanf(arityStr, "%d", &argc)
		}
		callerNID := rc.CallerNID
		typeNID := ownerOf[callerNID]
		if typeNID == "" {
			continue
		}
		ctorNID := pickCtor(typeNID, argc)
		if ctorNID == "" || ctorNID == callerNID {
			continue
		}
		key := [2]string{callerNID, ctorNID}
		if _, ok := existingEdges[key]; ok {
			continue
		}
		existingEdges[key] = struct{}{}
		newEdges = append(newEdges, &base.Edge{
			Source:          callerNID,
			Target:          ctorNID,
			Relation:        "calls",
			Context:         "call",
			Confidence:      "EXTRACTED",
			ConfidenceScore: 1.0,
			SourceFile:      rc.SourceFile,
			SourceLocation:  rc.SourceLocation,
			Weight:          1.0,
		})
	}

	// Process object_creation_expression raw calls (new X(...)).
	for _, rc := range c.RawCalls {
		if rc.Language != "csharp" || rc.IsMemberCall || rc.Callee == "__ctor_self__" {
			continue
		}
		callerNID := rc.CallerNID
		typeName := rc.Callee
		typeNIDs := classNIDsByLabel[typeName]
		if len(typeNIDs) != 1 {
			// Also check built map.
			if typeNID, ok := built[callerNID][typeName]; ok {
				typeNIDs = []string{typeNID}
			}
		}
		if len(typeNIDs) != 1 {
			continue
		}
		typeNID := typeNIDs[0]
		_ = inheritsBases
		_ = unresolved
		_ = classLabel
		ctorNID := pickCtor(typeNID, -1) // argc unknown for now
		if ctorNID == "" {
			continue
		}
		key := [2]string{callerNID, ctorNID}
		if _, ok := existingEdges[key]; ok {
			continue
		}
		existingEdges[key] = struct{}{}
		newEdges = append(newEdges, &base.Edge{
			Source:          callerNID,
			Target:          ctorNID,
			Relation:        "calls",
			Context:         "call",
			Confidence:      "INFERRED",
			ConfidenceScore: 0.85,
			SourceFile:      rc.SourceFile,
			SourceLocation:  rc.SourceLocation,
			Weight:          1.0,
		})
	}
	c.Edges = append(c.Edges, newEdges...)
}

// resolveExtensionCalls binds C# extension method calls to their declaration.
//
// An extension method `recv.Ext(args)` is static dispatch: it's declared on
// a static class with `this T` as first parameter. This pass:
//  1. Collects all extension method nodes (metadata.extension = true).
//  2. For each unresolved member call (no match in resolveMemberCalls), checks
//     if any extension method with the same name accepts the receiver's type.
//  3. Single candidate guard: if exactly one extension matches, emits INFERRED edge.
//
// Simplified port of Python _resolve_csharp_extension_calls:
// does not implement full namespace visibility or open generic handling.
func resolveExtensionCalls(c *base.Corpus) {
	nodeByID := buildNodeIndex(c)
	_, classLabel, classNIDsByLabel := buildClassIndexes(c)
	inheritsBases, unresolved := buildInheritanceIndex(c, nodeByID)

	// Collect extension methods by name.
	type extMethod struct {
		methodNID    string
		extendedType string
	}
	extByName := map[string][]extMethod{}
	for _, n := range c.Nodes {
		if n.Metadata == nil {
			continue
		}
		if ext, _ := n.Metadata["extension"].(bool); !ext {
			continue
		}
		extType, _ := n.Metadata["extended_type"].(string)
		if extType == "" {
			continue
		}
		key := csharpLabelKey(n.Label)
		extByName[key] = append(extByName[key], extMethod{n.ID, extType})
	}
	if len(extByName) == 0 {
		return
	}

	// Build set of calls already resolved.
	resolvedCallers := map[[2]string]struct{}{}
	for _, e := range c.Edges {
		if e.Relation == "calls" {
			resolvedCallers[[2]string{e.Source, e.Target}] = struct{}{}
		}
	}

	// Build "already called" set per caller+method to avoid checking again.
	callerMethodSeen := map[[2]string]struct{}{}
	for _, e := range c.Edges {
		if e.Relation == "calls" {
			n := nodeByID[e.Target]
			if n != nil {
				callerMethodSeen[[2]string{e.Source, csharpLabelKey(n.Label)}] = struct{}{}
			}
		}
	}

	// reachableTypes: for a given classNID, the set of types it and its bases name.
	var reachableTypes func(typeNID string, depth int) map[string]struct{}
	reachableTypes = func(typeNID string, depth int) map[string]struct{} {
		if depth > 8 {
			return nil
		}
		result := map[string]struct{}{classLabel[typeNID]: {}}
		for _, base := range inheritsBases[typeNID] {
			if _, ok := unresolved[base]; ok {
				return nil // poisoned
			}
			for t := range reachableTypes(base, depth+1) {
				result[t] = struct{}{}
			}
		}
		return result
	}

	existingEdges := map[[2]string]struct{}{}
	for _, e := range c.Edges {
		if e.Relation == "calls" {
			existingEdges[[2]string{e.Source, e.Target}] = struct{}{}
		}
	}

	var newEdges []*base.Edge
	for _, rc := range c.RawCalls {
		if rc.Language != "csharp" || !rc.IsMemberCall {
			continue
		}
		callee := csharpLabelKey(rc.Callee)
		callerNID := rc.CallerNID

		// Skip if already resolved.
		if _, ok := callerMethodSeen[[2]string{callerNID, callee}]; ok {
			continue
		}

		extensions := extByName[callee]
		if len(extensions) == 0 {
			continue
		}

		receiverType := csharpLabelKey(string(rc.ReceiverType))
		if receiverType == "" {
			continue
		}

		// Find receiver's class node.
		typeNIDs := classNIDsByLabel[receiverType]
		if len(typeNIDs) == 0 {
			continue
		}

		// Get all types the receiver can be (itself + bases).
		var receiverTypes map[string]struct{}
		if len(typeNIDs) == 1 {
			receiverTypes = reachableTypes(typeNIDs[0], 0)
		}

		// Find matching extension(s).
		var candidates []string
		for _, ext := range extensions {
			extType := csharpLabelKey(ext.extendedType)
			if extType == "" {
				candidates = append(candidates, ext.methodNID)
				continue
			}
			if receiverTypes != nil {
				if _, ok := receiverTypes[extType]; ok {
					candidates = append(candidates, ext.methodNID)
				}
			} else if extType == receiverType {
				candidates = append(candidates, ext.methodNID)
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
			Confidence:      "INFERRED",
			ConfidenceScore: 0.75,
			SourceFile:      rc.SourceFile,
			SourceLocation:  rc.SourceLocation,
			Weight:          1.0,
		})
	}
	c.Edges = append(c.Edges, newEdges...)
}

// resolveChainedCallsCS resolves one-hop chained receiver calls in C# using `_ret`.
func resolveChainedCallsCS(c *base.Corpus) {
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

	nodeByID := buildNodeIndex(c)
	ownerOf, classLabel, classNIDsByLabel := buildClassIndexes(c)
	methodIndex := buildMethodIndex(c, ownerOf, classLabel)

	existingEdges := map[[2]string]struct{}{}
	for _, e := range c.Edges {
		if e.Relation == "calls" {
			existingEdges[[2]string{e.Source, e.Target}] = struct{}{}
		}
	}
	_ = nodeByID

	var newEdges []*base.Edge
	for _, rc := range c.RawCalls {
		if rc.Language != "csharp" || !rc.IsMemberCall || string(rc.ReceiverType) != "" {
			continue
		}
		callee := csharpLabelKey(rc.Callee)
		for _, prevTarget := range callerTargets[rc.CallerNID] {
			retType := retOf[prevTarget]
			if retType == "" {
				continue
			}
			// Generic substitution: "#N" → actual type arg from call site.
			prevNode := nodeByID[prevTarget]
			if prevNode != nil && strings.HasPrefix(retType, "#") {
				// Find the raw call that produced prevTarget to get type args.
				for _, prevRC := range c.RawCalls {
					if prevRC.Language == "csharp" && prevRC.IsMemberCall &&
						prevRC.Callee == prevNode.Label {
						retType = substituteReturnType(retType, prevRC)
						break
					}
				}
			}
			if retType == "" || strings.HasPrefix(retType, "#") {
				continue
			}
			classNIDs := classNIDsByLabel[csharpLabelKey(retType)]
			if len(classNIDs) != 1 {
				continue
			}
			hits := methodIndex[csMethodKey(classNIDs[0], callee)]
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

// resolveVarTypes resolves deferred `var` local variable types.
//
// During C# extraction, `var x = R.M<A>(...)` emits a RawCall with
// Callee="__var_typed__", MemberReceiver=methodName, ReceiverType=receiver,
// ImportPath=typeArgs (comma-separated). This pass:
//  1. Looks up the method's `_ret` metadata.
//  2. Substitutes type parameters (#N → actual type arg).
//  3. The resolved type is stored for future passes (but can't directly update
//     the caller's type table since it's already past extraction).
//
// This pass emits `references` edges from the caller to the inferred type,
// making it visible in the graph even if the full typing chain isn't complete.
func resolveVarTypes(c *base.Corpus) {
	nodeByID := buildNodeIndex(c)
	ownerOf, classLabel, classNIDsByLabel := buildClassIndexes(c)
	methodIndex := buildMethodIndex(c, ownerOf, classLabel)

	existingEdges := map[[2]string]struct{}{}
	for _, e := range c.Edges {
		existingEdges[[2]string{e.Source, e.Target}] = struct{}{}
	}

	var newEdges []*base.Edge
	for _, rc := range c.RawCalls {
		if rc.Language != "csharp" || rc.Callee != "__var_typed__" {
			continue
		}
		callee := csharpLabelKey(string(rc.MemberReceiver))
		receiverText := string(rc.ReceiverType)
		typeArgsStr := string(rc.ImportPath)

		// Find the method on the receiver type.
		typeNIDs := classNIDsByLabel[csharpLabelKey(receiverText)]
		if len(typeNIDs) != 1 {
			continue
		}
		hits := methodIndex[csMethodKey(typeNIDs[0], callee)]
		if len(hits) != 1 {
			continue
		}
		methodNode := nodeByID[hits[0]]
		if methodNode == nil {
			continue
		}

		retType, _ := methodNode.Metadata["_ret"].(string)
		if retType == "" {
			continue
		}

		// Substitute type parameters: "#N" → actual type arg N.
		if strings.HasPrefix(retType, "#") && typeArgsStr != "" {
			typeArgs := strings.Split(typeArgsStr, ",")
			idx := 0
			fmt.Sscanf(retType[1:], "%d", &idx)
			if idx >= 0 && idx < len(typeArgs) {
				retType = typeArgs[idx]
			}
		}

		if retType == "" || csharpBuiltins.has(retType) || strings.HasPrefix(retType, "#") {
			continue
		}

		// Find the caller node (strip "__var__:" prefix to get the var name context).
		// The caller here is abstract; emit reference from each call site that uses this method.
		retNIDs := classNIDsByLabel[retType]
		if len(retNIDs) != 1 {
			continue
		}
		// Emit references edge from method to inferred return type node.
		key := [2]string{hits[0], retNIDs[0]}
		if _, ok := existingEdges[key]; !ok {
			existingEdges[key] = struct{}{}
			newEdges = append(newEdges, &base.Edge{
				Source:          hits[0],
				Target:          retNIDs[0],
				Relation:        "references",
				Context:         "return_type",
				Confidence:      "INFERRED",
				ConfidenceScore: 0.85,
				SourceFile:      rc.SourceFile,
				SourceLocation:  rc.SourceLocation,
				Weight:          1.0,
			})
		}
	}
	c.Edges = append(c.Edges, newEdges...)
}

// resolveInterfaceDispatch links C# interface methods to implementations.
func resolveInterfaceDispatch(c *base.Corpus) {
	interfaceNIDs := map[string]struct{}{}
	for _, n := range c.Nodes {
		if n.Metadata != nil {
			if lang, _ := n.Metadata["language"].(string); lang == "csharp" {
				if kind, _ := n.Metadata["kind"].(string); kind == "interface" {
					interfaceNIDs[n.ID] = struct{}{}
				}
			}
		}
	}
	var pairs []base.Implements
	for _, e := range c.Edges {
		if e.Relation == "inherits" {
			if _, ok := interfaceNIDs[e.Target]; ok {
				pairs = append(pairs, base.Implements{Impl: e.Source, Interface: e.Target})
			}
		}
	}
	base.ResolveInterfaceDispatch(c, pairs)
}

// csNameResolver implements the full CsharpNameResolver logic using
// scope_chain metadata stamped on nodes and scope_kind/scope_id on import edges.
//
// Mirrors Python CsharpNameResolver: a using directive applies only when it is
// in scope at the call site — file-level usings always apply; a namespace-level
// using (scope_kind="namespace", scope_id=X) applies only when X is in the
// caller node's scope_chain (the list of enclosing namespace NIDs).
type csNameResolver struct {
	// file → [(fqn, scope_kind, scope_id)] for namespace usings
	nsUsings map[string][]csUsing
	// file → {alias → [(fqn, scope_kind, scope_id)]}
	aliasUsings map[string]map[string][]csUsing
}

type csUsing struct{ fqn, scopeKind, scopeID string }

func buildNameResolver(c *base.Corpus) *csNameResolver {
	r := &csNameResolver{
		nsUsings:    map[string][]csUsing{},
		aliasUsings: map[string]map[string][]csUsing{},
	}
	for _, e := range c.Edges {
		if e.Relation != "imports" || e.Metadata == nil {
			continue
		}
		sourceFile := e.SourceFile
		fqn, _ := e.Metadata["target_fqn"].(string)
		usingKind, _ := e.Metadata["using_kind"].(string)
		scopeKind, _ := e.Metadata["scope_kind"].(string)
		scopeID, _ := e.Metadata["scope_id"].(string)
		if fqn == "" {
			continue
		}
		if scopeKind == "" {
			scopeKind = "file"
		}
		switch usingKind {
		case "namespace", "":
			r.nsUsings[sourceFile] = append(r.nsUsings[sourceFile], csUsing{fqn, scopeKind, scopeID})
		case "alias":
			alias, _ := e.Metadata["alias"].(string)
			if alias != "" {
				if r.aliasUsings[sourceFile] == nil {
					r.aliasUsings[sourceFile] = map[string][]csUsing{}
				}
				r.aliasUsings[sourceFile][alias] = append(r.aliasUsings[sourceFile][alias], csUsing{fqn, scopeKind, scopeID})
			}
		}
	}
	return r
}

// inScope reports whether a using entry applies to a node with the given scope_chain.
func (r *csNameResolver) inScope(u csUsing, scopeChain []string) bool {
	if u.scopeKind == "file" {
		return true
	}
	for _, s := range scopeChain {
		if s == u.scopeID {
			return true
		}
	}
	return false
}

// visibleNamespaces returns the namespaces visible at a call site, in priority order.
// Innermost enclosing namespaces come first (from scope_chain), then using-imported ones.
func (r *csNameResolver) visibleNamespaces(callerNode *base.Node, callerFile string) []string {
	var result []string
	seen := map[string]struct{}{}
	add := func(ns string) {
		if ns != "" {
			if _, ok := seen[ns]; !ok {
				seen[ns] = struct{}{}
				result = append(result, ns)
			}
		}
	}

	// Own namespace from metadata.
	if callerNode != nil && callerNode.Metadata != nil {
		ns, _ := callerNode.Metadata["namespace"].(string)
		add(ns)
	}
	// Also add "" (global namespace).
	add("")

	// scope_chain gives all enclosing namespace NIDs; derive their names.
	// (We don't have a NID→name index here, but we can approximate by using
	// the namespace metadata on nodes that are namespace-type.)
	var scopeChain []string
	if callerNode != nil && callerNode.Metadata != nil {
		if sc, ok := callerNode.Metadata["scope_chain"].([]string); ok {
			scopeChain = sc
		}
	}

	// Using-imported namespaces that are in scope.
	for _, u := range r.nsUsings[callerFile] {
		if r.inScope(u, scopeChain) {
			add(u.fqn)
		}
	}
	return result
}

// resolveTypeWithNamespace selects the best matching class node for typeName,
// using full scope_chain analysis (CsharpNameResolver port).
//
// Resolution order (mirrors Python CsharpNameResolver.resolve_type_name):
//  1. Alias match (exact alias defined in a using alias that is in scope)
//  2. Type in one of the visible namespaces (innermost first, then using-imported)
//  3. Global unique match (single corpus-wide definition)
func resolveTypeWithNamespace(c *base.Corpus, typeName string, callerNID string, classNIDsByLabel map[string][]string, nodeByID map[string]*base.Node) string {
	return resolveTypeWithNamespaceEx(c, typeName, callerNID, classNIDsByLabel, nodeByID, nil)
}

// resolveTypeWithNamespaceEx is the full implementation with optional pre-built resolver.
func resolveTypeWithNamespaceEx(c *base.Corpus, typeName string, callerNID string, classNIDsByLabel map[string][]string, nodeByID map[string]*base.Node, resolver *csNameResolver) string {
	candidates := classNIDsByLabel[typeName]
	if len(candidates) == 0 {
		return ""
	}
	if len(candidates) == 1 {
		return candidates[0]
	}

	callerNode := nodeByID[callerNID]
	callerFile := ""
	if callerNode != nil {
		callerFile = callerNode.SourceFile
	}

	// Build resolver if not provided.
	if resolver == nil {
		resolver = buildNameResolver(c)
	}

	// Step 1: alias resolution.
	var scopeChain []string
	if callerNode != nil && callerNode.Metadata != nil {
		if sc, ok := callerNode.Metadata["scope_chain"].([]string); ok {
			scopeChain = sc
		}
	}
	if aliases := resolver.aliasUsings[callerFile]; aliases != nil {
		for _, u := range aliases[typeName] {
			if resolver.inScope(u, scopeChain) {
				// Alias target is a FQN; find the class node with that label.
				parts := strings.Split(u.fqn, ".")
				simpleName := parts[len(parts)-1]
				aliasNIDs := classNIDsByLabel[simpleName]
				if len(aliasNIDs) == 1 {
					return aliasNIDs[0]
				}
				// Try to narrow by namespace.
				ns := strings.Join(parts[:len(parts)-1], ".")
				for _, nid := range aliasNIDs {
					n := nodeByID[nid]
					if n != nil {
						nodNS, _ := n.Metadata["namespace"].(string)
						if nodNS == ns {
							return nid
						}
					}
				}
			}
		}
	}

	// Step 2: visible namespaces (priority: innermost first).
	visibleNS := resolver.visibleNamespaces(callerNode, callerFile)
	for _, ns := range visibleNS {
		var inNS []string
		for _, nid := range candidates {
			n := nodeByID[nid]
			if n == nil {
				continue
			}
			nodNS, _ := n.Metadata["namespace"].(string)
			if nodNS == ns {
				inNS = append(inNS, nid)
			}
		}
		if len(inNS) == 1 {
			return inNS[0]
		}
	}

	// Step 3: global unique.
	return "" // ambiguous
}

// substituteReturnType substitutes type parameter placeholders ("#N") in retType
// using the type arguments recorded in rc.ImportPath (comma-separated type args).
//
// E.g.: retType="#0", ImportPath="Foo" → "Foo"
//       retType="List", ImportPath="" → "List" (unchanged)
func substituteReturnType(retType string, rc *base.RawCall) string {
	if !strings.HasPrefix(retType, "#") {
		return retType
	}
	typeArgsStr := string(rc.ImportPath)
	if typeArgsStr == "" {
		return ""
	}
	idx := 0
	fmt.Sscanf(retType[1:], "%d", &idx)
	args := strings.Split(typeArgsStr, ",")
	if idx >= 0 && idx < len(args) {
		return strings.TrimSpace(args[idx])
	}
	return ""
}

// ── Index builders ────────────────────────────────────────────────────────────

func buildNodeIndex(c *base.Corpus) map[string]*base.Node {
	m := make(map[string]*base.Node, len(c.Nodes))
	for _, n := range c.Nodes {
		m[n.ID] = n
	}
	return m
}

func buildClassIndexes(c *base.Corpus) (ownerOf map[string]string, classLabel map[string]string, byLabel map[string][]string) {
	ownerOf = map[string]string{}
	classLabel = map[string]string{}
	byLabel = map[string][]string{}
	for _, e := range c.Edges {
		if e.Relation == "method" {
			ownerOf[e.Target] = e.Source
		}
	}
	for _, n := range c.Nodes {
		if n.CallableClass {
			classLabel[n.ID] = n.Label
			byLabel[n.Label] = append(byLabel[n.Label], n.ID)
		}
	}
	return
}

// csMethodKey encodes (ownerNID, methodLabel) as a single string key.
func csMethodKey(owner, label string) string { return owner + "\x00" + label }

func buildMethodIndex(c *base.Corpus, ownerOf, classLabel map[string]string) map[string][]string {
	idx := map[string][]string{}
	for _, n := range c.Nodes {
		if !n.Callable || n.CallableClass {
			continue
		}
		owner := ownerOf[n.ID]
		if owner == "" || classLabel[owner] == "" {
			continue
		}
		k := csMethodKey(owner, csharpLabelKey(n.Label))
		idx[k] = append(idx[k], n.ID)
	}
	return idx
}

func buildInheritanceIndex(c *base.Corpus, nodeByID map[string]*base.Node) (bases map[string][]string, unresolved map[string]struct{}) {
	bases = map[string][]string{}
	unresolved = map[string]struct{}{}
	for _, e := range c.Edges {
		if e.Relation != "inherits" {
			continue
		}
		src, tgt := e.Source, e.Target
		n := nodeByID[tgt]
		if n == nil || n.SourceFile == "" {
			unresolved[src] = struct{}{}
		} else {
			bases[src] = append(bases[src], tgt)
		}
	}
	return
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func csharpLabelKey(label string) string {
	// C# names are case-sensitive. Only strip decoration (.Save() → Save).
	s := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(label), "."), "()")
	return s
}

func simpleName(label string) string {
	// Return label stripped of parens/dots.
	return strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(label), "."), "()")
}

func arityFits(n *base.Node, argc int) bool {
	meta := n.Metadata
	if meta == nil {
		return false
	}
	arity, hasArity := meta["arity"].(int)
	minArity, hasMin := meta["min_arity"].(int)
	variadic, _ := meta["variadic"].(bool)
	if !hasArity {
		return false
	}
	if !hasMin {
		minArity = arity
	}
	return minArity <= argc && (argc <= arity || variadic)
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

func filterResolved(nids []string, nodeByID map[string]*base.Node, unresolved map[string]struct{}) []string {
	var out []string
	for _, nid := range nids {
		if _, ok := unresolved[nid]; ok {
			continue
		}
		if n := nodeByID[nid]; n != nil && n.SourceFile != "" {
			out = append(out, nid)
		}
	}
	return out
}
