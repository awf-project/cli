package contract

const (
	OperationQuery       = "sql.query"
	OperationExecute     = "sql.execute"
	OperationTransaction = "sql.transaction"
	OperationSchema      = "sql.schema"
	OperationTables      = "sql.tables"
	OperationExplain     = "sql.explain"
)

type Defaults struct {
	Backend      string
	DefaultLimit int
}

type Contract struct {
	Name    string
	Inputs  map[string]Input
	Outputs []string
}

type Input struct {
	Type       string
	Required   bool
	Default    any
	Validation string
}

const (
	fallbackLimit = 100
	maxLimit      = 1000
)

var (
	sqlInput    = Input{Type: "string", Required: true, Validation: "nonblank"}
	paramsInput = Input{Type: "array", Validation: "params"}
)

func Contracts(defaults Defaults) []Contract {
	limit := defaults.DefaultLimit
	if limit == 0 {
		limit = fallbackLimit
	}
	backend := Input{Type: "string", Default: defaults.Backend, Validation: "backend"}
	timeout := Input{Type: "integer", Validation: "timeout"}
	identifier := Input{Type: "string", Validation: "nonblank"}

	return []Contract{
		{
			Name: OperationQuery,
			Inputs: map[string]Input{
				"backend": backend, "sql": sqlInput, "params": paramsInput, "timeout": timeout,
				"limit": {Type: "integer", Default: limit, Validation: "limit"},
			},
			Outputs: []string{"rows", "columns", "count"},
		},
		{
			Name: OperationExecute,
			Inputs: map[string]Input{
				"backend": backend, "sql": sqlInput, "params": paramsInput, "timeout": timeout,
			},
			Outputs: []string{"rows_affected", "last_id"}, // last_id is optional.
		},
		{
			Name: OperationTransaction,
			Inputs: map[string]Input{
				"backend": backend, "timeout": timeout,
				"statements": {Type: "array", Required: true, Validation: "statements"},
			},
			Outputs: []string{"results", "committed"},
		},
		{
			Name: OperationSchema,
			Inputs: map[string]Input{
				"backend": backend, "schema": identifier, "database": identifier,
				"table": {Type: "string", Required: true, Validation: "nonblank"},
			},
			Outputs: []string{"columns", "constraints", "indexes"},
		},
		{
			Name: OperationTables,
			Inputs: map[string]Input{
				"backend": backend, "schema": identifier, "database": identifier,
				"pattern": {Type: "string"},
			},
			Outputs: []string{"tables"},
		},
		{
			Name: OperationExplain,
			Inputs: map[string]Input{
				"backend": backend, "sql": sqlInput, "params": paramsInput,
				"analyze": {Type: "boolean", Default: false},
			},
			Outputs: []string{"plan", "execution_time", "rows"}, // Only plan is required.
		},
	}
}
