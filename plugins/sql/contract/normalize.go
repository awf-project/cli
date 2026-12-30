package contract

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"time"
)

type NormalizedRequest struct {
	QualifiedOperation           string
	Inputs                       map[string]any
	Verb                         string
	QueryRowLimit                int
	TransactionStatementRowLimit int
	TransactionRowLimit          int
	StatementByteLimit           int
	ResultByteLimit              int
	BatchLength                  int
}

const (
	maxSafeInteger  = 1<<53 - 1
	maxSeconds      = math.MaxInt64 / int64(time.Second)
	projectionBytes = 1 << 20
)

var (
	errConfig = errors.New("sql: invalid backend or default limit configuration")
	errInput  = errors.New("sql: invalid operation inputs")
)

func validBackend(name string) bool {
	return name == "postgres" || name == "mysql" || name == "mariadb"
}

func ParseDefaults(config map[string]any) (Defaults, error) {
	for key := range config {
		if key != "backend" && key != "default_limit" {
			return Defaults{}, errConfig
		}
	}
	backend, ok := config["backend"].(string)
	if !ok || !validBackend(backend) {
		return Defaults{}, errConfig
	}
	defaults := Defaults{Backend: backend, DefaultLimit: fallbackLimit}
	if raw, present := config["default_limit"]; present {
		limit, valid := queryLimit(raw)
		if !valid {
			return Defaults{}, errConfig
		}
		defaults.DefaultLimit = limit
	}
	return defaults, nil
}

func Normalize(operation string, inputs map[string]any, defaults Defaults) (NormalizedRequest, error) {
	if !validBackend(defaults.Backend) || defaults.DefaultLimit < 0 || defaults.DefaultLimit > maxLimit {
		return NormalizedRequest{}, errConfig
	}
	for _, spec := range Contracts(defaults) {
		if spec.Name != operation {
			continue
		}
		payload, err := normalizeFields(inputs, spec.Inputs)
		if err != nil {
			return NormalizedRequest{}, err
		}
		backend, ok := payload["backend"].(string)
		if !ok {
			return NormalizedRequest{}, errInput
		}
		delete(payload, "backend")
		verb := strings.TrimPrefix(operation, "sql.")
		req := NormalizedRequest{
			QualifiedOperation: "sql-" + backend + "." + verb,
			Verb:               verb,
			Inputs:             payload,
			ResultByteLimit:    projectionBytes,
		}
		switch operation {
		case OperationQuery:
			req.QueryRowLimit, ok = payload["limit"].(int)
			if !ok {
				return NormalizedRequest{}, errInput
			}
		case OperationTransaction:
			batch, valid := payload["statements"].([]any)
			if !valid {
				return NormalizedRequest{}, errInput
			}
			req.BatchLength = len(batch)
			req.TransactionStatementRowLimit = maxLimit
			req.TransactionRowLimit = maxLimit
			req.StatementByteLimit = projectionBytes
		}
		return req, nil
	}
	return NormalizedRequest{}, errors.New("sql: unknown operation")
}

func normalizeFields(inputs map[string]any, fields map[string]Input) (map[string]any, error) {
	for key := range inputs {
		if _, known := fields[key]; !known {
			return nil, errInput
		}
	}
	out := make(map[string]any, len(fields))
	for key, field := range fields {
		raw, present := inputs[key]
		if !present {
			if field.Required {
				return nil, errInput
			}
			if field.Default == nil {
				continue
			}
			raw = field.Default
		}
		value, valid := normalizeField(field, raw)
		if !valid {
			return nil, errInput
		}
		out[key] = value
	}
	return out, nil
}

func normalizeField(field Input, raw any) (any, bool) {
	switch field.Validation {
	case "backend":
		name, ok := raw.(string)
		return name, ok && validBackend(name)
	case "nonblank":
		s, ok := raw.(string)
		return s, ok && strings.TrimSpace(s) != ""
	case "limit":
		return queryLimit(raw)
	case "timeout":
		n, ok := number(raw, true)
		return n, ok && n >= 0 && n <= maxSeconds
	case "params":
		return normalizeParams(raw)
	case "statements":
		return normalizeStatements(raw)
	}
	switch field.Type {
	case "string":
		_, ok := raw.(string)
		return raw, ok
	case "boolean":
		_, ok := raw.(bool)
		return raw, ok
	}
	return nil, false
}

func normalizeStatements(raw any) ([]any, bool) {
	statements, ok := raw.([]any)
	if !ok || len(statements) == 0 {
		return nil, false
	}
	fields := map[string]Input{"sql": sqlInput, "params": paramsInput}
	batch := make([]any, len(statements))
	for i, item := range statements {
		statement, valid := item.(map[string]any)
		if !valid {
			return nil, false
		}
		normalized, err := normalizeFields(statement, fields)
		if err != nil {
			return nil, false
		}
		batch[i] = normalized
	}
	return batch, true
}

func normalizeParams(raw any) ([]any, bool) {
	params, ok := raw.([]any)
	if !ok || params == nil {
		return nil, false
	}
	for _, param := range params {
		switch param.(type) {
		case nil, string, bool:
			continue
		default:
			if _, valid := number(param, false); !valid {
				return nil, false
			}
		}
	}
	return slices.Clone(params), true
}

func queryLimit(raw any) (int, bool) {
	n, valid := number(raw, true)
	if !valid || n < 1 || n > maxLimit {
		return 0, false
	}
	return int(n), true
}

func parseDecimal(decimal json.Number) (*big.Rat, bool) {
	// Check JSON syntax first because Rat also accepts fractions and base prefixes.
	if _, err := decimal.Float64(); err != nil || !json.Valid([]byte(decimal)) {
		return nil, false
	}
	return new(big.Rat).SetString(string(decimal))
}

// Fractional parameters are validated only. Their original representation travels in params.
func number(raw any, integerOnly bool) (int64, bool) {
	if decimal, ok := raw.(json.Number); ok {
		exact, parsed := parseDecimal(decimal)
		if !parsed || !exact.IsInt() {
			return 0, parsed && !integerOnly
		}
		if !exact.Num().IsInt64() {
			return 0, false
		}
		raw = exact.Num().Int64()
	}
	value := reflect.ValueOf(raw)
	switch {
	case value.CanInt():
		n := value.Int()
		return n, n >= -maxSafeInteger && n <= maxSafeInteger
	case value.CanUint():
		n := value.Uint()
		if n <= maxSafeInteger {
			return int64(n), true
		}
	case value.CanFloat():
		f := value.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		if math.Trunc(f) != f {
			return 0, !integerOnly
		}
		if math.Abs(f) <= maxSafeInteger {
			return int64(f), true
		}
	}
	return 0, false
}
