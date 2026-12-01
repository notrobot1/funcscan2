package gn

import "github.com/notrobot1/funcscan2/extractors/base"

// Language describes GN (Generate Ninja) build files to the extraction pipeline.
//
// GN build files (`BUILD.gn`, `*.gni`) define build targets — executables,
// libraries, groups, actions — and their inter-target dependencies via `deps`,
// `public_deps` and `data_deps`. The extractor mints one node per target and
// emits `depends_on` edges between them. Cross-repository target references
// (`//path/to:target`) are resolved against other BUILD.gn files in the corpus
// via the shared stub-rewriting pass, the same mechanism SQL uses for FK
// references.
//
// GN is case-sensitive. CrossLanguage is set so that code nodes can be linked
// to build targets when both carry the same name (e.g. a C++ source set named
// after the library it produces).
func Language() base.Language {
	return base.Language{
		Name:          "gn",
		CaseInsensitive: false,
		Extensions:    []string{".gn", ".gni"},
		Extract:       ExtractGN,
		CrossLanguage: true,
	}
}
