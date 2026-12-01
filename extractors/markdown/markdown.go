// Package markdown extracts structural nodes and reference edges from Markdown
// (and reStructuredText) files, following graphify's markdown extractor logic.
//
// Produces:
//   - A "page" node for the file, carrying YAML frontmatter in metadata.
//   - A "heading" node per ATX heading (# / ## / ###), linked by `contains`.
//   - `references` edges from page/heading to any linked document or source
//     file reachable via [text](url), [label]: url, or [[wikilink]].
//   - Raw calls (Language="markdown") for inline code spans (`Widget`,
//     `render()`, `src/mod.py::Widget`) so the shared resolver can wire them
//     to corpus code symbols.
//
// No tree-sitter — pure regex/line scanning, same as graphify.
// All regexes use RE2 syntax (no lookaheads/lookbehinds).
package markdown

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/notrobot1/funcscan2/extractors/base"
)

// ── Regexes ───────────────────────────────────────────────────────────────────

var (
	// ATX heading: 1–6 `#` then whitespace then text.
	rxATXHeading = regexp.MustCompile(`^ {0,3}(#{1,6})[ \t]+(.+)$`)
	// Trailing closing hashes on a heading: `## Setup ##` → "Setup".
	rxATXClosing = regexp.MustCompile(`(?:^|[ \t]+)#+[ \t]*$`)

	// Fenced code block delimiter: ```lang or ~~~.
	rxFence = regexp.MustCompile("^\\s*(`{3,}|~{3,})(.*)$")

	// Reference definition: [label]: url or [label]: <url>.
	rxRefDef = regexp.MustCompile(
		`^ {0,3}\[([^\]]+)\]:\s*(?:<([^<>\n]+)>|<?([^\s>]+)>?)`)

	// YAML frontmatter scalar: `key: value`.
	rxFMScalar = regexp.MustCompile(`^([A-Za-z0-9_][A-Za-z0-9_\-. ]*):\s*(.*)$`)

	// Path-qualified mention: `src/mod.py::Widget::render`.
	rxPathMention = regexp.MustCompile(
		`^([A-Za-z0-9_./\-]+\.[A-Za-z0-9]+)::([A-Za-z_]\w*(?:::[A-Za-z_]\w*)*)(?:\(\))?$`)

	// Bare/dotted mention: `Widget`, `render()`, `pkg.Widget`.
	rxBareMention = regexp.MustCompile(
		`^(?:[A-Za-z_]\w*\.)*([A-Za-z_]\w*)(?:\(\))?$`)

	// Namespace/member chain: `App\Services\Mailer` or `Mailer::send()`.
	rxNSMention = regexp.MustCompile(
		`^[A-Za-z_]\w*(?:(?:::|\\)[A-Za-z_]\w*)+(?:\(\))?$`)

	// Source-file span: `src/setup.py` or `main.go`.
	rxFileSpan = regexp.MustCompile(
		`^([A-Za-z0-9_./\-]+\.([A-Za-z0-9]+))$`)

	// Namespace splitter (:: or \).
	rxNSSplit = regexp.MustCompile(`(?:::|\\)`)
)

// Source and document extension sets (subset of graphify detect.py).
var (
	codeExts = newExtSet(
		".go", ".py", ".java", ".js", ".ts", ".tsx", ".jsx", ".mjs",
		".rs", ".cpp", ".cc", ".cxx", ".c", ".h", ".cs", ".rb", ".php",
		".swift", ".kt", ".scala", ".ex", ".exs", ".dart", ".sql",
		".sh", ".bash", ".lua", ".zig",
	)
	docExts = newExtSet(".md", ".mdx", ".qmd", ".markdown", ".rst", ".txt")
	linkableExts = docExts
	citeableExts = func() map[string]bool {
		m := map[string]bool{}
		for k := range docExts   { m[k] = true }
		for k := range codeExts  { m[k] = true }
		return m
	}()
)

func newExtSet(exts ...string) map[string]bool {
	m := make(map[string]bool, len(exts))
	for _, e := range exts {
		m[e] = true
	}
	return m
}

// ── Entry point ───────────────────────────────────────────────────────────────

// ExtractMarkdown extracts nodes, edges and code-span mentions from a
// Markdown or RST file.
func ExtractMarkdown(path string) (*base.FileResult, error) {
	path = base.NormalizePath(path)
	raw, err := base.ReadSourceBytes(path)
	if err != nil {
		return nil, err
	}
	src := string(raw)
	if !utf8.ValidString(src) {
		src = strings.ToValidUTF8(src, "")
	}

	stem      := base.FileStem(path)
	fileNID   := base.MakeID(path)
	sourceDir := filepath.Dir(path)

	x := &mdExtractor{
		path:          path,
		stem:          stem,
		fileNID:       fileNID,
		sourceDir:     sourceDir,
		seenIDs:       map[string]struct{}{},
		seenEdge:      map[[3]string]struct{}{},
		seenMention:   map[string]struct{}{},
		linkedTargets: map[string]struct{}{},
		seenCitations: map[[2]string]struct{}{},
	}

	lines := strings.Split(src, "\n")

	// Pre-scan reference definitions (may appear after their uses).
	refDefs := scanRefDefs(lines)

	// Parse and strip YAML frontmatter.
	fmLines, bodyStart := splitFrontmatter(lines)
	frontmatter := parseFrontmatter(fmLines)

	// File (page) node.
	extra := map[string]any{"node_kind": "page"}
	if len(frontmatter) > 0 {
		extra["frontmatter"] = frontmatter
	}
	x.addNode(fileNID, filepath.Base(path), 1, "document", extra)

	// Walk lines.
	var headingStack []headingFrame
	var fence *fenceState

	for i, lineText := range lines {
		lineNum := i + 1

		// Skip fenced code blocks.
		if fence != nil {
			if fenceCloses(lineText, fence) {
				fence = nil
			}
			continue
		}
		if f := fenceOpen(lineText); f != nil {
			fence = f
			continue
		}

		// Inside frontmatter: scan links but not headings.
		if i < bodyStart {
			for _, raw := range extractLinks(lineText) {
				x.addLink(raw.dest, lineNum, fileNID, raw.wikilink)
			}
			for _, use := range extractRefLinkUses(lineText) {
				label := use.label
				if label == "" {
					label = use.text
				}
				if u, ok := refDefs[label]; ok {
					x.addLink(u, lineNum, fileNID, false)
				}
			}
			continue
		}

		// ATX heading.
		if hm := rxATXHeading.FindStringSubmatch(lineText); hm != nil {
			title := rxATXClosing.ReplaceAllString(strings.TrimSpace(hm[2]), "")
			if title != "" {
				level := len(hm[1])
				hNID := base.MakeID(stem, title)
				if _, taken := x.seenIDs[hNID]; taken {
					hNID = base.MakeID(stem, title, fmt.Sprintf("%d", lineNum))
				}
				x.addNode(hNID, title, lineNum, "document",
					map[string]any{"node_kind": "heading"})

				for len(headingStack) > 0 && headingStack[len(headingStack)-1].level >= level {
					headingStack = headingStack[:len(headingStack)-1]
				}
				parent := fileNID
				if len(headingStack) > 0 {
					parent = headingStack[len(headingStack)-1].nid
				}
				x.addEdge(parent, hNID, "contains", lineNum)
				headingStack = append(headingStack, headingFrame{level, hNID})

				// Links and spans in heading text.
				for _, raw := range extractLinks(title) {
					x.addLink(raw.dest, lineNum, hNID, raw.wikilink)
				}
				for _, use := range extractRefLinkUses(title) {
					label := use.label
					if label == "" {
						label = use.text
					}
					if u, ok := refDefs[label]; ok {
						x.addLink(u, lineNum, hNID, false)
					}
				}
				for _, span := range extractCodeSpans(title) {
					x.addMention(hNID, span, lineNum)
				}
				continue
			}
		}

		// Body: owner is innermost heading or page.
		owner := fileNID
		if len(headingStack) > 0 {
			owner = headingStack[len(headingStack)-1].nid
		}

		for _, raw := range extractLinks(lineText) {
			x.addLink(raw.dest, lineNum, owner, raw.wikilink)
		}
		for _, use := range extractRefLinkUses(lineText) {
			label := use.label
			if label == "" {
				label = use.text
			}
			if u, ok := refDefs[label]; ok {
				x.addLink(u, lineNum, owner, false)
			}
		}
		// Reference definition on a body line: add doc link (not code citation).
		if m := rxRefDef.FindStringSubmatch(lineText); m != nil {
			u := m[2]
			if u == "" { u = m[3] }
			if u != "" && !isCodeFileLink(u) {
				x.addLink(u, lineNum, fileNID, false)
			}
		}
		for _, span := range extractCodeSpans(lineText) {
			x.addMention(owner, span, lineNum)
		}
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

// ── Extractor state ───────────────────────────────────────────────────────────

type headingFrame struct {
	level int
	nid   string
}

type mdExtractor struct {
	path      string
	stem      string
	fileNID   string
	sourceDir string

	nodes    []*base.Node
	edges    []*base.Edge
	rawCalls []*base.RawCall

	seenIDs       map[string]struct{}
	seenEdge      map[[3]string]struct{}
	seenMention   map[string]struct{}
	linkedTargets map[string]struct{}
	seenCitations map[[2]string]struct{}
}

func (x *mdExtractor) addNode(nid, label string, ln int, fileType string, extra map[string]any) {
	if _, ok := x.seenIDs[nid]; ok {
		return
	}
	x.seenIDs[nid] = struct{}{}
	n := &base.Node{
		ID:             nid,
		Label:          label,
		FileType:       fileType,
		SourceFile:     x.path,
		SourceLocation: fmt.Sprintf("L%d", ln),
		Origin:         "ast",
	}
	if extra != nil {
		if n.Metadata == nil {
			n.Metadata = map[string]any{}
		}
		for k, v := range extra {
			n.Metadata[k] = v
		}
	}
	x.nodes = append(x.nodes, n)
}

func (x *mdExtractor) addEdge(src, tgt, relation string, ln int) {
	key := [3]string{src, tgt, relation}
	if _, ok := x.seenEdge[key]; ok {
		return
	}
	x.seenEdge[key] = struct{}{}
	x.edges = append(x.edges, &base.Edge{
		Source:         src,
		Target:         tgt,
		Relation:       relation,
		Confidence:     "EXTRACTED",
		SourceFile:     x.path,
		SourceLocation: fmt.Sprintf("L%d", ln),
		Weight:         1.0,
		Origin:         "ast",
	})
}

// ── Link handling ─────────────────────────────────────────────────────────────

func (x *mdExtractor) addLink(raw string, ln int, owner string, wikilink bool) {
	resolved := resolveLink(raw, x.sourceDir, wikilink)
	if resolved == "" {
		return
	}
	ext := strings.ToLower(filepath.Ext(resolved))

	// Source file → file citation raw call (provides section evidence for mentions).
	if codeExts[ext] && !linkableExts[ext] {
		rel, _ := filepath.Rel(x.sourceDir, resolved)
		rel = filepath.ToSlash(rel)
		key := [2]string{owner, rel}
		if _, ok := x.seenCitations[key]; ok {
			return
		}
		x.seenCitations[key] = struct{}{}
		x.rawCalls = append(x.rawCalls, &base.RawCall{
			CallerNID:      x.fileNID,
			Callee:         "",
			IsMemberCall:   false,
			Language:       "markdown",
			Context:        rel,
			ImportPath:     base.OptString(rel),
			SourceFile:     x.path,
			SourceLocation: fmt.Sprintf("L%d", ln),
		})
		return
	}

	if !linkableExts[ext] {
		return
	}

	// Document link → `references` edge via sourceless stub.
	tgtNID := base.MakeID(resolved)
	if tgtNID == x.fileNID {
		return
	}
	if _, ok := x.linkedTargets[tgtNID]; ok {
		return
	}
	x.linkedTargets[tgtNID] = struct{}{}

	if _, ok := x.seenIDs[tgtNID]; !ok {
		x.seenIDs[tgtNID] = struct{}{}
		// Check if the target actually exists on disk so we can set SourceFile.
		var srcFile string
		if _, err := os.Stat(resolved); err == nil {
			srcFile = resolved
		}
		x.nodes = append(x.nodes, &base.Node{
			ID:       tgtNID,
			Label:    filepath.Base(resolved),
			FileType: "document",
			SourceFile: srcFile,
		})
	}
	x.addEdge(x.fileNID, tgtNID, "references", ln)
}

// ── Mention handling ──────────────────────────────────────────────────────────

func (x *mdExtractor) addMention(ownerNID, span string, ln int) {
	span = strings.TrimSpace(span)
	if span == "" || strings.ContainsAny(span, " \t\n") {
		return
	}

	// Path-qualified: `src/auth/service.py::AuthService::login`.
	if pm := rxPathMention.FindStringSubmatch(span); pm != nil {
		citedFile   := pm[1]
		nameChain   := strings.Split(pm[2], "::")
		callee      := nameChain[len(nameChain)-1]
		qualifiers  := nameChain[:len(nameChain)-1]
		key := fmt.Sprintf("pq:%s:%s:%s", ownerNID, citedFile, strings.Join(nameChain, "::"))
		if _, ok := x.seenMention[key]; ok {
			return
		}
		x.seenMention[key] = struct{}{}
		rc := &base.RawCall{
			CallerNID:      ownerNID,
			Callee:         callee,
			IsMemberCall:   false,
			Language:       "markdown",
			Context:        span,
			ImportPath:     base.OptString(citedFile),
			SourceFile:     x.path,
			SourceLocation: fmt.Sprintf("L%d", ln),
		}
		if len(qualifiers) > 0 {
			rc.Receiver = base.OptString(strings.Join(qualifiers, "::"))
		}
		x.rawCalls = append(x.rawCalls, rc)
		return
	}

	// Source-file span: `src/models/order.go` — file citation, not symbol.
	if fm := rxFileSpan.FindStringSubmatch(span); fm != nil {
		ext := "." + strings.ToLower(fm[2])
		if codeExts[ext] {
			key := [2]string{ownerNID, span}
			if _, ok := x.seenCitations[key]; ok {
				return
			}
			x.seenCitations[key] = struct{}{}
			x.rawCalls = append(x.rawCalls, &base.RawCall{
				CallerNID:      x.fileNID,
				Callee:         "",
				Language:       "markdown",
				Context:        span,
				ImportPath:     base.OptString(span),
				SourceFile:     x.path,
				SourceLocation: fmt.Sprintf("L%d", ln),
			})
			return
		}
		if docExts[ext] {
			return // document name, not a symbol mention
		}
	}

	// Namespace/member chain: `App\Services\UserService` or `Mailer::send()`.
	if rxNSMention.MatchString(span) {
		body  := strings.TrimSuffix(span, "()")
		parts := rxNSSplit.Split(body, -1)
		if len(parts) < 2 {
			return
		}
		callee     := parts[len(parts)-1]
		qualifiers := parts[:len(parts)-1]
		key := fmt.Sprintf("ns:%s:%s", ownerNID, span)
		if _, ok := x.seenMention[key]; ok {
			return
		}
		x.seenMention[key] = struct{}{}
		x.rawCalls = append(x.rawCalls, &base.RawCall{
			CallerNID:      ownerNID,
			Callee:         callee,
			IsMemberCall:   false,
			Language:       "markdown",
			Context:        span,
			Receiver:       base.OptString(strings.Join(qualifiers, "::")),
			SourceFile:     x.path,
			SourceLocation: fmt.Sprintf("L%d", ln),
		})
		return
	}

	// Bare/dotted: `Widget`, `render()`, `pkg.Widget`.
	if bm := rxBareMention.FindStringSubmatch(span); bm != nil {
		callee := bm[1]
		var qualifiers []string
		if strings.Contains(span, ".") {
			parts      := strings.Split(strings.TrimSuffix(span, "()"), ".")
			qualifiers  = parts[:len(parts)-1]
			// Skip if qualifier is a doc/file extension.
			if len(qualifiers) == 1 {
				ext := "." + strings.ToLower(qualifiers[0])
				if docExts[ext] || codeExts[ext] {
					return
				}
			}
		}
		key := fmt.Sprintf("bare:%s:%s:%s", ownerNID, strings.Join(qualifiers, "."), callee)
		if _, ok := x.seenMention[key]; ok {
			return
		}
		x.seenMention[key] = struct{}{}
		rc := &base.RawCall{
			CallerNID:      ownerNID,
			Callee:         callee,
			IsMemberCall:   false,
			Language:       "markdown",
			Context:        span,
			SourceFile:     x.path,
			SourceLocation: fmt.Sprintf("L%d", ln),
		}
		if len(qualifiers) > 0 {
			rc.Receiver = base.OptString(strings.Join(qualifiers, "."))
		}
		x.rawCalls = append(x.rawCalls, rc)
	}
}

// ── Link extraction (manual scanners, RE2-safe) ───────────────────────────────

type linkResult struct {
	dest     string
	wikilink bool
}

type refLinkUse struct {
	text, label string
}

// extractLinks finds inline [text](dest) links and [[wikilinks]] on a line.
// Excludes image links (preceding !). No lookbehind available in RE2, so we
// scan manually.
func extractLinks(line string) []linkResult {
	var out []linkResult
	out = append(out, extractInlineLinks(line)...)
	out = append(out, extractWikilinks(line)...)
	return out
}

// extractInlineLinks scans for [text](dest), skipping ![ image links.
func extractInlineLinks(line string) []linkResult {
	var out []linkResult
	i := 0
	for i < len(line) {
		// Find '[' that is not preceded by '!'.
		idx := strings.IndexByte(line[i:], '[')
		if idx < 0 {
			break
		}
		pos := i + idx
		if pos > 0 && line[pos-1] == '!' {
			i = pos + 1
			continue
		}
		// Find matching ']'.
		closeB := strings.IndexByte(line[pos+1:], ']')
		if closeB < 0 {
			break
		}
		afterClose := pos + 1 + closeB + 1
		if afterClose >= len(line) || line[afterClose] != '(' {
			i = afterClose
			continue
		}
		// Find matching ')'.
		openP := afterClose
		closeP := findMatchingParen(line, openP+1)
		if closeP < 0 {
			i = openP + 1
			continue
		}
		dest := strings.TrimSpace(line[openP+1 : closeP])
		// Strip title: "...", '...', (...).
		dest = stripLinkTitle(dest)
		dest = strings.TrimSpace(dest)
		// Strip angle brackets.
		if strings.HasPrefix(dest, "<") && strings.HasSuffix(dest, ">") {
			dest = dest[1 : len(dest)-1]
		}
		if dest != "" {
			out = append(out, linkResult{dest: dest})
		}
		i = closeP + 1
	}
	return out
}

// findMatchingParen finds the closing ')' for an opening at start, handling nesting.
func findMatchingParen(s string, start int) int {
	depth := 1
	for i := start; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// stripLinkTitle removes a trailing title from a link destination:
// `/path "title"` → `/path`, `/path 'title'` → `/path`.
func stripLinkTitle(s string) string {
	for _, q := range []string{`"`, `'`} {
		idx := strings.LastIndex(s, q)
		if idx <= 0 {
			continue
		}
		before := strings.TrimSpace(s[:idx])
		if strings.HasSuffix(before, q) {
			continue
		}
		first := strings.Index(s, q)
		if first > 0 && first != idx {
			return strings.TrimSpace(s[:first])
		}
	}
	return s
}

// extractWikilinks scans for [[target]] or [[target|alias]] or [[target#section]].
// Skips image wikilinks (![[).
func extractWikilinks(line string) []linkResult {
	var out []linkResult
	i := 0
	for i < len(line)-3 {
		idx := strings.Index(line[i:], "[[")
		if idx < 0 {
			break
		}
		pos := i + idx
		if pos > 0 && line[pos-1] == '!' {
			i = pos + 2
			continue
		}
		close := strings.Index(line[pos+2:], "]]")
		if close < 0 {
			break
		}
		inner := line[pos+2 : pos+2+close]
		// Strip alias and anchor.
		if idx2 := strings.IndexByte(inner, '|'); idx2 >= 0 {
			inner = inner[:idx2]
		}
		if idx2 := strings.IndexByte(inner, '#'); idx2 >= 0 {
			inner = inner[:idx2]
		}
		inner = strings.TrimSpace(inner)
		if inner != "" {
			out = append(out, linkResult{dest: inner, wikilink: true})
		}
		i = pos + 2 + close + 2
	}
	return out
}

// extractRefLinkUses scans for reference-style link uses: [text][label] or [label][].
func extractRefLinkUses(line string) []refLinkUse {
	var out []refLinkUse
	i := 0
	for i < len(line) {
		idx := strings.IndexByte(line[i:], '[')
		if idx < 0 {
			break
		}
		pos := i + idx
		if pos > 0 && line[pos-1] == '!' {
			i = pos + 1
			continue
		}
		closeB := strings.IndexByte(line[pos+1:], ']')
		if closeB < 0 {
			break
		}
		text     := line[pos+1 : pos+1+closeB]
		afterB   := pos + 1 + closeB + 1
		if afterB >= len(line) || line[afterB] != '[' {
			i = afterB
			continue
		}
		closeB2 := strings.IndexByte(line[afterB+1:], ']')
		if closeB2 < 0 {
			i = afterB + 1
			continue
		}
		label := line[afterB+1 : afterB+1+closeB2]
		// Skip inline links: [text](...) has '(' not '['.
		out = append(out, refLinkUse{text: text, label: label})
		i = afterB + 1 + closeB2 + 1
	}
	return out
}

// extractCodeSpans finds all backtick-delimited inline code spans on a line,
// following CommonMark rules (variable-length backtick runs).
func extractCodeSpans(line string) []string {
	var out []string
	i := 0
	for i < len(line) {
		// Find opening backtick run.
		if line[i] != '`' {
			i++
			continue
		}
		start := i
		for i < len(line) && line[i] == '`' {
			i++
		}
		runLen := i - start
		// Find matching closing run of same length (not more, not less).
		for j := i; j < len(line); {
			if line[j] != '`' {
				j++
				continue
			}
			closeStart := j
			for j < len(line) && line[j] == '`' {
				j++
			}
			if j-closeStart == runLen {
				content := line[i:closeStart]
				// Collapse internal whitespace per CommonMark.
				content = strings.TrimSpace(content)
				if content != "" {
					out = append(out, content)
				}
				i = j
				break
			}
		}
	}
	return out
}

// ── Link resolution ───────────────────────────────────────────────────────────

// resolveLink resolves a raw link destination to an absolute path, or returns
// "" for external URLs, anchors, or non-linkable files.
func resolveLink(raw, sourceDir string, wikilink bool) string {
	target := strings.TrimSpace(raw)
	if target == "" {
		return ""
	}
	// Drop anchor and query.
	if idx := strings.IndexByte(target, '#'); idx >= 0 {
		target = target[:idx]
	}
	if idx := strings.IndexByte(target, '?'); idx >= 0 {
		target = target[:idx]
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return ""
	}
	if isExternal(target) {
		return ""
	}
	if !wikilink {
		if decoded, err := url.PathUnescape(target); err == nil {
			target = decoded
		}
		if isExternal(target) {
			return ""
		}
	}

	ext := strings.ToLower(filepath.Ext(target))
	if ext == "" {
		target += ".md"
		ext = ".md"
	}
	if !citeableExts[ext] {
		if !wikilink {
			return ""
		}
		// Wikilink: try with .md appended.
		candidate := filepath.Join(sourceDir, target+".md")
		if _, err := os.Stat(candidate); err == nil {
			return filepath.Clean(candidate)
		}
		return ""
	}

	resolved := target
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(sourceDir, resolved)
	}
	return filepath.Clean(resolved)
}

func isExternal(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(s, "://") ||
		strings.HasPrefix(low, "mailto:") ||
		strings.HasPrefix(low, "tel:") ||
		strings.HasPrefix(s, "//") ||
		strings.HasPrefix(low, "data:")
}

func isCodeFileLink(raw string) bool {
	ext := strings.ToLower(filepath.Ext(raw))
	return codeExts[ext] && !linkableExts[ext]
}

// ── Fenced code block helpers ─────────────────────────────────────────────────

type fenceState struct{ char byte; length int }

func fenceOpen(line string) *fenceState {
	m := rxFence.FindStringSubmatch(line)
	if m == nil {
		return nil
	}
	run, rest := m[1], m[2]
	if run[0] == '`' && strings.ContainsRune(rest, '`') {
		return nil // info string contains backtick → inline code, not a fence
	}
	return &fenceState{run[0], len(run)}
}

func fenceCloses(line string, f *fenceState) bool {
	m := rxFence.FindStringSubmatch(line)
	if m == nil {
		return false
	}
	run, rest := m[1], m[2]
	return run[0] == f.char && len(run) >= f.length && strings.TrimSpace(rest) == ""
}

// ── Frontmatter helpers ───────────────────────────────────────────────────────

func splitFrontmatter(lines []string) ([]string, int) {
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return nil, 0
	}
	limit := len(lines)
	if limit > 201 {
		limit = 201
	}
	for i := 1; i < limit; i++ {
		s := strings.TrimSpace(lines[i])
		if s == "---" || s == "..." {
			return lines[1:i], i + 1
		}
	}
	return nil, 0
}

func parseFrontmatter(fmLines []string) map[string]any {
	out := map[string]any{}
	for _, raw := range fmLines {
		if raw == "" || raw[0] == ' ' || raw[0] == '\t' {
			continue
		}
		m := rxFMScalar.FindStringSubmatch(strings.TrimSpace(raw))
		if m == nil {
			continue
		}
		key   := strings.TrimSpace(m[1])
		value := strings.Trim(strings.TrimSpace(m[2]), `'"`)
		if value != "" {
			out[key] = value
		}
	}
	return out
}

// ── Reference definition pre-scan ────────────────────────────────────────────

func scanRefDefs(lines []string) map[string]string {
	out := map[string]string{}
	inFence := false
	for _, line := range lines {
		stripped := strings.TrimSpace(line)
		if strings.HasPrefix(stripped, "```") || strings.HasPrefix(stripped, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		m := rxRefDef.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		label := m[1]
		u := m[2]
		if u == "" {
			u = m[3]
		}
		if u != "" {
			out[label] = u
		}
	}
	return out
}
