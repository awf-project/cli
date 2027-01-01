package contract

import (
	"encoding/json"
	"maps"
	"math"
	"reflect"
	"strings"
	"testing"
)

func resultJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func checkProjection(t *testing.T, req NormalizedRequest, reply, want map[string]any) map[string]any {
	t.Helper()
	before := resultJSON(t, reply)
	expected := resultJSON(t, want)
	got, err := ProjectResult(req, reply)
	if err != nil {
		t.Fatalf("valid %s rejected: %v", req.Verb, err)
	}
	if actual := resultJSON(t, got); actual != expected {
		t.Fatalf("%s projected %s, want %s", req.Verb, actual, expected)
	}
	if resultJSON(t, reply) != before {
		t.Fatal("projection changed adapter reply")
	}
	return got
}

func rejectProjections(t *testing.T, req NormalizedRequest, replies []map[string]any) {
	t.Helper()
	for i, reply := range replies {
		input := maps.Clone(reply)
		input["output"] = "private-marker"
		got, err := ProjectResult(req, input)
		if got != nil || err == nil {
			t.Errorf("%s invalid reply %d: want nil data and error, got %v, %v", req.Verb, i, got, err)
		} else if strings.Contains(err.Error(), "private-marker") || err.Error() == "" {
			t.Errorf("%s invalid reply %d: unsafe or empty diagnostic", req.Verb, i)
		}
	}
}

func TestSQLProjectsPortableResults(t *testing.T) {
	type object = map[string]any
	request := func(verb string) NormalizedRequest {
		return NormalizedRequest{Verb: verb, ResultByteLimit: 1 << 20}
	}
	with := func(src object, key string, value any) object {
		copyOf := maps.Clone(src)
		copyOf[key] = value
		return copyOf
	}
	missing := func(src object, key string) object {
		copyOf := maps.Clone(src)
		delete(copyOf, key)
		return copyOf
	}

	query := request("query")
	query.QueryRowLimit = 2
	rows := object{"columns": []any{"z", "a"}, "rows": []any{object{"z": "first", "a": nil}, object{"z": "second", "a": true}}, "count": 2}
	empty := object{"columns": []any{"id"}, "rows": []any{}, "count": 0}
	t.Run("query", func(t *testing.T) {
		checkProjection(t, query, with(rows, "count", json.Number("2")), rows)
	})
	t.Run("empty_rows", func(t *testing.T) {
		checkProjection(t, query, empty, empty)
	})
	t.Run("count_mismatch", func(t *testing.T) {
		rejectProjections(t, query, []object{
			with(rows, "count", 1), with(rows, "count", "2"), with(rows, "count", json.Number("2.00000000000000001")),
			missing(rows, "count"), missing(rows, "columns"), missing(rows, "rows"),
			with(empty, "columns", []any{"id", "id"}), with(empty, "columns", []any{1}),
			with(rows, "rows", []any{object{"z": 1}, object{"z": 2, "a": true}}),
			with(rows, "rows", []any{object{"z": 1, "a": nil, "extra": 1}, object{"z": 2, "a": true}}),
			with(rows, "rows", []any{object{"z": 1, "wrong": 2}, object{"z": 2, "a": true}}),
			with(rows, "rows", []any{1, 2}), with(empty, "rows", nil), with(empty, "columns", "id"),
		})
	})
	t.Run("over_limit", func(t *testing.T) {
		limited := query
		limited.QueryRowLimit = 1
		rejectProjections(t, limited, []object{rows})
		limited = query
		limited.ResultByteLimit = len(resultJSON(t, rows)) - 1
		rejectProjections(t, limited, []object{rows})
	})
	t.Run("private_fields", func(t *testing.T) {
		for _, value := range []any{math.NaN(), json.Number("9007199254740992"), make(chan int)} {
			badRow := object{"doc": []any{value}}
			rejectProjections(t, query, []object{{"columns": []any{"doc"}, "rows": []any{badRow}, "count": 1}})
		}
		cell := object{"output": "public", "credentials": nil, "nested": []any{object{"key": true}}}
		row := object{"doc": cell}
		data := object{"columns": []any{"doc"}, "rows": []any{row}, "count": 1}
		reply := with(data, "output", strings.Repeat("x", 100))
		reply["credentials"] = "private-marker"
		reply["error"] = "private-marker"
		before := resultJSON(t, reply)
		bounded := query
		bounded.ResultByteLimit = len(resultJSON(t, data))
		got := checkProjection(t, bounded, reply, data)
		got["count"] = 0
		projectedRow, ok := reflect.ValueOf(got["rows"]).Index(0).Interface().(object)
		if !ok {
			t.Fatal("expected row object")
		}
		projectedCell, ok := projectedRow["doc"].(object)
		if !ok {
			t.Fatal("expected JSON object cell")
		}
		projectedCell["output"] = "changed"
		delete(projectedRow, "doc")
		if resultJSON(t, reply) != before {
			t.Fatal("projected data aliases adapter maps")
		}
	})

	execute := request("execute")
	affected := object{"rows_affected": 1}
	t.Run("execute", func(t *testing.T) {
		for _, id := range []string{"0", "1", "12345678901234567890"} {
			data := with(affected, "last_id", id)
			checkProjection(t, execute, with(data, "output", "private-marker"), data)
		}
		maxCount := object{"rows_affected": uint64(9007199254740991)}
		checkProjection(t, execute, maxCount, maxCount)
	})
	t.Run("zero_affected", func(t *testing.T) {
		checkProjection(t, execute, object{"rows_affected": 0.0}, object{"rows_affected": 0})
	})
	t.Run("absent_last_id", func(t *testing.T) {
		checkProjection(t, execute, affected, affected)
	})
	invalidCounts := []any{nil, -1, 1.5, "1", uint64(9007199254740992), uint64(math.MaxUint64), math.NaN(), math.Inf(1), json.Number("1.00000000000000001")}
	t.Run("invalid_count", func(t *testing.T) {
		rejectProjections(t, execute, []object{{}})
		for _, n := range invalidCounts {
			rejectProjections(t, execute, []object{{"rows_affected": n}})
		}
		for _, id := range []any{"01", "-1", "1.0", "", "１", "private-marker", 1, nil} {
			rejectProjections(t, execute, []object{with(affected, "last_id", id)})
		}
	})

	tx := request("transaction")
	tx.BatchLength = 2
	tx.TransactionStatementRowLimit = 2
	tx.TransactionRowLimit = 4
	tx.StatementByteLimit = 1 << 20
	batch := func(first, second any) object { return object{"committed": true, "results": []any{first, second}} }
	mixed := batch(rows, affected)
	t.Run("transaction", func(t *testing.T) {
		checkProjection(t, tx, batch(with(rows, "output", "hidden"), with(affected, "private", true)), mixed)
	})
	t.Run("partial_batch", func(t *testing.T) {
		rejectProjections(t, tx, []object{
			with(mixed, "results", []any{rows}), with(mixed, "results", []any{rows, affected, affected}), batch(rows, nil), batch(rows, object{}),
			batch(rows, with(affected, "rows_affected", -1)), batch(affected, with(rows, "count", 0)),
			missing(mixed, "results"), with(mixed, "results", "private-marker"),
		})
		limited := tx
		limited.TransactionStatementRowLimit = 1
		rejectProjections(t, limited, []object{mixed})
	})
	t.Run("uncommitted_batch", func(t *testing.T) {
		rejectProjections(t, tx, []object{with(mixed, "committed", false), missing(mixed, "committed"), with(mixed, "committed", "true")})
	})
	t.Run("ambiguous_batch", func(t *testing.T) {
		rejectProjections(t, tx, []object{
			batch(rows, with(rows, "rows_affected", 1)), batch(with(rows, "last_id", "1"), affected),
			batch(rows, with(affected, "columns", []any{"id"})),
		})
	})
	t.Run("aggregate_rows", func(t *testing.T) {
		both := batch(rows, rows)
		checkProjection(t, tx, both, both)
		limited := tx
		limited.TransactionRowLimit = 3
		rejectProjections(t, limited, []object{both})
	})
	t.Run("aggregate_bytes", func(t *testing.T) {
		exact := tx
		exact.StatementByteLimit = len(resultJSON(t, rows))
		exact.ResultByteLimit = len(resultJSON(t, mixed))
		checkProjection(t, exact, batch(with(rows, "output", "private-marker"), affected), mixed)
		limited := exact
		limited.StatementByteLimit--
		rejectProjections(t, limited, []object{mixed})
		limited = exact
		limited.ResultByteLimit--
		rejectProjections(t, limited, []object{mixed})
	})

	schema := request("schema")
	keys := []any{"z", "a"}
	column := object{"name": "z", "type": "int", "nullable": false}
	constraint := object{"name": "pk", "type": "primary", "columns": keys}
	index := object{"name": "idx", "unique": true, "columns": keys}
	metadata := object{"columns": []any{column, with(column, "name", "a")}, "constraints": []any{constraint}, "indexes": []any{index}}
	t.Run("schema", func(t *testing.T) {
		reply := object{"columns": []any{with(column, "default", "secret"), with(column, "name", "a")}, "constraints": []any{with(constraint, "output", "secret")}, "indexes": []any{with(index, "native", true)}}
		checkProjection(t, schema, reply, metadata)
	})
	t.Run("invalid_schema", func(t *testing.T) {
		for section, entry := range map[string]object{"columns": column, "constraints": constraint, "indexes": index} {
			rejectProjections(t, schema, []object{missing(metadata, section), with(metadata, section, "bad"), with(metadata, section, []any{false})})
			for field := range entry {
				rejectProjections(t, schema, []object{with(metadata, section, []any{missing(entry, field)}), with(metadata, section, []any{with(entry, field, 1)})})
			}
			if section != "columns" {
				rejectProjections(t, schema, []object{with(metadata, section, []any{with(entry, "columns", []any{"z", 1})})})
			}
		}
	})

	tables := request("tables")
	table := object{"name": "items", "database": "db", "schema": "public"}
	t.Run("tables", func(t *testing.T) {
		bare := object{"name": "orders"}
		checkProjection(t, tables, object{"tables": []any{with(table, "owner", "secret"), bare}}, object{"tables": []any{table, bare}})
	})
	t.Run("invalid_tables", func(t *testing.T) {
		rejectProjections(t, tables, []object{{}, {"tables": "items"}})
		for _, entry := range []any{"items", object{}, with(table, "name", 1), with(table, "schema", nil), with(table, "database", false)} {
			rejectProjections(t, tables, []object{{"tables": []any{table, entry}}})
		}
	})

	explain := request("explain")
	plan := object{"plan": "Index scan"}
	t.Run("explain", func(t *testing.T) {
		data := object{"plan": "Index scan", "execution_time": 0.25, "rows": 3}
		checkProjection(t, explain, with(data, "native_plan", object{"secret": true}), data)
		for _, ms := range []any{uint64(1), json.Number("0.125")} {
			measured := with(plan, "execution_time", ms)
			checkProjection(t, explain, measured, measured)
		}
	})
	t.Run("zero_metrics", func(t *testing.T) {
		data := object{"plan": "Index scan", "execution_time": 0, "rows": 0}
		checkProjection(t, explain, data, data)
	})
	t.Run("absent_metrics", func(t *testing.T) {
		checkProjection(t, explain, plan, plan)
	})
	t.Run("invalid_metrics", func(t *testing.T) {
		rejectProjections(t, explain, []object{{}, {"plan": object{"native": true}}})
		for _, n := range invalidCounts {
			rejectProjections(t, explain, []object{with(plan, "rows", n)})
		}
		for _, n := range []any{nil, -0.5, "1", math.Inf(1), math.NaN(), json.Number("-1e-500"), json.Number("bad")} {
			rejectProjections(t, explain, []object{with(plan, "execution_time", n)})
		}
	})
}
