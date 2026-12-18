package sdk

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
)

// AuthoringMetadata is the public JSON literal in plugin.yaml's authoring field.
// A missing list means unknown. An explicit [] declares no forms.
type AuthoringMetadata struct {
	Protocol         int                        `json:"protocol"`
	WorkflowVersions []string                   `json:"workflow_versions"`
	Capabilities     map[string]json.RawMessage `json:"capabilities"`
}

// AuthoringForm names a local operation, step or validator. The host qualifies it.
type AuthoringForm struct {
	Name        string                    `json:"name"`
	Description string                    `json:"description"`
	Inputs      map[string]AuthoringField `json:"inputs"`
	Outputs     map[string]AuthoringField `json:"outputs,omitempty"`
	Scope       []string                  `json:"scope,omitempty"`
	ExactlyOne  []string                  `json:"exactly_one,omitempty"`
	Examples    []map[string]any          `json:"examples,omitempty"`
	Deprecated  bool                      `json:"deprecated,omitempty"`
	Replacement string                    `json:"replacement,omitempty"`
}

// AuthoringField keeps explicit null distinct from an omitted default.
type AuthoringField struct {
	Type            string                    `json:"type"`
	Description     string                    `json:"description,omitempty"`
	Required        bool                      `json:"required,omitempty"`
	Default         json.RawMessage           `json:"default,omitempty"`
	AllowExpression bool                      `json:"allow_expression,omitempty"`
	Properties      map[string]AuthoringField `json:"properties,omitempty"`
	Items           *AuthoringField           `json:"items,omitempty"`
	Values          *AuthoringField           `json:"values,omitempty"`
	Enum            []any                     `json:"enum,omitempty"`
	Min             *float64                  `json:"min,omitempty"`
	Max             *float64                  `json:"max,omitempty"`
	Validation      string                    `json:"validation,omitempty"`
	Examples        []any                     `json:"examples,omitempty"`
	Deprecated      bool                      `json:"deprecated,omitempty"`
	Replacement     string                    `json:"replacement,omitempty"`
	Secret          bool                      `json:"secret,omitempty"`
}

var authoringName = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

var workflowVersion = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

var errInvalidAuthoring = errors.New("invalid plugin authoring metadata")

func decodeAuthoring(data []byte, target any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if dec.Decode(target) != nil || dec.Decode(new(any)) != io.EOF {
		return errInvalidAuthoring
	}
	return nil
}

// ParseAuthoringMetadata checks the envelope independently of each capability.
func ParseAuthoringMetadata(data []byte) (*AuthoringMetadata, error) {
	var meta AuthoringMetadata
	if decodeAuthoring(data, &meta) != nil || meta.Protocol < 1 || len(meta.WorkflowVersions) == 0 || meta.Capabilities == nil {
		return nil, errInvalidAuthoring
	}
	for _, version := range meta.WorkflowVersions {
		if !workflowVersion.MatchString(version) {
			return nil, errInvalidAuthoring
		}
	}
	return &meta, nil
}

// Forms validates one capability so an invalid sibling cannot suppress it.
func (m *AuthoringMetadata) Forms(capability string) ([]AuthoringForm, error) {
	var forms []AuthoringForm
	if m == nil || m.Protocol != 1 || decodeAuthoring(m.Capabilities[capability], &forms) != nil || forms == nil || len(forms) > 128 {
		return nil, errInvalidAuthoring
	}
	seen := map[string]bool{}
	for i := range forms {
		f := &forms[i]
		if !authoringName.MatchString(f.Name) || seen[f.Name] || f.Inputs == nil || !validFields(f.Inputs, 0) || !validFields(f.Outputs, 0) || (f.Replacement != "" && !f.Deprecated) {
			return nil, errInvalidAuthoring
		}
		seen[f.Name] = true
		for _, example := range f.Examples {
			if !validExample(f.Inputs, example) {
				return nil, errInvalidAuthoring
			}
		}
		if len(f.ExactlyOne) == 1 {
			return nil, errInvalidAuthoring
		}
		if (capability == "validators") != (len(f.Scope) > 0) {
			return nil, errInvalidAuthoring
		}
		for _, scope := range f.Scope {
			if scope != "workflow" && scope != "step" {
				return nil, errInvalidAuthoring
			}
		}
		for _, key := range f.ExactlyOne {
			if _, ok := f.Inputs[key]; !ok {
				return nil, errInvalidAuthoring
			}
		}
	}
	return forms, nil
}

func validFields(fields map[string]AuthoringField, depth int) bool {
	for key := range fields {
		field := fields[key]
		if !authoringName.MatchString(key) || !field.valid(depth) {
			return false
		}
	}
	return true
}

func (f *AuthoringField) valid(depth int) bool {
	if depth > 16 || !slices.Contains([]string{"string", "integer", "boolean", "array", "object", "number", "any"}, f.Type) {
		return false
	}
	if f.Secret && (f.Default != nil || len(f.Examples)+len(f.Enum) > 0) || f.Replacement != "" && !f.Deprecated || f.Min != nil && f.Max != nil && *f.Min > *f.Max {
		return false
	}
	if f.Default != nil {
		var value any
		if decodeAuthoring(f.Default, &value) != nil || !f.accepts(value) {
			return false
		}
	}
	for _, values := range [][]any{f.Examples, f.Enum} {
		for _, value := range values {
			if !f.accepts(value) {
				return false
			}
		}
	}
	if f.Items != nil && (f.Type != "array" || !f.Items.valid(depth+1)) {
		return false
	}
	if f.Values != nil && (f.Type != "object" || !f.Values.valid(depth+1)) {
		return false
	}
	return f.Properties == nil || f.Type == "object" && validFields(f.Properties, depth+1)
}

// Validate public examples recursively. Secret fields must never carry values,
// even inside a parent object's default or a complete form example.
func validExample(fields map[string]AuthoringField, example map[string]any) bool {
	for key, value := range example {
		field, ok := fields[key]
		if !ok || !field.accepts(value) {
			return false
		}
	}
	return true
}

func (f *AuthoringField) accepts(value any) bool {
	if f.Secret {
		return false
	}
	if value == nil || f.Type == "any" {
		return true
	}
	switch v := value.(type) {
	case bool:
		return f.Type == "boolean"
	case string:
		return f.Type == "string" || f.AllowExpression
	case json.Number:
		_, err := v.Int64()
		return f.Type == "number" || f.Type == "integer" && err == nil
	case []any:
		if f.Items != nil {
			for _, item := range v {
				if !f.Items.accepts(item) {
					return false
				}
			}
		}
		return f.Type == "array"
	case map[string]any:
		return f.acceptsObject(v)
	default:
		return false
	}
}

func (f *AuthoringField) acceptsObject(v map[string]any) bool {
	for key, item := range v {
		if field, ok := f.Properties[key]; ok {
			if !field.accepts(item) {
				return false
			}
		} else if f.Values != nil {
			if !f.Values.accepts(item) {
				return false
			}
		} else if f.Properties != nil {
			return false
		}
	}
	return f.Type == "object"
}
