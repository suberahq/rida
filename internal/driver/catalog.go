package driver

import "context"

// Catalog is what a schema holds beyond its tables' rows, and what the
// database holds beyond its schemas: for the objects page.
type Catalog struct {
	Relations  []CatalogRelation  `json:"relations"`
	Routines   []CatalogRoutine   `json:"routines"`
	Sequences  []CatalogSequence  `json:"sequences"`
	Types      []CatalogType      `json:"types"`
	Roles      []CatalogRole      `json:"roles"`
	Extensions []CatalogExtension `json:"extensions"`
	Schemas    []CatalogSchema    `json:"schemas"`
	// CurrentRole is the role the connection acts as.
	CurrentRole string `json:"currentRole"`
}

// CatalogRelation is a table, view or materialized view.
type CatalogRelation struct {
	Name    string     `json:"name"`
	Kind    ObjectKind `json:"kind"`
	Owner   string     `json:"owner"`
	Comment string     `json:"comment"`
	// RowEstimate is from statistics, -1 when there are none.
	RowEstimate int64 `json:"rowEstimate"`
	// Bytes is the size on disk with indexes; 0 for a view.
	Bytes int64 `json:"bytes"`
	// Definition is a view's statement.
	Definition string `json:"definition"`
}

// CatalogRoutine is a function or procedure. Signature matches Object's.
type CatalogRoutine struct {
	Name      string     `json:"name"`
	Signature string     `json:"signature"`
	Kind      ObjectKind `json:"kind"`
	Language  string     `json:"language"`
	// Returns is empty for a procedure.
	Returns string `json:"returns"`
	Owner   string `json:"owner"`
	Comment string `json:"comment"`
	// SecurityDefiner is true when it runs with its owner's rights.
	SecurityDefiner bool `json:"securityDefiner"`
	// Volatility is "immutable", "stable" or "volatile".
	Volatility string `json:"volatility"`
}

// CatalogSequence is a sequence of numbers, such as a table's ids.
type CatalogSequence struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	Owner     string `json:"owner"`
	Start     int64  `json:"start"`
	Increment int64  `json:"increment"`
	Min       int64  `json:"min"`
	Max       int64  `json:"max"`
	Cycle     bool   `json:"cycle"`
	// Last is the last number handed out; nil when none has been, or the
	// user may not see it.
	Last *int64 `json:"last"`
	// OwnedBy is the column it numbers, as "table.column", if any.
	OwnedBy string `json:"ownedBy"`
}

// CatalogType is a type the schema defines.
type CatalogType struct {
	Name string `json:"name"`
	// Kind is "enum", "domain", "composite" or "range".
	Kind    string `json:"kind"`
	Owner   string `json:"owner"`
	Comment string `json:"comment"`
	// Labels are an enum's values, in order.
	Labels []string `json:"labels"`
	// Definition describes the others: a domain's base type and checks, a
	// composite's fields, a range's subtype.
	Definition string `json:"definition"`
}

// CatalogRole is a role on the server.
type CatalogRole struct {
	Name        string `json:"name"`
	Login       bool   `json:"login"`
	Superuser   bool   `json:"superuser"`
	CreateDB    bool   `json:"createDb"`
	CreateRole  bool   `json:"createRole"`
	Replication bool   `json:"replication"`
	BypassRLS   bool   `json:"bypassRls"`
	// ConnLimit is -1 for no limit.
	ConnLimit  int32    `json:"connLimit"`
	ValidUntil string   `json:"validUntil"`
	MemberOf   []string `json:"memberOf"`
}

// CatalogExtension is an extension installed in the database.
type CatalogExtension struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Schema  string `json:"schema"`
	Comment string `json:"comment"`
}

// CatalogSchema is a schema of the database, with how much it holds.
type CatalogSchema struct {
	Name     string `json:"name"`
	Owner    string `json:"owner"`
	Comment  string `json:"comment"`
	Tables   int64  `json:"tables"`
	Views    int64  `json:"views"`
	Routines int64  `json:"routines"`
	// Usable is false when the user may not use it.
	Usable bool `json:"usable"`
}

// Access is whether a role has a right on a table: on all of it, on some
// columns, or not.
type Access string

const (
	AccessNone    Access = ""
	AccessAll     Access = "all"
	AccessColumns Access = "columns"
)

// TableAccess is what a role may do with one table or view.
type TableAccess struct {
	Name     string     `json:"name"`
	Kind     ObjectKind `json:"kind"`
	Select   Access     `json:"select"`
	Insert   Access     `json:"insert"`
	Update   Access     `json:"update"`
	Delete   Access     `json:"delete"`
	Truncate Access     `json:"truncate"`
}

// RoleAccess is what a role may do in a schema, counting the rights it
// has through the roles it belongs to.
type RoleAccess struct {
	Role      string `json:"role"`
	Superuser bool   `json:"superuser"`
	// Usage and Create are its rights on the schema itself.
	Usage  bool          `json:"usage"`
	Create bool          `json:"create"`
	Tables []TableAccess `json:"tables"`
	// Grants are statements that give a role these rights.
	Grants string `json:"grants"`
	// ReadOnlyDraft are statements that make a role that may read the
	// schema's tables and change nothing, for the user to review and run.
	ReadOnlyDraft string `json:"readOnlyDraft"`
}

// CatalogConn is a Conn that can describe a schema's other objects and
// the roles' rights. Capabilities.Catalog reports it.
type CatalogConn interface {
	Conn
	Catalog(ctx context.Context, schema string) (Catalog, error)
	RoleAccess(ctx context.Context, schema, role string) (RoleAccess, error)
}
