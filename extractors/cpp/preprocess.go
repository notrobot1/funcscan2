package cpp

import (
	"bytes"
	"fmt"
	"regexp"

	"github.com/notrobot1/funcscan2/extractors/base"
)

// blankTable maps non-newline bytes to space (byte-length preserving rewrite).
var blankTable = func() [256]byte {
	var t [256]byte
	for i := range t {
		if i == '\n' || i == '\r' {
			t[i] = byte(i)
		} else {
			t[i] = ' '
		}
	}
	return t
}()

func blankKeepingNewlines(b []byte) []byte {
	out := make([]byte, len(b))
	for i, c := range b {
		out[i] = blankTable[c]
	}
	return out
}

// ── Export macro normalization ────────────────────────────────────────────────

// cppExportMacroRE matches ALL-CAPS export macros between class/struct and the
// type name: `class DLL_EXPORT API_VISIBILITY MyClass {`
//
// Groups: (1) class/struct keyword+space, (2) macros, (3) class name, (4) :{
// cppExportMacroRe matches ALL-CAPS export macros between class/struct and the
// class name. Go RE2 doesn't support negative lookaheads, so we handle the
// `class MACRO final { }` edge case in the replacement function.
var cppExportMacroRe = regexp.MustCompile(
	`(\b(?:class|struct)[ \t\r\n]+)` +
		`((?:[A-Z][A-Z0-9_]*[ \t\r\n]+)+)` +
		`([A-Za-z_][A-Za-z0-9_]*(?:[ \t\r\n]+final)?[ \t\r\n]*)` +
		`([:{])`)

// normalizeExportMacros blanks ALL-CAPS export macros between class/struct and
// the type name, byte-length preserving (spaces, newlines kept).
// Mirrors Python _normalize_cpp_export_macros.
func normalizeExportMacros(source []byte) []byte {
	if !bytes.ContainsAny(source, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") {
		return source
	}
	out := cppExportMacroRe.ReplaceAllFunc(source, func(m []byte) []byte {
		groups := cppExportMacroRe.FindSubmatch(m)
		if groups == nil {
			return m
		}
		class_, macros, name, terminator := groups[1], groups[2], groups[3], groups[4]

		// Skip brace-initialization like `Type{1}`.
		if len(terminator) > 0 && terminator[0] == '{' {
			mstart := bytes.Index(source, m)
			if mstart >= 0 {
				rest := source[mstart+len(m):]
				trimmed := bytes.TrimLeft(rest, " \t\r\n")
				if len(trimmed) > 0 {
					c := trimmed[0]
					if c >= '0' && c <= '9' || c == '"' || c == '\'' || c == '-' {
						return m
					}
				}
			}
		}

		// Blank the macro tokens, preserving newlines.
		blanked := blankKeepingNewlines(macros)
		result := make([]byte, 0, len(class_)+len(blanked)+len(name)+len(terminator))
		result = append(result, class_...)
		result = append(result, blanked...)
		result = append(result, name...)
		result = append(result, terminator...)
		return result
	})
	return out
}

// ── C++/CLI normalization ─────────────────────────────────────────────────────

var (
	cppCLIMarkerRe = regexp.MustCompile(
		`\b(?:ref\s+class|ref\s+struct|value\s+class|value\s+struct|interface\s+class|` +
			`interface\s+struct|gcnew)\b`)
	cppCLIClassRe = regexp.MustCompile(`\b(ref|value|interface)\s+(class|struct)\b`)
	cppCLISuffixRe = regexp.MustCompile(`\^+|%`)
	cppCLIAttrRe   = regexp.MustCompile(`\[(?:assembly|module)\s*:[^\]]*\]`)
)

// normalizeCLI rewrites C++/CLI syntax to standard C++ so tree-sitter can
// parse it. Byte-length preserving. Returns nil when no C++/CLI markers found.
// Mirrors Python _normalize_cpp_cli.
func normalizeCLI(source []byte) []byte {
	if !cppCLIMarkerRe.Match(source) {
		return nil
	}
	out := cppCLIClassRe.ReplaceAllFunc(source, blankKeepingNewlines)
	out = bytes.ReplaceAll(out, []byte("gcnew"), []byte("new  "))
	out = cppCLISuffixRe.ReplaceAll(out, []byte(" "))
	out = cppCLIAttrRe.ReplaceAllFunc(out, blankKeepingNewlines)
	return out
}

// ── Header guard detection ────────────────────────────────────────────────────

// isHeaderGuard reports whether source is a whole-file #ifndef header guard.
// Mirrors Python _cpp_is_header_guard.
func isHeaderGuard(source []byte) bool {
	lines := bytes.Split(source, []byte("\n"))
	var guardName []byte
	firstMeaningful := -1
	for i, l := range lines {
		t := bytes.TrimSpace(l)
		if len(t) == 0 || bytes.HasPrefix(t, []byte("//")) {
			continue
		}
		if bytes.HasPrefix(t, []byte("#ifndef ")) || bytes.HasPrefix(t, []byte("#ifndef\t")) {
			guardName = bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimPrefix(t, []byte("#ifndef ")), []byte("#ifndef\t")))
			firstMeaningful = i
		}
		break
	}
	if firstMeaningful < 0 || len(guardName) == 0 {
		return false
	}
	// Second meaningful line must be #define with same name.
	for _, l := range lines[firstMeaningful+1:] {
		t := bytes.TrimSpace(l)
		if len(t) == 0 || bytes.HasPrefix(t, []byte("//")) {
			continue
		}
		if bytes.HasPrefix(t, append([]byte("#define "), guardName...)) ||
			bytes.HasPrefix(t, append([]byte("#define\t"), guardName...)) {
			// Check no #undef of guard name anywhere.
			return !bytes.Contains(source, append([]byte("#undef "), guardName...)) &&
				!bytes.Contains(source, append([]byte("#undef\t"), guardName...))
		}
		return false
	}
	return false
}

// ── Conditional block recovery (simplified) ───────────────────────────────────

var cppConditionalRe = regexp.MustCompile(
	`(?m)^[ \t]*#[ \t]*(if|ifdef|ifndef|elif|else|endif)\b`)

// hasCppConditionals reports whether source contains any preprocessor
// conditional directives (#if/#ifdef/#ifndef/#elif/#else/#endif).
func hasCppConditionals(source []byte) bool {
	return cppConditionalRe.Match(source)
}

// blankConditionalDirectives returns a copy of source with all preprocessor
// conditional directive lines blanked (spaces replace non-newline bytes).
// This "all branches visible" strategy is a simplified version of Python's
// branch-wise variant recovery: instead of creating separate views per branch,
// we keep all branch content and only remove the directive lines themselves.
// This means members inside ANY branch are extracted, which may create duplicate
// names when both branches declare the same method — the dedup in the pipeline
// handles that.
func blankConditionalDirectives(source []byte) []byte {
	if !cppConditionalRe.Match(source) {
		return source
	}
	out := make([]byte, len(source))
	copy(out, source)
	locs := cppConditionalRe.FindAllIndex(source, -1)
	for _, loc := range locs {
		start := loc[0]
		end := start
		for end < len(source) {
			if source[end] == '\n' {
				end++
				break
			}
			if source[end] == '\\' && end+1 < len(source) && source[end+1] == '\n' {
				end += 2
				continue
			}
			end++
		}
		for i := start; i < end; i++ {
			if out[i] != '\n' && out[i] != '\r' {
				out[i] = ' '
			}
		}
	}
	return out
}

// ── TEST_CASE / Catch2 string test recovery ───────────────────────────────────

var cppStringTestRe = regexp.MustCompile(
	`(?m)^[ \t]*(?:TEST_CASE|TEST_CASE_TEMPLATE|SCENARIO)\s*\(\s*"((?:[^"\\]|\\.)+)"`)

// augmentStringTests adds nodes for doctest/Catch2 string-named test functions
// that tree-sitter-cpp drops as ERROR nodes. Mirrors Python _augment_cpp_string_tests.
func augmentStringTests(source []byte, strPath, stem, fileNID string) ([]*base.Node, []*base.Edge) {
	matches := cppStringTestRe.FindAllSubmatchIndex(source, -1)
	if len(matches) == 0 {
		return nil, nil
	}

	stemCollapseID := base.MakeID(stem)
	seenIDs := map[string]struct{}{}

	var nodes []*base.Node
	var edges []*base.Edge

	for _, m := range matches {
		testName := string(source[m[2]:m[3]])
		ln := bytes.Count(source[:m[0]], []byte("\n")) + 1

		testNID := base.MakeID(stem, testName)
		if testNID == stemCollapseID {
			testNID = base.MakeID(stem, "test", fmt.Sprintf("L%d", ln))
		}
		if _, ok := seenIDs[testNID]; ok {
			continue
		}
		seenIDs[testNID] = struct{}{}

		label := `"` + testName + `"`
		nodes = append(nodes, &base.Node{
			ID:             testNID,
			Label:          label,
			FileType:       "code",
			SourceFile:     strPath,
			SourceLocation: fmt.Sprintf("L%d", ln),
			Callable:       true,
		})
		edges = append(edges, &base.Edge{
			Source:         fileNID,
			Target:         testNID,
			Relation:       "contains",
			Context:        "",
			Confidence:     "EXTRACTED",
			SourceFile:     strPath,
			SourceLocation: fmt.Sprintf("L%d", ln),
			Weight:         1.0,
		})
	}
	return nodes, edges
}
