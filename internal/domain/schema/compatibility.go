package schema

import (
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"sort"

	"github.com/awf-project/cli/pkg/registry"
)

const historicalAgentTimeoutSeconds = 300

var removedConversationFields = []string{
	"max_turns",
	"max_context_tokens",
	"strategy",
	"stop_condition",
	"inject_context",
}

type CompatibilityPolicy struct {
	epochs []CompatibilityEpoch
	rules  []MigrationRule
}

type CompatibilityEpoch struct {
	MinCLI registry.Version
	MaxCLI registry.Version
	Schema Reference
}

type UnsupportedReleaseError struct {
	Release registry.Version
}

func NewCompatibilityPolicy() *CompatibilityPolicy {
	v100 := workflowReference(1, 0, 0)
	v110 := workflowReference(1, 1, 0)
	v120 := workflowReference(1, 2, 0)

	return &CompatibilityPolicy{
		epochs: []CompatibilityEpoch{
			{MinCLI: version(0, 4, 0), MaxCLI: version(0, 6, 0), Schema: v100},
			{MinCLI: version(0, 7, 0), MaxCLI: version(0, 11, 6), Schema: v110},
			{MinCLI: version(0, 11, 7), MaxCLI: version(0, 14, 0), Schema: v120},
		},
		rules: []MigrationRule{
			{Source: v100, Target: v110, Apply: migrateConversationFields},
			{Source: v110, Target: v120, Apply: migrateTimeoutDefaults},
		},
	}
}

func (p *CompatibilityPolicy) SchemaForRelease(release registry.Version) (Reference, error) {
	for i := range p.epochs {
		epoch := &p.epochs[i]
		if release.Compare(epoch.MinCLI) >= 0 && release.Compare(epoch.MaxCLI) <= 0 {
			return epoch.Schema, nil
		}
	}
	return Reference{}, &UnsupportedReleaseError{Release: release}
}

func (p *CompatibilityPolicy) Epochs() []CompatibilityEpoch {
	epochs := slices.Clone(p.epochs)
	sort.Slice(epochs, func(i, j int) bool {
		return epochs[i].MinCLI.Compare(epochs[j].MinCLI) < 0
	})
	return epochs
}

func (p *CompatibilityPolicy) MigrationRules() []MigrationRule {
	rules := slices.Clone(p.rules)
	sort.Slice(rules, func(i, j int) bool {
		return rules[i].Source.Version.Compare(rules[j].Source.Version) < 0
	})
	return rules
}

func (e *UnsupportedReleaseError) Error() string {
	return "CLI release " + e.Release.String() + " is outside the supported schema compatibility window"
}

func (e *UnsupportedReleaseError) Diagnostic() Diagnostic {
	return Diagnostic{
		Path:         "schema.version",
		Severity:     SeverityError,
		Code:         DiagnosticCode("schema_unsupported_version"),
		Message:      e.Error(),
		ManualAction: "open the workflow as raw YAML or use a supported AWF release",
	}
}

func migrateConversationFields(document DocumentView) ([]Edit, []Diagnostic) {
	states := documentStates(document)
	edits := make([]Edit, 0)
	diagnostics := make([]Diagnostic, 0)

	for _, stateName := range sortedMapKeys(states) {
		state, ok := states[stateName].(map[string]any)
		if !ok {
			continue
		}

		oldPrompt, hasOldPrompt := state["initial_prompt"]
		newPrompt, hasNewPrompt := state["prompt"]
		if hasOldPrompt {
			oldPath := "states." + stateName + ".initial_prompt"
			switch {
			case !hasNewPrompt:
				edits = append(edits, Edit{Path: oldPath, Operation: EditRename, Value: "states." + stateName + ".prompt"})
			case equalStrings(oldPrompt, newPrompt):
				edits = append(edits, Edit{Path: oldPath, Operation: EditRemove})
			default:
				diagnostics = append(diagnostics, manualDiagnostic(
					oldPath,
					"legacy and current prompt fields conflict",
					"reconcile the prompts manually and retain only prompt",
				))
			}
		}

		conversation, ok := state["conversation"].(map[string]any)
		if !ok {
			continue
		}
		for _, field := range removedConversationFields {
			if _, present := conversation[field]; !present {
				continue
			}
			diagnostics = append(diagnostics, manualDiagnostic(
				"states."+stateName+".conversation."+field,
				"legacy automated conversation behavior has no direct replacement",
				"replace the automated conversation behavior manually before migration",
			))
		}
	}

	return edits, diagnostics
}

func migrateTimeoutDefaults(document DocumentView) ([]Edit, []Diagnostic) {
	states := documentStates(document)
	edits := make([]Edit, 0)
	diagnostics := make([]Diagnostic, 0)

	for _, stateName := range sortedMapKeys(states) {
		state, ok := states[stateName].(map[string]any)
		if !ok {
			continue
		}
		stateType, ok := state["type"].(string)
		if !ok || (stateType != "agent" && stateType != "call_workflow") {
			continue
		}

		timeout, present := state["timeout"]
		path := "states." + stateName + ".timeout"
		if !present {
			edits = append(edits, Edit{Path: path, Operation: EditSet, Value: historicalAgentTimeoutSeconds})
			continue
		}
		if !isNonnegativeInteger(timeout) {
			diagnostics = append(diagnostics, manualDiagnostic(
				path,
				"migration requires a non-negative YAML integer in seconds",
				"The loader accepts Go durations and integer seconds. Verify the intended duration and enter equivalent whole seconds (120s = 120). Do not round or remove the timeout.",
			))
		}
	}

	return edits, diagnostics
}

func documentStates(document DocumentView) map[string]any {
	if document == nil {
		return nil
	}
	states, ok := document.Lookup("states")
	if !ok {
		return nil
	}
	stateMap, ok := states.(map[string]any)
	if !ok {
		return nil
	}
	return stateMap
}

func sortedMapKeys(values map[string]any) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func equalStrings(left, right any) bool {
	leftString, leftOK := left.(string)
	rightString, rightOK := right.(string)
	return leftOK && rightOK && leftString == rightString
}

func isNonnegativeInteger(value any) bool {
	if number, ok := value.(json.Number); ok {
		parsed, err := number.Int64()
		return err == nil && parsed >= 0
	}

	reflected := reflect.ValueOf(value)
	if !reflected.IsValid() {
		return false
	}
	switch reflected.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return reflected.Int() >= 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	case reflect.Float32, reflect.Float64:
		number := reflected.Float()
		return number >= 0 && !math.IsInf(number, 0) && !math.IsNaN(number) && math.Trunc(number) == number
	default:
		return false
	}
}

func manualDiagnostic(path, message, action string) Diagnostic {
	return Diagnostic{
		Path:         path,
		Severity:     SeverityError,
		Code:         DiagnosticCode("schema_manual_resolution_required"),
		Message:      message,
		ManualAction: action,
	}
}

func workflowReference(major, minor, patch int) Reference {
	return Reference{ID: WorkflowSchemaID, Version: version(major, minor, patch)}
}

func version(major, minor, patch int) registry.Version {
	return registry.Version{Major: major, Minor: minor, Patch: patch}
}
