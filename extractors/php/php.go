// Package php is PHP language support for the funcscan extraction pipeline.
package php

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/notrobot1/funcscan2/extractors/base"
	sitter "github.com/tree-sitter/go-tree-sitter"
	tsphp "github.com/tree-sitter/tree-sitter-php/bindings/go"
)

// HTTP routing verbs used by Laravel/Slim/Lumen route registrars.
var phpRoutingVerbs = newSet(
	"get", "post", "put", "patch", "delete", "options", "any", "match", "map",
)

// PHP language constructs that look like function calls but cannot be declared
// as user functions — equivalent to graphify's _PHP_LANGUAGE_CONSTRUCTS.
var phpLanguageConstructs = newSet(
	"array", "die", "empty", "eval", "exit", "isset", "list", "unset",
)

// PHP built-in types that must not create cross-file stub nodes.
var phpBuiltins = newSet(
	"string", "int", "float", "bool", "array", "object", "callable",
	"iterable", "void", "null", "never", "mixed", "self", "static", "parent",
	"false", "true",
)

// PHP class types (containers).
var phpClassTypes = newSet(
	"class_declaration",
	"interface_declaration",
	"enum_declaration",
	"trait_declaration",
)

// ── Member-method collision helpers ──────────────────────────────────────────

// phpMemberNID returns the node id for a PHP method, salting when a sibling
// differs only by underscore (mirrors graphify's _php_member_nid). PHP method
// names are case-insensitive, so names are casefolded before grouping.
func phpMemberNID(classNID, name string, memberNode *sitter.Node, source []byte, cache map[[3]uint]map[string][]string) string {
	folded := strings.ToLower(name)
	body := memberNode.Parent()
	if body == nil {
		return base.MakeID(classNID, name)
	}
	bk := [3]uint{uint(body.StartByte()), uint(body.EndByte()), uint(len(classNID))}
	groups, ok := cache[bk]
	if !ok {
		names := map[string][]string{}
		for _, c := range children(body) {
			if c.Kind() != "method_declaration" {
				continue
			}
			nameN := c.ChildByFieldName("name")
			text := ""
			if nameN != nil {
				text = readText(nameN, source)
			}
			if text != "" {
				nid := base.MakeID(classNID, text)
				names[nid] = append(names[nid], strings.ToLower(text))
			}
		}
		groups = map[string][]string{}
		for nid, ns := range names {
			seen := map[string]bool{}
			for _, n := range ns {
				seen[n] = true
			}
			if len(seen) >= 2 {
				groups[nid] = ns
			}
		}
		cache[bk] = groups
	}
	plainNID := base.MakeID(classNID, name)
	return underscoreSaltedNID(plainNID, folded, groups)
}

// underscoreSaltedNID mirrors graphify's _underscore_salted_nid for PHP.
func underscoreSaltedNID(plainNID, name string, groups map[string][]string) string {
	names := groups[plainNID]
	if len(names) < 2 {
		return plainNID
	}
	var public []string
	for _, n := range names {
		if !strings.HasPrefix(n, "_") {
			public = append(public, n)
		}
	}
	if len(public) == 1 && name == public[0] {
		return plainNID
	}
	sum := sha1.Sum([]byte(name))
	salt := hex.EncodeToString(sum[:])[:6]
	return base.MakeID(plainNID, salt)
}

// ── Type ref collection ───────────────────────────────────────────────────────

type typeRef struct{ name, role string }

// collectTypeRefs walks a PHP type expression and appends (name, role) tuples.
// Mirrors graphify's _php_collect_type_refs.
func collectTypeRefs(node *sitter.Node, source []byte, generic bool, out *[]typeRef) {
	if node == nil {
		return
	}
	role := "type"
	if generic {
		role = "generic_arg"
	}
	switch node.Kind() {
	case "primitive_type":
		return
	case "named_type":
		for _, c := range children(node) {
			if c.Kind() == "name" || c.Kind() == "qualified_name" {
				if text := phpNameText(c, source); text != "" {
					*out = append(*out, typeRef{text, role})
				}
				return
			}
		}
	case "name", "qualified_name":
		if text := phpNameText(node, source); text != "" {
			*out = append(*out, typeRef{text, role})
		}
	case "nullable_type", "union_type", "intersection_type", "optional_type":
		for _, c := range children(node) {
			if c.IsNamed() {
				collectTypeRefs(c, source, generic, out)
			}
		}
	default:
		if node.IsNamed() {
			for _, c := range children(node) {
				if c.IsNamed() {
					collectTypeRefs(c, source, generic, out)
				}
			}
		}
	}
}

// phpNameText returns the unqualified name from a PHP name/qualified_name node.
// Mirrors graphify's _php_name_text: `Foo\Bar\Baz` → `Baz`.
func phpNameText(node *sitter.Node, source []byte) string {
	if node == nil {
		return ""
	}
	text := readText(node, source)
	parts := strings.Split(text, "\\")
	name := parts[len(parts)-1]
	if phpBuiltins.has(strings.ToLower(name)) {
		return ""
	}
	return name
}

// phpDeclaredTypeName returns the single class name a PHP type annotation names
// (only simple `Foo` or `?Foo` qualify; unions/intersections return "").
func phpDeclaredTypeName(node *sitter.Node, source []byte) string {
	if node == nil {
		return ""
	}
	n := node
	if n.Kind() == "optional_type" || n.Kind() == "nullable_type" {
		for _, c := range children(n) {
			if c.IsNamed() {
				n = c
				break
			}
		}
	}
	if n.Kind() != "named_type" {
		return ""
	}
	for _, c := range children(n) {
		if c.Kind() == "name" || c.Kind() == "qualified_name" {
			return phpNameText(c, source)
		}
	}
	return ""
}

// phpVariableText strips the `$` from a variable_name node.
func phpVariableText(node *sitter.Node, source []byte) string {
	if node == nil || node.Kind() != "variable_name" {
		return ""
	}
	for _, c := range children(node) {
		if c.Kind() == "name" {
			return readText(c, source)
		}
	}
	return ""
}

// ── Main extractor ────────────────────────────────────────────────────────────

type phpExtractor struct {
	source  []byte
	strPath string
	stem    string
	fileNID string

	nodes    []*base.Node
	edges    []*base.Edge
	seenIDs  map[string]struct{}
	seenEdge map[[3]string]struct{}

	callableNIDs      map[string]struct{}
	callableClassNIDs map[string]struct{}

	// localClasses: class/interface/trait/enum name → node id
	localClasses map[string]string

	// receiverTypes: file-wide variable name → class name, built from:
	// typed properties, constructor-promoted params, typed params, `$x = new Foo()`.
	receiverTypes map[string]string

	// fieldTypes: classNID → (attr name → type name) for $this->prop calls.
	fieldTypes map[string]map[string]string

	// memberGroupsCache: for phpMemberNID salt computation.
	memberGroupsCache map[[3]uint]map[string][]string

	// closureCount per scope for stable anonymous function naming.
	closureCount map[string]int

	rawCalls []*base.RawCall
}

// ExtractPHP extracts classes, interfaces, traits, functions, methods and
// calls from a .php file.
func ExtractPHP(path string) (*base.FileResult, error) {
	path = base.NormalizePath(path)
	source, err := base.ReadSourceBytes(path)
	if err != nil {
		return nil, err
	}

	parser := sitter.NewParser()
	defer parser.Close()
	if err := parser.SetLanguage(sitter.NewLanguage(tsphp.LanguagePHP())); err != nil {
		return nil, fmt.Errorf("load tree-sitter-php: %w", err)
	}
	tree := parser.Parse(source, nil)
	if tree == nil {
		return nil, fmt.Errorf("parse %s: tree-sitter returned no tree", path)
	}
	defer tree.Close()
	root := tree.RootNode()

	// tree-sitter-php wraps everything in `program` → `php` → statements.
	// Find the actual statement list.
	stmtRoot := phpStatementRoot(root)

	stem := base.FileStem(path)
	x := &phpExtractor{
		source:            source,
		strPath:           path,
		stem:              stem,
		seenIDs:           map[string]struct{}{},
		seenEdge:          map[[3]string]struct{}{},
		callableNIDs:      map[string]struct{}{},
		callableClassNIDs: map[string]struct{}{},
		localClasses:      map[string]string{},
		receiverTypes:     map[string]string{},
		fieldTypes:        map[string]map[string]string{},
		memberGroupsCache: map[[3]uint]map[string][]string{},
		closureCount:      map[string]int{},
	}
	x.fileNID = base.MakeID(path)
	x.addFileNode(filepath.Base(path), 1)

	// Build the file-wide receiver type table first.
	x.buildReceiverTypeTable(stmtRoot)

	// Walk top-level statements.
	x.walkStatements(stmtRoot, x.fileNID)

	for _, n := range x.nodes {
		if _, ok := x.callableNIDs[n.ID]; ok {
			n.Callable = true
		}
		if _, ok := x.callableClassNIDs[n.ID]; ok {
			n.Callable = true
			n.CallableClass = true
		}
	}

	// Store field types on the file node for the cross-file resolver.
	if len(x.fieldTypes) > 0 && len(x.nodes) > 0 {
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

// ── Route-name extraction ─────────────────────────────────────────────────────

// phpGetRouteName walks the AST upward from an anonymous_function or
// arrow_function node and returns a route label like "GET /api/v1/users" when
// the closure is a Laravel/Slim route handler, or "" otherwise.
//
// Port of graphify's _php_get_route_name (#3409).
//
// The algorithm:
//  1. The closure must be an argument to a routing-verb call
//     (`Route::get('/path', fn)`, `$router->post('/path', fn)`).
//  2. The string argument that appears BEFORE the closure in the argument list
//     is the route path; it must start with '/'.
//  3. Outer calls (`group`, `prefix`) contribute path prefixes collected in
//     reverse order. Fluent chains on the same call contribute further prefixes.
//  4. The final label is "VERB /outer/inner/leaf".
func phpGetRouteName(closureNode *sitter.Node, src []byte) string {
	type frame struct{ path, verb string }
	var prefixes []string
	verb := ""

	curr := closureNode.Parent()
	for curr != nil {
		switch curr.Kind() {
		case "function_definition", "method_declaration", "class_declaration":
			goto done
		}

		if curr.Kind() == "argument" {
			argList := curr.Parent()
			if argList == nil || argList.Kind() != "arguments" {
				curr = curr.Parent()
				continue
			}
			call := argList.Parent()
			if call == nil {
				curr = curr.Parent()
				continue
			}
			switch call.Kind() {
			case "member_call_expression", "function_call_expression", "scoped_call_expression":
				// Find the method name node.
				nameN := call.ChildByFieldName("name")
				if nameN == nil {
					nameN = call.ChildByFieldName("function")
				}
				rawMethod := ""
				if nameN != nil {
					rawMethod = strings.ToLower(readText(nameN, src))
				}

				// Find the string argument that sits before curr in the argument list.
				pathText := phpFirstStringBefore(argList, curr, src)

				if verb == "" {
					// Innermost call must be a routing verb with an absolute path.
					if pathText != "" && strings.HasPrefix(pathText, "/") && phpRoutingVerbs.has(rawMethod) {
						verb = strings.ToUpper(rawMethod)
						prefixes = append(prefixes, pathText)
					} else {
						return "" // Not a route closure.
					}
				} else {
					// Outer group/prefix call: collect its path prefix.
					if pathText != "" {
						if !strings.HasPrefix(pathText, "/") {
							pathText = "/" + pathText
						}
						prefixes = append(prefixes, pathText)
					}
				}

				// Collect any fluent-chain prefixes: `Route::prefix('/api')->group(…)`.
				phpCollectFluentPrefixes(call, src, &prefixes)

				curr = call.Parent()
				continue

			default:
				curr = curr.Parent()
				continue
			}
		}

		if curr.Kind() == "anonymous_function" || curr.Kind() == "arrow_function" {
			if verb == "" {
				return "" // Nested closure with no verb yet — not a route.
			}
			// Jump across this closure boundary to its containing argument.
			curr = curr.Parent()
			continue
		}

		curr = curr.Parent()
	}

done:
	if verb == "" || len(prefixes) == 0 {
		return ""
	}
	// prefixes are inside-out: reverse and join.
	var parts []string
	for i := len(prefixes) - 1; i >= 0; i-- {
		p := strings.Trim(prefixes[i], "/")
		if p != "" {
			parts = append(parts, p)
		}
	}
	full := "/" + strings.Join(parts, "/")
	return verb + " " + full
}

// phpFirstStringBefore returns the unquoted text of the first string argument
// in argList that appears before the targetArg node.
func phpFirstStringBefore(argList, targetArg *sitter.Node, src []byte) string {
	for _, c := range children(argList) {
		// Stop at the target argument.
		if c.StartByte() >= targetArg.StartByte() && c.EndByte() <= targetArg.EndByte() {
			break
		}
		if c.Kind() == targetArg.Kind() && c.StartByte() == targetArg.StartByte() {
			break
		}
		// Unwrap `argument` wrapper if present.
		strNode := c
		if c.Kind() == "argument" {
			for _, sub := range children(c) {
				if sub.Kind() == "string" || sub.Kind() == "encapsed_string" {
					strNode = sub
					break
				}
			}
		}
		if strNode.Kind() == "string" || strNode.Kind() == "encapsed_string" {
			raw := readText(strNode, src)
			return strings.Trim(raw, `'"`)
		}
	}
	return ""
}

// phpCollectFluentPrefixes collects path prefixes from fluent method calls on
// the object of `call` — e.g. `Route::prefix('/api')->group(…)` contributes
// "/api" via the `prefix` call that is the object of `group`.
func phpCollectFluentPrefixes(call *sitter.Node, src []byte, prefixes *[]string) {
	fluent := call.ChildByFieldName("object")
	for fluent != nil && fluent.Kind() == "member_call_expression" {
		fArgs := fluent.ChildByFieldName("arguments")
		if fArgs != nil {
			for _, c := range children(fArgs) {
				strNode := c
				if c.Kind() == "argument" {
					for _, sub := range children(c) {
						if sub.Kind() == "string" || sub.Kind() == "encapsed_string" {
							strNode = sub
							break
						}
					}
				}
				if strNode.Kind() == "string" || strNode.Kind() == "encapsed_string" {
					p := strings.Trim(readText(strNode, src), `'"`)
					if p != "" {
						if !strings.HasPrefix(p, "/") {
							p = "/" + p
						}
						*prefixes = append(*prefixes, p)
					}
					break
				}
			}
		}
		fluent = fluent.ChildByFieldName("object")
	}
}

// phpStatementRoot descends past the `program` and optional `php` wrapper
// that tree-sitter-php inserts.
func phpStatementRoot(root *sitter.Node) *sitter.Node {
	n := root
	for _, kind := range []string{"program", "php"} {
		for _, c := range children(n) {
			if c.Kind() == kind {
				n = c
				break
			}
		}
	}
	return n
}

// buildReceiverTypeTable collects `name → TypeName` from typed properties,
// constructor-promoted params, typed params, and `$x = new Foo()`.
// Mirrors graphify's _php_receiver_type_table.
func (x *phpExtractor) buildReceiverTypeTable(root *sitter.Node) {
	var walk func(*sitter.Node)
	walk = func(n *sitter.Node) {
		switch n.Kind() {
		case "property_declaration":
			// Find the type annotation and all property_element children.
			var typeName string
			for _, c := range children(n) {
				switch c.Kind() {
				case "named_type", "nullable_type", "optional_type",
					"union_type", "intersection_type", "primitive_type":
					if typeName == "" {
						typeName = phpDeclaredTypeName(c, x.source)
					}
				}
			}
			if typeName != "" {
				for _, c := range children(n) {
					if c.Kind() == "property_element" {
						for _, sub := range children(c) {
							if sub.Kind() == "variable_name" {
								name := phpVariableText(sub, x.source)
								if name != "" && x.receiverTypes[name] == "" {
									x.receiverTypes[name] = typeName
								}
							}
						}
					}
				}
			}
		case "simple_parameter", "property_promotion_parameter":
			// Typed parameter: `Foo $bar` or `private Foo $bar`.
			typeName := ""
			varName := ""
			for _, c := range children(n) {
				switch c.Kind() {
				case "named_type", "nullable_type", "optional_type",
					"union_type", "intersection_type":
					if typeName == "" {
						typeName = phpDeclaredTypeName(c, x.source)
					}
				case "variable_name":
					varName = phpVariableText(c, x.source)
				}
			}
			if typeName != "" && varName != "" && x.receiverTypes[varName] == "" {
				x.receiverTypes[varName] = typeName
			}
		case "assignment_expression":
			// `$x = new Foo(...)`.
			right := n.ChildByFieldName("right")
			if right != nil && right.Kind() == "object_creation_expression" {
				left := n.ChildByFieldName("left")
				varName := phpVariableText(left, x.source)
				typeName := ""
				for _, c := range children(right) {
					if c.Kind() == "name" || c.Kind() == "qualified_name" {
						typeName = phpNameText(c, x.source)
						break
					}
				}
				if varName != "" && typeName != "" && x.receiverTypes[varName] == "" {
					x.receiverTypes[varName] = typeName
				}
			}
		}
		for _, c := range children(n) {
			walk(c)
		}
	}
	walk(root)
}

// ── Node / edge helpers ───────────────────────────────────────────────────────

func (x *phpExtractor) addFileNode(label string, ln int) {
	n := &base.Node{
		ID:             x.fileNID,
		Label:          label,
		FileType:       "code",
		SourceFile:     x.strPath,
		SourceLocation: fmt.Sprintf("L%d", ln),
		Origin:         "ast",
	}
	x.nodes = append(x.nodes, n)
	x.seenIDs[x.fileNID] = struct{}{}
}

func (x *phpExtractor) addNode(nid, label string, ln, arity int, variadic bool, extra map[string]any) {
	if _, ok := x.seenIDs[nid]; ok {
		return
	}
	x.seenIDs[nid] = struct{}{}
	meta := map[string]any{"language": "php"}
	if arity >= 0 {
		meta["arity"] = arity
		if variadic {
			meta["variadic"] = true
			meta["min_arity"] = arity - 1
		} else {
			meta["min_arity"] = arity
		}
	}
	for k, v := range extra {
		meta[k] = v
	}
	x.nodes = append(x.nodes, &base.Node{
		ID:             nid,
		Label:          label,
		FileType:       "code",
		SourceFile:     x.strPath,
		SourceLocation: fmt.Sprintf("L%d", ln),
		Metadata:       meta,
		Origin:         "ast",
	})
}

func (x *phpExtractor) addStub(nid, label string) {
	if _, ok := x.seenIDs[nid]; ok {
		return
	}
	x.seenIDs[nid] = struct{}{}
	x.nodes = append(x.nodes, &base.Node{
		ID:       nid,
		Label:    label,
		FileType: "code",
	})
}

func (x *phpExtractor) addEdge(src, tgt, relation, context string, ln int) {
	key := [3]string{src, tgt, relation}
	if _, ok := x.seenEdge[key]; ok {
		return
	}
	x.seenEdge[key] = struct{}{}
	x.edges = append(x.edges, &base.Edge{
		Source:         src,
		Target:         tgt,
		Relation:       relation,
		Context:        context,
		Confidence:     "EXTRACTED",
		SourceFile:     x.strPath,
		SourceLocation: fmt.Sprintf("L%d", ln),
		Weight:         1.0,
		Origin:         "ast",
	})
}

func (x *phpExtractor) addRefEdge(src, tgt, context string, ln int) {
	key := [3]string{src, tgt, context}
	if _, ok := x.seenEdge[key]; ok {
		return
	}
	x.seenEdge[key] = struct{}{}
	x.edges = append(x.edges, &base.Edge{
		Source:          src,
		Target:          tgt,
		Relation:        "references",
		Context:         context,
		Confidence:      "INFERRED",
		ConfidenceScore: 0.95,
		SourceFile:      x.strPath,
		SourceLocation:  fmt.Sprintf("L%d", ln),
		Weight:          1.0,
	})
}

func (x *phpExtractor) ensureStub(name string) string {
	nid := base.MakeID(name)
	x.addStub(nid, name)
	return nid
}

// ── Statement walker ──────────────────────────────────────────────────────────

func (x *phpExtractor) walkStatements(root *sitter.Node, parentNID string) {
	for _, stmt := range children(root) {
		switch stmt.Kind() {
		case "namespace_use_declaration":
			x.walkNamespaceUse(stmt)
		case "class_declaration", "interface_declaration",
			"enum_declaration", "trait_declaration":
			x.walkClass(stmt, parentNID)
		case "function_definition":
			x.walkFunction(stmt, parentNID)
		case "namespace_definition":
			x.walkNamespace(stmt, parentNID)
		case "expression_statement", "echo_statement":
			// Walk expressions at the top level to find route closures and
			// other callable expressions (matches graphify's full-tree walk).
			x.walkBodyCalls(stmt, parentNID, "", "this")
		}
	}
}

func (x *phpExtractor) walkNamespace(node *sitter.Node, parentNID string) {
	// A namespace_definition may contain a compound_statement body.
	for _, child := range children(node) {
		if child.Kind() == "compound_statement" {
			x.walkStatements(child, parentNID)
		}
	}
}

// ── Import walking ────────────────────────────────────────────────────────────

// walkNamespaceUse handles `use Foo\Bar\Baz [as Alias];`.
// Mirrors graphify's _import_php: the alias (if present) is used as the stub
// label since that's what the rest of the file actually references.
func (x *phpExtractor) walkNamespaceUse(node *sitter.Node) {
	// A namespace_use_declaration contains one or more namespace_use_clause children.
	for _, clause := range children(node) {
		if clause.Kind() != "namespace_use_clause" {
			continue
		}
		sawAs := false
		moduleName := ""
		for _, child := range children(clause) {
			switch child.Kind() {
			case "as":
				sawAs = true
			case "qualified_name", "name", "identifier":
				bare := phpNameText(child, x.source)
				if bare == "" {
					bare = readText(child, x.source)
				}
				if sawAs {
					moduleName = bare
					goto done
				}
				if moduleName == "" {
					moduleName = bare
				}
			}
		}
	done:
		if moduleName != "" {
			stubID := base.MakeID(moduleName)
			x.addStub(stubID, moduleName)
			x.addEdge(x.fileNID, stubID, "imports", "import", line(node))
		}
	}
}

// ── Class walking ─────────────────────────────────────────────────────────────

func (x *phpExtractor) walkClass(node *sitter.Node, parentNID string) {
	nameN := node.ChildByFieldName("name")
	if nameN == nil {
		// Try fallback child of kind "name".
		for _, c := range children(node) {
			if c.Kind() == "name" {
				nameN = c
				break
			}
		}
	}
	if nameN == nil {
		return
	}
	className := readText(nameN, x.source)
	nid := base.MakeID(x.stem, className)

	x.addNode(nid, className, line(nameN), -1, false, nil)
	x.callableClassNIDs[nid] = struct{}{}
	x.localClasses[className] = nid
	x.addEdge(parentNID, nid, "contains", "", line(node))

	// Heritage: extends → inherits, implements → implements, use → mixes_in.
	for _, child := range children(node) {
		switch child.Kind() {
		case "base_clause":
			for _, sub := range children(child) {
				if sub.Kind() == "name" || sub.Kind() == "qualified_name" {
					baseName := phpNameText(sub, x.source)
					if baseName != "" {
						baseID := x.ensureStub(baseName)
						x.addEdge(nid, baseID, "inherits", "type", line(child))
					}
				}
			}
		case "class_interface_clause":
			for _, sub := range children(child) {
				if sub.Kind() == "name" || sub.Kind() == "qualified_name" {
					ifName := phpNameText(sub, x.source)
					if ifName != "" {
						ifID := x.ensureStub(ifName)
						x.addEdge(nid, ifID, "implements", "type", line(child))
					}
				}
			}
		}
	}

	// Body: methods, constants, properties, trait uses.
	body := node.ChildByFieldName("body")
	if body == nil {
		for _, c := range children(node) {
			if c.Kind() == "declaration_list" || c.Kind() == "enum_declaration_list" {
				body = c
				break
			}
		}
	}
	if body != nil {
		x.walkClassBody(body, nid, className)
	}
}

func (x *phpExtractor) walkClassBody(body *sitter.Node, classNID, className string) {
	for _, member := range children(body) {
		switch member.Kind() {
		case "method_declaration":
			x.walkMethod(member, classNID, className)
		case "use_declaration":
			// `use Trait1, Trait2;` inside class body → mixes_in edges.
			for _, sub := range children(member) {
				if sub.Kind() == "name" || sub.Kind() == "qualified_name" {
					traitName := phpNameText(sub, x.source)
					if traitName != "" {
						traitID := x.ensureStub(traitName)
						x.addEdge(classNID, traitID, "mixes_in", "type", line(member))
					}
				}
			}
		case "property_declaration":
			// Emit field-type references.
			x.walkPropertyDecl(member, classNID)
		case "class_declaration", "interface_declaration",
			"enum_declaration", "trait_declaration":
			x.walkClass(member, classNID)
		}
	}
}

func (x *phpExtractor) walkPropertyDecl(node *sitter.Node, classNID string) {
	var typeName string
	ln := line(node)
	for _, c := range children(node) {
		switch c.Kind() {
		case "named_type", "nullable_type", "optional_type",
			"union_type", "intersection_type":
			refs := []typeRef{}
			collectTypeRefs(c, x.source, false, &refs)
			for _, ref := range refs {
				targetNID := x.ensureStub(ref.name)
				x.addRefEdge(classNID, targetNID, "field", ln)
			}
			if typeName == "" {
				typeName = phpDeclaredTypeName(c, x.source)
			}
		}
	}
	// Record field types for member-call resolution.
	if typeName != "" {
		for _, c := range children(node) {
			if c.Kind() == "property_element" {
				for _, sub := range children(c) {
					if sub.Kind() == "variable_name" {
						attrName := phpVariableText(sub, x.source)
						if attrName != "" {
							if x.fieldTypes[classNID] == nil {
								x.fieldTypes[classNID] = map[string]string{}
							}
							if _, ok := x.fieldTypes[classNID][attrName]; !ok {
								x.fieldTypes[classNID][attrName] = typeName
							}
						}
					}
				}
			}
		}
	}
}

// ── Method / function walking ─────────────────────────────────────────────────

func (x *phpExtractor) walkMethod(node *sitter.Node, classNID, className string) {
	nameN := node.ChildByFieldName("name")
	if nameN == nil {
		return
	}
	methodName := readText(nameN, x.source)
	params := x.findFormalParams(node)
	arity, variadic := x.countParams(params)
	ln := line(nameN)

	nid := phpMemberNID(classNID, methodName, node, x.source, x.memberGroupsCache)

	x.addNode(nid, fmt.Sprintf(".%s()", methodName), ln, arity, variadic, nil)
	x.callableNIDs[nid] = struct{}{}
	x.addEdge(classNID, nid, "method", "method", line(node))

	// Constructor property promotion: `private Foo $bar` → field.
	if strings.EqualFold(methodName, "__construct") && params != nil {
		for _, p := range children(params) {
			if p.Kind() == "property_promotion_parameter" {
				typeName := ""
				varName := ""
				for _, c := range children(p) {
					switch c.Kind() {
					case "named_type", "nullable_type", "optional_type":
						if typeName == "" {
							typeName = phpDeclaredTypeName(c, x.source)
						}
					case "variable_name":
						varName = phpVariableText(c, x.source)
					}
				}
				if typeName != "" && varName != "" {
					if x.fieldTypes[classNID] == nil {
						x.fieldTypes[classNID] = map[string]string{}
					}
					if _, ok := x.fieldTypes[classNID][varName]; !ok {
						x.fieldTypes[classNID][varName] = typeName
					}
				}
			}
		}
	}

	// Type annotation refs: parameters.
	if params != nil {
		for _, p := range children(params) {
			if p.Kind() != "simple_parameter" && p.Kind() != "property_promotion_parameter" &&
				p.Kind() != "variadic_parameter" {
				continue
			}
			for _, c := range children(p) {
				switch c.Kind() {
				case "named_type", "nullable_type", "optional_type",
					"union_type", "intersection_type":
					var refs []typeRef
					collectTypeRefs(c, x.source, false, &refs)
					for _, ref := range refs {
						targetNID := x.ensureStub(ref.name)
						if targetNID != nid {
							x.addRefEdge(nid, targetNID, "parameter_type", ln)
						}
					}
				}
			}
		}
	}

	// Return type ref.
	if retN := phpMethodReturnTypeNode(node); retN != nil {
		var refs []typeRef
		collectTypeRefs(retN, x.source, false, &refs)
		for _, ref := range refs {
			targetNID := x.ensureStub(ref.name)
			if targetNID != nid {
				x.addRefEdge(nid, targetNID, "return_type", ln)
			}
		}
	}

	// Extract calls from the body.
	if body := node.ChildByFieldName("body"); body != nil {
		thisParam := x.firstParamName(params)
		if thisParam == "" {
			thisParam = "this"
		}
		x.walkBodyCalls(body, nid, className, thisParam)
	}
}

func (x *phpExtractor) walkFunction(node *sitter.Node, parentNID string) {
	nameN := node.ChildByFieldName("name")
	if nameN == nil {
		return
	}
	funcName := readText(nameN, x.source)
	params := x.findFormalParams(node)
	arity, variadic := x.countParams(params)
	ln := line(nameN)

	nid := base.MakeID(x.stem, funcName)
	x.addNode(nid, fmt.Sprintf("%s()", funcName), ln, arity, variadic, nil)
	x.callableNIDs[nid] = struct{}{}
	x.addEdge(parentNID, nid, "contains", "", line(node))

	// Type annotation refs: parameters + return type.
	if params != nil {
		for _, p := range children(params) {
			if p.Kind() != "simple_parameter" && p.Kind() != "variadic_parameter" {
				continue
			}
			for _, c := range children(p) {
				switch c.Kind() {
				case "named_type", "nullable_type", "optional_type",
					"union_type", "intersection_type":
					var refs []typeRef
					collectTypeRefs(c, x.source, false, &refs)
					for _, ref := range refs {
						targetNID := x.ensureStub(ref.name)
						if targetNID != nid {
							x.addRefEdge(nid, targetNID, "parameter_type", ln)
						}
					}
				}
			}
		}
	}
	if retN := phpMethodReturnTypeNode(node); retN != nil {
		var refs []typeRef
		collectTypeRefs(retN, x.source, false, &refs)
		for _, ref := range refs {
			targetNID := x.ensureStub(ref.name)
			if targetNID != nid {
				x.addRefEdge(nid, targetNID, "return_type", ln)
			}
		}
	}

	if body := node.ChildByFieldName("body"); body != nil {
		x.walkBodyCalls(body, nid, "", "this")
	}
}

// phpMethodReturnTypeNode returns the return type node after formal_parameters.
// Mirrors graphify's _php_method_return_type_node.
func phpMethodReturnTypeNode(node *sitter.Node) *sitter.Node {
	sawParams := false
	for _, c := range children(node) {
		if c.Kind() == "formal_parameters" {
			sawParams = true
			continue
		}
		if !sawParams || !c.IsNamed() {
			continue
		}
		switch c.Kind() {
		case "named_type", "primitive_type", "nullable_type",
			"union_type", "intersection_type", "optional_type":
			return c
		case "compound_statement":
			return nil
		}
	}
	return nil
}

func (x *phpExtractor) findFormalParams(node *sitter.Node) *sitter.Node {
	for _, c := range children(node) {
		if c.Kind() == "formal_parameters" {
			return c
		}
	}
	return nil
}

func (x *phpExtractor) countParams(params *sitter.Node) (int, bool) {
	if params == nil {
		return 0, false
	}
	variadic := false
	count := 0
	for _, c := range children(params) {
		switch c.Kind() {
		case "variadic_parameter":
			variadic = true
		case "simple_parameter", "property_promotion_parameter":
			count++
		}
	}
	return count, variadic
}

func (x *phpExtractor) firstParamName(params *sitter.Node) string {
	if params == nil {
		return ""
	}
	for _, c := range children(params) {
		if c.Kind() == "simple_parameter" || c.Kind() == "property_promotion_parameter" {
			for _, sub := range children(c) {
				if sub.Kind() == "variable_name" {
					return phpVariableText(sub, x.source)
				}
			}
		}
	}
	return ""
}

// ── Call walking ──────────────────────────────────────────────────────────────

func (x *phpExtractor) walkBodyCalls(body *sitter.Node, callerNID, className, thisParam string) {
	var walk func(*sitter.Node, string)
	walk = func(n *sitter.Node, currentCallerNID string) {
		switch n.Kind() {
		case "function_call_expression":
			x.emitFunctionCall(n, currentCallerNID)
		case "member_call_expression":
			x.emitMemberCall(n, currentCallerNID, className, thisParam)
		case "scoped_call_expression":
			x.emitScopedCall(n, currentCallerNID, className)
		case "object_creation_expression":
			x.emitNewCall(n, currentCallerNID)
		case "anonymous_function", "arrow_function":
			// Extract the closure as its own node, then recurse into its body
			// attributed to the closure's NID.
			closureNID := x.extractClosure(n, currentCallerNID, className)
			closureBody := n.ChildByFieldName("body")
			if closureBody == nil {
				// arrow_function: body is the value expression, not a compound_statement.
				for _, c := range children(n) {
					if c.Kind() != "formal_parameters" && c.IsNamed() {
						closureBody = c
						break
					}
				}
			}
			if closureBody != nil {
				walk(closureBody, closureNID)
			}
			return // Don't fall through to children walk — already handled.
		case "function_definition", "class_declaration",
			"interface_declaration", "trait_declaration", "enum_declaration":
			return // Don't recurse into nested named declarations.
		}
		for _, child := range children(n) {
			walk(child, currentCallerNID)
		}
	}
	walk(body, callerNID)
}

// extractClosure mints a node for an anonymous_function or arrow_function,
// using the route name when the closure is a Laravel/Slim route handler, or a
// stable `{closure#N}` ordinal otherwise. Returns the closure's node id.
// Mirrors graphify's PHP anonymous-function handling with _php_get_route_name.
func (x *phpExtractor) extractClosure(node *sitter.Node, parentNID, className string) string {
	ln := line(node)
	params := x.findFormalParams(node)
	arity, variadic := x.countParams(params)

	// Try to derive a route name first.
	routeName := phpGetRouteName(node, x.source)

	var label, nid string
	if routeName != "" {
		// Route handler: label is "GET /path", id encodes the route.
		label = routeName
		nid = base.MakeID(x.stem, routeName)
	} else {
		// Stable ordinal scoped to the enclosing class or file.
		scopeKey := parentNID
		x.closureCount[scopeKey]++
		label = fmt.Sprintf("{closure#%d}", x.closureCount[scopeKey])
		nid = base.MakeID(parentNID, label)
	}

	x.addNode(nid, label, ln, arity, variadic, nil)
	x.callableNIDs[nid] = struct{}{}
	x.addEdge(parentNID, nid, "contains", "", ln)

	// Type annotation refs for parameters.
	if params != nil {
		for _, p := range children(params) {
			if p.Kind() != "simple_parameter" && p.Kind() != "variadic_parameter" {
				continue
			}
			for _, c := range children(p) {
				switch c.Kind() {
				case "named_type", "nullable_type", "optional_type",
					"union_type", "intersection_type":
					var refs []typeRef
					collectTypeRefs(c, x.source, false, &refs)
					for _, ref := range refs {
						targetNID := x.ensureStub(ref.name)
						if targetNID != nid {
							x.addRefEdge(nid, targetNID, "parameter_type", ln)
						}
					}
				}
			}
		}
	}
	// Return type.
	if retN := phpMethodReturnTypeNode(node); retN != nil {
		var refs []typeRef
		collectTypeRefs(retN, x.source, false, &refs)
		for _, ref := range refs {
			targetNID := x.ensureStub(ref.name)
			if targetNID != nid {
				x.addRefEdge(nid, targetNID, "return_type", ln)
			}
		}
	}

	_ = className
	return nid
}

// emitFunctionCall handles `foo($a, $b)`.
func (x *phpExtractor) emitFunctionCall(node *sitter.Node, callerNID string) {
	fn := node.ChildByFieldName("function")
	if fn == nil {
		return
	}
	ln := line(node)
	var callee string
	switch fn.Kind() {
	case "name":
		callee = readText(fn, x.source)
	case "qualified_name":
		callee = phpNameText(fn, x.source)
	default:
		return
	}
	if callee == "" || phpLanguageConstructs.has(strings.ToLower(callee)) {
		return
	}
	// Try local resolution first.
	if targetNID := x.localCallTarget(callee); targetNID != "" {
		x.addEdge(callerNID, targetNID, "calls", "call", ln)
		return
	}
	x.rawCalls = append(x.rawCalls, &base.RawCall{
		CallerNID:      callerNID,
		Callee:         callee,
		IsMemberCall:   false,
		Language:       "php",
		SourceFile:     x.strPath,
		SourceLocation: fmt.Sprintf("L%d", ln),
	})
}

// emitMemberCall handles `$obj->method($a)`.
func (x *phpExtractor) emitMemberCall(node *sitter.Node, callerNID, className, thisParam string) {
	obj := node.ChildByFieldName("object")
	nameN := node.ChildByFieldName("name")
	if obj == nil || nameN == nil {
		return
	}
	methodName := readText(nameN, x.source)
	objText := readText(obj, x.source)
	ln := line(node)

	if methodName == "" {
		return
	}

	// Strip leading `$` from variable names.
	objVar := strings.TrimPrefix(objText, "$")

	// $this->method() — member call on the enclosing class.
	if (objVar == "this" || objVar == thisParam) && className != "" {
		classNID := x.localClasses[className]
		x.rawCalls = append(x.rawCalls, &base.RawCall{
			CallerNID:      callerNID,
			Callee:         methodName,
			IsMemberCall:   true,
			ReceiverType:   base.OptString(className),
			ReceiverBound:  classNID != "",
			Language:       "php",
			SourceFile:     x.strPath,
			SourceLocation: fmt.Sprintf("L%d", ln),
		})
		return
	}

	// $this->field->method() — chained attribute call.
	if obj.Kind() == "member_access_expression" {
		innerObj := obj.ChildByFieldName("object")
		innerAttr := obj.ChildByFieldName("name")
		if innerObj != nil && innerAttr != nil {
			innerObjText := strings.TrimPrefix(readText(innerObj, x.source), "$")
			if (innerObjText == "this" || innerObjText == thisParam) && className != "" {
				fieldName := readText(innerAttr, x.source)
				x.rawCalls = append(x.rawCalls, &base.RawCall{
					CallerNID:      callerNID,
					Callee:         methodName,
					IsMemberCall:   true,
					MemberReceiver: base.OptString(fieldName),
					Language:       "php",
					SourceFile:     x.strPath,
					SourceLocation: fmt.Sprintf("L%d", ln),
				})
				return
			}
		}
	}

	// Typed receiver from the type table.
	if typeName, ok := x.receiverTypes[objVar]; ok {
		x.rawCalls = append(x.rawCalls, &base.RawCall{
			CallerNID:      callerNID,
			Callee:         methodName,
			IsMemberCall:   true,
			ReceiverType:   base.OptString(typeName),
			ReceiverBound:  true,
			Language:       "php",
			SourceFile:     x.strPath,
			SourceLocation: fmt.Sprintf("L%d", ln),
		})
		return
	}

	// General member call.
	x.rawCalls = append(x.rawCalls, &base.RawCall{
		CallerNID:      callerNID,
		Callee:         methodName,
		IsMemberCall:   true,
		MemberReceiver: base.OptString(objVar),
		Language:       "php",
		SourceFile:     x.strPath,
		SourceLocation: fmt.Sprintf("L%d", ln),
	})
}

// emitScopedCall handles `Foo::bar()` and `self::bar()` / `static::bar()`.
func (x *phpExtractor) emitScopedCall(node *sitter.Node, callerNID, className string) {
	scope := node.ChildByFieldName("scope")
	nameN := node.ChildByFieldName("name")
	if scope == nil || nameN == nil {
		return
	}
	methodName := readText(nameN, x.source)
	scopeText := readText(scope, x.source)
	ln := line(node)

	if methodName == "" {
		return
	}

	// self:: / static:: / parent:: → treat as $this-> on the enclosing class.
	lower := strings.ToLower(scopeText)
	if lower == "self" || lower == "static" {
		if className != "" {
			classNID := x.localClasses[className]
			x.rawCalls = append(x.rawCalls, &base.RawCall{
				CallerNID:      callerNID,
				Callee:         methodName,
				IsMemberCall:   true,
				ReceiverType:   base.OptString(className),
				ReceiverBound:  classNID != "",
				Language:       "php",
				SourceFile:     x.strPath,
				SourceLocation: fmt.Sprintf("L%d", ln),
			})
		}
		return
	}
	if lower == "parent" {
		// Emit as a bare cross-file call — resolver will find the parent's method.
		x.rawCalls = append(x.rawCalls, &base.RawCall{
			CallerNID:      callerNID,
			Callee:         methodName,
			IsMemberCall:   false,
			Language:       "php",
			SourceFile:     x.strPath,
			SourceLocation: fmt.Sprintf("L%d", ln),
		})
		return
	}

	// ClassName::method() — explicit static call.
	typeName := phpNameText(scope, x.source)
	if typeName == "" {
		typeName = scopeText
	}
	if classNID, ok := x.localClasses[typeName]; ok {
		x.rawCalls = append(x.rawCalls, &base.RawCall{
			CallerNID:      callerNID,
			Callee:         methodName,
			IsMemberCall:   true,
			ReceiverType:   base.OptString(typeName),
			ReceiverBound:  classNID != "",
			Language:       "php",
			SourceFile:     x.strPath,
			SourceLocation: fmt.Sprintf("L%d", ln),
		})
		return
	}
	x.rawCalls = append(x.rawCalls, &base.RawCall{
		CallerNID:      callerNID,
		Callee:         methodName,
		IsMemberCall:   true,
		ReceiverType:   base.OptString(typeName),
		Language:       "php",
		SourceFile:     x.strPath,
		SourceLocation: fmt.Sprintf("L%d", ln),
	})
}

// emitNewCall handles `new Foo($a)` as a call to Foo's constructor.
func (x *phpExtractor) emitNewCall(node *sitter.Node, callerNID string) {
	ln := line(node)
	for _, c := range children(node) {
		if c.Kind() == "name" || c.Kind() == "qualified_name" {
			className := phpNameText(c, x.source)
			if className == "" || phpBuiltins.has(strings.ToLower(className)) {
				return
			}
			if targetNID := x.localCallTarget(className); targetNID != "" {
				x.addEdge(callerNID, targetNID, "calls", "call", ln)
				return
			}
			x.rawCalls = append(x.rawCalls, &base.RawCall{
				CallerNID:      callerNID,
				Callee:         className,
				IsMemberCall:   false,
				Language:       "php",
				SourceFile:     x.strPath,
				SourceLocation: fmt.Sprintf("L%d", ln),
			})
			return
		}
	}
}

func (x *phpExtractor) localCallTarget(callee string) string {
	if nid, ok := x.localClasses[callee]; ok {
		return nid
	}
	nid := base.MakeID(x.stem, callee)
	if _, ok := x.seenIDs[nid]; ok {
		return nid
	}
	return ""
}
