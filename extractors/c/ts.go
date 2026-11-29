package clang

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

// builtinTypes is a set of C built-in types to skip as reference targets.
var builtinTypes = newSet(
	"void", "char", "short", "int", "long", "float", "double",
	"unsigned", "signed", "bool", "_Bool", "size_t", "ssize_t",
	"uint8_t", "uint16_t", "uint32_t", "uint64_t",
	"int8_t", "int16_t", "int32_t", "int64_t",
	"NULL", "true", "false",
)

// cBuiltinFuncs are common C builtins to skip recording as calls.
var cBuiltinFuncs = newSet(
	"printf", "fprintf", "sprintf", "snprintf", "scanf", "sscanf", "fscanf",
	"malloc", "calloc", "realloc", "free",
	"memcpy", "memmove", "memset", "memcmp", "strlen", "strcmp", "strcpy",
	"strncpy", "strcat", "strncat", "strncmp", "strchr", "strstr",
	"fopen", "fclose", "fread", "fwrite", "fgets", "fputs", "feof",
	"exit", "abort", "assert",
	"sizeof", "typeof", "offsetof",
)

// isCHeaderExt reports whether the extension is a C/C++ header.
func isCHeaderExt(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".h", ".hh", ".hpp", ".hxx", ".h++":
		return true
	}
	return false
}
