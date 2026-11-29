// Package cpp is C++ language support for the funcscan extraction pipeline.
package cpp

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/notrobot1/funcscan2/extractors/base"
	sitter "github.com/tree-sitter/go-tree-sitter"
	tscpp "github.com/tree-sitter/tree-sitter-cpp/bindings/go"
)

type cppExtractor struct {
	source  []byte
	strPath string
	stem    string
	fileNID string

	nodes   []*base.Node
	edges   []*base.Edge
	seenIDs map[string]struct{}

	callableNIDs      map[string]struct{}
	callableClassNIDs map[string]struct{}
	interfaceNIDs     map[string]struct{} // abstract classes

	localTypes map[string]string
	fieldTypes map[string]map[string]string

	// nsStack: current namespace chain (e.g. ["MyApp", "Detail"])
	nsStack []string

	rawCalls []*base.RawCall

	// outOfLine stores functions declared outside any class body with a
	// qualified name (e.g. `void MyClass::method()`).
	// format: qualifiedName → nodeID
	outOfLine      map[string]string
	isHeaderGuard  bool // true when the file IS a header guard wrapper
}

// ExtractCPP extracts classes, functions, namespaces, and includes from a C++ file.
func ExtractCPP(path string) (*base.FileResult, error) {
	path = base.NormalizePath(path)
	source, err := base.ReadSourceBytes(path)
	if err != nil {
		return nil, err
	}

	// Apply source normalizations before parsing (byte-length preserving).
	// 1. C++/CLI: ref class, gcnew, ^, % → standard C++
	// 2. Export macros: class DLL_EXPORT Foo → class Foo
	// 3. Conditional directives: blank #if/#else/#endif lines (keep all branch content)
	parseSource := source
	if norm := normalizeCLI(parseSource); norm != nil {
		parseSource = norm
	}
	parseSource = normalizeExportMacros(parseSource)
	if hasCppConditionals(parseSource) {
		parseSource = blankConditionalDirectives(parseSource)
	}

	parser := sitter.NewParser()
	defer parser.Close()
	if err := parser.SetLanguage(sitter.NewLanguage(tscpp.Language())); err != nil {
		return nil, fmt.Errorf("load tree-sitter-cpp: %w", err)
	}
	tree := parser.Parse(parseSource, nil)
	if tree == nil {
		return nil, fmt.Errorf("parse %s: tree-sitter returned nil", path)
	}
	defer tree.Close()

	// Detect header guard for include stamping.
	fileIsHeaderGuard := isCPPHeaderExt(path) && isHeaderGuard(source)

	stem := base.FileStem(path)
	x := &cppExtractor{
		source:            source,
		strPath:           path,
		stem:              stem,
		seenIDs:           map[string]struct{}{},
		callableNIDs:      map[string]struct{}{},
		callableClassNIDs: map[string]struct{}{},
		interfaceNIDs:     map[string]struct{}{},
		localTypes:        map[string]string{},
		fieldTypes:        map[string]map[string]string{},
		outOfLine:         map[string]string{},
		isHeaderGuard:     fileIsHeaderGuard,
	}
	x.fileNID = base.MakeID(path)
	x.addNode(x.fileNID, filepath.Base(path), 1)

	x.walkTop(tree.RootNode())

	// Mark properties.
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
			n.Metadata["language"] = "cpp"
			n.Metadata["kind"] = "abstract"
		}
	}

	// Store out-of-line map on file node for the resolver.
	if len(x.outOfLine) > 0 {
		if x.nodes[0].Metadata == nil {
			x.nodes[0].Metadata = map[string]any{}
		}
		x.nodes[0].Metadata["_cpp_outofline"] = x.outOfLine
	}
	if len(x.fieldTypes) > 0 {
		x.nodes[0].GoFields = x.fieldTypes
	}

	// Augment with string-named test cases (doctest/Catch2 TEST_CASE("name")).
	testNodes, testEdges := augmentStringTests(source, path, stem, x.fileNID)
	x.nodes = append(x.nodes, testNodes...)
	x.edges = append(x.edges, testEdges...)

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

// ── Helpers ───────────────────────────────────────────────────────────────────

func (x *cppExtractor) text(n *sitter.Node) string { return readText(n, x.source) }

func (x *cppExtractor) addNode(nid, label string, ln int) {
	if _, ok := x.seenIDs[nid]; ok {
		return
	}
	x.seenIDs[nid] = struct{}{}
	x.nodes = append(x.nodes, &base.Node{
		ID:             nid,
		Label:          label,
		FileType:       "code",
		SourceFile:     x.strPath,
		SourceLocation: fmt.Sprintf("L%d", ln),
	})
}

func (x *cppExtractor) addEdge(src, tgt, relation, context string, ln int) {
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

func (x *cppExtractor) currentNS() string {
	return strings.Join(x.nsStack, "::")
}

// ── Top-level walker ──────────────────────────────────────────────────────────

func (x *cppExtractor) walkTop(node *sitter.Node) {
	for _, child := range namedChildren(node) {
		x.walkDecl(child, x.fileNID)
	}
}

func (x *cppExtractor) walkDecl(node *sitter.Node, parentNID string) {
	switch node.Kind() {
	case "preproc_include":
		x.walkInclude(node)
	case "namespace_definition":
		x.walkNamespace(node, parentNID)
	case "class_specifier", "struct_specifier":
		x.walkClassDecl(node, parentNID)
	case "union_specifier":
		x.walkStructDecl(node, parentNID)
	case "enum_specifier":
		x.walkEnumDecl(node, parentNID)
	case "function_definition":
		x.walkFunctionDef(node, parentNID)
	case "type_definition":
		x.walkTypedef(node, parentNID)
	case "declaration":
		for _, c := range namedChildren(node) {
			switch c.Kind() {
			case "class_specifier", "struct_specifier", "union_specifier":
				x.walkClassDecl(c, parentNID)
			case "enum_specifier":
				x.walkEnumDecl(c, parentNID)
			}
		}
	case "template_declaration":
		for _, c := range namedChildren(node) {
			x.walkDecl(c, parentNID)
		}
	case "alias_declaration":
		// C++11 `using X = SomeType;` → type alias node.
		x.walkUsingAlias(node, parentNID)
	case "using_declaration":
		// `using Namespace::Name;` — emit import-like edge.
		x.walkUsingDecl(node, parentNID)
	}
}

// ── Namespace ─────────────────────────────────────────────────────────────────

func (x *cppExtractor) walkNamespace(node *sitter.Node, parentNID string) {
	var nsName string
	for _, c := range namedChildren(node) {
		if c.Kind() == "namespace_identifier" {
			nsName = x.text(c)
			break
		}
	}
	if nsName == "" {
		// Anonymous namespace — walk body without creating a node.
		body := node.ChildByFieldName("body")
		if body != nil {
			for _, c := range namedChildren(body) {
				x.walkDecl(c, parentNID)
			}
		}
		return
	}

	nid := base.MakeID(x.stem, x.currentNS(), nsName)
	x.addNode(nid, nsName, line(node))
	x.addEdge(parentNID, nid, "contains", "", line(node))

	x.nsStack = append(x.nsStack, nsName)
	defer func() { x.nsStack = x.nsStack[:len(x.nsStack)-1] }()

	body := node.ChildByFieldName("body")
	if body == nil {
		// C++17 inline/nested namespace: walk all children.
		for _, c := range namedChildren(node) {
			x.walkDecl(c, nid)
		}
		return
	}
	for _, c := range namedChildren(body) {
		x.walkDecl(c, nid)
	}
}

// ── Class declaration ─────────────────────────────────────────────────────────

func (x *cppExtractor) walkClassDecl(node *sitter.Node, parentNID string) {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := x.text(nameNode)
	if name == "" {
		return
	}

	nid := base.MakeID(x.stem, x.currentNS(), name)
	x.addNode(nid, name, line(node))
	x.addEdge(parentNID, nid, "contains", "", line(node))
	x.callableClassNIDs[nid] = struct{}{}
	x.localTypes[name] = nid

	// Namespace metadata for the resolver.
	if ns := x.currentNS(); ns != "" {
		x.nodes[len(x.nodes)-1].Metadata = map[string]any{"namespace": ns}
	}

	// Base classes (inheritance).
	x.walkBaseClauseList(node, nid)

	// Walk class body (field_declaration_list).
	body := node.ChildByFieldName("body")
	if body == nil {
		return
	}
	fields := map[string]string{}
	isAbstract := false
	for _, member := range namedChildren(body) {
		switch member.Kind() {
		case "function_definition":
			x.walkMethodDef(member, nid, name, fields, &isAbstract)
		case "field_declaration":
			// Could be a method declaration (virtual void foo() = 0) or a data field.
			if x.isMethodDecl(member) {
				x.walkMethodDecl(member, nid, name, &isAbstract)
			} else {
				typeName := x.declTypeName(member)
				fieldName := x.fieldDeclName(member)
				if fieldName != "" {
					fields[fieldName] = typeName
				}
				if typeName != "" && !builtinTypes.has(typeName) && !cppStdTypes.has(typeName) {
					x.addEdge(nid, base.MakeID(typeName), "references", "field", line(member))
				}
			}
		case "access_specifier":
			// ignore
		case "class_specifier", "struct_specifier":
			x.walkClassDecl(member, nid)
		case "enum_specifier":
			x.walkEnumDecl(member, nid)
		case "template_declaration":
			for _, c := range namedChildren(member) {
				if c.Kind() == "function_definition" {
					x.walkMethodDef(c, nid, name, fields, &isAbstract)
				}
			}
		}
	}
	if isAbstract {
		x.interfaceNIDs[nid] = struct{}{}
	}
	if len(fields) > 0 {
		x.fieldTypes[nid] = fields
	}
}

func (x *cppExtractor) walkBaseClauseList(node *sitter.Node, classNID string) {
	for _, c := range namedChildren(node) {
		if c.Kind() != "base_class_clause" {
			continue
		}
		for _, base := range namedChildren(c) {
			switch base.Kind() {
			case "type_identifier":
				name := x.text(base)
				if name != "" {
					x.addEdge(classNID, x.resolveType(name), "inherits", "type", line(c))
				}
			case "qualified_identifier":
				name := x.qualifiedName(base)
				if name != "" {
					simpleName := simpleNameOf(name)
					x.addEdge(classNID, x.resolveType(simpleName), "inherits", "type", line(c))
				}
			}
		}
	}
}

// isMethodDecl reports whether a field_declaration contains a function declarator.
// Uses all children (not just named) since function_declarator may be unnamed.
func (x *cppExtractor) isMethodDecl(node *sitter.Node) bool {
	for _, c := range children(node) {
		switch c.Kind() {
		case "function_declarator":
			return true
		}
	}
	return false
}

// walkMethodDecl handles method declarations (not definitions) in class body.
func (x *cppExtractor) walkMethodDecl(node *sitter.Node, classNID, className string, isAbstract *bool) {
	for _, c := range children(node) { // all children, not just named
		if c.Kind() == "function_declarator" {
			name := x.funcName(c)
			if name == "" || name == "~"+className {
				continue
			}
			nid := base.MakeID(x.stem, className, name)
			if _, ok := x.seenIDs[nid]; ok {
				// Overload: disambiguate by line number
				nid = base.MakeID(x.stem, className, name, fmt.Sprintf("%d", line(node)))
			}
			x.addNode(nid, name, line(node))
			x.addEdge(classNID, nid, "method", "method", line(node))
			x.callableNIDs[nid] = struct{}{}
		}
	}
	// Pure virtual detection.
	src := string(x.source[node.StartByte():node.EndByte()])
	if strings.Contains(src, "= 0") || strings.Contains(src, "=0") {
		*isAbstract = true
	}
}

// ── Method and function definitions ──────────────────────────────────────────

func (x *cppExtractor) walkMethodDef(node *sitter.Node, classNID, className string, classFields map[string]string, isAbstract *bool) {
	decl := node.ChildByFieldName("declarator")
	if decl == nil {
		return
	}
	name := x.funcName(decl)
	if name == "" {
		return
	}
	// Skip destructor body (not useful for call graph).
	if strings.HasPrefix(name, "~") {
		return
	}

	nid := base.MakeID(x.stem, className, name)
	if _, ok := x.seenIDs[nid]; ok {
		nid = base.MakeID(x.stem, className, name, fmt.Sprintf("%d", line(node)))
	}

	x.addNode(nid, name, line(node))
	x.addEdge(classNID, nid, "method", "method", line(node))
	x.callableNIDs[nid] = struct{}{}

	// Return type.
	retType := x.returnType(node)
	if retType != "" && !builtinTypes.has(retType) && !cppStdTypes.has(retType) {
		if n := x.nodes[len(x.nodes)-1]; n.ID == nid {
			if n.Metadata == nil {
				n.Metadata = map[string]any{}
			}
			n.Metadata["_ret"] = retType
		}
		x.addEdge(nid, x.resolveType(retType), "references", "return_type", line(node))
	}

	// Parameters.
	paramTypes := base.TypeTable{}
	for k, v := range classFields {
		paramTypes[k] = v
	}
	paramTypes["this"] = className
	x.collectParams(decl, paramTypes, nid)

	body := node.ChildByFieldName("body")
	if body != nil {
		x.walkCalls(body, nid, className, paramTypes)
	}
}

func (x *cppExtractor) walkFunctionDef(node *sitter.Node, parentNID string) {
	decl := node.ChildByFieldName("declarator")
	if decl == nil {
		return
	}

	// Check if this is an out-of-line method definition (qualified name).
	qualName := x.qualifiedFuncName(decl)
	if qualName != "" && strings.Contains(qualName, "::") {
		// Out-of-line: `void Ns::MyClass::method()`
		// methodName = last segment, className = second-to-last segment.
		methodName := simpleNameOf(qualName)
		className := penultimateNameOf(qualName)

		nid := base.MakeID(x.stem, qualName)
		if _, ok := x.seenIDs[nid]; ok {
			nid = base.MakeID(x.stem, qualName, fmt.Sprintf("%d", line(node)))
		}
		x.addNode(nid, methodName, line(node))
		x.addEdge(x.fileNID, nid, "contains", "", line(node))
		x.callableNIDs[nid] = struct{}{}

		// Store for the resolver to attach to the class.
		x.outOfLine[qualName] = nid

		// _cpp_qualified for the resolver pass.
		if n := x.nodes[len(x.nodes)-1]; n.ID == nid {
			if n.Metadata == nil {
				n.Metadata = map[string]any{}
			}
			n.Metadata["_cpp_qualified"] = qualName
			n.Metadata["_cpp_class"] = className
		}

		// Return type.
		retType := x.returnType(node)
		if retType != "" && !builtinTypes.has(retType) && !cppStdTypes.has(retType) {
			x.nodes[len(x.nodes)-1].Metadata["_ret"] = retType
			x.addEdge(nid, x.resolveType(retType), "references", "return_type", line(node))
		}

		paramTypes := base.TypeTable{}
		paramTypes["this"] = className
		x.collectParams(decl, paramTypes, nid)

		body := node.ChildByFieldName("body")
		if body != nil {
			x.walkCalls(body, nid, className, paramTypes)
		}
		return
	}

	// Regular top-level function.
	name := x.funcName(decl)
	if name == "" {
		return
	}

	nid := base.MakeID(x.stem, x.currentNS(), name)
	if _, ok := x.seenIDs[nid]; ok {
		nid = base.MakeID(x.stem, x.currentNS(), name, fmt.Sprintf("%d", line(node)))
	}
	x.addNode(nid, name, line(node))
	x.addEdge(parentNID, nid, "contains", "", line(node))
	x.callableNIDs[nid] = struct{}{}

	retType := x.returnType(node)
	if retType != "" && !builtinTypes.has(retType) && !cppStdTypes.has(retType) {
		if n := x.nodes[len(x.nodes)-1]; n.ID == nid {
			if n.Metadata == nil {
				n.Metadata = map[string]any{}
			}
			n.Metadata["_ret"] = retType
		}
		x.addEdge(nid, x.resolveType(retType), "references", "return_type", line(node))
	}

	paramTypes := base.TypeTable{}
	x.collectParams(decl, paramTypes, nid)

	body := node.ChildByFieldName("body")
	if body != nil {
		x.walkCalls(body, nid, "", paramTypes)
	}
}

// qualifiedFuncName extracts `ClassName::method` from a function_declarator.
func (x *cppExtractor) qualifiedFuncName(decl *sitter.Node) string {
	for _, c := range namedChildren(decl) {
		if c.Kind() == "qualified_identifier" {
			return x.qualifiedName(c)
		}
	}
	return ""
}

// qualifiedName flattens a qualified_identifier to "A::B::C".
func (x *cppExtractor) qualifiedName(node *sitter.Node) string {
	if node == nil {
		return ""
	}
	switch node.Kind() {
	case "identifier", "namespace_identifier", "type_identifier":
		return x.text(node)
	case "qualified_identifier":
		scope := node.ChildByFieldName("scope")
		name := node.ChildByFieldName("name")
		s := x.qualifiedName(scope)
		n := x.qualifiedName(name)
		if s != "" && n != "" {
			return s + "::" + n
		}
		return s + n
	}
	return ""
}

// simpleNameOf returns the last segment of a qualified name.
func simpleNameOf(qualName string) string {
	parts := strings.Split(qualName, "::")
	return parts[len(parts)-1]
}

// penultimateNameOf returns the second-to-last segment (the class name in
// a qualified method name like "MyApp::Dog::speak" → "Dog").
func penultimateNameOf(qualName string) string {
	parts := strings.Split(qualName, "::")
	if len(parts) >= 2 {
		return parts[len(parts)-2]
	}
	return ""
}

// funcName unwraps declarator → function name (identifier).
func (x *cppExtractor) funcName(node *sitter.Node) string {
	if node == nil {
		return ""
	}
	switch node.Kind() {
	case "identifier", "field_identifier":
		return x.text(node)
	case "destructor_name":
		return x.text(node) // ~ClassName
	case "function_declarator":
		decl := node.ChildByFieldName("declarator")
		if decl != nil {
			return x.funcName(decl)
		}
	case "pointer_declarator", "reference_declarator":
		inner := node.ChildByFieldName("declarator")
		if inner != nil {
			return x.funcName(inner)
		}
	case "qualified_identifier":
		name := node.ChildByFieldName("name")
		if name != nil {
			return x.funcName(name)
		}
	case "operator_name":
		return "operator" + x.text(node)
	case "template_function":
		name := node.ChildByFieldName("name")
		if name != nil {
			return x.funcName(name)
		}
	}
	for _, c := range namedChildren(node) {
		if c.Kind() == "identifier" {
			return x.text(c)
		}
	}
	return ""
}

// returnType extracts the return type name from a function_definition node.
func (x *cppExtractor) returnType(node *sitter.Node) string {
	for _, c := range namedChildren(node) {
		switch c.Kind() {
		case "type_identifier":
			return x.text(c)
		case "primitive_type":
			name := x.text(c)
			if name != "void" {
				return name
			}
			return ""
		case "function_declarator", "compound_statement", "field_initializer_list":
			return ""
		case "qualified_identifier":
			return simpleNameOf(x.qualifiedName(c))
		case "template_type":
			nameNode := c.ChildByFieldName("name")
			if nameNode != nil {
				return x.text(nameNode)
			}
		}
	}
	return ""
}

// collectParams reads parameter types and names for the type table.
func (x *cppExtractor) collectParams(decl *sitter.Node, table base.TypeTable, callerNID string) {
	params := decl.ChildByFieldName("parameters")
	if params == nil {
		return
	}
	for _, param := range namedChildren(params) {
		if param.Kind() != "parameter_declaration" && param.Kind() != "optional_parameter_declaration" {
			continue
		}
		typeName := x.declTypeName(param)
		paramName := x.declParamName(param)
		if typeName != "" && !builtinTypes.has(typeName) && !cppStdTypes.has(typeName) {
			x.addEdge(callerNID, x.resolveType(typeName), "references", "parameter_type", line(param))
		}
		if paramName != "" {
			table.SetDefault(paramName, typeName)
		}
	}
}

// ── Struct/union/enum ─────────────────────────────────────────────────────────

func (x *cppExtractor) walkStructDecl(node *sitter.Node, parentNID string) {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := x.text(nameNode)
	if name == "" {
		return
	}
	nid := base.MakeID(x.stem, x.currentNS(), name)
	x.addNode(nid, name, line(node))
	x.addEdge(parentNID, nid, "contains", "", line(node))
	x.callableClassNIDs[nid] = struct{}{}
	x.localTypes[name] = nid

	body := node.ChildByFieldName("body")
	if body == nil {
		return
	}
	fields := map[string]string{}
	for _, member := range namedChildren(body) {
		if member.Kind() == "field_declaration" {
			typeName := x.declTypeName(member)
			fieldName := x.fieldDeclName(member)
			if fieldName != "" {
				fields[fieldName] = typeName
			}
			if typeName != "" && !builtinTypes.has(typeName) && !cppStdTypes.has(typeName) {
				x.addEdge(nid, x.resolveType(typeName), "references", "field", line(member))
			}
		}
	}
	if len(fields) > 0 {
		x.fieldTypes[nid] = fields
	}
}

func (x *cppExtractor) walkEnumDecl(node *sitter.Node, parentNID string) {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := x.text(nameNode)
	if name == "" {
		return
	}
	nid := base.MakeID(x.stem, x.currentNS(), name)
	x.addNode(nid, name, line(node))
	x.addEdge(parentNID, nid, "contains", "", line(node))
	x.callableClassNIDs[nid] = struct{}{}
	x.localTypes[name] = nid

	// Emit case_of edges for enum members (mirrors Python _cpp_extra_walk).
	body := node.ChildByFieldName("body")
	if body != nil {
		for _, member := range namedChildren(body) {
			if member.Kind() == "enumerator" {
				memberName := ""
				if nameNode := member.ChildByFieldName("name"); nameNode != nil {
					memberName = x.text(nameNode)
				} else {
					for _, c := range namedChildren(member) {
						if c.Kind() == "identifier" {
							memberName = x.text(c)
							break
						}
					}
				}
				if memberName == "" {
					continue
				}
				memberNID := base.MakeID(nid, memberName)
				x.addNode(memberNID, memberName, line(member))
				x.addEdge(nid, memberNID, "case_of", "", line(member))
			}
		}
	}
}

func (x *cppExtractor) walkTypedef(node *sitter.Node, parentNID string) {
	var aliasName string
	for _, c := range namedChildren(node) {
		switch c.Kind() {
		case "class_specifier", "struct_specifier":
			x.walkClassDecl(c, parentNID)
		case "union_specifier":
			x.walkStructDecl(c, parentNID)
		case "enum_specifier":
			x.walkEnumDecl(c, parentNID)
		case "type_identifier":
			aliasName = x.text(c)
		}
	}
	if aliasName != "" && x.localTypes[aliasName] == "" {
		nid := base.MakeID(x.stem, x.currentNS(), aliasName)
		if _, ok := x.seenIDs[nid]; !ok {
			x.addNode(nid, aliasName, line(node))
			x.addEdge(parentNID, nid, "contains", "", line(node))
			x.callableClassNIDs[nid] = struct{}{}
			x.localTypes[aliasName] = nid
		}
	}
}

// ── Type aliases ─────────────────────────────────────────────────────────────

// walkUsingAlias handles C++11 `using X = SomeType;` alias declarations.
// Emits a type node for X and a references edge to the aliased type.
// Mirrors Python's handling in _cpp_alias_names / _cpp_extra_walk.
func (x *cppExtractor) walkUsingAlias(node *sitter.Node, parentNID string) {
	// alias_declaration: "using" identifier "=" type
	var aliasName string
	var aliasedType string
	for _, c := range namedChildren(node) {
		switch c.Kind() {
		case "identifier", "type_identifier":
			if aliasName == "" {
				aliasName = x.text(c)
			}
		case "type_descriptor":
			// type_descriptor: type_qualifier? type type_qualifier? abstract_declarator?
			aliasedType = x.declTypeName(c)
		}
	}
	if aliasName == "" || x.localTypes[aliasName] != "" {
		return
	}
	nid := base.MakeID(x.stem, x.currentNS(), aliasName)
	if _, ok := x.seenIDs[nid]; ok {
		return
	}
	x.addNode(nid, aliasName, line(node))
	x.addEdge(parentNID, nid, "contains", "", line(node))
	x.callableClassNIDs[nid] = struct{}{}
	x.localTypes[aliasName] = nid
	if aliasedType != "" && !builtinTypes.has(aliasedType) && !cppStdTypes.has(aliasedType) {
		x.addEdge(nid, x.resolveType(aliasedType), "references", "type", line(node))
	}
}

// walkUsingDecl handles `using Namespace::Name;` declarations.
// Emits an imports edge so the resolver knows Name is in scope.
func (x *cppExtractor) walkUsingDecl(node *sitter.Node, parentNID string) {
	for _, c := range namedChildren(node) {
		if c.Kind() == "qualified_identifier" {
			qualName := x.qualifiedName(c)
			if qualName == "" {
				continue
			}
			simpleName := simpleNameOf(qualName)
			tgtID := base.MakeID(simpleName)
			x.addEdge(x.fileNID, tgtID, "imports", "import", line(node))
		}
	}
}

// ── Include handling ──────────────────────────────────────────────────────────

func (x *cppExtractor) walkInclude(node *sitter.Node) {
	for _, c := range children(node) {
		switch c.Kind() {
		case "system_lib_string":
			raw := strings.Trim(x.text(c), "<>")
			parts := strings.Split(raw, "/")
			name := parts[len(parts)-1]
			stem := strings.TrimSuffix(name, filepath.Ext(name))
			if stem != "" {
				meta := map[string]any{
					"raw_include":  raw,
					"include_kind": "angle",
				}
				// unconditional: include is not inside a preprocessor conditional
				// (header guards are whole-file #ifndef and don't count).
				if x.isHeaderGuard || !hasCppConditionals(x.source) {
					meta["_cpp_include_proof"] = true
				}
				x.edges = append(x.edges, &base.Edge{
					Source:         x.fileNID,
					Target:         base.MakeID(stem),
					Relation:       "imports",
					Context:        "import",
					Confidence:     "EXTRACTED",
					SourceFile:     x.strPath,
					SourceLocation: fmt.Sprintf("L%d", line(node)),
					Weight:         1.0,
					Metadata:       meta,
				})
			}
		case "string_literal":
			raw := ""
			for _, sc := range namedChildren(c) {
				if sc.Kind() == "string_content" {
					raw = x.text(sc)
					break
				}
			}
			if raw == "" {
				raw = strings.Trim(x.text(c), "\"")
			}
			if raw == "" {
				continue
			}
			resolved := resolveCIncludePath(raw, x.strPath)
			if resolved != "" {
				e := &base.Edge{
					Source:         x.fileNID,
					Target:         base.MakeID(resolved),
					Relation:       "imports",
					Context:        "import",
					Confidence:     "EXTRACTED",
					SourceFile:     x.strPath,
					SourceLocation: fmt.Sprintf("L%d", line(node)),
					Weight:         1.0,
				}
				e.TargetFile = resolved
				x.edges = append(x.edges, e)
			} else {
				parts := strings.Split(raw, "/")
				name := parts[len(parts)-1]
				stem := strings.TrimSuffix(name, filepath.Ext(name))
				if stem != "" {
					x.edges = append(x.edges, &base.Edge{
						Source:         x.fileNID,
						Target:         base.MakeID(stem),
						Relation:       "imports",
						Context:        "import",
						Confidence:     "EXTRACTED",
						SourceFile:     x.strPath,
						SourceLocation: fmt.Sprintf("L%d", line(node)),
						Weight:         1.0,
						Metadata: map[string]any{
							"raw_include":  raw,
							"include_kind": "quoted",
						},
					})
				}
			}
		}
	}
}

func resolveCIncludePath(raw, includingFile string) string {
	dir := filepath.Dir(includingFile)
	candidate := filepath.Join(dir, filepath.FromSlash(raw))
	if _, err := os.Stat(candidate); err == nil {
		return base.NormalizePath(candidate)
	}
	return ""
}

// ── Call walking ──────────────────────────────────────────────────────────────

func (x *cppExtractor) walkCalls(node *sitter.Node, callerNID, selfType string, typeTable base.TypeTable) {
	if node == nil {
		return
	}
	switch node.Kind() {
	case "call_expression":
		x.recordCall(node, callerNID, selfType, typeTable)
		return
	case "declaration":
		x.collectLocalVarTypes(node, typeTable)
	case "new_expression":
		// `new Foo(...)` → record as call to constructor.
		typeNode := node.ChildByFieldName("type")
		if typeNode != nil {
			typeName := x.text(typeNode)
			if typeName != "" && !builtinTypes.has(typeName) && !cppStdTypes.has(typeName) {
				x.rawCalls = append(x.rawCalls, &base.RawCall{
					CallerNID:      callerNID,
					Callee:         typeName,
					IsMemberCall:   false,
					Language:       "cpp",
					SourceFile:     x.strPath,
					SourceLocation: fmt.Sprintf("L%d", line(node)),
				})
			}
		}
	}
	for _, c := range children(node) {
		x.walkCalls(c, callerNID, selfType, typeTable)
	}
}

func (x *cppExtractor) collectLocalVarTypes(node *sitter.Node, table base.TypeTable) {
	typeName := ""
	for _, c := range namedChildren(node) {
		switch c.Kind() {
		case "type_identifier":
			typeName = x.text(c)
		case "primitive_type":
			typeName = x.text(c)
		case "identifier":
			if typeName != "" {
				table.SetDefault(x.text(c), typeName)
			}
		case "init_declarator":
			nameNode := c.ChildByFieldName("declarator")
			if nameNode != nil && typeName != "" {
				table.SetDefault(x.text(nameNode), typeName)
			}
		case "qualified_identifier":
			typeName = simpleNameOf(x.qualifiedName(c))
		}
	}
}

func (x *cppExtractor) recordCall(node *sitter.Node, callerNID, selfType string, typeTable base.TypeTable) {
	funcNode := node.ChildByFieldName("function")
	if funcNode == nil {
		return
	}

	callee := ""
	receiverText := ""
	isMember := false
	isQualified := false // Foo::bar()

	switch funcNode.Kind() {
	case "identifier":
		callee = x.text(funcNode)
		if cppBuiltinFuncs.has(callee) {
			x.walkCallArgs(node, callerNID, selfType, typeTable)
			return
		}
	case "field_expression":
		// obj.method() or obj->method()
		fieldNode := funcNode.ChildByFieldName("field")
		argNode := funcNode.ChildByFieldName("argument")
		if fieldNode != nil {
			callee = x.text(fieldNode)
		}
		if argNode != nil {
			receiverText = x.text(argNode)
			if receiverText == "this" {
				receiverText = selfType
			}
		}
		isMember = true
	case "qualified_identifier":
		// Foo::bar() or std::vector::push_back()
		qualName := x.qualifiedName(funcNode)
		if strings.Contains(qualName, "::") {
			parts := strings.SplitN(qualName, "::", 2)
			receiverText = parts[0]
			callee = parts[len(parts)-1]
			isMember = true
			isQualified = true
		} else {
			callee = qualName
		}
	case "template_function":
		name := funcNode.ChildByFieldName("name")
		if name != nil {
			callee = x.funcName(name)
		}
	default:
		x.walkCallArgs(node, callerNID, selfType, typeTable)
		return
	}

	if callee == "" || cppBuiltinFuncs.has(callee) {
		x.walkCallArgs(node, callerNID, selfType, typeTable)
		return
	}

	receiverType := ""
	receiverBound := false
	if isMember {
		if receiverText == selfType || receiverText == "this" {
			receiverType = selfType
			receiverBound = true
		} else if receiverText != "" {
			if t, ok := typeTable[receiverText]; ok && t != "" {
				receiverType = t
				receiverBound = true
			} else if isQualified {
				// Qualified call: receiver is the class name explicitly.
				receiverType = receiverText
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
		Language:       "cpp",
		SourceFile:     x.strPath,
		SourceLocation: fmt.Sprintf("L%d", line(node)),
	}
	if isMember {
		rc.MemberReceiver = base.OptString(receiverText)
		rc.ReceiverType = base.OptString(receiverType)
		rc.ReceiverBound = receiverBound
	}
	x.rawCalls = append(x.rawCalls, rc)
	x.walkCallArgs(node, callerNID, selfType, typeTable)
}

func (x *cppExtractor) walkCallArgs(node *sitter.Node, callerNID, selfType string, typeTable base.TypeTable) {
	argList := node.ChildByFieldName("arguments")
	if argList != nil {
		for _, c := range children(argList) {
			x.walkCalls(c, callerNID, selfType, typeTable)
		}
	}
}

// ── Type helpers ──────────────────────────────────────────────────────────────

func (x *cppExtractor) resolveType(name string) string {
	if nid, ok := x.localTypes[name]; ok {
		return nid
	}
	return base.MakeID(name)
}

func (x *cppExtractor) declTypeName(node *sitter.Node) string {
	for _, c := range namedChildren(node) {
		switch c.Kind() {
		case "type_identifier":
			return x.text(c)
		case "primitive_type":
			return x.text(c)
		case "qualified_identifier":
			return simpleNameOf(x.qualifiedName(c))
		case "template_type":
			nameNode := c.ChildByFieldName("name")
			if nameNode != nil {
				return x.text(nameNode)
			}
		case "struct_specifier", "class_specifier", "union_specifier":
			nameNode := c.ChildByFieldName("name")
			if nameNode != nil {
				return x.text(nameNode)
			}
		}
	}
	return ""
}

func (x *cppExtractor) declParamName(node *sitter.Node) string {
	for _, c := range namedChildren(node) {
		if c.Kind() == "identifier" {
			return x.text(c)
		}
		if c.Kind() == "pointer_declarator" || c.Kind() == "reference_declarator" {
			if inner := c.ChildByFieldName("declarator"); inner != nil {
				if inner.Kind() == "identifier" {
					return x.text(inner)
				}
			}
		}
	}
	return ""
}

func (x *cppExtractor) fieldDeclName(node *sitter.Node) string {
	for _, c := range namedChildren(node) {
		if c.Kind() == "field_identifier" {
			return x.text(c)
		}
	}
	return ""
}
