// Package sql extracts tables, views, functions, procedures, triggers and
// indexes from SQL files and links them into the funcscan code graph.
//
// Implementation note: tree-sitter-sql (DerekStride/tree-sitter-sql) does not
// ship a pre-compiled parser.c in its Go module, so CGo compilation is not
// possible without a separate build step. This extractor therefore uses
// regex-based scanning — the same approach graphify uses in its SQL recovery
// path, which intentionally covers every dialect (T-SQL, PL/pgSQL, MySQL,
// SQLite, Oracle, Firebird) where the grammar rejects dialect-specific syntax.
//
// Cross-file linking works through the shared stub-rewriting pass: a table
// stub with label "users" is collapsed onto any code-side node with the same
// normalized id (e.g. a Python class `User`, a Go struct `Users`), so SQL
// and code layers connect without explicit annotations.
package sql

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/notrobot1/funcscan2/extractors/base"
)

// ── DDL patterns ──────────────────────────────────────────────────────────────
//
// Each pattern mirrors graphify's equivalents in sql.py.
// Delimited identifiers: "name", [name], `name` (MySQL).

const identPart = `(?:"(?:[^"\n]|"")*"|` + "`(?:[^`\n]|``)*`" + `|\[(?:[^\]\n]|\]\])*\]|[\w$]+)`
const qualIdent = identPart + `(?:\s*\.\s*` + identPart + `)*`

var (
	// CREATE [OR REPLACE | OR ALTER] [EDITIONABLE] TABLE [IF NOT EXISTS] name
	rxCreateTable = regexp.MustCompile(
		`(?i)\bCREATE\s+(?:OR\s+(?:REPLACE|ALTER)\s+)?(?:(?:NON)?EDITIONABLE\s+)?` +
			`(?:TEMPORARY\s+|TEMP\s+)?TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?` +
			`(` + qualIdent + `)`)

	// CREATE [OR REPLACE] VIEW
	rxCreateView = regexp.MustCompile(
		`(?i)\bCREATE\s+(?:OR\s+(?:REPLACE|ALTER)\s+)?` +
			`(?:RECURSIVE\s+)?(?:MATERIALIZED\s+)?VIEW\s+(?:IF\s+NOT\s+EXISTS\s+)?` +
			`(` + qualIdent + `)`)

	// CREATE [OR REPLACE | OR ALTER] [EDITIONABLE] FUNCTION/PROC[EDURE]
	rxCreateRoutine = regexp.MustCompile(
		`(?i)\bCREATE\s+(?:OR\s+(?:REPLACE|ALTER)\s+)?(?:(?:NON)?EDITIONABLE\s+)?` +
			`(?:FUNCTION|PROC(?:EDURE)?)\s+(?:IF\s+NOT\s+EXISTS\s+)?` +
			`(` + qualIdent + `)`)

	// CREATE [OR REPLACE | OR ALTER] [EDITIONABLE] TRIGGER name ... ON table
	rxCreateTrigger = regexp.MustCompile(
		`(?i)\bCREATE\s+(?:OR\s+(?:REPLACE|ALTER)\s+)?(?:(?:NON)?EDITIONABLE\s+)?TRIGGER\s+` +
			`(?:IF\s+NOT\s+EXISTS\s+)?` +
			`(` + qualIdent + `)` +
			`[\s\S]*?\bON\s+(` + qualIdent + `)`)

	// EXECUTE FUNCTION/PROCEDURE name inside a CREATE TRIGGER statement.
	rxExecuteFunc = regexp.MustCompile(
		`(?i)\bEXECUTE\s+(?:FUNCTION|PROCEDURE)\s+(` + qualIdent + `)`)

	// CREATE [UNIQUE] INDEX [CONCURRENTLY] [IF NOT EXISTS] name ON table
	rxCreateIndex = regexp.MustCompile(
		`(?i)\bCREATE\s+(?:UNIQUE\s+)?INDEX\s+(?:CONCURRENTLY\s+)?(?:IF\s+NOT\s+EXISTS\s+)?` +
			`(` + identPart + `)` +
			`\s+ON\s+(` + qualIdent + `)`)

	// REFERENCES table_name inside column definitions or ALTER TABLE ... ADD FK.
	rxReferences = regexp.MustCompile(
		`(?i)\bREFERENCES\s+(` + qualIdent + `)`)

	// FROM / JOIN table references inside routine/view bodies.
	// Excludes subqueries opened by '(' immediately after the keyword.
	rxFromJoin = regexp.MustCompile(
		`(?i)\b(?:FROM|JOIN|INNER\s+JOIN|LEFT\s+(?:OUTER\s+)?JOIN|RIGHT\s+(?:OUTER\s+)?JOIN|` +
			`FULL\s+(?:OUTER\s+)?JOIN|CROSS\s+JOIN)\s+(` + qualIdent + `)`)

	// INSERT INTO / UPDATE / DELETE FROM targets.
	rxWriteTo = regexp.MustCompile(
		`(?i)\b(?:INSERT\s+(?:OR\s+\w+\s+)?INTO|UPDATE|DELETE\s+FROM)\s+(` + qualIdent + `)`)

	// ALTER TABLE name ADD ... REFERENCES other — FK via ALTER.
	rxAlterTable = regexp.MustCompile(
		`(?i)\bALTER\s+TABLE\s+(?:IF\s+EXISTS\s+)?(` + qualIdent + `)`)

	// T-SQL GO batch separator (not SQL — same length replacement).
	rxGoBatch = regexp.MustCompile(`(?m)^\s*GO\s*$`)

	// Comments and string literals to mask before regex scanning.
	rxLineComment  = regexp.MustCompile(`--[^\n]*`)
	rxBlockComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	rxSingleQuote  = regexp.MustCompile(`'(?:[^']|'')*'`)
	// Dollar-quoting: handled by maskSQL's scanDollarQuotes, not a precompiled regex.
	rxDollarQuoteTag = regexp.MustCompile(`\$([^$\s]*)\$`)
)

// ── Extractor ─────────────────────────────────────────────────────────────────

type sqlExtractor struct {
	source  string // masked (comments/strings blanked)
	raw     string // original for display
	strPath string
	stem    string
	fileNID string

	nodes    []*base.Node
	edges    []*base.Edge
	seenIDs  map[string]struct{}
	seenEdge map[[3]string]struct{}

	tableNIDs   map[string]string // normName → nid
	routineNIDs map[string]string // normName → nid
}

// ExtractSQL extracts tables, views, routines, triggers and indexes from a
// .sql file using regex scanning (dialect-agnostic).
func ExtractSQL(path string) (*base.FileResult, error) {
	path = base.NormalizePath(path)
	raw, err := base.ReadSourceBytes(path)
	if err != nil {
		return nil, err
	}

	src := string(raw)
	// Replace T-SQL GO batch separators with ';' (same length → offsets preserved).
	src = rxGoBatch.ReplaceAllStringFunc(src, func(s string) string {
		return strings.Repeat(" ", len(s)-1) + ";"
	})
	masked := maskSQL(src)

	stem := base.FileStem(path)
	x := &sqlExtractor{
		source:      masked,
		raw:         src,
		strPath:     path,
		stem:        stem,
		seenIDs:     map[string]struct{}{},
		seenEdge:    map[[3]string]struct{}{},
		tableNIDs:   map[string]string{},
		routineNIDs: map[string]string{},
	}
	x.fileNID = base.MakeID(path)
	x.addFileNode(filepath.Base(path))

	x.scan()

	return &base.FileResult{
		Nodes:    x.nodes,
		Edges:    x.edges,
		RawCalls: []*base.RawCall{},
	}, nil
}

// scan runs all DDL patterns over the masked source in document order.
func (x *sqlExtractor) scan() {
	// Collect all DDL statement boundaries to attribute FROM/JOIN/writes to the
	// correct owning routine or view.
	type stmt struct {
		kind   string // "table","view","routine","trigger","index","alter"
		name   string
		nid    string
		start  int
		end    int
		onTable string // for trigger
		execFunc string // for trigger
	}
	var stmts []stmt

	src := x.source

	// ── CREATE TABLE ─────────────────────────────────────────────────────────
	for _, m := range rxCreateTable.FindAllStringSubmatchIndex(src, -1) {
		name := cleanIdent(src[m[2]:m[3]])
		if name == "" {
			continue
		}
		nid := x.addTableNode(name, lineOf(src, m[0]))
		end := statementEnd(src, m[0])
		stmts = append(stmts, stmt{"table", name, nid, m[0], end, "", ""})

		// REFERENCES inside this CREATE TABLE span.
		span := src[m[0]:end]
		for _, ref := range rxReferences.FindAllStringSubmatch(span, -1) {
			refName := cleanIdent(ref[1])
			if refName != "" && !strings.EqualFold(refName, name) {
				refNID := x.refStub(refName)
				x.addEdge(nid, refNID, "references", lineOf(src, m[0]))
			}
		}
	}

	// ── CREATE VIEW ──────────────────────────────────────────────────────────
	for _, m := range rxCreateView.FindAllStringSubmatchIndex(src, -1) {
		name := cleanIdent(src[m[2]:m[3]])
		if name == "" {
			continue
		}
		nid := x.addTableNode(name, lineOf(src, m[0]))
		end := statementEnd(src, m[0])
		stmts = append(stmts, stmt{"view", name, nid, m[0], end, "", ""})
	}

	// ── CREATE FUNCTION / PROCEDURE ──────────────────────────────────────────
	for _, m := range rxCreateRoutine.FindAllStringSubmatchIndex(src, -1) {
		name := cleanIdent(src[m[2]:m[3]])
		if name == "" {
			continue
		}
		nid := x.addRoutineNode(name, lineOf(src, m[0]))
		end := statementEnd(src, m[0])
		stmts = append(stmts, stmt{"routine", name, nid, m[0], end, "", ""})
	}

	// ── CREATE TRIGGER ───────────────────────────────────────────────────────
	for _, m := range rxCreateTrigger.FindAllStringSubmatchIndex(src, -1) {
		trigName := cleanIdent(src[m[2]:m[3]])
		tblName := cleanIdent(src[m[4]:m[5]])
		if trigName == "" {
			continue
		}
		nid := x.addTriggerNode(trigName, lineOf(src, m[0]))
		end := statementEnd(src, m[0])
		// EXECUTE FUNCTION inside the trigger statement.
		execFn := ""
		if em := rxExecuteFunc.FindStringSubmatch(src[m[0]:end]); em != nil {
			execFn = cleanIdent(em[1])
		}
		stmts = append(stmts, stmt{"trigger", trigName, nid, m[0], end, tblName, execFn})
	}

	// ── CREATE INDEX ─────────────────────────────────────────────────────────
	for _, m := range rxCreateIndex.FindAllStringSubmatchIndex(src, -1) {
		idxName := cleanIdent(src[m[2]:m[3]])
		tblName := cleanIdent(src[m[4]:m[5]])
		if idxName == "" {
			continue
		}
		nid := x.addIndexNode(idxName, lineOf(src, m[0]))
		if tblName != "" {
			tblNID := x.tableNIDOrStub(tblName)
			x.addEdge(nid, tblNID, "indexes", lineOf(src, m[0]))
		}
	}

	// ── ALTER TABLE … REFERENCES ──────────────────────────────────────────────
	for _, m := range rxAlterTable.FindAllStringSubmatchIndex(src, -1) {
		tblName := cleanIdent(src[m[2]:m[3]])
		if tblName == "" {
			continue
		}
		srcNID := x.tableNIDOrStub(tblName)
		end := statementEnd(src, m[0])
		for _, ref := range rxReferences.FindAllStringSubmatch(src[m[0]:end], -1) {
			refName := cleanIdent(ref[1])
			if refName != "" && !strings.EqualFold(refName, tblName) {
				refNID := x.refStub(refName)
				x.addEdge(srcNID, refNID, "references", lineOf(src, m[0]))
			}
		}
	}

	// ── Second pass: FROM/JOIN and writes inside view/routine bodies ──────────
	for _, st := range stmts {
		switch st.kind {
		case "trigger":
			// links: trigger → table, trigger → execute function
			if st.onTable != "" {
				tblNID := x.tableNIDOrStub(st.onTable)
				x.addEdge(st.nid, tblNID, "triggers", lineOf(src, st.start))
			}
			if st.execFunc != "" {
				if rNID, ok := x.routineNIDs[normIdent(st.execFunc)]; ok {
					x.addEdge(st.nid, rNID, "executes", lineOf(src, st.start))
				}
			}
		case "view", "routine":
			span := ""
			if st.end > st.start && st.end <= len(src) {
				span = src[st.start:st.end]
			}
			// FROM/JOIN → reads_from
			for _, m := range rxFromJoin.FindAllStringSubmatch(span, -1) {
				refName := cleanIdent(m[1])
				if refName == "" || isSubquery(m[1]) {
					continue
				}
				refNID := x.tableNIDOrStub(refName)
				if refNID != st.nid {
					x.addEdge(st.nid, refNID, "reads_from", lineOf(src, st.start))
				}
			}
			// INSERT INTO/UPDATE/DELETE FROM → writes_to
			for _, m := range rxWriteTo.FindAllStringSubmatch(span, -1) {
				refName := cleanIdent(m[1])
				if refName == "" {
					continue
				}
				refNID := x.tableNIDOrStub(refName)
				if refNID != st.nid {
					x.addEdge(st.nid, refNID, "writes_to", lineOf(src, st.start))
				}
			}
		}
	}
}

// ── SQL masking ───────────────────────────────────────────────────────────────

// maskSQL blanks comment spans and string literals while preserving delimited
// identifiers ("name", [name], `name`) verbatim. Newlines are always kept so
// line numbers remain valid. Mirrors graphify's _scan_sql logic.
func maskSQL(src string) string {
	src = maskDollarQuotes(src)
	src = rxBlockComment.ReplaceAllStringFunc(src, blankKeepNewlines)
	src = rxLineComment.ReplaceAllStringFunc(src, blankKeepNewlines)
	src = rxSingleQuote.ReplaceAllStringFunc(src, blankKeepNewlines)
	return src
}

// maskDollarQuotes blanks PostgreSQL dollar-quoted strings ($$...$$,
// $tag$...$tag$). Go's regexp package does not support backreferences, so
// we scan character by character.
func maskDollarQuotes(src string) string {
	out := []byte(src)
	i := 0
	n := len(src)
	for i < n {
		if src[i] != '$' {
			i++
			continue
		}
		// Find the closing $ of the opening tag.
		j := i + 1
		for j < n && src[j] != '$' && src[j] != '\n' {
			j++
		}
		if j >= n || src[j] != '$' {
			i++
			continue
		}
		tag := src[i : j+1] // e.g. "$$" or "$body$"
		// Find the matching closing tag.
		rest := j + 1
		closeIdx := strings.Index(src[rest:], tag)
		if closeIdx < 0 {
			break // unclosed — leave as-is
		}
		end := rest + closeIdx + len(tag)
		for k := i; k < end; k++ {
			if out[k] != '\n' {
				out[k] = ' '
			}
		}
		i = end
	}
	return string(out)
}

func blankKeepNewlines(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, c := range s {
		if c == '\n' {
			b.WriteRune('\n')
		} else {
			b.WriteByte(' ')
		}
	}
	return b.String()
}

// ── Node / edge helpers ───────────────────────────────────────────────────────

func (x *sqlExtractor) addFileNode(label string) {
	x.nodes = append(x.nodes, &base.Node{
		ID:         x.fileNID,
		Label:      label,
		FileType:   "code",
		SourceFile: x.strPath,
		Origin:     "ast",
	})
	x.seenIDs[x.fileNID] = struct{}{}
}

func (x *sqlExtractor) addTableNode(name string, ln int) string {
	nid := base.MakeID(x.stem, name)
	if _, ok := x.seenIDs[nid]; !ok {
		x.seenIDs[nid] = struct{}{}
		x.nodes = append(x.nodes, &base.Node{
			ID:             nid,
			Label:          cleanIdent(name),
			FileType:       "code",
			SourceFile:     x.strPath,
			SourceLocation: fmt.Sprintf("L%d", ln),
			Origin:         "ast",
		})
		x.addEdge(x.fileNID, nid, "contains", ln)
	}
	x.tableNIDs[normIdent(name)] = nid
	return nid
}

func (x *sqlExtractor) addRoutineNode(name string, ln int) string {
	nid := base.MakeID(x.stem, name)
	label := cleanIdent(name) + "()"
	if _, ok := x.seenIDs[nid]; !ok {
		x.seenIDs[nid] = struct{}{}
		x.nodes = append(x.nodes, &base.Node{
			ID:             nid,
			Label:          label,
			FileType:       "code",
			SourceFile:     x.strPath,
			SourceLocation: fmt.Sprintf("L%d", ln),
			Callable:       true,
			Origin:         "ast",
		})
		x.addEdge(x.fileNID, nid, "contains", ln)
	}
	x.routineNIDs[normIdent(name)] = nid
	return nid
}

func (x *sqlExtractor) addTriggerNode(name string, ln int) string {
	nid := base.MakeID(x.stem, name)
	if _, ok := x.seenIDs[nid]; !ok {
		x.seenIDs[nid] = struct{}{}
		x.nodes = append(x.nodes, &base.Node{
			ID:             nid,
			Label:          cleanIdent(name),
			FileType:       "code",
			SourceFile:     x.strPath,
			SourceLocation: fmt.Sprintf("L%d", ln),
			Origin:         "ast",
		})
		x.addEdge(x.fileNID, nid, "contains", ln)
	}
	return nid
}

func (x *sqlExtractor) addIndexNode(name string, ln int) string {
	nid := base.MakeID(x.stem, name)
	if _, ok := x.seenIDs[nid]; !ok {
		x.seenIDs[nid] = struct{}{}
		x.nodes = append(x.nodes, &base.Node{
			ID:             nid,
			Label:          cleanIdent(name),
			FileType:       "code",
			SourceFile:     x.strPath,
			SourceLocation: fmt.Sprintf("L%d", ln),
			Origin:         "ast",
		})
		x.addEdge(x.fileNID, nid, "contains", ln)
	}
	return nid
}

// refStub creates a sourceless stub for a cross-file reference. The stub is
// later rewired by the shared pass onto any real node with the same label.
func (x *sqlExtractor) refStub(name string) string {
	nid := base.MakeID(name)
	if nid == "" {
		return nid
	}
	if _, ok := x.seenIDs[nid]; !ok {
		x.seenIDs[nid] = struct{}{}
		x.nodes = append(x.nodes, &base.Node{
			ID:       nid,
			Label:    cleanIdent(name),
			FileType: "code",
			// SourceFile = "" → sourceless stub → stub rewire pass
		})
	}
	return nid
}

// tableNIDOrStub returns the nid for a table defined in this file, or a
// sourceless stub if it is defined elsewhere.
func (x *sqlExtractor) tableNIDOrStub(name string) string {
	if nid, ok := x.tableNIDs[normIdent(name)]; ok {
		return nid
	}
	return x.refStub(name)
}

func (x *sqlExtractor) addEdge(src, tgt, relation string, ln int) {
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
		SourceFile:     x.strPath,
		SourceLocation: loc,
		Weight:         1.0,
		Origin:         "ast",
	})
}

// ── Utilities ─────────────────────────────────────────────────────────────────

// cleanIdent strips quoting characters and returns the unqualified tail of a
// possibly-qualified identifier (`public.users` → `users`, `[dbo].[fn]` → `fn`).
func cleanIdent(s string) string {
	s = strings.TrimSpace(s)
	// Take the last segment of a qualified name.
	for _, sep := range []string{".", "::"} {
		if idx := strings.LastIndex(s, sep); idx >= 0 {
			s = strings.TrimSpace(s[idx+len(sep):])
		}
	}
	// Strip delimiters.
	s = strings.Trim(s, `"`)
	s = strings.Trim(s, "`")
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		s = s[1 : len(s)-1]
		s = strings.ReplaceAll(s, "]]", "]")
	}
	return s
}

// normIdent casefolds and strips quotes for map lookup.
func normIdent(s string) string {
	return strings.ToLower(cleanIdent(s))
}

// isSubquery reports whether the matched "table" token is actually a subquery
// started by '(' (which the regex cannot exclude on its own).
func isSubquery(s string) bool {
	return strings.HasPrefix(strings.TrimSpace(s), "(")
}

// lineOf returns the 1-based line number of offset pos in src.
func lineOf(src string, pos int) int {
	if pos >= len(src) {
		pos = len(src) - 1
	}
	return strings.Count(src[:pos], "\n") + 1
}

// statementEnd returns the position just past the next ';' after pos, or
// len(src) when there is no terminator (e.g. the last statement in a file).
func statementEnd(src string, pos int) int {
	idx := strings.Index(src[pos:], ";")
	if idx < 0 {
		return len(src)
	}
	return pos + idx + 1
}
