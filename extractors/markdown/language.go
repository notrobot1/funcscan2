package markdown

import "github.com/notrobot1/funcscan2/extractors/base"

// Language describes Markdown to the extraction pipeline.
//
// Markdown files contribute heading-structured document nodes and reference
// edges to code and other documents. Inline code spans (backtick-quoted
// `Widget`, `render()`, `src/mod.py::Widget`) are resolved as symbol
// references by the shared call pass: mentions resolve against the corpus
// by name, path-qualified mentions with EXTRACTED confidence, bare names
// with INFERRED.
func Language() base.Language {
	return base.Language{
		Name: "markdown",
		Extensions: []string{
			".md", ".mdx", ".qmd", ".markdown",
			".rst", // reStructuredText — same line-by-line extraction
		},
		Extract:             ExtractMarkdown,
		CrossLanguageCaller: true,
		// No cross-file call resolution needed: all mention edges are minted
		// during extraction or by the shared stub-rewrite pass.
	}
}
