package contract

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func checkSQLContracts(t *testing.T, defaults Defaults, limit int) {
	t.Helper()
	specs := map[string]struct {
		required string
		optional []string
		outputs  []string
	}{
		"sql.query":       {"sql", []string{"params", "limit", "timeout"}, []string{"rows", "columns", "count"}},
		"sql.execute":     {"sql", []string{"params", "timeout"}, []string{"rows_affected", "last_id"}},
		"sql.transaction": {"statements", []string{"timeout"}, []string{"results", "committed"}},
		"sql.schema":      {"table", []string{"schema", "database"}, []string{"columns", "constraints", "indexes"}},
		"sql.tables":      {"", []string{"schema", "database", "pattern"}, []string{"tables"}},
		"sql.explain":     {"sql", []string{"params", "analyze"}, []string{"plan", "execution_time", "rows"}},
	}
	for _, c := range Contracts(defaults) {
		spec, ok := specs[c.Name]
		require.True(t, ok, c.Name)
		delete(specs, c.Name)
		assert.ElementsMatch(t, spec.outputs, c.Outputs, c.Name)
		fields := map[string]bool{"backend": false}
		if spec.required != "" {
			fields[spec.required] = true
		}
		for _, key := range spec.optional {
			fields[key] = false
		}
		assert.Len(t, c.Inputs, len(fields), c.Name)
		for key, required := range fields {
			assert.Contains(t, c.Inputs, key, c.Name)
			assert.Equal(t, required, c.Inputs[key].Required, "%s.%s", c.Name, key)
		}
		assert.Equal(t, defaults.Backend, c.Inputs["backend"].Default)
		switch c.Name {
		case "sql.query":
			assert.EqualValues(t, limit, c.Inputs["limit"].Default)
		case "sql.explain":
			assert.Equal(t, false, c.Inputs["analyze"].Default)
		}
	}
	assert.Empty(t, specs)
}

func checkSQLRequest(t *testing.T, defaults Defaults, verb, backend string, inputs, want map[string]any) NormalizedRequest {
	t.Helper()
	before := resultJSON(t, inputs)
	got, err := Normalize("sql."+verb, inputs, defaults)
	require.NoError(t, err)
	assert.Equal(t, verb, got.Verb)
	assert.Equal(t, "sql-"+backend+"."+verb, got.QualifiedOperation)
	assert.JSONEq(t, resultJSON(t, want), resultJSON(t, got.Inputs))
	if got.Inputs != nil {
		got.Inputs["probe"] = true
		assert.NotContains(t, inputs, "probe")
		delete(got.Inputs, "probe")
	}
	assert.Equal(t, before, resultJSON(t, inputs))
	return got
}

func TestSQLNormalizesRequests(t *testing.T) {
	configured := Defaults{Backend: "postgres", DefaultLimit: 17}
	t.Run("configured_backend", func(t *testing.T) {
		defaults, err := ParseDefaults(map[string]any{"backend": "postgres", "default_limit": json.Number("1.7e1")})
		require.NoError(t, err)
		assert.Equal(t, configured, defaults)
		checkSQLContracts(t, defaults, 17)
		checkSQLRequest(t, defaults, "execute", "postgres",
			map[string]any{"sql": "DELETE FROM logs", "timeout": 0},
			map[string]any{"sql": "DELETE FROM logs", "timeout": 0})
	})
	t.Run("override_backend", func(t *testing.T) {
		for _, backend := range []string{"mysql", "mariadb"} {
			defaults, err := ParseDefaults(map[string]any{"backend": "postgres"})
			require.NoError(t, err)
			assert.Equal(t, "postgres", defaults.Backend)
			checkSQLContracts(t, defaults, 100)
			got := checkSQLRequest(t, defaults, "query", backend,
				map[string]any{"backend": backend, "sql": "SELECT ?, ?", "params": []any{2, 1}},
				map[string]any{"sql": "SELECT ?, ?", "params": []any{2, 1}, "limit": 100})
			assert.Equal(t, 100, got.QueryRowLimit)
		}
	})
	t.Run("ordered_params", func(t *testing.T) {
		const sql = " \nSELECT $2, $1, $3, $4, $5, $6, $7, $8, $9\t"
		params := []any{nil, "", "O'Reilly", "$(echo x); | &", true, -2.5, "0.1234567890123456789", "9007199254740993", json.Number("9007199254740991")}
		checkSQLRequest(t, configured, "query", "postgres",
			map[string]any{"sql": sql, "params": params},
			map[string]any{"sql": sql, "params": params, "limit": 17})
		checkSQLRequest(t, configured, "execute", "postgres",
			map[string]any{"sql": "DELETE FROM logs", "params": []any{}},
			map[string]any{"sql": "DELETE FROM logs", "params": []any{}})
	})
	for _, tc := range []struct {
		name             string
		config, explicit any
		want             int
	}{
		{"explicit_limit", 17, uint32(1), 1},
		{"configured_limit", float64(23), nil, 23},
		{"fallback_limit", nil, nil, 100},
		{"maximum_limit", 1, json.Number("1000.0"), 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := map[string]any{"backend": "postgres"}
			if tc.config != nil {
				config["default_limit"] = tc.config
			}
			defaults, err := ParseDefaults(config)
			require.NoError(t, err)
			if tc.name == "maximum_limit" {
				upper, parseErr := ParseDefaults(map[string]any{"backend": "mysql", "default_limit": 1000})
				require.NoError(t, parseErr)
				assert.Equal(t, Defaults{Backend: "mysql", DefaultLimit: 1000}, upper)
				assert.Equal(t, 1, defaults.DefaultLimit)
			}
			inputs := map[string]any{"sql": "SELECT 1"}
			if tc.explicit != nil {
				inputs["limit"] = tc.explicit
			}
			got := checkSQLRequest(t, defaults, "query", "postgres", inputs, map[string]any{"sql": "SELECT 1", "limit": tc.want})
			assert.Equal(t, tc.want, got.QueryRowLimit)
		})
	}
	t.Run("ordered_batch", func(t *testing.T) {
		batch := func() map[string]any {
			return map[string]any{"timeout": int64(9), "statements": []any{
				map[string]any{"sql": "UPDATE logs SET msg = $1", "params": []any{"'quoted'"}},
				map[string]any{"sql": " SELECT 1 "},
			}}
		}
		got := checkSQLRequest(t, configured, "transaction", "postgres", batch(), batch())
		assert.Equal(t, 2, got.BatchLength)
		assert.Equal(t, 1000, got.TransactionStatementRowLimit)
		assert.Equal(t, 1000, got.TransactionRowLimit)
		assert.Equal(t, 1<<20, got.StatementByteLimit)
		assert.Equal(t, 1<<20, got.ResultByteLimit)
	})
	t.Run("metadata_filters", func(t *testing.T) {
		for verb, inputs := range map[string]map[string]any{
			"schema": {"table": "Order", "schema": "Sales", "database": "db"},
			"tables": {"pattern": "a_%'", "schema": "Sales", "database": "db"},
		} {
			checkSQLRequest(t, configured, verb, "postgres", inputs, inputs)
		}
	})
	t.Run("analyze_default", func(t *testing.T) {
		checkSQLRequest(t, configured, "explain", "postgres", map[string]any{"sql": "SELECT 1"}, map[string]any{"sql": "SELECT 1", "analyze": false})
		inputs := map[string]any{"sql": "SELECT $1", "params": []any{true}, "analyze": true}
		checkSQLRequest(t, configured, "explain", "postgres", inputs, inputs)
	})
}

func TestSQLRejectsInvalidRequests(t *testing.T) {
	const secret = "private-value"
	const sql = "SELECT 'private-value'"
	defaults := Defaults{Backend: "postgres", DefaultLimit: 17}
	checkError := func(t *testing.T, err error, input any) {
		t.Helper()
		if assert.Error(t, err, "input %v", input) {
			assert.NotContains(t, err.Error(), secret)
		}
	}
	invalidConfig := func(t *testing.T, config map[string]any) {
		t.Helper()
		got, err := ParseDefaults(config)
		checkError(t, err, config)
		assert.Equal(t, Defaults{}, got)
	}
	reject := func(t *testing.T, operation string, inputs map[string]any) {
		t.Helper()
		got, err := Normalize(operation, inputs, defaults)
		checkError(t, err, inputs)
		assert.Equal(t, NormalizedRequest{}, got)
	}
	selectors := []any{nil, "", "  ", " postgres", "MYSQL", "sql-postgres", "sql-mysql.query", secret, 42}
	t.Run("invalid_config", func(t *testing.T) {
		invalidConfig(t, nil)
		invalidConfig(t, map[string]any{"default_limit": 10})
		invalidConfig(t, map[string]any{"backend": "postgres", "dsn": secret})
		for _, v := range selectors {
			invalidConfig(t, map[string]any{"backend": v})
		}
		inputs := map[string]any{"backend": "mysql", "sql": sql}
		got, err := Normalize("sql.query", inputs, Defaults{})
		checkError(t, err, inputs)
		assert.Equal(t, NormalizedRequest{}, got)
	})
	t.Run("invalid_backend", func(t *testing.T) {
		for _, v := range selectors {
			reject(t, "sql.query", map[string]any{"backend": v, "sql": sql})
		}
	})
	t.Run("unknown_field", func(t *testing.T) {
		reject(t, "sql."+secret, map[string]any{"sql": sql})
		for _, key := range []string{"dsn", "connection_string", "analyze", secret} {
			reject(t, "sql.query", map[string]any{"sql": sql, key: secret})
		}
		reject(t, "sql.execute", map[string]any{"sql": sql, "limit": 1})
	})
	invalidLimit := func(t *testing.T, v any) {
		t.Helper()
		invalidConfig(t, map[string]any{"backend": "postgres", "default_limit": v})
		reject(t, "sql.query", map[string]any{"sql": sql, "limit": v})
	}
	t.Run("wrong_type", func(t *testing.T) {
		for _, v := range []any{nil, true, "7", -1, 1.5, math.Inf(1), math.NaN(), uint64(math.MaxUint64), json.Number("1.00000000000000001")} {
			invalidLimit(t, v)
			reject(t, "sql.query", map[string]any{"sql": sql, "timeout": v})
		}
		for _, op := range []string{"sql.query", "sql.execute", "sql.explain"} {
			reject(t, op, map[string]any{})
			for _, v := range []any{" \t", nil, 42} {
				reject(t, op, map[string]any{"sql": v})
			}
		}
		reject(t, "sql.tables", map[string]any{"pattern": 42})
		reject(t, "sql.schema", map[string]any{"table": 123})
		reject(t, "sql.tables", map[string]any{"database": " "})
		reject(t, "sql.schema", map[string]any{"table": "users", "schema": " "})
	})
	t.Run("invalid_params", func(t *testing.T) {
		for _, v := range []any{
			nil, secret,
			[]any{map[string]any{"key": secret}},
			[]any{[]any{secret}},
			[]any{float64(1 << 53)},
			[]any{int64(-1 << 53)},
			[]any{json.Number("9007199254740993")},
			[]any{math.Inf(-1)},
			[]any{math.NaN()},
		} {
			reject(t, "sql.query", map[string]any{"sql": sql, "params": v})
		}
	})
	t.Run("zero_limit", func(t *testing.T) { invalidLimit(t, 0) })
	t.Run("excess_limit", func(t *testing.T) { invalidLimit(t, 1001) })
	t.Run("timeout_overflow", func(t *testing.T) {
		const maxSeconds = int64(math.MaxInt64) / int64(time.Second)
		checkSQLRequest(t, defaults, "query", "postgres",
			map[string]any{"sql": sql, "timeout": maxSeconds},
			map[string]any{"sql": sql, "timeout": maxSeconds, "limit": 17})
		reject(t, "sql.query", map[string]any{"sql": sql, "timeout": maxSeconds + 1})
	})
	t.Run("empty_batch", func(t *testing.T) {
		reject(t, "sql.transaction", map[string]any{})
		for _, v := range []any{
			nil, secret,
			[]any{},
			[]any{map[string]any{"key": secret}},
			[]any{[]any{secret}},
			[]any{float64(1 << 53)},
			[]any{int64(-1 << 53)},
			[]any{json.Number("9007199254740993")},
			[]any{math.Inf(-1)},
			[]any{math.NaN()},
		} {
			reject(t, "sql.transaction", map[string]any{"statements": v})
		}
	})
	t.Run("invalid_second_statement", func(t *testing.T) {
		for _, v := range []any{
			secret,
			map[string]any{},
			map[string]any{"sql": " "},
			map[string]any{"sql": sql, "backend": "mysql"},
			map[string]any{"sql": sql, "timeout": 0},
			map[string]any{"sql": sql, "params": []any{[]any{secret}}},
		} {
			reject(t, "sql.transaction", map[string]any{"statements": []any{map[string]any{"sql": sql}, v}})
		}
	})
	t.Run("missing_table", func(t *testing.T) {
		reject(t, "sql.schema", map[string]any{})
		reject(t, "sql.schema", map[string]any{"table": " \n"})
	})
	t.Run("invalid_analyze", func(t *testing.T) {
		reject(t, "sql.explain", map[string]any{"sql": sql, "analyze": "false"})
	})
}
