package python

import "github.com/notrobot1/funcscan2/extractors/base"

// Language describes Python to the extraction pipeline.
//
// Python has no implicit cross-file scope: a name from another module only
// resolves when that module (or the name itself) is imported. RequireImportEvidence
// enforces this — a cross-file call edge is only created when the caller's file
// has a matching import.
func Language() base.Language {
	return base.Language{
		Name:                  "python",
		Extensions:            []string{".py", ".pyi"},
		RequireImportEvidence: true,
		Extract:               ExtractPython,
		SkipCall:              skipCall,
		FilterCallCandidates:  filterCallCandidates,
		Resolvers: []base.Resolver{
			{Name: "python_member_calls", Run: resolveMemberCalls},
		},
	}
}
