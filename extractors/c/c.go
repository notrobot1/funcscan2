// Package clang is the C language support for the funcscan extraction pipeline.
package clang

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/notrobot1/funcscan2/extractors/base"
	sitter "github.com/tree-sitter/go-tree-sitter"
	tsc "github.com/tree-sitter/tree-sitter-c/bindings/go"
)

type cExtractor struct {
	source  []byte
	strPath string
	stem    string
	fileNID string

	nodes   []*base.Node
	edges   []*base.Edge
	seenIDs map[string]struct{}

	callableNIDs      map[string]struct{}
	callableClassNIDs map[string]struct{}

	localTypes    map[string]string
	fieldTypes    map[string]map[string]string
	rawCalls      []*base.RawCall
	isHeaderGuard bool
}

// ExtractC extracts functions, structs, typedefs, and includes from a .c/.h file.
func ExtractC(path string) (*base.FileResult, error) {
	path = base.NormalizePath(path)
	source, err := base.ReadSourceBytes(path)
	if err != nil {
		return nil, err
	}

	// Blank #if/#else/#endif directive lines so both branches are visible.
	parseSource := source
	if hasCConditionals(parseSource) {
		parseSource = blankConditionalDirectives(parseSource)
	}

	parser := sitter.NewParser()
	defer parser.Close()
	if err := parser.SetLanguage(sitter.NewLanguage(tsc.Language())); err != nil {
		return nil, fmt.Errorf("load tree-sitter-c: %w", err)
	}
	tree := parser.Parse(parseSource, nil)
	if tree == nil {
		return nil, fmt.Errorf("parse %s: tree-sitter returned nil", path)
	}
	defer tree.Close()

	fileIsHeaderGuard := isCHeaderExt(path) && isHeaderGuard(source)

	stem := base.FileStem(path)
	x := &cExtractor{
		source:            source,
		strPath:           path,
		stem:              stem,
		seenIDs:           map[string]struct{}{},
		callableNIDs:      map[string]struct{}{},
		callableClassNIDs: map[string]struct{}{},
		localTypes:        map[string]string{},
		fieldTypes:        map[string]map[string]string{},
		isHeaderGuard:     fileIsHeaderGuard,
	}
	x.fileNID = base.MakeID(path)
	x.addNode(x.fileNID, filepath.Base(path), 1)

	x.walkTop(tree.RootNode())

	for _, n := range x.nodes {
		if _, ok := x.callableNIDs[n.ID]; ok {
			n.Callable = true
		}
		if _, ok := x.callableClassNIDs[n.ID]; ok {
			n.Callable = true
			n.CallableClass = true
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

func (x *cExtractor) text(n *sitter.Node) string { return readText(n, x.source) }

func (x *cExtractor) addNode(nid, label string, ln int) {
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

func (x *cExtractor) addEdge(src, tgt, relation, context string, ln int) {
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

// ── Top-level walker ──────────────────────────────────────────────────────────

func (x *cExtractor) walkTop(node *sitter.Node) {
	for _, child := range namedChildren(node) {
		x.walkDecl(child, x.fileNID)
	}
}

func (x *cExtractor) walkDecl(child *sitter.Node, parentNID string) {
	switch child.Kind() {
	case "preproc_include":
		x.walkInclude(child)
	case "function_definition":
		x.walkFunctionDef(child, parentNID)
	case "type_definition":
		x.walkTypedef(child)
	case "struct_specifier", "union_specifier":
		x.walkStructDecl(child, parentNID)
	case "enum_specifier":
		x.walkEnumDecl(child, parentNID)
	case "declaration":
		for _, c := range namedChildren(child) {
			if c.Kind() == "struct_specifier" || c.Kind() == "union_specifier" {
				x.walkStructDecl(c, parentNID)
			} else if c.Kind() == "enum_specifier" {
				x.walkEnumDecl(c, parentNID)
			}
		}
	}
}

// ── Include handling ──────────────────────────────────────────────────────────

func (x *cExtractor) walkInclude(node *sitter.Node) {
	for _, c := range children(node) {
		switch c.Kind() {
		case "system_lib_string":
			raw := strings.Trim(x.text(c), "<>")
			parts := strings.Split(raw, "/")
			name := parts[len(parts)-1]
			stem := strings.TrimSuffix(name, filepath.Ext(name))
			if stem != "" {
				tgtID := base.MakeID(stem)
				x.edges = append(x.edges, &base.Edge{
					Source:         x.fileNID,
					Target:         tgtID,
					Relation:       "imports",
					Context:        "import",
					Confidence:     "EXTRACTED",
					SourceFile:     x.strPath,
					SourceLocation: fmt.Sprintf("L%d", line(node)),
					Weight:         1.0,
					Metadata: map[string]any{
						"raw_include":  raw,
						"include_kind": "angle",
					},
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
			// Try to resolve relative to including file.
			resolved := resolveCIncludePath(raw, x.strPath)
			if resolved != "" {
				tgtID := base.MakeID(resolved)
				e := &base.Edge{
					Source:         x.fileNID,
					Target:         tgtID,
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
				// Bare-stem fallback with metadata for the resolver.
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

// resolveCIncludePath tries to find a quoted header relative to the including file.
func resolveCIncludePath(raw, includingFile string) string {
	dir := filepath.Dir(includingFile)
	candidate := filepath.Join(dir, filepath.FromSlash(raw))
	if _, err := os.Stat(candidate); err == nil {
		return base.NormalizePath(candidate)
	}
	return ""
}

// ── Function definition ───────────────────────────────────────────────────────

func (x *cExtractor) walkFunctionDef(node *sitter.Node, parentNID string) {
	decl := node.ChildByFieldName("declarator")
	if decl == nil {
		return
	}
	name := x.funcName(decl)
	if name == "" {
		return
	}

	nid := base.MakeID(x.stem, name)
	if _, ok := x.seenIDs[nid]; ok {
		// Disambiguate duplicate names (overloads via macros etc.)
		nid = base.MakeID(x.stem, name, fmt.Sprintf("%d", line(node)))
	}

	x.addNode(nid, name, line(node))
	x.addEdge(parentNID, nid, "contains", "", line(node))
	x.callableNIDs[nid] = struct{}{}

	// Return type.
	retType := x.returnType(node)
	if retType != "" && !builtinTypes.has(retType) {
		if n := x.nodes[len(x.nodes)-1]; n.ID == nid {
			n.Metadata = map[string]any{"_ret": retType}
		}
		x.addEdge(nid, base.MakeID(retType), "references", "return_type", line(node))
	}

	// Parameters.
	paramTypes := base.TypeTable{}
	params := decl.ChildByFieldName("parameters")
	if params != nil {
		for _, param := range namedChildren(params) {
			if param.Kind() == "parameter_declaration" {
				typeName := x.declTypeName(param)
				paramName := x.declParamName(param)
				if typeName != "" && !builtinTypes.has(typeName) {
					x.addEdge(nid, base.MakeID(typeName), "references", "parameter_type", line(param))
				}
				if paramName != "" {
					paramTypes.SetDefault(paramName, typeName)
				}
			}
		}
	}

	// Walk body for calls.
	body := node.ChildByFieldName("body")
	if body != nil {
		x.walkCalls(body, nid, paramTypes)
	}
}

// funcName recursively unwraps a declarator to find the function identifier.
// Mirrors Python _get_c_func_name.
func (x *cExtractor) funcName(node *sitter.Node) string {
	if node == nil {
		return ""
	}
	switch node.Kind() {
	case "identifier":
		return x.text(node)
	case "function_declarator":
		decl := node.ChildByFieldName("declarator")
		if decl != nil {
			return x.funcName(decl)
		}
	case "pointer_declarator":
		inner := node.ChildByFieldName("declarator")
		if inner != nil {
			return x.funcName(inner)
		}
	}
	for _, c := range namedChildren(node) {
		if c.Kind() == "identifier" {
			return x.text(c)
		}
	}
	return ""
}

// returnType extracts the simple return type name from a function_definition.
func (x *cExtractor) returnType(node *sitter.Node) string {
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
		case "function_declarator", "compound_statement":
			return ""
		}
	}
	return ""
}

// ── Struct/union/enum ─────────────────────────────────────────────────────────

func (x *cExtractor) walkStructDecl(node *sitter.Node, parentNID string) {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := x.text(nameNode)
	if name == "" {
		return
	}
	nid := base.MakeID(x.stem, name)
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
			if typeName != "" && !builtinTypes.has(typeName) {
				x.addEdge(nid, base.MakeID(typeName), "references", "field", line(member))
			}
		}
	}
	if len(fields) > 0 {
		x.fieldTypes[nid] = fields
	}
}

func (x *cExtractor) walkTypedef(node *sitter.Node) {
	var aliasName string
	for _, c := range namedChildren(node) {
		switch c.Kind() {
		case "struct_specifier", "union_specifier":
			x.walkStructDecl(c, x.fileNID)
		case "enum_specifier":
			x.walkEnumDecl(c, x.fileNID)
		case "type_identifier":
			aliasName = x.text(c)
		}
	}
	if aliasName != "" && x.localTypes[aliasName] == "" {
		nid := base.MakeID(x.stem, aliasName)
		if _, ok := x.seenIDs[nid]; !ok {
			x.addNode(nid, aliasName, line(node))
			x.addEdge(x.fileNID, nid, "contains", "", line(node))
			x.callableClassNIDs[nid] = struct{}{}
			x.localTypes[aliasName] = nid
		}
	}
}

func (x *cExtractor) walkEnumDecl(node *sitter.Node, parentNID string) {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return
	}
	name := x.text(nameNode)
	if name == "" {
		return
	}
	nid := base.MakeID(x.stem, name)
	x.addNode(nid, name, line(node))
	x.addEdge(parentNID, nid, "contains", "", line(node))
	x.callableClassNIDs[nid] = struct{}{}
	x.localTypes[name] = nid
}

// ── Call walking ──────────────────────────────────────────────────────────────

func (x *cExtractor) walkCalls(node *sitter.Node, callerNID string, typeTable base.TypeTable) {
	if node == nil {
		return
	}
	if node.Kind() == "call_expression" {
		x.recordCall(node, callerNID, typeTable)
		return
	}
	if node.Kind() == "declaration" {
		x.collectLocalVarTypes(node, typeTable)
	}
	for _, c := range children(node) {
		x.walkCalls(c, callerNID, typeTable)
	}
}

func (x *cExtractor) collectLocalVarTypes(node *sitter.Node, table base.TypeTable) {
	typeName := ""
	for _, c := range namedChildren(node) {
		switch c.Kind() {
		case "type_identifier":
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
		}
	}
}

func (x *cExtractor) recordCall(node *sitter.Node, callerNID string, typeTable base.TypeTable) {
	funcNode := node.ChildByFieldName("function")
	if funcNode == nil {
		return
	}

	callee := ""
	receiverText := ""
	isMember := false

	switch funcNode.Kind() {
	case "identifier":
		callee = x.text(funcNode)
		if cBuiltinFuncs.has(callee) {
			x.walkCallArgs(node, callerNID, typeTable)
			return
		}
	case "field_expression":
		fieldNode := funcNode.ChildByFieldName("field")
		argNode := funcNode.ChildByFieldName("argument")
		if fieldNode != nil {
			callee = x.text(fieldNode)
		}
		if argNode != nil {
			receiverText = x.text(argNode)
		}
		isMember = true
	default:
		x.walkCallArgs(node, callerNID, typeTable)
		return
	}

	if callee != "" {
		receiverType := ""
		receiverBound := false
		if isMember && receiverText != "" {
			if t, ok := typeTable[receiverText]; ok && t != "" {
				receiverType = t
				receiverBound = true
			} else {
				receiverType = receiverText
			}
		}
		rc := &base.RawCall{
			CallerNID:      callerNID,
			Callee:         callee,
			IsMemberCall:   isMember,
			Language:       "c",
			SourceFile:     x.strPath,
			SourceLocation: fmt.Sprintf("L%d", line(node)),
		}
		if isMember {
			rc.MemberReceiver = base.OptString(receiverText)
			rc.ReceiverType = base.OptString(receiverType)
			rc.ReceiverBound = receiverBound
		}
		x.rawCalls = append(x.rawCalls, rc)
	}
	x.walkCallArgs(node, callerNID, typeTable)
}

func (x *cExtractor) walkCallArgs(node *sitter.Node, callerNID string, typeTable base.TypeTable) {
	argList := node.ChildByFieldName("arguments")
	if argList != nil {
		for _, c := range children(argList) {
			x.walkCalls(c, callerNID, typeTable)
		}
	}
}

// ── Type helpers ──────────────────────────────────────────────────────────────

func (x *cExtractor) declTypeName(node *sitter.Node) string {
	for _, c := range namedChildren(node) {
		switch c.Kind() {
		case "type_identifier":
			return x.text(c)
		case "primitive_type":
			return x.text(c)
		case "struct_specifier", "union_specifier":
			if nameNode := c.ChildByFieldName("name"); nameNode != nil {
				return x.text(nameNode)
			}
		}
	}
	return ""
}

func (x *cExtractor) declParamName(node *sitter.Node) string {
	for _, c := range namedChildren(node) {
		if c.Kind() == "identifier" {
			return x.text(c)
		}
		if c.Kind() == "pointer_declarator" {
			if inner := c.ChildByFieldName("declarator"); inner != nil {
				if inner.Kind() == "identifier" {
					return x.text(inner)
				}
			}
		}
	}
	return ""
}

func (x *cExtractor) fieldDeclName(node *sitter.Node) string {
	for _, c := range namedChildren(node) {
		if c.Kind() == "field_identifier" {
			return x.text(c)
		}
	}
	return ""
}
