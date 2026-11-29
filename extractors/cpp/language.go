package cpp

import "github.com/notrobot1/funcscan2/extractors/base"

// Language describes C++ to the extraction pipeline.
func Language() base.Language {
	return base.Language{
		Name:       "cpp",
		Extensions: []string{".cpp", ".cc", ".cxx", ".c++", ".hpp", ".hh", ".hxx"},
		Extract:    ExtractCPP,
		Resolvers: []base.Resolver{
			{Name: "cpp_include_edges", Run: resolveIncludeEdges},
			{Name: "cpp_attach_outofline", Run: attachOutOfLineMethods},
			{Name: "cpp_member_calls", Run: resolveMemberCalls},
			{Name: "cpp_chained_calls", Run: resolveChainedCalls},
		},
	}
}
