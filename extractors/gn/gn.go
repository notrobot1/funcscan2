// Package gn extracts targets, dependencies and import edges from GN
// (Generate Ninja) build files (BUILD.gn and *.gni).
//
// GN syntax reference: https://gn.googlesource.com/gn/+/main/docs/reference.md
//
// Extracted entities
//
//   - One file node per BUILD.gn / .gni file.
//   - One target node per named target declaration:
//     executable("foo"), static_library("bar"), group("all"), template("tpl"),
//     action("gen"), component("lib"), source_set("s"), ohos_executable("x"), …
//   - `contains` edges: file → target.
//   - `depends_on` edges: target → target, from deps / public_deps / data_deps.
//     Same-file references (":local") resolve immediately; cross-file references
//     ("//path:name") become sourceless stubs that the shared stub-rewrite pass
//     collapses onto the real target node when it appears in another BUILD.gn.
//   - `imports_from` edges: file → imported .gni file (from import("…")).
//
// No tree-sitter — pure regex / brace-counting scanning, same as graphify's
// approach for build-file extractors.
package gn

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/notrobot1/funcscan2/extractors/base"
)

// ── Regexes ───────────────────────────────────────────────────────────────────

var (
	// import("//path/to/file.gni") — strips the outer quotes.
	rxImport = regexp.MustCompile(`\bimport\s*\(\s*"([^"]+)"\s*\)`)

	// target_type("name") { — opening brace of a target declaration.
	// Captures the target type (identifier or qualified, e.g. ohos_executable)
	// and the name string.
	rxTargetOpen = regexp.MustCompile(`^(\w+)\s*\(\s*"([^"]+)"\s*\)\s*\{`)

	// deps / public_deps / data_deps / external_deps line variants:
	//   deps = [ … ]
	//   deps += [ … ]
	//   deps = [
	// We capture the array content when it fits on one line, or detect the open.
	rxDepsList = regexp.MustCompile(`(?:deps|public_deps|data_deps|external_deps)\s*[\+]?=\s*\[([^\]]*)\]`)
	rxDepsOpen = regexp.MustCompile(`(?:deps|public_deps|data_deps|external_deps)\s*[\+]?=\s*\[`)

	// A single string inside a GN list: "value".
	rxStringItem = regexp.MustCompile(`"([^"]*)"`)

	// GN line comment: everything from # to end-of-line.
	rxComment = regexp.MustCompile(`#[^\n]*`)
)

// GN target types that produce meaningful nodes. Any identifier followed by
// ("name") { is treated as a target, but we tag well-known types explicitly.
var knownTargetTypes = map[string]string{
	"executable":      "executable",
	"static_library":  "static_library",
	"shared_library":  "shared_library",
	"source_set":      "source_set",
	"group":           "group",
	"action":          "action",
	"action_foreach":  "action",
	"copy":            "copy",
	"component":       "component",
	"test":            "test",
	"template":        "template",
	// OpenHarmony / OHOS variants (common in Chromium forks).
	"ohos_executable":     "executable",
	"ohos_shared_library": "shared_library",
	"ohos_static_library": "static_library",
	"ohos_source_set":     "source_set",
	"ohos_group":          "group",
	"ohos_prebuilt_etc":   "prebuilt",
	"ohos_prebuilt_shared_library": "prebuilt",
	"ohos_prebuilt_static_library": "prebuilt",
}

// ── Entry point ───────────────────────────────────────────────────────────────

type gnExtractor struct {
	path    string
	stem    string
	fileNID string
	dir     string   // directory containing this BUILD.gn, used to resolve ":local" refs

	nodes    []*base.Node
	edges    []*base.Edge
	seenIDs  map[string]struct{}
	seenEdge map[[3]string]struct{}

	// localTargets: target name → node id, for ":name" resolution.
	localTargets map[string]string
}

// ExtractGN extracts targets and dependency edges from a GN build file.
func ExtractGN(path string) (*base.FileResult, error) {
	path = base.NormalizePath(path)
	raw, err := base.ReadSourceBytes(path)
	if err != nil {
		return nil, err
	}

	stem := base.FileStem(path)
	x := &gnExtractor{
		path:         path,
		stem:         stem,
		fileNID:      base.MakeID(path),
		dir:          filepath.Dir(path),
		seenIDs:      map[string]struct{}{},
		seenEdge:     map[[3]string]struct{}{},
		localTargets: map[string]string{},
	}
	x.addFileNode(filepath.Base(path))

	src := string(raw)
	x.scan(src)

	rawCalls := []*base.RawCall{}
	return &base.FileResult{
		Nodes:    x.nodes,
		Edges:    x.edges,
		RawCalls: rawCalls,
	}, nil
}

// ── Scanner ───────────────────────────────────────────────────────────────────

func (x *gnExtractor) scan(src string) {
	// Strip comments for easier scanning, keeping newlines intact.
	clean := rxComment.ReplaceAllStringFunc(src, func(s string) string {
		return strings.Repeat(" ", len(s))
	})

	// First pass: collect all import() calls.
	for _, m := range rxImport.FindAllStringSubmatch(clean, -1) {
		x.addImport(m[1])
	}

	// Second pass: walk brace-delimited target blocks.
	x.walkTargets(clean)
}

// walkTargets finds target declarations and parses their dep lists.
func (x *gnExtractor) walkTargets(src string) {
	lines := strings.Split(src, "\n")
	i := 0
	for i < len(lines) {
		line := strings.TrimSpace(lines[i])
		lineNum := i + 1

		// Detect target opening: type("name") {
		m := rxTargetOpen.FindStringSubmatch(line)
		if m != nil {
			targetType := m[1]
			targetName := m[2]

			// Extract the full target body (balanced braces).
			bodyLines, consumed := extractBlock(lines, i)
			i += consumed

			targetNID := x.addTarget(targetType, targetName, lineNum)
			x.parseTargetBody(targetNID, strings.Join(bodyLines, "\n"))
			continue
		}

		// Top-level import (already processed, but advance line).
		i++
	}
}

// extractBlock extracts lines of a brace-delimited block starting at lineIdx.
// The block opens with '{' on lines[lineIdx] and closes at the matching '}'.
// Returns (body lines without the outer braces, number of lines consumed).
func extractBlock(lines []string, startIdx int) ([]string, int) {
	depth := 0
	var body []string
	for i := startIdx; i < len(lines); i++ {
		line := lines[i]
		for _, c := range line {
			if c == '{' {
				depth++
			} else if c == '}' {
				depth--
			}
		}
		if i > startIdx {
			body = append(body, line)
		}
		if depth == 0 && i > startIdx {
			return body, i - startIdx + 1
		}
		if depth == 0 && i == startIdx {
			// Opening brace is on the same line; body is empty.
			return nil, 1
		}
	}
	return body, len(lines) - startIdx
}

// parseTargetBody extracts dep references from the body of a target block.
func (x *gnExtractor) parseTargetBody(targetNID, body string) {
	// Inline single-line deps: deps = [ "a", "b" ]
	for _, m := range rxDepsList.FindAllStringSubmatch(body, -1) {
		x.parseDepsContent(targetNID, m[1])
	}

	// Multi-line deps: deps = [\n  "a",\n  "b",\n]
	// Find opening '[' not already captured by rxDepsList.
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		if rxDepsOpen.MatchString(line) && !rxDepsList.MatchString(line) {
			// Collect until closing ']'.
			var depsLines []string
			for j := i + 1; j < len(lines); j++ {
				if strings.Contains(lines[j], "]") {
					depsLines = append(depsLines, lines[j][:strings.Index(lines[j], "]")])
					break
				}
				depsLines = append(depsLines, lines[j])
			}
			x.parseDepsContent(targetNID, strings.Join(depsLines, "\n"))
		}
	}
}

// parseDepsContent parses the content between [ ] of a deps list and emits
// dependency edges.
func (x *gnExtractor) parseDepsContent(callerNID, content string) {
	for _, m := range rxStringItem.FindAllStringSubmatch(content, -1) {
		dep := strings.TrimSpace(m[1])
		if dep == "" {
			continue
		}
		x.addDep(callerNID, dep)
	}
}

// ── Dependency resolution ─────────────────────────────────────────────────────

// addDep emits a depends_on edge from callerNID to the target named by ref.
// ref formats:
//   - ":local"             → same file target
//   - "//path/to:name"     → cross-file absolute target
//   - "//path/to"          → cross-file, target name = last path segment
//   - "comp:lib"           → external component, treated as opaque stub
func (x *gnExtractor) addDep(callerNID, ref string) {
	targetNID := x.resolveRef(ref)
	if targetNID == "" || targetNID == callerNID {
		return
	}
	x.addEdge(callerNID, targetNID, "depends_on", 0)
}

// resolveRef resolves a GN target reference to a node id.
func (x *gnExtractor) resolveRef(ref string) string {
	// Same-file local reference: ":name".
	if strings.HasPrefix(ref, ":") {
		name := ref[1:]
		if nid, ok := x.localTargets[name]; ok {
			return nid
		}
		// Forward reference to a target defined later in the same file.
		// Return the expected id WITHOUT creating a stub — the real target
		// will be defined with this same id when walkTargets reaches it.
		// Creating a stub here would cause a seenIDs collision that forces
		// the real target to adopt a disambiguated (line-number) id (#3302).
		return base.MakeID(x.stem, name)
	}

	// Absolute reference: "//path/to:name" or "//path/to".
	if strings.HasPrefix(ref, "//") {
		return x.resolveAbsRef(ref)
	}

	// External component reference: "component:lib" (no leading //).
	// Common in OpenHarmony / Chromium external_deps. Emit a bare-name stub
	// so the rewire pass can link it if the component appears in the corpus.
	if idx := strings.IndexByte(ref, ':'); idx > 0 {
		name := ref[idx+1:]
		if name == "" {
			name = ref[:idx]
		}
		nid := base.MakeID(name)
		x.addStub(nid, name)
		return nid
	}

	// Bare name — treat as local target.
	if nid, ok := x.localTargets[ref]; ok {
		return nid
	}
	nid := base.MakeID(ref)
	x.addStub(nid, ref)
	return nid
}

// resolveAbsRef resolves "//path/to:name" or "//path/to" to a node id.
// The id is MakeID(path/to/BUILD.gn stem, name), which matches what
// ExtractGN mints when it processes that file.
func (x *gnExtractor) resolveAbsRef(ref string) string {
	// Strip the leading "//".
	inner := ref[2:]

	var gnPath, targetName string
	if idx := strings.IndexByte(inner, ':'); idx >= 0 {
		gnPath    = inner[:idx]
		targetName = inner[idx+1:]
	} else {
		gnPath = inner
		// Default target name = last segment of path.
		parts := strings.Split(strings.TrimSuffix(gnPath, "/"), "/")
		targetName = parts[len(parts)-1]
	}

	// The BUILD.gn for that directory has stem = gnPath + "/BUILD"
	// after FileStem strips the .gn extension. Build the expected node id
	// to match what ExtractGN mints for that target after remapIDs.
	// Use just the target name as the stub label so the rewire pass can
	// match it to the real node by label (which is also just the name).
	buildGNStem := gnPath + "/BUILD"
	nid := base.MakeID(buildGNStem, targetName)
	x.addStub(nid, targetName)
	return nid
}

// ── Import handling ───────────────────────────────────────────────────────────

func (x *gnExtractor) addImport(importPath string) {
	// importPath is like "//build/ohos.gni" or relative "config.gni".
	var stubID   string
	var stubLabel string

	if strings.HasPrefix(importPath, "//") {
		inner := importPath[2:]
		stem  := strings.TrimSuffix(inner, filepath.Ext(inner))
		stubID    = base.MakeID(stem)
		stubLabel = filepath.Base(importPath)
	} else {
		// Relative import: resolve against the file's directory for the id,
		// but we don't know the absolute path at extraction time. Use the
		// base name as the stub label so the rewire pass can find it.
		stem   := strings.TrimSuffix(importPath, filepath.Ext(importPath))
		stubID    = base.MakeID(x.stem, stem)
		stubLabel = filepath.Base(importPath)
	}

	x.addStub(stubID, stubLabel)
	x.addEdge(x.fileNID, stubID, "imports_from", 0)
}

// ── Node / edge helpers ───────────────────────────────────────────────────────

func (x *gnExtractor) addFileNode(label string) {
	x.seenIDs[x.fileNID] = struct{}{}
	x.nodes = append(x.nodes, &base.Node{
		ID:         x.fileNID,
		Label:      label,
		FileType:   "code",
		SourceFile: x.path,
		Origin:     "ast",
	})
}

// addTarget creates a node for a GN target and returns its id.
func (x *gnExtractor) addTarget(targetType, name string, ln int) string {
	nid := base.MakeID(x.stem, name)
	if _, ok := x.seenIDs[nid]; ok {
		// Duplicate name in same file — append a disambiguating suffix.
		nid = base.MakeID(x.stem, name, fmt.Sprintf("%d", ln))
	}
	x.seenIDs[nid] = struct{}{}
	x.localTargets[name] = nid

	kind := knownTargetTypes[targetType]
	if kind == "" {
		kind = "target" // unknown/custom template invocation
	}

	meta := map[string]any{
		"language":    "gn",
		"target_type": targetType,
		"kind":        kind,
	}
	x.nodes = append(x.nodes, &base.Node{
		ID:             nid,
		Label:          name,
		FileType:       "code",
		SourceFile:     x.path,
		SourceLocation: fmt.Sprintf("L%d", ln),
		Metadata:       meta,
		Origin:         "ast",
	})
	x.addEdge(x.fileNID, nid, "contains", ln)
	return nid
}

func (x *gnExtractor) addStub(nid, label string) {
	if _, ok := x.seenIDs[nid]; ok {
		return
	}
	x.seenIDs[nid] = struct{}{}
	x.nodes = append(x.nodes, &base.Node{
		ID:       nid,
		Label:    label,
		FileType: "code",
		// SourceFile = "" → sourceless stub for stub-rewrite pass.
	})
}

func (x *gnExtractor) addEdge(src, tgt, relation string, ln int) {
	if src == "" || tgt == "" {
		return
	}
	key := [3]string{src, tgt, relation}
	if _, ok := x.seenEdge[key]; ok {
		return
	}
	x.seenEdge[key] = struct{}{}
	loc := ""
	if ln > 0 {
		loc = fmt.Sprintf("L%d", ln)
	}
	x.edges = append(x.edges, &base.Edge{
		Source:         src,
		Target:         tgt,
		Relation:       relation,
		Confidence:     "EXTRACTED",
		SourceFile:     x.path,
		SourceLocation: loc,
		Weight:         1.0,
		Origin:         "ast",
	})
}
