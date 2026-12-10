package driver

// Info describes an engine to people: what the connect form offers and
// shows for it, and the hints the editors give. What is particular to an
// engine is said here, by its driver, so the core and the UI never name
// one.
type Info struct {
	// Label names the engine: "PostgreSQL".
	Label string `json:"label"`
	// Order places the engine in lists, lowest first.
	Order int `json:"order"`
	// DefaultPort and DefaultUser fill a new connection's form; zero and
	// empty for a file.
	DefaultPort int    `json:"defaultPort"`
	DefaultUser string `json:"defaultUser"`
	// URLSchemes are the schemes of the connection URLs it reads, such as
	// "postgres" and "postgresql".
	URLSchemes []string `json:"urlSchemes"`
	// ColumnTypes are offered while typing a column's type.
	ColumnTypes []string `json:"columnTypes"`
	// DefaultExamples are column defaults shown as examples, as SQL:
	// "'pending'", "0", "now()".
	DefaultExamples []string `json:"defaultExamples"`
	// StructureNote says, in a sentence, how the engine changes a table's
	// columns, for the structure editor.
	StructureNote string `json:"structureNote"`
	// PasswordEnv is the environment variable the engine's own tools read
	// a password from, which the command line reads too for a URL.
	PasswordEnv string `json:"passwordEnv"`
	// URLDatabaseParam is the query parameter a connection URL names the
	// database with, when its path does not: "database" where the path
	// names a server instance. Empty when the path is the database.
	URLDatabaseParam string `json:"urlDatabaseParam"`
	// URLInstanceSep joins a URL's path to its host when the path names a
	// server instance, as host\instance; empty when it does not.
	URLInstanceSep string `json:"urlInstanceSep"`
	// QueryLanguage names the language statements are written in, when it
	// is not SQL: "GraphQL". The editor, the policies and the assistant
	// read statements by it.
	QueryLanguage string `json:"queryLanguage"`
	// EditLanguage names the language of the statements an edit in the
	// grid runs, when it is not QueryLanguage: "REST".
	EditLanguage string `json:"editLanguage"`
	// BackupExt ends the file of a backup the engine takes itself
	// (Capabilities.Copy or Dump): ".db", ".sql", ".js"; ".sql" when
	// empty.
	BackupExt string `json:"backupExt"`
	// DumpStructure is true when a script backup (Capabilities.Dump) can
	// hold the structure alone, without rows, and leave out the rows of
	// chosen tables. Keys and values are all a Redis script holds.
	DumpStructure bool `json:"dumpStructure"`
	// BackupNote says, in a sentence or two, how a backup the engine
	// takes itself (Capabilities.Copy or Dump) sees the database while
	// people keep working, and what it leaves out.
	BackupNote string `json:"backupNote"`
	// QueryNote tells the assistant, in a few sentences, how statements
	// are written when they are not SQL, with an example.
	QueryNote string `json:"queryNote"`
	// NoDatabase and NoUser hide those fields of the connect form, for
	// engines that have no database to choose or log in with a key alone.
	NoDatabase bool `json:"noDatabase"`
	NoUser     bool `json:"noUser"`
	// PasswordLabel names the password field when it holds something
	// else, such as "API key"; empty for "Password".
	PasswordLabel string `json:"passwordLabel"`
}
