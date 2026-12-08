package driver

// SchemaInfo describes the tables of one schema, for the schema viewer.
type SchemaInfo struct {
	Name   string      `json:"name"`
	Tables []TableInfo `json:"tables"`
	// ForeignKeys are those declared on the schema's tables; the tables they
	// reference may be in other schemas.
	ForeignKeys []ForeignKey `json:"foreignKeys"`
}

// TableInfo describes one table: its shape, size and upkeep.
type TableInfo struct {
	// Object is the table as Objects lists it, so it can be opened.
	Object  Object        `json:"object"`
	Columns []TableColumn `json:"columns"`
	Indexes []IndexInfo   `json:"indexes"`
	Size    TableSize     `json:"size"`
	Stats   TableStats    `json:"stats"`
	// DDL recreates the table and its indexes, as the engine reports them.
	DDL string `json:"ddl"`
}

// IndexInfo describes an index.
type IndexInfo struct {
	Name string `json:"name"`
	// Columns are the key columns or expressions, in order.
	Columns   []string `json:"columns"`
	Primary   bool     `json:"primary"`
	Unique    bool     `json:"unique"`
	SizeBytes int64    `json:"sizeBytes"`
	// Scans counts the times the index was read since the server's
	// statistics were last reset.
	Scans int64 `json:"scans"`
}

// TableSize splits a table's disk use. For a partitioned table it adds up
// its partitions.
type TableSize struct {
	TotalBytes int64 `json:"totalBytes"`
	// DataBytes is the table's own pages, outside indexes and TOAST.
	DataBytes  int64 `json:"dataBytes"`
	IndexBytes int64 `json:"indexBytes"`
	// ToastBytes holds values too large for a row, stored apart.
	ToastBytes int64 `json:"toastBytes"`
}

// TableStats are the engine's counters for a table; zero where it keeps none.
type TableStats struct {
	LiveRows int64 `json:"liveRows"`
	DeadRows int64 `json:"deadRows"`
	// LastVacuum is the latest manual or automatic vacuum, RFC 3339 in UTC,
	// or empty if there has been none since the counters were reset.
	LastVacuum string `json:"lastVacuum"`
}

// ForeignKey is a foreign key on a table of the schema.
type ForeignKey struct {
	Name       string   `json:"name"`
	Table      string   `json:"table"`
	Columns    []string `json:"columns"`
	RefSchema  string   `json:"refSchema"`
	RefTable   string   `json:"refTable"`
	RefColumns []string `json:"refColumns"`
}
