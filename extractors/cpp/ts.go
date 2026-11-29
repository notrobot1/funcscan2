package cpp

import (
	"path/filepath"
	"strings"

	sitter "github.com/tree-sitter/go-tree-sitter"
)

type stringSet map[string]struct{}

func newSet(items ...string) stringSet {
	s := make(stringSet, len(items))
	for _, it := range items {
		s[it] = struct{}{}
	}
	return s
}
func (s stringSet) has(v string) bool { _, ok := s[v]; return ok }

func readText(n *sitter.Node, source []byte) string {
	if n == nil {
		return ""
	}
	return string(source[n.StartByte():n.EndByte()])
}

func children(n *sitter.Node) []*sitter.Node {
	out := make([]*sitter.Node, 0, n.ChildCount())
	for i := uint(0); i < n.ChildCount(); i++ {
		if c := n.Child(i); c != nil {
			out = append(out, c)
		}
	}
	return out
}

func namedChildren(n *sitter.Node) []*sitter.Node {
	var out []*sitter.Node
	for _, c := range children(n) {
		if c.IsNamed() {
			out = append(out, c)
		}
	}
	return out
}

func line(n *sitter.Node) int { return int(n.StartPosition().Row) + 1 }

// C++ built-in types to skip as reference targets.
var builtinTypes = newSet(
	"void", "bool", "char", "short", "int", "long", "float", "double",
	"unsigned", "signed", "size_t", "ssize_t", "ptrdiff_t",
	"uint8_t", "uint16_t", "uint32_t", "uint64_t",
	"int8_t", "int16_t", "int32_t", "int64_t",
	"nullptr", "NULL", "true", "false",
	"auto", "decltype",
)

// C++ standard library types not to treat as user-defined.
var cppStdTypes = newSet(
	"string", "vector", "list", "map", "unordered_map", "set", "unordered_set",
	"pair", "tuple", "optional", "variant", "any",
	"shared_ptr", "unique_ptr", "weak_ptr",
	"function", "thread", "mutex", "condition_variable",
	"istream", "ostream", "iostream", "ifstream", "ofstream",
	"cout", "cin", "cerr", "endl",
)

// cppBuiltinFuncs: common C++ stdlib calls to skip.
var cppBuiltinFuncs = newSet(
	"printf", "fprintf", "sprintf", "snprintf", "malloc", "free",
	"memcpy", "memmove", "memset", "strlen", "strcmp", "strcpy",
	"make_shared", "make_unique", "make_pair", "make_tuple",
	"static_cast", "dynamic_cast", "reinterpret_cast", "const_cast",
	"sizeof", "typeid", "decltype",
	"assert", "abort", "exit",
	"move", "forward", "swap",
	"begin", "end", "size",
)

func isCPPFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".cpp", ".cc", ".cxx", ".c++", ".cu":
		return true
	}
	return false
}

func isCPPHeaderExt(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".h", ".hh", ".hpp", ".hxx", ".h++", ".inl":
		return true
	}
	return false
}
