package clang

import "github.com/notrobot1/funcscan2/extractors/base"

// Language describes C to the extraction pipeline.
func Language() base.Language {
	return base.Language{
		Name:       "c",
		Extensions: []string{".c", ".h"},
		Extract:    ExtractC,
		Resolvers: []base.Resolver{
			{Name: "c_include_edges", Run: resolveIncludeEdges},
			{Name: "c_member_calls", Run: resolveMemberCalls},
		},
	}
}
