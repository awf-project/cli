package contract

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"
)

// Defaults holds facade routing and lexical path configuration.
type Defaults struct {
	Backend string
	Root    string
}

// Input describes a portable request or result field.
type Input struct {
	Name     string
	Type     string
	Required bool
}

// Contract lists fields in public schema order for one local verb.
type Contract struct {
	Name    string
	Inputs  []Input
	Outputs []Input
}

// ParseDefaults validates the configured backend and optional absolute root.
func ParseDefaults(config map[string]any) (Defaults, error) {
	backend, ok := config["backend"].(string)
	if !ok {
		return Defaults{}, errors.New("backend must be a string")
	}
	rawRoot, present := config["root"]
	root, isString := rawRoot.(string)
	if present && (!isString || root == "") {
		return Defaults{}, errors.New("root must be a nonblank string")
	}
	return validateDefaults(Defaults{backend, root})
}

var operations = buildContracts()

func buildContracts() []Contract {
	locator := []Input{{"backend", "string", false}, {"uri", "string", false}, {"path", "string", false}}
	size := Input{"size", "integer", true}
	ok := Input{"ok", "boolean", true}
	metadata := Input{"metadata", "object", false}
	return []Contract{
		{"write", slices.Concat(locator, []Input{
			{"content", "string", false}, {"source", "string", false}, {"content_type", "string", false}, metadata,
		}), []Input{{"uri", "string", true}, size, {"etag", "string", false}}},
		{
			"read", slices.Concat(locator, []Input{{"destination", "string", false}, {"max_bytes", "integer", false}}),
			[]Input{size, {"content", "string", false}, {"path", "string", false}},
		},
		{"delete", slices.Clone(locator), []Input{ok}},
		{
			"list", slices.Concat(locator, []Input{{"prefix", "string", false}, {"max_keys", "integer", false}}),
			[]Input{{"entries", "array", true}},
		},
		{
			"presign", slices.Concat(locator, []Input{{"expires", "integer", false}}),
			[]Input{{"url", "string", true}, {"expires_at", "string", true}},
		},
		{
			"copy",
			[]Input{{"source_uri", "string", true}, {"destination_uri", "string", true}, metadata},
			[]Input{ok, {"destination_uri", "string", true}},
		},
	}
}

// Contracts returns independent descriptors for the portable operations.
func Contracts() []Contract {
	out := slices.Clone(operations)
	for i := range out {
		out[i].Inputs = slices.Clone(out[i].Inputs)
		out[i].Outputs = slices.Clone(out[i].Outputs)
	}
	return out
}

func lookup(verb string) (Contract, error) {
	for _, c := range operations {
		if c.Name == verb {
			return c, nil
		}
	}
	return Contract{}, errors.New("unknown filesystem operation")
}

// ProjectResult validates adapter data and retains only public fields.
func ProjectResult(request NormalizedRequest, data map[string]any) (map[string]any, error) {
	target, verb, _ := strings.Cut(request.QualifiedOperation, ".")
	backend, found := strings.CutPrefix(target, "filesystem-")
	if !found || !validBackend(backend) {
		return nil, errors.New("invalid filesystem target")
	}
	c, err := lookup(verb)
	if err != nil {
		return nil, err
	}
	if limit, limited := request.Inputs["max_keys"]; verb == "list" && limited {
		if entries, ok := data["entries"].([]any); ok && float64(len(entries)) > integerValue(limit) {
			return nil, errors.New("list result exceeds max_keys")
		}
	}
	out, err := projectOutput(c.Outputs, data)
	if err != nil {
		return nil, err
	}
	if verb == "read" {
		_, download := request.Inputs["destination"]
		_, path := out["path"]
		content, inline := out["content"].(string)
		if path != download || inline == path {
			return nil, errors.New("read result does not match destination mode")
		}
		if limit, ok := request.Inputs["max_bytes"]; ok {
			maxBytes := integerValue(limit)
			if integerValue(out["size"]) > maxBytes || float64(len(content)) > maxBytes {
				return nil, errors.New("read result exceeds max_bytes")
			}
		}
	}
	return out, nil
}

// Validate returned locations on the projected copy so downstream operations
// can reuse them without mutating the adapter response.
func projectOutput(fields []Input, data map[string]any) (map[string]any, error) {
	out, err := project(fields, data)
	if err != nil {
		return nil, err
	}
	for _, field := range []string{"uri", "destination_uri"} {
		if _, present := out[field]; present {
			if _, err := resolveURI(out, field, "", false); err != nil {
				return nil, fmt.Errorf("%s: %w", field, err)
			}
		}
	}
	return out, nil
}

func project(fields []Input, data map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(fields))
	for _, field := range fields {
		value, present := data[field.Name]
		if !present && !field.Required {
			continue
		}
		if field.Type == "array" {
			entries, err := projectEntries(value)
			if err != nil {
				return nil, err
			}
			out[field.Name] = entries
			continue
		}
		if !validField(field, value) {
			return nil, fmt.Errorf("missing or invalid %s", field.Name)
		}
		out[field.Name] = value
	}
	return out, nil
}

func projectEntries(value any) ([]any, error) {
	entries, ok := value.([]any)
	if !ok || entries == nil {
		return nil, errors.New("entries must be an array")
	}
	fields := []Input{{"uri", "string", true}, {"size", "integer", false}, {"etag", "string", false}}
	result := make([]any, len(entries))
	for i, item := range entries {
		entry, isObject := item.(map[string]any)
		if !isObject {
			return nil, fmt.Errorf("entry %d must be an object", i)
		}
		filtered, err := projectOutput(fields, entry)
		if err != nil {
			return nil, fmt.Errorf("entry %d: %w", i, err)
		}
		result[i] = filtered
	}
	return result, nil
}

func validField(field Input, value any) bool {
	switch field.Type {
	case "string":
		s, ok := value.(string)
		switch field.Name {
		case "url":
			u, err := url.Parse(s)
			return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" && u.User == nil
		case "expires_at":
			_, err := time.Parse(time.RFC3339, s)
			return err == nil
		case "content", "content_type", "prefix", "etag":
			return ok
		default:
			return ok && strings.TrimSpace(s) != ""
		}
	case "integer":
		n := integerValue(value)
		return n < 1<<53 && math.Trunc(n) == n && (n > 0 || field.Name == "size" && n == 0)
	case "object":
		obj, ok := value.(map[string]any)
		return ok && obj != nil
	case "boolean":
		_, ok := value.(bool)
		return ok
	}
	return false
}

// SDK numbers arrive as float64. Native callers can also pass Go integers.
func integerValue(value any) float64 {
	v := reflect.ValueOf(value)
	switch {
	case v.CanInt():
		return float64(v.Int())
	case v.CanUint():
		return float64(v.Uint())
	default:
		if n, ok := value.(float64); ok {
			return n
		}
		return math.NaN()
	}
}
