package php

import (
	"strings"

	"github.com/notrobot1/funcscan2/extractors/base"
)

func skipCall(rc *base.RawCall) bool {
	return phpLanguageConstructs.has(strings.ToLower(rc.Callee))
}

func filterCallCandidates(c *base.Corpus, rc *base.RawCall, candidates []string) ([]string, bool) {
	if len(candidates) <= 1 {
		return candidates, false
	}
	callerDir := dirOf(rc.SourceFile)
	var sameDir []string
	for _, cid := range candidates {
		if n := nodeByID(c, cid); n != nil && dirOf(n.SourceFile) == callerDir {
			sameDir = append(sameDir, cid)
		}
	}
	if len(sameDir) == 1 {
		return sameDir, false
	}
	return candidates, false
}

// resolveMemberCalls binds $this->method() and typed-receiver calls.
func resolveMemberCalls(c *base.Corpus) {
	type methodKey struct{ ownerNID, label string }

	ownerOf := map[string]string{}
	for _, e := range c.Edges {
		if e.Relation == "method" {
			ownerOf[e.Target] = e.Source
		}
	}

	classNIDsByLabel := map[string][]string{}
	for _, n := range c.Nodes {
		if n.CallableClass && isPhpFile(n.SourceFile) {
			classNIDsByLabel[strings.ToLower(n.Label)] = append(
				classNIDsByLabel[strings.ToLower(n.Label)], n.ID,
			)
		}
	}

	methodIndex := map[methodKey][]string{}
	for _, n := range c.Nodes {
		if !n.Callable || n.CallableClass {
			continue
		}
		owner := ownerOf[n.ID]
		if owner == "" {
			continue
		}
		bare := strings.ToLower(bareMethodName(n.Label))
		if bare == "" {
			continue
		}
		methodIndex[methodKey{owner, bare}] = append(methodIndex[methodKey{owner, bare}], n.ID)
	}

	supertypes := map[string][]string{}
	for _, e := range c.Edges {
		if e.Relation == "inherits" || e.Relation == "implements" || e.Relation == "mixes_in" {
			supertypes[e.Source] = append(supertypes[e.Source], e.Target)
		}
	}

	fieldTypes := map[string]map[string]string{}
	for _, n := range c.Nodes {
		for classNID, fields := range n.GoFields {
			if fieldTypes[classNID] == nil {
				fieldTypes[classNID] = map[string]string{}
			}
			for f, t := range fields {
				fieldTypes[classNID][f] = t
			}
		}
	}

	existing := map[[2]string]bool{}
	for _, e := range c.Edges {
		existing[[2]string{e.Source, e.Target}] = true
	}

	lookupMethod := func(classNID, methodName string, visited map[string]bool) string {
		queue := []string{classNID}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if visited[cur] {
				continue
			}
			visited[cur] = true
			hits := methodIndex[methodKey{cur, strings.ToLower(methodName)}]
			if len(hits) == 1 {
				return hits[0]
			}
			queue = append(queue, supertypes[cur]...)
		}
		return ""
	}

	emit := func(callerNID, targetNID, sourceFile, sourceLoc string, score float64) {
		pair := [2]string{callerNID, targetNID}
		if existing[pair] {
			return
		}
		existing[pair] = true
		confidence := "INFERRED"
		if score >= 1.0 {
			confidence = "EXTRACTED"
		}
		c.Edges = append(c.Edges, &base.Edge{
			Source:          callerNID,
			Target:          targetNID,
			Relation:        "calls",
			Context:         "call",
			Confidence:      confidence,
			ConfidenceScore: score,
			SourceFile:      sourceFile,
			SourceLocation:  sourceLoc,
			Weight:          1.0,
		})
	}

	for _, rc := range c.RawCalls {
		if !rc.IsMemberCall || !isPhpFile(rc.SourceFile) {
			continue
		}

		if typeName := string(rc.ReceiverType); typeName != "" {
			for _, classNID := range classNIDsByLabel[strings.ToLower(typeName)] {
				targetNID := lookupMethod(classNID, rc.Callee, map[string]bool{})
				if targetNID == "" {
					continue
				}
				score := 0.85
				if rc.ReceiverBound {
					score = 1.0
				}
				emit(rc.CallerNID, targetNID, rc.SourceFile, rc.SourceLocation, score)
			}
			continue
		}

		if fieldName := string(rc.MemberReceiver); fieldName != "" {
			callerOwner := ownerOf[rc.CallerNID]
			if callerOwner == "" {
				continue
			}
			attrFields := fieldTypes[callerOwner]
			typeName := attrFields[fieldName]
			if typeName == "" {
				continue
			}
			for _, classNID := range classNIDsByLabel[strings.ToLower(typeName)] {
				targetNID := lookupMethod(classNID, rc.Callee, map[string]bool{})
				if targetNID == "" {
					continue
				}
				emit(rc.CallerNID, targetNID, rc.SourceFile, rc.SourceLocation, 0.75)
			}
		}
	}
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func nodeByID(c *base.Corpus, id string) *base.Node {
	for _, n := range c.Nodes {
		if n.ID == id {
			return n
		}
	}
	return nil
}

func isPhpFile(path string) bool {
	ext := strings.ToLower(fileExt(path))
	switch ext {
	case ".php", ".phtml", ".php3", ".php4", ".php5", ".php7", ".phps":
		return true
	}
	return false
}

func fileExt(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '.' {
			return path[i:]
		}
		if path[i] == '/' || path[i] == '\\' {
			break
		}
	}
	return ""
}

func dirOf(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' || path[i] == '\\' {
			return path[:i]
		}
	}
	return ""
}

func bareMethodName(label string) string {
	s := strings.TrimSpace(label)
	s = strings.TrimPrefix(s, ".")
	s = strings.TrimSuffix(s, "()")
	return s
}
