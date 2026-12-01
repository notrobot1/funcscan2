package sql

import "github.com/notrobot1/funcscan2/extractors/base"

// Language describes SQL to the extraction pipeline.
//
// SQL objects (tables, views, routines, triggers) link to code through the
// shared stub-rewriting pass: a table named `users` becomes a sourceless stub
// that the corpus collapses onto any code-side node sharing the same id
// (e.g. a Go struct `Users`, a Python class `User`, an ORM model).
//
// CaseInsensitive is true because SQL identifiers are case-insensitive by
// default across all major dialects.
func Language() base.Language {
	return base.Language{
		Name:            "sql",
		CaseInsensitive: true,
		CrossLanguage:   true,
		Extensions: []string{
			".sql", ".ddl", ".dml",
			".pgsql", ".psql",    // PostgreSQL
			".mysql",             // MySQL
			".sqlite",            // SQLite
			".tsql",              // T-SQL
		},
		Extract: ExtractSQL,
		// No cross-file call resolution: SQL objects link by name via stubs.
	}
}
