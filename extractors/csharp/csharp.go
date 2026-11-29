// Package csharp is C# language support for the funcscan extraction pipeline.
package csharp

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/notrobot1/funcscan2/extractors/base"
	sitter "github.com/tree-sitter/go-tree-sitter"
	tscsharp "github.com/tree-sitter/tree-sitter-c-sharp/bindings/go"
)

// C# built-in types.
var csharpBuiltins = newSet(
	"bool", "byte", "char", "decimal", "double", "float", "int", "long",
	"object", "sbyte", "short", "string", "uint", "ulong", "ushort", "void",
	"Boolean", "Byte", "Char", "Decimal", "Double", "Single", "Int32", "Int64",
	"Object", "String", "UInt32", "UInt64",
	"Exception", "ArgumentException", "InvalidOperationException", "NullReferenceException",
	"Console", "Math", "Convert", "Environment",
	"List", "Dictionary", "HashSet", "Queue", "Stack", "Array",
	"IEnumerable", "IList", "IDictionary", "ICollection", "IDisposable",
	"Task", "Thread", "Action", "Func", "Predicate",
	"Enum", "Attribute", "Type", "Delegate", "Event",
	"var",
)

// C# type declaration node kinds.
var csharpClassTypes = newSet(
	"class_declaration",
	"interface_declaration",
	"enum_declaration",
	"struct_declaration",
	"record_declaration",
	"record_struct_declaration",
	"delegate_declaration",
)

// C# method node kinds.
var csharpFuncTypes = newSet(
	"method_declaration",
	"constructor_declaration",
	"operator_declaration",
	"conversion_operator_declaration",
	"destructor_declaration",
)

type csharpExtractor struct {
	source  []byte
	strPath string
	stem    string

	fileNID   string
	nsScope    string   // current namespace (dotted)
	nsNIDStack []string // namespace NID chain, outermost first (for scope_chain)
	nsNameStack []string // namespace name parts for building dotted fqn

	nodes   []*base.Node
	edges   []*base.Edge
	seenIDs map[string]struct{}

	callableNIDs      map[string]struct{}
	callableClassNIDs map[string]struct{}
	interfaceNIDs  map[string]struct{}
	staticClassNIDs map[string]struct{} // static classes (potential extension method hosts)

	// localTypes: simple name → nodeID (declared in this file)
	localTypes map[string]string

	// fieldTypes: classNID → (fieldName → typeName)
	fieldTypes map[string]map[string]string

	// usingNamespaces: list of imported namespaces (for type resolution)
	usingNamespaces []string
	// usingAliases: alias → fqn
	usingAliases map[string]string

	rawCalls []*base.RawCall
}

// ExtractCSharp extracts namespaces, classes, interfaces, methods, and usings
// from a .cs file.
func ExtractCSharp(path string) (*base.FileResult, error) {
	path = base.NormalizePath(path)
	source, err := base.ReadSourceBytes(path)
	if err != nil {
		return nil, err
	}

	// Apply source normalizations that work around tree-sitter-c-sharp grammar
	// limitations. Each pass is byte-length preserving so reported line/column
	// offsets stay accurate (#2876 contract). Apply in the same order as the
	// Python original: preprocessor blanking first, then verbatim-interpolation
	// fix, then contextual-name escaping.
	parseSource := source
	if norm := blankPreprocessor(parseSource); norm != nil {
		parseSource = norm
	}
	if norm := escapeContextualNames(parseSource); norm != nil {
		parseSource = norm
	}

	parser := sitter.NewParser()
	defer parser.Close()
	if err := parser.SetLanguage(sitter.NewLanguage(tscsharp.Language())); err != nil {
		return nil, fmt.Errorf("load tree-sitter-c-sharp: %w", err)
	}
	tree := parser.Parse(parseSource, nil)
	if tree == nil {
		return nil, fmt.Errorf("parse %s: tree-sitter returned no tree", path)
	}
	defer tree.Close()
	root := tree.RootNode()

	stem := base.FileStem(path)
	x := &csharpExtractor{
		source:            source,
		strPath:           path,
		stem:              stem,
		nsScope:           base.ParentDirName(path),
		seenIDs:           map[string]struct{}{},
		callableNIDs:      map[string]struct{}{},
		callableClassNIDs: map[string]struct{}{},
		interfaceNIDs:     map[string]struct{}{},
		staticClassNIDs:   map[string]struct{}{},
		localTypes:        map[string]string{},
		fieldTypes:        map[string]map[string]string{},
		usingAliases:      map[string]string{},
	}
	x.fileNID = base.MakeID(path)
	x.addNode(x.fileNID, filepath.Base(path), 1)

	// First pass: collect using directives.
	for _, child := range children(root) {
		if child.Kind() == "using_directive" {
			x.walkUsing(child)
		}
	}

	// Second pass: walk top-level declarations.
	for _, child := range children(root) {
		switch child.Kind() {
		case "namespace_declaration", "file_scoped_namespace_declaration":
			x.walkNamespace(child, x.fileNID)
		default:
			if csharpClassTypes.has(child.Kind()) {
				x.walkTypeDecl(child, x.fileNID, x.nsScope)
			}
		}
	}

	// Mark node properties.
	for _, n := range x.nodes {
		if _, ok := x.callableNIDs[n.ID]; ok {
			n.Callable = true
		}
		if _, ok := x.callableClassNIDs[n.ID]; ok {
			n.Callable = true
			n.CallableClass = true
		}
		if _, ok := x.interfaceNIDs[n.ID]; ok {
			if n.Metadata == nil {
				n.Metadata = map[string]any{}
			}
			n.Metadata["language"] = "csharp"
			n.Metadata["kind"] = "interface"
		}
	}

	if len(x.fieldTypes) > 0 {
		x.nodes[0].GoFields = x.fieldTypes
	}

	rawCalls := x.rawCalls
	if rawCalls == nil {
		rawCalls = []*base.RawCall{}
	}
	return &base.FileResult{
		Nodes:    x.nodes,
		Edges:    x.edges,
		RawCalls: rawCalls,
	}, nil
}

// ── Node/edge helpers ─────────────────────────────────────────────────────────

func (x *csharpExtractor) text(n *sitter.Node) string { return readText(n, x.source) }

func (x *csharpExtractor) addNode(nid, label string, ln int) {
	x.addNodeWithMeta(nid, label, ln, -1, false, "")
}

func (x *csharpExtractor) addNodeWithMeta(nid, label string, ln, arity int, variadic bool, kind string) {
	if _, ok := x.seenIDs[nid]; ok {
		return
	}
	x.seenIDs[nid] = struct{}{}
	n := &base.Node{
		ID:             nid,
		Label:          label,
		FileType:       "code",
		SourceFile:     x.strPath,
		SourceLocation: fmt.Sprintf("L%d", ln),
	}
	// Always build metadata when we have namespace context or other facts.
	meta := map[string]any{}
	if arity >= 0 {
		meta["arity"] = arity
		if variadic {
			meta["variadic"] = true
			meta["min_arity"] = arity - 1
		} else {
			meta["min_arity"] = arity
		}
	}
	if kind != "" {
		meta["kind"] = kind
	}
	// Stamp namespace and scope_chain for CsharpNameResolver.
	if len(x.nsNameStack) > 0 {
		meta["namespace"] = strings.Join(x.nsNameStack, ".")
	}
	if len(x.nsNIDStack) > 0 {
		chain := make([]string, len(x.nsNIDStack))
		copy(chain, x.nsNIDStack)
		meta["scope_chain"] = chain
	}
	if len(meta) > 0 {
		n.Metadata = meta
	}
	x.nodes = append(x.nodes, n)
}

// emitTypeRef emits a `references` edge from src to the named type.
func (x *csharpExtractor) emitTypeRef(srcNID, typeName, context string, ln int) {
	if typeName == "" || csharpBuiltins.has(typeName) {
		return
	}
	tgtID := base.MakeID(typeName)
	x.edges = append(x.edges, &base.Edge{
		Source:         srcNID,
		Target:         tgtID,
		Relation:       "references",
		Context:        context,
		Confidence:     "EXTRACTED",
		SourceFile:     x.strPath,
		SourceLocation: fmt.Sprintf("L%d", ln),
		Weight:         1.0,
	})
}

func (x *csharpExtractor) addEdge(src, tgt, relation, context string, ln int) {
	x.edges = append(x.edges, &base.Edge{
		Source:         src,
		Target:         tgt,
		Relation:       relation,
		Context:        context,
		Confidence:     "EXTRACTED",
		SourceFile:     x.strPath,
		SourceLocation: fmt.Sprintf("L%d", ln),
		Weight:         1.0,
	})
}

// ── Using directives ──────────────────────────────────────────────────────────

func (x *csharpExtractor) walkUsing(node *sitter.Node) {
	// using_directive:
	//   "using" "static"? ("global" "::")? qualified_name ";"
	//   "using" identifier "=" qualified_name ";"  (alias)
	raw := x.readQualifiedName(node)
	if raw == "" {
		return
	}

	isAlias := false
	aliasName := ""
	for _, c := range children(node) {
		if c.Kind() == "name_equals" {
			// alias form: `using A = B.C`
			nameNode := c.ChildByFieldName("name")
			if nameNode == nil {
				nameNode = c.Child(0)
			}
			if nameNode != nil {
				aliasName = x.text(nameNode)
			}
			isAlias = true
		}
	}

	tgtID := base.MakeID(raw)
	// Stamp scope metadata on the import edge for CsharpNameResolver.
	scopeKind := "file"
	var scopeID string
	if len(x.nsNIDStack) > 0 {
		scopeKind = "namespace"
		scopeID = x.nsNIDStack[len(x.nsNIDStack)-1]
	}
	usingKind := "namespace"
	if isAlias {
		usingKind = "alias"
	}
	edgeMeta := map[string]any{
		"target_fqn": raw,
		"using_kind": usingKind,
		"scope_kind": scopeKind,
	}
	if scopeID != "" {
		edgeMeta["scope_id"] = scopeID
	}
	if isAlias && aliasName != "" {
		edgeMeta["alias"] = aliasName
	}
	e := &base.Edge{
		Source:         x.fileNID,
		Target:         tgtID,
		Relation:       "imports",
		Context:        "import",
		Confidence:     "EXTRACTED",
		SourceFile:     x.strPath,
		SourceLocation: fmt.Sprintf("L%d", line(node)),
		Weight:         1.0,
		Metadata:       edgeMeta,
	}
	x.edges = append(x.edges, e)

	if isAlias && aliasName != "" {
		x.usingAliases[aliasName] = raw
	} else {
		x.usingNamespaces = append(x.usingNamespaces, raw)
	}
}

// ── Namespace ─────────────────────────────────────────────────────────────────

func (x *csharpExtractor) walkNamespace(node *sitter.Node, parentNID string) {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	nsName := x.readQualifiedNameNode(nameNode)
	if nsName == "" {
		return
	}

	nid := base.MakeID(x.stem, nsName)
	x.addNode(nid, nsName, line(node))
	x.addEdge(parentNID, nid, "contains", "", line(node))

	// Push namespace onto stacks for scope_chain tracking.
	// A dotted namespace like "MyApp.Services" is pushed as one entry.
	parts := strings.Split(nsName, ".")
	prevLen := len(x.nsNameStack)
	for _, part := range parts {
		if part != "" {
			x.nsNameStack = append(x.nsNameStack, part)
			x.nsNIDStack = append(x.nsNIDStack, base.MakeID(strings.Join(x.nsNameStack, ".")))
		}
	}
	defer func() {
		x.nsNameStack = x.nsNameStack[:prevLen]
		x.nsNIDStack = x.nsNIDStack[:prevLen]
		if prevLen == 0 {
			x.nsScope = ""
		}
	}()
	x.nsScope = strings.Join(x.nsNameStack, ".")

	// Walk namespace body.
	body := node.ChildByFieldName("body")
	if body == nil {
		// file-scoped namespace has no body node; walk siblings.
		for _, c := range children(node) {
			if csharpClassTypes.has(c.Kind()) {
				x.walkTypeDecl(c, nid, x.nsScope)
			} else if c.Kind() == "namespace_declaration" || c.Kind() == "file_scoped_namespace_declaration" {
				x.walkNamespace(c, nid)
			}
		}
		return
	}
	for _, c := range children(body) {
		if csharpClassTypes.has(c.Kind()) {
			x.walkTypeDecl(c, nid, x.nsScope)
		} else if c.Kind() == "namespace_declaration" {
			x.walkNamespace(c, nid)
		}
	}
}

// ── Type declarations ─────────────────────────────────────────────────────────

func (x *csharpExtractor) walkTypeDecl(node *sitter.Node, parentNID, nsScope string) {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	simpleName := x.text(nameNode)
	if simpleName == "" {
		return
	}

	nid := base.MakeID(x.stem, nsScope, simpleName)
	x.addNode(nid, simpleName, line(node))
	x.addEdge(parentNID, nid, "contains", "", line(node))
	x.localTypes[simpleName] = nid
	x.callableClassNIDs[nid] = struct{}{}

	if node.Kind() == "interface_declaration" {
		x.interfaceNIDs[nid] = struct{}{}
	}
	// Detect static class (potential extension method host).
	// A `static class` has "static" in its modifiers.
	if node.Kind() == "class_declaration" && x.hasModifier(node, "static") {
		x.staticClassNIDs[nid] = struct{}{}
	}

	// Base types / interfaces.
	x.walkBaseList(node, nid)

	// Walk declaration body.
	body := node.ChildByFieldName("body")
	if body == nil {
		// Some node kinds name it differently.
		for _, c := range children(node) {
			if strings.HasSuffix(c.Kind(), "_body") || c.Kind() == "declaration_list" {
				body = c
				break
			}
		}
	}
	if body == nil {
		return
	}

	fields := map[string]string{}
	for _, member := range children(body) {
		switch {
		case csharpFuncTypes.has(member.Kind()):
			x.walkMethod(member, nid, simpleName, fields)
		case csharpClassTypes.has(member.Kind()):
			x.walkTypeDecl(member, nid, nsScope+"."+simpleName)
		case member.Kind() == "field_declaration":
			x.walkField(member, fields)
			// References edge: field's declared type.
			for _, c := range namedChildren(member) {
				if c.Kind() == "variable_declaration" {
					typeNode := c.ChildByFieldName("type")
					if typeNode != nil {
						x.emitTypeRef(nid, x.simpleTypeName(typeNode), "field", line(member))
					}
					break
				}
			}
		case member.Kind() == "property_declaration":
			x.walkProperty(member, fields)
			// References edge: property's declared type.
			typeNode := member.ChildByFieldName("type")
			if typeNode != nil {
				x.emitTypeRef(nid, x.simpleTypeName(typeNode), "field", line(member))
			}
		}
	}
	if len(fields) > 0 {
		x.fieldTypes[nid] = fields
	}
}

// walkBaseList emits inherits/implements edges from the base_list.
func (x *csharpExtractor) walkBaseList(node *sitter.Node, classNID string) {
	for _, c := range children(node) {
		if c.Kind() != "base_list" {
			continue
		}
		// In tree-sitter-c-sharp, base_list children are type nodes directly
		// (identifier, generic_name, qualified_name).
		for _, bt := range namedChildren(c) {
			name := x.simpleTypeName(bt)
			if name == "" || csharpBuiltins.has(name) {
				continue
			}
			tgtID := base.MakeID(name)
			x.addEdge(classNID, tgtID, "inherits", "type", line(c))
		}
	}
}

func (x *csharpExtractor) walkField(node *sitter.Node, fields map[string]string) {
	// field_declaration: variable_declaration ";"
	// variable_declaration: type declarator+
	typeName := ""
	for _, c := range namedChildren(node) {
		if c.Kind() == "variable_declaration" {
			typeNode := c.ChildByFieldName("type")
			if typeNode != nil {
				typeName = x.simpleTypeName(typeNode)
			}
			for _, v := range namedChildren(c) {
				if v.Kind() == "variable_declarator" {
					nameNode := v.ChildByFieldName("name")
					if nameNode != nil {
						fields[x.text(nameNode)] = typeName
					}
				}
			}
			return
		}
	}
	for _, c := range namedChildren(node) {
		if c.Kind() == "variable_declaration" {
			for _, v := range namedChildren(c) {
				if v.Kind() == "variable_declarator" {
					nameNode := v.ChildByFieldName("name")
					if nameNode != nil {
						fields[x.text(nameNode)] = typeName
					}
				}
			}
		}
		// Also handle direct variable_declarator children.
		if c.Kind() == "variable_declarator" {
			nameNode := c.ChildByFieldName("name")
			if nameNode != nil {
				fields[x.text(nameNode)] = typeName
			}
		}
	}
}

func (x *csharpExtractor) walkProperty(node *sitter.Node, fields map[string]string) {
	nameNode := node.ChildByFieldName("name")
	typeNode := node.ChildByFieldName("type")
	if nameNode != nil {
		typeName := ""
		if typeNode != nil {
			typeName = x.simpleTypeName(typeNode)
		}
		fields[x.text(nameNode)] = typeName
	}
}

// ── Method walking ────────────────────────────────────────────────────────────

func (x *csharpExtractor) walkMethod(node *sitter.Node, classNID, className string, classFields map[string]string) {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		// Constructor: name from class name.
		if node.Kind() == "constructor_declaration" {
			nameNode = node.ChildByFieldName("identifier")
		}
		if nameNode == nil {
			return
		}
	}
	methodName := x.text(nameNode)
	if methodName == "" {
		return
	}

	// Count parameters for arity metadata and overload disambiguation.
	params := node.ChildByFieldName("parameters")
	paramCount := 0
	isVariadic := false
	if params != nil {
		for _, c := range namedChildren(params) {
			if c.Kind() == "parameter" {
				// Check for params keyword (variadic array).
				for _, pc := range children(c) {
					if pc.Kind() == "params" {
						isVariadic = true
					}
				}
				paramCount++
			}
		}
	}

	// Determine node kind: constructor, operator, or regular method.
	nodeKind := ""
	switch node.Kind() {
	case "constructor_declaration":
		nodeKind = "constructor"
	case "operator_declaration", "conversion_operator_declaration":
		nodeKind = "operator"
	}

	nid := base.MakeID(x.stem, className, methodName)
	if _, ok := x.seenIDs[nid]; ok {
		nid = base.MakeID(x.stem, className, methodName, fmt.Sprintf("%d", paramCount))
	}

	// Collect generic type parameters for substitution.
	typeParams := x.collectTypeParams(node)

	// Extract return type (C# uses "returns" field, not "type").
	// Encode type parameter positions as "#N" for substitution.
	retType := ""
	if nodeKind == "" {
		retNode := node.ChildByFieldName("returns")
		if retNode != nil {
			raw := x.simpleTypeName(retNode)
			if raw != "" {
				// Check if return type is a type parameter.
				for i, tp := range typeParams {
					if raw == tp {
						raw = fmt.Sprintf("#%d", i)
						break
					}
				}
				retType = raw
			}
		}
	}

	x.addNodeWithMeta(nid, methodName, line(node), paramCount, isVariadic, nodeKind)
	// Store return type and type params for generic/chained resolution.
	if retType != "" && !csharpBuiltins.has(retType) {
		for _, n := range x.nodes {
			if n.ID == nid {
				if n.Metadata == nil {
					n.Metadata = map[string]any{}
				}
				n.Metadata["_ret"] = retType
				if len(typeParams) > 0 {
					n.Metadata["type_params"] = typeParams
					n.Metadata["type_param_count"] = len(typeParams)
				}
				break
			}
		}
	}
	x.addEdge(classNID, nid, "method", "method", line(node))
	x.callableNIDs[nid] = struct{}{}

	// Detect extension method: static class + first parameter with `this` modifier.
	if _, isStatic := x.staticClassNIDs[classNID]; isStatic && nodeKind == "" {
		if extType := x.isExtensionMethod(params); extType != "" {
			// Store extension metadata for the resolver pass.
			for _, n := range x.nodes {
				if n.ID == nid {
					if n.Metadata == nil {
						n.Metadata = map[string]any{}
					}
					n.Metadata["extension"] = true
					n.Metadata["extended_type"] = extType
					n.Metadata["arity"] = paramCount - 1 // minus the `this` param
					n.Metadata["min_arity"] = paramCount - 1
					break
				}
			}
		}
	}

	// References edge: return type.
	if retType != "" {
		x.emitTypeRef(nid, retType, "return_type", line(node))
	}

	// Record constructor call sites with arity for constructor resolution pass.
	if nodeKind == "constructor" {
		x.rawCalls = append(x.rawCalls, &base.RawCall{
			CallerNID:      nid,
			Callee:         "__ctor_self__",
			Language:       "csharp",
			SourceFile:     x.strPath,
			SourceLocation: fmt.Sprintf("L%d", line(node)),
			FieldOwner:     base.OptString(fmt.Sprintf("arity:%d", paramCount)),
		})
	}

	// Collect parameter types for the call walk.
	paramTypes := base.TypeTable{}
	for k, v := range classFields {
		paramTypes[k] = v
	}
	paramTypes["this"] = className
	paramTypes["base"] = className

	if params != nil {
		for _, param := range namedChildren(params) {
			if param.Kind() == "parameter" {
				pName := param.ChildByFieldName("name")
				pType := param.ChildByFieldName("type")
				if pName != nil {
					typeName := ""
					if pType != nil {
						typeName = x.simpleTypeName(pType)
						paramTypes.SetDefault(x.text(pName), typeName)
						x.emitTypeRef(nid, typeName, "parameter_type", line(param))
					} else {
						paramTypes.SetDefault(x.text(pName), "")
					}
				}
			}
		}
	}

	body := node.ChildByFieldName("body")
	if body != nil {
		x.walkCalls(body, nid, className, paramTypes)
	}
}

// ── Call walking ──────────────────────────────────────────────────────────────

func (x *csharpExtractor) walkCalls(node *sitter.Node, callerNID, selfType string, typeTable base.TypeTable) {
	if node == nil {
		return
	}
	switch node.Kind() {
	case "invocation_expression":
		x.recordCall(node, callerNID, selfType, typeTable)
	case "object_creation_expression":
		x.recordNewCall(node, callerNID)
	case "local_declaration_statement":
		// `Foo bar = ...`
		decl := node.ChildByFieldName("declaration")
		if decl != nil {
			x.collectLocalTypes(decl, typeTable)
		}
	}
	for _, c := range children(node) {
		x.walkCalls(c, callerNID, selfType, typeTable)
	}
}

func (x *csharpExtractor) collectLocalTypes(node *sitter.Node, typeTable base.TypeTable) {
	// variable_declaration: type declarator+
	typeNode := node.ChildByFieldName("type")
	typeName := ""
	isVar := false
	if typeNode != nil {
		if typeNode.Kind() == "implicit_type" || x.text(typeNode) == "var" {
			isVar = true
		} else {
			typeName = x.simpleTypeName(typeNode)
		}
	}

	for _, c := range namedChildren(node) {
		if c.Kind() != "variable_declarator" {
			continue
		}
		nameNode := c.ChildByFieldName("name")
		if nameNode == nil {
			continue
		}
		varName := x.text(nameNode)
		if !isVar {
			typeTable.SetDefault(varName, typeName)
			continue
		}
		// var type inference: try to determine type from initializer.
		initNode := c.ChildByFieldName("value")
		if initNode == nil {
			typeTable.SetDefault(varName, "")
			continue
		}
		switch initNode.Kind() {
		case "object_creation_expression":
			// var x = new Foo(...) → x is Foo
			typeNodeInner := initNode.ChildByFieldName("type")
			if typeNodeInner != nil {
				inferred := x.simpleTypeName(typeNodeInner)
				if inferred != "" && !csharpBuiltins.has(inferred) {
					typeTable.SetDefault(varName, inferred)
					continue
				}
			}
		case "invocation_expression":
			// var x = R.M<A>(...) → defer to resolver via RawCall marker
			// Record the variable name and the invocation for later typing.
			// We encode: Callee="__var_typed__", Receiver=varName, MemberReceiver=callee text
			funcNode := initNode.ChildByFieldName("function")
			if funcNode != nil {
				callee, recvText, typeArgs := x.extractCallParts(funcNode)
				if callee != "" {
					x.rawCalls = append(x.rawCalls, &base.RawCall{
						CallerNID:      "__var__:" + varName,
						Callee:         "__var_typed__",
						Language:       "csharp",
						MemberReceiver: base.OptString(callee),
						ReceiverType:   base.OptString(recvText),
						FieldOwner:     base.OptString(typeArgs),
						SourceFile:     x.strPath,
						SourceLocation: fmt.Sprintf("L%d", line(node)),
					})
				}
			}
		}
		typeTable.SetDefault(varName, "")
	}
}

// extractCallParts extracts (callee, receiver, typeArgs) from a function node.
func (x *csharpExtractor) extractCallParts(funcNode *sitter.Node) (callee, receiver, typeArgs string) {
	switch funcNode.Kind() {
	case "identifier":
		callee = x.text(funcNode)
	case "member_access_expression":
		nameNode := funcNode.ChildByFieldName("name")
		exprNode := funcNode.ChildByFieldName("expression")
		if nameNode != nil {
			callee = x.text(nameNode)
		}
		if exprNode != nil {
			receiver = x.text(exprNode)
		}
	case "generic_name":
		nameNode := funcNode.ChildByFieldName("identifier")
		if nameNode != nil {
			callee = x.text(nameNode)
		}
		// Extract type arguments.
		for _, c := range children(funcNode) {
			if c.Kind() == "type_argument_list" {
				var args []string
				for _, arg := range namedChildren(c) {
					if name := x.simpleTypeName(arg); name != "" {
						args = append(args, name)
					}
				}
				typeArgs = strings.Join(args, ",")
				break
			}
		}
	}
	return
}

func (x *csharpExtractor) recordCall(node *sitter.Node, callerNID, selfType string, typeTable base.TypeTable) {
	// invocation_expression:
	//   function: (identifier | member_access_expression | ...) arguments
	funcNode := node.ChildByFieldName("function")
	if funcNode == nil {
		return
	}

	callee := ""
	receiverText := ""
	isMember := false
	var typeArgList []string // explicit type arguments, e.g. M<Foo, Bar>()

	switch funcNode.Kind() {
	case "identifier":
		callee = x.text(funcNode)
	case "member_access_expression":
		// expr.Name  or  expr.Name<T>
		exprNode := funcNode.ChildByFieldName("expression")
		nameNode := funcNode.ChildByFieldName("name")
		if nameNode == nil {
			return
		}
		if nameNode.Kind() == "generic_name" {
			// expr.Method<T>()
			idNode := nameNode.ChildByFieldName("identifier")
			if idNode != nil {
				callee = x.text(idNode)
			}
			typeArgList = x.extractTypeArgs(nameNode)
		} else {
			callee = x.text(nameNode)
		}
		if exprNode != nil {
			receiverText = x.simpleReceiverName(exprNode)
		}
		isMember = true
	case "generic_name":
		// Method<T>() (unqualified generic call)
		nameNode := funcNode.ChildByFieldName("identifier")
		if nameNode != nil {
			callee = x.text(nameNode)
		}
		typeArgList = x.extractTypeArgs(funcNode)
	default:
		return
	}
	if callee == "" {
		return
	}

	receiverType := ""
	receiverBound := false
	if isMember {
		switch receiverText {
		case "this":
			receiverType = selfType
			receiverBound = true
		case "base":
			receiverType = selfType
			receiverBound = true
		case "":
		default:
			if t, ok := typeTable[receiverText]; ok && t != "" {
				receiverType = t
				receiverBound = true
			} else {
				receiverType = receiverText
			}
		}
	}

	rc := &base.RawCall{
		CallerNID:      callerNID,
		Callee:         callee,
		IsMemberCall:   isMember,
		Language:       "csharp",
		SourceFile:     x.strPath,
		SourceLocation: fmt.Sprintf("L%d", line(node)),
	}
	if isMember {
		rc.MemberReceiver = base.OptString(receiverText)
		rc.ReceiverType = base.OptString(receiverType)
		rc.ReceiverBound = receiverBound
	}
	// Store type arguments for generic type substitution.
	if len(typeArgList) > 0 {
		rc.ImportPath = base.OptString(strings.Join(typeArgList, ","))
	}
	x.rawCalls = append(x.rawCalls, rc)
}

// extractTypeArgs extracts type argument names from a generic_name node.
// E.g., `Method<Foo, Bar>` → ["Foo", "Bar"]
func (x *csharpExtractor) extractTypeArgs(node *sitter.Node) []string {
	var args []string
	for _, c := range children(node) {
		if c.Kind() != "type_argument_list" {
			continue
		}
		for _, arg := range namedChildren(c) {
			if name := x.simpleTypeName(arg); name != "" {
				args = append(args, name)
			}
		}
		break
	}
	return args
}

func (x *csharpExtractor) recordNewCall(node *sitter.Node, callerNID string) {
	typeNode := node.ChildByFieldName("type")
	if typeNode == nil {
		return
	}
	typeName := x.simpleTypeName(typeNode)
	if typeName == "" || csharpBuiltins.has(typeName) {
		return
	}
	x.rawCalls = append(x.rawCalls, &base.RawCall{
		CallerNID:      callerNID,
		Callee:         typeName,
		IsMemberCall:   false,
		Language:       "csharp",
		SourceFile:     x.strPath,
		SourceLocation: fmt.Sprintf("L%d", line(node)),
	})
}

// hasModifier checks if a declaration node has a modifier of the given keyword.
func (x *csharpExtractor) hasModifier(node *sitter.Node, keyword string) bool {
	for _, c := range children(node) {
		if c.Kind() == "modifier" && x.text(c) == keyword {
			return true
		}
		// modifiers can also be in a modifier_list
		if c.Kind() == "modifier_list" {
			for _, m := range children(c) {
				if m.Kind() == "modifier" && x.text(m) == keyword {
					return true
				}
			}
		}
	}
	return false
}

// isExtensionMethod checks if a method has `this T` as its first parameter.
// Returns the extended type name if it's an extension method.
func (x *csharpExtractor) isExtensionMethod(params *sitter.Node) string {
	if params == nil {
		return ""
	}
	for _, param := range namedChildren(params) {
		if param.Kind() != "parameter" {
			continue
		}
		// First parameter with "this" modifier → extension method.
		for _, c := range children(param) {
			if c.Kind() == "this" {
				// The type follows.
				typeNode := param.ChildByFieldName("type")
				if typeNode != nil {
					return x.simpleTypeName(typeNode)
				}
			}
		}
		break // Only check first parameter.
	}
	return ""
}

// collectTypeParams extracts generic type parameter names from a method/type declaration.
// E.g., `void Foo<T, U>()` → ["T", "U"]
func (x *csharpExtractor) collectTypeParams(node *sitter.Node) []string {
	var params []string
	for _, c := range children(node) {
		if c.Kind() != "type_parameter_list" {
			continue
		}
		for _, tp := range namedChildren(c) {
			if tp.Kind() == "type_parameter" {
				nameNode := tp.ChildByFieldName("name")
				if nameNode == nil {
					for _, pc := range namedChildren(tp) {
						if pc.Kind() == "identifier" {
							nameNode = pc
							break
						}
					}
				}
				if nameNode != nil {
					if name := x.text(nameNode); name != "" {
						params = append(params, name)
					}
				}
			}
		}
		break
	}
	return params
}

// ── Type name helpers ─────────────────────────────────────────────────────────

func (x *csharpExtractor) simpleTypeName(node *sitter.Node) string {
	if node == nil {
		return ""
	}
	switch node.Kind() {
	case "identifier":
		return x.text(node)
	case "generic_name":
		nameNode := node.ChildByFieldName("identifier")
		if nameNode != nil {
			return x.text(nameNode)
		}
	case "qualified_name":
		// A.B.C → take last part
		nameNode := node.ChildByFieldName("name")
		if nameNode != nil {
			return x.simpleTypeName(nameNode)
		}
	case "nullable_type":
		typeNode := node.ChildByFieldName("type")
		if typeNode != nil {
			return x.simpleTypeName(typeNode)
		}
	case "array_type":
		typeNode := node.ChildByFieldName("type")
		if typeNode != nil {
			return x.simpleTypeName(typeNode)
		}
	case "predefined_type":
		return x.text(node)
	}
	// Fallback: look for an identifier child.
	for _, c := range namedChildren(node) {
		if c.Kind() == "identifier" {
			return x.text(c)
		}
	}
	return ""
}

func (x *csharpExtractor) simpleReceiverName(node *sitter.Node) string {
	if node == nil {
		return ""
	}
	switch node.Kind() {
	case "identifier":
		return x.text(node)
	case "this_expression":
		return "this"
	case "base_expression":
		return "base"
	case "member_access_expression":
		nameNode := node.ChildByFieldName("name")
		if nameNode != nil {
			return x.text(nameNode)
		}
	}
	return ""
}

// readQualifiedName reads a dotted name from an arbitrary subtree.
func (x *csharpExtractor) readQualifiedName(node *sitter.Node) string {
	for _, c := range namedChildren(node) {
		if name := x.readQualifiedNameNode(c); name != "" {
			return name
		}
	}
	return ""
}

func (x *csharpExtractor) readQualifiedNameNode(node *sitter.Node) string {
	if node == nil {
		return ""
	}
	switch node.Kind() {
	case "identifier":
		return x.text(node)
	case "qualified_name":
		// tree-sitter-c-sharp uses "qualifier" and "name" (not "left"/"right")
		qualifier := node.ChildByFieldName("qualifier")
		name := node.ChildByFieldName("name")
		l := x.readQualifiedNameNode(qualifier)
		r := x.readQualifiedNameNode(name)
		if l != "" && r != "" {
			return l + "." + r
		}
		// Fallback: collect all identifier children in order
		if l == "" && r == "" {
			var parts []string
			for _, c := range children(node) {
				if c.Kind() == "identifier" {
					parts = append(parts, x.text(c))
				}
			}
			if len(parts) > 0 {
				result := parts[0]
				for _, p := range parts[1:] {
					result += "." + p
				}
				return result
			}
		}
		return l + r
	case "alias_qualified_name":
		nameNode := node.ChildByFieldName("name")
		if nameNode != nil {
			return x.readQualifiedNameNode(nameNode)
		}
	case "generic_name":
		// Foo<T> → just "Foo"
		nameNode := node.ChildByFieldName("identifier")
		if nameNode != nil {
			return x.text(nameNode)
		}
	}
	return ""
}
