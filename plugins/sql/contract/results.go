package contract

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"regexp"
)

var (
	errResult = errors.New("sql: invalid or oversized adapter result")
	decimalID = regexp.MustCompile(`^(0|[1-9]\d*)$`)
)

// ProjectResult validates a complete adapter reply and returns only portable data.
//
//nolint:gocritic // The public contract takes a NormalizedRequest by value.
func ProjectResult(request NormalizedRequest, reply map[string]any) (map[string]any, error) {
	var data map[string]any
	switch request.Verb {
	case "query":
		data = projectQuery(reply, request.QueryRowLimit)
	case "execute":
		data = projectExecute(reply)
	case "transaction":
		data = projectTransaction(&request, reply)
	case "schema":
		data = projectMetadata(reply, []string{"columns", "constraints", "indexes"})
	case "tables":
		data = projectMetadata(reply, []string{"tables"})
	case "explain":
		data = projectExplain(reply)
	}
	if !fitsResult(data, request.ResultByteLimit) {
		return nil, errResult
	}
	return data, nil
}

func fitsResult(data map[string]any, limit int) bool {
	if data == nil {
		return false
	}
	encoded, err := json.Marshal(data)
	return err == nil && len(encoded) <= limit
}

func resultCount(value any) (int64, bool) {
	n, valid := number(value, true)
	return n, valid && n >= 0
}

func columnNames(raw any) []string {
	items, ok := raw.([]any)
	if !ok || items == nil {
		return nil
	}
	names := make([]string, len(items))
	for i, item := range items {
		name, valid := item.(string)
		if !valid {
			return nil
		}
		names[i] = name
	}
	return names
}

func projectQuery(reply map[string]any, limit int) map[string]any {
	count, valid := resultCount(reply["count"])
	rows, ok := reply["rows"].([]any)
	if !valid || !ok || rows == nil || len(rows) > limit || count != int64(len(rows)) {
		return nil
	}
	columns := columnNames(reply["columns"])
	if columns == nil {
		return nil
	}
	seen := make(map[string]bool, len(columns))
	for _, name := range columns {
		if seen[name] {
			return nil
		}
		seen[name] = true
	}
	out := make([]any, len(rows))
	for i, item := range rows {
		row, isObject := item.(map[string]any)
		if !isObject || row == nil || len(row) != len(columns) {
			return nil
		}
		for key := range row {
			if !seen[key] {
				return nil
			}
		}
		out[i], valid = copyJSONValue(row, 0)
		if !valid {
			return nil
		}
	}
	return map[string]any{"columns": columns, "rows": out, "count": count}
}

// Once inside a row, object keys belong to the user. Bound recursion for cyclic
// Go values using the nesting limit of encoding/json.
func copyJSONValue(value any, depth int) (any, bool) {
	if depth > 10000 {
		return nil, false
	}
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			child, ok := copyJSONValue(item, depth+1)
			if !ok {
				return nil, false
			}
			out[key] = child
		}
		return out, v != nil
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			child, ok := copyJSONValue(item, depth+1)
			if !ok {
				return nil, false
			}
			out[i] = child
		}
		return out, v != nil
	case nil, string, bool:
		return v, true
	default:
		_, valid := number(value, false)
		return value, valid
	}
}

func projectExecute(reply map[string]any) map[string]any {
	affected, valid := resultCount(reply["rows_affected"])
	if !valid {
		return nil
	}
	data := map[string]any{"rows_affected": affected}
	if raw, present := reply["last_id"]; present {
		id, ok := raw.(string)
		if !ok || !decimalID.MatchString(id) {
			return nil
		}
		data["last_id"] = id
	}
	return data
}

func projectTransaction(req *NormalizedRequest, reply map[string]any) map[string]any {
	entries, ok := reply["results"].([]any)
	if reply["committed"] != true || !ok || len(entries) == 0 || len(entries) != req.BatchLength {
		return nil
	}
	remaining := req.TransactionRowLimit
	results := make([]any, len(entries))
	for i, raw := range entries {
		entry, valid := raw.(map[string]any)
		if !valid {
			return nil
		}
		data := projectStatement(entry, min(remaining, req.TransactionStatementRowLimit))
		if !fitsResult(data, req.StatementByteLimit) {
			return nil
		}
		if rows, query := data["rows"].([]any); query {
			remaining -= len(rows)
		}
		results[i] = data
	}
	return map[string]any{"committed": true, "results": results}
}

func projectStatement(entry map[string]any, limit int) map[string]any {
	_, columns := entry["columns"]
	_, rows := entry["rows"]
	_, count := entry["count"]
	_, affected := entry["rows_affected"]
	_, id := entry["last_id"]
	if !affected && !id {
		return projectQuery(entry, limit)
	}
	if columns || rows || count {
		return nil
	}
	return projectExecute(entry)
}

func projectMetadata(reply map[string]any, sections []string) map[string]any {
	data := make(map[string]any, len(sections))
	for _, section := range sections {
		items, ok := reply[section].([]any)
		if !ok || items == nil {
			return nil
		}
		out := make([]any, len(items))
		for i, raw := range items {
			item, valid := raw.(map[string]any)
			if !valid {
				return nil
			}
			entry := metadataEntry(section, item)
			if entry == nil {
				return nil
			}
			out[i] = entry
		}
		data[section] = out
	}
	return data
}

func metadataEntry(section string, item map[string]any) map[string]any {
	name, ok := item["name"].(string)
	if !ok {
		return nil
	}
	out := map[string]any{"name": name}
	if section == "columns" || section == "constraints" {
		kind, valid := item["type"].(string)
		if !valid {
			return nil
		}
		out["type"] = kind
	}
	if section == "constraints" || section == "indexes" {
		columns := columnNames(item["columns"])
		if columns == nil {
			return nil
		}
		out["columns"] = columns
	}
	switch section {
	case "columns":
		nullable, valid := item["nullable"].(bool)
		if !valid {
			return nil
		}
		out["nullable"] = nullable
	case "indexes":
		unique, valid := item["unique"].(bool)
		if !valid {
			return nil
		}
		out["unique"] = unique
	case "tables":
		for _, key := range []string{"schema", "database"} {
			value, present := item[key]
			if !present {
				continue
			}
			text, valid := value.(string)
			if !valid {
				return nil
			}
			out[key] = text
		}
	}
	return out
}

func projectExplain(reply map[string]any) map[string]any {
	plan, ok := reply["plan"].(string)
	if !ok {
		return nil
	}
	out := map[string]any{"plan": plan}
	if raw, present := reply["rows"]; present {
		rows, valid := resultCount(raw)
		if !valid {
			return nil
		}
		out["rows"] = rows
	}
	if raw, present := reply["execution_time"]; present {
		if !validMilliseconds(raw) {
			return nil
		}
		out["execution_time"] = raw
	}
	return out
}

func validMilliseconds(raw any) bool {
	if decimal, ok := raw.(json.Number); ok {
		// A tiny negative decimal can round to negative zero in float64.
		ms, parsed := parseDecimal(decimal)
		return parsed && ms.Sign() >= 0
	}
	value := reflect.ValueOf(raw)
	switch {
	case value.CanFloat():
		f := value.Float()
		return f >= 0 && !math.IsInf(f, 1)
	case value.CanInt():
		return value.Int() >= 0
	default:
		return value.CanUint()
	}
}
