// Package python is Python language support for the funcscan extraction
// pipeline: per-file extractor and cross-file resolution passes.
package python

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/notrobot1/funcscan2/extractors/base"
	sitter "github.com/tree-sitter/go-tree-sitter"
	tspy "github.com/tree-sitter/tree-sitter-python/bindings/go"
)

// ── Constants mirroring graphify engine.py ────────────────────────────────────

// Typing containers whose type-arguments still count as generic_arg refs but
// whose own names are not cross-file symbols.
var pyTypeContainers = newSet(
	"list", "dict", "set", "tuple", "frozenset", "type",
	"List", "Dict", "Set", "Tuple", "FrozenSet", "Type",
	"Optional", "Union", "Sequence", "Iterable", "Mapping", "MutableMapping",
	"Iterator", "Callable", "Awaitable", "AsyncIterable", "AsyncIterator", "Coroutine",
	"Generator", "AsyncGenerator", "ContextManager", "AsyncContextManager",
	"Annotated", "ClassVar", "Final", "Literal", "Concatenate", "ParamSpec", "TypeVar",
	"None", "Ellipsis", "Self",
)

// Scalar builtins and test-mock names that appear in annotations but have no
// corpus definition worth linking.
var pyAnnotationNoise = newSet(
	"str", "int", "float", "bool", "bytes", "bytearray", "complex", "object",
	"True", "False",
	"MagicMock", "Mock", "AsyncMock", "NonCallableMock",
	"NonCallableMagicMock", "PropertyMock", "patch", "sentinel",
)

// Standard-library decorators that are ambient vocabulary, not corpus symbols.
var pyDecoratorNoise = newSet(
	"property", "staticmethod", "classmethod", "abstractmethod",
	"abstractproperty", "cached_property", "wraps", "lru_cache", "cache",
	"singledispatch", "singledispatchmethod", "total_ordering",
	"contextmanager", "asynccontextmanager", "overload", "override",
	"final", "no_type_check", "runtime_checkable", "dataclass",
)

// @property / @cached_property / @x.getter — reading the attribute calls it.
var pyPropertyDecorators = newSet("property", "cached_property", "functools.cached_property")

// pytest fixture decorator names.
var pyFixtureDecorators = newSet("pytest.fixture", "fixture", "pytest_asyncio.fixture")

// Iterator/generator wrappers whose first type parameter names the yielded type.
var pyIteratorWrappers = newSet(
	"Iterator", "Iterable", "Generator",
	"AsyncIterator", "AsyncIterable", "AsyncGenerator",
)

// NewType callees: each creates a distinct named type.
var pyNewTypeCallees = newSet("NewType", "typing.NewType", "typing_extensions.NewType")

// Python built-in callables — not corpus symbols.
var pyBuiltins = newSet(
	"abs", "aiter", "all", "anext", "any", "ascii", "bin", "bool", "breakpoint",
	"bytearray", "bytes", "callable", "chr", "classmethod", "compile", "complex",
	"delattr", "dict", "dir", "divmod", "enumerate", "eval", "exec",
	"filter", "float", "format", "frozenset", "getattr", "globals",
	"hasattr", "hash", "help", "hex", "id", "input", "int", "isinstance",
	"issubclass", "iter", "len", "list", "locals", "map", "max", "memoryview",
	"min", "next", "object", "oct", "open", "ord", "pow", "print", "property",
	"range", "repr", "reversed", "round", "set", "setattr", "slice", "sorted",
	"staticmethod", "str", "sum", "super", "tuple", "type", "vars", "zip",
	"Exception", "ValueError", "TypeError", "RuntimeError", "NotImplementedError",
	"KeyError", "IndexError", "AttributeError", "ImportError", "OSError",
	"IOError", "StopIteration", "GeneratorExit", "SystemExit", "KeyboardInterrupt",
)

const pytestFixtureUntyped = "?"

// ── Underscore collision ──────────────────────────────────────────────────────

// preScanUnderscoreCollisions returns groups of declaration names that collapse
// to the same node id via base.MakeID (which strips leading/trailing underscores
// and casefolds). Only module-level functions, classes, and their direct methods
// are covered — the cases the main id-minting code distinguishes.
func preScanUnderscoreCollisions(root *sitter.Node, source []byte, stem string) map[string][]string {
	groups := map[string][]string{}
	record := func(plainNID, name string) {
		groups[plainNID] = append(groups[plainNID], name)
	}

	type classEntry struct{ name string; body *sitter.Node }
	var classes []classEntry

	undecorated := func(n *sitter.Node) *sitter.Node {
		if n.Kind() == "decorated_definition" {
			if def := n.ChildByFieldName("definition"); def != nil {
				return def
			}
		}
		return n
	}

	for _, child := range children(root) {
		child = undecorated(child)
		switch child.Kind() {
		case "function_definition":
			if nameN := child.ChildByFieldName("name"); nameN != nil {
				name := readText(nameN, source)
				if name != "" {
					record(base.MakeID(stem, name), name)
				}
			}
		case "class_definition":
			nameN := child.ChildByFieldName("name")
			body := child.ChildByFieldName("body")
			if nameN == nil || body == nil {
				continue
			}
			className := readText(nameN, source)
			if className == "" {
				continue
			}
			record(base.MakeID(stem, className), className)
			classes = append(classes, classEntry{className, body})
		case "expression_statement":
			// type alias: `type X = ...` / `X: TypeAlias = ...`
			if name := pythonAliasNameFromStmt(child, source); name != "" {
				record(base.MakeID(stem, name), name)
			}
		case "type_alias_statement":
			if name := pythonAliasNameFromStmt(child, source); name != "" {
				record(base.MakeID(stem, name), name)
			}
		}
	}

	// Keep only real collisions (≥2 names for one id).
	moduleGroups := map[string][]string{}
	for nid, names := range groups {
		if len(names) >= 2 {
			moduleGroups[nid] = names
		}
	}

	// Method collisions within each class.
	for _, ce := range classes {
		classNID := underscoreSaltedNID(base.MakeID(stem, ce.name), ce.name, moduleGroups)
		for _, member := range children(ce.body) {
			member = undecorated(member)
			if member.Kind() != "function_definition" {
				continue
			}
			if nameN := member.ChildByFieldName("name"); nameN != nil {
				name := readText(nameN, source)
				if name != "" {
					record(base.MakeID(classNID, name), name)
				}
			}
		}
	}

	result := map[string][]string{}
	for nid, names := range groups {
		if len(names) >= 2 {
			result[nid] = names
		}
	}
	return result
}

// underscoreSaltedNID resolves the actual node id for a declaration that might
// collide with a sibling whose name normalises to the same id. The unique public
// name (no leading underscore) keeps the plain id; every other colliding name
// gets a 6-hex SHA1 salt.
func underscoreSaltedNID(plainNID, name string, groups map[string][]string) string {
	names := groups[plainNID]
	if len(names) < 2 {
		return plainNID
	}
	// Count public names (no leading underscore).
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

// pythonAliasNameFromStmt returns the type-alias name declared by a statement,
// or "" if it is not a type alias.
func pythonAliasNameFromStmt(stmt *sitter.Node, source []byte) string {
	switch stmt.Kind() {
	case "type_alias_statement":
		left := stmt.ChildByFieldName("left")
		if left == nil {
			return ""
		}
		name := strings.SplitN(readText(left, source), "[", 2)[0]
		name = strings.TrimSpace(name)
		if isIdentifier(name) {
			return name
		}
	case "expression_statement":
		for _, child := range namedChildren(stmt) {
			if child.Kind() == "assignment" {
				left := child.ChildByFieldName("left")
				ann := child.ChildByFieldName("type")
				right := child.ChildByFieldName("right")
				if left == nil || left.Kind() != "identifier" {
					continue
				}
				name := readText(left, source)
				if ann == nil {
					// NewType("X", int) always mints a new type.
					if right != nil && right.Kind() == "call" {
						if fn := right.ChildByFieldName("function"); fn != nil {
							if pyNewTypeCallees.has(readText(fn, source)) {
								return name
							}
						}
					}
					return ""
				}
				// TypeAlias annotation.
				annText := strings.TrimSpace(readText(ann, source))
				if annText == "TypeAlias" || strings.HasSuffix(annText, ".TypeAlias") {
					// Same-name re-export returns "".
					if right != nil {
						target := strings.SplitN(readText(right, source), "[", 2)[0]
						target = strings.TrimSpace(target)
						if strings.HasSuffix(target, "."+name) || target == name {
							return ""
						}
					}
					return name
				}
			}
		}
	}
	return ""
}

func isIdentifier(s string) bool {
	if s == "" {
		return false
	}
	for i, c := range s {
		if i == 0 {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_') {
				return false
			}
		} else {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
				return false
			}
		}
	}
	return true
}

// ── Type annotation extraction ────────────────────────────────────────────────

type typeRef struct{ name, role string }

// collectTypeRefs walks a Python type annotation node and appends (name, role)
// tuples to out. role is "type" or "generic_arg". Mirrors graphify's
// _python_collect_type_refs.
func collectTypeRefs(node *sitter.Node, source []byte, generic bool, out *[]typeRef) {
	if node == nil {
		return
	}
	role := "type"
	if generic {
		role = "generic_arg"
	}
	switch node.Kind() {
	case "type":
		for _, c := range children(node) {
			if c.IsNamed() {
				collectTypeRefs(c, source, generic, out)
			}
		}
	case "identifier":
		name := readText(node, source)
		if name != "" && !pyTypeContainers.has(name) && !pyAnnotationNoise.has(name) {
			*out = append(*out, typeRef{name, role})
		}
	case "attribute":
		// `mod.ClassName` → take the tail.
		full := readText(node, source)
		idx := strings.LastIndex(full, ".")
		tail := full
		if idx >= 0 {
			tail = full[idx+1:]
		}
		if tail != "" && !pyTypeContainers.has(tail) && !pyAnnotationNoise.has(tail) {
			*out = append(*out, typeRef{tail, role})
		}
	case "generic_type":
		for _, c := range children(node) {
			switch c.Kind() {
			case "identifier":
				container := readText(c, source)
				if container != "" && !pyTypeContainers.has(container) && !pyAnnotationNoise.has(container) {
					*out = append(*out, typeRef{container, role})
				}
			case "type_parameter":
				for _, sub := range children(c) {
					if sub.IsNamed() {
						collectTypeRefs(sub, source, true, out)
					}
				}
			}
		}
	case "subscript":
		value := node.ChildByFieldName("value")
		collectTypeRefs(value, source, generic, out)
		valStart, valEnd := uint(0), uint(0)
		if value != nil {
			valStart, valEnd = value.StartByte(), value.EndByte()
		}
		for _, c := range children(node) {
			if c.StartByte() == valStart && c.EndByte() == valEnd {
				continue // skip the value node already walked
			}
			if c.IsNamed() {
				collectTypeRefs(c, source, true, out)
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

// collectParamRefs extracts type refs from typed parameters. Mirrors
// graphify's _python_collect_param_refs.
func collectParamRefs(params *sitter.Node, source []byte) []typeRef {
	if params == nil {
		return nil
	}
	var out []typeRef
	for _, child := range children(params) {
		switch child.Kind() {
		case "typed_parameter", "typed_default_parameter":
			typeN := child.ChildByFieldName("type")
			collectTypeRefs(typeN, source, false, &out)
		}
	}
	return out
}

// annotationClassName returns a simple class name from a type annotation node
// for fixture type inference. Mirrors graphify's _python_annotation_class.
func annotationClassName(typeNode *sitter.Node, source []byte) string {
	node := typeNode
	for node != nil && node.Kind() == "type" {
		kids := namedChildren(node)
		if len(kids) == 0 {
			return ""
		}
		node = kids[0]
	}
	if node == nil {
		return ""
	}
	if node.Kind() == "generic_type" {
		var head *sitter.Node
		var params *sitter.Node
		for _, c := range namedChildren(node) {
			switch c.Kind() {
			case "identifier", "attribute":
				if head == nil {
					head = c
				}
			case "type_parameter":
				params = c
			}
		}
		if head == nil || params == nil {
			return ""
		}
		name := readText(head, source)
		idx := strings.LastIndex(name, ".")
		if idx >= 0 {
			name = name[idx+1:]
		}
		if !pyIteratorWrappers.has(name) {
			return ""
		}
		kids := namedChildren(params)
		if len(kids) == 0 {
			return ""
		}
		return annotationClassName(kids[0], source)
	}
	if node.Kind() != "identifier" && node.Kind() != "attribute" {
		return ""
	}
	name := readText(node, source)
	idx := strings.LastIndex(name, ".")
	if idx >= 0 {
		name = name[idx+1:]
	}
	if len(name) > 0 && name[0] >= 'A' && name[0] <= 'Z' {
		return name
	}
	return ""
}

// ── Decorator helpers ─────────────────────────────────────────────────────────

// decoratorTexts returns the text of each @decorator on a decorated_definition
// node that wraps funcNode.
func decoratorTexts(funcNode *sitter.Node, source []byte) []string {
	parent := funcNode.Parent()
	if parent == nil || parent.Kind() != "decorated_definition" {
		return nil
	}
	var texts []string
	for _, c := range children(parent) {
		if c.Kind() != "decorator" {
			continue
		}
		kids := namedChildren(c)
		if len(kids) == 0 {
			continue
		}
		expr := kids[0]
		if expr.Kind() == "call" {
			if fn := expr.ChildByFieldName("function"); fn != nil {
				expr = fn
			}
		}
		texts = append(texts, readText(expr, source))
	}
	return texts
}

// isProperty reports whether funcNode is a @property / @cached_property /
// @x.getter decorated function.
func isProperty(funcNode *sitter.Node, source []byte) bool {
	for _, text := range decoratorTexts(funcNode, source) {
		if pyPropertyDecorators.has(text) || strings.HasSuffix(text, ".getter") {
			return true
		}
	}
	return false
}

// isPytestFixture reports whether funcNode has a pytest.fixture decorator.
func isPytestFixture(funcNode *sitter.Node, source []byte) bool {
	for _, text := range decoratorTexts(funcNode, source) {
		if pyFixtureDecorators.has(text) {
			return true
		}
	}
	return false
}

// pytestFixtureType infers the returned type of a pytest fixture function.
// Mirrors graphify's _python_fixture_type.
func pytestFixtureType(funcNode *sitter.Node, source []byte, localTypes map[string]string) string {
	if retN := funcNode.ChildByFieldName("return_type"); retN != nil {
		if name := annotationClassName(retN, source); name != "" {
			return name
		}
		return pytestFixtureUntyped
	}
	found := map[string]bool{}
	body := funcNode.ChildByFieldName("body")
	if body == nil {
		return pytestFixtureUntyped
	}
	var stack []*sitter.Node
	for _, c := range children(body) {
		stack = append(stack, c)
	}
	for len(stack) > 0 {
		node := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		switch node.Kind() {
		case "function_definition", "class_definition", "lambda":
			continue
		case "return_statement", "yield":
			value := func() *sitter.Node {
				kids := namedChildren(node)
				if len(kids) > 0 {
					return kids[0]
				}
				return nil
			}()
			if value == nil {
				found[""] = true
				continue
			}
			if value.Kind() == "call" {
				fn := value.ChildByFieldName("function")
				name := ""
				if fn != nil && (fn.Kind() == "identifier" || fn.Kind() == "attribute") {
					name = readText(fn, source)
					idx := strings.LastIndex(name, ".")
					if idx >= 0 {
						name = name[idx+1:]
					}
				}
				if len(name) > 0 && name[0] >= 'A' && name[0] <= 'Z' {
					found[name] = true
				} else {
					found[""] = true
				}
			} else if value.Kind() == "identifier" {
				varName := readText(value, source)
				if t, ok := localTypes[varName]; ok {
					found[t] = true
				} else {
					found[""] = true
				}
			} else {
				found[""] = true
			}
		default:
			for _, c := range children(node) {
				stack = append(stack, c)
			}
		}
	}
	if len(found) == 1 {
		for k := range found {
			if k != "" {
				return k
			}
		}
	}
	return pytestFixtureUntyped
}

// ── Base class helpers ────────────────────────────────────────────────────────

// pythonBaseNameNode returns the identifier node for a simple/parameterized base
// class argument (`Base`, `Base[T]`), or nil for qualified/call bases.
// Mirrors graphify's _python_base_name_node.
func pythonBaseNameNode(arg *sitter.Node) *sitter.Node {
	if arg.Kind() == "subscript" {
		arg = arg.ChildByFieldName("value")
	}
	if arg != nil && arg.Kind() == "identifier" {
		return arg
	}
	return nil
}

// ── Main extractor ────────────────────────────────────────────────────────────

// pyExtractor holds the state of one file's extraction.
type pyExtractor struct {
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

	// localClasses: class name → node id (declared in this file).
	localClasses map[string]string

	// fieldTypes stores per-class instance variable types from __init__:
	// classNID → (attr name → type name). Carried on the file node's GoFields.
	fieldTypes map[string]map[string]string

	// moduleInstances: module-level `x = ClassName()` bindings: name → class name.
	moduleInstances map[string]string

	// importAliases: local name → fully-qualified module or symbol path.
	importAliases map[string]string

	// underscoreGroups: for ID collision handling.
	underscoreGroups map[string][]string

	rawCalls []*base.RawCall
}

// ExtractPython extracts classes, functions, methods, imports, and calls from
// a .py or .pyi file.
func ExtractPython(path string) (*base.FileResult, error) {
	path = base.NormalizePath(path)
	source, err := base.ReadSourceBytes(path)
	if err != nil {
		return nil, err
	}

	parser := sitter.NewParser()
	defer parser.Close()
	if err := parser.SetLanguage(sitter.NewLanguage(tspy.Language())); err != nil {
		return nil, fmt.Errorf("load tree-sitter-python: %w", err)
	}
	tree := parser.Parse(source, nil)
	if tree == nil {
		return nil, fmt.Errorf("parse %s: tree-sitter returned no tree", path)
	}
	defer tree.Close()
	root := tree.RootNode()

	stem := base.FileStem(path)
	x := &pyExtractor{
		source:            source,
		strPath:           path,
		stem:              stem,
		seenIDs:           map[string]struct{}{},
		seenEdge:          map[[3]string]struct{}{},
		callableNIDs:      map[string]struct{}{},
		callableClassNIDs: map[string]struct{}{},
		localClasses:      map[string]string{},
		fieldTypes:        map[string]map[string]string{},
		moduleInstances:   map[string]string{},
		importAliases:     map[string]string{},
	}
	x.fileNID = base.MakeID(path)
	x.underscoreGroups = preScanUnderscoreCollisions(root, source, stem)

	x.addFileNode(filepath.Base(path), 1)
	x.collectModuleInstances(root)

	for _, child := range children(root) {
		switch child.Kind() {
		case "import_statement":
			x.walkImport(child)
		case "import_from_statement":
			x.walkImportFrom(child)
		case "decorated_definition":
			x.walkDecoratedTop(child)
		case "class_definition":
			x.walkClass(child, x.fileNID)
		case "function_definition":
			x.walkFunction(child, x.fileNID, "", "")
		}
	}

	for _, n := range x.nodes {
		if _, ok := x.callableNIDs[n.ID]; ok {
			n.Callable = true
		}
		if _, ok := x.callableClassNIDs[n.ID]; ok {
			n.Callable = true
			n.CallableClass = true
		}
	}

	if len(x.fieldTypes) > 0 && len(x.nodes) > 0 {
		x.nodes[0].GoFields = x.fieldTypes
	}
	// Store module instances on the file node metadata for the resolver.
	if len(x.moduleInstances) > 0 && len(x.nodes) > 0 {
		if x.nodes[0].Metadata == nil {
			x.nodes[0].Metadata = map[string]any{}
		}
		x.nodes[0].Metadata["py_module_instances"] = x.moduleInstances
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

// collectModuleInstances scans module-level `x = ClassName()` patterns.
// Simplified port of graphify's _python_module_instance_types.
func (x *pyExtractor) collectModuleInstances(root *sitter.Node) {
	// First pass: collect declared class names and import-bound names.
	declaredClasses := map[string]bool{}
	importedClasses := map[string]string{} // local name → original class name
	for _, stmt := range children(root) {
		switch stmt.Kind() {
		case "class_definition":
			if nameN := stmt.ChildByFieldName("name"); nameN != nil {
				declaredClasses[readText(nameN, x.source)] = true
			}
		case "import_from_statement":
			for _, child := range namedChildren(stmt) {
				switch child.Kind() {
				case "identifier":
					name := readText(child, x.source)
					if len(name) > 0 && name[0] >= 'A' && name[0] <= 'Z' {
						importedClasses[name] = name
					}
				case "aliased_import":
					origN := child.ChildByFieldName("name")
					aliasN := child.ChildByFieldName("alias")
					if origN != nil && aliasN != nil {
						orig := readText(origN, x.source)
						alias := readText(aliasN, x.source)
						if len(orig) > 0 && orig[0] >= 'A' && orig[0] <= 'Z' {
							importedClasses[alias] = orig
						}
					}
				}
			}
		}
	}

	// Second pass: find `var = ClassName()` at module level.
	for _, stmt := range children(root) {
		if stmt.Kind() != "expression_statement" {
			continue
		}
		for _, child := range namedChildren(stmt) {
			if child.Kind() != "assignment" {
				continue
			}
			left := child.ChildByFieldName("left")
			right := child.ChildByFieldName("right")
			if left == nil || left.Kind() != "identifier" || right == nil || right.Kind() != "call" {
				continue
			}
			fn := right.ChildByFieldName("function")
			if fn == nil || fn.Kind() != "identifier" {
				continue
			}
			varName := readText(left, x.source)
			constructor := readText(fn, x.source)
			className := constructor
			if orig, ok := importedClasses[constructor]; ok {
				className = orig
			} else if !declaredClasses[constructor] {
				continue
			}
			x.moduleInstances[varName] = className
		}
	}
}

// ── Node / edge helpers ───────────────────────────────────────────────────────

func (x *pyExtractor) text(n *sitter.Node) string { return readText(n, x.source) }

func (x *pyExtractor) addFileNode(label string, ln int) {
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

func (x *pyExtractor) addNode(nid, label string, ln int, metadata map[string]any) {
	if _, ok := x.seenIDs[nid]; ok {
		return
	}
	x.seenIDs[nid] = struct{}{}
	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata["language"] = "python"
	n := &base.Node{
		ID:             nid,
		Label:          label,
		FileType:       "code",
		SourceFile:     x.strPath,
		SourceLocation: fmt.Sprintf("L%d", ln),
		Metadata:       metadata,
		Origin:         "ast",
	}
	x.nodes = append(x.nodes, n)
}

func (x *pyExtractor) addCallableNode(nid, label string, ln, arity int, variadic bool, extra map[string]any) {
	meta := map[string]any{
		"arity":    arity,
		"variadic": variadic,
	}
	if variadic {
		meta["min_arity"] = arity - 1
	} else {
		meta["min_arity"] = arity
	}
	for k, v := range extra {
		meta[k] = v
	}
	x.addNode(nid, label, ln, meta)
}

func (x *pyExtractor) addStub(nid, label string) {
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

func (x *pyExtractor) addEdge(src, tgt, relation, context string, ln int) {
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

func (x *pyExtractor) addRefEdge(src, tgt, context string, ln int) {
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

// ensureStub returns the node id for a cross-file type name, creating a
// sourceless stub if needed. Mirrors graphify's ensure_named_node.
func (x *pyExtractor) ensureStub(name string, ln int) string {
	nid := base.MakeID(name)
	x.addStub(nid, name)
	return nid
}

// ── Import walking ────────────────────────────────────────────────────────────

func (x *pyExtractor) walkImport(node *sitter.Node) {
	for _, child := range namedChildren(node) {
		switch child.Kind() {
		case "dotted_name":
			modPath := x.text(child)
			x.recordModuleImport(modPath, "", line(node))
		case "aliased_import":
			nameN := child.ChildByFieldName("name")
			aliasN := child.ChildByFieldName("alias")
			if nameN == nil {
				continue
			}
			modPath := x.text(nameN)
			alias := ""
			if aliasN != nil {
				alias = x.text(aliasN)
			}
			x.recordModuleImport(modPath, alias, line(node))
		}
	}
}

func (x *pyExtractor) recordModuleImport(modPath, alias string, ln int) {
	parts := strings.Split(modPath, ".")
	lastName := parts[len(parts)-1]
	stubLabel := lastName + ".py"
	stubID := base.MakeID(modPath + ".py")
	x.addStub(stubID, stubLabel)
	x.addEdge(x.fileNID, stubID, "imports_from", "import", ln)
	local := alias
	if local == "" && len(parts) > 0 {
		local = parts[0]
	}
	if local != "" {
		x.importAliases[local] = modPath
	}
}

func (x *pyExtractor) walkImportFrom(node *sitter.Node) {
	modNode := node.ChildByFieldName("module_name")
	modPath := ""
	if modNode != nil {
		modPath = x.text(modNode)
	}
	modPath = strings.TrimLeft(modPath, ".")
	ln := line(node)

	for _, child := range children(node) {
		if child.Kind() == "wildcard_import" {
			if modPath != "" {
				x.recordModuleImport(modPath, "", ln)
			}
			return
		}
	}

	for _, child := range namedChildren(node) {
		switch child.Kind() {
		case "import_list":
			x.walkImportList(child, modPath, ln)
			return
		case "dotted_name", "identifier":
			name := x.text(child)
			if name != "" {
				x.emitSymbolImport(modPath, name, name, ln)
			}
		case "aliased_import":
			x.walkAliasedImport(child, modPath, ln)
		}
	}
}

func (x *pyExtractor) walkImportList(node *sitter.Node, modPath string, ln int) {
	for _, child := range namedChildren(node) {
		switch child.Kind() {
		case "dotted_name", "identifier":
			name := x.text(child)
			if name != "" {
				x.emitSymbolImport(modPath, name, name, ln)
			}
		case "aliased_import":
			x.walkAliasedImport(child, modPath, ln)
		}
	}
}

func (x *pyExtractor) walkAliasedImport(node *sitter.Node, modPath string, ln int) {
	origN := node.ChildByFieldName("name")
	aliasN := node.ChildByFieldName("alias")
	if origN == nil {
		return
	}
	orig := x.text(origN)
	localName := orig
	if aliasN != nil {
		localName = x.text(aliasN)
	}
	x.emitSymbolImport(modPath, orig, localName, ln)
}

func (x *pyExtractor) emitSymbolImport(modPath, name, localName string, ln int) {
	qualName := name
	if modPath != "" {
		qualName = modPath + "." + name
	}
	stubID := base.MakeID(qualName)
	x.addStub(stubID, name)
	x.addEdge(x.fileNID, stubID, "imports", "import", ln)
	if modPath != "" {
		x.recordModuleImport(modPath, "", ln)
	}
	if localName != "" && localName != name {
		x.importAliases[localName] = qualName
	}
}

// ── Class walking ─────────────────────────────────────────────────────────────

func (x *pyExtractor) walkDecoratedTop(node *sitter.Node) {
	for _, child := range namedChildren(node) {
		switch child.Kind() {
		case "class_definition":
			x.walkClass(child, x.fileNID)
		case "function_definition":
			x.walkFunction(child, x.fileNID, "", "")
		}
	}
}

func (x *pyExtractor) walkClass(node *sitter.Node, parentNID string) {
	nameN := node.ChildByFieldName("name")
	if nameN == nil {
		return
	}
	className := x.text(nameN)
	plainNID := base.MakeID(x.stem, className)
	nid := underscoreSaltedNID(plainNID, className, x.underscoreGroups)

	// Check for opaque (non-simple) base classes.
	var metadata map[string]any
	if args := node.ChildByFieldName("superclasses"); args != nil {
		hasOpaque := false
		for _, arg := range namedChildren(args) {
			if arg.Kind() == "keyword_argument" || arg.Kind() == "comment" {
				continue
			}
			if pythonBaseNameNode(arg) == nil {
				hasOpaque = true
				break
			}
		}
		if hasOpaque {
			metadata = map[string]any{"python_opaque_bases": true}
		}
	}

	x.addNode(nid, className, line(nameN), metadata)
	x.callableClassNIDs[nid] = struct{}{}
	x.localClasses[className] = nid
	x.addEdge(parentNID, nid, "contains", "", line(node))

	// Inheritance edges.
	if args := node.ChildByFieldName("superclasses"); args != nil {
		for _, arg := range namedChildren(args) {
			if arg.Kind() == "keyword_argument" {
				continue
			}
			baseN := pythonBaseNameNode(arg)
			if baseN == nil {
				continue
			}
			base := x.text(baseN)
			if base == "" || base == "object" {
				continue
			}
			baseID := x.ensureStub(base, line(arg))
			x.addEdge(nid, baseID, "inherits", "type", line(arg))
		}
	}

	if body := node.ChildByFieldName("body"); body != nil {
		x.walkClassBody(body, nid, className)
	}
}

func (x *pyExtractor) walkClassBody(body *sitter.Node, classNID, className string) {
	for _, child := range namedChildren(body) {
		switch child.Kind() {
		case "function_definition":
			x.walkMethod(child, classNID, className)
		case "decorated_definition":
			x.walkDecoratedMethod(child, classNID, className)
		case "class_definition":
			x.walkClass(child, classNID)
		}
	}
}

func (x *pyExtractor) walkDecoratedMethod(node *sitter.Node, classNID, className string) {
	for _, child := range namedChildren(node) {
		if child.Kind() == "function_definition" {
			x.walkMethod(child, classNID, className)
		}
	}
}

func (x *pyExtractor) walkMethod(node *sitter.Node, classNID, className string) {
	nameN := node.ChildByFieldName("name")
	if nameN == nil {
		return
	}
	methodName := x.text(nameN)
	params := node.ChildByFieldName("parameters")
	arity, variadic := x.countParams(params, true)
	ln := line(nameN)

	plainNID := base.MakeID(classNID, methodName)
	nid := underscoreSaltedNID(plainNID, methodName, x.underscoreGroups)

	isProp := isProperty(node, x.source)
	isFixture := isPytestFixture(node, x.source)

	extra := map[string]any{}
	if isProp {
		extra["_py_property"] = true
	}
	if isFixture {
		localTypes := x.buildLocalTypes(node)
		ft := pytestFixtureType(node, x.source, localTypes)
		extra["_py_fixture"] = ft
	}

	// Emit decorator edges (non-noise decorators only).
	for _, decText := range decoratorTexts(node, x.source) {
		if !pyDecoratorNoise.has(decText) &&
			!strings.HasSuffix(decText, ".setter") &&
			!strings.HasSuffix(decText, ".getter") &&
			!strings.HasSuffix(decText, ".deleter") {
			decID := x.ensureStub(decText, ln)
			x.addRefEdge(nid, decID, "decorator", ln)
		}
	}

	label := fmt.Sprintf(".%s()", methodName)
	x.addCallableNode(nid, label, ln, arity, variadic, extra)
	x.callableNIDs[nid] = struct{}{}
	x.addEdge(classNID, nid, "method", "method", line(node))

	// Type annotation refs: parameters.
	for _, ref := range collectParamRefs(params, x.source) {
		ctx := "parameter_type"
		if ref.role == "generic_arg" {
			ctx = "generic_arg"
		}
		targetNID := x.ensureStub(ref.name, ln)
		if targetNID != nid {
			x.addRefEdge(nid, targetNID, ctx, ln)
		}
	}
	// Return type ref.
	if retN := node.ChildByFieldName("return_type"); retN != nil {
		var refs []typeRef
		collectTypeRefs(retN, x.source, false, &refs)
		for _, ref := range refs {
			ctx := "return_type"
			if ref.role == "generic_arg" {
				ctx = "generic_arg"
			}
			targetNID := x.ensureStub(ref.name, ln)
			if targetNID != nid {
				x.addRefEdge(nid, targetNID, ctx, ln)
			}
		}
	}

	if methodName == "__init__" {
		if body := node.ChildByFieldName("body"); body != nil {
			fields := x.collectInitFields(body)
			if len(fields) > 0 {
				if x.fieldTypes[classNID] == nil {
					x.fieldTypes[classNID] = map[string]string{}
				}
				for attr, typ := range fields {
					if _, ok := x.fieldTypes[classNID][attr]; !ok {
						x.fieldTypes[classNID][attr] = typ
					}
				}
			}
		}
	}

	if body := node.ChildByFieldName("body"); body != nil {
		selfParam := x.firstParamName(params)
		x.walkBodyCalls(body, nid, className, selfParam)
	}
}

func (x *pyExtractor) walkFunction(node *sitter.Node, parentNID, className, selfParam string) {
	nameN := node.ChildByFieldName("name")
	if nameN == nil {
		return
	}
	funcName := x.text(nameN)
	params := node.ChildByFieldName("parameters")
	arity, variadic := x.countParams(params, false)
	ln := line(nameN)

	var nid string
	if className != "" {
		plainNID := base.MakeID(x.stem, className, funcName)
		nid = underscoreSaltedNID(plainNID, funcName, x.underscoreGroups)
	} else {
		plainNID := base.MakeID(x.stem, funcName)
		nid = underscoreSaltedNID(plainNID, funcName, x.underscoreGroups)
	}

	extra := map[string]any{}
	if isPytestFixture(node, x.source) {
		localTypes := x.buildLocalTypes(node)
		ft := pytestFixtureType(node, x.source, localTypes)
		extra["_py_fixture"] = ft
	}

	label := fmt.Sprintf("%s()", funcName)
	x.addCallableNode(nid, label, ln, arity, variadic, extra)
	x.callableNIDs[nid] = struct{}{}
	x.addEdge(parentNID, nid, "contains", "", line(node))

	// Type annotation refs.
	for _, ref := range collectParamRefs(params, x.source) {
		ctx := "parameter_type"
		if ref.role == "generic_arg" {
			ctx = "generic_arg"
		}
		targetNID := x.ensureStub(ref.name, ln)
		if targetNID != nid {
			x.addRefEdge(nid, targetNID, ctx, ln)
		}
	}
	if retN := node.ChildByFieldName("return_type"); retN != nil {
		var refs []typeRef
		collectTypeRefs(retN, x.source, false, &refs)
		for _, ref := range refs {
			ctx := "return_type"
			if ref.role == "generic_arg" {
				ctx = "generic_arg"
			}
			targetNID := x.ensureStub(ref.name, ln)
			if targetNID != nid {
				x.addRefEdge(nid, targetNID, ctx, ln)
			}
		}
	}

	if body := node.ChildByFieldName("body"); body != nil {
		x.walkBodyCalls(body, nid, className, selfParam)
	}
}

// buildLocalTypes returns a map of local variable names to type names within
// a function, for fixture type inference.
func (x *pyExtractor) buildLocalTypes(funcNode *sitter.Node) map[string]string {
	out := map[string]string{}
	body := funcNode.ChildByFieldName("body")
	if body == nil {
		return out
	}
	var walk func(*sitter.Node)
	walk = func(n *sitter.Node) {
		if n.Kind() == "assignment" {
			left := n.ChildByFieldName("left")
			right := n.ChildByFieldName("right")
			if left != nil && left.Kind() == "identifier" && right != nil && right.Kind() == "call" {
				varName := x.text(left)
				if typeName := x.inferCallType(right); typeName != "" {
					out[varName] = typeName
				}
			}
		}
		for _, c := range namedChildren(n) {
			if c.Kind() != "function_definition" && c.Kind() != "class_definition" {
				walk(c)
			}
		}
	}
	walk(body)
	return out
}

// ── Parameter helpers ─────────────────────────────────────────────────────────

func (x *pyExtractor) countParams(params *sitter.Node, isMethod bool) (int, bool) {
	if params == nil {
		return 0, false
	}
	variadic := false
	count := 0
	first := true
	for _, c := range namedChildren(params) {
		switch c.Kind() {
		case "list_splat_pattern", "dictionary_splat_pattern":
			variadic = true
		case "identifier", "typed_parameter", "default_parameter",
			"typed_default_parameter", "keyword_separator", "positional_separator":
			if isMethod && first {
				first = false
				continue
			}
			first = false
			count++
		}
	}
	return count, variadic
}

func (x *pyExtractor) firstParamName(params *sitter.Node) string {
	if params == nil {
		return ""
	}
	for _, c := range namedChildren(params) {
		switch c.Kind() {
		case "identifier":
			return x.text(c)
		case "typed_parameter":
			if nameN := c.ChildByFieldName("name"); nameN != nil {
				return x.text(nameN)
			}
		}
	}
	return ""
}

// ── __init__ field scanning ───────────────────────────────────────────────────

func (x *pyExtractor) collectInitFields(body *sitter.Node) map[string]string {
	out := map[string]string{}
	var walk func(*sitter.Node)
	walk = func(n *sitter.Node) {
		switch n.Kind() {
		case "assignment":
			left := n.ChildByFieldName("left")
			right := n.ChildByFieldName("right")
			if left != nil && left.Kind() == "attribute" {
				obj := left.ChildByFieldName("object")
				attr := left.ChildByFieldName("attribute")
				if obj != nil && attr != nil && x.text(obj) == "self" {
					attrName := x.text(attr)
					if right != nil {
						if typeName := x.inferCallType(right); typeName != "" {
							out[attrName] = typeName
						}
					}
				}
			}
		case "annotated_assignment":
			left := n.ChildByFieldName("left")
			annotation := n.ChildByFieldName("annotation")
			if left != nil && left.Kind() == "attribute" && annotation != nil {
				obj := left.ChildByFieldName("object")
				attr := left.ChildByFieldName("attribute")
				if obj != nil && attr != nil && x.text(obj) == "self" {
					attrName := x.text(attr)
					typeName := annotationClassName(annotation, x.source)
					if typeName == "" {
						// Try direct identifier annotation.
						var refs []typeRef
						collectTypeRefs(annotation, x.source, false, &refs)
						if len(refs) == 1 {
							typeName = refs[0].name
						}
					}
					if typeName != "" {
						out[attrName] = typeName
					}
				}
			}
		case "function_definition", "class_definition":
			return
		}
		for _, child := range namedChildren(n) {
			walk(child)
		}
	}
	walk(body)
	return out
}

func (x *pyExtractor) inferCallType(n *sitter.Node) string {
	if n.Kind() != "call" {
		return ""
	}
	fn := n.ChildByFieldName("function")
	if fn == nil {
		return ""
	}
	switch fn.Kind() {
	case "identifier":
		name := x.text(fn)
		if pyBuiltins.has(name) {
			return ""
		}
		return name
	case "attribute":
		attr := fn.ChildByFieldName("attribute")
		if attr != nil {
			return x.text(attr)
		}
	}
	return ""
}

// ── Call walking ──────────────────────────────────────────────────────────────

func (x *pyExtractor) walkBodyCalls(body *sitter.Node, callerNID, className, selfParam string) {
	var walk func(*sitter.Node)
	walk = func(n *sitter.Node) {
		if n.Kind() == "call" {
			x.emitCall(n, callerNID, className, selfParam)
		}
		for _, child := range namedChildren(n) {
			if child.Kind() == "function_definition" || child.Kind() == "class_definition" {
				continue
			}
			walk(child)
		}
	}
	walk(body)
}

func (x *pyExtractor) emitCall(node *sitter.Node, callerNID, className, selfParam string) {
	fn := node.ChildByFieldName("function")
	if fn == nil {
		return
	}
	ln := line(node)

	switch fn.Kind() {
	case "identifier":
		callee := x.text(fn)
		if callee == "" || pyBuiltins.has(callee) {
			return
		}
		if targetNID := x.localCallTarget(callee); targetNID != "" {
			x.addEdge(callerNID, targetNID, "calls", "call", ln)
			return
		}
		x.rawCalls = append(x.rawCalls, &base.RawCall{
			CallerNID:      callerNID,
			Callee:         callee,
			IsMemberCall:   false,
			Language:       "python",
			SourceFile:     x.strPath,
			SourceLocation: fmt.Sprintf("L%d", ln),
		})

	case "attribute":
		obj := fn.ChildByFieldName("object")
		attr := fn.ChildByFieldName("attribute")
		if obj == nil || attr == nil {
			return
		}
		methodName := x.text(attr)
		objText := x.text(obj)
		if methodName == "" {
			return
		}

		// self.method() — member call on the enclosing class.
		if selfParam != "" && objText == selfParam && className != "" {
			classNID := x.localClasses[className]
			x.rawCalls = append(x.rawCalls, &base.RawCall{
				CallerNID:      callerNID,
				Callee:         methodName,
				IsMemberCall:   true,
				ReceiverType:   base.OptString(className),
				ReceiverBound:  classNID != "",
				Language:       "python",
				SourceFile:     x.strPath,
				SourceLocation: fmt.Sprintf("L%d", ln),
			})
			return
		}

		// self.field.method() — chained attribute call through a self field.
		if selfParam != "" && obj.Kind() == "attribute" && className != "" {
			innerObj := obj.ChildByFieldName("object")
			innerAttr := obj.ChildByFieldName("attribute")
			if innerObj != nil && innerAttr != nil && x.text(innerObj) == selfParam {
				fieldName := x.text(innerAttr)
				x.rawCalls = append(x.rawCalls, &base.RawCall{
					CallerNID:      callerNID,
					Callee:         methodName,
					IsMemberCall:   true,
					MemberReceiver: base.OptString(fieldName),
					Language:       "python",
					SourceFile:     x.strPath,
					SourceLocation: fmt.Sprintf("L%d", ln),
				})
				return
			}
		}

		// ClassName.method() — explicit class receiver.
		if receiverNID, ok := x.localClasses[objText]; ok {
			x.rawCalls = append(x.rawCalls, &base.RawCall{
				CallerNID:      callerNID,
				Callee:         methodName,
				IsMemberCall:   true,
				ReceiverType:   base.OptString(objText),
				ReceiverBound:  receiverNID != "",
				Language:       "python",
				SourceFile:     x.strPath,
				SourceLocation: fmt.Sprintf("L%d", ln),
			})
			return
		}

		// Module instance variable.method() at module level.
		if typeName, ok := x.moduleInstances[objText]; ok {
			x.rawCalls = append(x.rawCalls, &base.RawCall{
				CallerNID:      callerNID,
				Callee:         methodName,
				IsMemberCall:   true,
				ReceiverType:   base.OptString(typeName),
				ReceiverBound:  true,
				Language:       "python",
				SourceFile:     x.strPath,
				SourceLocation: fmt.Sprintf("L%d", ln),
			})
			return
		}

		// pkg.Function() — module-qualified call.
		if _, isAlias := x.importAliases[objText]; isAlias {
			x.rawCalls = append(x.rawCalls, &base.RawCall{
				CallerNID:      callerNID,
				Callee:         methodName,
				IsMemberCall:   false,
				Receiver:       base.OptString(objText),
				Language:       "python",
				SourceFile:     x.strPath,
				SourceLocation: fmt.Sprintf("L%d", ln),
			})
			return
		}

		// General member call: receiver type unknown.
		x.rawCalls = append(x.rawCalls, &base.RawCall{
			CallerNID:      callerNID,
			Callee:         methodName,
			IsMemberCall:   true,
			MemberReceiver: base.OptString(objText),
			Language:       "python",
			SourceFile:     x.strPath,
			SourceLocation: fmt.Sprintf("L%d", ln),
		})
	}
}

func (x *pyExtractor) localCallTarget(callee string) string {
	if nid, ok := x.localClasses[callee]; ok {
		return nid
	}
	nid := base.MakeID(x.stem, callee)
	if _, ok := x.seenIDs[nid]; ok {
		return nid
	}
	// Also check salted variants.
	salted := underscoreSaltedNID(nid, callee, x.underscoreGroups)
	if salted != nid {
		if _, ok := x.seenIDs[salted]; ok {
			return salted
		}
	}
	return ""
}

func (x *pyExtractor) countArgs(args *sitter.Node) int {
	if args == nil {
		return -1
	}
	count := 0
	for _, c := range namedChildren(args) {
		switch c.Kind() {
		case "keyword_argument", "dictionary_splat", "list_splat":
		default:
			count++
		}
	}
	return count
}
