package php

import "github.com/notrobot1/funcscan2/extractors/base"

// Language describes PHP to the extraction pipeline.
//
// PHP is case-insensitive for function and method names (CaseInsensitive:
// true) and uses `use Foo\Bar` for cross-file symbol imports.
func Language() base.Language {
	return base.Language{
		Name:                  "php",
		CaseInsensitive:       true,
		Extensions:            []string{".php", ".phtml", ".php3", ".php4", ".php5", ".php7", ".phps"},
		RequireImportEvidence: false, // PHP has global function scope; evidence is optional
		Extract:               ExtractPHP,
		SkipCall:              skipCall,
		FilterCallCandidates:  filterCallCandidates,
		Resolvers: []base.Resolver{
			{Name: "php_member_calls", Run: resolveMemberCalls},
		},
	}
}
