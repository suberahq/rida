package driver

// RoutineInfo describes a function or procedure for the function viewer.
type RoutineInfo struct {
	Args []RoutineArg `json:"args"`
	// Returns is the result type as the engine writes it, such as
	// "numeric", "SETOF orders" or "TABLE(id bigint, total numeric)";
	// empty for procedures.
	Returns string `json:"returns"`
	// Volatility is immutable, stable or volatile.
	Volatility string `json:"volatility"`
	// Security is invoker or definer.
	Security string `json:"security"`
	Strict   bool   `json:"strict"`
	Owner    string `json:"owner"`
	// Callable is true when TryRoutine can run it: a function whose
	// arguments all have concrete types, not a trigger or a procedure.
	Callable bool `json:"callable"`
	// DependsOn and UsedBy are what the routine uses and what uses it.
	DependsOn []RoutineRef `json:"dependsOn"`
	UsedBy    []RoutineRef `json:"usedBy"`
	// DependsNote and UsedByNote say how the engine finds these, and what
	// it can miss.
	DependsNote string `json:"dependsNote"`
	UsedByNote  string `json:"usedByNote"`
	// Grants say who may run the routine.
	Grants []Grant `json:"grants"`
	// Stats are call counts, when the engine tracks them.
	Stats *CallStats `json:"stats"`
	// StatsNote says why there are no stats, when there are none.
	StatsNote string `json:"statsNote"`
}

// RoutineArg is one argument of a routine.
type RoutineArg struct {
	// Name is empty for an unnamed argument.
	Name string `json:"name"`
	Type string `json:"type"`
	// Mode is in, out, inout, variadic or table (a column of RETURNS TABLE).
	Mode       string `json:"mode"`
	HasDefault bool   `json:"hasDefault"`
}

// Input reports whether a caller passes the argument.
func (a RoutineArg) Input() bool { return a.Mode == "in" || a.Mode == "inout" || a.Mode == "variadic" }

// RoutineRef is an object a routine uses, or that uses it.
type RoutineRef struct {
	// Kind is table, view, materialized view, foreign table, function,
	// procedure, type, trigger, column default, constraint or index.
	Kind   string `json:"kind"`
	Schema string `json:"schema"`
	Name   string `json:"name"`
	// Detail adds what the name alone does not say: a routine's argument
	// types, as in Object.Signature; the table a constraint or index is
	// on; a trigger's definition.
	Detail string `json:"detail"`
	// FromSource is true when the name was found in the routine's source
	// rather than recorded as a dependency by the engine, so it may be
	// wrong: a local variable, say, with a table's name.
	FromSource bool `json:"fromSource"`
}

// Grant is one privilege on an object.
type Grant struct {
	// Grantee is a role, or PUBLIC for everyone.
	Grantee   string `json:"grantee"`
	Privilege string `json:"privilege"`
	Grantor   string `json:"grantor"`
	Grantable bool   `json:"grantable"`
}

// CallStats count a routine's calls.
type CallStats struct {
	Calls   int64   `json:"calls"`
	TotalMs float64 `json:"totalMs"`
	SelfMs  float64 `json:"selfMs"`
}

// TryResult is the result of running a function read-only.
type TryResult struct {
	Columns []Column    `json:"columns"`
	Rows    [][]*string `json:"rows"`
	// Truncated is true when the function returned more rows than were kept.
	Truncated bool    `json:"truncated"`
	ElapsedMs float64 `json:"elapsedMs"`
}
