package clang

import (
	"bytes"
	"regexp"
)

var cConditionalRe = regexp.MustCompile(
	`(?m)^[ \t]*#[ \t]*(if|ifdef|ifndef|elif|else|endif)\b`)

// hasCConditionals reports whether source has preprocessor conditionals.
func hasCConditionals(source []byte) bool {
	return cConditionalRe.Match(source)
}

// blankConditionalDirectives blanks #if/#else/#endif lines (spaces, newlines kept).
// Simplified recovery: keeps all branch content, removes directive lines only.
func blankConditionalDirectives(source []byte) []byte {
	if !hasCConditionals(source) {
		return source
	}
	out := make([]byte, len(source))
	copy(out, source)
	for _, loc := range cConditionalRe.FindAllIndex(source, -1) {
		start, end := loc[0], loc[0]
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

// isHeaderGuard reports whether source is a whole-file #ifndef header guard.
func isHeaderGuard(source []byte) bool {
	lines := bytes.Split(source, []byte("\n"))
	var guardName []byte
	firstMeaningful := -1
	for i, l := range lines {
		t := bytes.TrimSpace(l)
		if len(t) == 0 || bytes.HasPrefix(t, []byte("//")) {
			continue
		}
		if bytes.HasPrefix(t, []byte("#ifndef ")) {
			guardName = bytes.TrimSpace(t[8:])
			firstMeaningful = i
		}
		break
	}
	if firstMeaningful < 0 || len(guardName) == 0 {
		return false
	}
	for _, l := range lines[firstMeaningful+1:] {
		t := bytes.TrimSpace(l)
		if len(t) == 0 || bytes.HasPrefix(t, []byte("//")) {
			continue
		}
		if bytes.HasPrefix(t, append([]byte("#define "), guardName...)) {
			return !bytes.Contains(source, append([]byte("#undef "), guardName...))
		}
		return false
	}
	return false
}
